//go:build linux && podman

package podman_test

import (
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
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/benalbrecht/sublet/internal/diagnose"
	"github.com/benalbrecht/sublet/internal/tlsconfig"
)

func runRoot(t *testing.T, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "sudo", append([]string{"-n", "--"}, args...)...)
	cmd.Dir = "/tmp"
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("sudo %v failed: %v\nstdout: %s\nstderr: %s", args, err, stdout.String(), stderr.String())
	}
	return stdout.String()
}

func runRootBestEffort(args ...string) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sudo", append([]string{"-n", "--"}, args...)...)
	cmd.Dir = "/tmp"
	_ = cmd.Run()
}

type fileBackup struct {
	path    string
	existed bool
	data    []byte
	mode    string
	owner   string
}

func backupRootFile(t *testing.T, path string) fileBackup {
	t.Helper()
	b := fileBackup{path: path}
	out, err := exec.CommandContext(t.Context(), "sudo", "-n", "stat", "-c", "%a %u:%g", path).Output()
	if err != nil {
		return b
	}
	parts := strings.Fields(strings.TrimSpace(string(out)))
	if len(parts) == 2 {
		b.mode = parts[0]
		b.owner = parts[1]
	}
	raw, err := exec.CommandContext(t.Context(), "sudo", "-n", "cat", path).Output()
	if err != nil {
		return b
	}
	b.existed = true
	b.data = raw
	return b
}

func restoreRootFile(b fileBackup) {
	if !b.existed {
		runRootBestEffort("rm", "-f", b.path)
		return
	}
	tmp, err := os.CreateTemp("", "sublet-restore-*")
	if err != nil {
		return
	}
	tmpPath := tmp.Name()
	_, _ = tmp.Write(b.data)
	_ = tmp.Close()
	defer func() { _ = os.Remove(tmpPath) }()
	runRootBestEffort("cp", tmpPath, b.path)
	if b.owner != "" {
		runRootBestEffort("chown", b.owner, b.path)
	}
	if b.mode != "" {
		runRootBestEffort("chmod", b.mode, b.path)
	}
}

func generateSelfSignedCertKey(t *testing.T, cn string, dnsNames []string, ips []net.IP, issuerCN string, isCA bool) (certPEM, keyPEM []byte) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate ecdsa key: %v", err)
	}
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(now.UnixNano()),
		Subject:               pkix.Name{CommonName: cn},
		Issuer:                pkix.Name{CommonName: issuerCN},
		DNSNames:              dnsNames,
		IPAddresses:           ips,
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(30 * 24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  isCA,
	}
	if isCA {
		tmpl.KeyUsage |= x509.KeyUsageCertSign
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("create cert: %v", err)
	}
	keyDER, err := x509.MarshalECPrivateKey(priv)
	if err != nil {
		t.Fatalf("marshal key: %v", err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
}

func freeLoopbackPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("allocate loopback port: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

func traefikInternalClient(sni string) *http.Client {
	dialer := &net.Dialer{Timeout: 2 * time.Second}
	return &http.Client{
		Timeout: 3 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true, ServerName: sni},
			DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
				return dialer.DialContext(ctx, network, "127.0.0.1:17443")
			},
		},
	}
}

