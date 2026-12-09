package deploy

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/benalbrecht/sublet/internal/backend"
)

type scriptRunner struct {
	fn   func(cmd backend.Cmd) (backend.Result, error)
	cmds []string
}

func (r *scriptRunner) Run(_ context.Context, cmd backend.Cmd) (backend.Result, error) {
	r.cmds = append(r.cmds, cmd.Name+" "+strings.Join(cmd.Args, " "))
	return r.fn(cmd)
}

func newRetryTestEngine(r backend.Runner) *Engine {
	return &Engine{
		Runner:       r,
		PollInterval: 1 * time.Millisecond,
	}
}

func testSystemdTarget() backend.SystemdTarget {
	return backend.SystemdTarget{UserMode: true}
}

func TestResetAndStart_ReexecDisconnectJoinsActivatingUnit(t *testing.T) {
	var startCalls, restartCalls int
	r := &scriptRunner{
		fn: func(cmd backend.Cmd) (backend.Result, error) {
			if cmd.Name == "systemctl" && slices.Contains(cmd.Args, "restart") {
				restartCalls++
				return backend.Result{}, errors.New("systemctl [--user restart app_demo_web-blue.service] failed: exit status 1 (stderr: D-Bus connection terminated while waiting for jobs.\nFailed to wait for response: Connection reset by peer)")
			}
			if cmd.Name == "systemctl" && slices.Contains(cmd.Args, "show") {
				return backend.Result{
					Stdout: "ActiveState=activating\nSubState=start\nResult=success\nExecMainStatus=0\nNRestarts=0\n",
				}, nil
			}
			if cmd.Name == "systemctl" && slices.Contains(cmd.Args, "start") {
				startCalls++
				return backend.Result{}, nil
			}
			return backend.Result{}, nil
		},
	}

	eng := newRetryTestEngine(r)
	if err := eng.resetAndStart(t.Context(), testSystemdTarget(), "restart", "app_demo_web-blue.service"); err != nil {
		t.Fatalf("resetAndStart failed: %v", err)
	}
	if restartCalls != 1 {
		t.Fatalf("expected 1 restart call, got %d (cmds=%v)", restartCalls, r.cmds)
	}
	if startCalls != 1 {
		t.Fatalf("expected 1 start join call, got %d (cmds=%v)", startCalls, r.cmds)
	}
}

func TestResetAndStart_ReexecDisconnectActivatingCompletesDuringBackoff(t *testing.T) {
	var showCalls, startCalls, restartCalls int
	r := &scriptRunner{
		fn: func(cmd backend.Cmd) (backend.Result, error) {
			if cmd.Name == "systemctl" && slices.Contains(cmd.Args, "restart") {
				restartCalls++
				return backend.Result{}, errors.New("D-Bus connection terminated while waiting for jobs")
			}
			if cmd.Name == "systemctl" && slices.Contains(cmd.Args, "show") {
				showCalls++
				if showCalls == 1 {
					return backend.Result{
						Stdout: "ActiveState=activating\nSubState=start\nResult=success\nExecMainStatus=0\nNRestarts=0\n",
					}, nil
				}
				return backend.Result{
					Stdout: "ActiveState=active\nSubState=running\nResult=success\nExecMainStatus=0\nNRestarts=0\n",
				}, nil
			}
			if cmd.Name == "systemctl" && slices.Contains(cmd.Args, "start") {
				startCalls++
				return backend.Result{}, nil
			}
			return backend.Result{}, nil
		},
	}

	eng := newRetryTestEngine(r)
	if err := eng.resetAndStart(t.Context(), testSystemdTarget(), "restart", "app_demo_web-blue.service"); err != nil {
		t.Fatalf("resetAndStart failed: %v", err)
	}
	if restartCalls != 1 || startCalls != 0 {
		t.Fatalf("expected 1 restart and 0 extra start/restart once activating unit became active; got restart=%d start=%d", restartCalls, startCalls)
	}
}

