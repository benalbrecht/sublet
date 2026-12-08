package deploy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/quadlet"
	"github.com/benalbrecht/sublet/internal/state"
	"github.com/benalbrecht/sublet/internal/telemetry"
)

func TestPhase2EnsureAppNetworkRepairsDrift(t *testing.T) {
	networkMissing := false
	fr := &fakeRunner{}
	fr.failWhen = func(cmd backend.Cmd) error {
		if cmd.Name == "podman" && len(cmd.Args) >= 3 && cmd.Args[0] == "network" && cmd.Args[1] == "exists" && networkMissing {
			return errors.New("exit status 1: network not found")
		}
		return nil
	}
	eng, _, _ := newTestEngine(t, fr, func(_ *http.Request) (*http.Response, error) {
		return httpResp(http.StatusOK), nil
	})

	manifestRaw := []byte(`
app = "netapp"
[[routes]]
port = 3000
domains = ["netapp.example.com"]
[web]
healthcheck = "/healthz"
[workers.jobs]
command = "work"
`)
	if _, err := eng.Deploy(t.Context(), Request{
		ManifestRaw: manifestRaw,
		Image:       "localhost/sublet-netapp:v1",
		LocalImage:  true,
	}); err != nil {
		t.Fatalf("deploy v1: %v", err)
	}

	// Simulate RemainAfterExit=yes network drift on Deploy v2.
	fr.cmds = nil
	networkMissing = true
	if _, err := eng.Deploy(t.Context(), Request{
		ManifestRaw: manifestRaw,
		Image:       "localhost/sublet-netapp:v2",
		LocalImage:  true,
	}); err != nil {
		t.Fatalf("deploy v2 with missing network: %v", err)
	}
	if !slices.ContainsFunc(fr.cmds, func(c string) bool {
		return strings.Contains(c, "restart app_netapp_net-network.service")
	}) {
		t.Fatalf("expected deploy to restart app_netapp_net-network.service on drift; cmds=%v", fr.cmds)
	}

	// Also verify Start repairs network drift on a stopped app.
	networkMissing = false
	if err := eng.Stop(t.Context(), "netapp"); err != nil {
		t.Fatalf("stop: %v", err)
	}
	fr.cmds = nil
	networkMissing = true
	if err := eng.Start(t.Context(), "netapp"); err != nil {
		t.Fatalf("start with missing network: %v", err)
	}
	if !slices.ContainsFunc(fr.cmds, func(c string) bool {
		return strings.Contains(c, "restart app_netapp_net-network.service")
	}) {
		t.Fatalf("expected Start to restart app_netapp_net-network.service on drift; cmds=%v", fr.cmds)
	}
}

type displacedUnitsBackend struct {
	backend.Backend
	runner    *fakeRunner
	cmdOffset int
	displaced []string
	fn        func() []string
}

func (b *displacedUnitsBackend) setDisplaced(units ...string) {
	if b.runner != nil {
		b.runner.mu.Lock()
		b.cmdOffset = len(b.runner.cmds)
		b.runner.mu.Unlock()
	}
	b.displaced = slices.Clone(units)
}

func (b *displacedUnitsBackend) DisplacedAppUnits(_ context.Context, _ string) ([]string, error) {
	if b.fn != nil {
		return slices.Clone(b.fn()), nil
	}
	if b.runner == nil {
		return slices.Clone(b.displaced), nil
	}
	b.runner.mu.Lock()
	recent := slices.Clone(b.runner.cmds[min(b.cmdOffset, len(b.runner.cmds)):])
	b.runner.mu.Unlock()
	var out []string
	for _, u := range b.displaced {
		restarted := slices.ContainsFunc(recent, func(c string) bool {
			return strings.Contains(c, "restart "+u)
		})
		if !restarted {
			out = append(out, u)
		}
	}
	return out, nil
}

