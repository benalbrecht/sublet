package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/benalbrecht/sublet/internal/manifest"
	"github.com/benalbrecht/sublet/internal/telemetry"
)

func TestManifestCommandRoundTripJSONAndChdir(t *testing.T) {
	c, _, _, stdout, _ := newTestCLI(t)
	ctx := t.Context()

	projDir := t.TempDir()
	subDir := filepath.Join(projDir, "frontend")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	raw := `
app = "frontend"

[env]
APP_ENV = "production"
API_KEY = "${secret:API_KEY}"

[[routes]]
port = 3000
domains = ["fe.example.com"]

[web]
read_only = true
cap_drop = ["cap_net_raw", "all"]
env = { WEB_FLAG = "1" }

[addons.db]
image = "docker.io/library/postgres:16-alpine"
env = { POSTGRES_PASSWORD = "${secret:DB_PASS}" }
`
	if err := os.WriteFile(filepath.Join(subDir, "sublet.toml"), []byte(raw), 0o644); err != nil {
		t.Fatal(err)
	}
	c.getwd = func() (string, error) { return projDir, nil }

	// Default TOML output via -C frontend must be valid round-trip-parseable sublet.toml with defaults filled in.
	stdout.Reset()
	if err := c.run(ctx, []string{"-C", "frontend", "manifest"}); err != nil {
		t.Fatalf("sublet -C frontend manifest: %v", err)
	}
	rendered := stdout.String()
	for _, want := range []string{
		`visibility = "public"`,
		`strategy = "blue-green"`,
		`PORT = "3000"`,
		`API_KEY = "${secret:API_KEY}"`,
		`POSTGRES_PASSWORD = "${secret:DB_PASS}"`,
		`read_only = true`,
		`"ALL"`,
		`"NET_RAW"`,
	} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("resolved manifest missing %q:\n%s", want, rendered)
		}
	}
	reparsed, err := manifest.Parse([]byte(rendered))
	if err != nil {
		t.Fatalf("manifest.Parse failed on sublet manifest output: %v\n%s", err, rendered)
	}
	if reparsed.App != "frontend" || reparsed.Web.Env["PORT"] != "3000" {
		t.Fatalf("unexpected reparsed manifest: %+v", reparsed)
	}

	// JSON output via -C frontend manifest --json.
	stdout.Reset()
	if err := c.run(ctx, []string{"-C", "frontend", "manifest", "--json"}); err != nil {
		t.Fatalf("sublet -C frontend manifest --json: %v", err)
	}
	view := decodeJSONStrict[resolvedManifestView](t, stdout.String())
	if view.App != "frontend" || len(view.Routes) != 1 || view.Routes[0].Visibility != "public" || view.Web.Env["PORT"] != "3000" {
		t.Fatalf("unexpected manifest --json view: %+v", view)
	}
	if view.Web.Entrypoint != nil || strings.Contains(stdout.String(), `"entrypoint"`) {
		t.Fatalf("omitted entrypoint should be absent in JSON:\n%s", stdout.String())
	}
}