func TestResetAndStart_ReexecDisconnectActiveReissuesRestart(t *testing.T) {
	var restartCalls, startCalls int
	r := &scriptRunner{
		fn: func(cmd backend.Cmd) (backend.Result, error) {
			if cmd.Name == "systemctl" && slices.Contains(cmd.Args, "restart") {
				restartCalls++
				if restartCalls == 1 {
					return backend.Result{}, errors.New("Failed to wait for response: Connection reset by peer")
				}
				return backend.Result{}, nil
			}
			if cmd.Name == "systemctl" && slices.Contains(cmd.Args, "show") {
				// Unit still active/running (could be stale pre-existing container if
				// reexec dropped the connection before systemd queued the restart).
				return backend.Result{
					Stdout: "ActiveState=active\nSubState=running\nResult=success\nExecMainStatus=0\nNRestarts=0\n",
				}, nil
			}
			if cmd.Name == "systemctl" && slices.Contains(cmd.Args, "start") {
				startCalls++
				return backend.Result{}, nil
			}
			return backend.Result{}, nil
		},
	}

	eng := newRetryTestEngine(r)
	if err := eng.resetAndStart(t.Context(), testSystemdTarget(), "restart", "app_demo_web-blue.service"); err != nil {
		t.Fatalf("resetAndStart failed: %v", err)
	}
	if restartCalls != 2 || startCalls != 0 {
		t.Fatalf("expected restart to be re-issued (never silently accept active unit); got restart=%d start=%d", restartCalls, startCalls)
	}
}

func TestResetAndStart_ReexecDisconnectActivatingFailsDuringBackoff(t *testing.T) {
	var showCalls, restartCalls, startCalls int
	r := &scriptRunner{
		fn: func(cmd backend.Cmd) (backend.Result, error) {
			if cmd.Name == "systemctl" && slices.Contains(cmd.Args, "restart") {
				restartCalls++
				return backend.Result{}, errors.New("D-Bus connection terminated while waiting for jobs")
			}
			if cmd.Name == "systemctl" && slices.Contains(cmd.Args, "show") {
				showCalls++
				if showCalls == 1 {
					return backend.Result{
						Stdout: "ActiveState=activating\nSubState=start\nResult=success\nExecMainStatus=0\nNRestarts=0\n",
					}, nil
				}
				return backend.Result{
					Stdout: "ActiveState=failed\nSubState=failed\nResult=exit-code\nExecMainStatus=1\nNRestarts=0\n",
				}, nil
			}
			if cmd.Name == "systemctl" && slices.Contains(cmd.Args, "start") {
				startCalls++
				return backend.Result{}, nil
			}
			return backend.Result{}, nil
		},
	}

	eng := newRetryTestEngine(r)
	if err := eng.resetAndStart(t.Context(), testSystemdTarget(), "restart", "app_demo_web-blue.service"); err == nil {
		t.Fatal("expected error when activating unit failed during reexec backoff")
	}
	if restartCalls != 1 || startCalls != 0 {
		t.Fatalf("expected no extra restart/start after failed transition; got restart=%d start=%d", restartCalls, startCalls)
	}
}

func TestResetAndStart_StructuredActivatingJoinsWithoutDisconnectString(t *testing.T) {
	var startCalls int
	r := &scriptRunner{
		fn: func(cmd backend.Cmd) (backend.Result, error) {
			if cmd.Name == "systemctl" && slices.Contains(cmd.Args, "restart") {
				return backend.Result{}, errors.New("exit status 1 (generic localized error)")
			}
			if cmd.Name == "systemctl" && slices.Contains(cmd.Args, "show") {
				return backend.Result{
					Stdout: "ActiveState=activating\nSubState=start-pre\nResult=success\nExecMainStatus=0\nNRestarts=0\n",
				}, nil
			}
			if cmd.Name == "systemctl" && slices.Contains(cmd.Args, "start") {
				startCalls++
				return backend.Result{}, nil
			}
			return backend.Result{}, nil
		},
	}

	eng := newRetryTestEngine(r)
	if err := eng.resetAndStart(t.Context(), testSystemdTarget(), "restart", "app_demo_web-blue.service"); err != nil {
		t.Fatalf("resetAndStart failed: %v", err)
	}
	if startCalls != 1 {
		t.Fatalf("expected structured activating state to trigger 1 start join, got %d", startCalls)
	}
}

