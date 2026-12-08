package deploy

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/manifest"
	"github.com/benalbrecht/sublet/internal/quadlet"
)

func TestAddonHealthcheckRetriesOrderAndStart(t *testing.T) {
	rt := roundTripFunc(func(_ *http.Request) (*http.Response, error) {
		return httpResp(http.StatusOK), nil
	})
	fr := &fakeRunner{secrets: map[string]struct{}{}}
	eng, _, _ := newTestEngine(t, fr, rt)
	eng.PollInterval = 5 * time.Millisecond

	var attempts atomic.Int32
	var events []string
	eng.Runner = runnerFunc(func(ctx context.Context, cmd backend.Cmd) (backend.Result, error) {
		if cmd.Name == "podman" && len(cmd.Args) > 0 && cmd.Args[0] == "exec" {
			n := attempts.Add(1)
			events = append(events, "exec")
			switch n {
			case 1:
				return backend.Result{Stderr: "Error: container not running"}, errors.New("exit status 125")
			case 2:
				return backend.Result{Stderr: "pg_isready: no response"}, errors.New("exit status 2")
			default:
				return backend.Result{Stdout: "accepting connections"}, nil
			}
		}
		if cmd.Name == "systemd-run" && slices.Contains(cmd.Args, "podman") {
			events = append(events, "release")
		}
		if cmd.Name == "systemctl" && (slices.Contains(cmd.Args, "start") || slices.Contains(cmd.Args, "restart")) && slices.Contains(cmd.Args, quadlet.WebServiceName("hcapp", "blue")) {
			events = append(events, "web-start")
		}
		return fr.Run(ctx, cmd)
	})

	raw := []byte(`
app = "hcapp"
[deploy]
deploy_timeout = "2s"
release = ["migrate"]
[[routes]]
port = 8080
domains = ["hcapp.example.com"]
[web]
[addons.db]
image = "docker.io/library/postgres:16-alpine"
healthcheck = ["pg_isready", "-h", "127.0.0.1", "-U", "postgres"]
`)
	if _, err := eng.Deploy(t.Context(), Request{
		ManifestRaw: raw,
		Image:       "localhost/sublet-hcapp:v1",
		LocalImage:  true,
	}); err != nil {
		t.Fatalf("deploy with addon healthcheck failed: %v", err)
	}
	if attempts.Load() != 3 {
		t.Fatalf("expected 3 healthcheck attempts, got %d", attempts.Load())
	}
	// Verify all 3 exec probes completed before release hook and web start.
	wantOrder := []string{"exec", "exec", "exec", "release", "web-start"}
	if !slices.Equal(events, wantOrder) {
		t.Fatalf("event order = %v, want %v", events, wantOrder)
	}

	// Verify Engine.Start also polls addon healthcheck before starting web.
	if err := eng.Stop(t.Context(), "hcapp"); err != nil {
		t.Fatalf("Stop failed: %v", err)
	}
	attempts.Store(0)
	events = nil
	if err := eng.Start(t.Context(), "hcapp"); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	if !slices.Equal(events, []string{"exec", "exec", "exec", "web-start"}) {
		t.Fatalf("Start event order = %v, want [exec exec exec web-start]", events)
	}
}

