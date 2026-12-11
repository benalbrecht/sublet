package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json/v2"
	"encoding/pem"
	"io"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/tlsconfig"
)

const testTraefikStaticYAML = `api:
  dashboard: false
  debug: false
  insecure: false

entryPoints:
  web:
    address: ":80"
  websecure:
    address: ":443"
    http:
      tls: {}
  sublet-internal:
    address: "127.0.0.1:17443"
  sublet-api:
    address: "127.0.0.1:18000"

providers:
  providersThrottleDuration: 100ms
  file:
    directory: /var/lib/sublet/traefik/apps.d
    watch: true

accessLog:
  filePath: /var/lib/sublet/telemetry/traefik/access.log
  format: json
  fields:
    headers:
      defaultMode: drop
      names:
        User-Agent: keep
        Referer: keep
`

type tlsTestRoundTrip func(*http.Request) (*http.Response, error)

func (f tlsTestRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type tlsFakeRunner struct{}

func (tlsFakeRunner) Run(_ context.Context, c backend.Cmd) (backend.Result, error) {
	if c.Name == "systemctl" && len(c.Args) > 0 && c.Args[0] == "is-active" {
		return backend.Result{Stdout: "active\n"}, nil
	}
	return backend.Result{}, nil
}

func newTestTLSCLI(t *testing.T, euid int) (*cli, *bytes.Buffer, *bytes.Buffer, *tlsconfig.Manager) {
	t.Helper()
	tmp := t.TempDir()
	cfgPath := filepath.Join(tmp, "etc", "traefik.yml")
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, []byte(testTraefikStaticYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	mgr := &tlsconfig.Manager{
		ConfigPath:      cfgPath,
		EnvPath:         filepath.Join(tmp, "etc", "traefik.env"),
		CertsDir:        filepath.Join(tmp, "certs"),
		InternalTLSPath: filepath.Join(tmp, "apps.d", "_internal", "tls.yml"),
		TraefikAPIURL:   "http://127.0.0.1:18000",
		Runner:          tlsFakeRunner{},
		HTTPClient: &http.Client{
			Transport: tlsTestRoundTrip(func(_ *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader("router not found: app-_sublet-health@file")), Header: make(http.Header)}, nil
			}),
		},
		LookupUser:    func(string) (int, int, error) { return 1000, 1000, nil },
		Chown:         func(string, int, int) error { return nil },
		HealthTimeout: 200 * time.Millisecond,
		PollInterval:  10 * time.Millisecond,
	}
	var stdout, stderr bytes.Buffer
	c := &cli{
		stdin:      strings.NewReader(""),
		stdout:     &stdout,
		stderr:     &stderr,
		getenv:     func(string) string { return "" },
		homeDir:    func() (string, error) { return tmp, nil },
		getwd:      func() (string, error) { return tmp, nil },
		goos:       "linux",
		geteuid:    func() int { return euid },
		tlsManager: func() *tlsconfig.Manager { return mgr },
	}
	return c, &stdout, &stderr, mgr
}

func generateCLITestCertKey(t *testing.T, dir string) (certPath, keyPath string) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "*.example.test"},
		DNSNames:     []string{"*.example.test"},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(30 * 24 * time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	certPath = filepath.Join(dir, "wild.crt")
	keyPath = filepath.Join(dir, "wild.key")
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	return certPath, keyPath
}

func TestTLSMutatingCommandsRejectRemoteHost(t *testing.T) {
	dir := t.TempDir()
	certPath, keyPath := generateCLITestCertKey(t, dir)
	cases := [][]string{
		{"-H", "prod.example.com", "tls", "acme", "--staging"},
		{"-H", "prod.example.com", "tls", "wildcard", "--cert", certPath, "--key", keyPath},
		{"-H", "prod.example.com", "tls", "disable"},
	}
	for _, args := range cases {
		c, _, _, _ := newTestTLSCLI(t, 1000)
		err := c.run(t.Context(), args)
		if err == nil || !strings.Contains(err.Error(), "sudo") {
			t.Fatalf("args=%v: expected remote rejection with sudo hint, got %v", args, err)
		}
	}
}

