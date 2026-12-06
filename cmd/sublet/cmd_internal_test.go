package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"io"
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
)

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
