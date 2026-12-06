//go:build linux && podman

package podman_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/benalbrecht/sublet/internal/quadlet"
	"github.com/benalbrecht/sublet/internal/subid"
)

func worldReadableTempDir(t *testing.T, prefix string) string {
	t.Helper()
	dir, err := os.MkdirTemp("", prefix)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

func buildSubletBinary(t *testing.T) string {
	t.Helper()
	dir := worldReadableTempDir(t, "sublet-bin-*")
	bin := filepath.Join(dir, "sublet")
	cmd := exec.CommandContext(t.Context(), "go", "build", "-o", bin, "../../cmd/sublet")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build sublet binary: %v\n%s", err, out)
	}
	if err := os.Chmod(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	return bin
}

func runAs(t *testing.T, user string, stdin string, args ...string) string {
	t.Helper()
	full := append([]string{"-n", "-H", "-u", user, "--"}, args...)
	cmd := exec.CommandContext(t.Context(), "sudo", full...)
	cmd.Dir = "/tmp"
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("sudo -u %s %v failed: %v\nstdout: %s\nstderr: %s", user, args, err, stdout.String(), stderr.String())
	}
	return stdout.String()
}

func runAsBestEffort(user string, args ...string) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	full := append([]string{"-n", "-H", "-u", user, "--"}, args...)
	cmd := exec.CommandContext(ctx, "sudo", full...)
	cmd.Dir = "/tmp"
	_ = cmd.Run()
}

func buildScratchGoFixture(t *testing.T, mainGo, dockerfile string) string {
	t.Helper()
	dir := worldReadableTempDir(t, "sublet-src-*")
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte(mainGo), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), "go", "build", "-o", filepath.Join(dir, "app"), filepath.Join(dir, "main.go"))
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("compile fixture binary: %v\n%s", err, out)
	}
	if err := os.Chmod(filepath.Join(dir, "app"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte(dockerfile), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func traefikClient(host string) *http.Client {
	dialer := &net.Dialer{Timeout: 2 * time.Second}
	return &http.Client{
		Timeout: 3 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true, ServerName: host},
			DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
				return dialer.DialContext(ctx, network, "127.0.0.1:443")
			},
		},
	}
}

func buildAndStage(t *testing.T, subletBin, app, tag, srcDir string) (image, stageName string) {
	t.Helper()
	out := runAs(t, "sublet-builder", "", subletBin, "_build", "--app", app, "--tag", tag, "--src", srcDir)
	var bres struct {
		Image     string `json:"image"`
		StageName string `json:"stage_name"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &bres); err != nil {
		t.Fatalf("parse _build output: %v (%s)", err, out)
	}
	if bres.Image == "" || bres.StageName == "" {
		t.Fatalf("incomplete _build output: %s", out)
	}
	t.Cleanup(func() {
		runAsBestEffort("sublet-builder", subletBin, "_build", "--cleanup", bres.StageName)
	})
	return bres.Image, bres.StageName
}

func cleanupApp(subletBin, app string, tags ...string) {
	runAsBestEffort("sublet-runtime", subletBin, "rm", "--purge-data", "--yes", app)
	for _, tag := range tags {
		img := fmt.Sprintf("localhost/sublet-%s:%s", app, tag)
		runAsBestEffort("sublet-runtime", "bash", "-c", fmt.Sprintf("export XDG_RUNTIME_DIR=/run/user/$(id -u); podman rmi -f %s", img))
		runAsBestEffort("sublet-builder", "bash", "-c", fmt.Sprintf("export XDG_RUNTIME_DIR=/run/user/$(id -u); podman rmi -f %s", img))
	}
	_ = exec.Command("sudo", "-n", "rm", "-rf", filepath.Join("/var/lib/sublet/telemetry/apps", app)).Run()
}

func TestHitlessBlueGreenCutoverAndRebootSafety(t *testing.T) {
	subletBin := buildSubletBinary(t)
	const app = "t2bg"
	const host = "t2bg.sublet.test"
	cleanupApp(subletBin, app, "v1", "v2")
	t.Cleanup(func() { cleanupApp(subletBin, app, "v1", "v2") })

	srcDir := buildScratchGoFixture(t, `package main
import (
	"fmt"
	"net/http"
	"os"
)
func main() {
	ver := os.Getenv("APP_VER")
	http.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprintln(w, "ok") })
	http.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, ver) })
	_ = http.ListenAndServe(":3000", nil)
}
`, "FROM scratch\nCOPY app /app\nENTRYPOINT [\"/app\"]\n")

	manifestFor := func(ver string) string {
		return fmt.Sprintf(`
