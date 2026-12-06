package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/backend/backendtest"
	"github.com/benalbrecht/sublet/internal/build"
	"github.com/benalbrecht/sublet/internal/deploy"
	"github.com/benalbrecht/sublet/internal/doctor"
	"github.com/benalbrecht/sublet/internal/quadlet"
	"github.com/benalbrecht/sublet/internal/secrets"
	"github.com/benalbrecht/sublet/internal/state"
	"github.com/benalbrecht/sublet/internal/state/statetest"
	"github.com/benalbrecht/sublet/internal/telemetry"
)

type fakeSSHCall struct {
	kind      string // "sync" or "run"
	target    string
	localDir  string
	remoteDir string
	args      []string
	stdin     string
}

type fakeSSH struct {
	calls  []fakeSSHCall
	onSync func(target, localDir, remoteDir string) (int64, error)
	onRun  func(target, stdin string, remoteArgs []string) (backend.Result, error)
}

func (f *fakeSSH) SyncSource(ctx context.Context, target, localDir, remoteDir string) (int64, error) {
	return f.SyncSourceWithLinkDest(ctx, target, localDir, remoteDir, "")
}

func (f *fakeSSH) SyncSourceWithLinkDest(_ context.Context, target, localDir, remoteDir, _ string) (int64, error) {
	f.calls = append(f.calls, fakeSSHCall{kind: "sync", target: target, localDir: localDir, remoteDir: remoteDir})
	if f.onSync != nil {
		return f.onSync(target, localDir, remoteDir)
	}
	return 12, nil
}

func (f *fakeSSH) Run(_ context.Context, target string, stdin io.Reader, remoteArgs ...string) (backend.Result, error) {
	var in string
	if stdin != nil {
		b, _ := io.ReadAll(stdin)
		in = string(b)
	}
	f.calls = append(f.calls, fakeSSHCall{kind: "run", target: target, args: slices.Clone(remoteArgs), stdin: in})
	if f.onRun != nil {
		return f.onRun(target, in, remoteArgs)
	}
	return backend.Result{}, nil
}

type okRoundTripper struct{}

func (okRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	return &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader("ok")),
		Header:     make(http.Header),
		Request:    req,
	}, nil
}

func newTestCLI(t *testing.T) (*cli, string, *backendtest.Runner, *bytes.Buffer, *bytes.Buffer) {
	t.Helper()
	baseDir := t.TempDir()
	homeDir := t.TempDir()
	runner := backendtest.NewRunner()
	var stdout, stderr bytes.Buffer

	b := backend.NewRootless(backend.RootlessConfig{
		RuntimeUID: 1001,
		HomeDir:    homeDir,
		Runner:     runner,
	})
	runner.BindSystemd(b.Systemd())

	c := &cli{
		openStore: statetest.Open,
		stdin:     strings.NewReader(""),
		stdout:    &stdout,
		stderr:    &stderr,
		getenv: func(k string) string {
			if k == "SUBLET_DIR" {
				return baseDir
			}
			return ""
		},
		backendFactory:   func() (backend.Backend, error) { return b, nil },
		runner:           runner,
		passthrough:      func(_ context.Context, _ backend.Cmd) error { return nil },
		sshFactory:       func(_ int) sshRunner { return &fakeSSH{} },
		onDomainsChanged: func(_ context.Context, _ string, _ []string) {},
		doctorRunner: func(_ context.Context, _ string, _ bool, _ string) doctor.Report {
			return doctor.Report{Checks: []doctor.CheckResult{{Name: "test", Status: doctor.StatusOK, Message: "ok"}}}
		},
		doctorFixer: func(_ context.Context, _ string, dryRun bool) (doctor.FixReport, error) {
			return doctor.FixReport{DryRun: dryRun, Actions: []doctor.FixAction{{Name: "tmpfiles", Status: "planned", Detail: "ok"}}}, nil
		},
		gitSHADetector: func(context.Context, string) string { return "abc1234" },
		homeDir:        func() (string, error) { return homeDir, nil },
		httpClient:     &http.Client{Transport: okRoundTripper{}},
		cutoverDelay:   -1,
	}
	return c, baseDir, runner, &stdout, &stderr
}