func TestManifestCommandPreservesClearedEntrypoint(t *testing.T) {
	c, _, _, stdout, _ := newTestCLI(t)
	ctx := t.Context()

	dir := t.TempDir()
	raw := `
app = "epapp"

[deploy]
release = ["migrate"]
release_entrypoint = ""

[[routes]]
port = 8080
domains = ["ep.example.com"]

[web]
entrypoint = []
command = ["./server"]

[workers.bg]
entrypoint = ""
command = ["./worker"]

[cron.tick]
on_calendar = "daily"
entrypoint = ["/usr/bin/env", "sh"]
command = ["-c", "echo hi"]

[addons.cache]
image = "docker.io/library/redis:7-alpine"
entrypoint = []
command = ["redis-server"]
`
	if err := os.WriteFile(filepath.Join(dir, "sublet.toml"), []byte(raw), 0o644); err != nil {
		t.Fatal(err)
	}
	c.getwd = func() (string, error) { return dir, nil }

	stdout.Reset()
	if err := c.run(ctx, []string{"manifest"}); err != nil {
		t.Fatalf("sublet manifest: %v", err)
	}
	rendered := stdout.String()
	for _, want := range []string{
		`release_entrypoint = []`,
		`entrypoint = []`,
		`entrypoint = ["/usr/bin/env", "sh"]`,
	} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("TOML output missing %q:\n%s", want, rendered)
		}
	}
	reparsed, err := manifest.Parse([]byte(rendered))
	if err != nil {
		t.Fatalf("reparse TOML output: %v\n%s", err, rendered)
	}
	if !reparsed.Deploy.ReleaseEntrypoint.IsCleared() {
		t.Fatalf("expected reparsed deploy.release_entrypoint cleared, got %+v", reparsed.Deploy.ReleaseEntrypoint)
	}
	if !reparsed.Web.Entrypoint.IsCleared() {
		t.Fatalf("expected reparsed web.entrypoint cleared, got %+v", reparsed.Web.Entrypoint)
	}
	if !reparsed.Workers["bg"].Entrypoint.IsCleared() {
		t.Fatalf("expected reparsed workers.bg.entrypoint cleared, got %+v", reparsed.Workers["bg"].Entrypoint)
	}
	if !reparsed.Addons["cache"].Entrypoint.IsCleared() {
		t.Fatalf("expected reparsed addons.cache.entrypoint cleared, got %+v", reparsed.Addons["cache"].Entrypoint)
	}

	stdout.Reset()
	if err := c.run(ctx, []string{"manifest", "--json"}); err != nil {
		t.Fatalf("sublet manifest --json: %v", err)
	}
	jsonOut := stdout.String()
	for _, want := range []string{
		`"release_entrypoint":[]`,
		`"entrypoint":[]`,
		`"entrypoint":["/usr/bin/env","sh"]`,
	} {
		if !strings.Contains(jsonOut, want) {
			t.Fatalf("JSON output missing %q:\n%s", want, jsonOut)
		}
	}
	view := decodeJSONStrict[resolvedManifestView](t, jsonOut)
	if view.Deploy.ReleaseEntrypoint == nil || len(*view.Deploy.ReleaseEntrypoint) != 0 {
		t.Fatalf("expected empty non-nil release_entrypoint in JSON view, got %+v", view.Deploy.ReleaseEntrypoint)
	}
	if view.Web.Entrypoint == nil || len(*view.Web.Entrypoint) != 0 {
		t.Fatalf("expected empty non-nil web.entrypoint in JSON view, got %+v", view.Web.Entrypoint)
	}
}

