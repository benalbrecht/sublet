//go:build client_e2e

package client_test

import (
	"bytes"
	"cmp"
	"context"
	"crypto/tls"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/benalbrecht/sublet/internal/deploy"
	"github.com/benalbrecht/sublet/internal/diagnose"
	"github.com/benalbrecht/sublet/internal/doctor"
	"github.com/benalbrecht/sublet/internal/state"
	"github.com/benalbrecht/sublet/internal/telemetry"
)

const (
	testAppName   = "tclient-e2e"
	testAppDomain = "tclient-e2e.sublet.test"
)

type vmTarget struct {
	host string
	port int
}

func readLocalVMEnv() string {
	data, err := os.ReadFile(filepath.Join("..", "..", "local", "vm.env"))
	if err != nil {
		return ""
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if k, v, ok := strings.Cut(line, "="); ok && strings.TrimSpace(k) == "SUBLET_VM" {
			return strings.Trim(strings.TrimSpace(v), `"'`)
		}
	}
	return ""
}

func loadVMTarget(t *testing.T) vmTarget {
	t.Helper()
	raw := strings.TrimSpace(cmp.Or(os.Getenv("SUBLET_VM"), readLocalVMEnv()))
	if _, after, ok := strings.Cut(raw, "@"); ok {
		raw = after
	}
	if raw == "" {
		t.Fatal("SUBLET_VM is not set (set SUBLET_VM env var or configure local/vm.env)")
	}
	var port int
	if p := strings.TrimSpace(os.Getenv("SUBLET_VM_PORT")); p != "" {
		parsed, err := strconv.Atoi(p)
		if err != nil || parsed <= 0 {
			t.Fatalf("invalid SUBLET_VM_PORT %q: %v", p, err)
		}
		port = parsed
	}
	return vmTarget{host: raw, port: port}
}

func (v vmTarget) sshArgs(user string, remoteCmd ...string) []string {
	args := []string{"-o", "BatchMode=yes", "-o", "ConnectTimeout=10"}
	if v.port > 0 {
		args = append(args, "-p", strconv.Itoa(v.port))
	}
	args = append(args, "--", user+"@"+v.host)
	args = append(args, remoteCmd...)
	return args
}

func (v vmTarget) runSSH(t *testing.T, user string, remoteCmd ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "ssh", v.sshArgs(user, remoteCmd...)...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("ssh %s@%s %v failed: %v\nstdout: %s\nstderr: %s",
			user, v.host, remoteCmd, err, stdout.String(), stderr.String())
	}
	return stdout.String()
}

func (v vmTarget) runSSHBestEffort(user string, remoteCmd ...string) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "ssh", v.sshArgs(user, remoteCmd...)...)
	_ = cmd.Run()
}

func (v vmTarget) portFlags() []string {
	if v.port > 0 {
		return []string{"--ssh-port", strconv.Itoa(v.port)}
	}
	return nil
}

func detectRemoteArch(t *testing.T, vm vmTarget) string {
	t.Helper()
	out := strings.TrimSpace(vm.runSSH(t, "sublet-builder", "uname", "-m"))
	switch out {
	case "x86_64", "amd64":
		return "amd64"
	case "aarch64", "arm64":
		return "arm64"
	default:
		t.Fatalf("unsupported remote arch %q", out)
		return ""
	}
}

func detectRemoteVersion(t *testing.T, vm vmTarget) string {
	t.Helper()
	out := strings.TrimSpace(vm.runSSH(t, "sublet-runtime", "sublet", "--version"))
	ver, _ := strings.CutPrefix(out, "sublet ")
	return cmp.Or(strings.TrimSpace(ver), "dev")
}

func buildLocalClientBinary(t *testing.T, clientVersion string) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "sublet")
	args := []string{"build"}
	if clientVersion != "" {
		args = append(args, "-ldflags=-X main.version="+clientVersion)
	}
	args = append(args, "-o", bin, "../../cmd/sublet")
	cmd := exec.CommandContext(t.Context(), "go", args...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build native sublet client binary: %v\n%s", err, out)
	}
	return bin
}

func runSublet(t *testing.T, bin string, env []string, args ...string) (string, string, error) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), bin, args...)
	cmd.Env = append(os.Environ(), env...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stdout.String(), stderr.String(), err
}