func TestDeployAndStartRestartDisplacedUnitsOnSplitBrain(t *testing.T) {
	t.Parallel()
	fr := &fakeRunner{}
	eng, _, _ := newTestEngine(t, fr, func(_ *http.Request) (*http.Response, error) {
		return httpResp(http.StatusOK), nil
	})
	db := &displacedUnitsBackend{Backend: eng.Backend, runner: fr}
	eng.Backend = db

	manifestRaw := []byte(`
app = "splitapp"
[[routes]]
port = 3000
domains = ["splitapp.example.com"]
[web]
[addons.cache]
image = "redis:7-alpine"
`)
	if _, err := eng.Deploy(t.Context(), Request{
		ManifestRaw: manifestRaw,
		Image:       "localhost/sublet-splitapp:v1",
		LocalImage:  true,
	}); err != nil {
		t.Fatalf("deploy v1: %v", err)
	}

	// Redeploy v2 with unchanged addon-cache, but mark addon-cache as displaced.
	fr.cmds = nil
	db.displaced = []string{"app_splitapp_addon-cache.service"}
	if _, err := eng.Deploy(t.Context(), Request{
		ManifestRaw: manifestRaw,
		Image:       "localhost/sublet-splitapp:v2",
		LocalImage:  true,
	}); err != nil {
		t.Fatalf("deploy v2: %v", err)
	}
	if !slices.ContainsFunc(fr.cmds, func(c string) bool {
		return strings.Contains(c, "restart app_splitapp_addon-cache.service")
	}) {
		t.Fatalf("expected deploy to restart displaced unchanged addon-cache; cmds=%v", fr.cmds)
	}

	// Verify Start also restarts displaced addon and active web slot.
	db.displaced = nil
	if err := eng.Stop(t.Context(), "splitapp"); err != nil {
		t.Fatalf("stop: %v", err)
	}
	fr.cmds = nil
	db.displaced = []string{"app_splitapp_addon-cache.service", "app_splitapp_web-green.service"}
	if err := eng.Start(t.Context(), "splitapp"); err != nil {
		t.Fatalf("start: %v", err)
	}
	for _, want := range []string{"restart app_splitapp_addon-cache.service", "restart app_splitapp_web-green.service"} {
		if !slices.ContainsFunc(fr.cmds, func(c string) bool {
			return strings.Contains(c, want)
		}) {
			t.Fatalf("expected Start to run %q for displaced unit; cmds=%v", want, fr.cmds)
		}
	}
}

