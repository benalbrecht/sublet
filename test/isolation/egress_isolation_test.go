//go:build linux && isolation

package isolation_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json/v2"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func firstNonLoopbackIPv4(t *testing.T) string {
	t.Helper()
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		t.Fatalf("InterfaceAddrs: %v", err)
	}
	for _, a := range addrs {
		ipNet, ok := a.(*net.IPNet)
		if !ok || ipNet.IP == nil || ipNet.IP.IsLoopback() {
			continue
		}
		if v4 := ipNet.IP.To4(); v4 != nil {
			return v4.String()
		}
	}
	t.Fatal("no non-loopback IPv4 interface address found on test host")
	return ""
}

func makeIsolationTLSCert(t *testing.T, dnsName string) (tls.Certificate, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: dnsName},
		DNSNames:     []string{dnsName},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	certPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, certPEM
}

func buildEgressProbeImage(t *testing.T, subletBin, app, tag, caPEM, serverBody string) (image, stageName string) {
	t.Helper()
	dir := worldReadableTempDir(t, "sublet-eg-src-*")
	mainGo := fmt.Sprintf(`package main
import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"time"
)

const testCAPEM = %q
const serverBody = %q

func tlsCfg(sni string, insecure bool) *tls.Config {
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM([]byte(testCAPEM))
	return &tls.Config{ServerName: sni, RootCAs: pool, InsecureSkipVerify: insecure}
}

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
	if len(os.Args) >= 4 && os.Args[1] == "https" {
		client := &http.Client{
			Timeout:   4 * time.Second,
			Transport: &http.Transport{TLSClientConfig: tlsCfg(os.Args[3], false)},
		}
		resp, err := client.Get(os.Args[2])
		if err != nil {
			fmt.Println("HTTPS_ERR:", err)
			os.Exit(1)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		fmt.Printf("HTTPS_OK:%%d:%%s\n", resp.StatusCode, string(body))
		os.Exit(0)
	}
	if len(os.Args) >= 5 && os.Args[1] == "front" {
		// front <url> <sni> <hostHeader> (InsecureSkipVerify=true simulates compromised client)
		client := &http.Client{
			Timeout:   4 * time.Second,
			Transport: &http.Transport{TLSClientConfig: tlsCfg(os.Args[3], true)},
		}
		req, err := http.NewRequest(http.MethodGet, os.Args[2], nil)
		if err != nil {
			fmt.Println("FRONT_ERR:", err)
			os.Exit(1)
		}
		req.Host = os.Args[4]
		resp, err := client.Do(req)
		if err != nil {
			fmt.Println("FRONT_ERR:", err)
			os.Exit(1)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		fmt.Printf("FRONT_STATUS:%%d:%%s\n", resp.StatusCode, string(body))
		os.Exit(0)
	}
	if len(os.Args) >= 4 && os.Args[1] == "uds-https" {
		sockPath := os.Args[2]
		sni := os.Args[3]
		client := &http.Client{
			Timeout: 4 * time.Second,
			Transport: &http.Transport{
				DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
					return (&net.Dialer{Timeout: 2 * time.Second}).DialContext(ctx, "unix", sockPath)
				},
				TLSClientConfig: tlsCfg(sni, false),
			},
		}
		resp, err := client.Get("https://" + sni + "/oidc")
		if err != nil {
			fmt.Println("UDS_DENIED:", err)
			os.Exit(1)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		fmt.Printf("UDS_OK:%%d:%%s\n", resp.StatusCode, string(body))
		os.Exit(0)
	}
	if len(os.Args) >= 4 && os.Args[1] == "tcp" {
		c, err := net.DialTimeout("tcp", os.Args[2], 3*time.Second)
		if err != nil {
			fmt.Println("TCP_ERR:", err)
			os.Exit(1)
		}
		_, _ = c.Write([]byte(os.Args[3]))
		if tc, ok := c.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
		out, err := io.ReadAll(c)
		_ = c.Close()
		if err != nil {
			fmt.Println("TCP_ERR:", err)
			os.Exit(1)
		}
		fmt.Println("TCP_OK:" + string(out))
		os.Exit(0)
	}
	if len(os.Args) >= 3 && os.Args[1] == "tcp-hold" {
		c, err := net.DialTimeout("tcp", os.Args[2], 3*time.Second)
		if err != nil {
			fmt.Println("HOLD_ERR:", err)
			os.Exit(1)
		}
		defer c.Close()
		_, _ = c.Write([]byte("ping"))
		buf := make([]byte, 4)
		if _, err := io.ReadFull(c, buf); err != nil {
			fmt.Println("HOLD_ERR:", err)
			os.Exit(1)
		}
		fmt.Println("HOLD_READY")
		_ = c.SetReadDeadline(time.Now().Add(15 * time.Second))
		n, rErr := c.Read(buf)
		if rErr != nil && n == 0 {
			fmt.Println("HOLD_CLOSED")
			os.Exit(0)
		}
		fmt.Printf("HOLD_UNEXPECTED:%%d:%%v\n", n, rErr)
		os.Exit(1)
	}
	if len(os.Args) >= 3 && os.Args[1] == "lookup6" {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		ips, err := net.DefaultResolver.LookupIP(ctx, "ip6", os.Args[2])
		if err != nil || len(ips) == 0 {
			fmt.Println("NO_AAAA")
			os.Exit(0)
		}
		fmt.Println("LEAKED_AAAA:", ips)
		os.Exit(1)
	}
	http.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprintln(w, "ok") })
	http.HandleFunc("/id", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, serverBody) })
	_ = http.ListenAndServe(":3000", nil)
}
`, caPEM, serverBody)

	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte(mainGo), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), "go", "build", "-o", filepath.Join(dir, "probe"), filepath.Join(dir, "main.go"))
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("compile egress probe: %v\n%s", err, out)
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
	t.Cleanup(func() {
		runAsBestEffort("sublet-builder", subletBin, "_build", "--cleanup", bres.StageName)
	})
	return bres.Image, bres.StageName
}

func TestEgressBridgeSNIAndSOPEERCREDIsolation(t *testing.T) {
	allowSkip := os.Getenv("SUBLET_ALLOW_SKIP_EGRESS") == "1"
	if _, err := os.Stat("/usr/lib/systemd/system/sublet-egress.service"); err != nil {
		if allowSkip {
			t.Skipf("sublet-egress.service not installed (SUBLET_ALLOW_SKIP_EGRESS=1): %v", err)
		}
		t.Fatalf("sublet-egress.service not installed on host (install sublet.deb or set SUBLET_ALLOW_SKIP_EGRESS=1): %v", err)
	}
	if out, err := exec.CommandContext(t.Context(), "systemctl", "is-active", "sublet-egress.service").CombinedOutput(); err != nil || strings.TrimSpace(string(out)) != "active" {
		if allowSkip {
			t.Skipf("sublet-egress.service not active (SUBLET_ALLOW_SKIP_EGRESS=1): state=%q err=%v", strings.TrimSpace(string(out)), err)
		}
		t.Fatalf("sublet-egress.service is not active (state=%q err=%v; set SUBLET_ALLOW_SKIP_EGRESS=1 to skip)", strings.TrimSpace(string(out)), err)
	}

	subletBin := buildSubletBinary(t)
	lanIP := firstNonLoopbackIPv4(t)

	// 1. Start mock LAN HTTPS Keycloak server and raw TCP echo server on the host's LAN IP.
	cert, caPEM := makeIsolationTLSCert(t, "auth.example.com")
	tlsLn, err := tls.Listen("tcp", net.JoinHostPort(lanIP, "0"), &tls.Config{Certificates: []tls.Certificate{cert}})
	if err != nil {
		t.Fatalf("listen mock HTTPS on %s: %v", lanIP, err)
	}
	defer tlsLn.Close()
	mux := http.NewServeMux()
	mux.HandleFunc("/oidc", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"issuer":"https://auth.example.com"}`)
	})
	httpSrv := &http.Server{Handler: mux}
	go func() { _ = httpSrv.Serve(tlsLn) }()
	defer httpSrv.Close()

	tcpLn, err := net.Listen("tcp", net.JoinHostPort(lanIP, "0"))
	if err != nil {
		t.Fatalf("listen mock TCP on %s: %v", lanIP, err)
	}
	defer tcpLn.Close()
	go func() {
		for {
			c, err := tcpLn.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_, _ = io.Copy(conn, conn)
			}(c)
		}
	}()

	// 2. Back up and write /etc/sublet/egress.toml (0640 root:sublet-egress) and reload sublet-egress.
	const cfgPath = "/etc/sublet/egress.toml"
	origCfg, origErr := exec.CommandContext(t.Context(), "sudo", "-n", "cat", cfgPath).Output()
	writeEgressCfg := func(body string) {
		t.Helper()
		writeCmd := exec.CommandContext(t.Context(), "sudo", "-n", "tee", cfgPath)
		writeCmd.Stdin = strings.NewReader(body)
		if out, err := writeCmd.CombinedOutput(); err != nil {
			t.Fatalf("write %s: %v\n%s", cfgPath, err, out)
		}
		if out, err := exec.CommandContext(t.Context(), "sudo", "-n", "chown", "root:sublet-egress", cfgPath).CombinedOutput(); err != nil {
			t.Fatalf("chown %s: %v\n%s", cfgPath, err, out)
		}
		if out, err := exec.CommandContext(t.Context(), "sudo", "-n", "chmod", "0640", cfgPath).CombinedOutput(); err != nil {
			t.Fatalf("chmod %s: %v\n%s", cfgPath, err, out)
		}
		if out, err := exec.CommandContext(t.Context(), "sudo", "-n", "systemctl", "reload-or-restart", "sublet-egress.service").CombinedOutput(); err != nil {
			t.Fatalf("reload sublet-egress.service: %v\n%s", err, out)
		}
	}
	t.Cleanup(func() {
		if origErr == nil {
			cmd := exec.Command("sudo", "-n", "tee", cfgPath)
			cmd.Stdin = bytes.NewReader(origCfg)
			_ = cmd.Run()
			_ = exec.Command("sudo", "-n", "chown", "root:sublet-egress", cfgPath).Run()
			_ = exec.Command("sudo", "-n", "chmod", "0640", cfgPath).Run()
		}
		_ = exec.Command("sudo", "-n", "systemctl", "reload-or-restart", "sublet-egress.service").Run()
	})

	const (
		appOK    = "eg-ok"
		appKC    = "eg-kc"
		appVault = "eg-vault"
		tag      = "v1"
	)
	cleanupApp := func(app string) {
		img := fmt.Sprintf("localhost/sublet-%s:%s", app, tag)
		runAsBestEffort("sublet-runtime", subletBin, "rm", "--purge-data", "--yes", app)
		runAsBestEffort("sublet-runtime", "bash", "-c", fmt.Sprintf("export XDG_RUNTIME_DIR=/run/user/$(id -u); podman rmi -f %s", img))
		runAsBestEffort("sublet-builder", "bash", "-c", fmt.Sprintf("export XDG_RUNTIME_DIR=/run/user/$(id -u); podman rmi -f %s", img))
		_ = exec.Command("sudo", "-n", "rm", "-rf", filepath.Join("/var/lib/sublet/telemetry/apps", app)).Run()
	}
	for _, a := range []string{appOK, appKC, appVault} {
		cleanupApp(a)
		appName := a
		t.Cleanup(func() { cleanupApp(appName) })
	}

	// Verify local Traefik is listening on sublet-internal (127.0.0.1:17443) for the 421 fronting test.
	c, dErr := net.DialTimeout("tcp", "127.0.0.1:17443", 500*time.Millisecond)
	if dErr != nil {
		if allowSkip {
			t.Skipf("Traefik sublet-internal listener 127.0.0.1:17443 unreachable (SUBLET_ALLOW_SKIP_EGRESS=1): %v", dErr)
		}
		t.Fatalf("Traefik sublet-internal listener 127.0.0.1:17443 unreachable (set SUBLET_ALLOW_SKIP_EGRESS=1 to skip): %v", dErr)
	}
	_ = c.Close()
	hasLocalInternal := true

	localKCBlock := fmt.Sprintf(`
[services.local-kc]
target     = "127.0.0.1:17443"
sni        = ["eg-kc.sublet.test"]
alias      = "eg-kc.sublet.test"
port       = 443
allow_apps = [%q]
`, appOK)

	testCfg := fmt.Sprintf(`
[services.keycloak]
target     = %q
sni        = ["auth.example.com"]
alias      = "auth.example.com"
port       = 443
allow_apps = [%q]

[services.raw-echo]
target     = %q
alias      = "raw-echo"
port       = 5432
allow_apps = [%q]
%s`, tlsLn.Addr().String(), appOK, tcpLn.Addr().String(), appOK, localKCBlock)
	writeEgressCfg(testCfg)

	// Verify 0640 root:sublet-egress blocks sublet-builder and sublet-ingress from reading egress.toml.
	runAsExpectFail(t, "sublet-builder", "cat", cfgPath)
	runAsExpectFail(t, "sublet-ingress", "cat", cfgPath)

	// 3. Build and deploy eg-ok (single-container manifest; egress.toml auto-wires isolated net + sidecar).
	builtImg, stageName := buildEgressProbeImage(t, subletBin, appOK, tag, caPEM, "OK_APP")
	manifestOK := `
app = "eg-ok"
[[routes]]
port = 3000
domains = ["eg-ok.sublet.test"]
[web]
healthcheck = "/healthz"
`
	_ = runAs(t, "sublet-runtime", manifestOK, subletBin, "_server", "deploy", "--app", appOK, "--stage", stageName, "--image", builtImg)
	runAs(t, "sublet-builder", "", subletBin, "_build", "--cleanup", stageName)

	// 4. Authorized app -> allowed SNI via aardvark-dns alias + sidecar + sublet-egress succeeds with full TLS verification.
	outOK := runAs(t, "sublet-runtime", "", "bash", "-c",
		`export XDG_RUNTIME_DIR=/run/user/$(id -u); podman exec systemd-app_eg-ok_web-blue /probe https https://auth.example.com/oidc auth.example.com`)
	if !strings.Contains(outOK, `HTTPS_OK:200:{"issuer":"https://auth.example.com"}`) {
		t.Fatalf("expected authorized SNI HTTPS to succeed, got:\n%s", outOK)
	}

	// 4b. Verify aardvark-dns does not leak an upstream AAAA record for dotted FQDN alias.
	outAAAA := runAs(t, "sublet-runtime", "", "bash", "-c",
		`export XDG_RUNTIME_DIR=/run/user/$(id -u); podman exec systemd-app_eg-ok_web-blue /probe lookup6 auth.example.com`)
	if !strings.Contains(outAAAA, "NO_AAAA") {
		t.Fatalf("expected no leaked AAAA for auth.example.com, got:\n%s", outAAAA)
	}

	// 4c. Daemon restart resilience: restart sublet-egress.service WITHOUT touching eg-ok;
	// preserved per-socket directory mounts must allow eg-ok HTTPS to keep working immediately.
	if out, err := exec.CommandContext(t.Context(), "sudo", "-n", "systemctl", "restart", "sublet-egress.service").CombinedOutput(); err != nil {
		t.Fatalf("restart sublet-egress.service: %v\n%s", err, out)
	}
	outAfterRestart := runAs(t, "sublet-runtime", "", "bash", "-c",
		`export XDG_RUNTIME_DIR=/run/user/$(id -u); podman exec systemd-app_eg-ok_web-blue /probe https https://auth.example.com/oidc auth.example.com`)
	if !strings.Contains(outAfterRestart, `HTTPS_OK:200:{"issuer":"https://auth.example.com"}`) {
		t.Fatalf("expected HTTPS to survive sublet-egress restart (preserved dir mounts), got:\n%s", outAfterRestart)
	}

	// 5. Authorized app -> disallowed SNI through sidecar is rejected.
	outBadSNI := runAsExpectFail(t, "sublet-runtime", "bash", "-c",
		`export XDG_RUNTIME_DIR=/run/user/$(id -u); podman exec systemd-app_eg-ok_web-blue /probe https https://auth.example.com/oidc evil.example.com`)
	if !strings.Contains(outBadSNI, "HTTPS_ERR:") {
		t.Fatalf("expected disallowed SNI to fail with HTTPS_ERR, got:\n%s", outBadSNI)
	}

	// 6. Authorized app -> direct LAN IP dial is STILL rejected by nftables.
	outDirect := runAsExpectFail(t, "sublet-runtime", "bash", "-c",
		fmt.Sprintf(`export XDG_RUNTIME_DIR=/run/user/$(id -u); podman exec systemd-app_eg-ok_web-blue /probe dial %s`, tlsLn.Addr().String()))
	if !strings.Contains(outDirect, "BLOCKED:") {
		t.Fatalf("expected direct LAN dial to remain BLOCKED by nftables, got:\n%s", outDirect)
	}

	// 7. Authorized app -> raw TCP service succeeds through sidecar.
	outTCP := runAs(t, "sublet-runtime", "", "bash", "-c",
		`export XDG_RUNTIME_DIR=/run/user/$(id -u); podman exec systemd-app_eg-ok_web-blue /probe tcp raw-echo:5432 hello-egress`)
	if !strings.Contains(outTCP, "TCP_OK:hello-egress") {
		t.Fatalf("expected raw TCP echo through sidecar, got:\n%s", outTCP)
	}

	// 8. Cross-app Traefik 421 Misdirected Request anti-domain-fronting check on 127.0.0.1:17443,
	//    plus verification that visibility = "internal" is reachable via sublet-internal and 404 on public :443.
	if hasLocalInternal {
		imgKC, stageKC := buildEgressProbeImage(t, subletBin, appKC, tag, caPEM, "KC_BODY")
		manifestKC := "app = \"eg-kc\"\n[[routes]]\nport = 3000\ndomains = [\"eg-kc.sublet.test\"]\nvisibility = \"internal\"\n[web]\nhealthcheck = \"/healthz\"\n"
		_ = runAs(t, "sublet-runtime", manifestKC, subletBin, "_server", "deploy", "--app", appKC, "--stage", stageKC, "--image", imgKC)
		runAs(t, "sublet-builder", "", subletBin, "_build", "--cleanup", stageKC)

		imgVault, stageVault := buildEgressProbeImage(t, subletBin, appVault, tag, caPEM, "VAULT_SECRET")
		manifestVault := "app = \"eg-vault\"\n[[routes]]\nport = 3000\ndomains = [\"eg-vault.sublet.test\"]\nvisibility = \"both\"\n[web]\nhealthcheck = \"/healthz\"\n"
		_ = runAs(t, "sublet-runtime", manifestVault, subletBin, "_server", "deploy", "--app", appVault, "--stage", stageVault, "--image", imgVault)
		runAs(t, "sublet-builder", "", subletBin, "_build", "--cleanup", stageVault)

		// Public :443 MUST NOT route visibility="internal" eg-kc (Traefik returns 404).
		pubDialer := &net.Dialer{Timeout: 2 * time.Second}
		pubClient := &http.Client{
			Timeout: 3 * time.Second,
			Transport: &http.Transport{
				TLSClientConfig: &tls.Config{InsecureSkipVerify: true, ServerName: "eg-kc.sublet.test"},
				DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
					return pubDialer.DialContext(ctx, network, "127.0.0.1:443")
				},
			},
		}
		pubResp, pubErr := pubClient.Get("https://eg-kc.sublet.test/id")
		if pubErr != nil {
			t.Fatalf("public :443 probe for visibility=internal eg-kc failed: %v", pubErr)
		}
		_ = pubResp.Body.Close()
		if pubResp.StatusCode != http.StatusNotFound {
			t.Fatalf("visibility=internal app eg-kc returned HTTP %d on public :443, want 404", pubResp.StatusCode)
		}

		// Matching SNI + Host reaches eg-kc (200 KC_BODY) over sublet-egress -> 127.0.0.1:17443.
		outMatch := runAs(t, "sublet-runtime", "", "bash", "-c",
			`export XDG_RUNTIME_DIR=/run/user/$(id -u); podman exec systemd-app_eg-ok_web-blue /probe front https://eg-kc.sublet.test/id eg-kc.sublet.test eg-kc.sublet.test`)
		if !strings.Contains(outMatch, "FRONT_STATUS:200:KC_BODY") {
			t.Fatalf("expected matching SNI/Host to reach eg-kc, got:\n%s", outMatch)
		}

		// Mismatched SNI=eg-kc + Host=eg-vault MUST be rejected by Traefik snicheck with 421 Misdirected Request!
		outFront := runAs(t, "sublet-runtime", "", "bash", "-c",
			`export XDG_RUNTIME_DIR=/run/user/$(id -u); podman exec systemd-app_eg-ok_web-blue /probe front https://eg-kc.sublet.test/id eg-kc.sublet.test eg-vault.sublet.test`)
		if !strings.Contains(outFront, "FRONT_STATUS:421:") || strings.Contains(outFront, "VAULT_SECRET") {
			t.Fatalf("expected Traefik 421 Misdirected Request on cross-app SNI/Host fronting, got:\n%s", outFront)
		}
	}

	// 9. Unauthorized sibling UID slice -> direct connect to preserved sni/sni.sock is rejected by kernel SO_PEERCRED.
	egOffset := readAppUIDOffset(t, appOK)
	otherOffset := disjointUIDOffset(egOffset)
	outDenied := runAsExpectFail(t, "sublet-runtime", "bash", "-c", fmt.Sprintf(
		`export XDG_RUNTIME_DIR=/run/user/$(id -u); podman run --rm --uidmap 0:%d:65536 --gidmap 0:%d:65536 --network=pasta:--no-map-gw -v /run/sublet-egress/sni:/sni:rw %s uds-https /sni/sni.sock auth.example.com`,
		otherOffset, otherOffset, builtImg,
	))
	if !strings.Contains(outDenied, "UDS_DENIED:") {
		t.Fatalf("expected unauthorized UID slice to be rejected by SO_PEERCRED (UDS_DENIED), got:\n%s", outDenied)
	}

	// 10. Active-session revocation on `systemctl reload`: hold raw-echo open, revoke eg-ok, verify EOF.
	holdCtx, holdCancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer holdCancel()
	holdCmd := exec.CommandContext(holdCtx, "sudo", "-n", "-H", "-u", "sublet-runtime", "--", "env", "-u", "XDG_CONFIG_HOME", "-u", "XDG_DATA_HOME", "bash", "-c",
		`export XDG_RUNTIME_DIR=/run/user/$(id -u); podman exec systemd-app_eg-ok_web-blue /probe tcp-hold raw-echo:5432`)
	holdCmd.Dir = "/tmp"
	stdoutPipe, err := holdCmd.StdoutPipe()
	if err != nil {
		t.Fatalf("tcp-hold stdout pipe: %v", err)
	}
	var holdStderr bytes.Buffer
	holdCmd.Stderr = &holdStderr
	if err := holdCmd.Start(); err != nil {
		t.Fatalf("start tcp-hold: %v", err)
	}

	lineCh := make(chan string, 8)
	go func() {
		sc := bufio.NewScanner(stdoutPipe)
		for sc.Scan() {
			lineCh <- sc.Text()
		}
		close(lineCh)
	}()

	gotReady := false
	for !gotReady {
		select {
		case line, ok := <-lineCh:
			if !ok {
				_ = holdCmd.Wait()
				t.Fatalf("tcp-hold exited before HOLD_READY (stderr: %s)", holdStderr.String())
			}
			if strings.Contains(line, "HOLD_READY") {
				gotReady = true
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for HOLD_READY (stderr: %s)", holdStderr.String())
		}
	}

	revokedCfg := fmt.Sprintf(`
[services.keycloak]
target     = %q
sni        = ["auth.example.com"]
alias      = "auth.example.com"
port       = 443
allow_apps = [%q]
`, tlsLn.Addr().String(), appOK)
	writeEgressCfg(revokedCfg)

	var remaining []string
	for line := range lineCh {
		remaining = append(remaining, line)
	}
	if err := holdCmd.Wait(); err != nil {
		t.Fatalf("expected held raw TCP session to close cleanly on reload revocation: %v (stdout=%v stderr=%s)", err, remaining, holdStderr.String())
	}
	if !strings.Contains(strings.Join(remaining, "\n"), "HOLD_CLOSED") {
		t.Fatalf("expected HOLD_CLOSED after revocation reload, got stdout=%v stderr=%s", remaining, holdStderr.String())
	}

	// 11. `sudo sublet doctor --json` passes with live egress allowlist active.
	docOut, err := exec.CommandContext(t.Context(), "sudo", "-n", subletBin, "doctor", "--json").CombinedOutput()
	if err != nil {
		t.Fatalf("sublet doctor failed with active egress config: %v\n%s", err, docOut)
	}
	if !strings.Contains(string(docOut), `"name":"egress-allowlist","status":"ok"`) {
		t.Fatalf("expected egress-allowlist ok in doctor JSON:\n%s", docOut)
	}
}
