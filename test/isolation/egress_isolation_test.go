//go:build linux && isolation

package isolation_test

import (
	"bytes"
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

func buildEgressProbeImage(t *testing.T, subletBin, app, tag, caPEM string) (image, stageName string) {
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

func tlsCfg(sni string) *tls.Config {
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM([]byte(testCAPEM))
	return &tls.Config{ServerName: sni, RootCAs: pool}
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
			Transport: &http.Transport{TLSClientConfig: tlsCfg(os.Args[3])},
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
	if len(os.Args) >= 4 && os.Args[1] == "uds-https" {
		sockPath := os.Args[2]
		sni := os.Args[3]
		client := &http.Client{
			Timeout: 4 * time.Second,
			Transport: &http.Transport{
				DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
					return (&net.Dialer{Timeout: 2 * time.Second}).DialContext(ctx, "unix", sockPath)
				},
				TLSClientConfig: tlsCfg(sni),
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
	http.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprintln(w, "ok") })
	_ = http.ListenAndServe(":3000", nil)
}
`, caPEM)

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
	// Skip cleanly if the host hasn't installed the sublet-egress systemd unit yet.
	if _, err := os.Stat("/usr/lib/systemd/system/sublet-egress.service"); err != nil {
		t.Skipf("sublet-egress.service not installed on host (install updated sublet.deb first): %v", err)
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

	const appOK = "eg-ok"
	const tag = "v1"
	imgOK := fmt.Sprintf("localhost/sublet-%s:%s", appOK, tag)

	cleanupApp := func() {
		runAsBestEffort("sublet-runtime", subletBin, "rm", "--purge-data", appOK)
		runAsBestEffort("sublet-runtime", "bash", "-c", fmt.Sprintf("export XDG_RUNTIME_DIR=/run/user/$(id -u); podman rmi -f %s", imgOK))
		runAsBestEffort("sublet-builder", "bash", "-c", fmt.Sprintf("export XDG_RUNTIME_DIR=/run/user/$(id -u); podman rmi -f %s", imgOK))
		_ = exec.Command("sudo", "-n", "rm", "-rf", filepath.Join("/srv/sublet/telemetry/apps", appOK)).Run()
	}
	cleanupApp()
	t.Cleanup(cleanupApp)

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
`, tlsLn.Addr().String(), appOK, tcpLn.Addr().String(), appOK)

	writeCmd := exec.CommandContext(t.Context(), "sudo", "-n", "tee", cfgPath)
	writeCmd.Stdin = strings.NewReader(testCfg)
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

	// Verify 0640 root:sublet-egress blocks sublet-builder and sublet-ingress from reading egress.toml.
	runAsExpectFail(t, "sublet-builder", "cat", cfgPath)
	runAsExpectFail(t, "sublet-ingress", "cat", cfgPath)

	// 3. Build and deploy eg-ok (single-container manifest; egress.toml auto-wires isolated net + sidecar).
	builtImg, stageName := buildEgressProbeImage(t, subletBin, appOK, tag, caPEM)
	manifestOK := `
app = "eg-ok"
domains = ["eg-ok.sublet.test"]
[web]
port = 3000
healthcheck = "/healthz"
`
	_ = runAs(t, "sublet-runtime", manifestOK, subletBin, "_server", "deploy", "--stage", stageName, "--image", builtImg)
	runAs(t, "sublet-builder", "", subletBin, "_build", "--cleanup", stageName)

	// 4. Authorized app -> allowed SNI via aardvark-dns alias + sidecar + sublet-egress succeeds with full TLS verification.
	outOK := runAs(t, "sublet-runtime", "", "bash", "-c",
		`export XDG_RUNTIME_DIR=/run/user/$(id -u); podman exec systemd-app_eg-ok_web-blue /probe https https://auth.example.com/oidc auth.example.com`)
	if !strings.Contains(outOK, `HTTPS_OK:200:{"issuer":"https://auth.example.com"}`) {
		t.Fatalf("expected authorized SNI HTTPS to succeed, got:\n%s", outOK)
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

	// 8. Unauthorized sibling UID slice -> direct connect to sni.sock is rejected by kernel SO_PEERCRED.
	egOffset := readAppUIDOffset(t, appOK)
	otherOffset := egOffset + 65536
	outDenied := runAsExpectFail(t, "sublet-runtime", "bash", "-c", fmt.Sprintf(
		`export XDG_RUNTIME_DIR=/run/user/$(id -u); podman run --rm --uidmap 0:%d:65536 --gidmap 0:%d:65536 --network=pasta:--no-map-gw -v /run/sublet-egress/sni.sock:/sni.sock:rw %s uds-https /sni.sock auth.example.com`,
		otherOffset, otherOffset, builtImg,
	))
	if !strings.Contains(outDenied, "UDS_DENIED:") {
		t.Fatalf("expected unauthorized UID slice to be rejected by SO_PEERCRED (UDS_DENIED), got:\n%s", outDenied)
	}

	// 9. `sudo sublet doctor --json` passes with live egress allowlist active.
	docOut, err := exec.CommandContext(t.Context(), "sudo", "-n", subletBin, "doctor", "--json").CombinedOutput()
	if err != nil {
		t.Fatalf("sublet doctor failed with active egress config: %v\n%s", err, docOut)
	}
	if !strings.Contains(string(docOut), `"name":"egress-allowlist","status":"ok"`) {
		t.Fatalf("expected egress-allowlist ok in doctor JSON:\n%s", docOut)
	}
}