func TestTLSStatusForwardsRemote(t *testing.T) {
	c, _, _, _ := newTestTLSCLI(t, 1000)
	var gotCmd backend.Cmd
	c.passthrough = func(_ context.Context, cmd backend.Cmd) error {
		gotCmd = cmd
		return nil
	}
	if err := c.run(t.Context(), []string{"-H", "prod.example.com", "tls", "status", "--json"}); err != nil {
		t.Fatalf("remote tls status --json: %v", err)
	}
	joined := strings.Join(gotCmd.Args, " ")
	if !strings.Contains(joined, "sublet-runtime@prod.example.com") || !strings.Contains(joined, "'tls' 'status' '--json'") {
		t.Fatalf("unexpected SSH command: %s %s", gotCmd.Name, joined)
	}
}

func TestTLSMutatingCommandsRequireRootExceptDryRun(t *testing.T) {
	const secretVal = "TOP_SECRET_DNS_TOKEN_42"
	c, stdout, _, _ := newTestTLSCLI(t, 1000)
	if err := c.run(t.Context(), []string{"tls", "acme", "--staging"}); err == nil || !strings.Contains(err.Error(), "requires root") {
		t.Fatalf("expected root required error, got %v", err)
	}
	if err := c.run(t.Context(), []string{"tls", "disable"}); err == nil || !strings.Contains(err.Error(), "requires root") {
		t.Fatalf("expected root required error on disable, got %v", err)
	}

	// Non-root --dry-run succeeds and never leaks --env-file secret.
	c.stdin = strings.NewReader("CF_DNS_API_TOKEN=" + secretVal + "\n")
	if err := c.run(t.Context(), []string{"tls", "acme", "--challenge", "dns", "--dns-provider", "cloudflare", "--env-file", "-", "--dry-run"}); err != nil {
		t.Fatalf("non-root dry-run failed: %v", err)
	}
	if !strings.Contains(stdout.String(), "provider: cloudflare") {
		t.Fatalf("expected patched YAML in dry-run output, got:\n%s", stdout.String())
	}
	if strings.Contains(stdout.String(), secretVal) {
		t.Fatal("dry-run leaked env-file secret")
	}
}

func TestTLSRootLifecycleAndStatusJSON(t *testing.T) {
	dir := t.TempDir()
	certPath, keyPath := generateCLITestCertKey(t, dir)

	c, stdout, _, _ := newTestTLSCLI(t, 0)
	c.stdin = strings.NewReader("CF_DNS_API_TOKEN=secret123\n")
	if err := c.run(t.Context(), []string{"tls", "acme", "--staging", "--challenge", "dns", "--dns-provider", "cloudflare", "--env-file", "-"}); err != nil {
		t.Fatalf("tls acme: %v", err)
	}
	if strings.Contains(stdout.String(), "secret123") {
		t.Fatal("tls acme echoed secret")
	}

	stdout.Reset()
	if err := c.run(t.Context(), []string{"tls", "status", "--json"}); err != nil {
		t.Fatalf("tls status --json: %v", err)
	}
	var st tlsconfig.StatusReport
	if err := json.Unmarshal(stdout.Bytes(), &st); err != nil {
		t.Fatalf("unmarshal status JSON: %v\n%s", err, stdout.String())
	}
	if st.Mode != "acme" || st.Challenge != "dns" || st.DNSProvider != "cloudflare" || !st.Staging {
		t.Fatalf("unexpected ACME status JSON: %+v", st)
	}

	stdout.Reset()
	if err := c.run(t.Context(), []string{"tls", "wildcard", "--cert", certPath, "--key", keyPath, "--redirect"}); err != nil {
		t.Fatalf("tls wildcard: %v", err)
	}
	stdout.Reset()
	if err := c.run(t.Context(), []string{"tls", "status", "--json"}); err != nil {
		t.Fatalf("tls status wildcard: %v", err)
	}
	var stW tlsconfig.StatusReport
	if err := json.Unmarshal(stdout.Bytes(), &stW); err != nil {
		t.Fatal(err)
	}
	if stW.Mode != "wildcard" || !stW.RedirectHTTP || !stW.InternalTLSManaged {
		t.Fatalf("unexpected wildcard status: %+v", stW)
	}

	stdout.Reset()
	if err := c.run(t.Context(), []string{"tls", "disable"}); err != nil {
		t.Fatalf("tls disable: %v", err)
	}
	stdout.Reset()
	if err := c.run(t.Context(), []string{"tls", "status", "--json"}); err != nil {
		t.Fatalf("tls status disabled: %v", err)
	}
	var stD tlsconfig.StatusReport
	if err := json.Unmarshal(stdout.Bytes(), &stD); err != nil {
		t.Fatal(err)
	}
	if stD.Mode != "self-signed" || stD.RedirectHTTP {
		t.Fatalf("unexpected disabled status: %+v", stD)
	}
}
