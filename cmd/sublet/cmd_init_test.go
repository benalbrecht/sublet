package main

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/manifest"
	"github.com/benalbrecht/sublet/internal/telemetry"
)

func TestInitCommand(t *testing.T) {
	ctx := t.Context()

	t.Run("default name from cwd basename and passes manifest.Parse", func(t *testing.T) {
		c, _, _, stdout, _ := newTestCLI(t)
		dir := filepath.Join(t.TempDir(), "My_Cool.App")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		c.getwd = func() (string, error) { return dir, nil }

		if err := c.run(ctx, []string{"init"}); err != nil {
			t.Fatalf("init: %v", err)
		}
		if !strings.Contains(stdout.String(), "Created sublet.toml for my-cool-app") {
			t.Fatalf("unexpected init stdout: %q", stdout.String())
		}
		raw, err := os.ReadFile(filepath.Join(dir, "sublet.toml"))
		if err != nil {
			t.Fatal(err)
		}
		m, err := manifest.Parse(raw)
		if err != nil {
			t.Fatalf("generated sublet.toml failed manifest.Parse: %v\n%s", err, raw)
		}
		if m.App != "my-cool-app" {
			t.Fatalf("parsed app = %q, want my-cool-app", m.App)
		}
	})

	t.Run("explicit app name, trailing dash domain safety, and overwrite guard", func(t *testing.T) {
		c, _, _, stdout, _ := newTestCLI(t)
		dir := t.TempDir()
		c.getwd = func() (string, error) { return dir, nil }

		if err := c.run(ctx, []string{"init", "Invalid_Name"}); err == nil {
			t.Fatal("expected invalid explicit app name to fail")
		}

		if err := c.run(ctx, []string{"init", "api-"}); err != nil {
			t.Fatalf("init explicit app: %v", err)
		}
		raw, err := os.ReadFile(filepath.Join(dir, "sublet.toml"))
		if err != nil {
			t.Fatal(err)
		}
		m, err := manifest.Parse(raw)
		if err != nil {
			t.Fatalf("generated sublet.toml for trailing-dash app failed manifest.Parse: %v\n%s", err, raw)
		}
		if m.App != "api-" {
			t.Fatalf("parsed app = %q, want api-", m.App)
		}

		// Refuses overwrite without --force.
		if err := c.run(ctx, []string{"init", "other"}); err == nil || !strings.Contains(err.Error(), "--force") {
			t.Fatalf("expected overwrite refusal mentioning --force, got %v", err)
		}

		// Overwrites cleanly with --force.
		stdout.Reset()
		if err := c.run(ctx, []string{"init", "--force", "other"}); err != nil {
			t.Fatalf("init --force: %v", err)
		}
		raw, err = os.ReadFile(filepath.Join(dir, "sublet.toml"))
		if err != nil {
			t.Fatal(err)
		}
		m, err = manifest.Parse(raw)
		if err != nil {
			t.Fatalf("overwritten sublet.toml failed manifest.Parse: %v", err)
		}
		if m.App != "other" {
			t.Fatalf("overwritten app = %q, want other", m.App)
		}
	})
}

