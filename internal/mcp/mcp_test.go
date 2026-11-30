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
	"github.com/benalbrecht/sublet/internal/doctor"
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

	if err := store.WithEnsuredApp("demo", b.UIDOffsetForApp, func(tx *state.AppTx) error {
		m := tx.Meta()
		m.ActiveSecrets["API_KEY"] = "demo_API_KEY_aabbccdd"
		m.SecretUpdated["API_KEY"] = "2026-11-29T17:00:00Z"
		return tx.SaveMeta(m)
	}); err != nil {
		t.Fatal(err)
	}

	rawManifest := []byte("app = \"demo\"\ndomains = [\"demo.example.com\"]\n[web]\nport = 3000\nhealthcheck = \"/healthz\"\n")
	if _, err := eng.Deploy(t.Context(), deploy.Request{ManifestRaw: rawManifest, Image: "localhost/sublet-demo:v1", LocalImage: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Deploy(t.Context(), deploy.Request{ManifestRaw: rawManifest, Image: "localhost/sublet-demo:v2", LocalImage: true}); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(baseDir, "telemetry", "apps", "demo", "web-green.log")
	if err := os.WriteFile(logPath, []byte("line1\nline2\n"), 0o640); err != nil {
		t.Fatal(err)
	}

	doc := &doctor.Doctor{
		BaseDir:  baseDir,
		Runner:   noopRunner{},
		LookPath: func(string) (string, error) { return "/usr/bin/x", nil },
		ReadFile: func(string) ([]byte, error) { return nil, os.ErrNotExist },
		Stat:     func(string) (os.FileInfo, error) { return nil, os.ErrNotExist },
		ReadDir:  func(string) ([]os.DirEntry, error) { return nil, os.ErrNotExist },
	}
	srv := &Server{Version: "0.2.0-test", BaseDir: baseDir, Engine: eng, Doctor: doc}
	reqStream := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","method":"ping"}`, // notification without id -> must produce NO response
		`{"jsonrpc":"2.0","id":2,"method":"ping"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"sublet_status","arguments":{}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"sublet_secret_ls","arguments":{"app":"demo"}}}`,
		`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"sublet_logs","arguments":{"app":"demo","lines":1}}}`,
		`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"sublet_maintenance","arguments":{"app":"demo"}}}`, // missing required "on" -> error
		`{"jsonrpc":"2.0","id":8,"method":"tools/call","params":{"name":"sublet_maintenance","arguments":{"app":"demo","on":true}}}`,
		`{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"sublet_history","arguments":{"app":"demo","limit":5}}}`,
		`{"jsonrpc":"2.0","id":10,"method":"tools/call","params":{"name":"sublet_rollback","arguments":{"app":"demo"}}}`,
		`{"jsonrpc":"2.0","id":11,"method":"tools/call","params":{"name":"sublet_doctor","arguments":{}}}`,
		`{"jsonrpc":"2.0","id":12,"method":"tools/call","params":{"name":"sublet_logs","arguments":{"app":"demo","service":"../secret"}}}`,
		`{"jsonrpc":"2.0","id":13,"method":"tools/call","params":{"name":"unknown_tool"}}`,
		`{"jsonrpc":"2.0","id":14,"method":"bogus/method"}`,
		`{"jsonrpc":"1.0","id":15,"method":"ping"}`,
		`{not-json`,
	}, "\n") + "\n"

	var out bytes.Buffer
	if err := srv.ServeStdio(t.Context(), strings.NewReader(reqStream), &out); err != nil {
		t.Fatalf("ServeStdio failed: %v", err)
	}

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 16 {
		t.Fatalf("got %d responses (want 16; 2 notifications produce no response):\n%s", len(lines), out.String())
	}

	// Verify initialize response.
	if !strings.Contains(lines[0], `"protocolVersion":"2024-11-05"`) {
		t.Fatalf("unexpected initialize response: %s", lines[0])
	}
	// Verify sublet_status returns both desired status and live state fields.
	if !strings.Contains(lines[3], `\"status\":\"running\"`) || !strings.Contains(lines[3], `\"live_state\"`) || !strings.Contains(lines[3], `\"drifted\"`) {
		t.Fatalf("sublet_status missing desired/live fields: %s", lines[3])
	}
	// Verify sublet_secret_ls returns key name ONLY (never internal versioned secret name or values).
	if !strings.Contains(lines[4], "API_KEY") || strings.Contains(lines[4], "aabbccdd") {
		t.Fatalf("sublet_secret_ls leaked internal hash or missed key: %s", lines[4])
	}
	// Verify sublet_logs respected lines=1.
	var logsResp struct {
		Result toolCallResult `json:"result"`
	}
	if err := json.Unmarshal([]byte(lines[5]), &logsResp); err != nil {
		t.Fatal(err)
	}
	if len(logsResp.Result.Content) != 1 || logsResp.Result.Content[0].Text != "line2" {
		t.Fatalf("unexpected sublet_logs result: %+v", logsResp.Result)
	}
	// Missing "on" in sublet_maintenance must return isError=true.
	if !strings.Contains(lines[6], `"isError":true`) {
		t.Fatalf("expected isError for missing 'on' in sublet_maintenance: %s", lines[6])
	}
	// Verify sublet_maintenance updated meta.
	metaAfter, _ := store.LoadMeta("demo")
	if !metaAfter.Maintenance || metaAfter.ActiveImage != "localhost/sublet-demo:v1" {
		t.Fatalf("expected maintenance=true and rolled-back v1 image, got %+v", metaAfter)
	}
	// Verify error codes for traversal, unknown tool, unknown method, bad jsonrpc, parse error.
	if !strings.Contains(lines[11], `"isError":true`) {
		t.Fatalf("expected error on log traversal: %s", lines[11])
	}
	if !strings.Contains(lines[12], `"isError":true`) {
		t.Fatalf("expected error on unknown tool: %s", lines[12])
	}
	if !strings.Contains(lines[13], `-32601`) || !strings.Contains(lines[14], `-32600`) || !strings.Contains(lines[15], `-32700`) {
		t.Fatalf("unexpected json-rpc error responses:\n%s\n%s\n%s", lines[13], lines[14], lines[15])
	}
}