func TestBlueGreenRollbackHealsDisplacedWebAfterInfraRestart(t *testing.T) {
	t.Parallel()
	var failHealth atomic.Bool
	fr := &fakeRunner{}
	eng, _, _ := newTestEngine(t, fr, func(_ *http.Request) (*http.Response, error) {
		if failHealth.Load() {
			return httpResp(http.StatusInternalServerError), nil
		}
		return httpResp(http.StatusOK), nil
	})
	db := &displacedUnitsBackend{Backend: eng.Backend, runner: fr}
	eng.Backend = db
	telStore, err := telemetry.Open(t.TempDir())
	if err != nil {
		t.Fatalf("open telemetry: %v", err)
	}
	t.Cleanup(func() { _ = telStore.Close() })
	eng.Telemetry = telStore
	var logBuf bytes.Buffer
	eng.Logger = slog.New(slog.NewTextHandler(&logBuf, nil))

	manifestRaw := []byte(`
app = "bgheal"
[[routes]]
port = 3000
domains = ["bgheal.example.com"]
[web]
healthcheck = "/healthz"
[deploy]
strategy = "blue-green"
deploy_timeout = "50ms"
[addons.cache]
image = "redis:7-alpine"
`)
	// Initial deploy on slot blue.
	if _, err := eng.Deploy(t.Context(), Request{
		ManifestRaw: manifestRaw,
		Image:       "localhost/sublet-bgheal:v1",
		LocalImage:  true,
	}); err != nil {
		t.Fatalf("deploy v1: %v", err)
	}

	// 1. Failing blue-green deploy with NO displaced units must leave web-blue untouched.
	fr.cmds = nil
	logBuf.Reset()
	failHealth.Store(true)
	_, err = eng.Deploy(t.Context(), Request{
		ManifestRaw: manifestRaw,
		Image:       "localhost/sublet-bgheal:v2-bad",
		LocalImage:  true,
	})
	if err == nil {
		t.Fatal("expected v2-bad healthcheck to fail")
	}
	if !strings.Contains(err.Error(), "previous slot untouched") {
		t.Fatalf("expected normal failed blue-green error to report previous slot untouched, got %v", err)
	}
	if logBuf.Len() != 0 {
		t.Fatalf("expected no recovery warning log on normal failed blue-green, got %q", logBuf.String())
	}
	if slices.ContainsFunc(fr.cmds, func(c string) bool {
		return strings.Contains(c, "restart app_bgheal_web-blue.service")
	}) {
		t.Fatalf("normal failed blue-green deploy must not restart live web-blue; cmds=%v", fr.cmds)
	}

	// 2. Failing blue-green deploy AFTER a netns split where addon-cache and web-blue
	// are both displaced: addon-cache restarts into the live netns, candidate web-green
	// fails healthcheck, and rollback MUST restart web-blue so it rejoins addon-cache.
	fr.cmds = nil
	logBuf.Reset()
	db.displaced = []string{"app_bgheal_addon-cache.service", "app_bgheal_web-blue.service"}
	_, err = eng.Deploy(t.Context(), Request{
		ManifestRaw: manifestRaw,
		Image:       "localhost/sublet-bgheal:v3-bad",
		LocalImage:  true,
	})
	if err == nil {
		t.Fatal("expected v3-bad healthcheck to fail")
	}
	if !strings.Contains(err.Error(), "previous slot restarted for rootless-netns-split-brain-recovery") {
		t.Fatalf("expected double-fault rollback error to report split-brain recovery restart, got %v", err)
	}
	for _, wantLog := range []string{
		"level=WARN",
		"reason=rootless-netns-split-brain-recovery",
		"app=bgheal",
		"slot=blue",
		"unit=app_bgheal_web-blue.service",
	} {
		if !strings.Contains(logBuf.String(), wantLog) {
			t.Fatalf("expected recovery warning log to contain %q, got %q", wantLog, logBuf.String())
		}
	}
	addonIdx := slices.IndexFunc(fr.cmds, func(c string) bool {
		return strings.Contains(c, "restart app_bgheal_addon-cache.service")
	})
	greenStopIdx := slices.IndexFunc(fr.cmds, func(c string) bool {
		return strings.Contains(c, "stop app_bgheal_web-green.service")
	})
	blueRestartIdx := slices.IndexFunc(fr.cmds, func(c string) bool {
		return strings.Contains(c, "restart app_bgheal_web-blue.service")
	})
	if addonIdx < 0 || greenStopIdx < 0 || blueRestartIdx < 0 {
		t.Fatalf("expected addon restart, failed green stop, and rollback web-blue heal; cmds=%v", fr.cmds)
	}
	if addonIdx >= greenStopIdx || greenStopIdx >= blueRestartIdx {
		t.Fatalf("expected order addon-restart (%d) < green-stop (%d) < web-blue-heal (%d); cmds=%v",
			addonIdx, greenStopIdx, blueRestartIdx, fr.cmds)
	}

	// 3. Healthy blue-green deploy with displaced addon-cache and web-blue must NOT
	// restart web-blue (it cuts over to web-green and stops web-blue cleanly).
	fr.cmds = nil
	failHealth.Store(false)
	db.displaced = []string{"app_bgheal_addon-cache.service", "app_bgheal_web-blue.service"}
	if _, err := eng.Deploy(t.Context(), Request{
		ManifestRaw: manifestRaw,
		Image:       "localhost/sublet-bgheal:v4-ok",
		LocalImage:  true,
	}); err != nil {
		t.Fatalf("deploy v4-ok: %v", err)
	}
	if slices.ContainsFunc(fr.cmds, func(c string) bool {
		return strings.Contains(c, "restart app_bgheal_web-blue.service")
	}) {
		t.Fatalf("healthy blue-green deploy must not restart live web-blue; cmds=%v", fr.cmds)
	}

	// Verify deploys.jsonl records RejoinedDisplacedWeb=true ONLY for the double-fault rollback (v3-bad).
	evs, err := telStore.ReadDeploys("bgheal", 10)
	if err != nil {
		t.Fatalf("ReadDeploys: %v", err)
	}
	byImg := map[string]telemetry.DeployEvent{}
	for _, ev := range evs {
		byImg[ev.Image] = ev
	}
	if byImg["localhost/sublet-bgheal:v2-bad"].RejoinedDisplacedWeb {
		t.Fatalf("normal failed blue-green v2-bad must have RejoinedDisplacedWeb=false")
	}
	if !byImg["localhost/sublet-bgheal:v3-bad"].RejoinedDisplacedWeb {
		t.Fatalf("double-fault rollback v3-bad must record RejoinedDisplacedWeb=true; ev=%+v", byImg["localhost/sublet-bgheal:v3-bad"])
	}
	if byImg["localhost/sublet-bgheal:v4-ok"].RejoinedDisplacedWeb {
		t.Fatalf("healthy blue-green v4-ok must have RejoinedDisplacedWeb=false")
	}
}