func TestResetAndStart_Exit126RetriesOnce(t *testing.T) {
	var restartCalls, resetCalls int
	r := &scriptRunner{
		fn: func(cmd backend.Cmd) (backend.Result, error) {
			if cmd.Name == "systemctl" && slices.Contains(cmd.Args, "reset-failed") {
				resetCalls++
				return backend.Result{}, nil
			}
			if cmd.Name == "systemctl" && slices.Contains(cmd.Args, "restart") {
				restartCalls++
				if restartCalls == 1 {
					return backend.Result{}, errors.New("systemctl restart failed: control process exited with error code")
				}
				return backend.Result{}, nil
			}
			if cmd.Name == "systemctl" && slices.Contains(cmd.Args, "show") {
				return backend.Result{
					Stdout: "ActiveState=activating\nSubState=auto-restart\nResult=exit-code\nExecMainStatus=126\nNRestarts=0\n",
				}, nil
			}
			return backend.Result{}, nil
		},
	}

	eng := newRetryTestEngine(r)
	if err := eng.resetAndStart(t.Context(), testSystemdTarget(), "restart", "app_demo_web-green.service"); err != nil {
		t.Fatalf("resetAndStart should succeed on exit=126 retry: %v", err)
	}
	if restartCalls != 2 || resetCalls != 2 {
		t.Fatalf("expected 2 restart and 2 reset-failed calls, got restart=%d reset=%d", restartCalls, resetCalls)
	}
}

func TestResetAndStart_Exit126CapsAtOneRetry(t *testing.T) {
	var restartCalls int
	r := &scriptRunner{
		fn: func(cmd backend.Cmd) (backend.Result, error) {
			if cmd.Name == "systemctl" && slices.Contains(cmd.Args, "restart") {
				restartCalls++
				return backend.Result{}, errors.New("Job failed")
			}
			if cmd.Name == "systemctl" && slices.Contains(cmd.Args, "show") {
				return backend.Result{
					Stdout: "ActiveState=activating\nSubState=auto-restart\nResult=exit-code\nExecMainStatus=126\nNRestarts=0\n",
				}, nil
			}
			return backend.Result{}, nil
		},
	}

	eng := newRetryTestEngine(r)
	if err := eng.resetAndStart(t.Context(), testSystemdTarget(), "restart", "app_demo_web-green.service"); err == nil {
		t.Fatal("expected persistent exit=126 to fail after 1 retry")
	}
	if restartCalls != 2 {
		t.Fatalf("expected exactly 2 restart attempts (initial + 1 retry), got %d", restartCalls)
	}
}

func TestResetAndStart_Non126ExitDoesNotRetry(t *testing.T) {
	var restartCalls int
	r := &scriptRunner{
		fn: func(cmd backend.Cmd) (backend.Result, error) {
			if cmd.Name == "systemctl" && slices.Contains(cmd.Args, "restart") {
				restartCalls++
				return backend.Result{}, errors.New("Job failed")
			}
			if cmd.Name == "systemctl" && slices.Contains(cmd.Args, "show") {
				return backend.Result{
					Stdout: "ActiveState=activating\nSubState=auto-restart\nResult=exit-code\nExecMainStatus=1\nNRestarts=0\n",
				}, nil
			}
			return backend.Result{}, nil
		},
	}

	eng := newRetryTestEngine(r)
	if err := eng.resetAndStart(t.Context(), testSystemdTarget(), "restart", "app_demo_web-green.service"); err == nil {
		t.Fatal("expected exit=1 to fail without retry")
	}
	if restartCalls != 1 {
		t.Fatalf("expected 1 restart attempt for exit=1, got %d", restartCalls)
	}
}

func TestDaemonReload_RetriesOnReexecDisconnect(t *testing.T) {
	var calls int
	r := &scriptRunner{
		fn: func(_ backend.Cmd) (backend.Result, error) {
			calls++
			switch calls {
			case 1:
				return backend.Result{}, errors.New("Failed to wait for response: Connection reset by peer")
			case 2:
				return backend.Result{}, errors.New("Failed to connect to user scope bus via local transport: Connection refused")
			default:
				return backend.Result{}, nil
			}
		},
	}

	eng := newRetryTestEngine(r)
	if err := eng.daemonReload(t.Context(), testSystemdTarget()); err != nil {
		t.Fatalf("daemonReload should retry on reexec disconnect: %v", err)
	}
	if calls != 3 {
		t.Fatalf("expected 3 daemon-reload calls (ECONNRESET + ECONNREFUSED + ok), got %d", calls)
	}

	// Non-disconnect errors must not retry.
	calls = 0
	r.fn = func(_ backend.Cmd) (backend.Result, error) {
		calls++
		return backend.Result{}, errors.New("Failed to connect to bus: No medium found")
	}
	if err := eng.daemonReload(t.Context(), testSystemdTarget()); err == nil {
		t.Fatal("expected non-disconnect error to fail")
	}
	if calls != 1 {
		t.Fatalf("expected 1 daemon-reload call on non-disconnect error, got %d", calls)
	}
}