func TestPodmanTLSLifecycleAndPebbleACME(t *testing.T) {
	subletBin := buildSubletBinary(t)

	// Snapshot host Traefik TLS state so the VM is always restored cleanly.
	backups := []fileBackup{
		backupRootFile(t, tlsconfig.DefaultConfigPath),
		backupRootFile(t, tlsconfig.DefaultEnvPath),
		backupRootFile(t, tlsconfig.DefaultInternalTLSPath),
		backupRootFile(t, filepath.Join(tlsconfig.DefaultCertsDir, tlsconfig.ACMEProdStorage)),
		backupRootFile(t, filepath.Join(tlsconfig.DefaultCertsDir, tlsconfig.WildcardCertFile)),
		backupRootFile(t, filepath.Join(tlsconfig.DefaultCertsDir, tlsconfig.WildcardKeyFile)),
	}
	pebbleCAPath := filepath.Join(tlsconfig.DefaultCertsDir, "pebble-e2e-ca.pem")
	t.Cleanup(func() {
		runRootBestEffort("rm", "-f", pebbleCAPath)
		for _, b := range backups {
			restoreRootFile(b)
		}
		runRootBestEffort("systemctl", "restart", tlsconfig.TraefikServiceName)
	})

	// Deploy a minimal scratch app with visibility = "both".
	const (
		app    = "tls-e2e"
		domain = "tls-e2e.example.test"
	)
	const mainGo = `package main
import (
	"fmt"
	"net/http"
)
func main() {
	http.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprintln(w, "ok") })
	http.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprintln(w, "tls-e2e-ok") })
	_ = http.ListenAndServe(":8080", nil)
}
`
	const dockerfile = "FROM scratch\nCOPY app /app\nENTRYPOINT [\"/app\"]\n"
	srcDir := buildScratchGoFixture(t, mainGo, dockerfile)
	manifestRaw := fmt.Sprintf(`app = %q
[[routes]]
port = 8080
domains = [%q]
visibility = "both"

[web]
healthcheck = "/healthz"
`, app, domain)

	t.Cleanup(func() {
		runAsBestEffort("sublet-runtime", subletBin, "rm", "--purge-data", "--yes", app)
	})

	img, stageName := buildAndStage(t, subletBin, app, "v1", srcDir)
	runAs(t, "sublet-runtime", manifestRaw, subletBin, "_server", "deploy", "--app", app, "--image", img, "--stage", stageName)

	// 1. Verify public HTTPS inheritance (:443) and sublet-internal snicheck 421 (:17443).
	pubReq, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://"+domain+"/", nil)
	pubResp, err := traefikClient(domain).Do(pubReq)
	if err != nil {
		t.Fatalf("public HTTPS request failed: %v", err)
	}
	_ = pubResp.Body.Close()
	if pubResp.StatusCode != http.StatusOK {
		t.Fatalf("public HTTPS status=%d want 200", pubResp.StatusCode)
	}

	intReqOK, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://"+domain+"/", nil)
	intRespOK, err := traefikInternalClient(domain).Do(intReqOK)
	if err != nil {
		t.Fatalf("sublet-internal matching SNI failed: %v", err)
	}
	_ = intRespOK.Body.Close()
	if intRespOK.StatusCode != http.StatusOK {
		t.Fatalf("sublet-internal matching SNI status=%d want 200", intRespOK.StatusCode)
	}

	intReq421, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://"+domain+"/", nil)
	intResp421, err := traefikInternalClient("wrong-sni.example.test").Do(intReq421)
	if err != nil {
		t.Fatalf("sublet-internal mismatched SNI request error: %v", err)
	}
	_ = intResp421.Body.Close()
	if intResp421.StatusCode != http.StatusMisdirectedRequest {
		t.Fatalf("sublet-internal mismatched SNI status=%d want 421", intResp421.StatusCode)
	}

	// 2. Test `sublet tls wildcard` + `sublet diagnose` + `sublet doctor --probe`.
	certDir := worldReadableTempDir(t, "sublet-tls-wild-*")
	wildCert, wildKey := generateSelfSignedCertKey(t, "*.example.test", []string{"*.example.test"}, nil, "Sublet E2E Wildcard CA", false)
	wildCertPath := filepath.Join(certDir, "wild.crt")
	wildKeyPath := filepath.Join(certDir, "wild.key")
	if err := os.WriteFile(wildCertPath, wildCert, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(wildKeyPath, wildKey, 0o600); err != nil {
		t.Fatal(err)
	}
	runRoot(t, subletBin, "tls", "wildcard", "--cert", wildCertPath, "--key", wildKeyPath, "--redirect")

	var stUnpriv tlsconfig.StatusReport
	if err := json.Unmarshal([]byte(runAs(t, "sublet-runtime", "", subletBin, "tls", "status", "--json")), &stUnpriv); err != nil {
		t.Fatalf("unmarshal unprivileged wildcard tls status: %v", err)
	}
	if stUnpriv.Mode != "wildcard" || !stUnpriv.RedirectHTTP {
		t.Fatalf("unexpected unprivileged wildcard tls status: %+v", stUnpriv)
	}
	var stRoot tlsconfig.StatusReport
	if err := json.Unmarshal([]byte(runRoot(t, subletBin, "tls", "status", "--json")), &stRoot); err != nil {
		t.Fatalf("unmarshal root wildcard tls status: %v", err)
	}
	if stRoot.Mode != "wildcard" || !stRoot.RedirectHTTP || !stRoot.InternalTLSManaged || len(stRoot.Certificates) == 0 {
		t.Fatalf("unexpected root wildcard tls status: %+v", stRoot)
	}

	var diagWild diagnose.Report
	if err := json.Unmarshal([]byte(runAs(t, "sublet-runtime", "", subletBin, "diagnose", "-a", app, "--json")), &diagWild); err != nil {
		t.Fatalf("unmarshal wildcard diagnose: %v", err)
	}
	if !diagWild.OK || len(diagWild.TLS) != 1 || !diagWild.TLS[0].OK || !diagWild.TLS[0].SANMatch || diagWild.TLS[0].Classification != "custom/wildcard" {
		t.Fatalf("unexpected wildcard diagnose TLS hop: %+v", diagWild.TLS)
	}
	runRoot(t, subletBin, "doctor", "--probe")

	// 3. Test real ACME issuance with local Pebble CA (if installed on the VM).
	pebbleBin, lookErr := exec.LookPath("pebble")
	if lookErr == nil {
		t.Run("pebble-acme", func(t *testing.T) {
			pebbleDir := worldReadableTempDir(t, "sublet-pebble-*")
			pCert, pKey := generateSelfSignedCertKey(t, "127.0.0.1", []string{"localhost"}, []net.IP{net.ParseIP("127.0.0.1")}, "Sublet Pebble Test Root", true)
			pCertPath := filepath.Join(pebbleDir, "pebble.pem")
			pKeyPath := filepath.Join(pebbleDir, "pebble.key")
			if err := os.WriteFile(pCertPath, pCert, 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(pKeyPath, pKey, 0o600); err != nil {
				t.Fatal(err)
			}
			// Place Pebble's CA cert inside /var/lib/sublet/traefik/certs/ so sublet-traefik.service can read it.
			runRoot(t, "install", "-o", "sublet-ingress", "-g", "sublet-ingress", "-m", "0644", pCertPath, pebbleCAPath)

			acmePort := freeLoopbackPort(t)
			mgmtPort := freeLoopbackPort(t)
			pebbleCfg := fmt.Sprintf(`{
  "pebble": {
    "listenAddress": "127.0.0.1:%d",
    "managementListenAddress": "127.0.0.1:%d",
    "certificate": %q,
    "privateKey": %q,
    "httpPort": 80,
    "tlsPort": 443
  }
}`, acmePort, mgmtPort, pCertPath, pKeyPath)
			cfgPath := filepath.Join(pebbleDir, "pebble-config.json")
			if err := os.WriteFile(cfgPath, []byte(pebbleCfg), 0o644); err != nil {
				t.Fatal(err)
			}

			pebbleCmd := exec.CommandContext(t.Context(), pebbleBin, "-config", cfgPath)
			pebbleCmd.Env = append(os.Environ(), "PEBBLE_VA_ALWAYS_VALID=1", "PEBBLE_WFE_NONCEREJECT=0")
			var pebbleOut bytes.Buffer
			pebbleCmd.Stdout = &pebbleOut
			pebbleCmd.Stderr = &pebbleOut
			if err := pebbleCmd.Start(); err != nil {
				t.Fatalf("start pebble: %v", err)
			}
			t.Cleanup(func() {
				if pebbleCmd.Process != nil {
					_ = pebbleCmd.Process.Kill()
					_ = pebbleCmd.Wait()
				}
			})

			caURL := fmt.Sprintf("https://127.0.0.1:%d/dir", acmePort)
			waitForHTTPSReady(t, caURL, &pebbleOut)

			envFile := filepath.Join(pebbleDir, "traefik.env")
			if err := os.WriteFile(envFile, []byte("LEGO_CA_CERTIFICATES="+pebbleCAPath+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			// Reset acme.json before switching to Pebble so fresh issuance is guaranteed.
			runRoot(t, "truncate", "-s", "0", filepath.Join(tlsconfig.DefaultCertsDir, tlsconfig.ACMEProdStorage))
			runRoot(t, subletBin, "tls", "acme", "--email", "ops@example.test", "--challenge", "http", "--ca-server", caURL, "--env-file", envFile)

			// Trigger an HTTPS handshake so Traefik issues the Pebble cert, then poll `sublet diagnose`.
			deadline := time.Now().Add(20 * time.Second)
			var lastDiag diagnose.Report
			var lastDiagRaw string
			for time.Now().Before(deadline) {
				req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://"+domain+"/", nil)
				if resp, rErr := traefikClient(domain).Do(req); rErr == nil {
					_ = resp.Body.Close()
				}
				cmd := exec.CommandContext(t.Context(), "sudo", "-n", "-H", "-u", "sublet-runtime", "--", subletBin, "diagnose", "-a", app, "--json")
				cmd.Dir = "/tmp"
				raw, _ := cmd.Output()
				lastDiagRaw = string(raw)
				if err := json.Unmarshal(raw, &lastDiag); err == nil && lastDiag.OK && len(lastDiag.TLS) == 1 {
					h := lastDiag.TLS[0]
					if h.OK && h.SANMatch && h.Classification != "TRAEFIK DEFAULT CERT" && strings.Contains(strings.ToLower(h.Issuer), "pebble") {
						break
					}
				}
				time.Sleep(500 * time.Millisecond)
			}
			if !lastDiag.OK || len(lastDiag.TLS) != 1 || !lastDiag.TLS[0].OK || !strings.Contains(strings.ToLower(lastDiag.TLS[0].Issuer), "pebble") {
				t.Fatalf("expected Pebble-issued cert in diagnose, got %+v\nraw:\n%s\npebble log:\n%s", lastDiag.TLS, lastDiagRaw, pebbleOut.String())
			}

			// Verify `sudo sublet tls status --json` sees the issued ACME cert in acme.json.
			var acmeSt tlsconfig.StatusReport
			if err := json.Unmarshal([]byte(runRoot(t, subletBin, "tls", "status", "--json")), &acmeSt); err != nil {
				t.Fatalf("unmarshal acme tls status: %v", err)
			}
			hasACMECert := false
			for _, c := range acmeSt.Certificates {
				if c.Source == "acme" && c.Domain == domain {
					hasACMECert = true
					break
				}
			}
			if acmeSt.Mode != "acme" || acmeSt.StorageReadable == nil || !*acmeSt.StorageReadable || !hasACMECert {
				t.Fatalf("expected readable ACME cert (source=acme, domain=%s) in tls status, got %+v", domain, acmeSt)
			}
			runRoot(t, subletBin, "doctor", "--probe")
		})
	} else if !errors.Is(lookErr, exec.ErrNotFound) {
		t.Fatalf("lookup pebble: %v", lookErr)
	}

	// 4. Test `sublet tls disable` restores self-signed default cleanly.
	runRoot(t, subletBin, "tls", "disable")
	var disSt tlsconfig.StatusReport
	if err := json.Unmarshal([]byte(runAs(t, "sublet-runtime", "", subletBin, "tls", "status", "--json")), &disSt); err != nil {
		t.Fatalf("unmarshal disabled tls status: %v", err)
	}
	if disSt.Mode != "self-signed" || disSt.RedirectHTTP {
		t.Fatalf("expected self-signed mode after disable, got %+v", disSt)
	}
	runRoot(t, subletBin, "doctor", "--probe")
}

func waitForHTTPSReady(t *testing.T, url string, logs *bytes.Buffer) {
	t.Helper()
	client := &http.Client{
		Timeout:   time.Second,
		Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}},
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
		resp, err := client.Do(req)
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("pebble did not become ready at %s\nlogs:\n%s", url, logs.String())
}
