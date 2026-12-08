package deploy

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/quadlet"
	"github.com/benalbrecht/sublet/internal/state"
)

func TestCandidateCrashLoopFailsFastWithRedactedTelemetryAndVolumeHint(t *testing.T) {
	fr := &fakeRunner{}
	fr.respondTo = func(cmd backend.Cmd) (backend.Result, bool) {
		if cmd.Name == "systemctl" && len(cmd.Args) >= 2 && cmd.Args[1] == "show" {
			return backend.Result{
				Stdout: "ActiveState=activating\nSubState=auto-restart\nResult=exit-code\nExecMainStatus=13\nNRestarts=2\n",
			}, true
		}
		return backend.Result{}, false
	}
	rt := roundTripFunc(func(_ *http.Request) (*http.Response, error) {
		return nil, errors.New("connection refused")
	})

	eng, _, _ := newTestEngine(t, fr, rt)
	eng.Store.SubIDProvider = func() (int, int, bool) { return 1000000, 1000000, true }
	// Simulate an existing volume owned by host UID 1000000 (container root) while image runs as UID 1000 (expects 1001000).
	eng.StatOwner = func(string) (uint32, uint32, bool) { return 1000000, 1000000, true }

	manifestRaw := []byte(`
app = "crashapp"
[deploy]
deploy_timeout = "10s"
[[routes]]
port = 3000
domains = ["crashapp.example.com"]
[web]
healthcheck = "/healthz"
volumes = ["uploads:/app/uploads"]
`)
	// Pre-write a container log containing a sensitive string to verify CLI gets it while deploys.jsonl does NOT.
	logPath, err := eng.Telemetry.EnsureAppLogFile("crashapp", "web-blue.log")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(logPath, []byte("EACCES: /app/uploads/db.sqlite DATABASE_URL=postgres://secret:pw@host/db\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	_, err = eng.Deploy(t.Context(), Request{
		ManifestRaw: manifestRaw,
		Image:       "localhost/sublet-crashapp:v1",
		ImageUID:    1000,
		ImageGID:    1000,
	})
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected deploy to fail on crash loop")
	}
	if elapsed > 2*time.Second {
		t.Fatalf("expected crash-loop fail-fast well below 10s deploy_timeout, took %s", elapsed)
	}
	// CLI error must contain crash-loop reason, volume ownership hint with exact -1 formula (1001000), and recent logs.
	msg := err.Error()
	if !strings.Contains(msg, "crash-looping (2 restarts") {
		t.Fatalf("expected crash-loop reason in error, got:\n%s", msg)
	}
	if !strings.Contains(msg, "expects host 1001000:1001000") || !strings.Contains(msg, "uploads:/app/uploads:uid=1000,gid=1000") {
		t.Fatalf("expected exact volume owner mismatch hint, got:\n%s", msg)
	}
	if !strings.Contains(msg, "recent logs (app_crashapp_web-blue.service)") {
		t.Fatalf("expected trailing container logs in CLI error, got:\n%s", msg)
	}

	// Telemetry deploys.jsonl must NEVER contain raw container stdout/stderr.
	events, err := eng.Telemetry.ReadDeploys("crashapp", 5)
	if err != nil || len(events) == 0 {
		t.Fatalf("ReadDeploys: events=%v err=%v", events, err)
	}
	if strings.Contains(events[0].Error, "DATABASE_URL") || strings.Contains(events[0].Error, "postgres://secret") {
		t.Fatalf("deploys.jsonl leaked raw container log content: %q", events[0].Error)
	}
	if !strings.Contains(events[0].Error, "restarts=2") {
		t.Fatalf("expected classified unit status in deploys.jsonl, got %q", events[0].Error)
	}
}

