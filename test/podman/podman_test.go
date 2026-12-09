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
[[routes]]
port = 3000
domains = [%q]
[env]
APP_VER = %q
[deploy]
strategy = "blue-green"
[web]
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
[[routes]]
port = 3000
domains = [%q]
[env]
APP_VER = %q
[web]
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
[env]
API_KEY = "${secret:API_KEY}"
[[routes]]
port = 3000
domains = [%q]
[web]
healthcheck = "/healthz"
`, app, host)

	hash8 := func(s string) string {
		sum := sha256.Sum256([]byte(s))
		return hex.EncodeToString(sum[:8])
	}

	runAs(t, "sublet-runtime", "", subletBin, "secret", "set", "-a", app, "API_KEY=secret-one")
	imgV1, stageV1 := buildAndStage(t, subletBin, app, "v1", srcDir)
	runAs(t, "sublet-runtime", manifestRaw, subletBin, "_server", "deploy", "--app", app, "--stage", stageV1, "--image", imgV1)
	runAs(t, "sublet-builder", "", subletBin, "_build", "--cleanup", stageV1)

	// Rotate secret and deploy v2.
	runAs(t, "sublet-runtime", "", subletBin, "secret", "set", "-a", app, "API_KEY=secret-two")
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
		return fmt.Sprintf("app = %q\n[[routes]]\nport = 3000\ndomains = [%q]\n[env]\nAPP_VER = %q\n[web]\nhealthcheck = \"/healthz\"\n", app, host, ver)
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
	runAs(t, "sublet-runtime", "", subletBin, "maintenance", "-a", app, "on")
	waitStatusBody(http.StatusServiceUnavailable, "")
	runAs(t, "sublet-runtime", "", subletBin, "maintenance", "-a", app, "off")
	waitStatusBody(http.StatusOK, "v2")

	// Rollback restores v1 cleanly.
	runAs(t, "sublet-runtime", "", subletBin, "rollback", "-a", app)
	waitStatusBody(http.StatusOK, "v1")

	// Stop -> 404 (route removed) and [Install] stripped; Start -> 200 v1 and [Install] restored.
	unitPath := filepath.Join("/var/lib/sublet/runtime/.config/containers/systemd", "app_"+app+"_web-blue.container")
	runAs(t, "sublet-runtime", "", subletBin, "stop", "-a", app)
	waitStatusBody(http.StatusNotFound, "")
	stoppedUnit := runAs(t, "sublet-runtime", "", "cat", unitPath)
	if strings.Contains(stoppedUnit, "[Install]") {
		t.Fatalf("stopped web unit must not contain [Install]:\n%s", stoppedUnit)
	}
	runAs(t, "sublet-runtime", "", subletBin, "start", "-a", app)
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
		manifest := fmt.Sprintf("app = %q\n[[routes]]\nport = 3000\ndomains = [%q]\n[web]\nhealthcheck = \"/healthz\"\n%s\n", app, host, webBlock)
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
[[routes]]
port = 3000
domains = [%q]
[web]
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
	cleanupApp(subletBin, appB, "v2")
	t.Cleanup(func() {
		cleanupApp(subletBin, appA, "v1")
		cleanupApp(subletBin, appB, "v1")
		cleanupApp(subletBin, appB, "v2")
	})

	// Fail closed if Traefik's sublet-internal entrypoint (127.0.0.1:17443) is unavailable.
	if c, dErr := net.DialTimeout("tcp", "127.0.0.1:17443", 500*time.Millisecond); dErr != nil {
		t.Fatalf("Traefik sublet-internal listener 127.0.0.1:17443 unreachable: %v", dErr)
	} else {
		_ = c.Close()
	}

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
	writeEgressCfg := func(body string) {
		t.Helper()
		writeCmd := exec.CommandContext(t.Context(), "sudo", "-n", "tee", cfgPath)
		writeCmd.Stdin = strings.NewReader(body)
		if out, err := writeCmd.CombinedOutput(); err != nil {
			t.Fatalf("write %s: %v\n%s", cfgPath, err, out)
		}
		for _, args := range [][]string{
			{"chown", "root:sublet-egress", cfgPath},
			{"chmod", "0640", cfgPath},
		} {
			if out, err := exec.CommandContext(t.Context(), "sudo", append([]string{"-n"}, args...)...).CombinedOutput(); err != nil {
				t.Fatalf("sudo %v: %v\n%s", args, err, out)
			}
		}
	}
	reloadEgress := func() {
		t.Helper()
		if out, err := exec.CommandContext(t.Context(), "sudo", "-n", "systemctl", "reload", "sublet-egress.service").CombinedOutput(); err != nil {
			t.Fatalf("sudo systemctl reload sublet-egress.service: %v\n%s", err, out)
		}
	}
	writeAndReloadEgress := func(body string) {
		t.Helper()
		writeEgressCfg(body)
		reloadEgress()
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
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"time"
)
func main() {
	ver := os.Getenv("APP_VER")
	if ver == "" {
		ver = "v1"
	}
	httpsClient := &http.Client{
		Timeout: 2 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
		},
	}
	http.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprintln(w, "ok") })
	http.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, ver) })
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
	http.HandleFunc("/https", func(w http.ResponseWriter, r *http.Request) {
		targetURL := r.URL.Query().Get("url")
		resp, err := httpsClient.Get(targetURL)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(b)
	})
	_ = http.ListenAndServe(":3000", nil)
}
`, "FROM scratch\nCOPY app /app\nENTRYPOINT [\"/app\"]\n")

	deployApp := func(app, host, ver, visibility string) {
		t.Helper()
		img, stage := buildAndStage(t, subletBin, app, ver, srcDir)
		var b strings.Builder
		fmt.Fprintf(&b, "app = %q\n[[routes]]\nport = 3000\ndomains = [%q]\n", app, host)
		if visibility != "" {
			fmt.Fprintf(&b, "visibility = %q\n", visibility)
		}
		fmt.Fprintf(&b, "[env]\nAPP_VER = %q\n[web]\nhealthcheck = \"/healthz\"\n", ver)
		runAs(t, "sublet-runtime", b.String(), subletBin, "_server", "deploy", "--app", app, "--stage", stage, "--image", img, "--git-sha", ver)
		runAs(t, "sublet-builder", "", subletBin, "_build", "--cleanup", stage)
	}

	deployApp(appA, hostA, "v1", "")
	deployApp(appB, hostB, "v1", "both")

	fetchViaWebOnce := func(host, path string) (int, string, error) {
		t.Helper()
		client := traefikClient(host)
		resp, err := client.Get("https://" + host + path)
		if err != nil {
			return 0, "", err
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return resp.StatusCode, string(b), nil
	}
	fetchViaWeb := func(host, path string) (int, string) {
		t.Helper()
		var lastStatus int
		var lastBody string
		for range 20 {
			code, body, err := fetchViaWebOnce(host, path)
			if err == nil {
				lastStatus, lastBody = code, body
				if code == http.StatusOK {
					return lastStatus, lastBody
				}
			}
			time.Sleep(150 * time.Millisecond)
		}
		return lastStatus, lastBody
	}
	dialViaWeb := func(host, target string) (int, string) {
		t.Helper()
		return fetchViaWeb(host, "/dial?addr="+target)
	}

	if code, body := dialViaWeb(hostA, "svca:5432"); code != http.StatusOK || body != "banner-a" {
		t.Fatalf("initial svca dial: status=%d body=%q", code, body)
	}

	runtimeUID := strings.TrimSpace(runAs(t, "sublet-runtime", "", "id", "-u"))
	inspectCtrField := func(ctrName, format string) string {
		t.Helper()
		return strings.TrimSpace(runAs(t, "sublet-runtime", "", "env",
			"XDG_RUNTIME_DIR=/run/user/"+runtimeUID,
			"podman", "inspect", "--format", format, ctrName,
		))
	}
	inspectWebID := func(app string) string {
		t.Helper()
		return inspectCtrField("systemd-app_"+app+"_web-blue", "{{.Id}}")
	}
	inspectSidecarHash := func(app string) string {
		t.Helper()
		return inspectCtrField("systemd-app_"+app+"_egress", `{{index .Config.Labels "sublet.unit_hash"}}`)
	}
	inspectSidecarID := func(app string) string {
		t.Helper()
		return inspectCtrField("systemd-app_"+app+"_egress", "{{.Id}}")
	}
	runExpectFail := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "sudo", append([]string{"-n", "-H", "-u", "sublet-runtime", "--"}, args...)...)
		cmd.Dir = "/tmp"
		out, err := cmd.CombinedOutput()
		if err == nil {
			t.Fatalf("expected failure for %v, succeeded with:\n%s", args, out)
		}
		return string(out)
	}

	webIDBefore := inspectWebID(appA)
	hashBefore := inspectSidecarHash(appA)

	// 1. Fail-closed policy.sha256 staleness: mutate egress.toml WITHOUT reloading sublet-egress.service.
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
	writeEgressCfg(cfg2)
	staleOut := runExpectFail(subletBin, "egress", "apply", "-a", appA)
	if !strings.Contains(staleOut, "stale") || !strings.Contains(staleOut, "systemctl reload sublet-egress") {
		t.Fatalf("expected stale daemon policy error, got:\n%s", staleOut)
	}
	if got := inspectSidecarHash(appA); got != hashBefore {
		t.Fatalf("stale apply mutated sidecar unit_hash: before=%s after=%s", hashBefore, got)
	}

	// Reload daemon -> egress apply updates sidecar without restarting web container.
	reloadEgress()
	runAs(t, "sublet-runtime", "", subletBin, "egress", "apply", "-a", appA)
	if webIDAfter := inspectWebID(appA); webIDAfter != webIDBefore {
		t.Fatalf("web container restarted during egress apply: before=%s after=%s", webIDBefore, webIDAfter)
	}
	if code, body := dialViaWeb(hostA, "svcb:6379"); code != http.StatusOK || body != "banner-b" {
		t.Fatalf("svcb dial after egress apply: status=%d body=%q", code, body)
	}
	egUnitPath := "/var/lib/sublet/runtime/.config/containers/systemd/" + quadlet.EgressUnitFile(appA)
	unitV2 := runAs(t, "sublet-runtime", "", "cat", egUnitPath)
	hashV2 := quadlet.ExtractUnitHash(unitV2)

	// Remove svcb from appA -> egress apply drops alias without restarting web.
	cfg3 := fmt.Sprintf(`
[services.svca]
target     = %q
alias      = "svca"
port       = 5432
allow_apps = [%q, %q]
`, addrA, appA, appB)
	writeAndReloadEgress(cfg3)
	runAs(t, "sublet-runtime", "", subletBin, "egress", "apply", "-a", appA)
	if webIDAfter := inspectWebID(appA); webIDAfter != webIDBefore {
		t.Fatalf("web container restarted on alias removal: before=%s after=%s", webIDBefore, webIDAfter)
	}
	if code, body, err := fetchViaWebOnce(hostA, "/dial?addr=svcb:6379"); err == nil && code == http.StatusOK {
		t.Fatalf("expected svcb to fail after removal, got 200 %q", body)
	}
	unitV3 := runAs(t, "sublet-runtime", "", "cat", egUnitPath)
	hashV3 := quadlet.ExtractUnitHash(unitV3)

	// 2. Deterministic post-write crash recovery:
	// (a) Simulate SIGKILL right after WriteTargetUnits for cfg2 -> dry-run reports sidecar-only
	//     and live `egress apply` retry converges running sidecar unit_hash to disk.
	writeAndReloadEgress(cfg2)
	runAs(t, "sublet-runtime", unitV2, "tee", egUnitPath)
	if got := inspectSidecarHash(appA); got != hashV3 {
		t.Fatalf("expected stale sidecar hash %s before crash retry, got %s", hashV3, got)
	}
	dryOut := runAs(t, "sublet-runtime", "", subletBin, "egress", "apply", "--dry-run", "-a", appA)
	if !strings.Contains(dryOut, "sidecar-only (dry-run)") {
		t.Fatalf("expected dry-run to report pending sidecar convergence, got:\n%s", dryOut)
	}
	if got := inspectSidecarHash(appA); got != hashV3 {
		t.Fatalf("dry-run mutated sidecar hash: want %s got %s", hashV3, got)
	}
	runAs(t, "sublet-runtime", "", subletBin, "egress", "apply", "-a", appA)
	if got := inspectSidecarHash(appA); got != hashV2 {
		t.Fatalf("crash-retry egress apply did not converge sidecar hash: got %s want %s", got, hashV2)
	}
	if webIDAfter := inspectWebID(appA); webIDAfter != webIDBefore {
		t.Fatalf("web container restarted during crash-retry egress apply: before=%s after=%s", webIDBefore, webIDAfter)
	}
	if code, body := dialViaWeb(hostA, "svcb:6379"); code != http.StatusOK || body != "banner-b" {
		t.Fatalf("svcb dial after crash-retry egress apply: status=%d body=%q", code, body)
	}

	// (b) Simulate SIGKILL right after WriteTargetUnits for cfg3 -> `sublet _reconcile --phase converge`
	//     (using freshly built subletBin) converges running sidecar unit_hash to disk.
	writeAndReloadEgress(cfg3)
	runAs(t, "sublet-runtime", unitV3, "tee", egUnitPath)
	if got := inspectSidecarHash(appA); got != hashV2 {
		t.Fatalf("expected stale sidecar hash %s before _reconcile converge, got %s", hashV2, got)
	}
	runAs(t, "sublet-runtime", "", subletBin, "_reconcile", "--phase", "converge")
	if got := inspectSidecarHash(appA); got != hashV3 {
		t.Fatalf("_reconcile --phase converge did not converge sidecar hash: got %s want %s", got, hashV3)
	}
	if webIDAfter := inspectWebID(appA); webIDAfter != webIDBefore {
		t.Fatalf("web container restarted during _reconcile converge: before=%s after=%s", webIDBefore, webIDAfter)
	}

	// 3. App-to-app visibility="both" (127.0.0.1:17443) zero-downtime blue-green cutover
	//    on appB without restarting appA's web container or egress sidecar. Keep appB out of
	//    egress.toml here so appB remains non-egress (pasta) for Scenario 5's topology-on check.
	cfgInternal := fmt.Sprintf(`
[services.svca]
target     = %q
alias      = "svca"
port       = 5432
allow_apps = [%q]

[services.callee]
target     = "127.0.0.1:17443"
sni        = [%q]
alias      = %q
port       = 443
allow_apps = [%q]
`, addrA, appA, hostB, hostB, appA)
	writeAndReloadEgress(cfgInternal)
	runAs(t, "sublet-runtime", "", subletBin, "egress", "apply", "-a", appA)
	if code, body := fetchViaWeb(hostA, "/https?url=https://"+hostB+"/"); code != http.StatusOK || body != "v1" {
		t.Fatalf("initial app-to-app internal egress call: status=%d body=%q", code, body)
	}
	sidecarIDBefore := inspectSidecarID(appA)

	// Continuous app-to-app HTTPS probe during appB blue-green v1 -> v2 deploy.
	probeCtx, stopProbe := context.WithCancel(t.Context())
	var probeWG sync.WaitGroup
	var probeCount atomic.Int64
	var probeErrMu sync.Mutex
	var probeErrs []string
	probeWG.Go(func() {
		client := traefikClient(hostA)
		for probeCtx.Err() == nil {
			req, _ := http.NewRequestWithContext(probeCtx, http.MethodGet, "https://"+hostA+"/https?url=https://"+hostB+"/", nil)
			resp, err := client.Do(req)
			if err != nil {
				if probeCtx.Err() != nil {
					return
				}
				probeErrMu.Lock()
				probeErrs = append(probeErrs, fmt.Sprintf("request err: %v", err))
				probeErrMu.Unlock()
			} else {
				b, _ := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				body := strings.TrimSpace(string(b))
				probeCount.Add(1)
				if resp.StatusCode != http.StatusOK || (body != "v1" && body != "v2") {
					probeErrMu.Lock()
					probeErrs = append(probeErrs, fmt.Sprintf("status=%d body=%q", resp.StatusCode, body))
					probeErrMu.Unlock()
				}
			}
			time.Sleep(40 * time.Millisecond)
		}
	})

	deployApp(appB, hostB, "v2", "both")
	stopProbe()
	probeWG.Wait()
	if len(probeErrs) > 0 {
		t.Fatalf("app-to-app blue-green cutover saw %d error(s) out of %d probes (first: %s)", len(probeErrs), probeCount.Load(), probeErrs[0])
	}
	if probeCount.Load() == 0 {
		t.Fatal("expected >= 1 app-to-app probe during blue-green cutover")
	}
	if code, body := fetchViaWeb(hostA, "/https?url=https://"+hostB+"/"); code != http.StatusOK || body != "v2" {
		t.Fatalf("post-cutover app-to-app call: status=%d body=%q", code, body)
	}
	if webIDAfter := inspectWebID(appA); webIDAfter != webIDBefore {
		t.Fatalf("caller web container restarted during callee cutover: before=%s after=%s", webIDBefore, webIDAfter)
	}
	if sidecarIDAfter := inspectSidecarID(appA); sidecarIDAfter != sidecarIDBefore {
		t.Fatalf("caller egress sidecar restarted during callee cutover: before=%s after=%s", sidecarIDBefore, sidecarIDAfter)
	}

	// 4. Concurrent egress apply vs stop/start lock serialization on appA:
	//    every command must exit 0 regardless of lock interleaving.
	writeAndReloadEgress(cfg2)
	runSublet := func(args ...string) error {
		cmd := exec.CommandContext(t.Context(), "sudo", append([]string{"-n", "-H", "-u", "sublet-runtime", "--", subletBin}, args...)...)
		cmd.Dir = "/tmp"
		out, err := cmd.CombinedOutput()
		if err != nil {
			return fmt.Errorf("sublet %v: %w\n%s", args, err, out)
		}
		return nil
	}
	var concWG sync.WaitGroup
	var concErrMu sync.Mutex
	var concErrs []error
	recordConcErr := func(err error) {
		if err == nil {
			return
		}
		concErrMu.Lock()
		concErrs = append(concErrs, err)
		concErrMu.Unlock()
	}
	concWG.Go(func() {
		recordConcErr(runSublet("egress", "apply", "-a", appA))
	})
	concWG.Go(func() {
		recordConcErr(runSublet("stop", "-a", appA))
		recordConcErr(runSublet("start", "-a", appA))
	})
	concWG.Wait()
	if len(concErrs) > 0 {
		t.Fatalf("concurrent egress apply vs stop/start failed (%d error(s)): %v", len(concErrs), concErrs[0])
	}
	runAs(t, "sublet-runtime", "", subletBin, "egress", "apply", "-a", appA)
	if code, body := dialViaWeb(hostA, "svcb:6379"); code != http.StatusOK || body != "banner-b" {
		t.Fatalf("svcb dial after concurrent egress apply vs stop/start: status=%d body=%q", code, body)
	}

	// 5. appB topology on (non-egress -> egress): egress apply must refuse, redeploy must succeed.
	refuseOut := runExpectFail(subletBin, "egress", "apply", "-a", appB)
	if !strings.Contains(refuseOut, "sublet redeploy -a "+appB) {
		t.Fatalf("expected egress apply refusal for %s with redeploy hint, got:\n%s", appB, refuseOut)
	}
	runAs(t, "sublet-runtime", "", subletBin, "redeploy", "-a", appB)
	if code, body := dialViaWeb(hostB, "svca:5432"); code != http.StatusOK || body != "banner-a" {
		t.Fatalf("appB svca dial after redeploy: status=%d body=%q", code, body)
	}

	// 6. appB topology off (bridge -> pasta): remove appB from egress.toml -> egress apply refuses ->
	//    redeploy removes sidecar unit while appB stays healthy.
	writeAndReloadEgress(cfg1)
	refuseOffOut := runExpectFail(subletBin, "egress", "apply", "-a", appB)
	if !strings.Contains(refuseOffOut, "sublet redeploy -a "+appB) {
		t.Fatalf("expected topology-off refusal for %s with redeploy hint, got:\n%s", appB, refuseOffOut)
	}
	runAs(t, "sublet-runtime", "", subletBin, "redeploy", "-a", appB)
	egUnitB := "/var/lib/sublet/runtime/.config/containers/systemd/" + quadlet.EgressUnitFile(appB)
	if existsOut := strings.TrimSpace(runAs(t, "sublet-runtime", "", "bash", "-c", fmt.Sprintf("test -e %q && echo exists || true", egUnitB))); existsOut != "" {
		t.Fatalf("expected egress sidecar unit %s removed after topology-off redeploy", egUnitB)
	}
	if code, body := fetchViaWeb(hostB, "/"); code != http.StatusOK || body != "v2" {
		t.Fatalf("appB health after topology-off redeploy: status=%d body=%q", code, body)
	}

	// 7. Plain `sublet rm` transitions to StatusUndeployed -> both redeploy and rollback must reject.
	runAs(t, "sublet-runtime", "", subletBin, "rm", appB)
	redeployRmOut := runExpectFail(subletBin, "redeploy", "-a", appB)
	if !strings.Contains(redeployRmOut, "app is undeployed") {
		t.Fatalf("expected undeployed rejection for redeploy after plain rm, got:\n%s", redeployRmOut)
	}
	rollbackRmOut := runExpectFail(subletBin, "rollback", "-a", appB)
	if !strings.Contains(rollbackRmOut, "app is undeployed") {
		t.Fatalf("expected undeployed rejection for rollback after plain rm, got:\n%s", rollbackRmOut)
	}
}

type syncLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func waitLogOutput(t *testing.T, buf *syncLogBuffer, want string, timeout time.Duration) string {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		out := buf.String()
		if strings.Contains(out, want) {
			return out
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out waiting %s for %q in logs output:\n%s", timeout, want, buf.String())
	return ""
}

func TestLogsFollowBlueGreenAndWorker(t *testing.T) {
	subletBin := buildSubletBinary(t)
	const app = "t2logs"
	const host = "t2logs.sublet.test"
	const secretSentinel = "T2_LOGS_SECRET_DO_NOT_LEAK_9417"

	cleanupApp(subletBin, app, "v1", "v2")
	t.Cleanup(func() {
		runAsBestEffort("sublet-runtime", "pkill", "-f", "logs -f.*"+app)
		cleanupApp(subletBin, app, "v1", "v2")
	})

	srcDir := buildScratchGoFixture(t, `package main
import (
	"context"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"syscall"
	"time"
)
func main() {
	ver := os.Getenv("APP_VER")
	if slices.Contains(os.Args[1:], "--worker") {
		for i := 0; ; i++ {
			fmt.Printf("worker-tick ver=%s seq=%d\n", ver, i)
			time.Sleep(250 * time.Millisecond)
		}
	}
	fmt.Printf("web-boot ver=%s\n", ver)
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, "ok")
	})
	mux.HandleFunc("/log-emit", func(w http.ResponseWriter, r *http.Request) {
		tag := r.URL.Query().Get("tag")
		fmt.Printf("web-emit ver=%s tag=%s\n", ver, tag)
		fmt.Fprintf(w, "ok:%s:%s", ver, tag)
	})
	srv := &http.Server{Addr: ":8080", Handler: mux}
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)
	go func() {
		<-sigCh
		fmt.Printf("web-stop ver=%s\n", ver)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	}()
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		os.Exit(1)
	}
}
`, "FROM scratch\nCOPY app /app\nEXPOSE 8080\nENTRYPOINT [\"/app\"]\n")

	img1, stage1 := buildAndStage(t, subletBin, app, "v1", srcDir)
	img2, stage2 := buildAndStage(t, subletBin, app, "v2", srcDir)

	manifestFor := func(ver string) string {
		return fmt.Sprintf(`app = "%s"
[[routes]]
port = 8080
domains = ["%s"]

[web]
healthcheck = "/health"

[workers.bg]
command = ["--worker"]

[env]
APP_VER = "%s"

[deploy]
strategy = "blue-green"
`, app, host, ver)
	}

	// Set a secret before deploying so we can assert zero secret leakage in live log streams.
	runAs(t, "sublet-runtime", secretSentinel+"\n", subletBin, "secret", "set", "--stdin", "-a", app, "API_KEY")

	// Deploy v1 (blue-green) with web + worker:bg.
	runAs(t, "sublet-runtime", manifestFor("v1"),
		subletBin, "_server", "deploy", "--app", app, "--stage", stage1, "--image", img1, "--git-sha", "v1")

	client := traefikClient(host)
	emitTag := func(tag string) string {
		t.Helper()
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://"+host+"/log-emit?tag="+tag, nil)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("GET /log-emit?tag=%s: %v", tag, err)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET /log-emit?tag=%s: status=%d body=%q", tag, resp.StatusCode, string(b))
		}
		return string(b)
	}

	// 1. Start `sublet logs -f -a <app>`, emit tag=pre, run blue-green deploy to v2, emit tag=post.
	webCtx, webCancel := context.WithCancel(t.Context())
	defer webCancel()
	var webOut syncLogBuffer
	webCmd := exec.CommandContext(webCtx, "sudo", "-n", "-H", "-u", "sublet-runtime", "--", subletBin, "logs", "-f", "-a", app)
	webCmd.Dir = "/tmp"
	webCmd.Stdout = &webOut
	webCmd.Stderr = &webOut
	if err := webCmd.Start(); err != nil {
		t.Fatalf("start sublet logs -f %s: %v", app, err)
	}
	webDone := make(chan error, 1)
	go func() { webDone <- webCmd.Wait() }()

	waitLogOutput(t, &webOut, "web-boot ver=v1", 10*time.Second)
	if got := emitTag("pre"); got != "ok:v1:pre" {
		t.Fatalf("pre emit got %q, want ok:v1:pre", got)
	}
	waitLogOutput(t, &webOut, "web-emit ver=v1 tag=pre", 10*time.Second)

	runAs(t, "sublet-runtime", manifestFor("v2"),
		subletBin, "_server", "deploy", "--app", app, "--stage", stage2, "--image", img2, "--git-sha", "v2")

	waitLogOutput(t, &webOut, "web-boot ver=v2", 10*time.Second)
	if got := emitTag("post"); got != "ok:v2:post" {
		t.Fatalf("post emit got %q, want ok:v2:post", got)
	}
	fullWebLogs := waitLogOutput(t, &webOut, "web-emit ver=v2 tag=post", 10*time.Second)

	webCancel()
	runAsBestEffort("sublet-runtime", "pkill", "-f", "logs -f -a "+app)
	<-webDone

	if !strings.Contains(fullWebLogs, "[blue] ") || !strings.Contains(fullWebLogs, "[green] ") {
		t.Fatalf("expected overlapped [blue] and [green] slot prefixes during blue-green cutover, got:\n%s", fullWebLogs)
	}
	prefixedV2Boot := false
	for line := range strings.SplitSeq(fullWebLogs, "\n") {
		if (strings.HasPrefix(line, "[green] ") || strings.HasPrefix(line, "[blue] ")) && strings.Contains(line, "web-boot ver=v2") {
			prefixedV2Boot = true
			break
		}
	}
	if !prefixedV2Boot {
		t.Fatalf("expected slot-prefixed web-boot ver=v2 line during overlap, got:\n%s", fullWebLogs)
	}
	if strings.Contains(fullWebLogs, secretSentinel) {
		t.Fatalf("secret sentinel leaked in web logs -f output")
	}

	// 2. Start `sublet logs -f --service worker:bg -a <app>` and assert live worker lines stream without exiting early.
	workerCtx, workerCancel := context.WithCancel(t.Context())
	defer workerCancel()
	var workerOut syncLogBuffer
	workerCmd := exec.CommandContext(workerCtx, "sudo", "-n", "-H", "-u", "sublet-runtime", "--",
		subletBin, "logs", "-f", "--service", "worker:bg", "-a", app)
	workerCmd.Dir = "/tmp"
	workerCmd.Stdout = &workerOut
	workerCmd.Stderr = &workerOut
	if err := workerCmd.Start(); err != nil {
		t.Fatalf("start sublet logs -f --service worker:bg %s: %v", app, err)
	}
	workerDone := make(chan error, 1)
	go func() { workerDone <- workerCmd.Wait() }()

	waitLogOutput(t, &workerOut, "worker-tick ver=v2", 10*time.Second)
	beforeLen := len(workerOut.String())
	deadline := time.Now().Add(5 * time.Second)
	grew := false
	for time.Now().Before(deadline) {
		select {
		case err := <-workerDone:
			t.Fatalf("sublet logs -f --service worker:bg exited early: %v\noutput:\n%s", err, workerOut.String())
		default:
		}
		if len(workerOut.String()) > beforeLen && strings.Count(workerOut.String(), "worker-tick ver=v2") >= 2 {
			grew = true
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !grew {
		t.Fatalf("worker logs -f did not stream additional worker-tick ver=v2 lines:\n%s", workerOut.String())
	}
	if strings.Contains(workerOut.String(), secretSentinel) {
		t.Fatalf("secret sentinel leaked in worker logs -f output")
	}

	workerCancel()
	runAsBestEffort("sublet-runtime", "pkill", "-f", "logs -f --service worker:bg -a "+app)
	<-workerDone
}

func TestAddonSecretEnv(t *testing.T) {
	subletBin := buildSubletBinary(t)
	const app = "t2adsec"
	const host = "t2adsec.sublet.test"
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

	img, stage := buildAndStage(t, subletBin, app, "v1", srcDir)
	t.Cleanup(func() {
		runAsBestEffort("sublet-builder", subletBin, "_build", "--cleanup", stage)
	})

	// Stage two secrets: one forwarded to the addon (remapped), one NOT forwarded.
	runAs(t, "sublet-runtime", "addon-db-secret-value", subletBin, "secret", "set", "-a", app, "--stdin", "DB_PASSWORD")
	runAs(t, "sublet-runtime", "web-only-secret-value", subletBin, "secret", "set", "-a", app, "--stdin", "WEB_ONLY_TOKEN")

	manifest := fmt.Sprintf(`app = %q
[[routes]]
port = 3000
domains = [%q]
[web]
healthcheck = "/healthz"
[addons.helper]
image = "docker.io/library/alpine:3.21"
command = ["sh", "-c", "sleep 300"]
env = { MAPPED_PASS = "${secret:DB_PASSWORD}" }
`, app, host)

	runAs(t, "sublet-runtime", manifest, subletBin, "_server", "deploy", "--app", app, "--stage", stage, "--image", img, "--git-sha", "v1")
	runAs(t, "sublet-builder", "", subletBin, "_build", "--cleanup", stage)

	// Verify the addon container sees MAPPED_PASS and does NOT see WEB_ONLY_TOKEN or raw DB_PASSWORD.
	out := strings.TrimSpace(runAs(t, "sublet-runtime", "",
		subletBin, "exec", "-a", app, "addon:helper", "--",
		"sh", "-c", `printf "%s|%s|%s" "${MAPPED_PASS:-unset}" "${DB_PASSWORD:-unset}" "${WEB_ONLY_TOKEN:-unset}"`))
	if out != "addon-db-secret-value|unset|unset" {
		t.Fatalf("addon env = %q, want %q", out, "addon-db-secret-value|unset|unset")
	}
}

func TestConfigFilesLifecycle(t *testing.T) {
	subletBin := buildSubletBinary(t)
	const app = "t2cfgfiles"
	const host = "t2cfgfiles.sublet.test"
	cleanupApp(subletBin, app)
	t.Cleanup(func() { cleanupApp(subletBin, app) })

	manifest := fmt.Sprintf(`app = %q
[[routes]]
port = 8080
domains = [%q]
[build]
image = "docker.io/library/caddy:2-alpine"
[web]
healthcheck = "/healthz"
files = ["./Caddyfile:/etc/caddy/Caddyfile"]
[addons.helper]
image = "docker.io/library/alpine:3.21"
command = ["sh", "-c", "sleep 300"]
files = ["helper.conf:/etc/helper/helper.conf"]
`, app, host)

	caddyfile := func(body string) []byte {
		return []byte(fmt.Sprintf(`{
	auto_https off
	admin off
}
:8080 {
	handle /healthz {
		respond "ok" 200
	}
	handle / {
		respond %q 200
	}
}
`, body))
	}

	makeBundle := func(caddyBody, helperBody string) string {
		b, err := json.Marshal(struct {
			Manifest []byte            `json:"manifest"`
			Files    map[string][]byte `json:"files"`
		}{
			Manifest: []byte(manifest),
			Files: map[string][]byte{
				"Caddyfile":   caddyfile(caddyBody),
				"helper.conf": []byte(helperBody),
			},
		})
		if err != nil {
			t.Fatalf("marshal bundle: %v", err)
		}
		return string(b)
	}

	client := traefikClient(host)
	waitBody := func(want string) {
		t.Helper()
		var lastStatus int
		var lastBody string
		for range 30 {
			resp, err := client.Get("https://" + host + "/")
			if err == nil {
				b, _ := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				lastStatus, lastBody = resp.StatusCode, strings.TrimSpace(string(b))
				if lastStatus == http.StatusOK && lastBody == want {
					return
				}
			}
			time.Sleep(200 * time.Millisecond)
		}
		t.Fatalf("GET https://%s/ = %d %q, want 200 %q", host, lastStatus, lastBody, want)
	}

	// 1. Release 1: deploy prebuilt caddy:2-alpine + alpine addon with read-only config files.
	runAs(t, "sublet-runtime", makeBundle("caddy-v1", "helper-config-v1\n"),
		subletBin, "_server", "deploy", "--app", app, "--bundle-stdin", "--git-sha", "v1")
	waitBody("caddy-v1")

	// Verify non-root container read access (nobody) on the 0444 mounted file.
	gotHelper := strings.TrimSpace(runAs(t, "sublet-runtime", "",
		subletBin, "exec", "-a", app, "addon:helper", "--",
		"su", "-s", "/bin/sh", "nobody", "-c", "cat /etc/helper/helper.conf"))
	if gotHelper != "helper-config-v1" {
		t.Fatalf("non-root read of /etc/helper/helper.conf = %q, want %q", gotHelper, "helper-config-v1")
	}

	// Verify read-only enforcement (EROFS).
	roOut := runAs(t, "sublet-runtime", "",
		subletBin, "exec", "-a", app, "addon:helper", "--",
		"sh", "-c", `if echo x >> /etc/helper/helper.conf 2>&1; then echo WRITABLE; else echo EROFS_ENFORCED; fi`)
	if !strings.Contains(roOut, "EROFS_ENFORCED") || strings.Contains(roOut, "WRITABLE") {
		t.Fatalf("expected read-only mount enforcement, got: %q", roOut)
	}

	// Verify `sublet status` reports no drift.
	statusOut := runAs(t, "sublet-runtime", "", subletBin, "status", "-a", app)
	if strings.Contains(strings.ToLower(statusOut), "drift") || strings.Contains(strings.ToLower(statusOut), "stale") {
		t.Fatalf("expected no drift in sublet status, got:\n%s", statusOut)
	}

	// Capture addon start timestamp before Release 2.
	addonStartTS := func() string {
		t.Helper()
		return strings.TrimSpace(runAs(t, "sublet-runtime", "",
			"sh", "-c",
			`XDG_RUNTIME_DIR="/run/user/$(id -u)" DBUS_SESSION_BUS_ADDRESS="unix:path=$XDG_RUNTIME_DIR/bus" systemctl --user show -p ExecMainStartTimestampMonotonic --value "$1"`,
			"_", fmt.Sprintf("app_%s_addon-helper.service", app)))
	}
	addonStartBefore := addonStartTS()
	if addonStartBefore == "" || addonStartBefore == "0" {
		t.Fatalf("unexpected addon start timestamp before v2: %q", addonStartBefore)
	}

	// 2. Release 2: update Caddyfile only; helper.conf is unchanged so addon must NOT restart.
	runAs(t, "sublet-runtime", makeBundle("caddy-v2", "helper-config-v1\n"),
		subletBin, "_server", "deploy", "--app", app, "--bundle-stdin", "--git-sha", "v2")
	waitBody("caddy-v2")

	addonStartAfter := addonStartTS()
	if addonStartAfter != addonStartBefore {
		t.Fatalf("unchanged addon restarted on release 2: start timestamp %q -> %q", addonStartBefore, addonStartAfter)
	}

	// 3. Rollback atomically reverts Caddyfile without --run-release-hook.
	runAs(t, "sublet-runtime", "", subletBin, "rollback", "-a", app)
	waitBody("caddy-v1")
}

func TestAddonHealthcheckPostgresColdStartAndFailure(t *testing.T) {
	subletBin := buildSubletBinary(t)
	const app = "t2pgready"
	const host = "t2pgready.sublet.test"
	cleanupApp(subletBin, app, "v1")
	t.Cleanup(func() { cleanupApp(subletBin, app, "v1") })

	srcDir := buildScratchGoFixture(t, `package main
import (
	"encoding/binary"
	"fmt"
	"net"
	"net/http"
	"os"
	"time"
)
func probePostgresTCP() error {
	conn, err := net.DialTimeout("tcp", "db:5432", 3*time.Second)
	if err != nil {
		return err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
	payload := []byte("user\x00postgres\x00database\x00postgres\x00\x00")
	pkt := make([]byte, 8+len(payload))
	binary.BigEndian.PutUint32(pkt[0:4], uint32(len(pkt)))
	binary.BigEndian.PutUint32(pkt[4:8], 196608)
	copy(pkt[8:], payload)
	if _, err := conn.Write(pkt); err != nil {
		return err
	}
	var hdr [1]byte
	if _, err := conn.Read(hdr[:]); err != nil {
		return err
	}
	if hdr[0] != 'R' {
		return fmt.Errorf("unexpected postgres response byte 0x%02x", hdr[0])
	}
	return nil
}
func main() {
	if len(os.Args) > 1 && os.Args[1] == "--probe-pg" {
		if err := probePostgresTCP(); err != nil {
			fmt.Fprintf(os.Stderr, "pg tcp probe failed: %v\n", err)
			os.Exit(1)
		}
		fmt.Println("pg tcp ready")
		return
	}
	http.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprintln(w, "ok") })
	http.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, "pg-ok") })
	_ = http.ListenAndServe(":3000", nil)
}
`, "FROM scratch\nCOPY app /app\nENTRYPOINT [\"/app\"]\n")

	img, stage := buildAndStage(t, subletBin, app, "v1", srcDir)
	t.Cleanup(func() {
		runAsBestEffort("sublet-builder", subletBin, "_build", "--cleanup", stage)
	})

	runAs(t, "sublet-runtime", "super-secret-pg-pass", subletBin, "secret", "set", "-a", app, "--stdin", "POSTGRES_PASSWORD")

	// 1. Cold-start postgres:16-alpine with fresh volume + secret_env + TCP pg_isready healthcheck.
	// deploy.release executes a single zero-retry TCP Postgres StartupMessage to db:5432.
	manifestOK := fmt.Sprintf(`app = %q
[[routes]]
port = 3000
domains = [%q]
[deploy]
deploy_timeout = "60s"
release = ["--probe-pg"]
[web]
healthcheck = "/healthz"
[addons.db]
image = "docker.io/library/postgres:16-alpine"
volumes = ["pgdata:/var/lib/postgresql/data:uid=70,gid=0"]
env = { POSTGRES_PASSWORD = "${secret:POSTGRES_PASSWORD}" }
healthcheck = ["pg_isready", "-h", "127.0.0.1", "-U", "postgres"]
`, app, host)

	runAs(t, "sublet-runtime", manifestOK, subletBin, "_server", "deploy", "--app", app, "--stage", stage, "--image", img, "--git-sha", "v1")
	runAs(t, "sublet-builder", "", subletBin, "_build", "--cleanup", stage)

	client := traefikClient(host)
	resp, err := client.Get("https://" + host + "/")
	if err != nil {
		t.Fatalf("GET https://%s/ after cold-start deploy: %v", host, err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || strings.TrimSpace(string(body)) != "pg-ok" {
		t.Fatalf("GET https://%s/ = %d %q, want 200 pg-ok", host, resp.StatusCode, string(body))
	}

	// 2. Permanently failing addon probe fails cleanly within deploy_timeout and restores prior state.
	manifestBad := fmt.Sprintf(`app = %q
[[routes]]
port = 3000
domains = [%q]
[deploy]
deploy_timeout = "4s"
[web]
healthcheck = "/healthz"
[addons.db]
image = "docker.io/library/postgres:16-alpine"
volumes = ["pgdata:/var/lib/postgresql/data:uid=70,gid=0"]
env = { POSTGRES_PASSWORD = "${secret:POSTGRES_PASSWORD}" }
healthcheck = ["pg_isready", "-h", "127.0.0.1", "-U", "postgres"]
[addons.bad]
image = "docker.io/library/alpine:3.21"
command = ["sh", "-c", "sleep 300"]
healthcheck = ["sh", "-c", "echo probe-boom >&2; exit 1"]
`, app, host)

	startFail := time.Now()
	cmd := exec.Command("sudo", "-n", "-H", "-u", "sublet-runtime", "--",
		subletBin, "_server", "deploy", "--app", app, "--local", "--image", img, "--git-sha", "v2")
	cmd.Dir = "/tmp"
	cmd.Stdin = strings.NewReader(manifestBad)
	outBytes, runErr := cmd.CombinedOutput()
	elapsed := time.Since(startFail)
	if runErr == nil {
		t.Fatalf("expected deploy with permanently failing addon healthcheck to fail; output:\n%s", string(outBytes))
	}
	if elapsed > 30*time.Second {
		t.Fatalf("failing addon healthcheck took %s, expected prompt failure within deploy_timeout", elapsed)
	}
	if !strings.Contains(string(outBytes), "probe-boom") {
		t.Fatalf("expected failing deploy diagnostics to include probe-boom, got:\n%s", string(outBytes))
	}

	// Prior live web slot must still be serving cleanly.
	resp2, err := client.Get("https://" + host + "/")
	if err != nil {
		t.Fatalf("GET https://%s/ after failed addon deploy: %v", host, err)
	}
	body2, _ := io.ReadAll(resp2.Body)
	_ = resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK || strings.TrimSpace(string(body2)) != "pg-ok" {
		t.Fatalf("prior live slot broken after failed addon deploy: %d %q", resp2.StatusCode, string(body2))
	}
}

func TestRunServiceCronVolumeAndDefaultCommand(t *testing.T) {
	subletBin := buildSubletBinary(t)
	const app = "t2runcron"
	const host = "t2runcron.sublet.test"
	cleanupApp(subletBin, app)
	t.Cleanup(func() { cleanupApp(subletBin, app) })

	manifest := fmt.Sprintf(`app = %q
[[routes]]
port = 8080
domains = [%q]
[build]
image = "docker.io/library/caddy:2-alpine"
[web]
healthcheck = "/healthz"
files = ["Caddyfile:/etc/caddy/Caddyfile"]
[cron.backup]
schedule = "0 3 * * *"
entrypoint = []
command = ["sh", "-c", "echo cron-ran-ok > /backups/marker.txt && cat /backups/marker.txt"]
volumes = ["backups:/backups"]
`, app, host)

	caddyfile := []byte("{\n\tauto_https off\n\tadmin off\n}\n:8080 {\n\thandle /healthz {\n\t\trespond \"ok\" 200\n\t}\n\thandle / {\n\t\trespond \"ok\" 200\n\t}\n}\n")
	bundleBytes, err := json.Marshal(struct {
		Manifest []byte            `json:"manifest"`
		Files    map[string][]byte `json:"files"`
	}{
		Manifest: []byte(manifest),
		Files:    map[string][]byte{"Caddyfile": caddyfile},
	})
	if err != nil {
		t.Fatalf("marshal bundle: %v", err)
	}

	runAs(t, "sublet-runtime", string(bundleBytes),
		subletBin, "_server", "deploy", "--app", app, "--bundle-stdin", "--git-sha", "v1")

	// 1. Run cron:backup on demand using its configured entrypoint/command and cron-only volume.
	out1 := strings.TrimSpace(runAs(t, "sublet-runtime", "",
		subletBin, "run", "-a", app, "--service", "cron:backup"))
	if out1 != "cron-ran-ok" {
		t.Fatalf("sublet run --service cron:backup = %q, want %q", out1, "cron-ran-ok")
	}

	// 2. Inspect the written file in the cron-only volume with an explicit override command.
	out2 := strings.TrimSpace(runAs(t, "sublet-runtime", "",
		subletBin, "run", "-a", app, "--service", "cron:backup", "--", "cat", "/backups/marker.txt"))
	if out2 != "cron-ran-ok" {
		t.Fatalf("sublet run --service cron:backup -- cat /backups/marker.txt = %q, want %q", out2, "cron-ran-ok")
	}
}
