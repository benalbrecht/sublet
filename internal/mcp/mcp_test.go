package mcp

import (
	"context"
	"encoding/json/v2"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/deploy"
	"github.com/benalbrecht/sublet/internal/doctor"
	"github.com/benalbrecht/sublet/internal/secrets"
	"github.com/benalbrecht/sublet/internal/state"
	"github.com/benalbrecht/sublet/internal/state/statetest"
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

func firstText(t *testing.T, res *sdkmcp.CallToolResult) string {
	t.Helper()
	if len(res.Content) != 1 {
		t.Fatalf("expected 1 content item, got %d (%+v)", len(res.Content), res.Content)
	}
	tc, ok := res.Content[0].(*sdkmcp.TextContent)
	if !ok {
		t.Fatalf("expected *TextContent, got %T", res.Content[0])
	}
	return tc.Text
}

func TestMCPStdioLifecycleAndSecretSafety(t *testing.T) {
	baseDir := t.TempDir()
	store, err := statetest.Open(baseDir)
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

	rawManifest := []byte("app = \"demo\"\n[env]\nAPI_KEY = \"${secret:API_KEY}\"\n[[routes]]\nport = 3000\ndomains = [\"demo.example.com\"]\n[web]\nhealthcheck = \"/healthz\"\n")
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

	// Connect an official MCP client directly to ServeStdio over pipes.
	srvIn, cliOut := io.Pipe()
	cliIn, srvOut := io.Pipe()
	srvDone := make(chan struct{})
	go func() {
		defer close(srvDone)
		_ = srv.ServeStdio(t.Context(), srvIn, srvOut)
	}()

	client := sdkmcp.NewClient(&sdkmcp.Implementation{Name: "sublet-test", Version: "1.0.0"}, nil)
	session, err := client.Connect(t.Context(), &sdkmcp.IOTransport{
		Reader: cliIn,
		Writer: cliOut,
	}, nil)
	if err != nil {
		t.Fatalf("client.Connect failed: %v", err)
	}
	t.Cleanup(func() {
		_ = session.Close()
		_ = cliOut.Close()
		_ = cliIn.Close()
		_ = srvIn.Close()
		_ = srvOut.Close()
		<-srvDone
	})

	// Verify tool discovery and strict non-null boolean schema for sublet_maintenance.on.
	listRes, err := session.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatalf("ListTools failed: %v", err)
	}
	if len(listRes.Tools) != 12 {
		t.Fatalf("got %d tools, want 12", len(listRes.Tools))
	}
	var maintTool *sdkmcp.Tool
	for _, tool := range listRes.Tools {
		if tool.OutputSchema == nil {
			t.Fatalf("tool %q missing OutputSchema in ListTools", tool.Name)
		}
		if tool.Name == "sublet_maintenance" {
			maintTool = tool
		}
	}
	if maintTool == nil {
		t.Fatal("sublet_maintenance tool missing from ListTools")
	}
	schemaBytes, err := json.Marshal(maintTool.InputSchema)
	if err != nil {
		t.Fatalf("marshal sublet_maintenance schema: %v", err)
	}
	var maintSchema struct {
		Required   []string `json:"required"`
		Properties map[string]struct {
			Type any `json:"type"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(schemaBytes, &maintSchema); err != nil {
		t.Fatalf("unmarshal sublet_maintenance schema: %v (%s)", err, string(schemaBytes))
	}
	if !slices.Contains(maintSchema.Required, "on") {
		t.Fatalf("expected 'on' in sublet_maintenance required fields, got %v (schema: %s)", maintSchema.Required, string(schemaBytes))
	}
	if gotType, ok := maintSchema.Properties["on"].Type.(string); !ok || gotType != "boolean" {
		t.Fatalf("expected sublet_maintenance.on schema type \"boolean\", got %#v (schema: %s)", maintSchema.Properties["on"].Type, string(schemaBytes))
	}

	// sublet_status returns both desired status and live state fields wrapped in {apps: [...]}.
	statusRes, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "sublet_status", Arguments: map[string]any{}})
	if err != nil || statusRes.IsError {
		t.Fatalf("sublet_status failed: err=%v res=%+v", err, statusRes)
	}
	if statusRes.StructuredContent == nil {
		t.Fatalf("sublet_status missing structuredContent")
	}
	statusText := firstText(t, statusRes)
	if !strings.Contains(statusText, `"status":"running"`) || !strings.Contains(statusText, `"live_state"`) || !strings.Contains(statusText, `"drifted"`) {
		t.Fatalf("sublet_status missing desired/live fields: %s", statusText)
	}

	// sublet_status with app returns {apps: [AppStatus]} (unified object schema), and clean not-found error.
	singleStatusRes, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "sublet_status", Arguments: map[string]any{"app": "demo"}})
	if err != nil || singleStatusRes.IsError {
		t.Fatalf("sublet_status(app=demo) failed: err=%v res=%+v", err, singleStatusRes)
	}
	singleStatusText := strings.TrimSpace(firstText(t, singleStatusRes))
	var singleStatus statusOutput
	if err := json.Unmarshal([]byte(singleStatusText), &singleStatus); err != nil {
		t.Fatalf("unmarshal single statusOutput: %v (%s)", err, singleStatusText)
	}
	if len(singleStatus.Apps) != 1 || singleStatus.Apps[0].App != "demo" || singleStatus.Apps[0].ActiveReleaseID != "000002" {
		t.Fatalf("unexpected single statusOutput: %+v", singleStatus)
	}
	missingStatusRes, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "sublet_status", Arguments: map[string]any{"app": "missing"}})
	if err == nil && (missingStatusRes == nil || !missingStatusRes.IsError || !strings.Contains(firstText(t, missingStatusRes), `app "missing" not found`)) {
		t.Fatalf("expected clean not-found error for sublet_status(missing), got err=%v res=%+v", err, missingStatusRes)
	}

	// sublet_releases returns newest-first redacted summaries with secret keys only (never versioned refs).
	relRes, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "sublet_releases", Arguments: map[string]any{"app": "demo"}})
	if err != nil || relRes.IsError {
		t.Fatalf("sublet_releases failed: err=%v res=%+v", err, relRes)
	}
	relText := firstText(t, relRes)
	if strings.Contains(relText, "aabbccdd") || strings.Contains(relText, "demo_API_KEY_") {
		t.Fatalf("sublet_releases leaked internal versioned secret name: %s", relText)
	}
	var relOut releasesOutput
	if err := json.Unmarshal([]byte(relText), &relOut); err != nil {
		t.Fatalf("unmarshal sublet_releases: %v (%s)", err, relText)
	}
	relEntries := relOut.Releases
	if len(relEntries) != 2 || relEntries[0].ID != "000002" || !relEntries[0].Active || relEntries[1].ID != "000001" || relEntries[1].Active {
		t.Fatalf("unexpected sublet_releases entries: %+v", relEntries)
	}
	if !slices.Equal(relEntries[0].SecretKeys, []string{"API_KEY"}) {
		t.Fatalf("sublet_releases secret_keys = %v, want [API_KEY]", relEntries[0].SecretKeys)
	}
	missingRelRes, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "sublet_releases", Arguments: map[string]any{"app": "missing"}})
	if err == nil && (missingRelRes == nil || !missingRelRes.IsError || !strings.Contains(firstText(t, missingRelRes), `app "missing" not found`)) {
		t.Fatalf("expected clean not-found error for sublet_releases(missing), got err=%v res=%+v", err, missingRelRes)
	}

	// sublet_secret_ls returns key name ONLY (never internal versioned secret name or values).
	secRes, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "sublet_secret_ls", Arguments: map[string]any{"app": "demo"}})
	if err != nil || secRes.IsError {
		t.Fatalf("sublet_secret_ls failed: err=%v res=%+v", err, secRes)
	}
	secText := firstText(t, secRes)
	if !strings.Contains(secText, "API_KEY") || strings.Contains(secText, "aabbccdd") {
		t.Fatalf("sublet_secret_ls leaked internal hash or missed key: %s", secText)
	}

	// sublet_logs respects lines=1 and returns structured JSON.
	logsRes, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "sublet_logs", Arguments: map[string]any{"app": "demo", "lines": 1}})
	if err != nil || logsRes.IsError {
		t.Fatalf("sublet_logs failed: err=%v res=%+v", err, logsRes)
	}
	var gotLogs logsResult
	if err := json.Unmarshal([]byte(firstText(t, logsRes)), &gotLogs); err != nil {
		t.Fatalf("unmarshal sublet_logs JSON: %v (%s)", err, firstText(t, logsRes))
	}
	if gotLogs.Truncated || len(gotLogs.Lines) != 1 || gotLogs.Lines[0].Line != "line2" || gotLogs.Lines[0].Service != "web-green" {
		t.Fatalf("unexpected sublet_logs result: %+v", gotLogs)
	}

	// Enable maintenance first, then verify omitting required "on" is rejected by go-sdk rather than defaulting to false.
	if res, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "sublet_maintenance", Arguments: map[string]any{"app": "demo", "on": true}}); err != nil || res.IsError {
		t.Fatalf("sublet_maintenance failed: err=%v res=%+v", err, res)
	}
	if badMaintRes, badMaintErr := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "sublet_maintenance", Arguments: map[string]any{"app": "demo"}}); badMaintErr == nil && !badMaintRes.IsError {
		t.Fatalf("expected error for missing 'on' in sublet_maintenance, got %+v", badMaintRes)
	}
	if metaCheck, _ := store.LoadMeta("demo"); !metaCheck.Maintenance {
		t.Fatal("missing 'on' in sublet_maintenance silently flipped maintenance to false")
	}

	// Read history, roll back, run doctor, diagnose.
	if res, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "sublet_history", Arguments: map[string]any{"app": "demo", "limit": 5}}); err != nil || res.IsError {
		t.Fatalf("sublet_history failed: err=%v res=%+v", err, res)
	}
	if res, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "sublet_rollback", Arguments: map[string]any{"app": "demo"}}); err != nil || res.IsError {
		t.Fatalf("sublet_rollback failed: err=%v res=%+v", err, res)
	}
	if res, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "sublet_doctor", Arguments: map[string]any{}}); err != nil || res.IsError {
		t.Fatalf("sublet_doctor failed: err=%v res=%+v", err, res)
	}
	if res, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "sublet_diagnose", Arguments: map[string]any{"app": "demo"}}); err != nil || res.IsError {
		t.Fatalf("sublet_diagnose failed: err=%v res=%+v", err, res)
	} else if !strings.Contains(firstText(t, res), `"app":"demo"`) {
		t.Fatalf("unexpected sublet_diagnose output: %s", firstText(t, res))
	}
	if missingDiagRes, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "sublet_diagnose", Arguments: map[string]any{"app": "missing"}}); err == nil && (missingDiagRes == nil || !missingDiagRes.IsError || !strings.Contains(firstText(t, missingDiagRes), `app "missing" not found`)) {
		t.Fatalf("expected clean not-found error for sublet_diagnose(missing), got err=%v res=%+v", err, missingDiagRes)
	}

	metaAfter, _ := store.LoadMeta("demo")
	if !metaAfter.Maintenance || metaAfter.ActiveImage != "localhost/sublet-demo:v1" {
		t.Fatalf("expected maintenance=true and rolled-back v1 image, got %+v", metaAfter)
	}

	// Redeploy, stop, and start via MCP.
	if res, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "sublet_redeploy", Arguments: map[string]any{"app": "demo"}}); err != nil || res.IsError {
		t.Fatalf("sublet_redeploy failed: err=%v res=%+v", err, res)
	} else if !strings.Contains(firstText(t, res), `"app":"demo"`) {
		t.Fatalf("unexpected sublet_redeploy output: %s", firstText(t, res))
	}
	if res, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "sublet_stop", Arguments: map[string]any{"app": "demo"}}); err != nil || res.IsError {
		t.Fatalf("sublet_stop failed: err=%v res=%+v", err, res)
	} else if !strings.Contains(firstText(t, res), `"op":"stop"`) || !strings.Contains(firstText(t, res), `"meta_saved":true`) {
		t.Fatalf("unexpected sublet_stop output: %s", firstText(t, res))
	}
	if metaStopped, _ := store.LoadMeta("demo"); metaStopped.Status != state.StatusStopped {
		t.Fatalf("expected status=stopped after sublet_stop, got %s", metaStopped.Status)
	}
	if res, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "sublet_start", Arguments: map[string]any{"app": "demo"}}); err != nil || res.IsError {
		t.Fatalf("sublet_start failed: err=%v res=%+v", err, res)
	} else if !strings.Contains(firstText(t, res), `"op":"start"`) || !strings.Contains(firstText(t, res), `"meta_saved":true`) {
		t.Fatalf("unexpected sublet_start output: %s", firstText(t, res))
	}
	if metaStarted, _ := store.LoadMeta("demo"); metaStarted.Status != state.StatusMaintenance {
		t.Fatalf("expected status=maintenance after sublet_start (maintenance flag preserved), got %s", metaStarted.Status)
	}

	// Log path traversal must return a tool error (IsError=true).
	travRes, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "sublet_logs", Arguments: map[string]any{"app": "demo", "service": "../secret"}})
	if err != nil || !travRes.IsError {
		t.Fatalf("expected tool error on log traversal, got err=%v res=%+v", err, travRes)
	}

	// Unknown tool must be rejected cleanly by the SDK.
	if unkRes, unkErr := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "unknown_tool"}); unkErr == nil && !unkRes.IsError {
		t.Fatalf("expected error on unknown tool, got %+v", unkRes)
	}
}

type funcRunner func(cmd backend.Cmd) (backend.Result, error)

func (f funcRunner) Run(_ context.Context, cmd backend.Cmd) (backend.Result, error) {
	return f(cmd)
}

func TestMCPRollbackRunReleaseHookAndPostCommitWarning(t *testing.T) {
	baseDir := t.TempDir()
	store, err := statetest.Open(baseDir)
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

	sawRelease := false
	failDrain := false
	fr := funcRunner(func(cmd backend.Cmd) (backend.Result, error) {
		joined := cmd.Name + " " + strings.Join(cmd.Args, " ")
		if cmd.Name == "systemd-run" && strings.Contains(joined, "app_demo_release_") {
			sawRelease = true
		}
		if failDrain && cmd.Name == "systemctl" && strings.Contains(joined, "stop app_demo_web-") {
			return backend.Result{}, io.ErrUnexpectedEOF
		}
		return backend.Result{}, nil
	})

	b := backend.NewRootless(backend.RootlessConfig{RuntimeUID: 1001, HomeDir: t.TempDir(), Runner: fr})
	eng := &deploy.Engine{
		Store:        store,
		Traefik:      tw,
		Telemetry:    tel,
		Backend:      b,
		Runner:       fr,
		Secrets:      secrets.NewManager(b, fr),
		HTTPClient:   &http.Client{Transport: okRoundTripper{}},
		PollInterval: 2 * time.Millisecond,
		CutoverDelay: -1,
	}
	raw := []byte("app = \"demo\"\n[deploy]\nrelease = \"migrate\"\n[[routes]]\nport = 3000\ndomains = [\"demo.example.com\"]\n[web]\nhealthcheck = \"/healthz\"\n")
	if _, err := eng.Deploy(t.Context(), deploy.Request{ManifestRaw: raw, Image: "localhost/sublet-demo:v1", LocalImage: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Deploy(t.Context(), deploy.Request{ManifestRaw: raw, Image: "localhost/sublet-demo:v2", LocalImage: true}); err != nil {
		t.Fatal(err)
	}

	srv := &Server{Version: "0.2.0-test", BaseDir: baseDir, Engine: eng}
	srvIn, cliOut := io.Pipe()
	cliIn, srvOut := io.Pipe()
	srvDone := make(chan struct{})
	go func() {
		defer close(srvDone)
		_ = srv.ServeStdio(t.Context(), srvIn, srvOut)
	}()
	t.Cleanup(func() {
		_ = cliOut.Close()
		_ = cliIn.Close()
		<-srvDone
	})

	client := sdkmcp.NewClient(&sdkmcp.Implementation{Name: "test-client", Version: "1.0.0"}, nil)
	session, err := client.Connect(t.Context(), &sdkmcp.IOTransport{Reader: cliIn, Writer: cliOut}, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })

	// Default sublet_rollback skips deploy.release.
	sawRelease = false
	res, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{
		Name:      "sublet_rollback",
		Arguments: map[string]any{"app": "demo"},
	})
	if err != nil || res.IsError {
		t.Fatalf("default sublet_rollback failed: err=%v res=%+v", err, res)
	}
	if sawRelease {
		t.Fatal("default sublet_rollback unexpectedly ran deploy.release")
	}

	// sublet_rollback with run_release_hook=true AND drain failure -> runs hook AND returns IsError=true with JSON Result!
	sawRelease = false
	failDrain = true
	resWarn, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{
		Name:      "sublet_rollback",
		Arguments: map[string]any{"app": "demo", "run_release_hook": true},
	})
	if err != nil {
		t.Fatalf("CallTool transport error: %v", err)
	}
	if !sawRelease {
		t.Fatal("expected run_release_hook=true to execute deploy.release")
	}
	if !resWarn.IsError {
		t.Fatalf("expected IsError=true on PostCommitWarningError, got %+v", resWarn)
	}
	body := firstText(t, resWarn)
	if !strings.Contains(body, `"warning_stage":"drain"`) || !strings.Contains(body, `"active_slot"`) {
		t.Fatalf("expected JSON Result with warning_stage in MCP error body, got:\n%s", body)
	}
}

func TestTruncateTailBytesAndHistoryClamp(t *testing.T) {
	short := []telemetry.LogRecord{
		{Service: "web-blue", Line: "line1"},
		{Service: "web-blue", Line: "line2"},
	}
	gotShort, trunc := capLogRecordsBytes(short)
	if trunc || len(gotShort) != 2 || gotShort[1].Line != "line2" {
		t.Fatalf("short records modified: trunc=%v got=%+v", trunc, gotShort)
	}

	big := make([]telemetry.LogRecord, 0, 101)
	chunk := strings.Repeat("x", 1024)
	for range 100 {
		big = append(big, telemetry.LogRecord{Service: "web-blue", Line: chunk})
	}
	big = append(big, telemetry.LogRecord{Service: "web-blue", Line: "final-line"})
	gotBig, trunc := capLogRecordsBytes(big)
	if !trunc {
		t.Fatal("expected truncated=true for >64 KiB log payload")
	}
	b, err := json.Marshal(logsResult{Lines: gotBig, Truncated: trunc})
	if err != nil {
		t.Fatalf("marshal truncated logsResult: %v", err)
	}
	if len(b) > maxLogBytes {
		t.Fatalf("truncated JSON length = %d, want <= %d", len(b), maxLogBytes)
	}
	if len(gotBig) == 0 || gotBig[len(gotBig)-1].Line != "final-line" {
		t.Fatalf("expected trailing line to be preserved, got %d records", len(gotBig))
	}

	// Single oversized record must still fit within maxLogBytes.
	huge := []telemetry.LogRecord{{Service: "web-blue", Line: strings.Repeat("y", maxLogBytes*2)}}
	gotHuge, truncHuge := capLogRecordsBytes(huge)
	if !truncHuge || len(gotHuge) != 1 {
		t.Fatalf("expected single oversized record truncated, trunc=%v len=%d", truncHuge, len(gotHuge))
	}
	bh, err := json.Marshal(logsResult{Lines: gotHuge, Truncated: truncHuge})
	if err != nil || len(bh) > maxLogBytes {
		t.Fatalf("single oversized record JSON length = %d (err=%v), want <= %d", len(bh), err, maxLogBytes)
	}

	baseDir := t.TempDir()
	store, err := statetest.Open(baseDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	tel, err := telemetry.Open(filepath.Join(baseDir, "telemetry"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tel.Close() })

	telemetry.SetSkipSyncForTesting(t, true)
	for range maxHistoryLimit + 15 {
		if err := tel.RecordDeploy(telemetry.DeployEvent{App: "demo", Event: telemetry.EventDeploy, Result: "ok"}); err != nil {
			t.Fatal(err)
		}
	}
	srv := &Server{
		BaseDir: baseDir,
		Engine:  &deploy.Engine{Store: store, Telemetry: tel},
	}
	_, out, err := srv.handleHistory(t.Context(), nil, historyInput{App: "demo", Limit: 9999})
	if err != nil {
		t.Fatalf("handleHistory failed: %v", err)
	}
	if len(out.Events) != maxHistoryLimit {
		t.Fatalf("history event count = %d, want capped at %d", len(out.Events), maxHistoryLimit)
	}
}

func TestMCPRejectsHostileAppNamesAndReleaseIDs(t *testing.T) {
	baseDir := t.TempDir()
	store, err := statetest.Open(baseDir)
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
	srv := &Server{
		BaseDir: baseDir,
		Engine: &deploy.Engine{
			Store:     store,
			Traefik:   tw,
			Telemetry: tel,
			Backend:   b,
			Runner:    noopRunner{},
		},
	}

	srvIn, cliOut := io.Pipe()
	cliIn, srvOut := io.Pipe()
	srvDone := make(chan struct{})
	go func() {
		defer close(srvDone)
		_ = srv.ServeStdio(t.Context(), srvIn, srvOut)
	}()

	client := sdkmcp.NewClient(&sdkmcp.Implementation{Name: "test-client", Version: "0.0.1"}, nil)
	session, err := client.Connect(t.Context(), &sdkmcp.IOTransport{Reader: cliIn, Writer: cliOut}, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	t.Cleanup(func() {
		_ = session.Close()
		_ = cliOut.Close()
		_ = cliIn.Close()
		_ = srvIn.Close()
		_ = srvOut.Close()
		<-srvDone
	})
	ctx := t.Context()

	hostileApps := []string{"../etc", "app_with_underscore", "-flag", "bad\nname", "bad\x00name"}
	for _, bad := range hostileApps {
		toolCalls := []struct {
			name string
			args map[string]any
		}{
			{"sublet_status", map[string]any{"app": bad}},
			{"sublet_releases", map[string]any{"app": bad}},
			{"sublet_secret_ls", map[string]any{"app": bad}},
			{"sublet_diagnose", map[string]any{"app": bad}},
			{"sublet_rollback", map[string]any{"app": bad}},
			{"sublet_redeploy", map[string]any{"app": bad}},
			{"sublet_start", map[string]any{"app": bad}},
			{"sublet_stop", map[string]any{"app": bad}},
			{"sublet_maintenance", map[string]any{"app": bad, "on": true}},
			{"sublet_history", map[string]any{"app": bad}},
			{"sublet_logs", map[string]any{"app": bad}},
		}
		for _, tc := range toolCalls {
			res, callErr := session.CallTool(ctx, &sdkmcp.CallToolParams{Name: tc.name, Arguments: tc.args})
			if callErr == nil && (res == nil || !res.IsError) {
				t.Fatalf("%s(%q) unexpectedly succeeded: %+v", tc.name, bad, res)
			}
		}
	}

	for _, badRel := range []string{"../000001", "000001\nfoo", "abc", "000001/../../etc"} {
		res, callErr := session.CallTool(ctx, &sdkmcp.CallToolParams{
			Name:      "sublet_rollback",
			Arguments: map[string]any{"app": "demo", "release": badRel},
		})
		if callErr == nil && (res == nil || !res.IsError) {
			t.Fatalf("sublet_rollback(release=%q) unexpectedly succeeded: %+v", badRel, res)
		}
		if res != nil && !strings.Contains(firstText(t, res), "invalid release id") {
			t.Fatalf("sublet_rollback(release=%q) failed with unexpected error: %s", badRel, firstText(t, res))
		}
	}
}

func TestMCPUnreadableActiveReleaseFailsClosed(t *testing.T) {
	baseDir := t.TempDir()
	store, err := statetest.Open(baseDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	tw, err := traefik.Open(filepath.Join(baseDir, "traefik", "apps.d"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tw.Close() })

	fr := funcRunner(func(backend.Cmd) (backend.Result, error) { return backend.Result{}, nil })
	b := backend.NewRootless(backend.RootlessConfig{RuntimeUID: 1001, HomeDir: t.TempDir(), Runner: fr})
	eng := &deploy.Engine{
		Store:        store,
		Traefik:      tw,
		Backend:      b,
		Runner:       fr,
		Secrets:      secrets.NewManager(b, fr),
		HTTPClient:   &http.Client{Transport: okRoundTripper{}},
		PollInterval: 2 * time.Millisecond,
		CutoverDelay: -1,
	}

	raw := []byte("app = \"demo\"\n[[routes]]\nport = 3000\ndomains = [\"demo.example.com\"]\n[web]\nhealthcheck = \"/healthz\"\n")
	if _, err := eng.Deploy(t.Context(), deploy.Request{ManifestRaw: raw, Image: "localhost/sublet-demo:v1", LocalImage: true}); err != nil {
		t.Fatal(err)
	}
	if err := store.WithExistingApp("demo", func(tx *state.AppTx) error {
		meta := tx.Meta()
		meta.ActiveSecrets = map[string]string{"API_KEY": "demo_API_KEY_1111111111111111"}
		return tx.SaveMeta(meta)
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Deploy(t.Context(), deploy.Request{ManifestRaw: raw, Image: "localhost/sublet-demo:v2", LocalImage: true}); err != nil {
		t.Fatal(err)
	}

	meta, err := store.LoadMeta("demo")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(baseDir, "apps", "demo", "releases", meta.ActiveReleaseID, "release.json")); err != nil {
		t.Fatal(err)
	}

	srv := &Server{Version: "0.2.0-test", BaseDir: baseDir, Engine: eng}
	srvIn, cliOut := io.Pipe()
	cliIn, srvOut := io.Pipe()
	srvDone := make(chan struct{})
	go func() {
		defer close(srvDone)
		_ = srv.ServeStdio(t.Context(), srvIn, srvOut)
	}()
	t.Cleanup(func() {
		_ = cliOut.Close()
		_ = cliIn.Close()
		<-srvDone
	})

	client := sdkmcp.NewClient(&sdkmcp.Implementation{Name: "test-client", Version: "1.0.0"}, nil)
	session, err := client.Connect(t.Context(), &sdkmcp.IOTransport{Reader: cliIn, Writer: cliOut}, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })

	// sublet_secret_ls must fail closed rather than reporting deployed keys as staged.
	secRes, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{
		Name:      "sublet_secret_ls",
		Arguments: map[string]any{"app": "demo"},
	})
	if err == nil && (secRes == nil || !secRes.IsError) {
		t.Fatalf("expected sublet_secret_ls to fail closed on unreadable active release, got: %s", firstText(t, secRes))
	}

	// sublet_status must surface pending_secrets_unknown:true rather than looking like a clean deploy.
	stRes, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{
		Name:      "sublet_status",
		Arguments: map[string]any{},
	})
	if err != nil || stRes.IsError {
		t.Fatalf("sublet_status failed: err=%v res=%+v", err, stRes)
	}
	body := firstText(t, stRes)
	if !strings.Contains(body, `"pending_secrets_unknown":true`) {
		t.Fatalf("expected pending_secrets_unknown:true in sublet_status output, got:\n%s", body)
	}
}