func TestVolumeOwnerHintNoFalsePositiveWhenMatching(t *testing.T) {
	fr := &fakeRunner{}
	fr.respondTo = func(cmd backend.Cmd) (backend.Result, bool) {
		if cmd.Name == "systemctl" && len(cmd.Args) >= 2 && cmd.Args[1] == "show" {
			return backend.Result{Stdout: "ActiveState=failed\nResult=oom-kill\nExecMainStatus=137\nNRestarts=0\n"}, true
		}
		return backend.Result{}, false
	}
	rt := roundTripFunc(func(_ *http.Request) (*http.Response, error) {
		return nil, errors.New("connection refused")
	})

	eng, _, _ := newTestEngine(t, fr, rt)
	eng.Store.SubIDProvider = func() (int, int, bool) { return 1000000, 1000000, true }
	// App 1 has offset=1, ImageUID=1000 -> host UID is 1000000 + (1-1) + 1000 = 1001000.
	eng.StatOwner = func(string) (uint32, uint32, bool) { return 1001000, 1001000, true }

	_, err := eng.Deploy(t.Context(), Request{
		ManifestRaw: []byte("app = \"oomapp\"\n[deploy]\ndeploy_timeout = \"5s\"\n[[routes]]\nport = 3000\ndomains = [\"oom.example.com\"]\n[web]\nhealthcheck = \"/healthz\"\nvolumes = [\"data:/data\"]\n"),
		Image:       "localhost/sublet-oomapp:v1",
		ImageUID:    1000,
		ImageGID:    1000,
	})
	if err == nil {
		t.Fatal("expected OOM fail-fast error")
	}
	if !strings.Contains(err.Error(), "OOM-killed") {
		t.Fatalf("expected OOM-killed reason, got: %v", err)
	}
	if strings.Contains(err.Error(), "re-chown") {
		t.Fatalf("unexpected false-positive volume mismatch hint for properly owned volume: %v", err)
	}
}

func TestLogsIndicateOOMPatterns(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		lines []string
		want  bool
	}{
		{
			name:  "debian systemd",
			lines: []string{"app_x_web-blue.service: A process of this unit has been killed by the OOM killer."},
			want:  true,
		},
		{
			name:  "ubuntu 26.04 systemd",
			lines: []string{"app_x_web-green.service: The kernel OOM killer killed some processes in this unit."},
			want:  true,
		},
		{
			name:  "result oom-kill",
			lines: []string{"Failed with result 'oom-kill'."},
			want:  true,
		},
		{
			name:  "normal exit",
			lines: []string{"Main process exited, code=exited, status=1/FAILURE"},
			want:  false,
		},
	}
	for _, tc := range cases {
		if got := logsIndicateOOM(tc.lines); got != tc.want {
			t.Errorf("%s: logsIndicateOOM(%q) = %v, want %v", tc.name, tc.lines, got, tc.want)
		}
	}
}

func TestParseMemoryEventsOOMKills(t *testing.T) {
	t.Parallel()
	content := "low 0\nhigh 0\nmax 12\noom 1\noom_kill 2\noom_group_kill 1\n"
	got, ok := parseMemoryEventsOOMKills(content)
	if !ok || got != 3 {
		t.Fatalf("parseMemoryEventsOOMKills = (%d, %v), want (3, true)", got, ok)
	}
	if got, ok := parseMemoryEventsOOMKills("low 0\nhigh 0\n"); ok || got != 0 {
		t.Fatalf("expected (0, false) when oom_kill absent, got (%d, %v)", got, ok)
	}
}

func TestCandidateOOMFailsFastViaCgroupMemoryEvents(t *testing.T) {
	var started atomic.Bool
	fr := &fakeRunner{}
	fr.respondTo = func(cmd backend.Cmd) (backend.Result, bool) {
		if cmd.Name == "systemctl" && slices.Contains(cmd.Args, "restart") {
			started.Store(true)
			return backend.Result{}, true
		}
		if cmd.Name == "systemctl" && len(cmd.Args) >= 2 && cmd.Args[1] == "show" {
			return backend.Result{
				Stdout: "ActiveState=active\nSubState=running\nResult=success\nExecMainStatus=0\nNRestarts=0\nControlGroup=/user.slice/user-998.slice/app_cgapp_web-blue.service\n",
			}, true
		}
		return backend.Result{}, false
	}
	rt := roundTripFunc(func(_ *http.Request) (*http.Response, error) {
		return nil, errors.New("connection refused")
	})

	eng, _, _ := newTestEngine(t, fr, rt)
	eng.ReadCgroupOOMKills = func(cg string) (uint64, bool) {
		if cg == "/user.slice/user-998.slice/app_cgapp_web-blue.service" {
			if started.Load() {
				return 1, true
			}
			return 0, true
		}
		return 0, false
	}

	_, err := eng.Deploy(t.Context(), Request{
		ManifestRaw: []byte("app = \"cgapp\"\n[deploy]\ndeploy_timeout = \"10s\"\n[[routes]]\nport = 3000\ndomains = [\"cgapp.example.com\"]\n[web]\nhealthcheck = \"/healthz\"\n"),
		Image:       "localhost/sublet-cgapp:v1",
	})
	if err == nil {
		t.Fatal("expected deploy to fail fast on cgroup memory.events oom_kill")
	}
	if !strings.Contains(strings.ToLower(err.Error()), "oom-kill") {
		t.Fatalf("expected oom-kill diagnostic from cgroup memory.events, got:\n%v", err)
	}
}