func httpsClientToVM(vmHost, serverName string) *http.Client {
	dialer := &net.Dialer{Timeout: 3 * time.Second}
	addr := net.JoinHostPort(vmHost, "443")
	return &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{
				InsecureSkipVerify: true, // test VM uses self-signed/staging TLS cert for *.sublet.test
				ServerName:         serverName,
			},
			DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
				return dialer.DialContext(ctx, network, addr)
			},
		},
	}
}

func fetchBodyOnce(ctx context.Context, client *http.Client, rawURL string) (int, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return 0, "", err
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp.StatusCode, "", err
	}
	return resp.StatusCode, strings.TrimSpace(string(body)), nil
}

func waitForHTTPSBody(t *testing.T, client *http.Client, rawURL, want string) {
	t.Helper()
	var (
		lastCode int
		lastBody string
		lastErr  error
	)
	for range 25 {
		lastCode, lastBody, lastErr = fetchBodyOnce(t.Context(), client, rawURL)
		if lastErr == nil && lastCode == http.StatusOK && lastBody == want {
			return
		}
		time.Sleep(250 * time.Millisecond)
	}
	t.Fatalf("GET %s never returned 200 %q (last: code=%d body=%q err=%v)", rawURL, want, lastCode, lastBody, lastErr)
}

func buildFixtureServerBinary(t *testing.T, dstPath, targetArch string) {
	t.Helper()
	srcDir := t.TempDir()
	const serverMain = `package main

import (
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
)

func main() {
	if len(os.Args) == 3 && os.Args[1] == "--exit" {
		code, _ := strconv.Atoi(os.Args[2])
		os.Exit(code)
	}
	ver := os.Getenv("APP_VER")
	raw, _ := os.ReadFile("/included.txt")
	marker := strings.TrimSpace(string(raw))
	http.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintln(w, "ok")
	})
	http.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Printf("req ver=%s marker=%s\n", ver, marker)
		fmt.Fprintf(w, "%s:%s\n", ver, marker)
	})
	fmt.Printf("boot ver=%s marker=%s\n", ver, marker)
	_ = http.ListenAndServe(":3000", nil)
}
`
	mainPath := filepath.Join(srcDir, "main.go")
	if err := os.WriteFile(mainPath, []byte(serverMain), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), "go", "build", "-o", dstPath, mainPath)
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH="+targetArch)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("cross-compile fixture binary (linux/%s): %v\n%s", targetArch, err, out)
	}
	if err := os.Chmod(dstPath, 0o755); err != nil {
		t.Fatal(err)
	}
}

func cleanupRemoteTestApp(vm vmTarget, app string) {
	vm.runSSHBestEffort("sublet-runtime", "sublet", "rm", "--purge-data", "--yes", app)
	vm.runSSHBestEffort("sublet-builder", "rm", "-rf", "--", "src/"+app)
	pruneImgs := fmt.Sprintf(
		`export XDG_RUNTIME_DIR="/run/user/$(id -u)"; for img in $(podman images --format '{{.Repository}}:{{.Tag}}' | grep '^localhost/sublet-%s:' || true); do podman rmi -f "$img" >/dev/null 2>&1 || true; done`,
		app,
	)
	vm.runSSHBestEffort("sublet-runtime", "sh", "-c", pruneImgs)
	vm.runSSHBestEffort("sublet-builder", "sh", "-c", pruneImgs)
}

