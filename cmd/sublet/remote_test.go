package main

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/secrets"
	"github.com/benalbrecht/sublet/internal/state"
)

type fakeExitErr struct {
	code int
}

func (e fakeExitErr) Error() string { return "exit status" }
func (e fakeExitErr) ExitCode() int { return e.code }

func writeTestClientConfig(t *testing.T, xdgDir, content string) {
	t.Helper()
	p := filepath.Join(xdgDir, "sublet", "config.toml")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestRemoteFlagSetOnlyAndAppResolutionForwarding(t *testing.T) {
	c, _, _, _, _ := newTestCLI(t)
	ctx := t.Context()

	projDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(projDir, "sublet.toml"), []byte("app = \"myapp\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	c.getwd = func() (string, error) { return projDir, nil }

	var got backend.Cmd
	c.passthrough = func(_ context.Context, cmd backend.Cmd) error {
		got = cmd
		return nil
	}

	// Default flags (--lines, --service) must NOT be forwarded when unset; inferred -a myapp MUST be sent.
	if err := c.run(ctx, []string{"logs", "-H", "paas.example.com", "-f"}); err != nil {
		t.Fatalf("remote logs: %v", err)
	}
	if got.Name != "ssh" {
		t.Fatalf("expected ssh cmd, got %q", got.Name)
	}
	remoteCmd := got.Args[len(got.Args)-1]
	for _, forbidden := range []string{"--service", "--lines", "--host", "--ssh-port"} {
		if strings.Contains(remoteCmd, forbidden) {
			t.Errorf("unset/local flag %q leaked into remote argv: %s", forbidden, remoteCmd)
		}
	}
	for _, want := range []string{
		"'env' 'SUBLET_NO_REMOTE=1' 'SUBLET_CLI_PROTOCOL=2' 'sublet' '--exit-on-stdin-eof' 'logs'",
		"'--follow'",
		"'-a' 'myapp'",
	} {
		if !strings.Contains(remoteCmd, want) {
			t.Errorf("remote argv missing %q:\n%s", want, remoteCmd)
		}
	}

	// Explicitly set flags (--service, --lines) MUST be forwarded.
	if err := c.run(ctx, []string{"logs", "-H", "paas.example.com", "--service", "worker:bg", "--lines", "42", "-a", "other"}); err != nil {
		t.Fatalf("remote logs explicit flags: %v", err)
	}
	remoteCmd = got.Args[len(got.Args)-1]
	for _, want := range []string{"'--service=worker:bg'", "'--lines=42'", "'-a' 'other'"} {
		if !strings.Contains(remoteCmd, want) {
			t.Errorf("explicit flag missing %q:\n%s", want, remoteCmd)
		}
	}
}

func TestRemoteSecretSetHygieneAndStdinForwarding(t *testing.T) {
	c, _, _, _, stderr := newTestCLI(t)
	ctx := t.Context()

	var (
		gotCmd   backend.Cmd
		gotStdin []byte
	)
	c.passthrough = func(_ context.Context, cmd backend.Cmd) error {
		gotCmd = cmd
		if cmd.Stdin != nil {
			b, err := io.ReadAll(cmd.Stdin)
			if err != nil {
				return err
			}
			gotStdin = b
		}
		return nil
	}

	const (
		sec1 = `supersecret$VAR\end`
		sec2 = "multi\nline'quote\"#val"
	)
	if err := c.run(ctx, []string{"secret", "set", "-H", "paas.example.com", "-a", "demo", "--json", "K1=" + sec1, "K2=" + sec2}); err != nil {
		t.Fatalf("remote secret set: %v", err)
	}
	joinedArgv := strings.Join(gotCmd.Args, " ")
	if strings.Contains(joinedArgv, "supersecret") || strings.Contains(joinedArgv, "multi") {
		t.Fatalf("secret value leaked into SSH argv: %s", joinedArgv)
	}
	if strings.Contains(stderr.String(), "supersecret") || strings.Contains(stderr.String(), "multi") {
		t.Fatalf("secret value leaked into stderr: %s", stderr.String())
	}
	remoteCmd := gotCmd.Args[len(gotCmd.Args)-1]
	for _, want := range []string{"'secret' 'import' '--format=json' '-a' 'demo'", "'--json'"} {
		if !strings.Contains(remoteCmd, want) {
			t.Errorf("forwarded secret set missing %q:\n%s", want, remoteCmd)
		}
	}
	if strings.Contains(remoteCmd, "--exit-on-stdin-eof") {
		t.Errorf("forwarded secret set should not pass --exit-on-stdin-eof: %s", remoteCmd)
	}
	entries, err := secrets.ParseJSON(strings.NewReader(string(gotStdin)))
	if err != nil {
		t.Fatalf("ParseJSON on forwarded stdin: %v", err)
	}
	if len(entries) != 2 || entries[0].Key != "K1" || entries[0].Value.Reveal() != sec1 || entries[1].Key != "K2" || entries[1].Value.Reveal() != sec2 {
		t.Fatalf("forwarded secret stdin round-trip mismatch: %+v", entries)
	}

	// secret set --stdin forwards c.stdin directly and puts only KEY in argv.
	c.stdin = strings.NewReader("stdin-secret-value\n")
	gotStdin = nil
	if err := c.run(ctx, []string{"secret", "set", "--stdin", "-H", "paas.example.com", "-a", "demo", "TOKEN"}); err != nil {
		t.Fatalf("remote secret set --stdin: %v", err)
	}
	remoteCmd = gotCmd.Args[len(gotCmd.Args)-1]
	if strings.Contains(remoteCmd, "stdin-secret-value") {
		t.Fatalf("--stdin secret leaked in SSH argv: %s", remoteCmd)
	}
	if !strings.Contains(remoteCmd, "'secret' 'set' '--stdin' '-a' 'demo' 'TOKEN'") {
		t.Fatalf("unexpected remote secret set --stdin argv: %s", remoteCmd)
	}
	if string(gotStdin) != "stdin-secret-value\n" {
		t.Fatalf("forwarded stdin = %q, want original c.stdin", string(gotStdin))
	}
}

func TestProtocolCheckRunsBeforeKongParsing(t *testing.T) {
	c, _, _, _, _ := newTestCLI(t)
	c.getenv = func(k string) string {
		if k == "SUBLET_CLI_PROTOCOL" {
			return "999"
		}
		return ""
	}
	err := c.run(t.Context(), []string{"status", "--bogus-future-flag"})
	if err == nil || !strings.Contains(err.Error(), "CLI protocol mismatch") {
		t.Fatalf("expected pre-parse CLI protocol mismatch error, got %v", err)
	}
}

func TestRemoteExitCodePropagationAndSSH255TypoHint(t *testing.T) {
	c, _, _, _, _ := newTestCLI(t)
	ctx := t.Context()

	xdg := t.TempDir()
	writeTestClientConfig(t, xdg, "[hosts.prod]\naddress = \"paas.example.com\"\n")
	c.getenv = func(k string) string {
		if k == "XDG_CONFIG_HOME" {
			return xdg
		}
		return ""
	}

	// Non-255 exit code propagates as silent exitCodeError.
	c.passthrough = func(_ context.Context, _ backend.Cmd) error {
		return fakeExitErr{code: 7}
	}
	err := c.run(ctx, []string{"exec", "-H", "prod", "-a", "demo", "--", "sh", "-c", "exit 7"})
	ec, ok := errors.AsType[exitCodeError](err)
	if !ok || ec.code != 7 {
		t.Fatalf("expected exitCodeError{code:7}, got %T (%v)", err, err)
	}

	// SSH exit 255 on unknown alias when config.toml exists adds typo hint.
	c.passthrough = func(_ context.Context, _ backend.Cmd) error {
		return fakeExitErr{code: 255}
	}
	err = c.run(ctx, []string{"status", "-H", "prdo"})
	if err == nil || !strings.Contains(err.Error(), "cannot reach host sublet-runtime@prdo") || !strings.Contains(err.Error(), "no [hosts.prdo] in config.toml") {
		t.Fatalf("expected SSH 255 + typo hint, got %v", err)
	}

	// SSH exit 255 on known alias omits typo hint.
	err = c.run(ctx, []string{"status", "-H", "prod"})
	if err == nil || !strings.Contains(err.Error(), "cannot reach host sublet-runtime@paas.example.com") || strings.Contains(err.Error(), "no [hosts.") {
		t.Fatalf("expected clean SSH 255 error for known alias, got %v", err)
	}

	// Specialized remote command (registry logout) also maps SSH 255 + typo hint.
	c.sshFactory = func(int) sshRunner {
		return &fakeSSH{
			onRun: func(_, _ string, _ []string) (backend.Result, error) {
				return backend.Result{}, fakeExitErr{code: 255}
			},
		}
	}
	err = c.run(ctx, []string{"registry", "logout", "-H", "prdo", "ghcr.io"})
	if err == nil || !strings.Contains(err.Error(), "cannot reach host sublet-builder@prdo") || !strings.Contains(err.Error(), "no [hosts.prdo] in config.toml") {
		t.Fatalf("expected SSH 255 + typo hint on registry logout, got %v", err)
	}
}

func TestRemotePTYGating(t *testing.T) {
	c, _, _, _, _ := newTestCLI(t)
	ctx := t.Context()

	var gotArgs []string
	c.passthrough = func(_ context.Context, cmd backend.Cmd) error {
		gotArgs = cmd.Args
		return nil
	}

	// exec --it with TTY stdin -> -t present.
	c.isTTY = func(io.Reader) bool { return true }
	if err := c.run(ctx, []string{"exec", "-H", "paas.example.com", "-a", "demo", "--it", "--", "sh"}); err != nil {
		t.Fatalf("exec --it tty: %v", err)
	}
	if !slices.Contains(gotArgs, "-t") {
		t.Fatalf("expected -t for exec --it with TTY stdin, got %v", gotArgs)
	}

	// run --it with TTY stdin -> -t present.
	if err := c.run(ctx, []string{"run", "-H", "paas.example.com", "-a", "demo", "--it", "--", "sh"}); err != nil {
		t.Fatalf("run --it tty: %v", err)
	}
	if !slices.Contains(gotArgs, "-t") {
		t.Fatalf("expected -t for run --it with TTY stdin, got %v", gotArgs)
	}

	// exec --it with non-TTY stdin -> -t omitted.
	c.isTTY = func(io.Reader) bool { return false }
	if err := c.run(ctx, []string{"exec", "-H", "paas.example.com", "-a", "demo", "--it", "--", "sh"}); err != nil {
		t.Fatalf("exec --it non-tty: %v", err)
	}
	if slices.Contains(gotArgs, "-t") {
		t.Fatalf("expected no -t for non-TTY stdin, got %v", gotArgs)
	}

	// mcp and status with TTY stdin -> -t omitted.
	c.isTTY = func(io.Reader) bool { return true }
	for _, argv := range [][]string{
		{"mcp", "-H", "paas.example.com"},
		{"status", "-H", "paas.example.com"},
	} {
		if err := c.run(ctx, argv); err != nil {
			t.Fatalf("%v: %v", argv, err)
		}
		if slices.Contains(gotArgs, "-t") {
			t.Fatalf("%v must never allocate -t: %v", argv, gotArgs)
		}
	}
}

func TestRemoteRmPurgeDataConfirmation(t *testing.T) {
	c, _, _, _, stderr := newTestCLI(t)
	ctx := t.Context()

	var got backend.Cmd
	called := false
	c.passthrough = func(_ context.Context, cmd backend.Cmd) error {
		called = true
		got = cmd
		return nil
	}

	// Non-TTY without --yes refuses locally before touching SSH.
	c.isTTY = func(io.Reader) bool { return false }
	if err := c.run(ctx, []string{"rm", "-H", "paas.example.com", "--purge-data", "demo"}); err == nil || !strings.Contains(err.Error(), "--yes") {
		t.Fatalf("expected local non-TTY refusal, got %v", err)
	}
	if called {
		t.Fatal("SSH must not be invoked when purge confirmation fails")
	}

	// Interactive TTY with matching app name forwards --yes.
	c.isTTY = func(io.Reader) bool { return true }
	c.stdin = strings.NewReader("demo\n")
	stderr.Reset()
	if err := c.run(ctx, []string{"rm", "-H", "paas.example.com", "--purge-data", "demo"}); err != nil {
		t.Fatalf("confirmed remote rm --purge-data: %v", err)
	}
	if !called {
		t.Fatal("expected SSH call after confirmation")
	}
	remoteCmd := got.Args[len(got.Args)-1]
	if !strings.Contains(remoteCmd, "'--yes'") || !strings.Contains(remoteCmd, "'demo'") {
		t.Fatalf("expected --yes and demo in remote rm argv: %s", remoteCmd)
	}
}

func TestRemoteStdinEOFPipeAndLocalExitOnEOF(t *testing.T) {
	c, _, _, _, _ := newTestCLI(t)

	// 1. Forwarded `logs -f` with local stdin at EOF (/dev/null) receives a live os.Pipe
	//    that stays open until ctx is canceled (does NOT see immediate EOF).
	c.stdin = strings.NewReader("")
	fCtx, cancel := context.WithCancel(t.Context())
	defer cancel()

	pipeClosedAfterCancel := make(chan bool, 1)
	c.passthrough = func(_ context.Context, cmd backend.Cmd) error {
		f, ok := cmd.Stdin.(*os.File)
		if !ok {
			t.Errorf("expected *os.File os.Pipe for non-stdin forwarded command, got %T", cmd.Stdin)
			return nil
		}
		// Verify pipe does not hit EOF immediately while ctx is live.
		readDone := make(chan error, 1)
		go func() {
			buf := make([]byte, 1)
			_, err := f.Read(buf)
			readDone <- err
		}()
		select {
		case err := <-readDone:
			t.Errorf("pipe hit unexpected early read/EOF before cancel: %v", err)
			pipeClosedAfterCancel <- false
			return nil
		case <-time.After(40 * time.Millisecond):
		}
		cancel()
		select {
		case err := <-readDone:
			pipeClosedAfterCancel <- errors.Is(err, io.EOF)
		case <-time.After(time.Second):
			pipeClosedAfterCancel <- false
		}
		return nil
	}
	if err := c.run(fCtx, []string{"logs", "-H", "paas.example.com", "-a", "demo", "-f"}); err != nil {
		t.Fatalf("remote logs -f: %v", err)
	}
	if ok := <-pipeClosedAfterCancel; !ok {
		t.Fatal("expected os.Pipe reader to receive EOF promptly on ctx cancel")
	}

	// 2. Server-side `--exit-on-stdin-eof` cancels command ctx promptly when c.stdin reaches EOF.
	c2, _, _, _, _ := newTestCLI(t)
	pr, pw := io.Pipe()
	c2.stdin = pr
	// Run `logs --exit-on-stdin-eof -f -a missing`? Even better: seed app + run `logs -f`, close pw!
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "sublet.toml"), []byte("app = \"demo\"\n[[routes]]\nport = 8080\ndomains = [\"demo.example.com\"]\n[web]\n[build]\nimage = \"ghcr.io/org/demo:v1\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	c2.getwd = func() (string, error) { return dir, nil }
	if err := c2.run(t.Context(), []string{"deploy"}); err != nil {
		t.Fatalf("seed deploy: %v", err)
	}
	done := make(chan error, 1)
	go func() {
		done <- c2.run(t.Context(), []string{"--exit-on-stdin-eof", "logs", "-a", "demo", "-f"})
	}()
	time.Sleep(50 * time.Millisecond)
	_ = pw.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("--exit-on-stdin-eof logs -f returned error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("--exit-on-stdin-eof did not cancel logs -f promptly after stdin EOF")
	}
}

func TestNonLinuxGuardAndLinuxWorkstationHint(t *testing.T) {
	ctx := t.Context()

	// 1. macOS (darwin) without a resolved host blocks server commands, while init/--version/--help succeed.
	c, _, _, stdout, _ := newTestCLI(t)
	c.goos = "darwin"
	c.getenv = func(string) string { return "" }

	for _, argv := range [][]string{
		{"status"},
		{"doctor"},
		{"logs", "-a", "demo"},
	} {
		if err := c.run(ctx, argv); err == nil || !strings.Contains(err.Error(), "require Linux") {
			t.Fatalf("darwin %v: expected non-Linux guard error, got %v", argv, err)
		}
	}
	initDir := t.TempDir()
	c.getwd = func() (string, error) { return initDir, nil }
	if err := c.run(ctx, []string{"init", "my-app"}); err != nil {
		t.Fatalf("darwin init should succeed: %v", err)
	}
	stdout.Reset()
	if err := c.run(ctx, []string{"--version"}); err != nil {
		t.Fatalf("darwin --version should succeed: %v", err)
	}
	stdout.Reset()
	if err := c.run(ctx, []string{"--help"}); err != nil {
		t.Fatalf("darwin --help should succeed: %v", err)
	}

	// 2. Linux workstation missing /var/lib/sublet appends actionable hint when SUBLET_DIR is unset.
	cLinux, _, _, _, _ := newTestCLI(t)
	cLinux.goos = "linux"
	cLinux.getenv = func(string) string { return "" }
	cLinux.statPath = func(string) (os.FileInfo, error) { return nil, os.ErrNotExist }
	cLinux.openStore = func(string) (*state.Store, error) { return nil, os.ErrNotExist }
	err := cLinux.run(ctx, []string{"status"})
	if err == nil || !strings.Contains(err.Error(), "if this is a workstation") {
		t.Fatalf("expected Linux workstation hint, got %v", err)
	}

	// Explicit SUBLET_DIR suppresses the workstation hint.
	cLinux.getenv = func(k string) string {
		if k == "SUBLET_DIR" {
			return "/custom/missing"
		}
		return ""
	}
	err = cLinux.run(ctx, []string{"status"})
	if err == nil || strings.Contains(err.Error(), "if this is a workstation") {
		t.Fatalf("explicit SUBLET_DIR should suppress workstation hint, got %v", err)
	}
}

func TestExact13CommandStderrTargetBanner(t *testing.T) {
	c, _, _, stdout, stderr := newTestCLI(t)
	ctx := t.Context()

	xdg := t.TempDir()
	writeTestClientConfig(t, xdg, "[hosts.prod]\naddress = \"paas.example.com\"\n")
	c.getenv = func(k string) string {
		if k == "XDG_CONFIG_HOME" {
			return xdg
		}
		return ""
	}

	projDir := t.TempDir()
	manifestPath := filepath.Join(projDir, "sublet.toml")
	if err := os.WriteFile(manifestPath, []byte("app = \"demo\"\n[[routes]]\nport = 8080\ndomains = [\"demo.example.com\"]\n[web]\n[build]\nimage = \"ghcr.io/org/demo:v1\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	c.getwd = func() (string, error) { return projDir, nil }
	c.passthrough = func(_ context.Context, _ backend.Cmd) error { return nil }
	c.sshFactory = func(int) sshRunner {
		return &fakeSSH{
			onRun: func(_, _ string, remoteArgs []string) (backend.Result, error) {
				if slices.Contains(remoteArgs, "_server") {
					return backend.Result{Stdout: `{"app":"demo","active_slot":"blue","active_port":18002,"strategy":"blue-green"}` + "\n"}, nil
				}
				if slices.Contains(remoteArgs, "--version") {
					return backend.Result{Stdout: "sublet " + version + "\n"}, nil
				}
				if slices.Contains(remoteArgs, "doctor") {
					return backend.Result{Stdout: `{"checks":[{"name":"ok","status":"ok","message":"ok"}]}` + "\n"}, nil
				}
				return backend.Result{}, nil
			},
		}
	}

	// Exact 13 mutating commands must print `sublet: target prod (paas.example.com)` on stderr and never stdout.
	bannerCases := []struct {
		name  string
		args  []string
		stdin string
	}{
		{"deploy", []string{"deploy", "-H", "prod", "--manifest", manifestPath}, ""},
		{"redeploy", []string{"redeploy", "-H", "prod", "-a", "demo"}, ""},
		{"rollback", []string{"rollback", "-H", "prod", "-a", "demo"}, ""},
		{"stop", []string{"stop", "-H", "prod", "-a", "demo"}, ""},
		{"start", []string{"start", "-H", "prod", "-a", "demo"}, ""},
		{"maintenance", []string{"maintenance", "-H", "prod", "-a", "demo", "on"}, ""},
		{"rm", []string{"rm", "-H", "prod", "demo"}, ""},
		{"secret set", []string{"secret", "set", "-H", "prod", "-a", "demo", "K=V"}, ""},
		{"secret unset", []string{"secret", "unset", "-H", "prod", "-a", "demo", "K"}, ""},
		{"secret import", []string{"secret", "import", "-H", "prod", "-a", "demo"}, "K=V\n"},
		{"egress apply", []string{"egress", "apply", "-H", "prod", "-a", "demo"}, ""},
		{"registry login", []string{"registry", "login", "-H", "prod", "--username", "u", "ghcr.io"}, "tok\n"},
		{"registry logout", []string{"registry", "logout", "-H", "prod", "ghcr.io"}, ""},
	}
	for _, tc := range bannerCases {
		stdout.Reset()
		stderr.Reset()
		c.stdin = strings.NewReader(tc.stdin)
		if err := c.run(ctx, tc.args); err != nil {
			t.Fatalf("banner command %s failed: %v", tc.name, err)
		}
		if !strings.Contains(stderr.String(), "sublet: target prod (paas.example.com)") {
			t.Errorf("%s missing stderr target banner, got stderr=%q", tc.name, stderr.String())
		}
		if strings.Contains(stdout.String(), "sublet: target") {
			t.Errorf("%s leaked target banner to stdout: %q", tc.name, stdout.String())
		}
	}

	// Read-only, container, doctor, and mcp commands must emit zero target banner on stderr or stdout.
	silentCases := [][]string{
		{"status", "-H", "prod"},
		{"logs", "-H", "prod", "-a", "demo"},
		{"history", "-H", "prod"},
		{"releases", "-H", "prod", "-a", "demo"},
		{"diagnose", "-H", "prod", "-a", "demo"},
		{"secret", "ls", "-H", "prod", "-a", "demo"},
		{"egress", "ls", "-H", "prod"},
		{"exec", "-H", "prod", "-a", "demo", "--", "id"},
		{"run", "-H", "prod", "-a", "demo", "--", "env"},
		{"doctor", "-H", "prod", "--json"},
		{"mcp", "-H", "prod"},
	}
	for _, argv := range silentCases {
		stdout.Reset()
		stderr.Reset()
		c.stdin = strings.NewReader("")
		if err := c.run(ctx, argv); err != nil {
			t.Fatalf("silent command %v failed: %v", argv, err)
		}
		if strings.Contains(stderr.String(), "sublet: target") || strings.Contains(stdout.String(), "sublet: target") {
			t.Errorf("%v unexpectedly emitted target banner: stdout=%q stderr=%q", argv, stdout.String(), stderr.String())
		}
	}

	// Local validation failure (invalid sublet.toml or invalid registry) must not print target banner.
	badManifest := filepath.Join(t.TempDir(), "sublet.toml")
	if err := os.WriteFile(badManifest, []byte("not valid toml [[["), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, argv := range [][]string{
		{"deploy", "-H", "prod", "--manifest", badManifest},
		{"registry", "logout", "-H", "prod", "bad..registry"},
	} {
		stdout.Reset()
		stderr.Reset()
		if err := c.run(ctx, argv); err == nil {
			t.Fatalf("expected %v to fail local validation", argv)
		}
		if strings.Contains(stderr.String(), "sublet: target") || strings.Contains(stdout.String(), "sublet: target") {
			t.Errorf("%v printed target banner despite local validation error: stdout=%q stderr=%q", argv, stdout.String(), stderr.String())
		}
	}
}