func TestInitWithImageAndChdir(t *testing.T) {
	c, _, _, stdout, _ := newTestCLI(t)
	ctx := t.Context()

	base := t.TempDir()
	sub := filepath.Join(base, "svc")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	c.getwd = func() (string, error) { return base, nil }

	// Invalid image ref rejected before creating file.
	if err := c.run(ctx, []string{"-C", "svc", "init", "svc", "--image", "oci-archive:/tmp/bad.tar"}); err == nil {
		t.Fatal("expected invalid --image to fail")
	}
	if _, err := os.Stat(filepath.Join(sub, "sublet.toml")); !os.IsNotExist(err) {
		t.Fatalf("sublet.toml should not be created on invalid --image")
	}

	// Valid --image writes [build] image = ... inside -C svc.
	stdout.Reset()
	if err := c.run(ctx, []string{"-C", "svc", "init", "svc", "--image", "ghcr.io/org/svc:v1"}); err != nil {
		t.Fatalf("init --image failed: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(sub, "sublet.toml"))
	if err != nil {
		t.Fatalf("read sublet.toml: %v", err)
	}
	if !strings.Contains(string(data), `image = "ghcr.io/org/svc:v1"`) {
		t.Fatalf("starter manifest missing image:\n%s", data)
	}
}

func TestChdirNoShortFlagCollisionAndStatusScoping(t *testing.T) {
	c, _, _, stdout, _ := newTestCLI(t)
	ctx := t.Context()

	// Verify Kong parser builds cleanly with -C on rootCLI (no short-flag collision across all subcommands).
	var root rootCLI
	if _, err := c.newParser(&root); err != nil {
		t.Fatalf("newParser with -C failed: %v", err)
	}

	// Deploy two apps; verify `status` is host-wide while `-C app1 status` scopes to app1.
	ws := t.TempDir()
	for _, app := range []string{"app1", "app2"} {
		dir := filepath.Join(ws, app)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		mBody := "app = \"" + app + "\"\n[[routes]]\nport = 8080\ndomains = [\"" + app + ".example.com\"]\n[web]\nhealthcheck = \"/healthz\"\n"
		if err := os.WriteFile(filepath.Join(dir, "sublet.toml"), []byte(mBody), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := c.run(ctx, []string{"-C", dir, "deploy", "--image", "localhost/sublet-" + app + ":v1", "--local"}); err != nil {
			t.Fatalf("deploy %s: %v", app, err)
		}
	}

	c.getwd = func() (string, error) { return filepath.Join(ws, "app1"), nil }
	// Plain `sublet status` stays host-wide even inside app1 dir.
	stdout.Reset()
	if err := c.run(ctx, []string{"status"}); err != nil {
		t.Fatalf("host-wide status: %v", err)
	}
	if !strings.Contains(stdout.String(), "app1") || !strings.Contains(stdout.String(), "app2") {
		t.Fatalf("plain status should list both apps:\n%s", stdout.String())
	}

	// Explicit `-C app1 status` scopes to app1 detail view.
	c.getwd = func() (string, error) { return ws, nil }
	stdout.Reset()
	if err := c.run(ctx, []string{"-C", "app1", "status"}); err != nil {
		t.Fatalf("-C app1 status: %v", err)
	}
	if !strings.Contains(stdout.String(), "App:         app1") || strings.Contains(stdout.String(), "app2") {
		t.Fatalf("-C app1 status should show only app1 detail:\n%s", stdout.String())
	}
}

func TestHistoryPurgeDataEpochs(t *testing.T) {
	c, baseDir, _, stdout, _ := newTestCLI(t)
	ctx := t.Context()

	tel, err := telemetry.Open(filepath.Join(baseDir, "telemetry"))
	if err != nil {
		t.Fatal(err)
	}
	defer tel.Close()
	telemetry.SetSkipSyncForTesting(t, true)

	t0 := time.Date(2026, 12, 9, 1, 0, 0, 0, time.UTC)
	for _, ev := range []telemetry.DeployEvent{
		{Timestamp: t0, Event: telemetry.EventDeploy, App: "ep", Result: "ok", Image: "img:old"},
		{Timestamp: t0.Add(time.Minute), Event: telemetry.EventRemove, App: "ep", Result: "ok", PurgeData: true},
		{Timestamp: t0.Add(2 * time.Minute), Event: telemetry.EventDeploy, App: "ep", Result: "ok", Image: "img:new"},
	} {
		if err := tel.RecordDeploy(ev); err != nil {
			t.Fatal(err)
		}
	}

	// Single-app history stops at rm --purge-data and prints footer hint.
	stdout.Reset()
	if err := c.run(ctx, []string{"history", "-a", "ep"}); err != nil {
		t.Fatalf("history -a ep: %v", err)
	}
	out := stdout.String()
	if !strings.Contains(out, "img:new") || strings.Contains(out, "img:old") || !strings.Contains(out, "older event(s) before rm --purge-data hidden") {
		t.Fatalf("unexpected single-app epoch history:\n%s", out)
	}

	// Host-wide `--all` shows both epochs with purge separator.
	stdout.Reset()
	if err := c.run(ctx, []string{"history", "--all"}); err != nil {
		t.Fatalf("history --all: %v", err)
	}
	allOut := stdout.String()
	if !strings.Contains(allOut, "img:new") || !strings.Contains(allOut, "img:old") || !strings.Contains(allOut, "--- purged (rm --purge-data: ep) ---") {
		t.Fatalf("unexpected --all history:\n%s", allOut)
	}
}
