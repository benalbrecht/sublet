//go:build linux && isolation

package isolation_test

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/hostsync"
	"github.com/benalbrecht/sublet/internal/state"
	"github.com/benalbrecht/sublet/internal/subid"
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
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
)
func main() {
	if len(os.Args) >= 2 && os.Args[1] == "worker" {
		sig := make(chan os.Signal, 1)
		signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
		<-sig
		os.Exit(0)
	}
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
	if len(os.Args) >= 3 && os.Args[1] == "dns" {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		addrs, err := net.DefaultResolver.LookupHost(ctx, os.Args[2])
		if err != nil || len(addrs) == 0 {
			fmt.Println("DNS_ERR:", err)
			os.Exit(1)
		}
		fmt.Println("RESOLVED:", strings.Join(addrs, ","))
		os.Exit(0)
	}
	if len(os.Args) >= 2 && os.Args[1] == "dns53" {
		raw, err := os.ReadFile("/etc/resolv.conf")
		if err != nil {
			fmt.Println("DNS53_ERR:", err)
			os.Exit(1)
		}
		var ns string
		for line := range strings.SplitSeq(string(raw), "\n") {
			fields := strings.Fields(line)
			if len(fields) >= 2 && fields[0] == "nameserver" {
				ns = fields[1]
				break
			}
		}
		if ns == "" {
			fmt.Println("DNS53_ERR: no nameserver in /etc/resolv.conf")
			os.Exit(1)
		}
		c, err := net.DialTimeout("udp", net.JoinHostPort(ns, "53"), 2*time.Second)
		if err != nil {
			fmt.Println("DNS53_ERR:", err)
			os.Exit(1)
		}
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(2 * time.Second))
		query := []byte{0x12, 0x34, 0x01, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x02, 0x00, 0x01}
		if _, err := c.Write(query); err != nil {
			fmt.Println("DNS53_ERR:", err)
			os.Exit(1)
		}
		buf := make([]byte, 512)
		n, err := c.Read(buf)
		if err != nil || n < 12 || buf[0] != 0x12 || buf[1] != 0x34 {
			fmt.Println("DNS53_ERR:", err, n)
			os.Exit(1)
		}
		fmt.Println("DNS53_OK:", ns)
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

func lookupHostUID(t *testing.T, username string) uint32 {
	t.Helper()
	out, err := exec.CommandContext(t.Context(), "id", "-u", username).CombinedOutput()
	if err != nil {
		t.Fatalf("id -u %s: %v (%s)", username, err, out)
	}
	id, err := strconv.ParseUint(strings.TrimSpace(string(out)), 10, 32)
	if err != nil {
		t.Fatalf("parse uid for %s (%q): %v", username, string(out), err)
	}
	return uint32(id)
}

func readLiveNFTables(t *testing.T) string {
	t.Helper()
	out, err := exec.CommandContext(t.Context(), "sudo", "-n", "nft", "-n", "list", "table", "inet", "sublet_egress").CombinedOutput()
	if err != nil {
		t.Fatalf("nft -n list table inet sublet_egress failed: %v\n%s", err, out)
	}
	return string(out)
}

func TestCrossAppVolumeLoopbackAndLANEgressIsolation(t *testing.T) {
	subletBin := buildSubletBinary(t)
	const (
		appA = "iso-a"
		appB = "iso-b"
		appC = "iso-c"
		appD = "iso-d"
		tag  = "v1"
	)
	imgA := fmt.Sprintf("localhost/sublet-%s:%s", appA, tag)
	sharedProbeImg := "localhost/iso-probe:" + tag
	allApps := []string{appA, appB, appC, appD}

	cleanup := func() {
		for _, app := range allApps {
			runAsBestEffort("sublet-runtime", subletBin, "rm", "--purge-data", "--yes", app)
			_ = exec.Command("sudo", "-n", "rm", "-rf", filepath.Join("/var/lib/sublet/telemetry/apps", app)).Run()
		}
		runAsBestEffort("sublet-runtime", "bash", "-c", fmt.Sprintf("export XDG_RUNTIME_DIR=/run/user/$(id -u); podman rmi -f %s %s", imgA, sharedProbeImg))
		runAsBestEffort("sublet-builder", "bash", "-c", fmt.Sprintf("export XDG_RUNTIME_DIR=/run/user/$(id -u); podman rmi -f %s", imgA))
	}
	cleanup()
	t.Cleanup(cleanup)

	builtImg, stageName := buildProbeImage(t, subletBin, appA, tag)
	manifestA := `
app = "iso-a"
[[routes]]
port = 3000
domains = ["iso-a.sublet.test"]
[web]
healthcheck = "/healthz"
volumes = ["vault:/vault"]
`
	deployOut := runAs(t, "sublet-runtime", manifestA, subletBin, "_server", "deploy", "--app", appA, "--stage", stageName, "--image", builtImg)
	runAs(t, "sublet-builder", "", subletBin, "_build", "--cleanup", stageName)

	var dres struct {
		ActivePorts map[int]int `json:"active_ports"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(deployOut)), &dres); err != nil {
		t.Fatalf("parse deploy result: %v (%s)", err, deployOut)
	}
	isoAPort := dres.ActivePorts[3000]
	if isoAPort < state.MinAppPort {
		t.Fatalf("unexpected active port %d (active_ports=%v)", isoAPort, dres.ActivePorts)
	}

	// Tag the probe fixture outside localhost/sublet-* so iso-b/c/d can deploy it without
	// violating the cross-app localhost/sublet-* image boundary.
	runAs(t, "sublet-runtime", "", "bash", "-c", fmt.Sprintf("export XDG_RUNTIME_DIR=/run/user/$(id -u); podman tag %s %s", builtImg, sharedProbeImg))

	// Deploy a real second single-container app (iso-b) and a multi-container isolate=strict pair (iso-c, iso-d).
	manifestB := `
app = "iso-b"
[[routes]]
port = 3000
domains = ["iso-b.sublet.test"]
[web]
healthcheck = "/healthz"
`
	_ = runAs(t, "sublet-runtime", manifestB, subletBin, "_server", "deploy", "--app", appB, "--local", "--image", sharedProbeImg)

	manifestC := `
app = "iso-c"
[[routes]]
port = 3000
domains = ["iso-c.sublet.test"]
[web]
healthcheck = "/healthz"
[workers.bg]
command = ["worker"]
`
	_ = runAs(t, "sublet-runtime", manifestC, subletBin, "_server", "deploy", "--app", appC, "--local", "--image", sharedProbeImg)

	manifestD := `
app = "iso-d"
[[routes]]
port = 3000
domains = ["iso-d.sublet.test"]
[web]
healthcheck = "/healthz"
[workers.bg]
command = ["worker"]
`
	_ = runAs(t, "sublet-runtime", manifestD, subletBin, "_server", "deploy", "--app", appD, "--local", "--image", sharedProbeImg)

	// Verify all four deployed apps received strictly distinct UID slices AND that their
	// live systemd-managed containers actually run with the rendered UIDMap/GIDMap.
	seenOffsets := map[int]string{}
	offsets := map[string]int{}
	for _, app := range allApps {
		off := readAppUIDOffset(t, app)
		if prev, dup := seenOffsets[off]; dup {
			t.Fatalf("apps %s and %s share identical uid_offset %d", prev, app, off)
		}
		seenOffsets[off] = app
		offsets[app] = off

		ctr := fmt.Sprintf("systemd-app_%s_web-blue", app)
		for _, mapFile := range []string{"/proc/self/uid_map", "/proc/self/gid_map"} {
			out := runAs(t, "sublet-runtime", "", "bash", "-c", fmt.Sprintf(
				`export XDG_RUNTIME_DIR=/run/user/$(id -u); podman exec %s /probe read %s`, ctr, mapFile,
			))
			fields := strings.Fields(strings.TrimPrefix(strings.TrimSpace(out), "READ:"))
			if len(fields) < 3 || fields[0] != "0" || fields[1] != strconv.Itoa(off) || fields[2] != strconv.Itoa(backend.UIDSliceSize) {
				t.Fatalf("live container %s %s = %q, want mapping 0 %d %d", ctr, mapFile, strings.TrimSpace(out), off, backend.UIDSliceSize)
			}
		}
	}

	// Verify iso-a's live container wrote /vault/secret.txt under its own host subuid/subgid slice.
	subUIDStart, subGIDStart, okSub := subid.LookupUserStarts("sublet-runtime")
	if !okSub {
		t.Fatal("could not resolve /etc/subuid and /etc/subgid starts for sublet-runtime")
	}
	wantHostUID, okUID := subid.HostID(subUIDStart, offsets[appA], 0)
	wantHostGID, okGID := subid.HostID(subGIDStart, offsets[appA], 0)
	if !okUID || !okGID {
		t.Fatalf("failed to compute host UID/GID for %s offset=%d", appA, offsets[appA])
	}
	statOut, err := exec.CommandContext(t.Context(), "sudo", "-n", "stat", "-c", "%u:%g", filepath.Join("/var/lib/sublet/apps", appA, "volumes/vault/secret.txt")).CombinedOutput()
	if err != nil {
		t.Fatalf("stat %s volume file: %v (%s)", appA, err, statOut)
	}
	wantOwner := fmt.Sprintf("%d:%d", wantHostUID, wantHostGID)
	if strings.TrimSpace(string(statOut)) != wantOwner {
		t.Fatalf("%s volume file owner = %q, want %q", appA, strings.TrimSpace(string(statOut)), wantOwner)
	}

	// Positive control: host can reach iso-a's published 127.0.0.1:<isoAPort>/healthz.
	resp, err := (&http.Client{Timeout: 3 * time.Second}).Get(fmt.Sprintf("http://127.0.0.1:%d/healthz", isoAPort))
	if err != nil {
		t.Fatalf("positive control failed: host could not reach iso-a on 127.0.0.1:%d: %v", isoAPort, err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("positive control status = %d, want 200", resp.StatusCode)
	}

	// Inspect iso-c's container IP on its isolate=strict Podman bridge network (app_iso-c_net).
	ipCOut := strings.TrimSpace(runAs(t, "sublet-runtime", "", "bash", "-c",
		`export XDG_RUNTIME_DIR=/run/user/$(id -u); podman inspect --format '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' systemd-app_iso-c_web-blue`))
	if net.ParseIP(ipCOut) == nil {
		t.Fatalf("could not determine valid bridge IP for iso-c container, got %q", ipCOut)
	}

	// 1. Cross-app volume UID-slice isolation:
	// Use iso-b's and iso-d's real allocated 65k UID slices; even as container root (UID 0),
	// reading iso-a's 0700/0600 volume file MUST fail with EACCES.
	for _, otherApp := range []string{appB, appD} {
		otherOffset := offsets[otherApp]
		outVol := runAsExpectFail(t, "sublet-runtime", "bash", "-c", fmt.Sprintf(
			`export XDG_RUNTIME_DIR=/run/user/$(id -u); podman run --rm --uidmap 0:%d:65536 --gidmap 0:%d:65536 --network=pasta:--no-map-gw -v /var/lib/sublet/apps/%s/volumes/vault:/stolen:ro %s read /stolen/secret.txt`,
			otherOffset, otherOffset, appA, builtImg,
		))
		if !strings.Contains(outVol, "EACCES:") || !strings.Contains(strings.ToLower(outVol), "permission denied") {
			t.Fatalf("expected EACCES reading %s volume under %s UID slice %d, got:\n%s", appA, otherApp, otherOffset, outVol)
		}
	}

	// 2. Live container-to-host loopback & control-plane isolation from BOTH single-container (iso-b)
	// and multi-container isolate=strict (iso-d) live containers.
	execBlocked := func(container, target, label string) {
		t.Helper()
		out := runAsExpectFail(t, "sublet-runtime", "bash", "-c", fmt.Sprintf(
			`export XDG_RUNTIME_DIR=/run/user/$(id -u); podman exec %s /probe dial %s`,
			container, target,
		))
		if !strings.Contains(out, "BLOCKED:") {
			t.Fatalf("expected probe BLOCKED output for %s (%s from %s), got:\n%s", label, target, container, out)
		}
	}

	isoAPortAddr := fmt.Sprintf("127.0.0.1:%d", isoAPort)
	for _, ctr := range []string{"systemd-app_iso-b_web-blue", "systemd-app_iso-d_web-blue"} {
		execBlocked(ctr, isoAPortAddr, "loopback SSRF to iso-a")
		execBlocked(ctr, "127.0.0.1:18000", "Traefik loopback API :18000")
		execBlocked(ctr, "127.0.0.1:17443", "Traefik internal listener :17443")
	}

	// 3. Cross-bridge isolate=strict isolation: live iso-d container cannot reach iso-c's bridge IP.
	execBlocked("systemd-app_iso-d_web-blue", net.JoinHostPort(ipCOut, "3000"), "cross-bridge isolate=strict to iso-c")

	// 4. Live nftables policy verification + counter proof across LAN/gateway probes.
	rtUID := lookupHostUID(t, "sublet-runtime")
	bldUID := lookupHostUID(t, "sublet-builder")
	beforeNFT := readLiveNFTables(t)
	if err := hostsync.VerifyPolicyText(beforeNFT, rtUID, bldUID, true); err != nil {
		t.Fatalf("live inet sublet_egress policy verification failed: %v\n%s", err, beforeNFT)
	}
	beforePkts, _, foundBefore := hostsync.ParseLiveRejectCounters(beforeNFT)
	if !foundBefore {
		t.Fatalf("could not parse live nftables reject counters before probes:\n%s", beforeNFT)
	}

	for _, ctr := range []string{"systemd-app_iso-b_web-blue", "systemd-app_iso-d_web-blue"} {
		execBlocked(ctr, "169.254.1.2:22", "host gateway 169.254.1.2:22")
		execBlocked(ctr, "192.168.0.1:80", "RFC1918 LAN 192.168.0.1:80")
		execBlocked(ctr, "10.0.0.1:80", "RFC1918 10/8 10.0.0.1:80")
		execBlocked(ctr, "172.16.0.1:80", "RFC1918 172.16/12 172.16.0.1:80")
		execBlocked(ctr, "[fe80::1]:80", "IPv6 link-local [fe80::1]:80")
		execBlocked(ctr, "[fd00::1]:80", "IPv6 ULA [fd00::1]:80")
	}

	// Positive DNS controls: same-app bridge DNS (iso-c web -> worker) and port-53 DNS egress.
	sameAppDNS := runAs(t, "sublet-runtime", "", "bash", "-c",
		`export XDG_RUNTIME_DIR=/run/user/$(id -u); podman exec systemd-app_iso-c_web-blue /probe dns systemd-app_iso-c_worker-bg`)
	if !strings.Contains(sameAppDNS, "RESOLVED:") {
		t.Fatalf("expected same-app bridge DNS to resolve worker, got:\n%s", sameAppDNS)
	}
	for _, ctr := range []string{"systemd-app_iso-b_web-blue", "systemd-app_iso-d_web-blue"} {
		dns53Out := runAs(t, "sublet-runtime", "", "bash", "-c", fmt.Sprintf(
			`export XDG_RUNTIME_DIR=/run/user/$(id -u); podman exec %s /probe dns53`, ctr,
		))
		if !strings.Contains(dns53Out, "DNS53_OK:") {
			t.Fatalf("expected port-53 DNS to succeed from %s, got:\n%s", ctr, dns53Out)
		}
	}

	afterNFT := readLiveNFTables(t)
	afterPkts, _, foundAfter := hostsync.ParseLiveRejectCounters(afterNFT)
	if !foundAfter {
		t.Fatalf("could not parse live nftables reject counters after probes:\n%s", afterNFT)
	}
	if afterPkts <= beforePkts {
		t.Fatalf("expected live nftables reject packet counter to strictly increase across LAN/gateway probes: before=%d after=%d\n%s",
			beforePkts, afterPkts, afterNFT)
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

	// sublet-stats cannot access /var/lib/sublet/apps, runtime secrets, or /etc/sublet/egress.toml.
	if err := exec.CommandContext(t.Context(), "id", "-u", "sublet-stats").Run(); err != nil {
		if os.Getenv("SUBLET_ALLOW_SKIP_STATS") == "1" {
			t.Skipf("sublet-stats user not present (SUBLET_ALLOW_SKIP_STATS=1): %v", err)
		}
		t.Fatalf("sublet-stats user missing (set SUBLET_ALLOW_SKIP_STATS=1 to skip): %v", err)
	}
	runAsExpectFail(t, "sublet-stats", "ls", "/var/lib/sublet/apps")
	runAsExpectFail(t, "sublet-stats", "ls", "/var/lib/sublet/runtime/.local/share/containers/storage/secrets")
	runAsExpectFail(t, "sublet-stats", "cat", "/etc/sublet/egress.toml")
}

func TestDoctorPassesOnLiveHost(t *testing.T) {
	subletBin := buildSubletBinary(t)
	cmd := exec.CommandContext(t.Context(), "sudo", "-n", subletBin, "doctor", "--json")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("sublet doctor failed on live host: %v\n%s", err, out)
	}
}
