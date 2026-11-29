package mcp

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/deploy"
	"github.com/benalbrecht/sublet/internal/secrets"
	"github.com/benalbrecht/sublet/internal/state"
	"github.com/benalbrecht/sublet/internal/telemetry"
	"github.com/benalbrecht/sublet/internal/traefik"
)

type okRoundTripper struct{}

func (okRoundTripper) RoundTrip(_ *http.Request) (*http.Response, error) {
	return &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader("ok")),
		Header:     make(http.Header),
	}, nil
}

type noopRunner struct{}

func (noopRunner) Run(_ context.Context, _ backend.Cmd) (backend.Result, error) {
	return backend.Result{}, nil
}

func TestMCPStdioLifecycleAndSecretSafety(t *testing.T) {
	baseDir := t.TempDir()
	store, err := state.Open(baseDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	tw, err := traefik.Open(filepath.Join(baseDir, "traefik", "apps.d"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tw.Close() })

	tel, err := telemetry.Open(filepath.Join(baseDir, "telemetry"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tel.Close() })

	b := backend.NewRootless(backend.RootlessConfig{RuntimeUID: 1001, HomeDir: t.TempDir(), Runner: noopRunner{}})
	eng := &deploy.Engine{
		Store:        store,
		Traefik:      tw,
		Telemetry:    tel,
		Backend:      b,
		Runner:       noopRunner{},
		Secrets:      secrets.NewManager(b, noopRunner{}),
		HTTPClient:   &http.Client{Transport: okRoundTripper{}},
		PollInterval: 2 * time.Millisecond,
		CutoverDelay: -1,
	}

	meta0, _, err := store.EnsureApp("demo", b.UIDOffsetForApp)
	if err != nil {
		t.Fatal(err)
	}
	meta0.ActiveSecrets["API_KEY"] = "demo_API_KEY_aabbccdd"
	meta0.SecretUpdated["API_KEY"] = "2026-11-29T17:00:00Z"
	if err := store.SaveMeta(meta0); err != nil {
		t.Fatal(err)
	}

	rawManifest := []byte("app = \"demo\"\ndomains = [\"demo.example.com\"]\n[web]\nport = 3000\nhealthcheck = \"/healthz\"\n")
	if _, err := eng.Deploy(t.Context(), deploy.Request{ManifestRaw: rawManifest, Image: "localhost/sublet-demo:v1", LocalImage: true}); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(baseDir, "telemetry", "apps", "demo", "web-blue.log")
	if err := os.WriteFile(logPath, []byte("line1\nline2\n"), 0o640); err != nil {
		t.Fatal(err)
	}

	srv := &Server{Version: "0.2.0-test", BaseDir: baseDir, Engine: eng}
	reqStream := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"sublet_status","arguments":{}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"sublet_secret_ls","arguments":{"app":"demo"}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"sublet_logs","arguments":{"app":"demo","lines":1}}}`,
		`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"sublet_maintenance","arguments":{"app":"demo","on":true}}}`,
		`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"sublet_history","arguments":{"app":"demo","limit":5}}}`,
	}, "\n") + "\n"

	var out bytes.Buffer
	if err := srv.ServeStdio(t.Context(), strings.NewReader(reqStream), &out); err != nil {
		t.Fatalf("ServeStdio failed: %v", err)
	}

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 7 {
		t.Fatalf("got %d responses (want 7; notification should produce no response):\n%s", len(lines), out.String())
	}

	// Verify initialize response.
	if !strings.Contains(lines[0], `"protocolVersion":"2024-11-05"`) {
		t.Fatalf("unexpected initialize response: %s", lines[0])
	}
	// Verify sublet_secret_ls returns key name ONLY (never internal versioned secret name or values).
	if !strings.Contains(lines[3], "API_KEY") || strings.Contains(lines[3], "aabbccdd") {
		t.Fatalf("sublet_secret_ls leaked internal hash or missed key: %s", lines[3])
	}
	// Verify sublet_logs respected lines=1.
	var logsResp struct {
		Result toolCallResult `json:"result"`
	}
	if err := json.Unmarshal([]byte(lines[4]), &logsResp); err != nil {
		t.Fatal(err)
	}
	if len(logsResp.Result.Content) != 1 || logsResp.Result.Content[0].Text != "line2" {
		t.Fatalf("unexpected sublet_logs result: %+v", logsResp.Result)
	}
	// Verify sublet_maintenance updated meta.
	metaAfter, _ := store.LoadMeta("demo")
	if !metaAfter.Maintenance {
		t.Fatal("expected maintenance=true after sublet_maintenance call")
	}
}
