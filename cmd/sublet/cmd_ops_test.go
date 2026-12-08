package main

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/deploy"
	"github.com/benalbrecht/sublet/internal/egress"
	"github.com/benalbrecht/sublet/internal/quadlet"
	"github.com/benalbrecht/sublet/internal/state"
	"github.com/benalbrecht/sublet/internal/telemetry"
)

func TestLocalDeployLifecycleStatusLogsHistory(t *testing.T) {
	c, baseDir, runner, stdout, stderr := newTestCLI(t)
	ctx := context.Background()

	// Make both InspectImageUser and PullImage fail on v1 to verify warning fallback,
	// while v2 succeeds after pulling.
	inspectWarned := false
	runner.Handle = func(cmd backend.Cmd) (backend.Result, bool, error) {
		if cmd.Name == "podman" && len(cmd.Args) >= 2 && cmd.Args[0] == "pull" && !inspectWarned {
			inspectWarned = true
			return backend.Result{}, true, errors.New("registry unreachable")
		}
		if cmd.Name == "podman" && len(cmd.Args) >= 2 && cmd.Args[0] == "image" && cmd.Args[1] == "inspect" {
			if !inspectWarned {
				return backend.Result{}, true, errors.New("image not local yet")
			}
			return backend.Result{Stdout: "1000:1000\n"}, true, nil
		}
		return backend.Result{}, false, nil
	}

	var domainHooks []string
	c.onDomainsChanged = func(_ context.Context, app string, domains []string) {
		domainHooks = append(domainHooks, fmt.Sprintf("%s:%s", app, strings.Join(domains, ",")))
	}

	manifestDir := t.TempDir()
	manifestFile := filepath.Join(manifestDir, "sublet.toml")
	manifestContent := `
app = "demo"
domains = ["demo.example.com"]

[web]
port = 8080

[build]
image = "ghcr.io/org/demo:v1"
`
	if err := os.WriteFile(manifestFile, []byte(manifestContent), 0o644); err != nil {
		t.Fatal(err)
	}

	// Deploy using [build].image without passing --image flag.
	if err := c.run(ctx, []string{"deploy", "-a", "demo", "--dir", baseDir, "--file", manifestFile}); err != nil {
		t.Fatalf("deploy v1: %v", err)
	}
	if !strings.Contains(stdout.String(), "Deployed demo") {
		t.Fatalf("unexpected deploy output: %q", stdout.String())
	}
	if !strings.Contains(stderr.String(), "warning: inspect image user") {
		t.Fatalf("expected inspect warning in stderr, got %q", stderr.String())
	}

	// Second deploy with --image to enable rollback.
	stdout.Reset()
	if err := c.run(ctx, []string{"deploy", "--dir", baseDir, "--file", manifestFile, "--image", "ghcr.io/org/demo:v2", "-a", "demo"}); err != nil {
		t.Fatalf("deploy v2: %v", err)
	}

	// Status shows DESIRED and LIVE columns.
	stdout.Reset()
	if err := c.run(ctx, []string{"status", "--dir", baseDir}); err != nil {
		t.Fatalf("status: %v", err)
	}
	if !strings.Contains(stdout.String(), "DESIRED") || !strings.Contains(stdout.String(), "LIVE") || !strings.Contains(stdout.String(), "running") || !strings.Contains(stdout.String(), "demo") {
		t.Fatalf("unexpected status output:\n%s", stdout.String())
	}

	// Maintenance on / off / invalid.
	if err := c.run(ctx, []string{"maintenance", "--dir", baseDir, "-a", "demo", "maybe"}); err == nil {
		t.Fatal("expected invalid maintenance state error")
	}
	if err := c.run(ctx, []string{"maintenance", "--dir", baseDir, "-a", "demo", "on"}); err != nil {
		t.Fatalf("maintenance on: %v", err)
	}
	if err := c.run(ctx, []string{"maintenance", "--dir", baseDir, "-a", "demo", "off"}); err != nil {
		t.Fatalf("maintenance off: %v", err)
	}

	// Stop -> status shows stopped -> start.
	if err := c.run(ctx, []string{"stop", "--dir", baseDir, "-a", "demo"}); err != nil {
		t.Fatalf("stop: %v", err)
	}
	stdout.Reset()
	if err := c.run(ctx, []string{"status", "--dir", baseDir}); err != nil {
		t.Fatalf("status after stop: %v", err)
	}
	if !strings.Contains(stdout.String(), "stopped") {
		t.Fatalf("expected stopped status, got:\n%s", stdout.String())
	}
	if err := c.run(ctx, []string{"start", "--dir", baseDir, "-a", "demo"}); err != nil {
		t.Fatalf("start: %v", err)
	}

	// Rollback fires domain hook too.
	stdout.Reset()
	if err := c.run(ctx, []string{"rollback", "--dir", baseDir, "-a", "demo"}); err != nil {
		t.Fatalf("rollback: %v", err)
	}
	if !strings.Contains(stdout.String(), "Rolled back demo") {
		t.Fatalf("unexpected rollback output: %q", stdout.String())
	}

	// Logs: empty log file -> no blank line; populated log -> last N lines; negative --lines rejected.
	tel, err := telemetry.Open(filepath.Join(baseDir, "telemetry"))
	if err != nil {
		t.Fatal(err)
	}
	logPath, err := tel.EnsureAppLogFile("demo", "web-blue.log")
	if err != nil {
		t.Fatal(err)
	}
	_ = tel.Close()

	stdout.Reset()
	if err := c.run(ctx, []string{"logs", "--dir", baseDir, "--service", "web-blue", "-a", "demo"}); err != nil {
		t.Fatalf("logs empty: %v", err)
	}
	if stdout.String() != "" {
		t.Fatalf("expected empty output for empty log, got %q", stdout.String())
	}
	if err := os.WriteFile(logPath, []byte("line1\nline2\nline3\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	if err := c.run(ctx, []string{"logs", "--dir", baseDir, "--service", "web-blue", "--lines", "2", "-a", "demo"}); err != nil {
		t.Fatalf("logs 2: %v", err)
	}
	if stdout.String() != "line2\nline3\n" {
		t.Fatalf("expected last 2 lines, got %q", stdout.String())
	}
	if err := c.run(ctx, []string{"logs", "--dir", baseDir, "--lines", "-1", "-a", "demo"}); err == nil {
		t.Fatal("expected error for negative --lines")
	}

	// History JSON & table.
	stdout.Reset()
	if err := c.run(ctx, []string{"history", "--dir", baseDir, "--json", "-a", "demo"}); err != nil {
		t.Fatalf("history json: %v", err)
	}
	var events []telemetry.DeployEvent
	if err := json.Unmarshal(stdout.Bytes(), &events); err != nil || len(events) < 3 {
		t.Fatalf("expected >=3 deploy events in JSON, err=%v len=%d", err, len(events))
	}

	// Exec & Run passthrough + `--` parsing.
	var passedCmds []backend.Cmd
	c.passthrough = func(_ context.Context, cmd backend.Cmd) error {
		passedCmds = append(passedCmds, cmd)
		return nil
	}
	if err := c.run(ctx, []string{"exec", "--dir", baseDir, "-a", "demo", "--"}); err == nil {
		t.Fatal("expected error for exec with empty command after --")
	}
	if err := c.run(ctx, []string{"run", "--dir", baseDir, "-a", "demo", "--"}); err == nil {
		t.Fatal("expected error for run with empty command after --")
	}
	if err := c.run(ctx, []string{"exec", "--dir", baseDir, "--it", "-a", "demo", "web", "--", "sh", "-c", "id"}); err != nil {
		t.Fatalf("exec: %v", err)
	}
	if err := c.run(ctx, []string{"run", "--dir", baseDir, "-a", "demo", "--", "echo", "hi"}); err != nil {
		t.Fatalf("run: %v", err)
	}
	if len(passedCmds) != 2 {
		t.Fatalf("expected 2 passthrough commands, got %d", len(passedCmds))
	}

	// Remove fires domain hook with nil domains.
	stdout.Reset()
	if err := c.run(ctx, []string{"rm", "--dir", baseDir, "--purge-data", "--yes", "demo"}); err != nil {
		t.Fatalf("rm: %v", err)
	}
	if !strings.Contains(stdout.String(), "data purged") {
		t.Fatalf("unexpected rm output: %q", stdout.String())
	}
	// Expect hooks for deploy v1, deploy v2, rollback, and rm.
	if len(domainHooks) != 4 || domainHooks[3] != "demo:" {
		t.Fatalf("unexpected domain hooks: %v", domainHooks)
	}
}

func TestRmPurgeDataConfirmationGuard(t *testing.T) {
	c, baseDir, _, stdout, stderr := newTestCLI(t)
	ctx := t.Context()

	seedApp := func(app string) {
		t.Helper()
		store, err := c.openStore(baseDir)
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()
		if err := store.WithEnsuredApp(app, func(id int) int { return id*65536 + 1 }, func(tx *state.AppTx) error {
			meta := tx.Meta()
			meta.Status = state.StatusStopped
			meta.ActiveSlot = state.SlotBlue
			return tx.SaveMeta(meta)
		}); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Non-interactive --purge-data without --yes must fail closed and preserve app data.
	seedApp("guard-nonint")
	if err := c.run(ctx, []string{"rm", "--dir", baseDir, "--purge-data", "guard-nonint"}); err == nil || !strings.Contains(err.Error(), "--yes") {
		t.Fatalf("expected non-interactive --purge-data to require --yes, got err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(baseDir, "apps", "guard-nonint")); err != nil {
		t.Fatalf("app dir should remain intact after refused purge: %v", err)
	}

	// 2. Interactive TTY with wrong confirmation must abort and preserve app data.
	c.isTTY = func(io.Reader) bool { return true }
	c.stdin = strings.NewReader("wrong-name\n")
	stderr.Reset()
	if err := c.run(ctx, []string{"rm", "--dir", baseDir, "--purge-data", "guard-nonint"}); err == nil || !strings.Contains(err.Error(), "aborted purge") {
		t.Fatalf("expected aborted purge on wrong TTY confirmation, got err=%v", err)
	}
	if !strings.Contains(stderr.String(), `Type "guard-nonint" to confirm:`) {
		t.Fatalf("expected TTY prompt on stderr, got: %q", stderr.String())
	}
	if _, err := os.Stat(filepath.Join(baseDir, "apps", "guard-nonint")); err != nil {
		t.Fatalf("app dir should remain intact after aborted TTY purge: %v", err)
	}

	// 3. Interactive TTY with matching app name purges cleanly.
	c.stdin = strings.NewReader("guard-nonint\n")
	stdout.Reset()
	if err := c.run(ctx, []string{"rm", "--dir", baseDir, "--purge-data", "guard-nonint"}); err != nil {
		t.Fatalf("expected matching TTY confirmation to purge, got: %v", err)
	}
	if !strings.Contains(stdout.String(), "data purged") {
		t.Fatalf("unexpected stdout after TTY purge: %q", stdout.String())
	}
	if _, err := os.Stat(filepath.Join(baseDir, "apps", "guard-nonint")); !os.IsNotExist(err) {
		t.Fatalf("app dir should be deleted after confirmed TTY purge, stat err=%v", err)
	}

	// 4. Non-interactive with -y short flag succeeds.
	c.isTTY = func(io.Reader) bool { return false }
	c.stdin = strings.NewReader("")
	seedApp("guard-shorty")
	stdout.Reset()
	if err := c.run(ctx, []string{"rm", "--dir", baseDir, "--purge-data", "-y", "guard-shorty"}); err != nil {
		t.Fatalf("expected -y to bypass prompt, got: %v", err)
	}
	if _, err := os.Stat(filepath.Join(baseDir, "apps", "guard-shorty")); !os.IsNotExist(err) {
		t.Fatalf("app dir should be deleted after -y purge, stat err=%v", err)
	}
}

func TestLogsFollowUnknownAppFailsFast(t *testing.T) {
	c, baseDir, _, _, _ := newTestCLI(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	start := time.Now()
	err := c.run(ctx, []string{"logs", "--dir", baseDir, "-f", "-a", "missing"})
	if err == nil {
		t.Fatal("expected unknown app follow to fail")
	}
	if time.Since(start) > 500*time.Millisecond {
		t.Fatalf("unknown app follow took %s, want a fast failure: %v", time.Since(start), err)
	}
}

func TestLogsRoleTargetingAndFollow(t *testing.T) {
	c, baseDir, _, stdout, _ := newTestCLI(t)
	ctx := t.Context()

	store, err := c.openStore(baseDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.WithEnsuredApp("demo", func(id int) int { return id*65536 + 1 }, func(tx *state.AppTx) error {
		meta := tx.Meta()
		meta.Status = state.StatusRunning
		meta.ActiveSlot = state.SlotGreen
		return tx.SaveMeta(meta)
	}); err != nil {
		t.Fatal(err)
	}
	_ = store.Close()

	tel, err := telemetry.Open(filepath.Join(baseDir, "telemetry"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tel.Close() })

	files := map[string]string{
		"web-green.log":   "web-line\n",
		"worker-bg.log":   "worker-line\n",
		"cron-tick.log":   "cron-line\n",
		"addon-cache.log": "addon-line\n",
	}
	var workerPath string
	for name, body := range files {
		p, err := tel.EnsureAppLogFile("demo", name)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o640); err != nil {
			t.Fatal(err)
		}
		if name == "worker-bg.log" {
			workerPath = p
		}
	}

	for _, tc := range []struct {
		service string
		want    string
	}{
		{"web", "web-line"},
		{"worker:bg", "worker-line"},
		{"cron:tick", "cron-line"},
		{"addon:cache", "addon-line"},
	} {
		stdout.Reset()
		if err := c.run(ctx, []string{"logs", "--dir", baseDir, "--service", tc.service, "-a", "demo"}); err != nil {
			t.Fatalf("logs --service %s: %v", tc.service, err)
		}
		if strings.TrimSpace(stdout.String()) != tc.want {
			t.Fatalf("logs --service %s = %q, want %q", tc.service, stdout.String(), tc.want)
		}
	}

	if err := c.run(ctx, []string{"logs", "--dir", baseDir, "--service", "bogus:x", "-a", "demo"}); err == nil {
		t.Fatal("expected unsupported role to fail")
	}

	// Verify -f streams appended lines until context cancellation.
	var followBuf syncBuffer
	c.stdout = &followBuf
	fCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	errCh := make(chan error, 1)
	go func() {
		errCh <- c.run(fCtx, []string{"logs", "--dir", baseDir, "--service", "worker:bg", "-f", "-a", "demo"})
	}()

	waitFor := func(substr string) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if strings.Contains(followBuf.String(), substr) {
				return
			}
			time.Sleep(15 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %q in follow output:\n%s", substr, followBuf.String())
	}

	waitFor("worker-line\n")
	f, err := os.OpenFile(workerPath, os.O_WRONLY|os.O_APPEND, 0o640)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString("live-event\n")
	_ = f.Close()
	waitFor("live-event\n")

	cancel()
	if err := <-errCh; err != nil {
		t.Fatalf("logs -f returned error: %v", err)
	}
}

func TestStatusPerRoleHealthAndDrift(t *testing.T) {
	c, baseDir, runner, stdout, _ := newTestCLI(t)
	ctx := t.Context()

	store, err := c.openStore(baseDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.WithEnsuredApp("demo", func(id int) int { return id*65536 + 1 }, func(tx *state.AppTx) error {
		meta := tx.Meta()
		meta.Status = state.StatusRunning
		meta.ActiveSlot = state.SlotBlue
		meta.ActiveImage = "localhost/sublet-demo:v1"
		return tx.SaveMeta(meta)
	}); err != nil {
		t.Fatal(err)
	}
	_ = store.Close()

	b, err := c.backendFactory()
	if err != nil {
		t.Fatal(err)
	}
	if err := quadlet.WriteTargetUnits(b.Systemd(), "demo", map[string]string{
		"app_demo_web-blue.container":    "[Container]\nImage=localhost/sublet-demo:v1\n",
		"app_demo_addon-cache.container": "[Container]\nImage=redis:7\n",
		"app_demo_worker-bg.container":   "[Container]\nImage=localhost/sublet-demo:v1\n",
	}); err != nil {
		t.Fatal(err)
	}

	// Worker drifted (failed), addon healthy, web healthy.
	systemctlOut := strings.Join([]string{
		"Id=app_demo_web-blue.service\nLoadState=loaded\nActiveState=active\nSubState=running\n",
		"Id=app_demo_web-green.service\nLoadState=not-found\nActiveState=inactive\nSubState=dead\n",
		"Id=app_demo_addon-cache.service\nLoadState=loaded\nActiveState=active\nSubState=running\n",
		"Id=app_demo_worker-bg.service\nLoadState=loaded\nActiveState=failed\nSubState=failed\n",
	}, "\n")
	runner.Handle = func(cmd backend.Cmd) (backend.Result, bool, error) {
		if cmd.Name == "systemctl" && slices.Contains(cmd.Args, "show") {
			return backend.Result{Stdout: systemctlOut}, true, nil
		}
		return backend.Result{}, false, nil
	}

	stdout.Reset()
	if err := c.run(ctx, []string{"status", "--dir", baseDir}); err != nil {
		t.Fatalf("status with drifted worker: %v", err)
	}
	out := stdout.String()
	if !strings.Contains(out, "ROLES") {
		t.Fatalf("expected ROLES column header in status output:\n%s", out)
	}
	if !strings.Contains(out, "addon:cache=ok,worker:bg=failed !") {
		t.Fatalf("expected per-role drift in ROLES column:\n%s", out)
	}

	// All roles healthy: no `!` marker anywhere.
	systemctlOut = strings.Join([]string{
		"Id=app_demo_web-blue.service\nLoadState=loaded\nActiveState=active\nSubState=running\n",
		"Id=app_demo_web-green.service\nLoadState=not-found\nActiveState=inactive\nSubState=dead\n",
		"Id=app_demo_addon-cache.service\nLoadState=loaded\nActiveState=active\nSubState=running\n",
		"Id=app_demo_worker-bg.service\nLoadState=loaded\nActiveState=active\nSubState=running\n",
	}, "\n")

	stdout.Reset()
	if err := c.run(ctx, []string{"status", "--dir", baseDir}); err != nil {
		t.Fatalf("status healthy: %v", err)
	}
	out = stdout.String()
	if !strings.Contains(out, "addon:cache=ok,worker:bg=ok") || strings.Contains(out, " !") {
		t.Fatalf("expected clean healthy ROLES column without drift marker:\n%s", out)
	}
}

func TestReleasesTableAndJSON(t *testing.T) {
	c, baseDir, _, stdout, _ := newTestCLI(t)
	ctx := t.Context()

	store, err := c.openStore(baseDir)
	if err != nil {
		t.Fatal(err)
	}
	manifestRaw := []byte("app = \"demo\"\ndomains = [\"demo.example.com\"]\n[web]\nport = 8080\n")
	if err := store.WithEnsuredApp("demo", func(id int) int { return id*65536 + 1 }, func(tx *state.AppTx) error {
		meta := tx.Meta()
		meta.Status = state.StatusRunning
		meta.ActiveSlot = state.SlotBlue

		r1, err := tx.StageRelease(state.ReleaseSnapshot{
			Image:           "localhost/sublet-demo:v1",
			CreatedAt:       time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC),
			DeployedSecrets: map[string]string{"DB_URL": "sublet_demo_DB_URL_v1"},
		}, manifestRaw)
		if err != nil {
			return err
		}
		meta.RecordRelease(r1.ID, 5)

		r2, err := tx.StageRelease(state.ReleaseSnapshot{
			Image:           "localhost/sublet-demo:v2",
			GitSHA:          "abc1234",
			CreatedAt:       time.Date(2026, 12, 3, 11, 0, 0, 0, time.UTC),
			DeployedSecrets: map[string]string{"API_KEY": "sublet_demo_API_KEY_v2", "DB_URL": "sublet_demo_DB_URL_v1"},
		}, manifestRaw)
		if err != nil {
			return err
		}
		meta.RecordRelease(r2.ID, 5)
		return tx.SaveMeta(meta)
	}); err != nil {
		t.Fatal(err)
	}
	_ = store.Close()

	// Table output: newest-first, active marker on 000002, sorted secret keys, no secret version names/values.
	stdout.Reset()
	if err := c.run(ctx, []string{"releases", "--dir", baseDir, "-a", "demo"}); err != nil {
		t.Fatalf("releases table: %v", err)
	}
	table := stdout.String()
	idx2 := strings.Index(table, "000002")
	idx1 := strings.Index(table, "000001")
	if idx2 < 0 || idx1 < 0 || idx2 > idx1 {
		t.Fatalf("expected newest-first order (000002 before 000001):\n%s", table)
	}
	if !strings.Contains(table, "API_KEY,DB_URL") || strings.Contains(table, "sublet_demo_API_KEY_v2") {
		t.Fatalf("expected secret keys without internal secret ref/value:\n%s", table)
	}

	// JSON output.
	stdout.Reset()
	if err := c.run(ctx, []string{"releases", "--dir", baseDir, "--json", "-a", "demo"}); err != nil {
		t.Fatalf("releases --json: %v", err)
	}
	var entries []deploy.ReleaseSummary
	if err := json.Unmarshal(stdout.Bytes(), &entries); err != nil {
		t.Fatalf("unmarshal releases json: %v\n%s", err, stdout.String())
	}
	if len(entries) != 2 || entries[0].ID != "000002" || !entries[0].Active || entries[1].ID != "000001" || entries[1].Active {
		t.Fatalf("unexpected releases json entries: %+v", entries)
	}
	if !slices.Equal(entries[0].SecretKeys, []string{"API_KEY", "DB_URL"}) {
		t.Fatalf("entries[0].SecretKeys = %v, want [API_KEY DB_URL]", entries[0].SecretKeys)
	}
}

func TestLifecycleJSONDispositions(t *testing.T) {
	// Unit-test all classification branches directly.
	if got := classifyLifecycleResult("demo", "stop", nil); !got.MetaSaved || got.PurgingRejected || got.DurabilityUncertain || got.PostCommitWarning {
		t.Fatalf("nil err: got %+v", got)
	}
	if got := classifyLifecycleResult("demo", "stop", &deploy.PostCommitWarningError{
		Op: "stop", Stage: "teardown", Result: &deploy.Result{App: "demo"}, Err: errors.New("boom"),
	}); !got.MetaSaved || !got.PostCommitWarning || got.DurabilityUncertain || got.PurgingRejected {
		t.Fatalf("post-commit warning: got %+v", got)
	}
	if got := classifyLifecycleResult("demo", "maintenance_on", &deploy.PostCommitWarningError{
		Op: "maintenance", Stage: "state", Result: &deploy.Result{App: "demo", MetaDurabilityUncertain: true}, Err: errors.New("dirsync"),
	}); !got.MetaSaved || !got.PostCommitWarning || !got.DurabilityUncertain || got.PurgingRejected {
		t.Fatalf("durability uncertain warning: got %+v", got)
	}
	if got := classifyLifecycleResult("demo", "start", fmt.Errorf("wrapped: %w", state.ErrAppPurging)); got.MetaSaved || !got.PurgingRejected || got.DurabilityUncertain || got.PostCommitWarning {
		t.Fatalf("purging rejected: got %+v", got)
	}
	if got := classifyLifecycleResult("demo", "start", errors.New("invalid transition")); got.MetaSaved || got.PurgingRejected || got.DurabilityUncertain || got.PostCommitWarning {
		t.Fatalf("generic rejection: got %+v", got)
	}

	// End-to-end CLI JSON invocations through deploy.Engine.
	c, baseDir, _, stdout, _ := newTestCLI(t)
	ctx := t.Context()

	manifestRaw := "app = \"demo\"\ndomains = [\"demo.example.com\"]\n[web]\nport = 8080\n"
	c.stdin = strings.NewReader(manifestRaw)
	if err := c.run(ctx, []string{"_server", "deploy", "--dir", baseDir, "--app", "demo", "--local", "--image", "localhost/demo:v1"}); err != nil {
		t.Fatalf("initial deploy: %v", err)
	}

	decode := func(t *testing.T) lifecycleResult {
		t.Helper()
		var res lifecycleResult
		if err := json.Unmarshal(stdout.Bytes(), &res); err != nil {
			t.Fatalf("unmarshal lifecycle json: %v (raw=%q)", err, stdout.String())
		}
		return res
	}

	// maintenance on --json
	stdout.Reset()
	if err := c.run(ctx, []string{"maintenance", "--dir", baseDir, "--json", "-a", "demo", "on"}); err != nil {
		t.Fatalf("maintenance on: %v", err)
	}
	if got := decode(t); got != (lifecycleResult{App: "demo", Op: "maintenance_on", MetaSaved: true}) {
		t.Fatalf("maintenance on json = %+v", got)
	}

	// maintenance off --json
	stdout.Reset()
	if err := c.run(ctx, []string{"maintenance", "--dir", baseDir, "--json", "-a", "demo", "off"}); err != nil {
		t.Fatalf("maintenance off: %v", err)
	}
	if got := decode(t); got != (lifecycleResult{App: "demo", Op: "maintenance_off", MetaSaved: true}) {
		t.Fatalf("maintenance off json = %+v", got)
	}

	// stop --json
	stdout.Reset()
	if err := c.run(ctx, []string{"stop", "--dir", baseDir, "--json", "-a", "demo"}); err != nil {
		t.Fatalf("stop: %v", err)
	}
	if got := decode(t); got != (lifecycleResult{App: "demo", Op: "stop", MetaSaved: true}) {
		t.Fatalf("stop json = %+v", got)
	}

	// maintenance on --json while stopped -> non-zero error + JSON with meta_saved=false and error populated
	stdout.Reset()
	if err := c.run(ctx, []string{"maintenance", "--dir", baseDir, "--json", "-a", "demo", "on"}); err == nil {
		t.Fatal("expected error enabling maintenance on stopped app")
	}
	got := decode(t)
	if got.App != "demo" || got.Op != "maintenance_on" || got.MetaSaved || got.PurgingRejected || got.Error == "" {
		t.Fatalf("maintenance on while stopped json = %+v", got)
	}

	// start --json
	stdout.Reset()
	if err := c.run(ctx, []string{"start", "--dir", baseDir, "--json", "-a", "demo"}); err != nil {
		t.Fatalf("start: %v", err)
	}
	if got := decode(t); got != (lifecycleResult{App: "demo", Op: "start", MetaSaved: true}) {
		t.Fatalf("start json = %+v", got)
	}

	// Mark app purging, then verify purging_rejected=true on maintenance --json.
	store, err := c.openStore(baseDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.WithExistingApp("demo", func(tx *state.AppTx) error {
		meta := tx.Meta()
		if err := meta.Apply(state.EventPurgeBegin); err != nil {
			return err
		}
		return tx.SaveMeta(meta)
	}); err != nil {
		t.Fatal(err)
	}
	_ = store.Close()

	stdout.Reset()
	if err := c.run(ctx, []string{"maintenance", "--dir", baseDir, "--json", "-a", "demo", "on"}); !errors.Is(err, state.ErrAppPurging) {
		t.Fatalf("expected ErrAppPurging, got %v", err)
	}
	got = decode(t)
	if got.App != "demo" || got.Op != "maintenance_on" || !got.PurgingRejected || got.MetaSaved || got.Error == "" {
		t.Fatalf("purging maintenance json = %+v", got)
	}
}

func TestEgressApplyLsStatusAndRedeployCLI(t *testing.T) {
	ctx := t.Context()
	c, baseDir, _, stdout, _ := newTestCLI(t)

	cfgPath := filepath.Join(t.TempDir(), "egress.toml")
	sockDir := filepath.Join(t.TempDir(), "egress-sock")
	c.egressConfigPath = cfgPath
	c.egressSocketDir = sockDir

	writeCfg := func(content string) {
		t.Helper()
		if err := os.WriteFile(cfgPath, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := egress.ParseConfig([]byte(content))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(sockDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(sockDir, egress.PolicyDigestFileName), []byte(cfg.PolicyDigest()+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		for _, svc := range cfg.ResolvedServices() {
			p := filepath.Join(sockDir, svc.SocketRelPath())
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, nil, 0o666); err != nil {
				t.Fatal(err)
			}
		}
	}

	egV1 := `
[services.pg]
target     = "192.168.10.20:5432"
alias      = "pg"
port       = 5432
allow_apps = ["demo"]
`
	writeCfg(egV1)

	manifestRaw := "app = \"demo\"\ndomains = [\"demo.example.com\"]\n[web]\nport = 3000\nhealthcheck = \"/healthz\"\n"
	c.stdin = strings.NewReader(manifestRaw)
	if err := c.run(ctx, []string{"_server", "deploy", "--dir", baseDir, "--app", "demo", "--image", "localhost/sublet-demo:v1", "--local"}); err != nil {
		t.Fatalf("deploy: %v", err)
	}

	// egress ls shows APPLIED = yes.
	stdout.Reset()
	if err := c.run(ctx, []string{"egress", "ls", "--dir", baseDir, "--config", cfgPath}); err != nil {
		t.Fatalf("egress ls: %v", err)
	}
	if !strings.Contains(stdout.String(), "APPLIED") || !strings.Contains(stdout.String(), "yes") {
		t.Fatalf("expected APPLIED=yes in egress ls output:\n%s", stdout.String())
	}

	// Add second service -> status and egress ls both report stale.
	egV2 := egV1 + `
[services.redis]
target     = "192.168.10.21:6379"
alias      = "redis"
port       = 6379
allow_apps = ["demo"]
`
	writeCfg(egV2)

	stdout.Reset()
	if err := c.run(ctx, []string{"egress", "ls", "--dir", baseDir, "--config", cfgPath}); err != nil {
		t.Fatalf("egress ls stale: %v", err)
	}
	if !strings.Contains(stdout.String(), "stale") {
		t.Fatalf("expected stale in egress ls output:\n%s", stdout.String())
	}

	stdout.Reset()
	if err := c.run(ctx, []string{"status", "--dir", baseDir}); err != nil {
		t.Fatalf("status stale: %v", err)
	}
	if !strings.Contains(stdout.String(), "(stale)") {
		t.Fatalf("expected (stale) in status output:\n%s", stdout.String())
	}

	// egress apply --all --dry-run --json
	stdout.Reset()
	if err := c.run(ctx, []string{"egress", "apply", "--dir", baseDir, "--config", cfgPath, "--all", "--dry-run", "--json"}); err != nil {
		t.Fatalf("egress apply dry-run: %v", err)
	}
	var dryResults []deploy.EgressApplyResult
	if err := json.Unmarshal(stdout.Bytes(), &dryResults); err != nil {
		t.Fatalf("unmarshal dry-run json: %v (%s)", err, stdout.String())
	}
	if len(dryResults) != 1 || dryResults[0].Classification != deploy.EgressApplySidecarOnly || dryResults[0].Applied {
		t.Fatalf("unexpected dry-run results: %+v", dryResults)
	}

	// egress apply -a demo
	stdout.Reset()
	if err := c.run(ctx, []string{"egress", "apply", "--dir", baseDir, "--config", cfgPath, "-a", "demo"}); err != nil {
		t.Fatalf("egress apply: %v", err)
	}
	if !strings.Contains(stdout.String(), "applied egress sidecar") {
		t.Fatalf("unexpected apply output:\n%s", stdout.String())
	}

	// redeploy --json
	stdout.Reset()
	if err := c.run(ctx, []string{"redeploy", "--dir", baseDir, "--json", "-a", "demo"}); err != nil {
		t.Fatalf("redeploy: %v", err)
	}
	var redeployRes deploy.Result
	if err := json.Unmarshal(stdout.Bytes(), &redeployRes); err != nil {
		t.Fatalf("unmarshal redeploy json: %v (%s)", err, stdout.String())
	}
	if redeployRes.App != "demo" || redeployRes.Event.Event != telemetry.EventRedeploy {
		t.Fatalf("unexpected redeploy result: %+v", redeployRes)
	}

	// Missing app prints "missing: error (...)" rather than an empty classification token.
	stdout.Reset()
	if err := c.run(ctx, []string{"egress", "apply", "--dir", baseDir, "--config", cfgPath, "-a", "missing"}); err == nil {
		t.Fatal("expected error applying egress to missing app")
	}
	if !strings.Contains(stdout.String(), "missing: error (") {
		t.Fatalf("expected 'missing: error (' in output, got:\n%s", stdout.String())
	}

	// Plain rm -> redeploy --json still emits a populated deploy.Result alongside the undeployed error.
	if err := c.run(ctx, []string{"rm", "--dir", baseDir, "demo"}); err != nil {
		t.Fatalf("plain rm: %v", err)
	}
	stdout.Reset()
	if err := c.run(ctx, []string{"redeploy", "--dir", baseDir, "--json", "-a", "demo"}); err == nil || !strings.Contains(err.Error(), "app is undeployed") {
		t.Fatalf("expected undeployed error on redeploy after plain rm, got %v", err)
	}
	var rejRes deploy.Result
	if err := json.Unmarshal(stdout.Bytes(), &rejRes); err != nil {
		t.Fatalf("unmarshal rejected redeploy json: %v (%s)", err, stdout.String())
	}
	if rejRes.App != "demo" || rejRes.MetaEffect != deploy.MetaEffectNotAttempted {
		t.Fatalf("unexpected rejected redeploy result: %+v", rejRes)
	}
}