app = %q
domains = [%q]
[env]
APP_VER = %q
[deploy]
strategy = "blue-green"
[web]
port = 3000
healthcheck = "/healthz"
`, app, host, ver)
	}

	// Build & deploy v1 (blue).
	imgV1, stageV1 := buildAndStage(t, subletBin, app, "v1", srcDir)
	runAs(t, "sublet-runtime", manifestFor("v1"), subletBin, "_server", "deploy", "--app", app, "--stage", stageV1, "--image", imgV1, "--git-sha", "v1")
	runAs(t, "sublet-builder", "", subletBin, "_build", "--cleanup", stageV1)

	client := traefikClient(host)
	// Wait briefly for initial route to register in Traefik.
	var body1 string
	for range 20 {
		resp, err := client.Get("https://" + host + "/")
		if err == nil {
			b, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK && string(b) == "v1" {
				body1 = string(b)
				break
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	if body1 != "v1" {
		t.Fatalf("expected v1 through Traefik, got %q", body1)
	}

	// Sustain continuous HTTPS requests during blue -> green cutover and assert 0 failures.
	var (
		probing  atomic.Bool
		reqTotal atomic.Int64
		reqFails atomic.Int64
		seenV2   atomic.Bool
		wg       sync.WaitGroup
	)
	probing.Store(true)
	wg.Go(func() {
		for probing.Load() {
			reqTotal.Add(1)
			resp, err := client.Get("https://" + host + "/")
			if err != nil {
				reqFails.Add(1)
				continue
			}
			b, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK || (string(b) != "v1" && string(b) != "v2") {
				reqFails.Add(1)
			} else if string(b) == "v2" {
				seenV2.Store(true)
			}
			time.Sleep(25 * time.Millisecond)
		}
	})

	imgV2, stageV2 := buildAndStage(t, subletBin, app, "v2", srcDir)
	runAs(t, "sublet-runtime", manifestFor("v2"), subletBin, "_server", "deploy", "--app", app, "--stage", stageV2, "--image", imgV2, "--git-sha", "v2")
	runAs(t, "sublet-builder", "", subletBin, "_build", "--cleanup", stageV2)
	time.Sleep(150 * time.Millisecond)
	probing.Store(false)
	wg.Wait()

	if reqFails.Load() > 0 {
		t.Fatalf("hitless cutover failed: %d/%d requests failed during v1->v2 switch", reqFails.Load(), reqTotal.Load())
	}
	if !seenV2.Load() {
		t.Fatalf("never observed v2 response across %d requests after cutover", reqTotal.Load())
	}

	// Reboot safety: only web-green Quadlet remains on disk and carries [Install].
	unitDir := "/var/lib/sublet/runtime/.config/containers/systemd"
	unitList := runAs(t, "sublet-runtime", "", "ls", unitDir)
	if strings.Contains(unitList, "app_"+app+"_web-blue.container") {
		t.Fatalf("old blue slot unit left behind:\n%s", unitList)
	}
	if !strings.Contains(unitList, "app_"+app+"_web-green.container") {
		t.Fatalf("active green slot unit missing:\n%s", unitList)
	}
	greenUnit := runAs(t, "sublet-runtime", "", "cat", filepath.Join(unitDir, "app_"+app+"_web-green.container"))
	if !strings.Contains(greenUnit, "[Install]") || !strings.Contains(greenUnit, "WantedBy=default.target") {
		t.Fatalf("active green slot unit missing [Install] WantedBy=default.target:\n%s", greenUnit)
	}
}

func readAppUIDOffset(t *testing.T, app string) int {
	t.Helper()
	raw := runAs(t, "sublet-runtime", "", "cat", filepath.Join("/var/lib/sublet/apps", app, "meta.toml"))
	for line := range strings.SplitSeq(raw, "\n") {
		line = strings.TrimSpace(line)
		if rest, ok := strings.CutPrefix(line, "uid_offset"); ok {
			if _, val, ok := strings.Cut(rest, "="); ok {
				if n, err := strconv.Atoi(strings.TrimSpace(val)); err == nil && n > 0 {
					return n
				}
			}
		}
	}
	t.Fatalf("could not parse uid_offset from meta.toml for %s:\n%s", app, raw)
	return 0
}

func TestNonRootVolumeOwnershipAcrossRedeploy(t *testing.T) {
	subletBin := buildSubletBinary(t)
	const app = "t2vol"
	const host = "t2vol.sublet.test"
	cleanupApp(subletBin, app, "v1", "v2")
	t.Cleanup(func() { cleanupApp(subletBin, app, "v1", "v2") })

	srcDir := buildScratchGoFixture(t, `package main