func TestCandidateStaleContainerLogsFilteredAndJournalOOMDetected(t *testing.T) {
	fr := &fakeRunner{}
	var sawJournalSince atomic.Bool
	fr.respondTo = func(cmd backend.Cmd) (backend.Result, bool) {
		if cmd.Name == "systemctl" && len(cmd.Args) >= 2 && cmd.Args[1] == "show" {
			return backend.Result{
				Stdout: "ActiveState=activating\nSubState=start\nResult=success\nExecMainStatus=0\nNRestarts=2\nControlGroup=\n",
			}, true
		}
		if cmd.Name == "journalctl" {
			for _, a := range cmd.Args {
				if a == "--since" {
					sawJournalSince.Store(true)
				}
			}
			return backend.Result{
				Stdout: "app_staleapp_web-blue.service: A process of this unit has been killed by the OOM killer.\n",
			}, true
		}
		return backend.Result{}, false
	}
	rt := roundTripFunc(func(_ *http.Request) (*http.Response, error) {
		return nil, errors.New("connection refused")
	})

	eng, _, _ := newTestEngine(t, fr, rt)
	logPath, err := eng.Telemetry.EnsureAppLogFile("staleapp", "web-blue.log")
	if err != nil {
		t.Fatal(err)
	}
	staleTS := time.Now().UTC().Add(-10 * time.Second).Format(time.RFC3339Nano)
	if err := os.WriteFile(logPath, []byte(staleTS+" stderr F injected exit on boot\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	_, err = eng.Deploy(t.Context(), Request{
		ManifestRaw: []byte("app = \"staleapp\"\n[deploy]\ndeploy_timeout = \"5s\"\n[[routes]]\nport = 3000\ndomains = [\"staleapp.example.com\"]\n[web]\nhealthcheck = \"/healthz\"\n"),
		Image:       "localhost/sublet-staleapp:v1",
	})
	if err == nil {
		t.Fatal("expected deploy to fail")
	}
	msg := err.Error()
	if !strings.Contains(strings.ToLower(msg), "oom-kill") {
		t.Fatalf("expected OOM-killed diagnostic from journal, got:\n%s", msg)
	}
	if strings.Contains(msg, "injected exit on boot") {
		t.Fatalf("expected stale k8s-file log from earlier deploy to be filtered out, got:\n%s", msg)
	}
	if !sawJournalSince.Load() {
		t.Fatal("expected journalctl lookup to pass --since scoped to candidate start time")
	}
}