// TestBlueGreenRetainedAddonSplitFailsBeforeCutover is the decisive regression test for REL-021:
// when a retained addon becomes displaced into an old rootless-netns after startStageInfraUnits
// (so candidate /healthz still returns 200 OK, but the candidate cannot reach the addon),
// deploy MUST fail before switching Traefik traffic, leaving the old route serving.
func TestBlueGreenRetainedAddonSplitFailsBeforeCutover(t *testing.T) {
	t.Parallel()
	fr := &fakeRunner{}
	eng, unitDir, traefikDir := newTestEngine(t, fr, func(_ *http.Request) (*http.Response, error) {
		return httpResp(http.StatusOK), nil
	})
	var splitAfterCandidateStart atomic.Bool
	db := &displacedUnitsBackend{
		Backend: eng.Backend,
		fn: func() []string {
			if splitAfterCandidateStart.Load() {
				return []string{"app_retaddon_addon-cache.service", "app_retaddon_web-blue.service"}
			}
			return nil
		},
	}
	eng.Backend = db

	manifestRaw := []byte(`
app = "retaddon"
[[routes]]
port = 3000
domains = ["retaddon.example.com"]
[web]
healthcheck = "/healthz"
[deploy]
strategy = "blue-green"
deploy_timeout = "50ms"
[addons.cache]
image = "redis:7-alpine"
`)
	res1, err := eng.Deploy(t.Context(), Request{
		ManifestRaw: manifestRaw,
		Image:       "localhost/sublet-retaddon:v1",
		LocalImage:  true,
	})
	if err != nil {
		t.Fatalf("deploy v1: %v", err)
	}
	routeBefore, err := os.ReadFile(filepath.Join(traefikDir, "retaddon.yml"))
	if err != nil {
		t.Fatalf("read initial route: %v", err)
	}

	// Simulate a rootless-netns split occurring right when candidate web-green starts
	// (after startStageInfraUnits saw no displaced units). /healthz returns 200 OK.
	fr.respondTo = func(cmd backend.Cmd) (backend.Result, bool) {
		if strings.Contains(strings.Join(cmd.Args, " "), "restart app_retaddon_web-green.service") {
			splitAfterCandidateStart.Store(true)
		}
		return backend.Result{}, false
	}
	fr.cmds = nil
	_, err = eng.Deploy(t.Context(), Request{
		ManifestRaw: manifestRaw,
		Image:       "localhost/sublet-retaddon:v2",
		LocalImage:  true,
	})
	if err == nil {
		t.Fatal("expected deploy v2 to fail before cutover when retained addon is displaced")
	}
	if !strings.Contains(err.Error(), "app_retaddon_addon-cache.service") || !strings.Contains(err.Error(), "before traffic cutover") {
		t.Fatalf("unexpected error for displaced candidate dependency: %v", err)
	}

	// Old route must still point to v1's active blue port.
	routeAfter, err := os.ReadFile(filepath.Join(traefikDir, "retaddon.yml"))
	if err != nil {
		t.Fatalf("read route after failed v2: %v", err)
	}
	if string(routeAfter) != string(routeBefore) {
		t.Fatalf("expected Traefik route to remain on v1 (%s), got:\n%s", string(routeBefore), string(routeAfter))
	}
	if !strings.Contains(string(routeAfter), fmt.Sprintf("127.0.0.1:%d", firstActivePort(res1.ActivePorts))) {
		t.Fatalf("expected Traefik route to still serve v1 port %d, got:\n%s", firstActivePort(res1.ActivePorts), string(routeAfter))
	}
	// Candidate web-green unit must have been rolled back and removed.
	if _, statErr := os.Stat(filepath.Join(unitDir, quadlet.WebUnitFile("retaddon", state.SlotGreen))); !os.IsNotExist(statErr) {
		t.Fatalf("expected failed candidate web-green unit to be removed, statErr=%v", statErr)
	}
	// Serving web-blue must NOT have been restarted because both web-blue and addon-cache stayed displaced together.
	if slices.ContainsFunc(fr.cmds, func(c string) bool {
		return strings.Contains(c, "restart app_retaddon_web-blue.service")
	}) {
		t.Fatalf("expected live web-blue to remain untouched when rollback did not split it from addon; cmds=%v", fr.cmds)
	}
}