import (
	"fmt"
	"net/http"
	"os"
)
func main() {
	if _, err := os.Stat("/data/marker.txt"); os.IsNotExist(err) {
		if err := os.WriteFile("/data/marker.txt", []byte("written-by-"+os.Getenv("APP_VER")), 0o600); err != nil {
			panic(err)
		}
	}
	http.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprintln(w, "ok") })
	http.HandleFunc("/marker", func(w http.ResponseWriter, _ *http.Request) {
		b, err := os.ReadFile("/data/marker.txt")
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		_, _ = w.Write(b)
	})
	_ = http.ListenAndServe(":3000", nil)
}
`, "FROM scratch\nCOPY app /app\nUSER 1000:1000\nENTRYPOINT [\"/app\"]\n")

	manifestFor := func(ver string) string {
		return fmt.Sprintf(`
app = %q
domains = [%q]
[env]
APP_VER = %q
[web]
port = 3000
healthcheck = "/healthz"
volumes = ["data:/data"]
`, app, host, ver)
	}

	imgV1, stageV1 := buildAndStage(t, subletBin, app, "v1", srcDir)
	runAs(t, "sublet-runtime", manifestFor("v1"), subletBin, "_server", "deploy", "--app", app, "--stage", stageV1, "--image", imgV1)
	runAs(t, "sublet-builder", "", subletBin, "_build", "--cleanup", stageV1)

	// Redeploy v2 and verify non-root UID 1000 reads persisted marker written by v1.
	imgV2, stageV2 := buildAndStage(t, subletBin, app, "v2", srcDir)
	runAs(t, "sublet-runtime", manifestFor("v2"), subletBin, "_server", "deploy", "--app", app, "--stage", stageV2, "--image", imgV2)
	runAs(t, "sublet-builder", "", subletBin, "_build", "--cleanup", stageV2)

	client := traefikClient(host)
	var got string
	for range 15 {
		resp, err := client.Get("https://" + host + "/marker")
		if err == nil {
			b, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				got = string(b)
				break
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	if got != "written-by-v1" {
		t.Fatalf("persisted volume marker = %q, want %q", got, "written-by-v1")
	}

	// Verify host-side ownership of the non-root volume file matches subuidStart+(uid_offset-1)+1000.
	uidOffset := readAppUIDOffset(t, app)
	subUIDStart, subGIDStart, ok := subid.LookupUserStarts("sublet-runtime")
	if !ok {
		t.Fatal("could not resolve /etc/subuid and /etc/subgid starts for sublet-runtime")
	}
	wantHostUID, okUID := subid.HostID(subUIDStart, uidOffset, 1000)
	wantHostGID, okGID := subid.HostID(subGIDStart, uidOffset, 1000)
	if !okUID || !okGID {
		t.Fatalf("failed to compute host UID/GID for offset=%d", uidOffset)
	}
	statOut, err := exec.CommandContext(t.Context(), "sudo", "-n", "stat", "-c", "%u:%g", filepath.Join("/var/lib/sublet/apps", app, "volumes/data/marker.txt")).CombinedOutput()
	if err != nil {
		t.Fatalf("stat host volume marker: %v (%s)", err, statOut)
	}
	wantOwner := fmt.Sprintf("%d:%d", wantHostUID, wantHostGID)
	if strings.TrimSpace(string(statOut)) != wantOwner {
		t.Fatalf("host volume marker owner = %q, want %q (subuid=%d subgid=%d offset=%d)", strings.TrimSpace(string(statOut)), wantOwner, subUIDStart, subGIDStart, uidOffset)
	}

	// Explicitly verify `sublet rm --purge-data` cleanly deletes UID-shifted 0700 volumes.
	runAs(t, "sublet-runtime", "", subletBin, "rm", "--purge-data", "--yes", app)
	if out := runAs(t, "sublet-runtime", "", "bash", "-c", fmt.Sprintf("test -e /var/lib/sublet/apps/%s && echo exists || echo gone", app)); strings.TrimSpace(out) != "gone" {
		t.Fatalf("expected /var/lib/sublet/apps/%s purged after rm --purge-data, got %q", app, strings.TrimSpace(out))
	}
}

func TestBlueGreenSecretRotationAndPruning(t *testing.T) {
	subletBin := buildSubletBinary(t)
	const app = "t2sec"
	const host = "t2sec.sublet.test"
	cleanupApp(subletBin, app, "v1", "v2")
	t.Cleanup(func() { cleanupApp(subletBin, app, "v1", "v2") })

	srcDir := buildScratchGoFixture(t, `package main