func TestCandidateFreshContainerLogsPreservedAlongsideJournalOOM(t *testing.T) {
	fr := &fakeRunner{}
	fr.respondTo = func(cmd backend.Cmd) (backend.Result, bool) {
		if cmd.Name == "systemctl" && len(cmd.Args) >= 2 && cmd.Args[1] == "show" {
			return backend.Result{
				Stdout: "ActiveState=activating\nSubState=start\nResult=success\nExecMainStatus=0\nNRestarts=2\nControlGroup=\n",
			}, true
		}
		if cmd.Name == "journalctl" {
			return backend.Result{
				Stdout: "app_freshapp_web-blue.service: The kernel OOM killer killed some processes in this unit.\n",
			}, true
		}
		return backend.Result{}, false
	}
	rt := roundTripFunc(func(_ *http.Request) (*http.Response, error) {
		return nil, errors.New("connection refused")
	})

	eng, _, _ := newTestEngine(t, fr, rt)
	logPath, err := eng.Telemetry.EnsureAppLogFile("freshapp", "web-blue.log")
	if err != nil {
		t.Fatal(err)
	}
	// Simulate a line written during the current deploy (timestamp slightly in the future).
	freshTS := time.Now().UTC().Add(time.Minute).Format(time.RFC3339Nano)
	if err := os.WriteFile(logPath, []byte(freshTS+" stdout F allocating 96MB\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	_, err = eng.Deploy(t.Context(), Request{
		ManifestRaw: []byte("app = \"freshapp\"\n[deploy]\ndeploy_timeout = \"5s\"\n[[routes]]\nport = 3000\ndomains = [\"freshapp.example.com\"]\n[web]\nhealthcheck = \"/healthz\"\n"),
		Image:       "localhost/sublet-freshapp:v1",
	})
	if err == nil {
		t.Fatal("expected deploy to fail")
	}
	msg := err.Error()
	if !strings.Contains(strings.ToLower(msg), "oom-kill") {
		t.Fatalf("expected OOM-killed diagnostic from journal even with fresh container logs, got:\n%s", msg)
	}
	if !strings.Contains(msg, "allocating 96MB") {
		t.Fatalf("expected fresh container log line to be preserved, got:\n%s", msg)
	}
}

func TestTraefikCutoverRejectionRollsBackBeforeSaveMeta(t *testing.T) {
	fr := &fakeRunner{}
	var rejectRouter atomic.Bool
	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "127.0.0.1:18000" {
			if rejectRouter.Load() {
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(`{"service":"app-swapapp_0-green","status":"disabled","error":["invalid rule syntax"]}`)),
					Header:     make(http.Header),
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(`{"service":"app-swapapp_0-blue","status":"enabled"}`)),
				Header:     make(http.Header),
			}, nil
		}
		return httpResp(http.StatusOK), nil
	})

	eng, unitDir, traefikDir := newTestEngine(t, fr, rt)
	eng.TraefikAPIURL = "http://127.0.0.1:18000"
	eng.CutoverDelay = 5 * time.Millisecond
	eng.CutoverSettleDelay = -1
	eng.CutoverConfirmTimeout = 80 * time.Millisecond

	manifestRaw := []byte("app = \"swapapp\"\n[[routes]]\nport = 3000\ndomains = [\"swap.example.com\"]\n[web]\nhealthcheck = \"/healthz\"\n")

	// Deploy v1 (blue) cleanly.
	res1, err := eng.Deploy(t.Context(), Request{ManifestRaw: manifestRaw, Image: "localhost/sublet-swapapp:v1"})
	if err != nil || res1.ActiveSlot != state.SlotBlue {
		t.Fatalf("v1 deploy failed: res=%+v err=%v", res1, err)
	}

	// Deploy v2 (green) with Traefik rejecting the router.
	rejectRouter.Store(true)
	_, err = eng.Deploy(t.Context(), Request{ManifestRaw: manifestRaw, Image: "localhost/sublet-swapapp:v2"})
	if err == nil || !strings.Contains(err.Error(), "traefik rejected router") {
		t.Fatalf("expected traefik rejection error, got %v", err)
	}

	// meta.toml must STILL point to blue (v1), Traefik YAML must be restored to blue,
	// and green unit must be removed (reboot safety preserved).
	meta, err := eng.Store.LoadMeta("swapapp")
	if err != nil {
		t.Fatal(err)
	}
	if meta.ActiveSlot != state.SlotBlue || meta.ActiveImage != "localhost/sublet-swapapp:v1" {
		t.Fatalf("meta.toml mutated on failed cutover: slot=%s image=%s", meta.ActiveSlot, meta.ActiveImage)
	}
	routeRaw, err := os.ReadFile(filepath.Join(traefikDir, "swapapp.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(routeRaw), "app-swapapp_0-blue") {
		t.Fatalf("expected Traefik route restored to blue, got:\n%s", string(routeRaw))
	}
	if _, err := os.Stat(filepath.Join(unitDir, quadlet.WebUnitFile("swapapp", state.SlotGreen))); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected rolled-back green unit removed, stat err=%v", err)
	}
}

