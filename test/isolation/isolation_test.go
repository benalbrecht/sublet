//go:build linux && isolation

package isolation_test

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/state"
)

func disjointUIDOffset(offset int) int {
	other := offset + backend.UIDSliceSize
	if other+backend.UIDSliceSize-1 > state.MaxAppID*backend.UIDSliceSize {
		return 1
	}
	return other
}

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
	dir := worldReadableTempDir(t, "sublet-iso-bin-*")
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
	full := append([]string{"-n", "-H", "-u", user, "--", "env", "-u", "XDG_CONFIG_HOME", "-u", "XDG_DATA_HOME"}, args...)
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

func runAsExpectFail(t *testing.T, user string, args ...string) string {
	t.Helper()
	full := append([]string{"-n", "-H", "-u", user, "--", "env", "-u", "XDG_CONFIG_HOME", "-u", "XDG_DATA_HOME"}, args...)
	cmd := exec.CommandContext(t.Context(), "sudo", full...)
	cmd.Dir = "/tmp"
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("expected command `sudo -u %s %v` to fail, but it succeeded:\n%s", user, args, out)
	}
	return string(out)
}

func runAsBestEffort(user string, args ...string) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	full := append([]string{"-n", "-H", "-u", user, "--", "env", "-u", "XDG_CONFIG_HOME", "-u", "XDG_DATA_HOME"}, args...)
	cmd := exec.CommandContext(ctx, "sudo", full...)
	cmd.Dir = "/tmp"
	_ = cmd.Run()
}

func buildProbeImage(t *testing.T, subletBin, app, tag string) (image, stageName string) {
	t.Helper()
	dir := worldReadableTempDir(t, "sublet-iso-src-*")
	const mainGo = `package main
import (
	"fmt"
	"net"
	"net/http"
	"os"
	"time"
)
func main() {
	if len(os.Args) >= 3 && os.Args[1] == "dial" {
		c, err := net.DialTimeout("tcp", os.Args[2], 2*time.Second)
		if err != nil {
			fmt.Println("BLOCKED:", err)
			os.Exit(1)
		}
		_ = c.Close()
		fmt.Println("REACHABLE:", os.Args[2])
		os.Exit(0)
	}
	if len(os.Args) >= 3 && os.Args[1] == "read" {
		b, err := os.ReadFile(os.Args[2])
		if err != nil {
			fmt.Println("EACCES:", err)
			os.Exit(1)
		}
		fmt.Println("READ:", string(b))
		os.Exit(0)
	}
	_ = os.WriteFile("/vault/secret.txt", []byte("top-secret-iso-a"), 0o600)
	http.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprintln(w, "ok") })
	_ = http.ListenAndServe(":3000", nil)
}
`
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte(mainGo), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), "go", "build", "-o", filepath.Join(dir, "probe"), filepath.Join(dir, "main.go"))
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("compile isolation probe: %v\n%s", err, out)
	}
	_ = os.Chmod(filepath.Join(dir, "probe"), 0o755)
	_ = os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte("FROM scratch\nCOPY probe /probe\nENTRYPOINT [\"/probe\"]\n"), 0o644)

	out := runAs(t, "sublet-builder", "", subletBin, "_build", "--app", app, "--tag", tag, "--src", dir)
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

func readAppUIDOffset(t *testing.T, app string) int {
	t.Helper()
	raw := runAs(t, "sublet-runtime", "", "cat", filepath.Join("/var/lib/sublet/apps", app, "meta.toml"))
	for line := range strings.SplitSeq(raw, "\n") {
		line = strings.TrimSpace(line)
		if rest, ok := strings.CutPrefix(line, "uid_offset"); ok {
			_, val, ok := strings.Cut(rest, "=")
			if !ok {
				continue
			}
			n, err := strconv.Atoi(strings.TrimSpace(val))
			if err == nil && n > 0 {
				return n
			}
		}
	}
	t.Fatalf("could not parse uid_offset from meta.toml for %s:\n%s", app, raw)
	return 0
}