func TestAppInferenceMatrixAndHalfEditedManifest(t *testing.T) {
	ctx := t.Context()
	c, baseDir, _, stdout, _ := newTestCLI(t)

	// Deploy two apps (alpha and beta) so we can test inference, host-wide status/history, and filtering.
	seedDeployedApp := func(app string) string {
		t.Helper()
		dir := t.TempDir()
		manifestRaw := "app = \"" + app + "\"\ndomains = [\"" + app + ".example.com\"]\n[web]\nport = 8080\n[build]\nimage = \"ghcr.io/org/" + app + ":v1\"\n"
		if err := os.WriteFile(filepath.Join(dir, "sublet.toml"), []byte(manifestRaw), 0o644); err != nil {
			t.Fatal(err)
		}
		c.getwd = func() (string, error) { return dir, nil }
		if err := c.run(ctx, []string{"deploy", "--dir", baseDir}); err != nil {
			t.Fatalf("seed deploy %s v1: %v", app, err)
		}
		if err := c.run(ctx, []string{"deploy", "--dir", baseDir, "--image", "ghcr.io/org/" + app + ":v2"}); err != nil {
			t.Fatalf("seed deploy %s v2: %v", app, err)
		}
		return dir
	}

	alphaDir := seedDeployedApp("alpha")
	_ = seedDeployedApp("beta")

	// Seed a log file for alpha.
	tel, err := telemetry.Open(filepath.Join(baseDir, "telemetry"))
	if err != nil {
		t.Fatal(err)
	}
	logPath, err := tel.EnsureAppLogFile("alpha", "web-green.log")
	if err != nil {
		t.Fatal(err)
	}
	_ = tel.Close()
	if err := os.WriteFile(logPath, []byte("alpha-log\n"), 0o640); err != nil {
		t.Fatal(err)
	}

	// Capture exec/run passthrough commands.
	var passed []backend.Cmd
	c.passthrough = func(_ context.Context, cmd backend.Cmd) error {
		passed = append(passed, cmd)
		return nil
	}

	// 1. Inside alphaDir, every app-scoped command infers "alpha" from ./sublet.toml.
	c.getwd = func() (string, error) { return alphaDir, nil }
	inferredCases := []struct {
		name  string
		args  []string
		stdin string
	}{
		{"secret set", []string{"secret", "set", "--dir", baseDir, "K1=v1"}, ""},
		{"secret import", []string{"secret", "import", "--dir", baseDir}, "K2=v2\n"},
		{"secret ls", []string{"secret", "ls", "--dir", baseDir}, ""},
		{"secret unset", []string{"secret", "unset", "--dir", baseDir, "K1"}, ""},
		{"logs", []string{"logs", "--dir", baseDir}, ""},
		{"releases", []string{"releases", "--dir", baseDir}, ""},
		{"diagnose", []string{"diagnose", "--dir", baseDir, "--json"}, ""},
		{"maintenance on", []string{"maintenance", "--dir", baseDir, "on"}, ""},
		{"maintenance off", []string{"maintenance", "--dir", baseDir, "off"}, ""},
		{"stop", []string{"stop", "--dir", baseDir}, ""},
		{"start", []string{"start", "--dir", baseDir}, ""},
		{"redeploy", []string{"redeploy", "--dir", baseDir}, ""},
		{"rollback", []string{"rollback", "--dir", baseDir}, ""},
		{"egress apply", []string{"egress", "apply", "--dir", baseDir, "--dry-run"}, ""},
		{"exec", []string{"exec", "--dir", baseDir, "--", "id"}, ""},
		{"run", []string{"run", "--dir", baseDir, "--", "env"}, ""},
	}
	for _, tc := range inferredCases {
		stdout.Reset()
		c.stdin = strings.NewReader(tc.stdin)
		err := c.run(ctx, tc.args)
		if tc.name == "diagnose" {
			// diagnose checks loopback/systemd against fake backend and may return unhealthy hop error,
			// but must still resolve alpha and emit the report for alpha.
			if !strings.Contains(stdout.String(), `"app":"alpha"`) {
				t.Fatalf("diagnose inferred stdout missing alpha: err=%v out=%q", err, stdout.String())
			}
			continue
		}
		if err != nil {
			t.Fatalf("inferred %s failed: %v", tc.name, err)
		}
	}
	if len(passed) != 2 {
		t.Fatalf("expected 2 passthrough commands from inferred exec+run, got %d", len(passed))
	}

	// 2. Half-edited / otherwise-invalid sublet.toml (missing domains, missing web.port, unknown field)
	//    still resolves `app` leniently for operational commands like logs, releases, and rollback.
	halfEditedDir := t.TempDir()
	halfEditedTOML := "app = \"alpha\"\nunknown_wip_key = true\n[web]\n# port not set yet\n"
	if err := os.WriteFile(filepath.Join(halfEditedDir, "sublet.toml"), []byte(halfEditedTOML), 0o644); err != nil {
		t.Fatal(err)
	}
	c.getwd = func() (string, error) { return halfEditedDir, nil }
	for _, argv := range [][]string{
		{"logs", "--dir", baseDir},
		{"releases", "--dir", baseDir},
		{"rollback", "--dir", baseDir},
	} {
		if err := c.run(ctx, argv); err != nil {
			t.Fatalf("%v should succeed with half-edited sublet.toml, got: %v", argv, err)
		}
	}

	// 3. Invalid `app` in sublet.toml is rejected by validate.AppName.
	badAppDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(badAppDir, "sublet.toml"), []byte("app = \"../evil\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	c.getwd = func() (string, error) { return badAppDir, nil }
	if err := c.run(ctx, []string{"logs", "--dir", baseDir}); err == nil || !strings.Contains(err.Error(), "invalid app name") {
		t.Fatalf("expected invalid app name error from bad sublet.toml, got %v", err)
	}

	// 4. Empty directory with no sublet.toml fails with actionable hint when -a is omitted.
	emptyDir := t.TempDir()
	c.getwd = func() (string, error) { return emptyDir, nil }
	for _, argv := range [][]string{
		{"logs", "--dir", baseDir},
		{"releases", "--dir", baseDir},
		{"rollback", "--dir", baseDir},
		{"redeploy", "--dir", baseDir},
		{"stop", "--dir", baseDir},
		{"start", "--dir", baseDir},
		{"maintenance", "--dir", baseDir, "on"},
		{"diagnose", "--dir", baseDir},
		{"secret", "ls", "--dir", baseDir},
		{"secret", "set", "--dir", baseDir, "K=V"},
		{"secret", "unset", "--dir", baseDir, "K"},
		{"secret", "import", "--dir", baseDir},
		{"egress", "apply", "--dir", baseDir},
		{"exec", "--dir", baseDir, "--", "id"},
		{"run", "--dir", baseDir, "--", "env"},
	} {
		c.stdin = strings.NewReader("K=V\n")
		if err := c.run(ctx, argv); err == nil || !strings.Contains(err.Error(), "no app specified") {
			t.Fatalf("%v in empty dir: want 'no app specified', got %v", argv, err)
		}
	}

	// 5. Repeatable `egress apply -a alpha -a beta` works; `--all` + `-a` rejected; `--all` ignores sublet.toml.
	c.getwd = func() (string, error) { return badAppDir, nil }
	stdout.Reset()
	if err := c.run(ctx, []string{"egress", "apply", "--dir", baseDir, "--all", "--dry-run"}); err != nil {
		t.Fatalf("egress apply --all should ignore bad sublet.toml, got: %v", err)
	}
	if !strings.Contains(stdout.String(), "alpha:") || !strings.Contains(stdout.String(), "beta:") {
		t.Fatalf("egress apply --all expected both alpha and beta:\n%s", stdout.String())
	}
	if err := c.run(ctx, []string{"egress", "apply", "--dir", baseDir, "--all", "-a", "alpha"}); err == nil {
		t.Fatal("expected egress apply --all -a alpha to fail")
	}
	stdout.Reset()
	if err := c.run(ctx, []string{"egress", "apply", "--dir", baseDir, "--dry-run", "-a", "alpha", "-a", "beta"}); err != nil {
		t.Fatalf("repeatable egress apply -a alpha -a beta failed: %v", err)
	}
	if !strings.Contains(stdout.String(), "alpha:") || !strings.Contains(stdout.String(), "beta:") {
		t.Fatalf("repeatable egress apply missing apps:\n%s", stdout.String())
	}

	// 6. Destructive guard: `rm` never infers from ./sublet.toml.
	c.getwd = func() (string, error) { return alphaDir, nil }
	if err := c.run(ctx, []string{"rm", "--dir", baseDir}); err == nil {
		t.Fatal("expected `rm` without positional <app> to fail even inside app repo")
	}

	// 7. Host-wide commands (`status` and `history`) stay host-wide even inside alphaDir; `-a` filters.
	stdout.Reset()
	if err := c.run(ctx, []string{"status", "--dir", baseDir}); err != nil {
		t.Fatalf("host-wide status: %v", err)
	}
	if !strings.Contains(stdout.String(), "alpha") || !strings.Contains(stdout.String(), "beta") {
		t.Fatalf("status without -a should list both alpha and beta:\n%s", stdout.String())
	}
	stdout.Reset()
	if err := c.run(ctx, []string{"status", "--dir", baseDir, "-a", "alpha"}); err != nil {
		t.Fatalf("status -a alpha: %v", err)
	}
	if !strings.Contains(stdout.String(), "alpha") || strings.Contains(stdout.String(), "beta") {
		t.Fatalf("status -a alpha should filter strictly to alpha:\n%s", stdout.String())
	}
	if err := c.run(ctx, []string{"status", "--dir", baseDir, "-a", "nonexistent"}); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("expected clean not-found error for unknown app in status -a, got %v", err)
	}

	stdout.Reset()
	if err := c.run(ctx, []string{"history", "--dir", baseDir}); err != nil {
		t.Fatalf("inferred history: %v", err)
	}
	if !strings.Contains(stdout.String(), "alpha") || strings.Contains(stdout.String(), "beta") {
		t.Fatalf("history inside alpha repo should infer alpha:\n%s", stdout.String())
	}
	stdout.Reset()
	if err := c.run(ctx, []string{"history", "--dir", baseDir, "--all"}); err != nil {
		t.Fatalf("host-wide history --all: %v", err)
	}
	if !strings.Contains(stdout.String(), "alpha") || !strings.Contains(stdout.String(), "beta") {
		t.Fatalf("history --all should include both alpha and beta:\n%s", stdout.String())
	}
	if err := c.run(ctx, []string{"history", "--dir", baseDir, "-a", "beta", "--all"}); err == nil {
		t.Fatal("expected error when combining -a and --all on history")
	}
	stdout.Reset()
	if err := c.run(ctx, []string{"history", "--dir", baseDir, "-a", "beta"}); err != nil {
		t.Fatalf("history -a beta: %v", err)
	}
	if !strings.Contains(stdout.String(), "beta") || strings.Contains(stdout.String(), "alpha") {
		t.Fatalf("history -a beta should filter strictly to beta:\n%s", stdout.String())
	}
}