func TestTraefikCutoverTimeoutRollsBackBeforeSaveMeta(t *testing.T) {
	fr := &fakeRunner{}
	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "127.0.0.1:18000" {
			// Traefik API is reachable but stays stuck on the old blue slot forever.
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(`{"service":"app-stuckapp_0-blue","status":"enabled"}`)),
				Header:     make(http.Header),
			}, nil
		}
		return httpResp(http.StatusOK), nil
	})

	eng, _, _ := newTestEngine(t, fr, rt)
	eng.TraefikAPIURL = "http://127.0.0.1:18000"
	eng.CutoverDelay = 5 * time.Millisecond
	eng.CutoverSettleDelay = -1
	eng.CutoverConfirmTimeout = 60 * time.Millisecond

	manifestRaw := []byte("app = \"stuckapp\"\n[[routes]]\nport = 3000\ndomains = [\"stuck.example.com\"]\n[web]\nhealthcheck = \"/healthz\"\n")
	if _, err := eng.Deploy(t.Context(), Request{ManifestRaw: manifestRaw, Image: "localhost/sublet-stuckapp:v1"}); err != nil {
		t.Fatalf("v1 deploy: %v", err)
	}

	_, err := eng.Deploy(t.Context(), Request{ManifestRaw: manifestRaw, Image: "localhost/sublet-stuckapp:v2"})
	if err == nil || !strings.Contains(err.Error(), "did not activate") {
		t.Fatalf("expected cutover timeout error, got %v", err)
	}
	meta, err := eng.Store.LoadMeta("stuckapp")
	if err != nil {
		t.Fatal(err)
	}
	if meta.ActiveSlot != state.SlotBlue {
		t.Fatalf("expected meta.toml to stay on blue after cutover timeout, got %s", meta.ActiveSlot)
	}
}

func TestPublishRouteConfirmsInitialDeployAndStartAndRollsBackOnRejection(t *testing.T) {
	fr := &fakeRunner{}
	var polls atomic.Int32
	var reject atomic.Bool
	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "127.0.0.1:18000" {
			n := polls.Add(1)
			if reject.Load() {
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(`{"service":"app-initapp_0-blue","status":"disabled","error":["bad tls"]}`)),
					Header:     make(http.Header),
				}, nil
			}
			// First poll returns 404 (Traefik file watcher not reloaded yet); second confirms enabled.
			if n%2 == 1 {
				return httpResp(http.StatusNotFound), nil
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(`{"service":"app-initapp_0-blue","rule":"Host(\u0060init.example.com\u0060)","status":"enabled"}`)),
				Header:     make(http.Header),
			}, nil
		}
		return httpResp(http.StatusOK), nil
	})

	eng, _, traefikDir := newTestEngine(t, fr, rt)
	eng.TraefikAPIURL = "http://127.0.0.1:18000"
	eng.CutoverDelay = 5 * time.Millisecond
	eng.CutoverSettleDelay = -1
	eng.CutoverConfirmTimeout = 200 * time.Millisecond
	eng.PollInterval = 5 * time.Millisecond

	manifestRaw := []byte("app = \"initapp\"\n[[routes]]\nport = 3000\ndomains = [\"init.example.com\"]\n[web]\nhealthcheck = \"/healthz\"\n")

	// Initial deploy must wait past 404 until Traefik confirms enabled.
	if _, err := eng.Deploy(t.Context(), Request{ManifestRaw: manifestRaw, Image: "localhost/sublet-initapp:v1"}); err != nil {
		t.Fatalf("initial deploy failed: %v", err)
	}
	if polls.Load() < 2 {
		t.Fatalf("expected initial deploy to poll Traefik loopback API past 404, got %d poll(s)", polls.Load())
	}

	// Stop the app, then verify Start removes the dangling route if Traefik rejects it.
	if err := eng.Stop(t.Context(), "initapp"); err != nil {
		t.Fatalf("stop: %v", err)
	}
	reject.Store(true)
	if err := eng.Start(t.Context(), "initapp"); err == nil || !strings.Contains(err.Error(), "traefik rejected router") {
		t.Fatalf("expected Start to fail on rejected router, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(traefikDir, "initapp.yml")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected dangling Traefik route removed after failed Start, stat err=%v", err)
	}

	// Clear rejection and verify Start succeeds after polling past 404.
	reject.Store(false)
	polls.Store(0)
	if err := eng.Start(t.Context(), "initapp"); err != nil {
		t.Fatalf("start after recovery failed: %v", err)
	}
	if polls.Load() < 2 {
		t.Fatalf("expected Start to poll Traefik loopback API past 404, got %d poll(s)", polls.Load())
	}
}