import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"os"
)
func main() {
	sum := sha256.Sum256([]byte(os.Getenv("API_KEY")))
	digest := hex.EncodeToString(sum[:8])
	http.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprintln(w, "ok") })
	http.HandleFunc("/digest", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, digest) })
	_ = http.ListenAndServe(":3000", nil)
}
`, "FROM scratch\nCOPY app /app\nENTRYPOINT [\"/app\"]\n")

	manifestRaw := fmt.Sprintf(`
app = %q
domains = [%q]
[web]
port = 3000
healthcheck = "/healthz"
`, app, host)

	hash8 := func(s string) string {
		sum := sha256.Sum256([]byte(s))
		return hex.EncodeToString(sum[:8])
	}

	runAs(t, "sublet-runtime", "", subletBin, "secret", "set", app, "API_KEY=secret-one")
	imgV1, stageV1 := buildAndStage(t, subletBin, app, "v1", srcDir)
	runAs(t, "sublet-runtime", manifestRaw, subletBin, "_server", "deploy", "--app", app, "--stage", stageV1, "--image", imgV1)
	runAs(t, "sublet-builder", "", subletBin, "_build", "--cleanup", stageV1)

	// Rotate secret and deploy v2.
	runAs(t, "sublet-runtime", "", subletBin, "secret", "set", app, "API_KEY=secret-two")
	imgV2, stageV2 := buildAndStage(t, subletBin, app, "v2", srcDir)
	runAs(t, "sublet-runtime", manifestRaw, subletBin, "_server", "deploy", "--app", app, "--stage", stageV2, "--image", imgV2)
	runAs(t, "sublet-builder", "", subletBin, "_build", "--cleanup", stageV2)

	client := traefikClient(host)
	want := hash8("secret-two")
	var got string
	for range 15 {
		resp, err := client.Get("https://" + host + "/digest")
		if err == nil {
			b, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK && string(b) == want {
				got = string(b)
				break
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	if got != want {
		t.Fatalf("secret digest = %q, want %q", got, want)
	}

	// Verify old secret version was pruned from podman secret ls.
	secList := runAs(t, "sublet-runtime", "", "bash", "-c", "export XDG_RUNTIME_DIR=/run/user/$(id -u); podman secret ls --format '{{.Name}}'")
	var matching []string
	for line := range strings.SplitSeq(strings.TrimSpace(secList), "\n") {
		if strings.HasPrefix(line, app+"_") {
			matching = append(matching, line)
		}
	}
	if len(matching) != 1 {
		t.Fatalf("expected exactly 1 active secret for %s after rotation+prune, got %v", app, matching)
	}
}

func TestRollbackMaintenanceAndStopStartLive(t *testing.T) {
	subletBin := buildSubletBinary(t)
	const app = "t2life"
	const host = "t2life.sublet.test"
	cleanupApp(subletBin, app, "v1", "v2")
	t.Cleanup(func() { cleanupApp(subletBin, app, "v1", "v2") })

	srcDir := buildScratchGoFixture(t, `package main
