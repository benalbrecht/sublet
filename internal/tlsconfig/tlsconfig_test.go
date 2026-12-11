package tlsconfig

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json/v2"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/benalbrecht/sublet/internal/backend"
)

const sampleTraefikYML = `# Operator header comment
api:
  dashboard: false
  debug: false
  insecure: false

log:
  level: INFO

entryPoints:
  web:
    address: ":80"
    forwardedHeaders:
      trustedIPs:
        - "10.0.0.0/8"
  websecure:
    address: ":443"
    transport:
      respondingTimeouts:
        readTimeout: 60s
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

type fakeRunner struct {
	runFunc func(ctx context.Context, c backend.Cmd) (backend.Result, error)
	calls   []string
}

func (f *fakeRunner) Run(ctx context.Context, c backend.Cmd) (backend.Result, error) {
	f.calls = append(f.calls, c.Name+" "+strings.Join(c.Args, " "))
	if f.runFunc != nil {
		return f.runFunc(ctx, c)
	}
	if c.Name == "systemctl" && len(c.Args) > 0 && c.Args[0] == "is-active" {
		return backend.Result{Stdout: "active\n"}, nil
	}
	return backend.Result{}, nil
}

func generateTestCertKey(t *testing.T, dnsNames []string, issuerCN string, notBefore, notAfter time.Time) (certPEM, keyPEM []byte) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: dnsNames[0]},
		Issuer:       pkix.Name{CommonName: issuerCN},
		DNSNames:     dnsNames,
		NotBefore:    notBefore,
		NotAfter:     notAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("create cert: %v", err)
	}
	keyDER, err := x509.MarshalECPrivateKey(priv)
	if err != nil {
		t.Fatalf("marshal key: %v", err)
	}
	certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM = pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	return certPEM, keyPEM
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func fakeHTTPClient(status int, body string) *http.Client {
	return &http.Client{
		Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: status,
				Body:       io.NopCloser(strings.NewReader(body)),
				Header:     make(http.Header),
			}, nil
		}),
	}
}

func newTestManager(t *testing.T, runner backend.Runner, httpClient *http.Client) *Manager {
	t.Helper()
	tmp := t.TempDir()
	cfgPath := filepath.Join(tmp, "etc", "traefik.yml")
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, []byte(sampleTraefikYML), 0o644); err != nil {
		t.Fatal(err)
	}
	return &Manager{
		ConfigPath:      cfgPath,
		EnvPath:         filepath.Join(tmp, "etc", "traefik.env"),
		CertsDir:        filepath.Join(tmp, "certs"),
		InternalTLSPath: filepath.Join(tmp, "apps.d", "_internal", "tls.yml"),
		TraefikAPIURL:   "http://127.0.0.1:18000",
		Runner:          runner,
		HTTPClient:      httpClient,
		LookupUser:      func(string) (int, int, error) { return 1000, 1000, nil },
		Chown:           func(string, int, int) error { return nil },
		HealthTimeout:   300 * time.Millisecond,
		PollInterval:    20 * time.Millisecond,
	}
}

func TestPatchACMEPreservesOperatorSettingsAndComments(t *testing.T) {
	out, err := PatchACME([]byte(sampleTraefikYML), ACMEOptions{
		Email:        "ops@example.com",
		Challenge:    "http",
		Staging:      true,
		StoragePath:  "/var/lib/sublet/traefik/certs/acme-staging.json",
		RedirectHTTP: true,
	})
	if err != nil {
		t.Fatalf("PatchACME: %v", err)
	}
	s := string(out)
	for _, want := range []string{
		"# Operator header comment",
		"level: INFO",
		"10.0.0.0/8",
		"readTimeout: 60s",
		"to: websecure",
		"scheme: https",
		"certResolver: letsencrypt",
		"email: ops@example.com",
		"caServer: " + LetsEncryptStagingCA,
		"storage: /var/lib/sublet/traefik/certs/acme-staging.json",
		"httpChallenge:",
		"entryPoint: web",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("patched YAML missing %q:\n%s", want, s)
		}
	}

	// Switch to DNS-01 without redirect and verify httpChallenge/redirect are cleanly removed.
	dnsOut, err := PatchACME(out, ACMEOptions{
		Challenge:    "dns",
		DNSProvider:  "cloudflare",
		DNSResolvers: []string{"1.1.1.1:53", "8.8.8.8:53"},
		CAServer:     "https://127.0.0.1:14000/dir",
		StoragePath:  "/var/lib/sublet/traefik/certs/acme.json",
		RedirectHTTP: false,
	})
	if err != nil {
		t.Fatalf("PatchACME dns: %v", err)
	}
	ds := string(dnsOut)
	if strings.Contains(ds, "httpChallenge") || strings.Contains(ds, "redirections") {
		t.Errorf("expected httpChallenge and redirections removed:\n%s", ds)
	}
	for _, want := range []string{"provider: cloudflare", "1.1.1.1:53", "https://127.0.0.1:14000/dir", "10.0.0.0/8"} {
		if !strings.Contains(ds, want) {
			t.Errorf("dns patched YAML missing %q:\n%s", want, ds)
		}
	}

	// Disable restores websecure.http.tls: {} and removes certificatesResolvers.
	disOut, err := PatchDisable(dnsOut)
	if err != nil {
		t.Fatalf("PatchDisable: %v", err)
	}
	if strings.Contains(string(disOut), "certificatesResolvers") || strings.Contains(string(disOut), "certResolver") {
		t.Errorf("expected ACME stripped on disable:\n%s", string(disOut))
	}
	if !strings.Contains(string(disOut), "tls: {}") || !strings.Contains(string(disOut), "10.0.0.0/8") {
		t.Errorf("expected websecure.http.tls: {} and operator config preserved:\n%s", string(disOut))
	}
}

func TestValidateStaticConfigRejectsBrokenInvariants(t *testing.T) {
	cases := []struct {
		name string
		yaml string
	}{
		{"missing api", strings.Replace(sampleTraefikYML, "api:", "other:", 1)},
		{"missing sublet-api", strings.Replace(sampleTraefikYML, "sublet-api:", "other-api:", 1)},
		{"missing sublet-internal", strings.Replace(sampleTraefikYML, "sublet-internal:", "other-int:", 1)},
		{"missing providers.file", strings.Replace(sampleTraefikYML, "directory: /var/lib/sublet/traefik/apps.d", "directory: ''", 1)},
		{"drops User-Agent", strings.Replace(sampleTraefikYML, "User-Agent: keep", "User-Agent: drop", 1)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := ValidateStaticConfig([]byte(tc.yaml)); err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
		})
	}
}

func TestValidateKeyPairAndParseEnvFileSecretHygiene(t *testing.T) {
	now := time.Now()
	cert1, key1 := generateTestCertKey(t, []string{"*.example.com"}, "Test CA", now.Add(-time.Hour), now.Add(24*time.Hour))
	_, key2 := generateTestCertKey(t, []string{"*.other.com"}, "Test CA", now.Add(-time.Hour), now.Add(24*time.Hour))
	expCert, expKey := generateTestCertKey(t, []string{"*.expired.com"}, "Test CA", now.Add(-48*time.Hour), now.Add(-time.Hour))

	if leaf, err := ValidateKeyPair(cert1, key1, now); err != nil || leaf.Subject.CommonName != "*.example.com" {
		t.Fatalf("valid key pair failed: leaf=%v err=%v", leaf, err)
	}
	if _, err := ValidateKeyPair(cert1, key2, now); err == nil {
		t.Fatal("expected mismatched key pair to fail")
	}
	if _, err := ValidateKeyPair(expCert, expKey, now); err == nil || !strings.Contains(err.Error(), "expired") {
		t.Fatalf("expected expired cert error, got %v", err)
	}

	const secretVal = "SUPER_SECRET_TOKEN_12345"
	if _, err := ParseEnvFile([]byte("BAD KEY=" + secretVal + "\n")); err == nil {
		t.Fatal("expected invalid key error")
	} else if strings.Contains(err.Error(), secretVal) {
		t.Fatalf("error leaked secret value: %v", err)
	}
	if _, err := ParseEnvFile([]byte(secretVal + "\n")); err == nil {
		t.Fatal("expected missing '=' error")
	} else if strings.Contains(err.Error(), secretVal) {
		t.Fatalf("error leaked secret line: %v", err)
	}
	okEnv, err := ParseEnvFile([]byte("# comment\nCF_DNS_API_TOKEN=" + secretVal + "\n"))
	if err != nil || !strings.Contains(string(okEnv), "CF_DNS_API_TOKEN="+secretVal) {
		t.Fatalf("valid env file failed: %v", err)
	}
}

func TestApplyACMEWildcardDisableAndManagedHeaderGuard(t *testing.T) {
	runner := &fakeRunner{}
	m := newTestManager(t, runner, fakeHTTPClient(http.StatusNotFound, "router not found: app-_sublet-health@file"))

	// Dry-run does not write env file or traefik.yml and never echoes secret values.
	const secretVal = "DO_NOT_ECHO_ME_999"
	dry, err := m.ApplyACME(t.Context(), ACMEOptions{
		Challenge:    "dns",
		DNSProvider:  "cloudflare",
		EnvData:      []byte("CF_DNS_API_TOKEN=" + secretVal + "\n"),
		RedirectHTTP: false,
		DryRun:       true,
	})
	if err != nil {
		t.Fatalf("ApplyACME dry-run: %v", err)
	}
	if strings.Contains(dry.PatchedYAML, secretVal) {
		t.Fatal("dry-run output leaked env secret")
	}
	if _, err := os.Stat(m.EnvPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("dry-run should not write env file, stat err=%v", err)
	}

	// Real wildcard apply installs cert/key and managed _internal/tls.yml.
	now := time.Now()
	certPEM, keyPEM := generateTestCertKey(t, []string{"*.example.test"}, "Internal CA", now.Add(-time.Hour), now.Add(30*24*time.Hour))
	wRes, err := m.ApplyWildcard(t.Context(), WildcardOptions{CertPEM: certPEM, KeyPEM: keyPEM, RedirectHTTP: true})
	if err != nil {
		t.Fatalf("ApplyWildcard: %v", err)
	}
	if wRes.Mode != "wildcard" || wRes.CertSubject != "*.example.test" {
		t.Fatalf("unexpected wildcard result: %+v", wRes)
	}
	st, err := m.Status()
	if err != nil {
		t.Fatalf("Status wildcard: %v", err)
	}
	if st.Mode != "wildcard" || !st.InternalTLSManaged || !st.RedirectHTTP || len(st.Certificates) != 1 {
		t.Fatalf("unexpected wildcard status: %+v", st)
	}

	// Apply ACME removes managed _internal/tls.yml and creates 0600 acme-staging.json + 0600 traefik.env.
	aRes, err := m.ApplyACME(t.Context(), ACMEOptions{
		Email:        "ops@example.test",
		Challenge:    "dns",
		DNSProvider:  "cloudflare",
		Staging:      true,
		EnvData:      []byte("CF_DNS_API_TOKEN=" + secretVal + "\n"),
		RedirectHTTP: false,
	})
	if err != nil {
		t.Fatalf("ApplyACME: %v", err)
	}
	if !strings.HasSuffix(aRes.StoragePath, ACMEStagingStorage) {
		t.Fatalf("expected staging storage path, got %s", aRes.StoragePath)
	}
	if _, err := os.Stat(m.InternalTLSPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("managed _internal/tls.yml should be removed on ACME switch, err=%v", err)
	}
	if fi, err := os.Stat(m.EnvPath); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 traefik.env, fi=%v err=%v", fi, err)
	}
	if fi, err := os.Stat(aRes.StoragePath); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 acme-staging.json, fi=%v err=%v", fi, err)
	}

	// Write an operator-managed _internal/tls.yml (without ManagedHeader) and verify ApplyDisable leaves it intact.
	if err := os.MkdirAll(filepath.Dir(m.InternalTLSPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(m.InternalTLSPath, []byte("# Custom operator file\ntls: {}\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	dRes, err := m.ApplyDisable(t.Context(), DisableOptions{})
	if err != nil {
		t.Fatalf("ApplyDisable: %v", err)
	}
	if _, err := os.Stat(m.InternalTLSPath); err != nil {
		t.Fatalf("operator-managed _internal/tls.yml should NOT be removed: %v", err)
	}
	if len(dRes.Notes) == 0 {
		t.Fatal("expected note about leaving operator-managed _internal/tls.yml intact")
	}
	// Verify acme-staging.json and traefik.env were left untouched on disk.
	if _, err := os.Stat(aRes.StoragePath); err != nil {
		t.Fatalf("acme-staging.json should remain on disk: %v", err)
	}
	if _, err := os.Stat(m.EnvPath); err != nil {
		t.Fatalf("traefik.env should remain on disk: %v", err)
	}
}

func TestApplyRollbackOnHealthFailure(t *testing.T) {
	runner := &fakeRunner{}
	m := newTestManager(t, runner, fakeHTTPClient(http.StatusNotFound, "404 page not found"))

	// Seed existing traefik.env so we verify rollback restores it when ApplyACME fails.
	if err := os.WriteFile(m.EnvPath, []byte("OLD_TOKEN=keepme\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	beforeCfg, err := os.ReadFile(m.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	_, err = m.ApplyACME(t.Context(), ACMEOptions{
		Challenge:    "dns",
		DNSProvider:  "cloudflare",
		EnvData:      []byte("NEW_TOKEN=bad\n"),
		RedirectHTTP: false,
	})
	if err == nil || !strings.Contains(err.Error(), "rolled back") {
		t.Fatalf("expected rollback error, got %v", err)
	}
	afterCfg, err := os.ReadFile(m.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(beforeCfg) != string(afterCfg) {
		t.Fatalf("config was not rolled back:\nbefore:\n%s\nafter:\n%s", beforeCfg, afterCfg)
	}
	afterEnv, err := os.ReadFile(m.EnvPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(afterEnv) != "OLD_TOKEN=keepme\n" {
		t.Fatalf("traefik.env was not rolled back, got %q", string(afterEnv))
	}
}

func TestSecurityAndEdgeCaseHardening(t *testing.T) {
	// 1. Plaintext http:// --ca-server rejected.
	if err := ValidateACMEOptions(ACMEOptions{
		Challenge:   "http",
		CAServer:    "http://127.0.0.1:14000/dir",
		StoragePath: "/var/lib/sublet/traefik/certs/acme.json",
	}); err == nil {
		t.Fatal("expected http:// --ca-server to be rejected")
	}

	// 2. Future-dated NotBefore cert rejected.
	now := time.Now()
	futureCert, futureKey := generateTestCertKey(t, []string{"*.future.test"}, "Test CA", now.Add(24*time.Hour), now.Add(48*time.Hour))
	if _, err := ValidateKeyPair(futureCert, futureKey, now); err == nil || !strings.Contains(err.Error(), "not valid until") {
		t.Fatalf("expected not-yet-valid cert error, got %v", err)
	}

	// 3. Symlink ACME storage rejected without following symlink.
	m := newTestManager(t, &fakeRunner{}, fakeHTTPClient(http.StatusOK, ""))
	if err := os.MkdirAll(m.CertsDir, 0o750); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "victim")
	if err := os.WriteFile(outside, []byte("untouched"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(m.CertsDir, ACMEProdStorage)); err != nil {
		t.Fatal(err)
	}
	if _, err := m.ApplyACME(t.Context(), ACMEOptions{Challenge: "http"}); err == nil || !strings.Contains(err.Error(), "non-regular") {
		t.Fatalf("expected symlink ACME storage rejection, got %v", err)
	}

	// 4. Custom CA with "staging" in hostname is NOT classified as Let's Encrypt staging.
	if isLetsEncryptStagingCA("https://ca.staging.corp.internal/acme/directory") {
		t.Fatal("custom corporate staging CA should not be classified as LE staging")
	}
	if !isLetsEncryptStagingCA(LetsEncryptStagingCA) {
		t.Fatal("LE staging CA should be classified as LE staging")
	}

	// 5. Case-insensitive YAML keys are patched in place without creating duplicates.
	lowerYAML := strings.Replace(sampleTraefikYML, "entryPoints:", "entrypoints:", 1)
	patched, err := PatchACME([]byte(lowerYAML), ACMEOptions{
		Challenge:   "tls",
		StoragePath: "/var/lib/sublet/traefik/certs/acme.json",
	})
	if err != nil {
		t.Fatalf("PatchACME lowercase entrypoints: %v", err)
	}
	if strings.Count(strings.ToLower(string(patched)), "entrypoints:") != 1 {
		t.Fatalf("expected single entrypoints key, got:\n%s", string(patched))
	}

	// 6. Multiline env values rejected (never leaking secret bytes); single-line special chars systemd-quoted.
	const multilineSecret = "-----BEGIN PRIVATE KEY-----\nSECRET_BODY_LINE\n-----END PRIVATE KEY-----"
	if _, err := ParseEnvFile([]byte("DNS_KEY=\"" + multilineSecret + "\"\n")); err == nil {
		t.Fatal("expected multiline env value to be rejected")
	} else if strings.Contains(err.Error(), "SECRET_BODY_LINE") {
		t.Fatalf("multiline error leaked secret: %v", err)
	}
	quotedEnv, err := ParseEnvFile([]byte("TOKEN='a b\"c\\d'\n"))
	if err != nil {
		t.Fatalf("single-line special chars failed: %v", err)
	}
	if string(quotedEnv) != "TOKEN=\"a b\\\"c\\\\d\"\n" {
		t.Fatalf("unexpected systemd env quoting: %q", string(quotedEnv))
	}
}

func TestAnchoredRootRejectsSymlinkedInternalDir(t *testing.T) {
	m := newTestManager(t, &fakeRunner{}, fakeHTTPClient(http.StatusOK, ""))
	outsideDir := t.TempDir()
	appsD := filepath.Dir(filepath.Dir(m.InternalTLSPath))
	if err := os.MkdirAll(appsD, 0o750); err != nil {
		t.Fatal(err)
	}
	// Simulate sublet-runtime replacing apps.d/_internal with a symlink to an outside directory.
	if err := os.Symlink(outsideDir, filepath.Dir(m.InternalTLSPath)); err != nil {
		t.Fatal(err)
	}

	now := time.Now()
	certPEM, keyPEM := generateTestCertKey(t, []string{"*.example.test"}, "Test CA", now.Add(-time.Hour), now.Add(24*time.Hour))
	if _, err := m.ApplyWildcard(t.Context(), WildcardOptions{CertPEM: certPEM, KeyPEM: keyPEM}); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("expected symlinked _internal dir rejection on ApplyWildcard, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(outsideDir, "tls.yml")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("ApplyWildcard wrote through symlinked _internal dir! stat err=%v", err)
	}
}

func TestApplyWildcardRefusesOperatorManagedInternalTLS(t *testing.T) {
	m := newTestManager(t, &fakeRunner{}, fakeHTTPClient(http.StatusOK, ""))
	if err := os.MkdirAll(filepath.Dir(m.InternalTLSPath), 0o750); err != nil {
		t.Fatal(err)
	}
	const operatorBody = "# Custom operator TLS\ntls: {}\n"
	if err := os.WriteFile(m.InternalTLSPath, []byte(operatorBody), 0o640); err != nil {
		t.Fatal(err)
	}

	now := time.Now()
	certPEM, keyPEM := generateTestCertKey(t, []string{"*.example.test"}, "Test CA", now.Add(-time.Hour), now.Add(24*time.Hour))
	if _, err := m.ApplyWildcard(t.Context(), WildcardOptions{CertPEM: certPEM, KeyPEM: keyPEM}); err == nil || !strings.Contains(err.Error(), "operator-managed") {
		t.Fatalf("expected operator-managed refusal, got %v", err)
	}
	// Verify neither PEM file was installed and _internal/tls.yml was untouched.
	if _, err := os.Stat(filepath.Join(m.CertsDir, WildcardCertFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("wildcard.crt should not have been written, stat err=%v", err)
	}
	got, err := os.ReadFile(m.InternalTLSPath)
	if err != nil || string(got) != operatorBody {
		t.Fatalf("operator _internal/tls.yml was modified: %q err=%v", string(got), err)
	}
}

func TestRollbackRestartUsesUncanceledContextOnInterrupt(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var restartCtxErrs []error
	runner := &fakeRunner{
		runFunc: func(runCtx context.Context, c backend.Cmd) (backend.Result, error) {
			if c.Name == "systemctl" && len(c.Args) > 0 && c.Args[0] == "restart" {
				restartCtxErrs = append(restartCtxErrs, runCtx.Err())
				if len(restartCtxErrs) == 1 {
					// Simulate Ctrl-C right after the initial restart.
					cancel()
				}
				return backend.Result{}, runCtx.Err()
			}
			return backend.Result{Stdout: "activating\n"}, nil
		},
	}
	m := newTestManager(t, runner, fakeHTTPClient(http.StatusServiceUnavailable, ""))
	_, err := m.ApplyACME(ctx, ACMEOptions{Challenge: "http"})
	if err == nil || !strings.Contains(err.Error(), "rolled back") {
		t.Fatalf("expected rollback error after cancel, got %v", err)
	}
	if len(restartCtxErrs) != 2 {
		t.Fatalf("expected 2 systemctl restart calls (initial + rollback), got %d", len(restartCtxErrs))
	}
	if restartCtxErrs[1] != nil {
		t.Fatalf("rollback restart received canceled context: %v", restartCtxErrs[1])
	}
}

func TestStatusACMEStorageParsingAndUnprivilegedEACCES(t *testing.T) {
	m := newTestManager(t, &fakeRunner{}, fakeHTTPClient(http.StatusOK, ""))
	aRes, err := m.ApplyACME(t.Context(), ACMEOptions{
		Email:        "ops@example.test",
		Challenge:    "http",
		RedirectHTTP: true,
	})
	if err != nil {
		t.Fatalf("ApplyACME: %v", err)
	}

	now := time.Now()
	certPEM, _ := generateTestCertKey(t, []string{"app.example.test"}, "Let's Encrypt R10", now.Add(-time.Hour), now.Add(60*24*time.Hour))
	payload, err := json.Marshal(map[string]any{
		"letsencrypt": map[string]any{
			"Certificates": []map[string]any{
				{
					"domain":      map[string]any{"main": "app.example.test"},
					"certificate": base64.StdEncoding.EncodeToString(certPEM),
				},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(aRes.StoragePath, payload, 0o600); err != nil {
		t.Fatal(err)
	}

	st, err := m.Status()
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if st.Mode != "acme" || st.Challenge != "http" || !st.RedirectHTTP || st.StorageReadable == nil || !*st.StorageReadable {
		t.Fatalf("unexpected ACME status: %+v", st)
	}
	if len(st.Certificates) != 1 || st.Certificates[0].Domain != "app.example.test" {
		t.Fatalf("unexpected ACME certs: %+v", st.Certificates)
	}

	// Simulate unprivileged EACCES by removing read permission (only works as non-root).
	if os.Geteuid() != 0 {
		if err := os.Chmod(aRes.StoragePath, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(aRes.StoragePath, 0o600) })

		st2, err := m.Status()
		if err != nil {
			t.Fatalf("Status should not fail on EACCES: %v", err)
		}
		if st2.StorageReadable == nil || *st2.StorageReadable || st2.StorageNote != "requires root" {
			t.Fatalf("expected storage_readable=false / requires root, got %+v", st2)
		}
	}
}