func TestClientDoctorRemote(t *testing.T) {
	vm := loadVMTarget(t)
	remoteVer := detectRemoteVersion(t, vm)
	bin := buildLocalClientBinary(t, remoteVer)

	args := append([]string{"doctor", "--host", vm.host, "--probe", "--json"}, vm.portFlags()...)
	stdout, stderr, err := runSublet(t, bin, nil, args...)
	if err != nil {
		t.Fatalf("sublet doctor --host --probe failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
	}

	var rep doctor.Report
	if err := json.Unmarshal([]byte(stdout), &rep); err != nil {
		t.Fatalf("unmarshal remote doctor report: %v\nstdout:\n%s", err, stdout)
	}
	if !rep.OK() {
		t.Fatalf("expected remote doctor report OK, got checks: %+v", rep.Checks)
	}

	statuses := make(map[string]doctor.Status, len(rep.Checks))
	for _, chk := range rep.Checks {
		statuses[chk.Name] = chk.Status
	}
	for _, want := range []string{
		"ssh-builder",
		"ssh-runtime",
		"version-parity",
		"probe-linger",
		"probe-egress-block",
		"probe-linger-builder",
		"probe-podman-builder",
	} {
		if statuses[want] != doctor.StatusOK {
			t.Errorf("doctor check %q = %q, want %q (all checks: %+v)", want, statuses[want], doctor.StatusOK, rep.Checks)
		}
	}

	// --fix + --host must be rejected locally by the real client binary.
	fixArgs := append([]string{"doctor", "--fix", "--host", vm.host}, vm.portFlags()...)
	if _, _, err := runSublet(t, bin, nil, fixArgs...); err == nil {
		t.Fatal("expected `sublet doctor --fix --host` to fail")
	}
}

func TestClientDeployBuildCutoverAndDiagnose(t *testing.T) {
	vm := loadVMTarget(t)
	arch := detectRemoteArch(t, vm)
	remoteVer := detectRemoteVersion(t, vm)
	bin := buildLocalClientBinary(t, remoteVer)

	cleanupRemoteTestApp(vm, testAppName)
	t.Cleanup(func() { cleanupRemoteTestApp(vm, testAppName) })

	projDir := t.TempDir()
	buildFixtureServerBinary(t, filepath.Join(projDir, "app"), arch)

	writeFile := func(rel, content string) {
		t.Helper()
		full := filepath.Join(projDir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	writeFile("Dockerfile", "FROM scratch\nCOPY app /app\nCOPY included.txt /included.txt\nENTRYPOINT [\"/app\"]\n")
	writeFile("included.txt", "marker-v1\n")
	writeFile(".git/HEAD", "ref: refs/heads/main\n")
	writeFile(".gitignore", "ignored_by_git.txt\n")
	writeFile("ignored_by_git.txt", "should-not-sync-git\n")
	writeFile(".dockerignore", "ignored_by_docker.txt\n")
	writeFile("ignored_by_docker.txt", "should-not-sync-docker\n")

	manifestPath := filepath.Join(projDir, "sublet.toml")
	manifestTmpl := `
app = "` + testAppName + `"

[[routes]]
port = 3000
domains = ["` + testAppDomain + `"]

[env]
APP_VER = "%s"

[web]
healthcheck = "/healthz"
`
	writeFile("sublet.toml", fmt.Sprintf(manifestTmpl, "v1"))

	// 1. Deploy v1 over real SSH + rsync using explicit --host.
	deployV1Args := append([]string{"deploy", "-a", testAppName, "--host", vm.host, "--manifest", manifestPath, "--tag", "v1"}, vm.portFlags()...)
	stdout, stderr, err := runSublet(t, bin, nil, deployV1Args...)
	if err != nil {
		t.Fatalf("remote deploy v1 failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
	}
	if !strings.Contains(stdout, "Deployed "+testAppName) {
		t.Fatalf("unexpected deploy v1 stdout: %q", stdout)
	}

	// Verify ControlMaster sockets exist under the default macOS/Linux control dir.
	ctrlDir := filepath.Join("/tmp", fmt.Sprintf("sublet-ssh-%d", os.Getuid()))
	if xdg := os.Getenv("XDG_RUNTIME_DIR"); xdg != "" && len(xdg) <= 32 {
		ctrlDir = xdg
	}
	sockets, _ := filepath.Glob(filepath.Join(ctrlDir, "sublet-ssh-*"))
	if len(sockets) == 0 {
		t.Errorf("expected at least one SSH ControlMaster socket in %s", ctrlDir)
	}

	// Verify rsync excluded .git/, .gitignore targets, and .dockerignore targets on sublet-builder.
	syncCheck := vm.runSSH(t, "sublet-builder", "sh", "-c", fmt.Sprintf(`
set -eu
test -f "src/%s/Dockerfile"
test -f "src/%s/included.txt"
test ! -e "src/%s/.git"
test ! -e "src/%s/ignored_by_git.txt"
test ! -e "src/%s/ignored_by_docker.txt"
echo "sync-ok"
`, testAppName, testAppName, testAppName, testAppName, testAppName))
	if strings.TrimSpace(syncCheck) != "sync-ok" {
		t.Fatalf("unexpected remote sync check output: %q", syncCheck)
	}

	// Verify builder cleaned up the ephemeral oci-stage handoff directory.
	stageLeftovers := strings.TrimSpace(vm.runSSH(t, "sublet-builder", "sh", "-c",
		fmt.Sprintf(`ls -1 /var/lib/sublet/oci-stage 2>/dev/null | grep '^%s-' || true`, testAppName)))
	if stageLeftovers != "" {
		t.Errorf("expected /var/lib/sublet/oci-stage cleanup, found leftovers:\n%s", stageLeftovers)
	}

	// Verify live HTTPS routing from the local client directly to the VM's Traefik :443.
	httpClient := httpsClientToVM(vm.host, testAppDomain)
	waitForHTTPSBody(t, httpClient, "https://"+testAppDomain+"/", "v1:marker-v1")

	// Verify remote `sublet diagnose --host --json` and human-readable text output.
	diagArgs := append([]string{"diagnose", "--host", vm.host, "--json", "-a", testAppName}, vm.portFlags()...)
	diagJSON, diagErrOut, err := runSublet(t, bin, nil, diagArgs...)
	if err != nil {
		t.Fatalf("remote diagnose v1 failed: %v\nstdout:\n%s\nstderr:\n%s", err, diagJSON, diagErrOut)
	}
	var diagRep diagnose.Report
	if err := json.Unmarshal([]byte(diagJSON), &diagRep); err != nil {
		t.Fatalf("unmarshal diagnose JSON: %v\nstdout:\n%s", err, diagJSON)
	}
	if !diagRep.OK || diagRep.State.ActiveSlot != state.SlotBlue || len(diagRep.Loopback) == 0 || !diagRep.Loopback[0].OK || !diagRep.Traefik.OK || !diagRep.QuadletCheck.OK {
		t.Fatalf("unexpected v1 diagnose report: %+v", diagRep)
	}

	diagTextArgs := append([]string{"diagnose", "--host", vm.host, "-a", testAppName}, vm.portFlags()...)
	diagText, diagTextErr, err := runSublet(t, bin, nil, diagTextArgs...)
	if err != nil || !strings.Contains(diagText, "App: "+testAppName) {
		t.Fatalf("remote diagnose text failed: err=%v stdout=%q stderr=%q", err, diagText, diagTextErr)
	}

	// 2. Deploy v2 via SUBLET_HOST env var with a '!' negation .dockerignore rule
	//    (verifies sshclient evaluates Docker last-match-wins .dockerignore locally via
	//    rsync --files-from=- --from0 so ignored files are never uploaded to sublet-builder)
	//    and confirm blue -> green cutover over real SSH.
	writeFile("included.txt", "marker-v2\n")
	writeFile(".dockerignore", "*\n!app\n!Dockerfile\n!included.txt\n")
	writeFile("sublet.toml", fmt.Sprintf(manifestTmpl, "v2"))

	deployV2Args := append([]string{"deploy", "--manifest", manifestPath, "--tag", "v2", "-a", testAppName, "--json"}, vm.portFlags()...)
	stdout, stderr, err = runSublet(t, bin, []string{"SUBLET_HOST=" + vm.host}, deployV2Args...)
	if err != nil {
		t.Fatalf("remote deploy v2 --json (SUBLET_HOST + negation .dockerignore) failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
	}
	if strings.TrimSpace(stderr) != "" {
		t.Fatalf("expected clean stderr on remote deploy --json, got stderr=%q", stderr)
	}
	var deployV2Res deploy.Result
	if err := json.Unmarshal([]byte(strings.TrimSpace(stdout)), &deployV2Res); err != nil {
		t.Fatalf("unmarshal remote deploy v2 --json stdout: %v\nstdout:\n%s", err, stdout)
	}
	if deployV2Res.App != testAppName || deployV2Res.ActiveSlot != state.SlotGreen || deployV2Res.ReleaseID != "000002" {
		t.Fatalf("unexpected remote deploy v2 JSON result: %+v", deployV2Res)
	}
	syncCheckV2 := vm.runSSH(t, "sublet-builder", "sh", "-c", fmt.Sprintf(`
set -eu
test -f "src/%s/Dockerfile"
test -f "src/%s/included.txt"
test ! -e "src/%s/.git"
test ! -e "src/%s/ignored_by_git.txt"
test ! -e "src/%s/ignored_by_docker.txt"
echo "sync-v2-ok"
`, testAppName, testAppName, testAppName, testAppName, testAppName))
	if strings.TrimSpace(syncCheckV2) != "sync-v2-ok" {
		t.Fatalf("unexpected remote sync v2 check output: %q", syncCheckV2)
	}

	waitForHTTPSBody(t, httpClient, "https://"+testAppDomain+"/", "v2:marker-v2")

	diagJSON2, diagErrOut2, err := runSublet(t, bin, nil, diagArgs...)
	if err != nil {
		t.Fatalf("remote diagnose v2 failed: %v\nstdout:\n%s\nstderr:\n%s", err, diagJSON2, diagErrOut2)
	}
	var diagRep2 diagnose.Report
	if err := json.Unmarshal([]byte(diagJSON2), &diagRep2); err != nil {
		t.Fatalf("unmarshal diagnose v2 JSON: %v\nstdout:\n%s", err, diagJSON2)
	}
	if !diagRep2.OK || diagRep2.State.ActiveSlot != state.SlotGreen {
		t.Fatalf("expected v2 green slot OK, got: %+v", diagRep2)
	}

	// 3. Universal runtime SSH forwarding E2E over sublet-runtime@<vm>:
	//    status, secret set/ls/import, redeploy, rollback, releases, history,
	//    maintenance, stop/start, egress ls, exec exit-code propagation, logs -f orphan prevention, rm.
	mustRemote := func(stdin string, extraArgs ...string) (string, string) {
		t.Helper()
		full := append([]string{"-H", vm.host}, vm.portFlags()...)
		full = append(full, extraArgs...)
		cmd := exec.CommandContext(t.Context(), bin, full...)
		if stdin != "" {
			cmd.Stdin = strings.NewReader(stdin)
		}
		var outBuf, errBuf bytes.Buffer
		cmd.Stdout = &outBuf
		cmd.Stderr = &errBuf
		if err := cmd.Run(); err != nil {
			t.Fatalf("remote sublet %v failed: %v\nstdout:\n%s\nstderr:\n%s", extraArgs, err, outBuf.String(), errBuf.String())
		}
		return outBuf.String(), errBuf.String()
	}

	// status (single-app detail view, host-wide --json, single-app --json, unknown app --json error)
	stOut, _ := mustRemote("", "status", "-a", testAppName)
	for _, want := range []string{"App:", testAppName, "running", "Routes:", testAppDomain, "Last deploy:"} {
		if !strings.Contains(stOut, want) {
			t.Fatalf("remote status -a %s missing %q:\n%s", testAppName, want, stOut)
		}
	}
	stAllJSON, _ := mustRemote("", "status", "--json")
	var allStatuses []deploy.AppStatus
	if err := json.Unmarshal([]byte(strings.TrimSpace(stAllJSON)), &allStatuses); err != nil {
		t.Fatalf("unmarshal remote status --json: %v\nstdout:\n%s", err, stAllJSON)
	}
	foundInHostStatus := false
	for _, st := range allStatuses {
		if st.App == testAppName {
			foundInHostStatus = true
			break
		}
	}
	if !foundInHostStatus {
		t.Fatalf("remote status --json did not contain %q: %+v", testAppName, allStatuses)
	}
	stOneJSON, _ := mustRemote("", "status", "-a", testAppName, "--json")
	var oneStatus deploy.AppStatus
	if err := json.Unmarshal([]byte(strings.TrimSpace(stOneJSON)), &oneStatus); err != nil {
		t.Fatalf("unmarshal remote status -a --json: %v\nstdout:\n%s", err, stOneJSON)
	}
	if oneStatus.App != testAppName || oneStatus.ActiveReleaseID != "000002" || len(oneStatus.Routes) == 0 || oneStatus.LastDeploy == nil {
		t.Fatalf("unexpected remote single-app status --json: %+v", oneStatus)
	}
	missArgs := append([]string{"-H", vm.host}, vm.portFlags()...)
	missArgs = append(missArgs, "status", "-a", "nonexistent-e2e-app", "--json")
	missOut, _, missErr := runSublet(t, bin, nil, missArgs...)
	if missErr == nil {
		t.Fatalf("expected error for unknown app status --json, got stdout=%q", missOut)
	}
	var missEnv map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(missOut)), &missEnv); err != nil || missEnv["error"] == nil {
		t.Fatalf("expected JSON error envelope for unknown app status --json, got err=%v stdout=%q", err, missOut)
	}

	// secret set (value with quotes/$VAR/backslash never in argv) + secret ls + secret import
	const secVal = `e2e$secret'quote"\`
	setOut, setErr := mustRemote("", "secret", "set", "-a", testAppName, "E2E_KEY="+secVal)
	if strings.Contains(setOut+setErr, "e2e$secret") {
		t.Fatalf("secret value leaked in remote secret set output")
	}
	if !strings.Contains(setErr, "sublet: target "+vm.host) {
		t.Fatalf("expected stderr target banner on remote secret set, got stderr=%q", setErr)
	}
	impOut, _ := mustRemote("IMP_KEY=imported_secret_val\n", "secret", "import", "-a", testAppName)
	if strings.Contains(impOut, "imported_secret_val") {
		t.Fatalf("imported secret leaked in stdout")
	}
	lsOut, _ := mustRemote("", "secret", "ls", "-a", testAppName)
	if !strings.Contains(lsOut, "E2E_KEY") || !strings.Contains(lsOut, "IMP_KEY") || strings.Contains(lsOut, "imported_secret_val") {
		t.Fatalf("unexpected remote secret ls output:\n%s", lsOut)
	}
	lsJSON, _ := mustRemote("", "secret", "ls", "-a", testAppName, "--json")
	var secItems []map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(lsJSON)), &secItems); err != nil || len(secItems) != 2 {
		t.Fatalf("unexpected remote secret ls --json: err=%v stdout=%q", err, lsJSON)
	}
	if strings.Contains(lsJSON, "imported_secret_val") || strings.Contains(lsJSON, "e2e$secret") {
		t.Fatalf("secret value leaked in remote secret ls --json")
	}

	// redeploy, rollback, releases, history, maintenance, stop/start, egress ls
	// (staged secrets are not referenced in sublet.toml via ${secret:KEY}, so releases stay "-")
	mustRemote("", "redeploy", "-a", testAppName)
	mustRemote("", "rollback", "-a", testAppName)
	relOut, _ := mustRemote("", "releases", "-a", testAppName)
	if !strings.Contains(relOut, "000004") || strings.Contains(relOut, "E2E_KEY") || strings.Contains(relOut, "IMP_KEY") {
		t.Fatalf("unexpected remote releases output:\n%s", relOut)
	}
	histOut, _ := mustRemote("", "history", "-a", testAppName)
	if !strings.Contains(histOut, testAppName) {
		t.Fatalf("unexpected remote history output:\n%s", histOut)
	}
	mustRemote("", "maintenance", "-a", testAppName, "on")
	mustRemote("", "maintenance", "-a", testAppName, "off")
	mustRemote("", "stop", "-a", testAppName)
	mustRemote("", "start", "-a", testAppName)
	egJSON, _ := mustRemote("", "egress", "ls", "--json")
	var egItems []map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(egJSON)), &egItems); err != nil {
		t.Fatalf("unexpected remote egress ls --json: err=%v stdout=%q", err, egJSON)
	}

	// exec exit-code propagation (exit 7 -> exit 7 with zero duplicate `sublet: exit status 7` on stderr).
	execArgs := append([]string{"-H", vm.host}, vm.portFlags()...)
	execArgs = append(execArgs, "exec", "-a", testAppName, "--", "/app", "--exit", "7")
	execOut, execErrOut, execErr := runSublet(t, bin, nil, execArgs...)
	exitErr, ok := errors.AsType[*exec.ExitError](execErr)
	if !ok || exitErr.ExitCode() != 7 {
		t.Fatalf("remote exec exit code = %v, want exit 7 (stdout=%q stderr=%q)", execErr, execOut, execErrOut)
	}
	if strings.Contains(execErrOut, "sublet: exit status") {
		t.Fatalf("remote exec printed duplicate exit status line on stderr: %q", execErrOut)
	}

	// logs --json snapshot + logs -f --json streaming & orphan-prevention test:
	// verify remote snapshot parses cleanly as JSONL, and `-f --json` with closed /dev/null stdin
	// streams valid JSONL, stays running, and exits promptly with zero lingering remote process on cancel.
	logsSnapJSON, _ := mustRemote("", "logs", "-a", testAppName, "--lines", "10", "--json")
	snapLines := strings.Split(strings.TrimSpace(logsSnapJSON), "\n")
	if len(snapLines) == 0 || strings.TrimSpace(logsSnapJSON) == "" {
		t.Fatalf("expected non-empty remote logs --json output, got %q", logsSnapJSON)
	}
	for _, ln := range snapLines {
		var rec telemetry.LogRecord
		if err := json.Unmarshal([]byte(ln), &rec); err != nil {
			t.Fatalf("remote logs --json emitted invalid JSONL line %q: %v", ln, err)
		}
		if rec.Timestamp == "" || rec.Stream == "" || !strings.HasPrefix(rec.Service, "web-") {
			t.Fatalf("remote logs --json record missing fields: %+v", rec)
		}
	}

	logCtx, logCancel := context.WithCancel(t.Context())
	logArgs := append([]string{"-H", vm.host}, vm.portFlags()...)
	logArgs = append(logArgs, "logs", "-f", "-a", testAppName, "--lines", "1", "--json")
	logCmd := exec.CommandContext(logCtx, bin, logArgs...)
	logCmd.Stdin = nil // /dev/null
	var followBuf bytes.Buffer
	logCmd.Stdout = &followBuf
	if err := logCmd.Start(); err != nil {
		t.Fatalf("start remote logs -f --json: %v", err)
	}
	logDone := make(chan error, 1)
	go func() { logDone <- logCmd.Wait() }()
	// Must stay alive for at least 1.5s despite /dev/null local stdin.
	select {
	case err := <-logDone:
		t.Fatalf("remote logs -f --json exited prematurely with /dev/null stdin: %v", err)
	case <-time.After(1500 * time.Millisecond):
	}
	logCancel()
	<-logDone
	for ln := range strings.SplitSeq(strings.TrimSpace(followBuf.String()), "\n") {
		if strings.TrimSpace(ln) == "" {
			continue
		}
		var rec telemetry.LogRecord
		if err := json.Unmarshal([]byte(ln), &rec); err != nil {
			t.Fatalf("remote logs -f --json emitted invalid JSONL line %q: %v", ln, err)
		}
		if rec.Timestamp == "" || rec.Stream == "" || !strings.HasPrefix(rec.Service, "web-") {
			t.Fatalf("remote logs -f --json record missing fields: %+v", rec)
		}
	}

	var lingering string
	for range 20 {
		lingering = strings.TrimSpace(vm.runSSH(t, "sublet-runtime", "sh", "-c",
			fmt.Sprintf(`pgrep -af 'sublet.*logs.*%s' || true`, testAppName)))
		if lingering == "" {
			break
		}
		time.Sleep(250 * time.Millisecond)
	}
	if lingering != "" {
		t.Fatalf("lingering remote sublet logs process after client cancel:\n%s", lingering)
	}

	// rm --purge-data --yes over SSH removes the app cleanly.
	rmOut, rmErr := mustRemote("", "rm", "--purge-data", "--yes", testAppName)
	if !strings.Contains(rmOut, "data purged") || !strings.Contains(rmErr, "sublet: target "+vm.host) {
		t.Fatalf("unexpected remote rm output: stdout=%q stderr=%q", rmOut, rmErr)
	}
}

func TestClientRemoteRegistryLogoutPropagatesError(t *testing.T) {
	vm := loadVMTarget(t)
	remoteVer := detectRemoteVersion(t, vm)
	bin := buildLocalClientBinary(t, remoteVer)

	// Logging out of a non-existent dummy registry is non-destructive and verifies
	// the client invokes `sublet registry logout --host=` over SSH and propagates remote errors.
	args := append([]string{"registry", "logout", "--host", vm.host, "not-logged-in.sublet.test"}, vm.portFlags()...)
	stdout, stderr, err := runSublet(t, bin, nil, args...)
	if err == nil {
		t.Fatalf("expected remote registry logout of unauthenticated host to return an error (stdout=%q stderr=%q)", stdout, stderr)
	}
	combined := stdout + stderr
	if !strings.Contains(combined, "sublet-builder@") && !strings.Contains(combined, "sublet-runtime@") && !strings.Contains(combined, "not-logged-in.sublet.test") {
		t.Errorf("expected remote registry logout error to reference target account or registry, got:\n%s", combined)
	}
}