func TestBlueGreenRollbackInspectsSurvivingUnitsAndReportsOnlyOnSuccessfulRestart(t *testing.T) {
	t.Parallel()
	var failHealth atomic.Bool
	fr := &fakeRunner{}
	eng, _, _ := newTestEngine(t, fr, func(_ *http.Request) (*http.Response, error) {
		if failHealth.Load() {
			return httpResp(http.StatusInternalServerError), nil
		}
		return httpResp(http.StatusOK), nil
	})
	db := &displacedUnitsBackend{Backend: eng.Backend, runner: fr}
	eng.Backend = db
	telStore, err := telemetry.Open(t.TempDir())
	if err != nil {
		t.Fatalf("open telemetry: %v", err)
	}
	t.Cleanup(func() { _ = telStore.Close() })
	eng.Telemetry = telStore

	withAddon := []byte(`
app = "rbcheck"
[[routes]]
port = 3000
domains = ["rbcheck.example.com"]
[web]
healthcheck = "/healthz"
[deploy]
strategy = "blue-green"
deploy_timeout = "50ms"
[addons.cache]
image = "redis:7-alpine"
`)
	withoutAddon := []byte(`
app = "rbcheck"
[[routes]]
port = 3000
domains = ["rbcheck.example.com"]
[web]
healthcheck = "/healthz"
[deploy]
strategy = "blue-green"
deploy_timeout = "50ms"
`)
	if _, err := eng.Deploy(t.Context(), Request{
		ManifestRaw: withAddon,
		Image:       "localhost/sublet-rbcheck:v1",
		LocalImage:  true,
	}); err != nil {
		t.Fatalf("deploy v1: %v", err)
	}

	// Case 1: Candidate drops addon (addon=true -> addon=false) and fails healthcheck.
	// Both web-blue and addon-cache remain displaced; rollback leaves web-blue untouched.
	failHealth.Store(true)
	fr.cmds = nil
	db.setDisplaced("app_rbcheck_web-blue.service", "app_rbcheck_addon-cache.service")
	_, err = eng.Deploy(t.Context(), Request{
		ManifestRaw: withoutAddon,
		Image:       "localhost/sublet-rbcheck:v2-drop-addon",
		LocalImage:  true,
	})
	if err == nil {
		t.Fatal("expected v2-drop-addon to fail healthcheck")
	}
	if !strings.Contains(err.Error(), "previous slot untouched") {
		t.Fatalf("expected previous slot untouched, got %v", err)
	}
	if slices.ContainsFunc(fr.cmds, func(c string) bool {
		return strings.Contains(c, "restart app_rbcheck_web-blue.service")
	}) {
		t.Fatalf("must not restart web-blue when addon-cache stayed displaced with it; cmds=%v", fr.cmds)
	}

	// Case 2: Candidate drops addon, but addon-cache independently moved to the live netns
	// (only web-blue is displaced on rollback). Rollback inspects surviving units, detects
	// the live split, restarts web-blue, and reports rejoined_displaced_web=true.
	fr.cmds = nil
	db.setDisplaced("app_rbcheck_web-blue.service")
	_, err = eng.Deploy(t.Context(), Request{
		ManifestRaw: withoutAddon,
		Image:       "localhost/sublet-rbcheck:v3-indep-crash",
		LocalImage:  true,
	})
	if err == nil {
		t.Fatal("expected v3-indep-crash to fail healthcheck")
	}
	if !strings.Contains(err.Error(), "previous slot restarted for rootless-netns-split-brain-recovery") {
		t.Fatalf("expected recovery restart note, got %v", err)
	}
	if !slices.ContainsFunc(fr.cmds, func(c string) bool {
		return strings.Contains(c, "restart app_rbcheck_web-blue.service")
	}) {
		t.Fatalf("expected rollback to restart split-brained web-blue; cmds=%v", fr.cmds)
	}

	// Case 3: Rollback attempts to restart split-brained web-blue, but restart FAILS.
	// rejoined_displaced_web MUST stay false and the error MUST NOT claim a restart succeeded.
	fr.cmds = nil
	fr.failWhen = func(cmd backend.Cmd) error {
		if strings.Contains(strings.Join(cmd.Args, " "), "restart app_rbcheck_web-blue.service") {
			return errors.New("injected restart failure")
		}
		return nil
	}
	db.setDisplaced("app_rbcheck_web-blue.service")
	_, err = eng.Deploy(t.Context(), Request{
		ManifestRaw: withoutAddon,
		Image:       "localhost/sublet-rbcheck:v4-restart-fail",
		LocalImage:  true,
	})
	fr.failWhen = nil
	if err == nil {
		t.Fatal("expected v4-restart-fail to fail healthcheck")
	}
	if !strings.Contains(err.Error(), "previous slot untouched") {
		t.Fatalf("expected failed rollback restart not to claim restart succeeded, got %v", err)
	}

	evs, err := telStore.ReadDeploys("rbcheck", 10)
	if err != nil {
		t.Fatalf("ReadDeploys: %v", err)
	}
	byImg := map[string]telemetry.DeployEvent{}
	for _, ev := range evs {
		byImg[ev.Image] = ev
	}
	if byImg["localhost/sublet-rbcheck:v2-drop-addon"].RejoinedDisplacedWeb {
		t.Fatalf("v2-drop-addon must have RejoinedDisplacedWeb=false")
	}
	if !byImg["localhost/sublet-rbcheck:v3-indep-crash"].RejoinedDisplacedWeb {
		t.Fatalf("v3-indep-crash must have RejoinedDisplacedWeb=true")
	}
	if byImg["localhost/sublet-rbcheck:v4-restart-fail"].RejoinedDisplacedWeb {
		t.Fatalf("v4-restart-fail must have RejoinedDisplacedWeb=false when restart failed")
	}
}

