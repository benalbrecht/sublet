package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/backend/backendtest"
	"github.com/benalbrecht/sublet/internal/doctor"
	"github.com/benalbrecht/sublet/internal/state/statetest"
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
	workDir := t.TempDir()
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
		gitSHADetector:   func(context.Context, string) string { return "abc1234" },
		homeDir:          func() (string, error) { return homeDir, nil },
		getwd:            func() (string, error) { return workDir, nil },
		goos:             "linux",
		egressConfigPath: filepath.Join(baseDir, "egress.toml"),
		httpClient:       &http.Client{Transport: okRoundTripper{}},
		cutoverDelay:     -1,
	}
	return c, baseDir, runner, &stdout, &stderr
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

	// Remote login/logout passes SUBLET_NO_REMOTE=1 + SUBLET_CLI_PROTOCOL=1 and returns errors on logout failure.
	ssh := &fakeSSH{}
	c.sshFactory = func(int) sshRunner { return ssh }
	c.stdin = strings.NewReader(pw + "\n")
	if err := c.run(ctx, []string{"registry", "login", "--host", "srv.example.com", "--username", "octocat", "ghcr.io"}); err != nil {
		t.Fatalf("remote registry login: %v", err)
	}
	if len(ssh.calls) != 2 || !slices.Contains(ssh.calls[0].args, "SUBLET_NO_REMOTE=1") || !slices.Contains(ssh.calls[0].args, "SUBLET_CLI_PROTOCOL=1") {
		t.Fatalf("expected SUBLET_NO_REMOTE=1 and SUBLET_CLI_PROTOCOL=1 in remote registry login calls, got %+v", ssh.calls)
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

	// --version and -v print `sublet <version>` and return nil; `version` subcommand is dropped.
	for _, argv := range [][]string{{"--version"}, {"-v"}} {
		stdout.Reset()
		if err := c.run(ctx, argv); err != nil {
			t.Fatalf("%v failed: %v", argv, err)
		}
		if got := strings.TrimSpace(stdout.String()); got != "sublet "+version {
			t.Fatalf("%v output = %q, want %q", argv, got, "sublet "+version)
		}
	}
	if err := c.run(ctx, []string{"version"}); err == nil {
		t.Fatal("expected dropped `version` subcommand to fail")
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