import (
	"fmt"
	"net/http"
	"os"
)
func main() {
	ver := os.Getenv("APP_VER")
	http.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprintln(w, "ok") })
	http.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, ver) })
	_ = http.ListenAndServe(":3000", nil)
}
`, "FROM scratch\nCOPY app /app\nENTRYPOINT [\"/app\"]\n")

	manifestFor := func(ver string) string {
		return fmt.Sprintf("app = %q\ndomains = [%q]\n[env]\nAPP_VER = %q\n[web]\nport = 3000\nhealthcheck = \"/healthz\"\n", app, host, ver)
	}

	imgV1, stageV1 := buildAndStage(t, subletBin, app, "v1", srcDir)
	runAs(t, "sublet-runtime", manifestFor("v1"), subletBin, "_server", "deploy", "--app", app, "--stage", stageV1, "--image", imgV1, "--git-sha", "v1")
	runAs(t, "sublet-builder", "", subletBin, "_build", "--cleanup", stageV1)

	imgV2, stageV2 := buildAndStage(t, subletBin, app, "v2", srcDir)
	runAs(t, "sublet-runtime", manifestFor("v2"), subletBin, "_server", "deploy", "--app", app, "--stage", stageV2, "--image", imgV2, "--git-sha", "v2")
	runAs(t, "sublet-builder", "", subletBin, "_build", "--cleanup", stageV2)

	client := traefikClient(host)
	waitStatusBody := func(wantStatus int, wantBody string) {
		t.Helper()
		var lastStatus int
		var lastBody string
		for range 25 {
			resp, err := client.Get("https://" + host + "/")
			if err == nil {
				b, _ := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				lastStatus, lastBody = resp.StatusCode, string(b)
				if lastStatus == wantStatus && (wantBody == "" || lastBody == wantBody) {
					return
				}
			}
			time.Sleep(100 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for status=%d body=%q (last: status=%d body=%q)", wantStatus, wantBody, lastStatus, lastBody)
	}

	waitStatusBody(http.StatusOK, "v2")

	// Maintenance ON -> 503; Maintenance OFF -> 200 v2.
	runAs(t, "sublet-runtime", "", subletBin, "maintenance", app, "on")
	waitStatusBody(http.StatusServiceUnavailable, "")
	runAs(t, "sublet-runtime", "", subletBin, "maintenance", app, "off")
	waitStatusBody(http.StatusOK, "v2")

	// Rollback restores v1 cleanly.
	runAs(t, "sublet-runtime", "", subletBin, "rollback", app)
	waitStatusBody(http.StatusOK, "v1")

	// Stop -> 404 (route removed) and [Install] stripped; Start -> 200 v1 and [Install] restored.
	unitPath := filepath.Join("/var/lib/sublet/runtime/.config/containers/systemd", "app_"+app+"_web-blue.container")
	runAs(t, "sublet-runtime", "", subletBin, "stop", app)
	waitStatusBody(http.StatusNotFound, "")
	stoppedUnit := runAs(t, "sublet-runtime", "", "cat", unitPath)
	if strings.Contains(stoppedUnit, "[Install]") {
		t.Fatalf("stopped web unit must not contain [Install]:\n%s", stoppedUnit)
	}
	runAs(t, "sublet-runtime", "", subletBin, "start", app)
	waitStatusBody(http.StatusOK, "v1")
	startedUnit := runAs(t, "sublet-runtime", "", "cat", unitPath)
	if !strings.Contains(startedUnit, "[Install]") {
		t.Fatalf("restarted web unit missing [Install]:\n%s", startedUnit)
	}
}

func TestComposeEntrypointAndCommandArgv(t *testing.T) {
	subletBin := buildSubletBinary(t)
	const app = "t2argv"
	const host = "t2argv.sublet.test"
	cleanupApp(subletBin, app, "v1")
	t.Cleanup(func() { cleanupApp(subletBin, app, "v1") })

	// Fixture image defines BOTH ENTRYPOINT and CMD, and serves os.Args joined by "|" on GET /
	// while listening on the auto-injected PORT env var.
	srcDir := buildScratchGoFixture(t, `package main
import (
	"fmt"
	"net/http"
	"os"
	"strings"
)
func main() {
	port := os.Getenv("PORT")
	if port == "" {
		port = "9999"
	}
	argv := strings.Join(os.Args, "|")
	http.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprintln(w, "ok") })
	http.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, argv) })
	_ = http.ListenAndServe(":"+port, nil)
}
`, "FROM scratch\nCOPY app /ep\nCOPY app /cmd\nENTRYPOINT [\"/ep\", \"img-ep\"]\nCMD [\"img-cmd\"]\n")

	img, stage := buildAndStage(t, subletBin, app, "v1", srcDir)
	t.Cleanup(func() {
		runAsBestEffort("sublet-builder", subletBin, "_build", "--cleanup", stage)
	})

	client := traefikClient(host)
	waitArgv := func(want string) {
		t.Helper()
		var last string
		for range 30 {
			resp, err := client.Get("https://" + host + "/")
			if err == nil {
				b, _ := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				if resp.StatusCode == http.StatusOK && string(b) == want {
					return
				}
				last = fmt.Sprintf("status=%d body=%q", resp.StatusCode, string(b))
			} else {
				last = err.Error()
			}
			time.Sleep(100 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for argv %q (last: %s)", want, last)
	}

	deployCase := func(name, webBlock, wantArgv string, pullStage bool) {
		t.Helper()
		manifest := fmt.Sprintf("app = %q\ndomains = [%q]\n[web]\nport = 3000\nhealthcheck = \"/healthz\"\n%s\n", app, host, webBlock)
		args := []string{subletBin, "_server", "deploy", "--app", app, "--image", img, "--local", "--git-sha", "v1"}
		if pullStage {
			args = []string{subletBin, "_server", "deploy", "--app", app, "--stage", stage, "--image", img, "--git-sha", "v1"}
		}
		runAs(t, "sublet-runtime", manifest, args...)
		t.Logf("case %s: expecting argv %q", name, wantArgv)
		waitArgv(wantArgv)
	}

	// 1. Omitted entrypoint + explicit command: preserves image ENTRYPOINT, replaces CMD.
	deployCase("omitted-entrypoint-with-command", `command = ["/cmd", "arg1"]`, "/ep|img-ep|/cmd|arg1", true)
	runAs(t, "sublet-builder", "", subletBin, "_build", "--cleanup", stage)

	// 2. Explicit entrypoint = "" with the SAME command constant: clears ENTRYPOINT, runs command directly.
	deployCase("cleared-entrypoint-with-same-command", "entrypoint = \"\"\ncommand = [\"/cmd\", \"arg1\"]", "/cmd|arg1", false)

	// 3. Entrypoint-only (no command): overrides ENTRYPOINT and clears image CMD (img-cmd NOT appended).
	deployCase("entrypoint-only", `entrypoint = ["/cmd", "custom-ep"]`, "/cmd|custom-ep", false)
}

func TestGeneratedSystemdUnitMatchesManifestIntent(t *testing.T) {
	subletBin := buildSubletBinary(t)
	const app = "t2gen"
	const host = "t2gen.sublet.test"
	cleanupApp(subletBin, app, "v1")
	t.Cleanup(func() { cleanupApp(subletBin, app, "v1") })

	srcDir := buildScratchGoFixture(t, `package main