func TestStartIdempotentWebOnlyVsMultiUnitDisplaced(t *testing.T) {
	t.Parallel()
	fr := &fakeRunner{}
	eng, _, _ := newTestEngine(t, fr, func(_ *http.Request) (*http.Response, error) {
		return httpResp(http.StatusOK), nil
	})
	db := &displacedUnitsBackend{Backend: eng.Backend, runner: fr}
	eng.Backend = db

	// 1. Web-only app (with cron, which has no NetworkAlias and is not an infra peer):
	// idempotent `sublet start` while already running must NOT restart displaced web-blue.
	webOnlyManifest := []byte(`
app = "webonly"
[[routes]]
port = 3000
domains = ["webonly.example.com"]
[web]
[cron.tick]
schedule = "* * * * *"
command = ["echo", "tick"]
`)
	if _, err := eng.Deploy(t.Context(), Request{
		ManifestRaw: webOnlyManifest,
		Image:       "localhost/sublet-webonly:v1",
		LocalImage:  true,
	}); err != nil {
		t.Fatalf("deploy webonly: %v", err)
	}
	fr.cmds = nil
	db.setDisplaced("app_webonly_web-blue.service")
	if err := eng.Start(t.Context(), "webonly"); err != nil {
		t.Fatalf("idempotent start webonly: %v", err)
	}
	if slices.ContainsFunc(fr.cmds, func(c string) bool {
		return strings.Contains(c, "restart app_webonly_web-blue.service")
	}) {
		t.Fatalf("idempotent start on running web-only app must not restart displaced web-blue; cmds=%v", fr.cmds)
	}
	if !slices.ContainsFunc(fr.cmds, func(c string) bool {
		return strings.Contains(c, "start app_webonly_web-blue.service")
	}) {
		t.Fatalf("expected idempotent start to run non-disruptive start on web-blue; cmds=%v", fr.cmds)
	}

	// 2. Multi-unit app (web + addon) already running: both web and addon are displaced
	// (may be in different old namespaces), so `sublet start` MUST still restart both.
	multiManifest := []byte(`
app = "multiapp"
[[routes]]
port = 3000
domains = ["multiapp.example.com"]
[web]
[addons.cache]
image = "redis:7-alpine"
`)
	if _, err := eng.Deploy(t.Context(), Request{
		ManifestRaw: multiManifest,
		Image:       "localhost/sublet-multiapp:v1",
		LocalImage:  true,
	}); err != nil {
		t.Fatalf("deploy multiapp: %v", err)
	}
	fr.cmds = nil
	db.setDisplaced("app_multiapp_addon-cache.service", "app_multiapp_web-blue.service")
	if err := eng.Start(t.Context(), "multiapp"); err != nil {
		t.Fatalf("start multiapp (both displaced): %v", err)
	}
	for _, want := range []string{"restart app_multiapp_addon-cache.service", "restart app_multiapp_web-blue.service"} {
		if !slices.ContainsFunc(fr.cmds, func(c string) bool {
			return strings.Contains(c, want)
		}) {
			t.Fatalf("multi-unit start with displaced units must run %q; cmds=%v", want, fr.cmds)
		}
	}

	// 3. Multi-unit app where addon was externally stopped (not in displaced) and web is displaced:
	// starting the stopped addon places it in the live netns (topology change), so `sublet start`
	// MUST start addon-cache AND restart displaced web-blue.
	fr.cmds = nil
	db.setDisplaced("app_multiapp_web-blue.service")
	if err := eng.Start(t.Context(), "multiapp"); err != nil {
		t.Fatalf("start multiapp (stopped addon + displaced web): %v", err)
	}
	if !slices.ContainsFunc(fr.cmds, func(c string) bool {
		return strings.Contains(c, "start app_multiapp_addon-cache.service")
	}) {
		t.Fatalf("expected start of stopped addon-cache; cmds=%v", fr.cmds)
	}
	if !slices.ContainsFunc(fr.cmds, func(c string) bool {
		return strings.Contains(c, "restart app_multiapp_web-blue.service")
	}) {
		t.Fatalf("expected restart of displaced web-blue when stopped addon is started; cmds=%v", fr.cmds)
	}
}

