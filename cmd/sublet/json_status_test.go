package main

import (
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/deploy"
	"github.com/benalbrecht/sublet/internal/doctor"
	"github.com/benalbrecht/sublet/internal/egress"
	"github.com/benalbrecht/sublet/internal/mcp"
	"github.com/benalbrecht/sublet/internal/secrets"
	"github.com/benalbrecht/sublet/internal/state"
	"github.com/benalbrecht/sublet/internal/telemetry"
)

func decodeJSONStrict[T any](t *testing.T, raw string) T {
	t.Helper()
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		t.Fatal("expected JSON on stdout, got empty output")
	}
	var out T
	if err := json.Unmarshal([]byte(trimmed), &out); err != nil {
		t.Fatalf("stdout is not valid %T JSON: %v\nstdout:\n%s", out, err, raw)
	}
	return out
}

func assertJSONErrorStdout(t *testing.T, raw string, wantSubstr string) {
	t.Helper()
	env := decodeJSONStrict[map[string]any](t, raw)
	msg, _ := env["error"].(string)
	if msg == "" {
		t.Fatalf("expected non-empty \"error\" field in JSON stdout, got:\n%s", raw)
	}
	if wantSubstr != "" && !strings.Contains(msg, wantSubstr) {
		t.Fatalf("JSON error = %q, want substring %q", msg, wantSubstr)
	}
}