import (
	"fmt"
	"net/http"
)
func main() {
	http.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprintln(w, "ok") })
	http.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, "ok") })
	_ = http.ListenAndServe(":3000", nil)
}
`, "FROM scratch\nCOPY app /app\nENTRYPOINT [\"/app\"]\n")

	manifest := fmt.Sprintf(`app = %q
domains = [%q]
[web]
port = 3000
healthcheck = "/healthz"
entrypoint = ["/app", "--ep-flag"]
command = ["--cmd-arg", "hello world"]
`, app, host)

	img, stage := buildAndStage(t, subletBin, app, "v1", srcDir)
	t.Cleanup(func() {
		runAsBestEffort("sublet-builder", subletBin, "_build", "--cleanup", stage)
	})
	runAs(t, "sublet-runtime", manifest, subletBin, "_server", "deploy", "--app", app, "--stage", stage, "--image", img, "--git-sha", "v1")
	runAs(t, "sublet-builder", "", subletBin, "_build", "--cleanup", stage)

	metaRaw := runAs(t, "sublet-runtime", "", "cat", filepath.Join("/var/lib/sublet/apps", app, "meta.toml"))
	var uidOffset, portA, portB int
	var activeSlot string
	for line := range strings.SplitSeq(metaRaw, "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.Trim(strings.TrimSpace(v), `"`)
		switch k {
		case "uid_offset":
			_, _ = fmt.Sscanf(v, "%d", &uidOffset)
		case "port_a":
			_, _ = fmt.Sscanf(v, "%d", &portA)
		case "port_b":
			_, _ = fmt.Sscanf(v, "%d", &portB)
		case "active_slot":
			activeSlot = v
		}
	}
	if uidOffset < 1 || activeSlot == "" {
		t.Fatalf("failed to parse meta.toml:\n%s", metaRaw)
	}
	activePort := portA
	if activeSlot == "green" {
		activePort = portB
	}

	runtimeUID := strings.TrimSpace(runAs(t, "sublet-runtime", "", "id", "-u"))
	svcName := fmt.Sprintf("app_%s_web-%s.service", app, activeSlot)
	unitOut := runAs(t, "sublet-runtime", "", "env",
		"XDG_RUNTIME_DIR=/run/user/"+runtimeUID,
		"DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/"+runtimeUID+"/bus",
		"systemctl", "--user", "cat", svcName,
	)

	var execStart string
	for line := range strings.SplitSeq(unitOut, "\n") {
		if val, ok := strings.CutPrefix(strings.TrimSpace(line), "ExecStart="); ok {
			execStart = val
			break
		}
	}
	if execStart == "" {
		t.Fatalf("missing ExecStart= in generated service %s:\n%s", svcName, unitOut)
	}

	// Podman 5.4 quotes a space as "hello world". Podman 5.6+ writes
	// "hello\x20world". Both decode to the same argv.
	args, err := quadlet.ParseExecArgv(execStart)
	if err != nil {
		t.Fatalf("parse generated %s ExecStart: %v\n%s", svcName, err, execStart)
	}
	wantUIDMap := fmt.Sprintf("0:%d:65536", uidOffset)
	wantPublish := fmt.Sprintf("127.0.0.1:%d:3000", activePort)
	for _, want := range [][]string{
		{"--uidmap", wantUIDMap},
		{"--gidmap", wantUIDMap},
		{"--publish", wantPublish},
		{"--security-opt=no-new-privileges"},
		{"--entrypoint", `["/app","--ep-flag"]`},
		{img, "--cmd-arg", "hello world"},
	} {
		if !execArgvHas(args, want...) {
			t.Fatalf("generated %s ExecStart argv missing %q:\n%s\nargv: %#v", svcName, want, execStart, args)
		}
	}
}

func execArgvHas(args []string, seq ...string) bool {
	if len(seq) == 0 || len(seq) > len(args) {
		return false
	}
	for i := range len(args) - len(seq) + 1 {
		if slices.Equal(args[i:i+len(seq)], seq) {
			return true
		}
	}
	return false
}

func TestEgressApplyAndRedeploy(t *testing.T) {
	if out, err := exec.CommandContext(t.Context(), "systemctl", "is-active", "sublet-egress.service").CombinedOutput(); err != nil || strings.TrimSpace(string(out)) != "active" {
		t.Skipf("sublet-egress.service not active (state=%q err=%v)", strings.TrimSpace(string(out)), err)
	}

	subletBin := buildSubletBinary(t)
	const (
		appA  = "t2egap"
		hostA = "t2egap.sublet.test"
		appB  = "t2egoff"
		hostB = "t2egoff.sublet.test"
	)
	cleanupApp(subletBin, appA, "v1")
	cleanupApp(subletBin, appB, "v1")
	t.Cleanup(func() {
		cleanupApp(subletBin, appA, "v1")
		cleanupApp(subletBin, appB, "v1")
	})

	startBannerTCP := func(banner string) string {
		t.Helper()
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen TCP: %v", err)
		}
		t.Cleanup(func() { _ = ln.Close() })
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				go func(conn net.Conn) {
					defer conn.Close()
					_, _ = io.WriteString(conn, banner)
				}(c)
			}
		}()
		return ln.Addr().String()
	}
	addrA := startBannerTCP("banner-a")
	addrB := startBannerTCP("banner-b")

	const cfgPath = "/etc/sublet/egress.toml"
	origCfg, origErr := exec.CommandContext(t.Context(), "sudo", "-n", "cat", cfgPath).Output()
	writeAndReloadEgress := func(body string) {
		t.Helper()
		writeCmd := exec.CommandContext(t.Context(), "sudo", "-n", "tee", cfgPath)
		writeCmd.Stdin = strings.NewReader(body)
		if out, err := writeCmd.CombinedOutput(); err != nil {
			t.Fatalf("write %s: %v\n%s", cfgPath, err, out)
		}
		for _, args := range [][]string{
			{"chown", "root:sublet-egress", cfgPath},
			{"chmod", "0640", cfgPath},
			{"systemctl", "reload", "sublet-egress.service"},
		} {
			if out, err := exec.CommandContext(t.Context(), "sudo", append([]string{"-n"}, args...)...).CombinedOutput(); err != nil {
				t.Fatalf("sudo %v: %v\n%s", args, err, out)
			}
		}
	}
	t.Cleanup(func() {
		if origErr == nil {
			cmd := exec.Command("sudo", "-n", "tee", cfgPath)
			cmd.Stdin = bytes.NewReader(origCfg)
			_ = cmd.Run()
			_ = exec.Command("sudo", "-n", "chown", "root:sublet-egress", cfgPath).Run()
			_ = exec.Command("sudo", "-n", "chmod", "0640", cfgPath).Run()
			_ = exec.Command("sudo", "-n", "systemctl", "reload", "sublet-egress.service").Run()
		}
	})

	// Configure service A for appA only; appB starts without egress.
	cfg1 := fmt.Sprintf(`
[services.svca]
target     = %q
alias      = "svca"
port       = 5432
allow_apps = [%q]
`, addrA, appA)
	writeAndReloadEgress(cfg1)

	srcDir := buildScratchGoFixture(t, `package main
import (
	"fmt"
	"io"
	"net"
	"net/http"
	"time"
)
func main() {
	http.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprintln(w, "ok") })
	http.HandleFunc("/dial", func(w http.ResponseWriter, r *http.Request) {
		addr := r.URL.Query().Get("addr")
		c, err := net.DialTimeout("tcp", addr, 2*time.Second)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer c.Close()
		_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
		b, err := io.ReadAll(c)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		fmt.Fprint(w, string(b))
	})
	_ = http.ListenAndServe(":3000", nil)
}
`, "FROM scratch\nCOPY app /app\nENTRYPOINT [\"/app\"]\n")

	deployApp := func(app, host string) {
		t.Helper()
		img, stage := buildAndStage(t, subletBin, app, "v1", srcDir)
		manifest := fmt.Sprintf("app = %q\ndomains = [%q]\n[web]\nport = 3000\nhealthcheck = \"/healthz\"\n", app, host)
		runAs(t, "sublet-runtime", manifest, subletBin, "_server", "deploy", "--app", app, "--stage", stage, "--image", img, "--git-sha", "v1")
		runAs(t, "sublet-builder", "", subletBin, "_build", "--cleanup", stage)
	}

	deployApp(appA, hostA)
	deployApp(appB, hostB)

	dialViaWeb := func(host, target string) (int, string) {
		t.Helper()
		client := traefikClient(host)
		var lastStatus int
		var lastBody string
		for range 20 {
			resp, err := client.Get("https://" + host + "/dial?addr=" + target)
			if err == nil {
				b, _ := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				lastStatus, lastBody = resp.StatusCode, string(b)
				if resp.StatusCode == http.StatusOK {
					return lastStatus, lastBody
				}
			}
			time.Sleep(150 * time.Millisecond)
		}
		return lastStatus, lastBody
	}

	if code, body := dialViaWeb(hostA, "svca:5432"); code != http.StatusOK || body != "banner-a" {
		t.Fatalf("initial svca dial: status=%d body=%q", code, body)
	}

	runtimeUID := strings.TrimSpace(runAs(t, "sublet-runtime", "", "id", "-u"))
	inspectWebID := func(app string) string {
		t.Helper()
		return strings.TrimSpace(runAs(t, "sublet-runtime", "", "env",
			"XDG_RUNTIME_DIR=/run/user/"+runtimeUID,
			"podman", "inspect", "--format", "{{.Id}}", "systemd-app_"+app+"_web-blue",
		))
	}
	webIDBefore := inspectWebID(appA)

	// Add svcb to appA and svca to appB, reload daemon.
	cfg2 := fmt.Sprintf(`
[services.svca]
target     = %q
alias      = "svca"
port       = 5432
allow_apps = [%q, %q]

[services.svcb]
target     = %q
alias      = "svcb"
port       = 6379
allow_apps = [%q]
`, addrA, appA, appB, addrB, appA)
	writeAndReloadEgress(cfg2)

	// appA: egress apply updates sidecar without restarting web container.
	runAs(t, "sublet-runtime", "", subletBin, "egress", "apply", appA)
	if webIDAfter := inspectWebID(appA); webIDAfter != webIDBefore {
		t.Fatalf("web container restarted during egress apply: before=%s after=%s", webIDBefore, webIDAfter)
	}
	if code, body := dialViaWeb(hostA, "svcb:6379"); code != http.StatusOK || body != "banner-b" {
		t.Fatalf("svcb dial after egress apply: status=%d body=%q", code, body)
	}

	// Remove svcb from appA -> egress apply drops alias.
	cfg3 := fmt.Sprintf(`
[services.svca]
target     = %q
alias      = "svca"
port       = 5432
allow_apps = [%q, %q]
`, addrA, appA, appB)
	writeAndReloadEgress(cfg3)
	runAs(t, "sublet-runtime", "", subletBin, "egress", "apply", appA)
	if webIDAfter := inspectWebID(appA); webIDAfter != webIDBefore {
		t.Fatalf("web container restarted on alias removal: before=%s after=%s", webIDBefore, webIDAfter)
	}
	if code, body := dialViaWeb(hostA, "svcb:6379"); code == http.StatusOK {
		t.Fatalf("expected svcb to fail after removal, got 200 %q", body)
	}

	// appB (non-egress -> egress): egress apply must refuse, redeploy must succeed.
	refuseCmd := exec.CommandContext(t.Context(), "sudo", "-n", "-H", "-u", "sublet-runtime", "--", subletBin, "egress", "apply", appB)
	refuseCmd.Dir = "/tmp"
	refuseOut, refuseErr := refuseCmd.CombinedOutput()
	if refuseErr == nil || !strings.Contains(string(refuseOut), "sublet redeploy "+appB) {
		t.Fatalf("expected egress apply refusal for %s with redeploy hint, got err=%v out=%s", appB, refuseErr, refuseOut)
	}
	runAs(t, "sublet-runtime", "", subletBin, "redeploy", appB)
	if code, body := dialViaWeb(hostB, "svca:5432"); code != http.StatusOK || body != "banner-a" {
		t.Fatalf("appB svca dial after redeploy: status=%d body=%q", code, body)
	}
}