func TestBlueGreenPostCommitWorkersBeforeDrainAndObsoleteAfterDrain(t *testing.T) {
	t.Parallel()
	fr := &fakeRunner{}
	eng, _, _ := newTestEngine(t, fr, func(_ *http.Request) (*http.Response, error) {
		return httpResp(http.StatusOK), nil
	})

	v1Manifest := []byte(`
app = "worder"
[deploy]
strategy = "blue-green"
[[routes]]
port = 3000
domains = ["worder.example.com"]
[web]
healthcheck = "/healthz"
[workers.bg]
command = ["worker", "--v1"]
[workers.old]
command = ["old-worker"]
`)
	v2Manifest := []byte(`
app = "worder"
[deploy]
strategy = "blue-green"
[[routes]]
port = 3000
domains = ["worder.example.com"]
[web]
healthcheck = "/healthz"
[workers.bg]
command = ["worker", "--v2"]
[cron.tick]
schedule = "@hourly"
command = ["cron"]
`)

	if _, err := eng.Deploy(t.Context(), Request{
		ManifestRaw: v1Manifest,
		Image:       "localhost/sublet-worder:v1",
		LocalImage:  true,
	}); err != nil {
		t.Fatalf("deploy v1: %v", err)
	}

	// 1. Committed worker restart must happen BEFORE draining old web-blue, while
	// obsolete worker stop and cron timer activation happen AFTER draining old web-blue.
	fr.cmds = nil
	if _, err := eng.Deploy(t.Context(), Request{
		ManifestRaw: v2Manifest,
		Image:       "localhost/sublet-worder:v2",
		LocalImage:  true,
	}); err != nil {
		t.Fatalf("deploy v2: %v", err)
	}

	idxOf := func(substr string) int {
		for i, c := range fr.cmds {
			if strings.Contains(c, substr) {
				return i
			}
		}
		return -1
	}
	idxWorkerRestart := idxOf("restart app_worder_worker-bg.service")
	idxDrainOldWeb := idxOf("stop app_worder_web-blue.service")
	idxObsoleteStop := idxOf("stop app_worder_worker-old.service")
	idxCronEnable := idxOf("enable --now app_worder_cron-tick.timer")
	if idxWorkerRestart < 0 || idxDrainOldWeb < 0 || idxObsoleteStop < 0 || idxCronEnable < 0 {
		t.Fatalf("missing expected post-commit commands: worker=%d drain=%d obsolete=%d cron=%d\ncmds=%v",
			idxWorkerRestart, idxDrainOldWeb, idxObsoleteStop, idxCronEnable, fr.cmds)
	}
	if idxWorkerRestart >= idxDrainOldWeb {
		t.Fatalf("expected committed worker restart (%d) BEFORE old web drain (%d)\ncmds=%v",
			idxWorkerRestart, idxDrainOldWeb, fr.cmds)
	}
	if idxObsoleteStop <= idxDrainOldWeb {
		t.Fatalf("expected obsolete worker stop (%d) AFTER old web drain (%d)\ncmds=%v",
			idxObsoleteStop, idxDrainOldWeb, fr.cmds)
	}
	if idxCronEnable <= idxDrainOldWeb {
		t.Fatalf("expected cron enable (%d) AFTER old web drain (%d)\ncmds=%v",
			idxCronEnable, idxDrainOldWeb, fr.cmds)
	}

	// 2. A failed worker restart must still proceed to drain old web-green and report
	// a post-commit warning in stage "workers".
	fr.cmds = nil
	fr.failWhen = func(cmd backend.Cmd) error {
		if strings.Contains(strings.Join(cmd.Args, " "), "restart app_worder_worker-bg.service") {
			return errors.New("injected worker restart failure")
		}
		return nil
	}
	res3, err := eng.Deploy(t.Context(), Request{
		ManifestRaw: v2Manifest,
		Image:       "localhost/sublet-worder:v3",
		LocalImage:  true,
	})
	fr.failWhen = nil
	if _, ok := errors.AsType[*PostCommitWarningError](err); !ok {
		t.Fatalf("expected *PostCommitWarningError on worker restart failure, got %v", err)
	}
	if res3 == nil || res3.WarningStage != "workers" {
		t.Fatalf("expected WarningStage=workers, got %+v", res3)
	}
	if idxOf("stop app_worder_web-green.service") < 0 {
		t.Fatalf("expected old web-green drain to still run after worker restart failure; cmds=%v", fr.cmds)
	}

	// 3. A failed worker daemon-reload must NOT fall through to restarting workers
	// (which would bounce a healthy worker onto the previous release's loaded unit),
	// and must still drain old web-blue.
	fr.cmds = nil
	reloads := 0
	fr.failWhen = func(cmd backend.Cmd) error {
		if cmd.Name == "systemctl" && slices.Contains(cmd.Args, "daemon-reload") {
			reloads++
			// Reload #1 is candidate staging; reload #2 is convergePostCommitWorkers.
			if reloads == 2 {
				return errors.New("injected worker daemon-reload failure")
			}
		}
		return nil
	}
	res4, err := eng.Deploy(t.Context(), Request{
		ManifestRaw: v2Manifest,
		Image:       "localhost/sublet-worder:v4",
		LocalImage:  true,
	})
	fr.failWhen = nil
	if _, ok := errors.AsType[*PostCommitWarningError](err); !ok {
		t.Fatalf("expected *PostCommitWarningError on worker daemon-reload failure, got %v", err)
	}
	if res4 == nil || res4.WarningStage != "workers" {
		t.Fatalf("expected WarningStage=workers, got %+v", res4)
	}
	if idxOf("restart app_worder_worker-bg.service") >= 0 {
		t.Fatalf("worker daemon-reload failure must skip worker restart to avoid restarting from stale loaded unit; cmds=%v", fr.cmds)
	}
	if idxOf("stop app_worder_web-blue.service") < 0 {
		t.Fatalf("expected old web-blue drain to still run after worker daemon-reload failure; cmds=%v", fr.cmds)
	}
}