func TestSetMaintenanceConfirmsServiceSwapAndRollsBackOnRejection(t *testing.T) {
	fr := &fakeRunner{}
	var polls atomic.Int32
	var reject atomic.Bool
	var serveMaint atomic.Bool
	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "127.0.0.1:18000" {
			n := polls.Add(1)
			if reject.Load() {
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(`{"service":"app-mapp_0-maint","status":"disabled","error":["bad route"]}`)),
					Header:     make(http.Header),
				}, nil
			}
			svc := "app-mapp_0-blue"
			if serveMaint.Load() && n >= 2 {
				svc = "app-mapp_0-maint"
			} else if !serveMaint.Load() && n == 1 {
				svc = "app-mapp_0-maint"
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(fmt.Sprintf(`{"service":%q,"rule":"Host(\u0060mapp.example.com\u0060)","status":"enabled"}`, svc))),
				Header:     make(http.Header),
			}, nil
		}
		return httpResp(http.StatusOK), nil
	})

	eng, _, traefikDir := newTestEngine(t, fr, rt)
	eng.TraefikAPIURL = "http://127.0.0.1:18000"
	eng.CutoverDelay = 5 * time.Millisecond
	eng.CutoverSettleDelay = -1
	eng.CutoverConfirmTimeout = 200 * time.Millisecond
	eng.PollInterval = 5 * time.Millisecond

	manifestRaw := []byte("app = \"mapp\"\n[[routes]]\nport = 3000\ndomains = [\"mapp.example.com\"]\n[web]\nhealthcheck = \"/healthz\"\n")
	if _, err := eng.Deploy(t.Context(), Request{ManifestRaw: manifestRaw, Image: "localhost/sublet-mapp:v1"}); err != nil {
		t.Fatalf("deploy failed: %v", err)
	}

	// Rejected maintenance on must restore previous blue route and leave meta running.
	reject.Store(true)
	if err := eng.SetMaintenance(t.Context(), "mapp", true); err == nil || !strings.Contains(err.Error(), "traefik rejected router") {
		t.Fatalf("expected SetMaintenance(true) rejection, got %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(traefikDir, "mapp.yml"))
	if err != nil || !strings.Contains(string(raw), "service: app-mapp_0-blue") {
		t.Fatalf("expected blue route restored after rejected maintenance on, err=%v raw:\n%s", err, raw)
	}
	meta, err := eng.Store.LoadMeta("mapp")
	if err != nil || meta.Maintenance || meta.Status != state.StatusRunning {
		t.Fatalf("expected meta unchanged after rejected maintenance on, meta=%+v err=%v", meta, err)
	}

	// Confirmed maintenance on must poll until Traefik reports app-mapp-maint.
	reject.Store(false)
	serveMaint.Store(true)
	polls.Store(0)
	if err := eng.SetMaintenance(t.Context(), "mapp", true); err != nil {
		t.Fatalf("SetMaintenance(true) failed: %v", err)
	}
	if polls.Load() < 2 {
		t.Fatalf("expected SetMaintenance(true) to poll until app-mapp-maint, got %d poll(s)", polls.Load())
	}

	// Confirmed maintenance off must poll until Traefik reports app-mapp-blue.
	serveMaint.Store(false)
	polls.Store(0)
	if err := eng.SetMaintenance(t.Context(), "mapp", false); err != nil {
		t.Fatalf("SetMaintenance(false) failed: %v", err)
	}
	if polls.Load() < 2 {
		t.Fatalf("expected SetMaintenance(false) to poll until app-mapp-blue, got %d poll(s)", polls.Load())
	}
}

func TestDeployPreflightFailureAbortsEarly(t *testing.T) {
	fr := &fakeRunner{}
	rt := roundTripFunc(func(_ *http.Request) (*http.Response, error) { return httpResp(http.StatusOK), nil })
	eng, _, _ := newTestEngine(t, fr, rt)
	eng.Backend = backend.NewRootless(backend.RootlessConfig{
		RuntimeUID: 1001,
		HomeDir:    t.TempDir(),
		Runner:     fr,
		Stat: func(string) (fs.FileInfo, error) {
			return nil, os.ErrNotExist
		},
	})

	_, err := eng.Deploy(t.Context(), Request{
		ManifestRaw: []byte("app = \"busapp\"\n[[routes]]\nport = 3000\ndomains = [\"bus.example.com\"]\n[web]\n"),
		Image:       "localhost/sublet-busapp:v1",
	})
	if err == nil || !strings.Contains(err.Error(), "user@1001.service") {
		t.Fatalf("expected preflight user-bus error, got %v", err)
	}
	if len(fr.cmds) != 0 {
		t.Fatalf("expected zero commands executed on preflight failure, got %v", fr.cmds)
	}
}

func TestWaitCandidateReadyPreservesRealProbeErrorOnTimeout(t *testing.T) {
	var calls atomic.Int32
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if calls.Add(1) == 1 {
			return httpResp(http.StatusServiceUnavailable), nil
		}
		<-req.Context().Done()
		return nil, req.Context().Err()
	})
	eng, _, _ := newTestEngine(t, &fakeRunner{}, rt)
	eng.PollInterval = 10 * time.Millisecond

	_, err := eng.waitCandidateReady(t.Context(), backend.SystemdTarget{}, candidateReadySpec{
		targetSvc:     "app_demo_web-blue.service",
		port:          18002,
		healthPath:    "/healthz",
		allowRedirect: true,
		timeout:       60 * time.Millisecond,
	})
	if err == nil {
		t.Fatal("expected timeout error")
	}
	if !strings.Contains(err.Error(), "HTTP 503") {
		t.Fatalf("expected real probe error (HTTP 503) to be preserved, got: %v", err)
	}
}