func TestSecretLifecycleAndRedaction(t *testing.T) {
	c, baseDir, runner, stdout, stderr := newTestCLI(t)
	ctx := context.Background()

	// Usage check includes import.
	if err := c.run(ctx, []string{"secret"}); err == nil || !strings.Contains(err.Error(), "import") {
		t.Fatalf("expected secret usage mentioning import, got %v", err)
	}

	const secretVal = "super-sensitive-api-key-999"
	if err := c.run(ctx, []string{"secret", "set", "--dir", baseDir, "myapp", "API_KEY=" + secretVal}); err != nil {
		t.Fatalf("secret set: %v", err)
	}
	if strings.Contains(stdout.String(), secretVal) || strings.Contains(stderr.String(), secretVal) {
		t.Fatalf("secret value leaked in output: stdout=%q stderr=%q", stdout.String(), stderr.String())
	}

	// Invalid pair rejected cleanly before mutating Podman.
	beforeCount := len(runner.SnapshotCmds())
	err := c.run(ctx, []string{"secret", "set", "--dir", baseDir, "myapp", "VALID=1", "MALFORMED_TOKEN"})
	if err == nil {
		t.Fatal("expected error for malformed secret arg")
	}
	if got := len(runner.SnapshotCmds()); got != beforeCount {
		t.Fatalf("expected no podman calls on validation error, got %d new calls", got-beforeCount)
	}

	// Set single secret via --stdin (value never appears in argv or output; single trailing newline stripped).
	stdout.Reset()
	stderr.Reset()
	const stdinSecretVal = "stdin-only-token-line1\nline2"
	c.stdin = strings.NewReader(stdinSecretVal + "\n")
	if err := c.run(ctx, []string{"secret", "set", "--dir", baseDir, "--stdin", "myapp", "STDIN_KEY"}); err != nil {
		t.Fatalf("secret set --stdin: %v", err)
	}
	if strings.Contains(stdout.String(), "stdin-only-token") || strings.Contains(stderr.String(), "stdin-only-token") {
		t.Fatalf("--stdin secret leaked in output: stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
	// Verify stored secret name matches exact value with trailing newline stripped.
	wantStdinName, err := secrets.VersionedName("myapp", "STDIN_KEY", secrets.NewSecretValue(stdinSecretVal))
	if err != nil {
		t.Fatal(err)
	}
	stCheck, err := statetest.Open(baseDir)
	if err != nil {
		t.Fatal(err)
	}
	metaCheck, err := stCheck.LoadMeta("myapp")
	_ = stCheck.Close()
	if err != nil {
		t.Fatal(err)
	}
	if got := metaCheck.ActiveSecrets["STDIN_KEY"]; got != wantStdinName {
		t.Fatalf("STDIN_KEY active secret = %q, want %q", got, wantStdinName)
	}
	// --stdin with wrong arg count or non-set subcommand fails cleanly.
	if err := c.run(ctx, []string{"secret", "set", "--dir", baseDir, "--stdin", "myapp", "K1", "K2"}); err == nil {
		t.Fatal("expected error for --stdin with extra positional args")
	}
	if err := c.run(ctx, []string{"secret", "unset", "--dir", baseDir, "--stdin", "myapp", "STDIN_KEY"}); err == nil {
		t.Fatal("expected error for --stdin on secret unset")
	}

	// Import via stdin.
	stdout.Reset()
	c.stdin = strings.NewReader("# comment\nexport DB_URL=postgres://user:topsecret@host/db\n")
	if err := c.run(ctx, []string{"secret", "import", "--dir", baseDir, "myapp"}); err != nil {
		t.Fatalf("secret import: %v", err)
	}
	if strings.Contains(stdout.String(), "topsecret") {
		t.Fatalf("imported secret leaked in stdout: %q", stdout.String())
	}

	// List shows keys only, never values.
	stdout.Reset()
	if err := c.run(ctx, []string{"secret", "ls", "--dir", baseDir, "myapp"}); err != nil {
		t.Fatalf("secret ls: %v", err)
	}
	if !strings.Contains(stdout.String(), "API_KEY") || !strings.Contains(stdout.String(), "DB_URL") {
		t.Fatalf("secret ls missing keys: %q", stdout.String())
	}
	if strings.Contains(stdout.String(), secretVal) || strings.Contains(stdout.String(), "topsecret") {
		t.Fatalf("secret ls leaked values: %q", stdout.String())
	}

	// Unset.
	stdout.Reset()
	if err := c.run(ctx, []string{"secret", "unset", "--dir", baseDir, "myapp", "API_KEY"}); err != nil {
		t.Fatalf("secret unset: %v", err)
	}
	if !strings.Contains(stdout.String(), "Unset API_KEY") {
		t.Fatalf("unexpected unset output: %q", stdout.String())
	}
}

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
	if err := c.run(ctx, []string{"deploy", "demo", "--dir", baseDir, "--file", manifestFile}); err != nil {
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
	if err := c.run(ctx, []string{"deploy", "--dir", baseDir, "--file", manifestFile, "--image", "ghcr.io/org/demo:v2", "demo"}); err != nil {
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
	if err := c.run(ctx, []string{"maintenance", "--dir", baseDir, "demo", "maybe"}); err == nil {
		t.Fatal("expected invalid maintenance state error")
	}
	if err := c.run(ctx, []string{"maintenance", "--dir", baseDir, "demo", "on"}); err != nil {
		t.Fatalf("maintenance on: %v", err)
	}
	if err := c.run(ctx, []string{"maintenance", "--dir", baseDir, "demo", "off"}); err != nil {
		t.Fatalf("maintenance off: %v", err)
	}

	// Stop -> status shows stopped -> start.
	if err := c.run(ctx, []string{"stop", "--dir", baseDir, "demo"}); err != nil {
		t.Fatalf("stop: %v", err)
	}
	stdout.Reset()
	if err := c.run(ctx, []string{"status", "--dir", baseDir}); err != nil {
		t.Fatalf("status after stop: %v", err)
	}
	if !strings.Contains(stdout.String(), "stopped") {
		t.Fatalf("expected stopped status, got:\n%s", stdout.String())
	}
	if err := c.run(ctx, []string{"start", "--dir", baseDir, "demo"}); err != nil {
		t.Fatalf("start: %v", err)
	}

	// Rollback fires domain hook too.
	stdout.Reset()
	if err := c.run(ctx, []string{"rollback", "--dir", baseDir, "demo"}); err != nil {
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
	if err := c.run(ctx, []string{"logs", "--dir", baseDir, "--service", "web-blue", "demo"}); err != nil {
		t.Fatalf("logs empty: %v", err)
	}
	if stdout.String() != "" {
		t.Fatalf("expected empty output for empty log, got %q", stdout.String())
	}
	if err := os.WriteFile(logPath, []byte("line1\nline2\nline3\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	if err := c.run(ctx, []string{"logs", "--dir", baseDir, "--service", "web-blue", "--lines", "2", "demo"}); err != nil {
		t.Fatalf("logs 2: %v", err)
	}
	if stdout.String() != "line2\nline3\n" {
		t.Fatalf("expected last 2 lines, got %q", stdout.String())
	}
	if err := c.run(ctx, []string{"logs", "--dir", baseDir, "--lines", "-1", "demo"}); err == nil {
		t.Fatal("expected error for negative --lines")
	}

	// History JSON & table.
	stdout.Reset()
	if err := c.run(ctx, []string{"history", "--dir", baseDir, "--json", "demo"}); err != nil {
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
	if err := c.run(ctx, []string{"exec", "--dir", baseDir, "demo", "--"}); err == nil {
		t.Fatal("expected error for exec with empty command after --")
	}
	if err := c.run(ctx, []string{"run", "--dir", baseDir, "demo", "--"}); err == nil {
		t.Fatal("expected error for run with empty command after --")
	}
	if err := c.run(ctx, []string{"exec", "--dir", baseDir, "--it", "demo", "web", "--", "sh", "-c", "id"}); err != nil {
		t.Fatalf("exec: %v", err)
	}
	if err := c.run(ctx, []string{"run", "--dir", baseDir, "demo", "--", "echo", "hi"}); err != nil {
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

func TestRemoteDeployAndBadServerJSON(t *testing.T) {
	c, _, _, stdout, _ := newTestCLI(t)
	ctx := context.Background()

	ssh := &fakeSSH{}
	c.sshFactory = func(int) sshRunner { return ssh }

	manifestDir := t.TempDir()
	manifestFile := filepath.Join(manifestDir, "sublet.toml")
	if err := os.WriteFile(manifestFile, []byte("app = \"web\"\ndomains = [\"web.example.com\"]\n[web]\nport = 8080\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	ssh.onRun = func(_ string, _ string, remoteArgs []string) (backend.Result, error) {
		if len(remoteArgs) >= 2 && remoteArgs[1] == "_build" && !slices.Contains(remoteArgs, "--cleanup") && !slices.Contains(remoteArgs, "--cleanup-src") {
			b, _ := json.Marshal(build.Result{Image: "localhost/sublet-web:abc1234", StageName: "web_abc1234_1234", BuildMS: 55})
			return backend.Result{Stdout: string(b) + "\n"}, nil
		}
		if len(remoteArgs) >= 3 && remoteArgs[1] == "_server" && remoteArgs[2] == "deploy" {
			b, _ := json.Marshal(deploy.Result{
				App:        "web",
				ActiveSlot: state.SlotBlue,
				ActivePort: 10000,
				Strategy:   "blue-green",
			})
			return backend.Result{Stdout: string(b) + "\n"}, nil
		}
		return backend.Result{}, nil
	}

	if err := c.run(ctx, []string{"deploy", "web", "--host", "prod.example.com", "--file", manifestFile, "--tag", "abc1234"}); err != nil {
		t.Fatalf("remote deploy: %v", err)
	}
	if !strings.Contains(stdout.String(), "Deployed web") {
		t.Fatalf("unexpected remote deploy output: %q", stdout.String())
	}
	if len(ssh.calls) < 4 || !strings.HasPrefix(ssh.calls[0].remoteDir, "src/.stage-web-") {
		t.Fatalf("expected isolated POSIX remoteDir src/.stage-web-* and cleanup call, got %+v", ssh.calls)
	}

	// Non-JSON response from remote _server deploy must fail loudly instead of returning nil.
	ssh.onRun = func(_ string, _ string, remoteArgs []string) (backend.Result, error) {
		if len(remoteArgs) >= 2 && remoteArgs[1] == "_build" && !slices.Contains(remoteArgs, "--cleanup") && !slices.Contains(remoteArgs, "--cleanup-src") {
			b, _ := json.Marshal(build.Result{Image: "localhost/sublet-web:abc1234", StageName: "web_abc1234_9999"})
			return backend.Result{Stdout: string(b) + "\n"}, nil
		}
		return backend.Result{Stdout: "corrupt output"}, nil
	}
	if err := c.run(ctx, []string{"deploy", "web", "--host", "prod.example.com", "--file", manifestFile, "--tag", "abc1234"}); err == nil {
		t.Fatal("expected error when remote _server deploy returns non-JSON")
	}
}

func TestRegistryLocalAndRemote(t *testing.T) {
	c, _, runner, stdout, _ := newTestCLI(t)
	ctx := context.Background()

	const pw = "ghp_super_secret_token"
	c.stdin = strings.NewReader(pw + "\n")
	if err := c.run(ctx, []string{"registry", "login", "--username", "octocat", "ghcr.io"}); err != nil {
		t.Fatalf("local registry login: %v", err)
	}
	if strings.Contains(stdout.String(), pw) {
		t.Fatalf("password leaked in stdout: %q", stdout.String())
	}
	if cmds := runner.SnapshotCmds(); len(cmds) != 1 || cmds[0].Name != "podman" {
		t.Fatalf("expected podman login cmd, got %+v", cmds)
	}

	// Remote login/logout passes --host= and returns errors on logout failure.
	ssh := &fakeSSH{}
	c.sshFactory = func(int) sshRunner { return ssh }
	c.stdin = strings.NewReader(pw + "\n")
	if err := c.run(ctx, []string{"registry", "login", "--host", "srv.example.com", "--username", "octocat", "ghcr.io"}); err != nil {
		t.Fatalf("remote registry login: %v", err)
	}
	if len(ssh.calls) != 2 || !slices.Contains(ssh.calls[0].args, "--host=") {
		t.Fatalf("expected --host= in remote registry login calls, got %+v", ssh.calls)
	}

	ssh.onRun = func(target, _ string, _ []string) (backend.Result, error) {
		if strings.HasPrefix(target, "sublet-runtime@") {
			return backend.Result{}, errors.New("logout denied")
		}
		return backend.Result{}, nil
	}
	if err := c.run(ctx, []string{"registry", "logout", "--host", "srv.example.com", "ghcr.io"}); err == nil {
		t.Fatal("expected remote registry logout error to be returned")
	}
}

func TestInternalBuildPruneServerDoctorAndMCP(t *testing.T) {
	c, baseDir, runner, stdout, _ := newTestCLI(t)
	ctx := context.Background()

	// _build validation.
	if err := c.run(ctx, []string{"_build", "--app", "web", "--tag", "v1"}); err == nil {
		t.Fatal("expected --src required error")
	}
	if err := c.run(ctx, []string{"_build", "--app", "web", "--tag", "v1", "--src", "../../etc"}); err == nil {
		t.Fatal("expected traversal error for --src")
	}

	// _prune invalid role & valid builder/runtime roles.
	if err := c.run(ctx, []string{"_prune", "--role", "bogus"}); err == nil {
		t.Fatal("expected error for invalid prune role")
	}
	runner.Handle = func(cmd backend.Cmd) (backend.Result, bool, error) {
		if cmd.Name == "podman" && len(cmd.Args) >= 1 && cmd.Args[0] == "images" {
			return backend.Result{Stdout: "[]"}, true, nil
		}
		return backend.Result{}, false, nil
	}
	stdout.Reset()
	if err := c.run(ctx, []string{"_prune", "--role", "runtime", "--dir", baseDir}); err != nil {
		t.Fatalf("_prune runtime: %v", err)
	}
	if !strings.Contains(stdout.String(), `"role":"runtime"`) {
		t.Fatalf("unexpected _prune output: %q", stdout.String())
	}

	// _server usage mentions all subcommands.
	if err := c.run(ctx, []string{"_server"}); err == nil || !strings.Contains(err.Error(), "rollback") || !strings.Contains(err.Error(), "stop") {
		t.Fatalf("expected _server usage with rollback/stop, got %v", err)
	}

	// _server deploy reads manifest from stdin and outputs JSON.
	stdout.Reset()
	c.stdin = strings.NewReader("app = \"srvapp\"\ndomains = [\"srv.example.com\"]\n[web]\nport = 8080\n")
	if err := c.run(ctx, []string{"_server", "deploy", "--app", "srvapp", "--dir", baseDir, "--image", "ghcr.io/org/srv:v1"}); err != nil {
		t.Fatalf("_server deploy: %v", err)
	}
	var dres deploy.Result
	if err := json.Unmarshal(stdout.Bytes(), &dres); err != nil || dres.App != "srvapp" {
		t.Fatalf("expected deploy JSON result, err=%v out=%q", err, stdout.String())
	}

	// doctor --json ok & fail.
	stdout.Reset()
	if err := c.run(ctx, []string{"doctor", "--dir", baseDir, "--json"}); err != nil {
		t.Fatalf("doctor ok: %v", err)
	}
	if !strings.Contains(stdout.String(), `"status":"ok"`) {
		t.Fatalf("unexpected doctor json: %q", stdout.String())
	}
	c.doctorRunner = func(_ context.Context, _ string, _ bool, _ string) doctor.Report {
		return doctor.Report{Checks: []doctor.CheckResult{{Name: "podman", Status: doctor.StatusFail, Message: "missing", Hint: "install podman"}}}
	}
	stdout.Reset()
	if err := c.run(ctx, []string{"doctor", "--dir", baseDir}); err == nil {
		t.Fatal("expected doctor failure error")
	}
	if !strings.Contains(stdout.String(), "[FAIL]") || !strings.Contains(stdout.String(), "install podman") {
		t.Fatalf("unexpected doctor text output: %q", stdout.String())
	}

	// mcp initialize smoke test over live stdio pipes.
	mcpInR, mcpInW := io.Pipe()
	mcpOutR, mcpOutW := io.Pipe()
	c.stdin = mcpInR
	c.stdout = mcpOutW
	mcpErrCh := make(chan error, 1)
	go func() {
		mcpErrCh <- c.run(ctx, []string{"mcp", "--dir", baseDir})
	}()
	_, _ = io.WriteString(mcpInW, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"test","version":"1.0"}}}`+"\n")
	sc := bufio.NewScanner(mcpOutR)
	var mcpLine string
	if sc.Scan() {
		mcpLine = sc.Text()
	}
	_ = mcpInW.Close()
	_ = mcpOutR.Close()
	if err := <-mcpErrCh; err != nil {
		t.Fatalf("mcp: %v", err)
	}
	if !strings.Contains(mcpLine, `"serverInfo"`) {
		t.Fatalf("unexpected mcp output: %q", mcpLine)
	}
}
func TestDeployAppArgValidationAndMismatchRejection(t *testing.T) {
	c, baseDir, _, stdout, _ := newTestCLI(t)
	ctx := t.Context()

	manifestDir := t.TempDir()
	manifestFile := filepath.Join(manifestDir, "sublet.toml")
	if err := os.WriteFile(manifestFile, []byte("app = \"demo\"\ndomains = [\"demo.example.com\"]\n[web]\nport = 8080\n[build]\nimage = \"ghcr.io/org/demo:v1\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Missing <app> positional argument.
	if err := c.run(ctx, []string{"deploy", "--dir", baseDir, "--file", manifestFile}); err == nil || !strings.Contains(err.Error(), "<app>") {
		t.Fatalf("expected missing <app> error, got %v", err)
	}
	// Invalid <app> name.
	if err := c.run(ctx, []string{"deploy", "../bad", "--dir", baseDir, "--file", manifestFile}); err == nil {
		t.Fatal("expected invalid app name rejection")
	}
	// Mismatched <app> vs manifest app.
	if err := c.run(ctx, []string{"deploy", "other", "--dir", baseDir, "--file", manifestFile}); err == nil || !strings.Contains(err.Error(), `manifest app "demo" does not match requested app "other"`) {
		t.Fatalf("expected app mismatch rejection, got %v", err)
	}
	// Flags before <app> AND flags after <app> both work cleanly.
	stdout.Reset()
	if err := c.run(ctx, []string{"deploy", "--dir", baseDir, "--file", manifestFile, "demo"}); err != nil {
		t.Fatalf("deploy with flags before <app>: %v", err)
	}
	if !strings.Contains(stdout.String(), "Deployed demo") {
		t.Fatalf("unexpected deploy output: %q", stdout.String())
	}

	// _server deploy rejects missing --app and mismatched --app.
	c.stdin = strings.NewReader("app = \"srvapp\"\ndomains = [\"srv.example.com\"]\n[web]\nport = 8080\n")
	if err := c.run(ctx, []string{"_server", "deploy", "--dir", baseDir, "--image", "ghcr.io/org/srv:v1"}); err == nil || !strings.Contains(err.Error(), "_server deploy requires valid --app") {
		t.Fatalf("expected _server deploy missing --app error, got %v", err)
	}
	c.stdin = strings.NewReader("app = \"srvapp\"\ndomains = [\"srv.example.com\"]\n[web]\nport = 8080\n")
	if err := c.run(ctx, []string{"_server", "deploy", "--app", "wrong", "--dir", baseDir, "--image", "ghcr.io/org/srv:v1"}); err == nil || !strings.Contains(err.Error(), `manifest app "srvapp" does not match --app "wrong"`) {
		t.Fatalf("expected _server deploy mismatch error, got %v", err)
	}
}

func TestPostCommitWarningAcrossLocalRemoteAndRollback(t *testing.T) {
	c, baseDir, runner, stdout, stderr := newTestCLI(t)
	ctx := t.Context()

	manifestDir := t.TempDir()
	manifestFile := filepath.Join(manifestDir, "sublet.toml")
	manifestContent := `
app = "warnapp"
domains = ["warn.example.com"]
[deploy]
release = "migrate"
[web]
port = 8080
[build]
image = "ghcr.io/org/warn:v1"
`
	if err := os.WriteFile(manifestFile, []byte(manifestContent), 0o644); err != nil {
		t.Fatal(err)
	}
	// Initial deploy v1 succeeds.
	if err := c.run(ctx, []string{"deploy", "warnapp", "--dir", baseDir, "--file", manifestFile}); err != nil {
		t.Fatalf("deploy v1: %v", err)
	}

	// Inject old-slot drain failure on v2 local deploy -> prints Deployed summary + warning AND exits non-zero!
	failDrain := true
	sawRelease := false
	runner.Handle = func(cmd backend.Cmd) (backend.Result, bool, error) {
		if cmd.Name == "systemd-run" && strings.Contains(strings.Join(cmd.Args, " "), "app_warnapp_release_") {
			sawRelease = true
		}
		if failDrain && cmd.Name == "systemctl" && slices.Contains(cmd.Args, "stop") && slices.Contains(cmd.Args, "app_warnapp_web-blue.service") {
			return backend.Result{}, true, errors.New("old slot stuck draining")
		}
		return backend.Result{}, false, nil
	}
	stdout.Reset()
	stderr.Reset()
	err := c.run(ctx, []string{"deploy", "warnapp", "--dir", baseDir, "--file", manifestFile, "--image", "ghcr.io/org/warn:v2"})
	if _, ok := errors.AsType[*deploy.PostCommitWarningError](err); !ok {
		t.Fatalf("expected *deploy.PostCommitWarningError on post-commit warning, got %v", err)
	}
	if !strings.Contains(stdout.String(), "Deployed warnapp") {
		t.Fatalf("expected committed deploy summary in stdout, got %q", stdout.String())
	}

	// _server deploy prints JSON Result with warning fields to stdout AND returns non-zero!
	failDrain = true
	runner.Handle = func(cmd backend.Cmd) (backend.Result, bool, error) {
		if failDrain && cmd.Name == "systemctl" && slices.Contains(cmd.Args, "stop") && slices.Contains(cmd.Args, "app_warnapp_web-green.service") {
			return backend.Result{}, true, errors.New("green slot stuck")
		}
		return backend.Result{}, false, nil
	}
	stdout.Reset()
	c.stdin = strings.NewReader(manifestContent)
	err = c.run(ctx, []string{"_server", "deploy", "--app", "warnapp", "--dir", baseDir, "--image", "ghcr.io/org/warn:v3"})
	if err == nil {
		t.Fatal("expected non-zero error from _server deploy on post-commit warning")
	}
	var srvRes deploy.Result
	if jErr := json.Unmarshal(stdout.Bytes(), &srvRes); jErr != nil {
		t.Fatalf("expected valid JSON deploy.Result on _server deploy warning: err=%v out=%q", jErr, stdout.String())
	}
	if srvRes.Warning == "" || srvRes.WarningStage != "drain" {
		t.Fatalf("expected warning/drain in _server deploy JSON result, got %+v", srvRes)
	}

	// Rollback default skips deploy.release, --run-release-hook runs it.
	failDrain = false
	sawRelease = false
	runner.Handle = func(cmd backend.Cmd) (backend.Result, bool, error) {
		if cmd.Name == "systemd-run" && strings.Contains(strings.Join(cmd.Args, " "), "app_warnapp_release_") {
			sawRelease = true
		}
		return backend.Result{}, false, nil
	}
	if err := c.run(ctx, []string{"rollback", "warnapp", "--dir", baseDir}); err != nil {
		t.Fatalf("default rollback: %v", err)
	}
	if sawRelease {
		t.Fatal("default rollback unexpectedly executed deploy.release")
	}
	if err := c.run(ctx, []string{"rollback", "warnapp", "--run-release-hook", "--dir", baseDir}); err != nil {
		t.Fatalf("rollback --run-release-hook: %v", err)
	}
	if !sawRelease {
		t.Fatal("rollback --run-release-hook did not execute deploy.release")
	}

	// Remote SSH deploy decodes JSON Result + warning even when remote exits non-zero!
	c2, _, _, rOut, rErr := newTestCLI(t)
	ssh := &fakeSSH{}
	ssh.onRun = func(_ string, _ string, remoteArgs []string) (backend.Result, error) {
		if len(remoteArgs) >= 3 && remoteArgs[1] == "_server" && remoteArgs[2] == "deploy" {
			b, _ := json.Marshal(deploy.Result{
				App:          "warnapp",
				ActiveSlot:   "green",
				ActivePort:   18003,
				Strategy:     "blue-green",
				Warning:      "drain failed",
				WarningStage: "drain",
			})
			return backend.Result{Stdout: string(b) + "\n"}, errors.New("exit status 1")
		}
		return backend.Result{}, nil
	}
	c2.sshFactory = func(int) sshRunner { return ssh }
	err = c2.run(ctx, []string{"deploy", "warnapp", "--host", "prod.example.com", "--file", manifestFile})
	if _, ok := errors.AsType[*deploy.PostCommitWarningError](err); !ok {
		t.Fatalf("expected *deploy.PostCommitWarningError on remote post-commit warning, got %v", err)
	}
	if !strings.Contains(rOut.String(), "Deployed warnapp (blue-green -> slot=green port=18003") {
		t.Fatalf("expected remote deploy to decode and print committed cutover, got stdout=%q stderr=%q", rOut.String(), rErr.String())
	}
}

func TestKongSchemaAndEdgeCases(t *testing.T) {
	c, baseDir, runner, stdout, _ := newTestCLI(t)
	ctx := t.Context()

	// Every leaf command in the Kong grammar must implement command.Execute (no DI reflection).
	var root rootCLI
	parser, err := c.newParser(&root)
	if err != nil {
		t.Fatalf("kong.New failed: %v", err)
	}
	leaves := parser.Model.Leaves(false)
	if len(leaves) == 0 {
		t.Fatal("expected non-empty Kong leaf command list")
	}
	for _, leaf := range leaves {
		if _, ok := resolveCommand(leaf.Target); !ok {
			t.Errorf("leaf command %q does not implement command interface", leaf.FullPath())
		}
	}

	// --version, -v, and version all print `sublet <version>` and return nil.
	for _, argv := range [][]string{{"version"}, {"--version"}, {"-v"}} {
		stdout.Reset()
		if err := c.run(ctx, argv); err != nil {
			t.Fatalf("%v failed: %v", argv, err)
		}
		if got := strings.TrimSpace(stdout.String()); got != "sublet "+version {
			t.Fatalf("%v output = %q, want %q", argv, got, "sublet "+version)
		}
	}

	if err := c.run(ctx, []string{"nope"}); err == nil {
		t.Fatal("expected error for unknown command")
	}

	// Help output hides internal _* commands.
	for _, argv := range [][]string{nil, {"--help"}, {"-h"}, {"help"}} {
		stdout.Reset()
		if err := c.run(ctx, argv); err != nil {
			t.Fatalf("%v failed: %v", argv, err)
		}
		out := stdout.String()
		if !strings.Contains(out, "Usage:") || !strings.Contains(out, "deploy") {
			t.Fatalf("%v missing usage/deploy:\n%s", argv, out)
		}
		for _, hidden := range []string{"_build", "_prune", "_server", "_egress-daemon", "_egress-sidecar", "_nftables-sync", "_egress-probe"} {
			if strings.Contains(out, hidden) {
				t.Errorf("%v leaked hidden command %q:\n%s", argv, hidden, out)
			}
		}
	}

	// Subcommand help does not execute the command.
	stdout.Reset()
	if err := c.run(ctx, []string{"help", "deploy"}); err != nil {
		t.Fatalf("help deploy: %v", err)
	}
	if !strings.Contains(stdout.String(), "--host") {
		t.Fatalf("help deploy missing --host:\n%s", stdout.String())
	}

	// --host= (empty) overrides SUBLET_HOST env so remote SSH re-invocation runs locally.
	c.getenv = func(k string) string {
		switch k {
		case "SUBLET_DIR":
			return baseDir
		case "SUBLET_HOST":
			return "should-not-use.example.com"
		default:
			return ""
		}
	}
	c.sshFactory = func(int) sshRunner {
		t.Fatal("sshFactory must not be called when --host= overrides SUBLET_HOST")
		return nil
	}
	c.stdin = strings.NewReader("tok\n")
	runner.ResetCmds()
	if err := c.run(ctx, []string{"registry", "login", "--host=", "--username", "octocat", "ghcr.io"}); err != nil {
		t.Fatalf("registry login --host= failed: %v", err)
	}
	if cmds := runner.SnapshotCmds(); len(cmds) != 1 || cmds[0].Name != "podman" {
		t.Fatalf("expected local podman login when --host= set, got %+v", cmds)
	}

	// Repeatable --route flags on _egress-sidecar parse without comma splitting.
	var sidecarRoot rootCLI
	sp, err := c.newParser(&sidecarRoot)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sp.Parse([]string{"_egress-sidecar", "--route", "5432=/run/a,1.sock", "--route", "6379=/run/b.sock"}); err != nil {
		t.Fatalf("parse _egress-sidecar routes: %v", err)
	}
	wantRoutes := []string{"5432=/run/a,1.sock", "6379=/run/b.sock"}
	if !slices.Equal(sidecarRoot.InternalEgressSidecar.Routes, wantRoutes) {
		t.Fatalf("routes = %v, want %v", sidecarRoot.InternalEgressSidecar.Routes, wantRoutes)
	}
}

type rejoinTestBackend struct {
	backend.Backend
	displaced []string
	hasLive   bool
	refCount  int
	inode     uint64
}

func (b *rejoinTestBackend) DisplacedAppUnits(_ context.Context, _ string) ([]string, error) {
	return slices.Clone(b.displaced), nil
}

func (b *rejoinTestBackend) NetNSRejoinStatus() backend.NetNSStatus {
	return backend.NetNSStatus{Live: b.hasLive, RefCount: b.refCount, Inode: b.inode}
}

func TestInternalRejoinNetPhasesAndRefCountGuard(t *testing.T) {
	t.Parallel()
	runtimeDir := t.TempDir()
	runner := backendtest.NewRunner()
	base := backend.NewRootless(backend.RootlessConfig{RuntimeUID: 1002, HomeDir: t.TempDir(), Runner: runner})
	rb := &rejoinTestBackend{Backend: base, hasLive: true, refCount: 3}
	c := &cli{
		stdin:  strings.NewReader(""),
		stdout: io.Discard,
		stderr: io.Discard,
		getenv: func(k string) string {
			if k == "XDG_RUNTIME_DIR" {
				return runtimeDir
			}
			return ""
		},
		backendFactory: func() (backend.Backend, error) { return rb, nil },
		runner:         runner,
	}

	// 1. Post phase: when only the invoking unit is returned, systemctl must not be invoked.
	rb.displaced = []string{"app_demo_web-blue.service"}
	if err := c.run(t.Context(), []string{"_rejoin-net", "--app", "demo", "--exclude", "app_demo_web-blue.service"}); err != nil {
		t.Fatalf("_rejoin-net self-only failed: %v", err)
	}
	if cmds := runner.SnapshotCmds(); len(cmds) != 0 {
		t.Fatalf("expected 0 systemctl calls when only self is displaced, got %+v", cmds)
	}

	// 2. Post phase: when refCount <= len(displaced), must NOT restart (prevents ping-pong).
	rb.hasLive, rb.refCount = true, 1
	rb.displaced = []string{"app_demo_addon-cache.service", "app_demo_web-blue.service"}
	if err := c.run(t.Context(), []string{"_rejoin-net", "--phase", "post", "--app", "demo", "--exclude", "app_demo_web-blue.service"}); err != nil {
		t.Fatalf("_rejoin-net low-refcount failed: %v", err)
	}
	if cmds := runner.SnapshotCmds(); len(cmds) != 0 {
		t.Fatalf("expected 0 systemctl calls when refCount <= len(displaced), got %+v", cmds)
	}

	// 3. Post phase: when hasLive && refCount > len(displaced), only the sibling is restarted with --no-block.
	rb.hasLive, rb.refCount = true, 2
	if err := c.run(t.Context(), []string{"_rejoin-net", "--phase", "post", "--app", "demo", "--exclude", "app_demo_web-blue.service"}); err != nil {
		t.Fatalf("_rejoin-net sibling failed: %v", err)
	}
	cmds := runner.SnapshotCmds()
	wantRestart := []string{"--user", "restart", "--no-block", "app_demo_addon-cache.service"}
	if len(cmds) != 1 || cmds[0].Name != "systemctl" || !slices.Equal(cmds[0].Args, wantRestart) {
		t.Fatalf("expected systemctl %v, got %+v", wantRestart, cmds)
	}

	// 4. Pre phase with hasLive == true is a no-op.
	if err := c.run(t.Context(), []string{"_rejoin-net", "--phase", "pre", "--app", "demo", "--exclude", "app_demo_web-blue.service"}); err != nil {
		t.Fatalf("_rejoin-net pre with live netns failed: %v", err)
	}
	if len(runner.SnapshotCmds()) != 1 {
		t.Fatalf("expected pre phase with hasLive=true to be a no-op, got %+v", runner.SnapshotCmds())
	}

	// 5. Pre phase with !hasLive stops stranded sibling and records it; post phase starts it cleanly (no restart).
	rb.hasLive, rb.refCount = false, 0
	rb.displaced = []string{"app_demo_worker-bg.service", "app_demo_web-blue.service"}
	if err := c.run(t.Context(), []string{"_rejoin-net", "--phase", "pre", "--app", "demo", "--exclude", "app_demo_web-blue.service"}); err != nil {
		t.Fatalf("_rejoin-net pre evacuate failed: %v", err)
	}
	cmds = runner.SnapshotCmds()
	wantStop := []string{"--user", "stop", "app_demo_worker-bg.service"}
	if len(cmds) != 2 || !slices.Equal(cmds[1].Args, wantStop) {
		t.Fatalf("expected pre phase systemctl %v, got %+v", wantStop, cmds)
	}

	// Now web-blue starts (creating fresh netns with refCount=1), and post phase starts worker-bg.
	rb.hasLive, rb.refCount = true, 1
	rb.displaced = nil
	if err := c.run(t.Context(), []string{"_rejoin-net", "--phase", "post", "--app", "demo", "--exclude", "app_demo_web-blue.service"}); err != nil {
		t.Fatalf("_rejoin-net post start evacuated failed: %v", err)
	}
	cmds = runner.SnapshotCmds()
	wantStart := []string{"--user", "start", "--no-block", "app_demo_worker-bg.service"}
	if len(cmds) != 3 || !slices.Equal(cmds[2].Args, wantStart) {
		t.Fatalf("expected post phase systemctl %v, got %+v", wantStart, cmds)
	}
}

func TestInternalRejoinNetRoleExclusionsAndLogging(t *testing.T) {
	t.Parallel()
	newCLI := func(hasLive bool, refCount int, inode uint64, displaced []string) (*cli, *backendtest.Runner, *bytes.Buffer) {
		runtimeDir := t.TempDir()
		runner := backendtest.NewRunner()
		var stderr bytes.Buffer
		base := backend.NewRootless(backend.RootlessConfig{RuntimeUID: 1002, HomeDir: t.TempDir(), Runner: runner})
		rb := &rejoinTestBackend{Backend: base, hasLive: hasLive, refCount: refCount, inode: inode, displaced: displaced}
		return &cli{
			stdin:  strings.NewReader(""),
			stdout: io.Discard,
			stderr: &stderr,
			getenv: func(k string) string {
				if k == "XDG_RUNTIME_DIR" {
					return runtimeDir
				}
				return ""
			},
			backendFactory: func() (backend.Backend, error) { return rb, nil },
			runner:         runner,
		}, runner, &stderr
	}

	// 0. Healthy fast path emits zero log output.
	c, runner, stderr := newCLI(true, 3, 4026532999, nil)
	if err := c.run(t.Context(), []string{"_rejoin-net", "--phase", "post", "--app", "demo", "--exclude", "app_demo_web-blue.service"}); err != nil {
		t.Fatalf("healthy fast path failed: %v", err)
	}
	if len(runner.SnapshotCmds()) != 0 || stderr.Len() != 0 {
		t.Fatalf("healthy fast path must be silent and run 0 cmds; cmds=%+v stderr=%q", runner.SnapshotCmds(), stderr.String())
	}

	// 1. Post phase: staging web-green must NOT restart live sibling web-blue.
	c, runner, stderr = newCLI(true, 4, 4026532999, []string{"app_demo_web-blue.service", "app_demo_web-green.service"})
	if err := c.run(t.Context(), []string{"_rejoin-net", "--phase", "post", "--app", "demo", "--exclude", "app_demo_web-green.service"}); err != nil {
		t.Fatalf("post web-green sibling-web failed: %v", err)
	}
	if cmds := runner.SnapshotCmds(); len(cmds) != 0 || stderr.Len() != 0 {
		t.Fatalf("expected 0 cmds/logs when only opposite web slot is displaced, got cmds=%+v stderr=%q", cmds, stderr.String())
	}

	// 2. Pre phase: staging web-green with !hasLive must NOT stop live web-blue, but still evacuates addon-cache and logs.
	c, runner, stderr = newCLI(false, 0, 0, []string{"app_demo_addon-cache.service", "app_demo_web-blue.service"})
	if err := c.run(t.Context(), []string{"_rejoin-net", "--phase", "pre", "--app", "demo", "--exclude", "app_demo_web-green.service"}); err != nil {
		t.Fatalf("pre web-green failed: %v", err)
	}
	wantStop := []string{"--user", "stop", "app_demo_addon-cache.service"}
	if cmds := runner.SnapshotCmds(); len(cmds) != 1 || !slices.Equal(cmds[0].Args, wantStop) {
		t.Fatalf("expected pre phase systemctl %v, got %+v", wantStop, cmds)
	}
	if !strings.Contains(stderr.String(), "rejoin-net evacuate") || !strings.Contains(stderr.String(), "app_demo_addon-cache.service") {
		t.Fatalf("expected structured evacuate log, got %q", stderr.String())
	}

	// 3. Post phase: cron-tick and worker-bg must NOT restart live web-blue, but still heal addon-cache.
	for _, caller := range []string{"app_demo_cron-tick.service", "app_demo_worker-bg.service"} {
		c, runner, stderr = newCLI(true, 4, 4026533111, []string{"app_demo_addon-cache.service", "app_demo_web-blue.service"})
		if err := c.run(t.Context(), []string{"_rejoin-net", "--phase", "post", "--app", "demo", "--exclude", caller}); err != nil {
			t.Fatalf("post %s failed: %v", caller, err)
		}
		wantRestartAddon := []string{"--user", "restart", "--no-block", "app_demo_addon-cache.service"}
		if cmds := runner.SnapshotCmds(); len(cmds) != 1 || !slices.Equal(cmds[0].Args, wantRestartAddon) {
			t.Fatalf("%s: expected systemctl %v, got %+v", caller, wantRestartAddon, cmds)
		}
		if !strings.Contains(stderr.String(), "netns_ino=4026533111") || !strings.Contains(stderr.String(), "ref_count=4") {
			t.Fatalf("%s: expected netns_ino and ref_count in log, got %q", caller, stderr.String())
		}
	}

	// 4. Post phase: addon-cache and o11y STILL heal displaced web-blue (real bridge dependencies).
	for _, caller := range []string{"app_demo_addon-cache.service", "app_demo_o11y.service"} {
		c, runner, _ = newCLI(true, 4, 4026533222, []string{"app_demo_web-blue.service"})
		if err := c.run(t.Context(), []string{"_rejoin-net", "--phase", "post", "--app", "demo", "--exclude", caller}); err != nil {
			t.Fatalf("post %s failed: %v", caller, err)
		}
		wantRestartWeb := []string{"--user", "restart", "--no-block", "app_demo_web-blue.service"}
		if cmds := runner.SnapshotCmds(); len(cmds) != 1 || !slices.Equal(cmds[0].Args, wantRestartWeb) {
			t.Fatalf("%s: expected systemctl %v, got %+v", caller, wantRestartWeb, cmds)
		}
	}
}

func TestInternalRejoinNetSkipsWebDuringBlueGreenStaging(t *testing.T) {
	t.Parallel()
	newCLIWithUnits := func(hasLive bool, refCount int, displaced []string, unitFiles ...string) (*cli, *backendtest.Runner) {
		runtimeDir := t.TempDir()
		homeDir := t.TempDir()
		runner := backendtest.NewRunner()
		base := backend.NewRootless(backend.RootlessConfig{RuntimeUID: 1002, HomeDir: homeDir, Runner: runner})
		unitDir := base.Systemd().UnitDir
		if err := os.MkdirAll(unitDir, 0o755); err != nil {
			t.Fatalf("mkdir unitDir: %v", err)
		}
		for _, uf := range unitFiles {
			if err := os.WriteFile(filepath.Join(unitDir, uf), []byte("[Container]\n"), 0o600); err != nil {
				t.Fatalf("write %s: %v", uf, err)
			}
		}
		rb := &rejoinTestBackend{Backend: base, hasLive: hasLive, refCount: refCount, inode: 4026533333, displaced: displaced}
		return &cli{
			stdin:  strings.NewReader(""),
			stdout: io.Discard,
			stderr: io.Discard,
			getenv: func(k string) string {
				if k == "XDG_RUNTIME_DIR" {
					return runtimeDir
				}
				return ""
			},
			backendFactory: func() (backend.Backend, error) { return rb, nil },
			runner:         runner,
		}, runner
	}

	// When both web-blue and web-green are staged on disk (active blue-green deploy),
	// addon/egress/o11y _rejoin-net hooks must skip web-blue in both pre and post phases
	// while still healing non-web siblings like worker-bg.
	for _, caller := range []string{"app_demo_addon-cache.service", "app_demo_egress.service", "app_demo_o11y.service"} {
		c, runner := newCLIWithUnits(true, 4,
			[]string{"app_demo_web-blue.service", "app_demo_worker-bg.service"},
			"app_demo_web-blue.container", "app_demo_web-green.container",
		)
		if err := c.run(t.Context(), []string{"_rejoin-net", "--phase", "post", "--app", "demo", "--exclude", caller}); err != nil {
			t.Fatalf("post %s during blue-green staging failed: %v", caller, err)
		}
		wantPost := []string{"--user", "restart", "--no-block", "app_demo_worker-bg.service"}
		if cmds := runner.SnapshotCmds(); len(cmds) != 1 || !slices.Equal(cmds[0].Args, wantPost) {
			t.Fatalf("post %s during blue-green staging: expected %v, got %+v", caller, wantPost, cmds)
		}

		cPre, runnerPre := newCLIWithUnits(false, 0,
			[]string{"app_demo_web-blue.service", "app_demo_worker-bg.service"},
			"app_demo_web-blue.container", "app_demo_web-green.container",
		)
		if err := cPre.run(t.Context(), []string{"_rejoin-net", "--phase", "pre", "--app", "demo", "--exclude", caller}); err != nil {
			t.Fatalf("pre %s during blue-green staging failed: %v", caller, err)
		}
		wantPre := []string{"--user", "stop", "app_demo_worker-bg.service"}
		if cmds := runnerPre.SnapshotCmds(); len(cmds) != 1 || !slices.Equal(cmds[0].Args, wantPre) {
			t.Fatalf("pre %s during blue-green staging: expected %v, got %+v", caller, wantPre, cmds)
		}
	}

	// When both web-blue and web-green are staged on disk (active blue-green deploy),
	// candidate web-* _rejoin-net hooks must skip ALL displaced siblings (including
	// old-release-only addons, egress, o11y, workers, and live web-blue) so candidate
	// startup never splits the live serving slot from its dependencies before cutover.
	for _, phase := range []struct {
		name     string
		hasLive  bool
		refCount int
	}{
		{name: "pre", hasLive: false, refCount: 0},
		{name: "post", hasLive: true, refCount: 6},
	} {
		cWeb, runnerWeb := newCLIWithUnits(phase.hasLive, phase.refCount,
			[]string{
				"app_demo_web-blue.service",
				"app_demo_addon-cache.service",
				"app_demo_egress.service",
				"app_demo_o11y.service",
				"app_demo_worker-bg.service",
			},
			"app_demo_web-blue.container", "app_demo_web-green.container",
		)
		if err := cWeb.run(t.Context(), []string{"_rejoin-net", "--phase", phase.name, "--app", "demo", "--exclude", "app_demo_web-green.service"}); err != nil {
			t.Fatalf("%s candidate web during blue-green staging failed: %v", phase.name, err)
		}
		if cmds := runnerWeb.SnapshotCmds(); len(cmds) != 0 {
			t.Fatalf("%s candidate web during blue-green staging must skip all displaced siblings, got %+v", phase.name, cmds)
		}
	}

	// Outside blue-green staging (only web-blue on disk), addon-cache still heals displaced web-blue.
	c, runner := newCLIWithUnits(true, 4,
		[]string{"app_demo_web-blue.service"},
		"app_demo_web-blue.container",
	)
	if err := c.run(t.Context(), []string{"_rejoin-net", "--phase", "post", "--app", "demo", "--exclude", "app_demo_addon-cache.service"}); err != nil {
		t.Fatalf("standalone addon post failed: %v", err)
	}
	wantRestartWeb := []string{"--user", "restart", "--no-block", "app_demo_web-blue.service"}
	if cmds := runner.SnapshotCmds(); len(cmds) != 1 || !slices.Equal(cmds[0].Args, wantRestartWeb) {
		t.Fatalf("standalone addon post: expected %v, got %+v", wantRestartWeb, cmds)
	}
}

type blockingRejoinRunner struct {
	entered chan struct{}
	release chan struct{}
	onRun   func(cmd backend.Cmd)
}

func (r *blockingRejoinRunner) Run(_ context.Context, cmd backend.Cmd) (backend.Result, error) {
	if r.onRun != nil {
		r.onRun(cmd)
	}
	if r.entered != nil {
		close(r.entered)
		<-r.release
	}
	return backend.Result{}, nil
}

func TestInternalRejoinNetConcurrentSerialization(t *testing.T) {
	t.Parallel()
	runtimeDir := t.TempDir()
	homeDir := t.TempDir()

	entered := make(chan struct{})
	release := make(chan struct{})
	var mu sync.Mutex
	var events []string
	record := func(ev string) {
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
	}

	r1 := &blockingRejoinRunner{
		entered: entered,
		release: release,
		onRun:   func(_ backend.Cmd) { record("first-start") },
	}
	r2 := &blockingRejoinRunner{
		onRun: func(_ backend.Cmd) { record("second-start") },
	}

	mkCLI := func(r backend.Runner) *cli {
		base := backend.NewRootless(backend.RootlessConfig{RuntimeUID: 1002, HomeDir: homeDir, Runner: r})
		rb := &rejoinTestBackend{Backend: base, hasLive: true, refCount: 4, inode: 4026533333, displaced: []string{"app_demo_addon-cache.service"}}
		return &cli{
			stdin:          strings.NewReader(""),
			stdout:         io.Discard,
			stderr:         io.Discard,
			getenv:         func(k string) string { return map[string]string{"XDG_RUNTIME_DIR": runtimeDir}[k] },
			backendFactory: func() (backend.Backend, error) { return rb, nil },
			runner:         r,
		}
	}

	done1 := make(chan error, 1)
	go func() {
		done1 <- mkCLI(r1).run(t.Context(), []string{"_rejoin-net", "--phase", "post", "--app", "demo", "--exclude", "app_demo_web-blue.service"})
	}()
	<-entered

	done2 := make(chan error, 1)
	go func() {
		done2 <- mkCLI(r2).run(t.Context(), []string{"_rejoin-net", "--phase", "post", "--app", "demo", "--exclude", "app_demo_worker-bg.service"})
	}()

	// While the first invocation holds the per-app flock, the second must stay blocked.
	time.Sleep(40 * time.Millisecond)
	mu.Lock()
	snapshot := slices.Clone(events)
	mu.Unlock()
	if !slices.Equal(snapshot, []string{"first-start"}) {
		t.Fatalf("second _rejoin-net ran concurrently while first held flock: events=%v", snapshot)
	}

	record("first-release")
	close(release)
	if err := <-done1; err != nil {
		t.Fatalf("first _rejoin-net failed: %v", err)
	}
	if err := <-done2; err != nil {
		t.Fatalf("second _rejoin-net failed: %v", err)
	}
	mu.Lock()
	finalEvents := slices.Clone(events)
	mu.Unlock()
	want := []string{"first-start", "first-release", "second-start"}
	if !slices.Equal(finalEvents, want) {
		t.Fatalf("unexpected serialization order: got %v, want %v", finalEvents, want)
	}
}

func TestInternalRejoinNetSIGKILLMidPreRecovery(t *testing.T) {
	t.Parallel()
	runtimeDir := t.TempDir()
	runner := backendtest.NewRunner()
	base := backend.NewRootless(backend.RootlessConfig{RuntimeUID: 1002, HomeDir: t.TempDir(), Runner: runner})
	rb := &rejoinTestBackend{Backend: base, hasLive: false, refCount: 0}
	c := &cli{
		stdin:          strings.NewReader(""),
		stdout:         io.Discard,
		stderr:         io.Discard,
		getenv:         func(k string) string { return map[string]string{"XDG_RUNTIME_DIR": runtimeDir}[k] },
		backendFactory: func() (backend.Backend, error) { return rb, nil },
		runner:         runner,
	}

	// Simulate SIGKILL mid-pre leaving an orphaned demo.units file behind.
	if err := recordEvacuatedUnits(filepath.Join(runtimeDir, "sublet-rejoin"), "demo", []string{"app_demo_addon-cache.service"}); err != nil {
		t.Fatalf("seed orphaned evacuated units: %v", err)
	}

	// A subsequent pre phase merges cleanly without duplicating already-recorded units.
	rb.displaced = []string{"app_demo_addon-cache.service", "app_demo_worker-bg.service"}
	if err := c.run(t.Context(), []string{"_rejoin-net", "--phase", "pre", "--app", "demo", "--exclude", "app_demo_web-blue.service"}); err != nil {
		t.Fatalf("pre after orphaned units failed: %v", err)
	}

	// Post phase recovers both evacuated units once and does not double-restart them.
	rb.hasLive, rb.refCount, rb.inode = true, 4, 4026533444
	rb.displaced = []string{"app_demo_addon-cache.service", "app_demo_worker-bg.service"}
	if err := c.run(t.Context(), []string{"_rejoin-net", "--phase", "post", "--app", "demo", "--exclude", "app_demo_web-blue.service"}); err != nil {
		t.Fatalf("post recovery failed: %v", err)
	}

	cmds := runner.SnapshotCmds()
	wantStart := []string{"--user", "start", "--no-block", "app_demo_addon-cache.service", "app_demo_worker-bg.service"}
	if len(cmds) != 2 || !slices.Equal(cmds[1].Args, wantStart) {
		t.Fatalf("expected single start without duplicate restart; got cmds=%+v", cmds)
	}
	if _, err := os.Stat(filepath.Join(runtimeDir, "sublet-rejoin", "demo.units")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected demo.units to be removed after post recovery, stat err=%v", err)
	}
}

func TestPhase4BuilderScopingStdinBoundsAndBuildFlags(t *testing.T) {
	manifestDir := t.TempDir()
	manifestFile := filepath.Join(manifestDir, "sublet.toml")
	manifestRaw := "app = \"web\"\ndomains = [\"web.example.com\"]\n[web]\nport = 8080\n"
	if err := os.WriteFile(manifestFile, []byte(manifestRaw), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. Spoofed sublet-builder JSON (victim image, empty stage_name, cross-app stage_name) must be rejected.
	spoofCases := []struct {
		name string
		res  build.Result
	}{
		{"victim_image", build.Result{Image: "localhost/sublet-victim:abc1234", StageName: "web_abc1234_1234"}},
		{"empty_stage", build.Result{Image: "localhost/sublet-web:abc1234", StageName: ""}},
		{"victim_stage", build.Result{Image: "localhost/sublet-web:abc1234", StageName: "victim_abc1234_1234"}},
		{"hyphen_prefix_collision", build.Result{Image: "localhost/sublet-web:abc1234", StageName: "web-admin_abc1234_1234"}},
	}
	for _, tc := range spoofCases {
		t.Run("spoof_"+tc.name, func(t *testing.T) {
			c, _, _, _, _ := newTestCLI(t)
			ssh := &fakeSSH{
				onRun: func(_ string, _ string, remoteArgs []string) (backend.Result, error) {
					if len(remoteArgs) >= 2 && remoteArgs[1] == "_build" && !slices.Contains(remoteArgs, "--cleanup-src") {
						b, _ := json.Marshal(tc.res)
						return backend.Result{Stdout: string(b) + "\n"}, nil
					}
					return backend.Result{}, nil
				},
			}
			c.sshFactory = func(int) sshRunner { return ssh }
			if err := c.run(t.Context(), []string{"deploy", "web", "--host", "prod.example.com", "--file", manifestFile, "--tag", "abc1234"}); err == nil {
				t.Fatalf("expected error for spoofed builder response %+v", tc.res)
			}
		})
	}

	// 2. serverDeployCmd must reject cross-app staged image tags and cross-app stage names (including hyphen-prefix sibling).
	for _, args := range [][]string{
		{"_server", "deploy", "--app", "web", "--image", "localhost/sublet-victim:v1", "--stage", "web_v1_1234"},
		{"_server", "deploy", "--app", "web", "--image", "localhost/sublet-web:v1", "--stage", "victim_v1_1234"},
		{"_server", "deploy", "--app", "web", "--image", "localhost/sublet-web:v1", "--stage", "web-admin_v1_1234"},
	} {
		c, baseDir, _, _, _ := newTestCLI(t)
		c.stdin = strings.NewReader(manifestRaw)
		if err := c.run(t.Context(), append(args, "--dir", baseDir)); err == nil {
			t.Fatalf("expected serverDeployCmd to reject %v", args)
		}
	}

	// 3. Oversized stdin must be rejected on _server deploy (> 1 MiB) and registry login (> 64 KiB).
	{
		c, baseDir, _, _, _ := newTestCLI(t)
		c.stdin = strings.NewReader(strings.Repeat("a", maxManifestStdinBytes+10))
		if err := c.run(t.Context(), []string{"_server", "deploy", "--dir", baseDir, "--app", "web"}); err == nil || !strings.Contains(err.Error(), "exceeds maximum size") {
			t.Fatalf("expected oversized manifest error, got: %v", err)
		}
	}
	{
		c, _, _, _, _ := newTestCLI(t)
		c.stdin = strings.NewReader(strings.Repeat("x", maxRegistryPasswordBytes+10))
		if err := c.run(t.Context(), []string{"registry", "login", "--username", "bot", "ghcr.io"}); err == nil || !strings.Contains(err.Error(), "exceeds maximum size") {
			t.Fatalf("expected oversized registry password error, got: %v", err)
		}
	}

	// 4. Invalid --memory / --cpu on _build must be rejected.
	for _, args := range [][]string{
		{"_build", "--app", "web", "--tag", "v1", "--src", manifestDir, "--memory", "2G\nExecStart=/bin/sh"},
		{"_build", "--app", "web", "--tag", "v1", "--src", manifestDir, "--cpu", "invalid"},
	} {
		c, _, _, _, _ := newTestCLI(t)
		if err := c.run(t.Context(), args); err == nil {
			t.Fatalf("expected _build to reject %v", args)
		}
	}
}

func TestPhase2SecretsVisibilityAndCodeOnlyRollbackBoundary(t *testing.T) {
	c, baseDir, runner, stdout, stderr := newTestCLI(t)
	ctx := t.Context()

	manifestDir := t.TempDir()
	manifestFile := filepath.Join(manifestDir, "sublet.toml")
	if err := os.WriteFile(manifestFile, []byte(`
app = "demo"
domains = ["demo.example.com"]
[web]
port = 3000
healthcheck = "/healthz"
`), 0o600); err != nil {
		t.Fatal(err)
	}

	secA, err := secrets.VersionedName("demo", "API_KEY", secrets.NewSecretValue("secret-val-A"))
	if err != nil {
		t.Fatal(err)
	}
	secB, err := secrets.VersionedName("demo", "API_KEY", secrets.NewSecretValue("secret-val-B"))
	if err != nil {
		t.Fatal(err)
	}
	secC, err := secrets.VersionedName("demo", "API_KEY", secrets.NewSecretValue("secret-val-C"))
	if err != nil {
		t.Fatal(err)
	}

	// Stage A and KEEP before first deploy -> secret ls shows staged, status shows pending.
	if err := c.run(ctx, []string{"secret", "set", "--dir", baseDir, "demo", "API_KEY=secret-val-A", "KEEP=keep-v1", "DROP_ME=drop-v1"}); err != nil {
		t.Fatalf("secret set A: %v", err)
	}
	stdout.Reset()
	if err := c.run(ctx, []string{"secret", "ls", "--dir", baseDir, "demo"}); err != nil {
		t.Fatalf("secret ls undeployed: %v", err)
	}
	if !strings.Contains(stdout.String(), "STATE") || !strings.Contains(stdout.String(), "staged") {
		t.Fatalf("expected staged state in undeployed secret ls:\n%s", stdout.String())
	}
	stdout.Reset()
	if err := c.run(ctx, []string{"status", "--dir", baseDir}); err != nil {
		t.Fatalf("status undeployed: %v", err)
	}
	if !strings.Contains(stdout.String(), "SECRETS") || !strings.Contains(stdout.String(), "3 pending") {
		t.Fatalf("expected 3 pending secrets in undeployed status:\n%s", stdout.String())
	}

	// Deploy v1 and v2 with secret A deployed.
	if err := c.run(ctx, []string{"deploy", "--dir", baseDir, "--file", manifestFile, "--image", "ghcr.io/org/demo:v1", "demo"}); err != nil {
		t.Fatalf("deploy v1: %v", err)
	}
	if err := c.run(ctx, []string{"deploy", "--dir", baseDir, "--file", manifestFile, "--image", "ghcr.io/org/demo:v2", "demo"}); err != nil {
		t.Fatalf("deploy v2: %v", err)
	}

	// After deploy: secret ls shows deployed and status omits SECRETS column (0 pending).
	stdout.Reset()
	if err := c.run(ctx, []string{"secret", "ls", "--dir", baseDir, "demo"}); err != nil {
		t.Fatalf("secret ls after deploy: %v", err)
	}
	if strings.Contains(stdout.String(), "staged") || !strings.Contains(stdout.String(), "deployed") {
		t.Fatalf("expected all deployed in secret ls:\n%s", stdout.String())
	}
	stdout.Reset()
	if err := c.run(ctx, []string{"status", "--dir", baseDir}); err != nil {
		t.Fatalf("status after deploy: %v", err)
	}
	if strings.Contains(stdout.String(), "SECRETS") || strings.Contains(stdout.String(), "pending") {
		t.Fatalf("expected no pending secrets hint after deploy:\n%s", stdout.String())
	}

	// Stage B (update API_KEY), add NEW_KEY, unset DROP_ME -> verify all 4 states in secret ls and 3 pending in status.
	if err := c.run(ctx, []string{"secret", "set", "--dir", baseDir, "demo", "API_KEY=secret-val-B", "NEW_KEY=new-v1"}); err != nil {
		t.Fatalf("secret set B: %v", err)
	}
	if err := c.run(ctx, []string{"secret", "unset", "--dir", baseDir, "demo", "DROP_ME"}); err != nil {
		t.Fatalf("secret unset DROP_ME: %v", err)
	}
	stdout.Reset()
	if err := c.run(ctx, []string{"secret", "ls", "--dir", baseDir, "demo"}); err != nil {
		t.Fatalf("secret ls mixed: %v", err)
	}
	lsOut := stdout.String()
	for _, want := range []string{"deployed", "staged (updated)", "staged (removed)", "NEW_KEY"} {
		if !strings.Contains(lsOut, want) {
			t.Fatalf("expected %q in secret ls output:\n%s", want, lsOut)
		}
	}
	stdout.Reset()
	if err := c.run(ctx, []string{"status", "--dir", baseDir}); err != nil {
		t.Fatalf("status mixed: %v", err)
	}
	if !strings.Contains(stdout.String(), "3 pending") {
		t.Fatalf("expected 3 pending in status output:\n%s", stdout.String())
	}

	// (a)+(b) Rollback to v1 while B is staged: runs old image v1 with B, records B in new release's deployed_secrets,
	// and emits an explicit warning naming changed/staged keys without leaking values.
	stdout.Reset()
	stderr.Reset()
	if err := c.run(ctx, []string{"rollback", "--dir", baseDir, "demo"}); err != nil {
		t.Fatalf("rollback: %v", err)
	}
	warnOut := stderr.String()
	if !strings.Contains(warnOut, "warning:") || !strings.Contains(warnOut, "API_KEY") || !strings.Contains(warnOut, "DROP_ME") || !strings.Contains(warnOut, "NEW_KEY") {
		t.Fatalf("expected rollback secret warning naming API_KEY/DROP_ME/NEW_KEY, got stderr=%q", warnOut)
	}
	if strings.Contains(warnOut, "secret-val-B") || strings.Contains(stdout.String(), "secret-val-B") {
		t.Fatalf("secret value leaked during rollback: stdout=%q stderr=%q", stdout.String(), warnOut)
	}

	b, err := c.backendFactory()
	if err != nil {
		t.Fatal(err)
	}
	st, err := statetest.Open(baseDir)
	if err != nil {
		t.Fatal(err)
	}
	metaAfterRB, err := st.LoadMeta("demo")
	if err != nil {
		t.Fatal(err)
	}
	snapAfterRB, _, err := st.LoadRelease("demo", metaAfterRB.ActiveReleaseID)
	_ = st.Close()
	if err != nil {
		t.Fatal(err)
	}
	if snapAfterRB.Image != "ghcr.io/org/demo:v1" {
		t.Fatalf("rolled-back release image = %q, want ghcr.io/org/demo:v1", snapAfterRB.Image)
	}
	if snapAfterRB.DeployedSecrets["API_KEY"] != secB {
		t.Fatalf("rolled-back release deployed_secrets[API_KEY] = %q, want %q", snapAfterRB.DeployedSecrets["API_KEY"], secB)
	}
	unitAfterRB, err := quadlet.ReadTargetUnit(b.Systemd(), quadlet.WebUnitFile("demo", metaAfterRB.ActiveSlot))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(unitAfterRB), "Image=ghcr.io/org/demo:v1") || !strings.Contains(string(unitAfterRB), secB) {
		t.Fatalf("rolled-back unit should run v1 with secB (%s):\n%s", secB, unitAfterRB)
	}

	// (c) Stage C after rollback, then run _prune and boot reconcile:
	// rendered unit must stay on B, active_secrets must keep C, and neither B nor C may be deleted.
	if err := c.run(ctx, []string{"secret", "set", "--dir", baseDir, "demo", "API_KEY=secret-val-C"}); err != nil {
		t.Fatalf("secret set C: %v", err)
	}
	stdout.Reset()
	if err := c.run(ctx, []string{"_prune", "--role", "runtime", "--dir", baseDir}); err != nil {
		t.Fatalf("_prune runtime: %v", err)
	}
	if !runner.HasSecret(secB) {
		t.Fatalf("deployed secret B (%s) was unexpectedly pruned", secB)
	}
	if !runner.HasSecret(secC) {
		t.Fatalf("staged secret C (%s) was unexpectedly pruned", secC)
	}
	if runner.HasSecret(secA) {
		t.Fatalf("historical secret A (%s) should have been pruned under code-only rollback", secA)
	}

	if err := c.run(ctx, []string{"_reconcile", "--phase", "prestart", "--app", "demo", "--dir", baseDir}); err != nil {
		t.Fatalf("_reconcile prestart: %v", err)
	}
	unitAfterReconcile, err := quadlet.ReadTargetUnit(b.Systemd(), quadlet.WebUnitFile("demo", metaAfterRB.ActiveSlot))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(unitAfterReconcile), secB) || strings.Contains(string(unitAfterReconcile), secC) {
		t.Fatalf("boot reconcile must keep rendered unit on B (%s) and not activate staged C (%s):\n%s", secB, secC, unitAfterReconcile)
	}

	st2, err := statetest.Open(baseDir)
	if err != nil {
		t.Fatal(err)
	}
	metaAfterReconcile, err := st2.LoadMeta("demo")
	_ = st2.Close()
	if err != nil {
		t.Fatal(err)
	}
	if metaAfterReconcile.ActiveSecrets["API_KEY"] != secC {
		t.Fatalf("active_secrets[API_KEY] = %q, want staged C (%q)", metaAfterReconcile.ActiveSecrets["API_KEY"], secC)
	}

	// secret ls and status must reflect staged C vs deployed B.
	stdout.Reset()
	if err := c.run(ctx, []string{"secret", "ls", "--dir", baseDir, "demo"}); err != nil {
		t.Fatalf("secret ls after C: %v", err)
	}
	if !strings.Contains(stdout.String(), "staged (updated)") {
		t.Fatalf("expected API_KEY staged (updated) after setting C:\n%s", stdout.String())
	}
	stdout.Reset()
	if err := c.run(ctx, []string{"status", "--dir", baseDir}); err != nil {
		t.Fatalf("status after C: %v", err)
	}
	if !strings.Contains(stdout.String(), "1 pending") {
		t.Fatalf("expected 1 pending secret in status after setting C:\n%s", stdout.String())
	}

	// Unreadable active release: secret ls must fail closed and status must report unknown (never "-" or omitted).
	activeRelPath := filepath.Join(baseDir, "apps", "demo", "releases", metaAfterReconcile.ActiveReleaseID, "release.json")
	if err := os.Remove(activeRelPath); err != nil {
		t.Fatalf("remove active release.json: %v", err)
	}
	stdout.Reset()
	if err := c.run(ctx, []string{"secret", "ls", "--dir", baseDir, "demo"}); err == nil {
		t.Fatalf("expected secret ls to fail closed when active release is unreadable, got stdout:\n%s", stdout.String())
	}
	stdout.Reset()
	if err := c.run(ctx, []string{"status", "--dir", baseDir}); err != nil {
		t.Fatalf("status with unreadable release: %v", err)
	}
	if !strings.Contains(stdout.String(), "SECRETS") || !strings.Contains(stdout.String(), "unknown") {
		t.Fatalf("expected SECRETS=unknown in status when active release is unreadable:\n%s", stdout.String())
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
	err := c.run(ctx, []string{"logs", "--dir", baseDir, "-f", "missing"})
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
		if err := c.run(ctx, []string{"logs", "--dir", baseDir, "--service", tc.service, "demo"}); err != nil {
			t.Fatalf("logs --service %s: %v", tc.service, err)
		}
		if strings.TrimSpace(stdout.String()) != tc.want {
			t.Fatalf("logs --service %s = %q, want %q", tc.service, stdout.String(), tc.want)
		}
	}

	if err := c.run(ctx, []string{"logs", "--dir", baseDir, "--service", "bogus:x", "demo"}); err == nil {
		t.Fatal("expected unsupported role to fail")
	}

	// Verify -f streams appended lines until context cancellation.
	var followBuf syncBuffer
	c.stdout = &followBuf
	fCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	errCh := make(chan error, 1)
	go func() {
		errCh <- c.run(fCtx, []string{"logs", "--dir", baseDir, "--service", "worker:bg", "-f", "demo"})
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

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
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
	if err := c.run(ctx, []string{"releases", "--dir", baseDir, "demo"}); err != nil {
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
	if err := c.run(ctx, []string{"releases", "--dir", baseDir, "--json", "demo"}); err != nil {
		t.Fatalf("releases --json: %v", err)
	}
	var entries []releaseListEntry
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
	if err := c.run(ctx, []string{"maintenance", "--dir", baseDir, "--json", "demo", "on"}); err != nil {
		t.Fatalf("maintenance on: %v", err)
	}
	if got := decode(t); got != (lifecycleResult{App: "demo", Op: "maintenance_on", MetaSaved: true}) {
		t.Fatalf("maintenance on json = %+v", got)
	}

	// maintenance off --json
	stdout.Reset()
	if err := c.run(ctx, []string{"maintenance", "--dir", baseDir, "--json", "demo", "off"}); err != nil {
		t.Fatalf("maintenance off: %v", err)
	}
	if got := decode(t); got != (lifecycleResult{App: "demo", Op: "maintenance_off", MetaSaved: true}) {
		t.Fatalf("maintenance off json = %+v", got)
	}

	// stop --json
	stdout.Reset()
	if err := c.run(ctx, []string{"stop", "--dir", baseDir, "--json", "demo"}); err != nil {
		t.Fatalf("stop: %v", err)
	}
	if got := decode(t); got != (lifecycleResult{App: "demo", Op: "stop", MetaSaved: true}) {
		t.Fatalf("stop json = %+v", got)
	}

	// maintenance on --json while stopped -> non-zero error + JSON with meta_saved=false
	stdout.Reset()
	if err := c.run(ctx, []string{"maintenance", "--dir", baseDir, "--json", "demo", "on"}); err == nil {
		t.Fatal("expected error enabling maintenance on stopped app")
	}
	if got := decode(t); got != (lifecycleResult{App: "demo", Op: "maintenance_on"}) {
		t.Fatalf("maintenance on while stopped json = %+v", got)
	}

	// start --json
	stdout.Reset()
	if err := c.run(ctx, []string{"start", "--dir", baseDir, "--json", "demo"}); err != nil {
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
	if err := c.run(ctx, []string{"maintenance", "--dir", baseDir, "--json", "demo", "on"}); !errors.Is(err, state.ErrAppPurging) {
		t.Fatalf("expected ErrAppPurging, got %v", err)
	}
	if got := decode(t); got != (lifecycleResult{App: "demo", Op: "maintenance_on", PurgingRejected: true}) {
		t.Fatalf("purging maintenance json = %+v", got)
	}
}