func TestCrossAppVolumeLoopbackAndLANEgressIsolation(t *testing.T) {
	subletBin := buildSubletBinary(t)
	const appA = "iso-a"
	const tag = "v1"
	imgA := fmt.Sprintf("localhost/sublet-%s:%s", appA, tag)

	cleanup := func() {
		runAsBestEffort("sublet-runtime", subletBin, "rm", "--purge-data", appA)
		runAsBestEffort("sublet-runtime", "bash", "-c", fmt.Sprintf("export XDG_RUNTIME_DIR=/run/user/$(id -u); podman rmi -f %s", imgA))
		runAsBestEffort("sublet-builder", "bash", "-c", fmt.Sprintf("export XDG_RUNTIME_DIR=/run/user/$(id -u); podman rmi -f %s", imgA))
		_ = exec.Command("sudo", "-n", "rm", "-rf", filepath.Join("/var/lib/sublet/telemetry/apps", appA)).Run()
	}
	cleanup()
	t.Cleanup(cleanup)

	builtImg, stageName := buildProbeImage(t, subletBin, appA, tag)
	manifestA := `
app = "iso-a"
domains = ["iso-a.sublet.test"]
[web]
port = 3000
healthcheck = "/healthz"
volumes = ["vault:/vault"]
`
	deployOut := runAs(t, "sublet-runtime", manifestA, subletBin, "_server", "deploy", "--app", appA, "--stage", stageName, "--image", builtImg)
	runAs(t, "sublet-builder", "", subletBin, "_build", "--cleanup", stageName)

	var dres struct {
		ActivePort int `json:"ActivePort"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(deployOut)), &dres); err != nil {
		t.Fatalf("parse deploy result: %v (%s)", err, deployOut)
	}
	if dres.ActivePort < 18000 {
		t.Fatalf("unexpected active port %d", dres.ActivePort)
	}

	// Positive control: host can reach iso-a's published 127.0.0.1:<ActivePort>/healthz.
	resp, err := (&http.Client{Timeout: 3 * time.Second}).Get(fmt.Sprintf("http://127.0.0.1:%d/healthz", dres.ActivePort))
	if err != nil {
		t.Fatalf("positive control failed: host could not reach iso-a on 127.0.0.1:%d: %v", dres.ActivePort, err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("positive control status = %d, want 200", resp.StatusCode)
	}

	// Derive a strictly disjoint 65k UID slice from iso-a's actual allocated offset,
	// wrapping within [1, state.MaxAppID*backend.UIDSliceSize].
	isoOffset := readAppUIDOffset(t, appA)
	otherOffset := disjointUIDOffset(isoOffset)

	// 1. Cross-app volume UID-slice isolation:
	// Container running under a strictly disjoint 65k UID slice EVEN AS CONTAINER ROOT (UID 0)
	// must receive EACCES when attempting to read iso-a's 0700/0600 volume file.
	outVol := runAsExpectFail(t, "sublet-runtime", "bash", "-c", fmt.Sprintf(
		`export XDG_RUNTIME_DIR=/run/user/$(id -u); podman run --rm --uidmap 0:%d:65536 --gidmap 0:%d:65536 --network=pasta:--no-map-gw -v /var/lib/sublet/apps/%s/volumes/vault:/stolen:ro %s read /stolen/secret.txt`,
		otherOffset, otherOffset, appA, builtImg,
	))
	if !strings.Contains(outVol, "EACCES:") || !strings.Contains(strings.ToLower(outVol), "permission denied") {
		t.Fatalf("expected EACCES permission denied reading cross-app volume, got:\n%s", outVol)
	}

	// 2. Loopback SSRF isolation: sibling container cannot reach iso-a's published 127.0.0.1:<port>.
	outLoop := runAsExpectFail(t, "sublet-runtime", "bash", "-c", fmt.Sprintf(
		`export XDG_RUNTIME_DIR=/run/user/$(id -u); podman run --rm --uidmap 0:%d:65536 --gidmap 0:%d:65536 --network=pasta:--no-map-gw %s dial 127.0.0.1:%d`,
		otherOffset, otherOffset, builtImg, dres.ActivePort,
	))
	if !strings.Contains(outLoop, "BLOCKED:") {
		t.Fatalf("expected probe BLOCKED output for loopback SSRF check (not a podman error), got:\n%s", outLoop)
	}

	// 3. Host gateway (169.254.1.2:22) and RFC1918 LAN (192.168.0.1:80) blocked by nftables.
	outGW := runAsExpectFail(t, "sublet-runtime", "bash", "-c", fmt.Sprintf(
		`export XDG_RUNTIME_DIR=/run/user/$(id -u); podman run --rm --uidmap 0:%d:65536 --gidmap 0:%d:65536 --network=pasta:--no-map-gw %s dial 169.254.1.2:22`,
		otherOffset, otherOffset, builtImg,
	))
	if !strings.Contains(outGW, "BLOCKED:") {
		t.Fatalf("expected probe BLOCKED output for 169.254.1.2:22 (not a podman error), got:\n%s", outGW)
	}
	outLAN := runAsExpectFail(t, "sublet-runtime", "bash", "-c", fmt.Sprintf(
		`export XDG_RUNTIME_DIR=/run/user/$(id -u); podman run --rm --uidmap 0:%d:65536 --gidmap 0:%d:65536 --network=pasta:--no-map-gw %s dial 192.168.0.1:80`,
		otherOffset, otherOffset, builtImg,
	))
	if !strings.Contains(outLAN, "BLOCKED:") {
		t.Fatalf("expected probe BLOCKED output for 192.168.0.1:80 (not a podman error), got:\n%s", outLAN)
	}
}

func TestTraefikAndBuilderPrivilegeSeparation(t *testing.T) {
	// sublet-ingress can read /var/lib/sublet/traefik/apps.d/ ...
	runAs(t, "sublet-ingress", "", "ls", "/var/lib/sublet/traefik/apps.d")
	// ... but cannot access /var/lib/sublet/apps or sublet-runtime's podman secrets.
	runAsExpectFail(t, "sublet-ingress", "ls", "/var/lib/sublet/apps")
	runAsExpectFail(t, "sublet-ingress", "ls", "/var/lib/sublet/runtime/.local/share/containers/storage/secrets")

	// sublet-builder cannot access runtime state, volumes, or secrets.
	runAsExpectFail(t, "sublet-builder", "ls", "/var/lib/sublet/apps")
	runAsExpectFail(t, "sublet-builder", "ls", "/var/lib/sublet/runtime/.local/share/containers/storage/secrets")
}

func TestDoctorPassesOnLiveHost(t *testing.T) {
	subletBin := buildSubletBinary(t)
	cmd := exec.CommandContext(t.Context(), "sudo", "-n", subletBin, "doctor", "--json")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("sublet doctor failed on live host: %v\n%s", err, out)
	}
}