func TestAddonHealthcheckFastFailDiagnosticsAndTelemetryParity(t *testing.T) {
	rt := roundTripFunc(func(_ *http.Request) (*http.Response, error) {
		return httpResp(http.StatusOK), nil
	})
	fr := &fakeRunner{secrets: map[string]struct{}{}}
	eng, unitDir, _ := newTestEngine(t, fr, rt)
	eng.PollInterval = 5 * time.Millisecond

	raw := []byte(`
app = "hcfail"
[deploy]
deploy_timeout = "2s"
[[routes]]
port = 8080
domains = ["hcfail.example.com"]
[web]
[addons.db]
image = "docker.io/library/postgres:16-alpine"
healthcheck = ["pg_isready", "-h", "127.0.0.1", "-U", "postgres"]
`)

	t.Run("fast_fails_when_unit_enters_failed_state", func(t *testing.T) {
		var execCalls atomic.Int32
		eng.Runner = runnerFunc(func(ctx context.Context, cmd backend.Cmd) (backend.Result, error) {
			if cmd.Name == "systemctl" && slices.Contains(cmd.Args, "show") && slices.Contains(cmd.Args, quadlet.AddonServiceName("hcfail", "db")) {
				return backend.Result{Stdout: "ActiveState=failed\nSubState=failed\nResult=exit-code\nExecMainStatus=1\n"}, nil
			}
			if cmd.Name == "podman" && len(cmd.Args) > 0 && cmd.Args[0] == "exec" {
				execCalls.Add(1)
				return backend.Result{Stderr: "raw-probe-stderr\x07secret"}, errors.New("exit status 1")
			}
			return fr.Run(ctx, cmd)
		})
		res, err := eng.Deploy(t.Context(), Request{
			ManifestRaw: raw,
			Image:       "localhost/sublet-hcfail:v1",
			LocalImage:  true,
		})
		if err == nil {
			t.Fatal("expected deploy to fail when addon unit is failed")
		}
		if execCalls.Load() != 0 {
			t.Fatalf("expected fast-fail before exec probe, got %d exec calls", execCalls.Load())
		}
		if res.Event.ErrorStage != "addons" {
			t.Fatalf("Event.ErrorStage = %q, want addons", res.Event.ErrorStage)
		}
		if _, statErr := os.Stat(filepath.Join(unitDir, quadlet.AddonUnitFile("hcfail", "db"))); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("expected addon unit restored/removed on failure, stat err=%v", statErr)
		}
	})

	t.Run("timeout_captures_filtered_logs_and_keeps_telemetry_summary_clean", func(t *testing.T) {
		fr2 := &fakeRunner{secrets: map[string]struct{}{}}
		eng2, _, _ := newTestEngine(t, fr2, rt)
		eng2.PollInterval = 10 * time.Millisecond

		// Write both stale (old timestamp) and fresh (future timestamp) lines to addon-db.log.
		logPath, err := eng2.Telemetry.EnsureAppLogFile("hctime", "addon-db.log")
		if err != nil {
			t.Fatal(err)
		}
		staleTS := time.Now().Add(-10 * time.Minute).UTC().Format(time.RFC3339Nano)
		freshTS := time.Now().Add(5 * time.Second).UTC().Format(time.RFC3339Nano)
		logData := staleTS + " stdout F stale-addon-line\n" + freshTS + " stderr F fresh-addon-error\n"
		if err := os.WriteFile(logPath, []byte(logData), 0o640); err != nil {
			t.Fatal(err)
		}

		var observedDeadline time.Duration
		eng2.Runner = runnerFunc(func(ctx context.Context, cmd backend.Cmd) (backend.Result, error) {
			if cmd.Name == "podman" && len(cmd.Args) > 0 && cmd.Args[0] == "exec" {
				if dl, ok := ctx.Deadline(); ok {
					observedDeadline = time.Until(dl)
				}
				return backend.Result{Stderr: "probe-failure-\x1b[31mred\x07"}, errors.New("exit status 2")
			}
			return fr2.Run(ctx, cmd)
		})

		rawTimeout := []byte(`
app = "hctime"
[deploy]
deploy_timeout = "120ms"
[[routes]]
port = 8080
domains = ["hctime.example.com"]
[web]
[addons.db]
image = "docker.io/library/postgres:16-alpine"
healthcheck = "pg_isready -h 127.0.0.1 -U postgres"
`)
		res, err := eng2.Deploy(t.Context(), Request{
			ManifestRaw: rawTimeout,
			Image:       "localhost/sublet-hctime:v1",
			LocalImage:  true,
		})
		if err == nil {
			t.Fatal("expected timeout failure")
		}
		if observedDeadline <= 0 || observedDeadline > addonProbeAttemptTimeout {
			t.Fatalf("expected per-attempt deadline <= %s, got %s", addonProbeAttemptTimeout, observedDeadline)
		}
		ce, ok := errors.AsType[*CandidateFailureError](err)
		if !ok {
			t.Fatalf("expected *CandidateFailureError, got %T: %v", err, err)
		}
		// TelemetrySummary and Result.Event.Error must NOT contain raw probe stderr or log tails.
		if strings.Contains(ce.TelemetrySummary(), "probe-failure") || strings.Contains(ce.TelemetrySummary(), "fresh-addon-error") {
			t.Fatalf("TelemetrySummary leaked raw probe/log output: %q", ce.TelemetrySummary())
		}
		if res.Event.Error != ce.TelemetrySummary() {
			t.Fatalf("Event.Error = %q, want TelemetrySummary %q", res.Event.Error, ce.TelemetrySummary())
		}
		// Detail must carry sanitized probe output (no ESC/BEL control chars) and fresh log (not stale).
		if strings.ContainsAny(ce.Detail, "\x1b\x07") {
			t.Fatalf("Detail contains raw control chars: %q", ce.Detail)
		}
		if !strings.Contains(ce.Detail, "probe-failure-[31mred") {
			t.Fatalf("Detail missing sanitized probe output: %q", ce.Detail)
		}
		if !strings.Contains(ce.Detail, "fresh-addon-error") {
			t.Fatalf("Detail missing fresh addon log line: %q", ce.Detail)
		}
		if strings.Contains(ce.Detail, "stale-addon-line") {
			t.Fatalf("Detail included stale log line before addonStartAt: %q", ce.Detail)
		}
	})
}

func TestAddonHealthcheckSharedBudgetAcrossMultipleAddons(t *testing.T) {
	rt := roundTripFunc(func(_ *http.Request) (*http.Response, error) {
		return httpResp(http.StatusOK), nil
	})
	fr := &fakeRunner{secrets: map[string]struct{}{}}
	eng, _, _ := newTestEngine(t, fr, rt)
	eng.PollInterval = 10 * time.Millisecond

	start := time.Now()
	eng.Runner = runnerFunc(func(ctx context.Context, cmd backend.Cmd) (backend.Result, error) {
		if cmd.Name == "podman" && len(cmd.Args) > 0 && cmd.Args[0] == "exec" {
			return backend.Result{Stderr: "not ready"}, errors.New("exit status 1")
		}
		return fr.Run(ctx, cmd)
	})
	m, err := manifest.Parse([]byte(`
app = "hcshared"
[deploy]
deploy_timeout = "150ms"
[[routes]]
port = 8080
domains = ["hcshared.example.com"]
[web]
[addons.a]
image = "docker.io/library/alpine:3.21"
healthcheck = ["false"]
[addons.b]
image = "docker.io/library/alpine:3.21"
healthcheck = ["false"]
`))
	if err != nil {
		t.Fatal(err)
	}
	err = eng.waitForAddonHealthchecks(t.Context(), eng.Backend.Systemd(), m, start)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected shared timeout failure")
	}
	if elapsed > 600*time.Millisecond {
		t.Fatalf("shared budget took too long (%s); expected ~150ms single shared timeout", elapsed)
	}
}