func TestPostCommitNetNSSplitWarningOnly(t *testing.T) {
	t.Parallel()
	fr := &fakeRunner{}
	eng, _, _ := newTestEngine(t, fr, func(_ *http.Request) (*http.Response, error) {
		return httpResp(http.StatusOK), nil
	})
	db := &displacedUnitsBackend{Backend: eng.Backend}
	eng.Backend = db

	manifestRaw := []byte(`
app = "splitwarn"
[deploy]
strategy = "blue-green"
[[routes]]
port = 3000
domains = ["splitwarn.example.com"]
[web]
healthcheck = "/healthz"
[workers.bg]
command = ["worker"]
`)

	if _, err := eng.Deploy(t.Context(), Request{
		ManifestRaw: manifestRaw,
		Image:       "localhost/sublet-splitwarn:v1",
		LocalImage:  true,
	}); err != nil {
		t.Fatalf("deploy v1: %v", err)
	}

	// Case 1: Mixed state (committed web-green displaced, worker-bg verified active/running) ->
	// emit warning-only in stage "network" phrasing "possible post-commit rootless-netns split",
	// do NOT restart web-green again, and keep RejoinedDisplacedWeb=false.
	fr.cmds = nil
	fr.respondTo = func(cmd backend.Cmd) (backend.Result, bool) {
		if cmd.Name == "systemctl" && slices.Contains(cmd.Args, "show") && slices.Contains(cmd.Args, "--property=Id,ActiveState,SubState") {
			return backend.Result{Stdout: "Id=app_splitwarn_worker-bg.service\nActiveState=active\nSubState=running\n"}, true
		}
		return backend.Result{}, false
	}
	db.setDisplaced("app_splitwarn_web-green.service")
	res2, err := eng.Deploy(t.Context(), Request{
		ManifestRaw: manifestRaw,
		Image:       "localhost/sublet-splitwarn:v2",
		LocalImage:  true,
	})
	fr.respondTo = nil
	if _, ok := errors.AsType[*PostCommitWarningError](err); !ok {
		t.Fatalf("expected *PostCommitWarningError on mixed post-commit netns split, got %v", err)
	}
	if res2 == nil || res2.WarningStage != "network" || !strings.Contains(res2.Warning, "possible post-commit rootless-netns split") {
		t.Fatalf("unexpected warning result: %+v", res2)
	}
	webRestarts := 0
	for _, c := range fr.cmds {
		if strings.Contains(c, "restart app_splitwarn_web-green.service") {
			webRestarts++
		}
	}
	if webRestarts != 1 {
		t.Fatalf("post-commit netns check must be warning-only (expected exactly 1 candidate restart of web-green, got %d); cmds=%v", webRestarts, fr.cmds)
	}

	evs, err := eng.Telemetry.ReadDeploys("splitwarn", 5)
	if err != nil || len(evs) == 0 {
		t.Fatalf("ReadDeploys: %v", err)
	}
	if evs[0].RejoinedDisplacedWeb {
		t.Fatalf("post-commit netns warning must not set RejoinedDisplacedWeb=true: %+v", evs[0])
	}

	// Case 2: Displaced web-blue + failed/stopped worker-bg -> must NOT emit a false-positive
	// split warning naming the stopped worker as live.
	fr.cmds = nil
	fr.respondTo = func(cmd backend.Cmd) (backend.Result, bool) {
		if cmd.Name == "systemctl" && slices.Contains(cmd.Args, "show") && slices.Contains(cmd.Args, "--property=Id,ActiveState,SubState") {
			return backend.Result{Stdout: "Id=app_splitwarn_worker-bg.service\nActiveState=failed\nSubState=failed\n"}, true
		}
		return backend.Result{}, false
	}
	db.setDisplaced("app_splitwarn_web-blue.service")
	if _, err := eng.Deploy(t.Context(), Request{
		ManifestRaw: manifestRaw,
		Image:       "localhost/sublet-splitwarn:v3-stopped-worker",
		LocalImage:  true,
	}); err != nil {
		t.Fatalf("displaced web with failed/stopped worker must not emit split warning, got %v", err)
	}
	fr.respondTo = nil

	// Case 3: All committed bridge units displaced (web-green + worker-bg) -> placement
	// unknown (may be co-located); must NOT emit warning or extra restarts.
	fr.cmds = nil
	db.setDisplaced("app_splitwarn_web-green.service", "app_splitwarn_worker-bg.service")
	if _, err := eng.Deploy(t.Context(), Request{
		ManifestRaw: manifestRaw,
		Image:       "localhost/sublet-splitwarn:v4",
		LocalImage:  true,
	}); err != nil {
		t.Fatalf("all-displaced committed units must not warn, got %v", err)
	}

	// Case 4: Only the drained old slot (web-green) appears displaced while committed
	// web-blue + worker-bg are live -> must NOT emit warning.
	fr.cmds = nil
	db.setDisplaced("app_splitwarn_web-green.service")
	if _, err := eng.Deploy(t.Context(), Request{
		ManifestRaw: manifestRaw,
		Image:       "localhost/sublet-splitwarn:v5",
		LocalImage:  true,
	}); err != nil {
		t.Fatalf("drained old slot in displaced set must not warn, got %v", err)
	}
}