func TestStopUnitFilesOrdered_ReexecDisconnectRetries(t *testing.T) {
	t.Parallel()
	disconnectErrs := []string{
		"Failed to stop app_demo_web-blue.service: D-Bus connection terminated",
		"Failed to stop app_demo_web-blue.service: Connection reset by peer",
		"Failed to stop app_demo_web-blue.service: Transport endpoint is not connected",
	}
	for _, errMsg := range disconnectErrs {
		t.Run(errMsg, func(t *testing.T) {
			t.Parallel()
			var stopCalls int
			r := &scriptRunner{
				fn: func(cmd backend.Cmd) (backend.Result, error) {
					if cmd.Name == "systemctl" && slices.Contains(cmd.Args, "stop") {
						stopCalls++
						if stopCalls == 1 {
							return backend.Result{}, errors.New(errMsg)
						}
					}
					return backend.Result{}, nil
				},
			}
			eng := newRetryTestEngine(r)
			failed, err := eng.stopUnitFilesOrdered(t.Context(), testSystemdTarget(), []string{"app_demo_web-blue.container"}, 0)
			if err != nil || len(failed) != 0 {
				t.Fatalf("stopUnitFilesOrdered(%q) = (%v, %v), want nil", errMsg, failed, err)
			}
			if stopCalls != 2 {
				t.Fatalf("stopCalls = %d, want 2 (initial + 1 retry)", stopCalls)
			}
		})
	}
}

func TestStopUnitFilesOrdered_FailsClosedOnPersistentBusRefusal(t *testing.T) {
	t.Parallel()
	var stopCalls int
	r := &scriptRunner{
		fn: func(cmd backend.Cmd) (backend.Result, error) {
			if cmd.Name == "systemctl" && slices.Contains(cmd.Args, "stop") {
				stopCalls++
				return backend.Result{}, errors.New("Failed to connect to user scope bus via local transport: Connection refused")
			}
			return backend.Result{}, nil
		},
	}
	eng := newRetryTestEngine(r)
	failed, err := eng.stopUnitFilesOrdered(t.Context(), testSystemdTarget(), []string{"app_demo_web-blue.container"}, 0)
	if err == nil {
		t.Fatal("expected stopUnitFilesOrdered to fail closed on persistent bus refusal")
	}
	if !slices.Equal(failed, []string{"app_demo_web-blue.container"}) {
		t.Fatalf("failed = %v, want [app_demo_web-blue.container]", failed)
	}
	if stopCalls != 4 {
		t.Fatalf("stopCalls = %d, want 4 (initial + 3 retries)", stopCalls)
	}
}

func TestEnsureBootReconciledAndCronEnable_ReexecDisconnectRetries(t *testing.T) {
	t.Parallel()
	var reconcileCalls, cronCalls int
	r := &scriptRunner{
		fn: func(cmd backend.Cmd) (backend.Result, error) {
			if cmd.Name == "systemctl" && slices.Contains(cmd.Args, "sublet-reconcile@demo.service") {
				reconcileCalls++
				if reconcileCalls == 1 {
					return backend.Result{}, errors.New("Failed to start sublet-reconcile@demo.service: Transport endpoint is not connected")
				}
			}
			if cmd.Name == "systemctl" && slices.Contains(cmd.Args, "enable") && slices.Contains(cmd.Args, "--now") {
				cronCalls++
				if cronCalls == 1 {
					return backend.Result{}, errors.New("Failed to enable unit: D-Bus connection terminated")
				}
			}
			return backend.Result{}, nil
		},
	}
	eng := newRetryTestEngine(r)
	eng.Backend = backend.NewRootless(backend.RootlessConfig{RuntimeUID: 1002, HomeDir: t.TempDir()})
	if err := eng.ensureBootReconciled(t.Context(), "demo"); err != nil {
		t.Fatalf("ensureBootReconciled should retry on ENOTCONN: %v", err)
	}
	if reconcileCalls != 2 {
		t.Fatalf("reconcileCalls = %d, want 2", reconcileCalls)
	}
	if err := eng.startWorkersAndCron(t.Context(), testSystemdTarget(), "demo", nil, []string{"cleanup"}, "start"); err != nil {
		t.Fatalf("startWorkersAndCron cron enable should retry on D-Bus disconnect: %v", err)
	}
	if cronCalls != 2 {
		t.Fatalf("cronCalls = %d, want 2", cronCalls)
	}
}