func TestUnitHealthCrashLoopOmitsMisleadingSuccessExitZero(t *testing.T) {
	uh := unitHealth{
		ActiveState:    "activating",
		SubState:       "auto-restart",
		Result:         "success",
		ExecMainStatus: 0,
		NRestarts:      3,
	}
	reason, fatal := uh.fatalReason()
	if !fatal {
		t.Fatal("expected crash-looping unit to be fatal")
	}
	if reason != "candidate container crash-looping (3 restarts)" {
		t.Fatalf("unexpected fatalReason: %q", reason)
	}
	summary := uh.formatSummary()
	if strings.Contains(summary, "result=success") || strings.Contains(summary, "exit=0") {
		t.Fatalf("formatSummary should omit misleading result=success exit=0, got: %q", summary)
	}
	if summary != "unit=activating/auto-restart restarts=3" {
		t.Fatalf("unexpected formatSummary: %q", summary)
	}
}

func TestAppendRollbackNoteSeparatesMultilineCause(t *testing.T) {
	single := errors.New("boom")
	if got := appendRollbackNote(single, "(auto-rolled back to previous release)").Error(); got != "boom (auto-rolled back to previous release)" {
		t.Fatalf("single-line mismatch: %q", got)
	}
	multi := &CandidateFailureError{
		Summary: "healthcheck failed",
		Detail:  "recent logs (app_demo_web-blue.service):\n  fatal: db unavailable",
		Cause:   single,
	}
	wrapped := appendRollbackNote(multi, "(auto-rolled back to previous release)")
	want := "healthcheck failed\nrecent logs (app_demo_web-blue.service):\n  fatal: db unavailable\n(auto-rolled back to previous release)"
	if wrapped.Error() != want {
		t.Fatalf("multi-line mismatch:\ngot:  %q\nwant: %q", wrapped.Error(), want)
	}
	if _, ok := errors.AsType[*CandidateFailureError](wrapped); !ok {
		t.Fatal("expected CandidateFailureError to remain unwrappable")
	}
}