func TestExecAndRunStrictDoubleDashGrammar(t *testing.T) {
	ctx := t.Context()
	c, baseDir, _, _, _ := newTestCLI(t)

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "sublet.toml"), []byte("app = \"demo\"\ndomains = [\"demo.example.com\"]\n[web]\nport = 8080\n[build]\nimage = \"ghcr.io/org/demo:v1\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	c.getwd = func() (string, error) { return dir, nil }
	if err := c.run(ctx, []string{"deploy", "--dir", baseDir}); err != nil {
		t.Fatalf("deploy: %v", err)
	}

	var got []backend.Cmd
	c.passthrough = func(_ context.Context, cmd backend.Cmd) error {
		got = append(got, cmd)
		return nil
	}

	// Reject missing `--` separator for both exec and run.
	for _, bad := range [][]string{
		{"exec", "--dir", baseDir, "-a", "demo", "ls", "-la"},
		{"exec", "--dir", baseDir, "-a", "demo", "web", "ls"},
		{"exec", "--dir", baseDir, "-a", "demo"},
		{"exec", "--dir", baseDir, "-a", "demo", "web", "extra", "--", "ls"},
		{"run", "--dir", baseDir, "-a", "demo", "env"},
		{"run", "--dir", baseDir, "-a", "demo"},
		{"run", "--dir", baseDir, "-a", "demo", "--entrypoint", ""},
	} {
		if err := c.run(ctx, bad); err == nil {
			t.Errorf("expected error for %v, got nil", bad)
		}
	}

	// Verify flags after `--` are passed verbatim to container command (not parsed by Kong).
	if err := c.run(ctx, []string{"exec", "--dir", baseDir, "-a", "demo", "--", "sh", "-v"}); err != nil {
		t.Fatalf("exec -- sh -v: %v", err)
	}
	if err := c.run(ctx, []string{"exec", "--dir", baseDir, "-a", "demo", "web", "--", "sh", "-v"}); err != nil {
		t.Fatalf("exec web -- sh -v: %v", err)
	}
	if err := c.run(ctx, []string{"run", "--dir", baseDir, "-a", "demo", "--", "-c", "echo hi"}); err != nil {
		t.Fatalf("run -- -c: %v", err)
	}
	// Non-empty --entrypoint with zero trailing cmd args is allowed without `--`.
	if err := c.run(ctx, []string{"run", "--dir", baseDir, "-a", "demo", "--entrypoint", "/bin/sh"}); err != nil {
		t.Fatalf("run --entrypoint /bin/sh: %v", err)
	}
	if len(got) != 4 {
		t.Fatalf("expected 4 passthrough commands, got %d", len(got))
	}
	// Confirm trailing args in exec/run commands.
	if tail := got[0].Args[len(got[0].Args)-2:]; !slices.Equal(tail, []string{"sh", "-v"}) {
		t.Fatalf("exec -- sh -v tail = %v, want [sh -v]", tail)
	}
	if tail := got[1].Args[len(got[1].Args)-2:]; !slices.Equal(tail, []string{"sh", "-v"}) {
		t.Fatalf("exec web -- sh -v tail = %v, want [sh -v]", tail)
	}
	if tail := got[2].Args[len(got[2].Args)-2:]; !slices.Equal(tail, []string{"-c", "echo hi"}) {
		t.Fatalf("run -- -c tail = %v, want [-c 'echo hi']", tail)
	}
	if !slices.Contains(got[3].Args, "--entrypoint=/bin/sh") && !slices.Contains(got[3].Args, "/bin/sh") {
		t.Fatalf("run --entrypoint /bin/sh args missing entrypoint: %v", got[3].Args)
	}
}