func TestStatusJSONMatchesMCPAppStatus(t *testing.T) {
	ctx := t.Context()
	c, baseDir, _, stdout, _ := newTestCLI(t)

	// Configure host egress for app "rich".
	cfgPath := filepath.Join(t.TempDir(), "egress.toml")
	sockDir := filepath.Join(t.TempDir(), "egress-sock")
	c.egressConfigPath = cfgPath
	c.egressSocketDir = sockDir
	const egToml = `
[services.pg]
alias = "pg.egress.internal"
target = "10.0.0.5:5432"
port = 5432
allow_apps = ["rich"]
`
	if err := os.WriteFile(cfgPath, []byte(egToml), 0o600); err != nil {
		t.Fatal(err)
	}
	egCfg, err := egress.ParseConfig([]byte(egToml))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(sockDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sockDir, "policy.sha256"), []byte(egCfg.PolicyDigest()+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, r := range egCfg.SpecForApp("rich").Routes {
		p := filepath.Join(sockDir, filepath.FromSlash(r.SocketRelPath))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// Set one secret before deploy (becomes deployed), deploy a rich manifest, then stage another secret.
	if err := c.run(ctx, []string{"secret", "set", "-a", "rich", "DEPLOYED_KEY=topsecret_deployed"}); err != nil {
		t.Fatalf("secret set deployed: %v", err)
	}

	manifestPath := filepath.Join(t.TempDir(), "sublet.toml")
	const richManifest = `
app = "rich"

[env]
DEPLOYED_KEY = "${secret:DEPLOYED_KEY}"

[[routes]]
port = 3000
domains = ["rich.example.com", "www.rich.example.com"]
[web]
healthcheck = "/healthz"
volumes = ["data:/data"]

[workers.queue]
command = "run-worker"

[cron.cleanup]
schedule = "@hourly"
command = "cleanup"

[addons.redis]
image = "docker.io/library/redis:7-alpine"
volumes = ["redis:/var/lib/redis"]
`
	if err := os.WriteFile(manifestPath, []byte(richManifest), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := c.run(ctx, []string{"deploy", "--manifest", manifestPath, "--image", "localhost/sublet-rich:v1", "--local"}); err != nil {
		t.Fatalf("deploy rich: %v", err)
	}
	if err := c.run(ctx, []string{"secret", "set", "-a", "rich", "DEPLOYED_KEY=topsecret_rotated"}); err != nil {
		t.Fatalf("secret set rotated: %v", err)
	}

	// 1. CLI `sublet status --json`
	stdout.Reset()
	if err := c.run(ctx, []string{"status", "--json"}); err != nil {
		t.Fatalf("status --json: %v", err)
	}
	cliRaw := stdout.String()
	cliStatuses := decodeJSONStrict[[]deploy.AppStatus](t, cliRaw)
	if len(cliStatuses) != 1 {
		t.Fatalf("CLI status count = %d, want 1", len(cliStatuses))
	}

	// 2. MCP `sublet_status` against the exact same Engine
	eng, cleanup, err := c.openEngine(baseDir)
	if err != nil {
		t.Fatalf("openEngine: %v", err)
	}
	defer cleanup()

	srv := &mcp.Server{Version: "test", BaseDir: baseDir, Engine: eng}
	srvIn, cliOut := io.Pipe()
	cliIn, srvOut := io.Pipe()
	srvDone := make(chan struct{})
	go func() {
		defer close(srvDone)
		_ = srv.ServeStdio(ctx, srvIn, srvOut)
	}()

	client := sdkmcp.NewClient(&sdkmcp.Implementation{Name: "parity-test", Version: "1.0.0"}, nil)
	session, err := client.Connect(ctx, &sdkmcp.IOTransport{Reader: cliIn, Writer: cliOut}, nil)
	if err != nil {
		t.Fatalf("mcp connect: %v", err)
	}
	t.Cleanup(func() {
		_ = session.Close()
		_ = cliOut.Close()
		_ = cliIn.Close()
		_ = srvIn.Close()
		_ = srvOut.Close()
		<-srvDone
	})

	mcpRes, err := session.CallTool(ctx, &sdkmcp.CallToolParams{Name: "sublet_status", Arguments: map[string]any{}})
	if err != nil || mcpRes.IsError {
		t.Fatalf("sublet_status MCP failed: err=%v res=%+v", err, mcpRes)
	}
	tc, ok := mcpRes.Content[0].(*sdkmcp.TextContent)
	if !ok {
		t.Fatalf("expected *TextContent, got %T", mcpRes.Content[0])
	}
	mcpText := tc.Text
	mcpWrapped := decodeJSONStrict[struct {
		Apps []deploy.AppStatus `json:"apps"`
	}](t, mcpText)
	mcpStatuses := mcpWrapped.Apps

	if !reflect.DeepEqual(cliStatuses, mcpStatuses) {
		t.Fatalf("CLI status --json and MCP sublet_status diverged!\nCLI: %+v\nMCP: %+v", cliStatuses, mcpStatuses)
	}
	if strings.Contains(cliRaw+mcpText, "topsecret_") {
		t.Fatalf("secret value leaked in status JSON")
	}

	st := cliStatuses[0]
	if st.App != "rich" || st.ActiveReleaseID != "000001" || st.PendingSecrets != 1 {
		t.Fatalf("unexpected core status fields: %+v", st)
	}
	if len(st.Routes) != 1 || st.Routes[0].Port != 3000 || !reflect.DeepEqual(st.Routes[0].Domains, []string{"rich.example.com", "www.rich.example.com"}) || st.Routes[0].Visibility != "public" {
		t.Fatalf("routes = %+v", st.Routes)
	}
	if !reflect.DeepEqual(st.Workers, []string{"queue"}) || !reflect.DeepEqual(st.Cron, []string{"cleanup"}) || !reflect.DeepEqual(st.Addons, []string{"redis"}) {
		t.Fatalf("roles metadata mismatch: workers=%v cron=%v addons=%v", st.Workers, st.Cron, st.Addons)
	}
	if !reflect.DeepEqual(st.Volumes, []string{"data:/data", "redis:/var/lib/redis"}) {
		t.Fatalf("volumes = %v", st.Volumes)
	}
	if !reflect.DeepEqual(st.EgressServices, []string{"pg"}) || st.EgressStale {
		t.Fatalf("egress mismatch: services=%v stale=%v", st.EgressServices, st.EgressStale)
	}
	if st.LastDeploy == nil || st.LastDeploy.Event != "sublet.deploy" || st.LastDeploy.Result != "ok" {
		t.Fatalf("last_deploy = %+v", st.LastDeploy)
	}
}

func TestStatusSingleAppDetailAndJSON(t *testing.T) {
	ctx := t.Context()
	c, _, _, stdout, _ := newTestCLI(t)

	// Empty store -> host-wide `--json` emits `[]` (never `null`).
	stdout.Reset()
	if err := c.run(ctx, []string{"status", "--json"}); err != nil {
		t.Fatalf("empty status --json: %v", err)
	}
	if strings.TrimSpace(stdout.String()) != "[]" {
		t.Fatalf("empty status --json = %q, want []", stdout.String())
	}

	// Deploy an app with workers, cron, volumes, egress, and secrets.
	cfgPath := filepath.Join(t.TempDir(), "egress.toml")
	sockDir := filepath.Join(t.TempDir(), "egress-sock")
	c.egressConfigPath = cfgPath
	c.egressSocketDir = sockDir
	const egToml = `
[services.db]
alias = "db.egress.internal"
target = "10.0.0.9:5432"
port = 5432
allow_apps = ["detail"]
`
	if err := os.WriteFile(cfgPath, []byte(egToml), 0o600); err != nil {
		t.Fatal(err)
	}
	egCfg, err := egress.ParseConfig([]byte(egToml))
	if err != nil {
		t.Fatal(err)
	}
	_ = os.MkdirAll(sockDir, 0o755)
	_ = os.WriteFile(filepath.Join(sockDir, "policy.sha256"), []byte(egCfg.PolicyDigest()+"\n"), 0o644)
	for _, r := range egCfg.SpecForApp("detail").Routes {
		p := filepath.Join(sockDir, filepath.FromSlash(r.SocketRelPath))
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		_ = os.WriteFile(p, nil, 0o600)
	}

	mPath := filepath.Join(t.TempDir(), "sublet.toml")
	const mBody = `
app = "detail"
[[routes]]
port = 8080
domains = ["detail.example.com"]
[web]
healthcheck = "/healthz"
volumes = ["uploads:/srv/uploads"]
[workers.bg]
command = "bg-worker"
[cron.nightly]
schedule = "@daily"
command = "nightly-job"
`
	if err := os.WriteFile(mPath, []byte(mBody), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := c.run(ctx, []string{"secret", "set", "-a", "detail", "API_TOKEN=canary_detail_secret"}); err != nil {
		t.Fatalf("secret set: %v", err)
	}
	if err := c.run(ctx, []string{"deploy", "--manifest", mPath, "--image", "localhost/sublet-detail:v1", "--local"}); err != nil {
		t.Fatalf("deploy: %v", err)
	}

	// Single-app human detail view.
	stdout.Reset()
	if err := c.run(ctx, []string{"status", "-a", "detail"}); err != nil {
		t.Fatalf("status -a detail: %v", err)
	}
	human := stdout.String()
	for _, want := range []string{
		"App:         detail",
		"Status:      running",
		"Maintenance: off",
		"Release:     000001",
		"Slot:        blue (ports 8080->18002)",
		"Image:       localhost/sublet-detail:v1",
		"Routes:      detail.example.com -> :8080",
		"Workers:     bg",
		"Cron:        nightly",
		"Volumes:     uploads:/srv/uploads",
		"Secrets:     1 configured (API_TOKEN)",
		"Egress:      db (applied)",
		"Last deploy: sublet.deploy ok",
	} {
		if !strings.Contains(human, want) {
			t.Fatalf("status -a detail missing %q:\n%s", want, human)
		}
	}
	if strings.Contains(human, "canary_detail_secret") {
		t.Fatalf("secret value leaked in status detail:\n%s", human)
	}

	// Single-app `--json` emits a single AppStatus object (not an array).
	stdout.Reset()
	if err := c.run(ctx, []string{"status", "-a", "detail", "--json"}); err != nil {
		t.Fatalf("status -a detail --json: %v", err)
	}
	if !strings.HasPrefix(strings.TrimSpace(stdout.String()), "{") {
		t.Fatalf("status -a --json should emit a single JSON object, got:\n%s", stdout.String())
	}
	single := decodeJSONStrict[deploy.AppStatus](t, stdout.String())
	if single.App != "detail" || single.ActiveReleaseID != "000001" || len(single.Routes) != 1 || single.Routes[0].Port != 8080 || single.LastDeploy == nil {
		t.Fatalf("unexpected single-app AppStatus: %+v", single)
	}

	// Unknown app with `--json` -> non-zero error AND valid JSON error on stdout.
	stdout.Reset()
	if err := c.run(ctx, []string{"status", "-a", "missing", "--json"}); err == nil {
		t.Fatal("expected error for unknown app in status -a missing --json")
	}
	assertJSONErrorStdout(t, stdout.String(), `app "missing" not found`)
}

func TestPerCommandJSONSuccessAndFailure(t *testing.T) {
	ctx := t.Context()
	c, _, _, stdout, stderr := newTestCLI(t)

	mDir := t.TempDir()
	mPath := filepath.Join(mDir, "sublet.toml")
	const manifestBody = "app = \"demo\"\n[[routes]]\nport = 3000\ndomains = [\"demo.example.com\"]\n[web]\nhealthcheck = \"/healthz\"\n"
	if err := os.WriteFile(mPath, []byte(manifestBody), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. Local `deploy --json` success + early failure.
	stdout.Reset()
	if err := c.run(ctx, []string{"deploy", "--manifest", mPath, "--image", "localhost/sublet-demo:v1", "--local", "--json"}); err != nil {
		t.Fatalf("local deploy v1 --json: %v", err)
	}
	d1 := decodeJSONStrict[deploy.Result](t, stdout.String())
	if d1.App != "demo" || d1.ActiveSlot != state.SlotBlue || d1.ReleaseID != "000001" {
		t.Fatalf("unexpected deploy v1 JSON: %+v", d1)
	}

	// Deploy v2 so rollback has a previous release.
	stdout.Reset()
	if err := c.run(ctx, []string{"deploy", "--manifest", mPath, "--image", "localhost/sublet-demo:v2", "--local", "--json"}); err != nil {
		t.Fatalf("local deploy v2 --json: %v", err)
	}
	d2 := decodeJSONStrict[deploy.Result](t, stdout.String())
	if d2.ActiveSlot != state.SlotGreen || d2.ReleaseID != "000002" {
		t.Fatalf("unexpected deploy v2 JSON: %+v", d2)
	}

	// Local `deploy --json` early failure (missing --image).
	stdout.Reset()
	if err := c.run(ctx, []string{"deploy", "--manifest", mPath, "--json"}); err == nil {
		t.Fatal("expected error for local deploy without --image")
	}
	assertJSONErrorStdout(t, stdout.String(), "is required")

	// 2. Remote `deploy --json` success (stderr banner stays on stderr, stdout is pure JSON).
	fake := &fakeSSH{
		onRun: func(_, _ string, remoteArgs []string) (backend.Result, error) {
			joined := strings.Join(remoteArgs, " ")
			if strings.Contains(joined, "sublet _build --app demo") {
				tag := "abc1234"
				if idx := slices.Index(remoteArgs, "--tag"); idx >= 0 && idx+1 < len(remoteArgs) {
					tag = remoteArgs[idx+1]
				}
				return backend.Result{Stdout: `{"image":"localhost/sublet-demo:` + tag + `","stage_name":"demo_` + tag + `","build_ms":42}` + "\n"}, nil
			}
			if strings.Contains(joined, "sublet _server deploy") {
				return backend.Result{Stdout: `{"app":"demo","active_slot":"blue","active_port":18002,"release_id":"000003","strategy":"blue-green"}` + "\n"}, nil
			}
			return backend.Result{}, nil
		},
	}
	c.sshFactory = func(_ int) sshRunner { return fake }
	stdout.Reset()
	stderr.Reset()
	if err := c.run(ctx, []string{"deploy", "-H", "paas.example.com", "--manifest", mPath, "--json"}); err != nil {
		t.Fatalf("remote deploy --json: %v", err)
	}
	if stderr.String() != "" {
		t.Fatalf("expected empty stderr under --json (target banner suppressed), got %q", stderr.String())
	}
	rd := decodeJSONStrict[deploy.Result](t, stdout.String())
	if rd.App != "demo" || rd.ReleaseID != "000003" {
		t.Fatalf("unexpected remote deploy JSON: %+v", rd)
	}

	// Remote `deploy --json` candidate healthcheck failure preserves structured hint and recent_logs.
	fake.onRun = func(_, _ string, remoteArgs []string) (backend.Result, error) {
		joined := strings.Join(remoteArgs, " ")
		if strings.Contains(joined, "sublet _build --app demo") {
			tag := ""
			for i := range len(remoteArgs) - 1 {
				if remoteArgs[i] == "--tag" {
					tag = remoteArgs[i+1]
				}
			}
			return backend.Result{Stdout: `{"image":"localhost/sublet-demo:` + tag + `","stage_name":"demo_` + tag + `","build_ms":42}` + "\n"}, nil
		}
		if strings.Contains(joined, "sublet _server deploy") {
			return backend.Result{
				Stdout: `{"app":"demo","strategy":"blue-green","meta_effect":"rejected","error":"candidate healthcheck failed","hint":"check volume uid","recent_logs":["panic: boom"]}` + "\n",
				Stderr: "sublet: candidate healthcheck failed\nrecent logs (app_demo_web-green.service):\n  panic: boom\n",
			}, errors.New("exit status 1")
		}
		return backend.Result{}, nil
	}
	stdout.Reset()
	stderr.Reset()
	err := c.run(ctx, []string{"deploy", "-H", "paas.example.com", "--manifest", mPath, "--json"})
	if err == nil {
		t.Fatal("expected remote deploy healthcheck failure")
	}
	if _, isRep := errors.AsType[reportedError](err); !isRep {
		t.Fatalf("expected reportedError for --json deploy failure, got %T: %v", err, err)
	}
	failRes := decodeJSONStrict[deploy.Result](t, stdout.String())
	if failRes.Error != "candidate healthcheck failed" || failRes.Hint != "check volume uid" || len(failRes.RecentLogs) != 1 || failRes.RecentLogs[0] != "panic: boom" {
		t.Fatalf("unexpected structured deploy --json failure: %+v", failRes)
	}

	// Remote `deploy --json` failure during `_build` emits `{"error":...}` on stdout.
	fake.onRun = func(_, _ string, remoteArgs []string) (backend.Result, error) {
		if strings.Contains(strings.Join(remoteArgs, " "), "sublet _build --app demo") {
			return backend.Result{}, errors.New("dockerfile syntax error")
		}
		return backend.Result{}, nil
	}
	stdout.Reset()
	if err := c.run(ctx, []string{"deploy", "-H", "paas.example.com", "--manifest", mPath, "--json"}); err == nil {
		t.Fatal("expected remote deploy _build failure")
	}
	assertJSONErrorStdout(t, stdout.String(), "remote _build failed")

	// Remote `deploy --json` failure during `rsync` emits `{"error":...}` on stdout.
	fake.onSync = func(_, _, _ string) (int64, error) { return 0, errors.New("rsync broken pipe") }
	stdout.Reset()
	if err := c.run(ctx, []string{"deploy", "-H", "paas.example.com", "--manifest", mPath, "--json"}); err == nil {
		t.Fatal("expected remote deploy rsync failure")
	}
	assertJSONErrorStdout(t, stdout.String(), "rsync broken pipe")

	// 3. `rollback --json` success + early failure.
	stdout.Reset()
	if err := c.run(ctx, []string{"rollback", "-a", "demo", "--json"}); err != nil {
		t.Fatalf("rollback --json: %v", err)
	}
	rb := decodeJSONStrict[deploy.Result](t, stdout.String())
	if rb.App != "demo" || rb.ActiveSlot != state.SlotBlue {
		t.Fatalf("unexpected rollback JSON: %+v", rb)
	}

	stdout.Reset()
	if err := c.run(ctx, []string{"rollback", "-a", "nonexistent", "--json"}); err == nil {
		t.Fatal("expected rollback error for unknown app")
	}
	assertJSONErrorStdout(t, stdout.String(), "")

	// `redeploy --json` early failure (missing sublet.toml inference).
	stdout.Reset()
	if err := c.run(ctx, []string{"redeploy", "--json"}); err == nil {
		t.Fatal("expected redeploy error with missing app")
	}
	assertJSONErrorStdout(t, stdout.String(), "no app specified")

	// 4. `egress ls --json`: missing config -> `[]`, configured -> entries, malformed -> JSON error.
	missingCfg := filepath.Join(t.TempDir(), "missing-egress.toml")
	stdout.Reset()
	if err := c.run(ctx, []string{"egress", "ls", "--config", missingCfg, "--json"}); err != nil {
		t.Fatalf("egress ls missing --json: %v", err)
	}
	if strings.TrimSpace(stdout.String()) != "[]" {
		t.Fatalf("egress ls missing --json = %q, want []", stdout.String())
	}

	goodCfg := filepath.Join(t.TempDir(), "good-egress.toml")
	const egBody = `
[services.api]
alias = "api.egress.internal"
target = "203.0.113.10:443"
port = 443
sni = ["api.vendor.test"]
allow_apps = ["demo"]
`
	if err := os.WriteFile(goodCfg, []byte(egBody), 0o600); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	if err := c.run(ctx, []string{"egress", "ls", "--config", goodCfg, "--json"}); err != nil {
		t.Fatalf("egress ls --json: %v", err)
	}
	egEntries := decodeJSONStrict[[]egressListEntry](t, stdout.String())
	if len(egEntries) != 1 || egEntries[0].Service != "api" || egEntries[0].Mode != "tls" || !reflect.DeepEqual(egEntries[0].SNI, []string{"api.vendor.test"}) || !reflect.DeepEqual(egEntries[0].AllowApps, []string{"demo"}) {
		t.Fatalf("unexpected egress ls JSON: %+v", egEntries)
	}

	badCfg := filepath.Join(t.TempDir(), "bad-egress.toml")
	if err := os.WriteFile(badCfg, []byte("not = [valid toml"), 0o600); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	if err := c.run(ctx, []string{"egress", "ls", "--config", badCfg, "--json"}); err == nil {
		t.Fatal("expected egress ls error on malformed config")
	}
	assertJSONErrorStdout(t, stdout.String(), "")

	// 5. `secret ls`, `secret set`, `secret import`, `secret unset` `--json` success + failure.
	stdout.Reset()
	if err := c.run(ctx, []string{"secret", "ls", "-a", "demo", "--json"}); err != nil {
		t.Fatalf("secret ls empty --json: %v", err)
	}
	if strings.TrimSpace(stdout.String()) != "[]" {
		t.Fatalf("secret ls empty --json = %q, want []", stdout.String())
	}

	stdout.Reset()
	if err := c.run(ctx, []string{"secret", "set", "-a", "demo", "--json", "K1=v1"}); err != nil {
		t.Fatalf("secret set --json: %v", err)
	}
	setRes := decodeJSONStrict[secretSetResult](t, stdout.String())
	if setRes.App != "demo" || !setRes.MetaSaved || !reflect.DeepEqual(setRes.Keys, []string{"K1"}) {
		t.Fatalf("unexpected secret set JSON: %+v", setRes)
	}

	c.stdin = strings.NewReader("K2=v2\n")
	stdout.Reset()
	if err := c.run(ctx, []string{"secret", "import", "-a", "demo", "--json"}); err != nil {
		t.Fatalf("secret import --json: %v", err)
	}
	impRes := decodeJSONStrict[secretSetResult](t, stdout.String())
	if impRes.App != "demo" || !impRes.MetaSaved || !reflect.DeepEqual(impRes.Keys, []string{"K2"}) {
		t.Fatalf("unexpected secret import JSON: %+v", impRes)
	}

	stdout.Reset()
	if err := c.run(ctx, []string{"secret", "ls", "-a", "demo", "--json"}); err != nil {
		t.Fatalf("secret ls --json: %v", err)
	}
	lsEntries := decodeJSONStrict[[]secretListEntry](t, stdout.String())
	if len(lsEntries) != 2 || lsEntries[0].Key != "K1" || lsEntries[0].State != secrets.StateStagedUnused || lsEntries[1].Key != "K2" {
		t.Fatalf("unexpected secret ls JSON: %+v", lsEntries)
	}

	stdout.Reset()
	if err := c.run(ctx, []string{"secret", "unset", "-a", "demo", "--json", "K1"}); err != nil {
		t.Fatalf("secret unset --json: %v", err)
	}
	unsetRes := decodeJSONStrict[secretUnsetResult](t, stdout.String())
	if unsetRes.App != "demo" || !unsetRes.MetaSaved || !reflect.DeepEqual(unsetRes.Keys, []string{"K1"}) {
		t.Fatalf("unexpected secret unset JSON: %+v", unsetRes)
	}

	stdout.Reset()
	if err := c.run(ctx, []string{"secret", "unset", "-a", "missing", "--json", "K1"}); err == nil {
		t.Fatal("expected secret unset error for unknown app")
	}
	assertJSONErrorStdout(t, stdout.String(), "")

	stdout.Reset()
	if err := c.run(ctx, []string{"secret", "ls", "-a", "missing", "--json"}); err == nil {
		t.Fatal("expected secret ls error for unknown app")
	}
	assertJSONErrorStdout(t, stdout.String(), "")

	// 6. Client-side remote forwarding errors with `--json` (SSH 255 & non-Linux guard).
	c.passthrough = func(_ context.Context, _ backend.Cmd) error {
		return exec.Command("sh", "-c", "exit 255").Run()
	}
	stdout.Reset()
	if err := c.run(ctx, []string{"status", "-H", "down.example.com", "--json"}); err == nil {
		t.Fatal("expected SSH 255 error")
	}
	assertJSONErrorStdout(t, stdout.String(), "cannot reach host")

	c.goos = "darwin"
	stdout.Reset()
	if err := c.run(ctx, []string{"status", "--json"}); err == nil {
		t.Fatal("expected non-Linux guard error")
	}
	assertJSONErrorStdout(t, stdout.String(), "local server commands require Linux")
}

func TestSecretJSONNeverLeaksValues(t *testing.T) {
	ctx := t.Context()
	c, _, _, stdout, stderr := newTestCLI(t)

	const canary = "SUPER_SECRET_CANARY_987654321"
	assertNoLeak := func(label string) {
		t.Helper()
		if strings.Contains(stdout.String(), canary) || strings.Contains(stderr.String(), canary) {
			t.Fatalf("%s leaked secret canary!\nstdout: %s\nstderr: %s", label, stdout.String(), stderr.String())
		}
	}

	// Success paths: set, import (dotenv), import (json), ls, unset.
	stdout.Reset()
	stderr.Reset()
	if err := c.run(ctx, []string{"secret", "set", "-a", "vault", "--json", "S1=" + canary}); err != nil {
		t.Fatalf("secret set --json: %v", err)
	}
	decodeJSONStrict[secretSetResult](t, stdout.String())
	assertNoLeak("secret set success")

	c.stdin = strings.NewReader("S2=" + canary + "\n")
	stdout.Reset()
	stderr.Reset()
	if err := c.run(ctx, []string{"secret", "import", "-a", "vault", "--json"}); err != nil {
		t.Fatalf("secret import dotenv --json: %v", err)
	}
	decodeJSONStrict[secretSetResult](t, stdout.String())
	assertNoLeak("secret import dotenv success")

	c.stdin = strings.NewReader(`{"S3":"` + canary + `"}`)
	stdout.Reset()
	stderr.Reset()
	if err := c.run(ctx, []string{"secret", "import", "-a", "vault", "--format", "json", "--json"}); err != nil {
		t.Fatalf("secret import json --json: %v", err)
	}
	decodeJSONStrict[secretSetResult](t, stdout.String())
	assertNoLeak("secret import json success")

	stdout.Reset()
	stderr.Reset()
	if err := c.run(ctx, []string{"secret", "ls", "-a", "vault", "--json"}); err != nil {
		t.Fatalf("secret ls --json: %v", err)
	}
	decodeJSONStrict[[]secretListEntry](t, stdout.String())
	assertNoLeak("secret ls success")

	stdout.Reset()
	stderr.Reset()
	if err := c.run(ctx, []string{"secret", "unset", "-a", "vault", "--json", "S1"}); err != nil {
		t.Fatalf("secret unset --json: %v", err)
	}
	decodeJSONStrict[secretUnsetResult](t, stdout.String())
	assertNoLeak("secret unset success")

	// Failure paths containing canary value in input.
	stdout.Reset()
	stderr.Reset()
	if err := c.run(ctx, []string{"secret", "set", "-a", "vault", "--json", canary}); err == nil {
		t.Fatal("expected error for malformed secret pair")
	}
	assertJSONErrorStdout(t, stdout.String(), "expected KEY=VALUE")
	assertNoLeak("secret set missing =")

	stdout.Reset()
	stderr.Reset()
	if err := c.run(ctx, []string{"secret", "set", "-a", "vault", "--json", "1BAD=" + canary}); err == nil {
		t.Fatal("expected error for invalid secret key")
	}
	assertJSONErrorStdout(t, stdout.String(), "")
	assertNoLeak("secret set invalid key")

	c.stdin = strings.NewReader("BAD=\"unterminated_" + canary)
	stdout.Reset()
	stderr.Reset()
	if err := c.run(ctx, []string{"secret", "import", "-a", "vault", "--json"}); err == nil {
		t.Fatal("expected error for malformed dotenv")
	}
	assertJSONErrorStdout(t, stdout.String(), "redacted")
	assertNoLeak("secret import malformed dotenv")

	c.stdin = strings.NewReader(`{"BAD": "` + canary)
	stdout.Reset()
	stderr.Reset()
	if err := c.run(ctx, []string{"secret", "import", "-a", "vault", "--format", "json", "--json"}); err == nil {
		t.Fatal("expected error for malformed json")
	}
	assertJSONErrorStdout(t, stdout.String(), "redacted")
	assertNoLeak("secret import malformed json")
}

func TestLogsJSONSnapshotAndFollow(t *testing.T) {
	ctx := t.Context()
	c, baseDir, _, stdout, _ := newTestCLI(t)

	mPath := filepath.Join(t.TempDir(), "sublet.toml")
	const manifestBody = "app = \"logapp\"\n[[routes]]\nport = 3000\ndomains = [\"logapp.example.com\"]\n[web]\nhealthcheck = \"/healthz\"\n"
	if err := os.WriteFile(mPath, []byte(manifestBody), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := c.run(ctx, []string{"deploy", "--manifest", mPath, "--image", "localhost/sublet-logapp:v1", "--local"}); err != nil {
		t.Fatalf("deploy logapp: %v", err)
	}

	logPath := filepath.Join(baseDir, "telemetry", "apps", "logapp", "web-blue.log")
	const (
		ts1 = "2026-12-07T16:00:01Z"
		ts2 = "2026-12-07T16:00:02Z"
		ts3 = "2026-12-07T16:00:03Z"
		ts4 = "2026-12-07T16:00:04Z"
	)
	raw := strings.Join([]string{
		ts1 + " stdout F older-line",
		ts2 + " stdout P joined-",
		ts3 + " stdout F message",
		ts4 + " stderr F err-line",
	}, "\n") + "\n"
	if err := os.WriteFile(logPath, []byte(raw), 0o640); err != nil {
		t.Fatal(err)
	}

	// Snapshot with --lines 2 must return the last 2 logical joined records as JSONL.
	stdout.Reset()
	if err := c.run(ctx, []string{"logs", "-a", "logapp", "--lines", "2", "--json"}); err != nil {
		t.Fatalf("logs --json: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 JSONL lines, got %d:\n%s", len(lines), stdout.String())
	}
	var rec0, rec1 telemetry.LogRecord
	if err := json.Unmarshal([]byte(lines[0]), &rec0); err != nil {
		t.Fatalf("unmarshal line 0: %v (%s)", err, lines[0])
	}
	if err := json.Unmarshal([]byte(lines[1]), &rec1); err != nil {
		t.Fatalf("unmarshal line 1: %v (%s)", err, lines[1])
	}
	if rec0 != (telemetry.LogRecord{Timestamp: ts2, Stream: "stdout", Service: "web-blue", Line: "joined-message"}) {
		t.Fatalf("rec0 = %+v", rec0)
	}
	if rec1 != (telemetry.LogRecord{Timestamp: ts4, Stream: "stderr", Service: "web-blue", Line: "err-line"}) {
		t.Fatalf("rec1 = %+v", rec1)
	}

	// Early error with --json emits clean not-found JSON error envelope on stdout (snapshot & follow).
	stdout.Reset()
	if err := c.run(ctx, []string{"logs", "-a", "missing", "--json"}); err == nil {
		t.Fatal("expected error for unknown app in logs --json")
	}
	assertJSONErrorStdout(t, stdout.String(), `app "missing" not found`)

	stdout.Reset()
	if err := c.run(ctx, []string{"logs", "-a", "missing", "-f", "--json"}); err == nil {
		t.Fatal("expected error for unknown app in logs -f --json")
	}
	assertJSONErrorStdout(t, stdout.String(), `app "missing" not found`)

	// Streaming `-f --json` emits JSONL records and exits cleanly on cancel.
	var (
		mu      sync.Mutex
		liveOut strings.Builder
	)
	c.stdout = writerFunc(func(p []byte) (int, error) {
		mu.Lock()
		defer mu.Unlock()
		return liveOut.Write(p)
	})
	followCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() {
		done <- c.run(followCtx, []string{"logs", "-a", "logapp", "-f", "--lines", "1", "--json"})
	}()
	deadline := time.Now().Add(3 * time.Second)
	var streamed string
	for time.Now().Before(deadline) {
		mu.Lock()
		streamed = liveOut.String()
		mu.Unlock()
		if strings.Contains(streamed, "err-line") {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("logs -f --json: %v", err)
	}
	recLive := decodeJSONStrict[telemetry.LogRecord](t, streamed)
	if recLive != (telemetry.LogRecord{Timestamp: ts4, Stream: "stderr", Service: "web-blue", Line: "err-line"}) {
		t.Fatalf("logs -f --json record = %+v", recLive)
	}
}

func TestDiagnoseDoctorLifecycleRemoveHistoryJSONErrors(t *testing.T) {
	ctx := t.Context()
	c, _, _, stdout, _ := newTestCLI(t)
	emptyDir := t.TempDir()
	c.getwd = func() (string, error) { return emptyDir, nil }

	// 1. diagnose --json early failures: resolveApp, openEngine, diag.Run (unknown app).
	stdout.Reset()
	if err := c.run(ctx, []string{"diagnose", "--json"}); err == nil {
		t.Fatal("expected diagnose --json without -a or sublet.toml to fail")
	}
	assertJSONErrorStdout(t, stdout.String(), "sublet.toml")

	stdout.Reset()
	badDir := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(badDir, []byte("file"), 0o600); err != nil {
		t.Fatal(err)
	}
	origGetenv := c.getenv
	c.getenv = func(k string) string {
		if k == "SUBLET_DIR" {
			return badDir
		}
		return origGetenv(k)
	}
	if err := c.run(ctx, []string{"diagnose", "-a", "demo", "--json"}); err == nil {
		t.Fatal("expected diagnose --json with invalid SUBLET_DIR to fail")
	}
	c.getenv = origGetenv
	assertJSONErrorStdout(t, stdout.String(), "")

	stdout.Reset()
	if err := c.run(ctx, []string{"diagnose", "-a", "missing", "--json"}); err == nil {
		t.Fatal("expected diagnose --json for unknown app to fail")
	}
	assertJSONErrorStdout(t, stdout.String(), `app "missing" not found`)

	stdout.Reset()
	if err := c.run(ctx, []string{"releases", "-a", "missing", "--json"}); err == nil {
		t.Fatal("expected releases --json for unknown app to fail")
	}
	assertJSONErrorStdout(t, stdout.String(), `app "missing" not found`)

	// 2. doctor --json early failures: invalid --scope, --fix --host, doctorFixer error.
	stdout.Reset()
	if err := c.run(ctx, []string{"doctor", "--scope", "bogus", "--json"}); err == nil {
		t.Fatal("expected doctor --scope bogus --json to fail")
	}
	assertJSONErrorStdout(t, stdout.String(), "invalid --scope")

	stdout.Reset()
	if err := c.run(ctx, []string{"doctor", "--fix", "--host", "paas.example.com", "--json"}); err == nil {
		t.Fatal("expected doctor --fix --host --json to fail")
	}
	assertJSONErrorStdout(t, stdout.String(), "--fix cannot be combined with --host")

	origFixer := c.doctorFixer
	c.doctorFixer = func(_ context.Context, _ string, _ bool) (doctor.FixReport, error) {
		return doctor.FixReport{}, errors.New("doctor fix requires root")
	}
	stdout.Reset()
	if err := c.run(ctx, []string{"doctor", "--fix", "--json"}); err == nil {
		t.Fatal("expected doctor --fix --json fixer error to fail")
	}
	assertJSONErrorStdout(t, stdout.String(), "doctor fix requires root")
	c.doctorFixer = origFixer

	// 3. lifecycle (stop/start) and rm --json post-openEngine errors include "error".
	stdout.Reset()
	if err := c.run(ctx, []string{"stop", "-a", "missing", "--json"}); err == nil {
		t.Fatal("expected stop --json for missing app to fail")
	}
	stopRes := decodeJSONStrict[lifecycleResult](t, stdout.String())
	if stopRes.App != "missing" || stopRes.Op != "stop" || stopRes.MetaSaved || stopRes.Error == "" {
		t.Fatalf("stop missing json = %+v", stopRes)
	}

	stdout.Reset()
	if err := c.run(ctx, []string{"start", "-a", "missing", "--json"}); err == nil {
		t.Fatal("expected start --json for missing app to fail")
	}
	startRes := decodeJSONStrict[lifecycleResult](t, stdout.String())
	if startRes.App != "missing" || startRes.Op != "start" || startRes.MetaSaved || startRes.Error == "" {
		t.Fatalf("start missing json = %+v", startRes)
	}

	stdout.Reset()
	if err := c.run(ctx, []string{"rm", "--json", "missing"}); err == nil {
		t.Fatal("expected rm --json for missing app to fail")
	}
	rmRes := decodeJSONStrict[deploy.RemoveResult](t, stdout.String())
	if rmRes.App != "missing" || rmRes.AppDeleted || rmRes.Error == "" {
		t.Fatalf("rm missing json = %+v", rmRes)
	}

	// 4. history -a validates app name locally (plain and --json).
	stdout.Reset()
	if err := c.run(ctx, []string{"history", "-a", "../bad"}); err == nil {
		t.Fatal("expected history -a with invalid app name to fail")
	}
	stdout.Reset()
	if err := c.run(ctx, []string{"history", "-a", "../bad", "--json"}); err == nil {
		t.Fatal("expected history -a --json with invalid app name to fail")
	}
	assertJSONErrorStdout(t, stdout.String(), "")
}

func TestParseErrorJSONOutput(t *testing.T) {
	ctx := t.Context()
	c, _, _, stdout, _ := newTestCLI(t)

	// Unknown flag with --json emits {"error":"..."} on stdout.
	stdout.Reset()
	if err := c.run(ctx, []string{"status", "--bogus-flag", "--json"}); err == nil {
		t.Fatal("expected parse error for unknown flag")
	}
	assertJSONErrorStdout(t, stdout.String(), "--bogus-flag")

	// Unknown flag with --json=true emits {"error":"..."} on stdout.
	stdout.Reset()
	if err := c.run(ctx, []string{"status", "--bogus-flag", "--json=true"}); err == nil {
		t.Fatal("expected parse error for unknown flag with --json=true")
	}
	assertJSONErrorStdout(t, stdout.String(), "--bogus-flag")

	// Missing required positional argument with --json emits {"error":"..."} on stdout.
	stdout.Reset()
	if err := c.run(ctx, []string{"rm", "--json"}); err == nil {
		t.Fatal("expected parse error for missing required app arg")
	}
	assertJSONErrorStdout(t, stdout.String(), "")

	// --json=false must stay stderr-only (nothing on stdout).
	stdout.Reset()
	if err := c.run(ctx, []string{"status", "--bogus-flag", "--json=false"}); err == nil {
		t.Fatal("expected parse error for unknown flag with --json=false")
	}
	if strings.TrimSpace(stdout.String()) != "" {
		t.Fatalf("expected empty stdout for --json=false parse error, got %q", stdout.String())
	}

	// --json after -- separator must be ignored.
	stdout.Reset()
	if err := c.run(ctx, []string{"status", "--bogus-flag", "--", "--json"}); err == nil {
		t.Fatal("expected parse error when --json follows --")
	}
	if strings.TrimSpace(stdout.String()) != "" {
		t.Fatalf("expected empty stdout when --json appears after --, got %q", stdout.String())
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }
