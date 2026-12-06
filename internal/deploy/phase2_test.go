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
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/benalbrecht/sublet/internal/atomicfile"
	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/backend/backendtest"
	"github.com/benalbrecht/sublet/internal/quadlet"
	"github.com/benalbrecht/sublet/internal/secrets"
	"github.com/benalbrecht/sublet/internal/state"
	"github.com/benalbrecht/sublet/internal/state/statetest"
	"github.com/benalbrecht/sublet/internal/telemetry"
	"github.com/benalbrecht/sublet/internal/traefik"
)

func TestPhase2FailedBlueGreenDrainPreservesUnitStripsInstallProtectsSecretsAndWarns(t *testing.T) {
	fr := &fakeRunner{secrets: map[string]struct{}{}}
	eng, _, _ := newTestEngine(t, fr, func(_ *http.Request) (*http.Response, error) {
		return httpResp(http.StatusOK), nil
	})

	// Pre-set secret V1_KEY before deploy v1.
	var oldSecName string
	if err := eng.Store.WithEnsuredApp("demo", eng.Backend.UIDOffsetForApp, func(tx *state.AppTx) error {
		meta := tx.Meta()
		var err error
		oldSecName, _, err = eng.Secrets.Set(t.Context(), meta, "API_KEY", secrets.NewSecretValue("val-v1"))
		if err != nil {
			return err
		}
		return tx.SaveMeta(meta)
	}); err != nil {
		t.Fatalf("set v1 secret: %v", err)
	}

	manifestV1 := []byte(`
app = "demo"
domains = ["demo.example.com"]
[web]
port = 3000
healthcheck = "/healthz"
[workers.jobs]
command = "work"
[cron.nightly]
on_calendar = "daily"
command = "cleanup"
`)
	if _, err := eng.Deploy(t.Context(), Request{
		ManifestRaw: manifestV1,
		Image:       "localhost/sublet-demo:v1",
		LocalImage:  true,
	}); err != nil {
		t.Fatalf("deploy v1: %v", err)
	}

	// Rotate secret before v2 so v1 web unit references oldSecName while v2 references newSecName.
	var newSecName string
	if err := eng.Store.WithExistingApp("demo", func(tx *state.AppTx) error {
		meta := tx.Meta()
		var err error
		newSecName, _, err = eng.Secrets.Set(t.Context(), meta, "API_KEY", secrets.NewSecretValue("val-v2"))
		if err != nil {
			return err
		}
		return tx.SaveMeta(meta)
	}); err != nil {
		t.Fatalf("rotate secret: %v", err)
	}
	if oldSecName == newSecName {
		t.Fatalf("expected rotated secret name to change, both %q", oldSecName)
	}

	// Inject stop failure on old blue slot during v2 deploy.
	fr.failWhen = func(cmd backend.Cmd) error {
		if cmd.Name == "systemctl" && slices.Contains(cmd.Args, "stop") && slices.Contains(cmd.Args, "app_demo_web-blue.service") {
			return errors.New("systemd timeout stopping old blue slot")
		}
		return nil
	}

	res2, err := eng.Deploy(t.Context(), Request{
		ManifestRaw: manifestV1,
		Image:       "localhost/sublet-demo:v2",
		LocalImage:  true,
	})
	warnErr, ok := errors.AsType[*PostCommitWarningError](err)
	if !ok {
		t.Fatalf("expected *PostCommitWarningError on failed drain, got %v", err)
	}
	if res2 == nil || res2.ActiveSlot != state.SlotGreen || res2.Warning == "" || res2.WarningStage != "drain" {
		t.Fatalf("unexpected warning result: %+v (warnErr=%+v)", res2, warnErr)
	}

	// Audit log must record result="warn" and stage="drain".
	events, err := eng.Telemetry.ReadDeploys("demo", 5)
	if err != nil || len(events) == 0 {
		t.Fatalf("ReadDeploys: %v (len=%d)", err, len(events))
	}
	lastEv := events[0]
	if lastEv.Result != "warn" || lastEv.ErrorStage != "drain" {
		t.Fatalf("expected warn/drain audit event, got %+v", lastEv)
	}

	// Old blue web unit MUST remain on disk WITHOUT [Install], while active green HAS [Install].
	oldWebRaw, err := quadlet.ReadTargetUnit(eng.Backend.Systemd(), "app_demo_web-blue.container")
	if err != nil {
		t.Fatalf("expected surviving app_demo_web-blue.container on disk: %v", err)
	}
	if strings.Contains(string(oldWebRaw), "[Install]") || strings.Contains(string(oldWebRaw), "WantedBy=default.target") {
		t.Fatalf("old web-blue unit still has [Install] after SaveMeta:\n%s", oldWebRaw)
	}
	newWebRaw, err := quadlet.ReadTargetUnit(eng.Backend.Systemd(), "app_demo_web-green.container")
	if err != nil {
		t.Fatalf("read active web-green unit: %v", err)
	}
	if !strings.Contains(string(newWebRaw), "[Install]\nWantedBy=default.target") {
		t.Fatalf("active web-green unit missing [Install]:\n%s", newWebRaw)
	}

	// Workers and cron MUST still have converged to v2 best-effort!
	workerRaw, err := quadlet.ReadTargetUnit(eng.Backend.Systemd(), "app_demo_worker-jobs.container")
	if err != nil || !strings.Contains(string(workerRaw), "Image=localhost/sublet-demo:v2") {
		t.Fatalf("worker did not converge to v2: err=%v\n%s", err, workerRaw)
	}
	if !slices.ContainsFunc(fr.cmds, func(c string) bool {
		return strings.Contains(c, "restart app_demo_worker-jobs.service")
	}) {
		t.Fatalf("expected worker restart during best-effort post-commit convergence; cmds=%v", fr.cmds)
	}

	// Surviving old-slot secret MUST NOT have been pruned!
	if _, stillExists := fr.secrets[oldSecName]; !stillExists {
		t.Fatalf("old secret %q referenced by surviving web-blue unit was prematurely pruned!", oldSecName)
	}
	if _, activeExists := fr.secrets[newSecName]; !activeExists {
		t.Fatalf("active secret %q missing!", newSecName)
	}

	// QueryLiveStatus MUST batch-query BOTH web-blue and web-green and flag the stray active inactive slot.
	fr.failWhen = nil
	fr.respondTo = func(cmd backend.Cmd) (backend.Result, bool) {
		if cmd.Name == "systemctl" && slices.Contains(cmd.Args, "show") {
			var b strings.Builder
			for _, u := range cmd.Args {
				if strings.HasPrefix(u, "app_demo_") {
					fmt.Fprintf(&b, "Id=%s\nLoadState=loaded\nActiveState=active\nSubState=running\n\n", u)
				}
			}
			return backend.Result{Stdout: b.String()}, true
		}
		return backend.Result{}, false
	}
	metaDemo, err := eng.Store.LoadMeta("demo")
	if err != nil {
		t.Fatalf("LoadMeta demo: %v", err)
	}
	liveMap := QueryLiveStatus(t.Context(), eng.Backend.Systemd(), eng.Runner, []*state.Meta{metaDemo})
	live := liveMap["demo"]
	if !live.Drifted || !strings.Contains(live.Display, "stray") {
		t.Fatalf("expected QueryLiveStatus to flag stray active inactive web-blue slot, got %+v", live)
	}

	// Next deploy (v3 back to blue) MUST use `restart` on candidate web-blue and succeed cleanly!
	fr.cmds = nil
	fr.respondTo = nil
	res3, err := eng.Deploy(t.Context(), Request{
		ManifestRaw: manifestV1,
		Image:       "localhost/sublet-demo:v3",
		LocalImage:  true,
	})
	if err != nil {
		t.Fatalf("deploy v3: %v", err)
	}
	if res3.ActiveSlot != state.SlotBlue {
		t.Fatalf("expected v3 on blue slot, got %s", res3.ActiveSlot)
	}
	if !slices.ContainsFunc(fr.cmds, func(c string) bool {
		return strings.Contains(c, "restart app_demo_web-blue.service")
	}) {
		t.Fatalf("expected deploy v3 to restart candidate web-blue; cmds=%v", fr.cmds)
	}
}

func TestPhase2AddonDiffRestartAndSymmetricRollback(t *testing.T) {
	healthy := true
	fr := &fakeRunner{}
	eng, _, _ := newTestEngine(t, fr, func(_ *http.Request) (*http.Response, error) {
		if healthy {
			return httpResp(http.StatusOK), nil
		}
		return httpResp(http.StatusServiceUnavailable), nil
	})

	manifestV1 := []byte(`
app = "shop"
domains = ["shop.example.com"]
[deploy]
deploy_timeout = "30ms"
[web]
port = 3000
healthcheck = "/healthz"
[addons.redis]
image = "docker.io/library/redis:7-alpine"
`)
	if _, err := eng.Deploy(t.Context(), Request{
		ManifestRaw: manifestV1,
		Image:       "localhost/sublet-shop:v1",
		LocalImage:  true,
	}); err != nil {
		t.Fatalf("deploy v1: %v", err)
	}
	// Initial deploy starts (not restarts) new addon.
	if !slices.ContainsFunc(fr.cmds, func(c string) bool {
		return strings.Contains(c, "start app_shop_addon-redis.service") && !strings.Contains(c, "restart app_shop_addon-redis.service")
	}) {
		t.Fatalf("expected v1 to start new addon redis; cmds=%v", fr.cmds)
	}

	// Deploy v2 changing redis image, with failing candidate healthcheck!
	fr.cmds = nil
	healthy = false
	manifestV2 := []byte(`
app = "shop"
domains = ["shop.example.com"]
[deploy]
deploy_timeout = "30ms"
[web]
port = 3000
healthcheck = "/healthz"
[addons.redis]
image = "docker.io/library/redis:7.4-alpine"
`)
	if _, err := eng.Deploy(t.Context(), Request{
		ManifestRaw: manifestV2,
		Image:       "localhost/sublet-shop:v2",
		LocalImage:  true,
	}); err == nil {
		t.Fatal("expected v2 deploy with failing healthcheck to fail")
	}

	// Count `restart app_shop_addon-redis.service`: MUST occur TWICE
	// (once in Phase 2 for the modified addon, and once symmetrically in restoreUnitSnapshot!).
	addonRestarts := 0
	for _, c := range fr.cmds {
		if strings.Contains(c, "restart app_shop_addon-redis.service") {
			addonRestarts++
		}
	}
	if addonRestarts != 2 {
		t.Fatalf("expected 2 restarts of modified addon redis (stage + rollback), got %d; cmds=%v", addonRestarts, fr.cmds)
	}
	addonRaw, err := quadlet.ReadTargetUnit(eng.Backend.Systemd(), "app_shop_addon-redis.container")
	if err != nil || !strings.Contains(string(addonRaw), "Image=docker.io/library/redis:7-alpine") {
		t.Fatalf("expected addon unit restored to redis:7-alpine; err=%v\n%s", err, addonRaw)
	}
}

func TestPhase2StoppedAppFailedDeployStopsRestartedAddon(t *testing.T) {
	failHealth := false
	fr := &fakeRunner{}
	eng, _, _ := newTestEngine(t, fr, func(_ *http.Request) (*http.Response, error) {
		if failHealth {
			return httpResp(http.StatusInternalServerError), nil
		}
		return httpResp(http.StatusOK), nil
	})

	manifestV1 := []byte(`
app = "stoppedshop"
domains = ["stoppedshop.example.com"]
[deploy]
strategy = "recreate"
auto_rollback = true
deploy_timeout = "30ms"
[web]
port = 3000
healthcheck = "/healthz"
[addons.redis]
image = "docker.io/library/redis:7-alpine"
`)
	if _, err := eng.Deploy(t.Context(), Request{
		ManifestRaw: manifestV1,
		Image:       "localhost/sublet-stoppedshop:v1",
		LocalImage:  true,
	}); err != nil {
		t.Fatalf("v1 deploy: %v", err)
	}
	if err := eng.Stop(t.Context(), "stoppedshop"); err != nil {
		t.Fatalf("stop: %v", err)
	}

	fr.cmds = nil
	failHealth = true
	if _, err := eng.Deploy(t.Context(), Request{
		ManifestRaw: manifestV1,
		Image:       "localhost/sublet-stoppedshop:v2",
		LocalImage:  true,
	}); err == nil {
		t.Fatal("expected v2 deploy on stopped app with failing healthcheck to fail")
	}

	stoppedAddon := false
	for _, c := range fr.cmds {
		if strings.Contains(c, "stop app_stoppedshop_addon-redis.service") {
			stoppedAddon = true
			break
		}
	}
	if !stoppedAddon {
		t.Fatalf("expected rollback of failed deploy on stopped app to stop addon-redis; cmds=%v", fr.cmds)
	}
}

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
domains = ["netapp.example.com"]
[web]
port = 3000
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
domains = ["splitapp.example.com"]
[web]
port = 3000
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
domains = ["bgheal.example.com"]
[web]
port = 3000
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
domains = ["retaddon.example.com"]
[web]
port = 3000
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
	if !strings.Contains(string(routeAfter), fmt.Sprintf("127.0.0.1:%d", res1.ActivePort)) {
		t.Fatalf("expected Traefik route to still serve v1 port %d, got:\n%s", res1.ActivePort, string(routeAfter))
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
	db := &displacedUnitsBackend{Backend: eng.Backend}
	eng.Backend = db
	telStore, err := telemetry.Open(t.TempDir())
	if err != nil {
		t.Fatalf("open telemetry: %v", err)
	}
	t.Cleanup(func() { _ = telStore.Close() })
	eng.Telemetry = telStore

	withAddon := []byte(`
app = "rbcheck"
domains = ["rbcheck.example.com"]
[web]
port = 3000
healthcheck = "/healthz"
[deploy]
strategy = "blue-green"
deploy_timeout = "50ms"
[addons.cache]
image = "redis:7-alpine"
`)
	withoutAddon := []byte(`
app = "rbcheck"
domains = ["rbcheck.example.com"]
[web]
port = 3000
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
domains = ["webonly.example.com"]
[web]
port = 3000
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
domains = ["multiapp.example.com"]
[web]
port = 3000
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

func TestPhase2RecreateExclusiveWindowAndAutoRollbackRestoresAll(t *testing.T) {
	var unitDir string
	fr := &fakeRunner{}
	eng, uDir, traefikDir := newTestEngine(t, fr, func(_ *http.Request) (*http.Response, error) {
		raw, err := os.ReadFile(filepath.Join(unitDir, quadlet.WebUnitFile("rec", state.SlotBlue)))
		if err == nil && strings.Contains(string(raw), ":v1") {
			return httpResp(http.StatusOK), nil
		}
		return httpResp(http.StatusServiceUnavailable), nil
	})
	unitDir = uDir

	v1 := []byte(`
app = "rec"
domains = ["v1.example.com"]
[deploy]
strategy = "recreate"
deploy_timeout = "30ms"
[web]
port = 3000
healthcheck = "/healthz"
[workers.jobs]
command = "work-v1"
[cron.nightly]
on_calendar = "daily"
command = "clean-v1"
`)
	if _, err := eng.Deploy(t.Context(), Request{
		ManifestRaw: v1,
		Image:       "localhost/sublet-rec:v1",
		LocalImage:  true,
	}); err != nil {
		t.Fatalf("deploy v1: %v", err)
	}
	v1Route, err := os.ReadFile(filepath.Join(traefikDir, "rec.yml"))
	if err != nil {
		t.Fatalf("read v1 route: %v", err)
	}

	// Deploy v2 with release hook and failing healthcheck (auto_rollback=true by default).
	fr.cmds = nil
	v2 := []byte(`
app = "rec"
domains = ["v2.example.com"]
[deploy]
strategy = "recreate"
auto_rollback = true
deploy_timeout = "30ms"
release = "migrate-up"
[web]
port = 3000
healthcheck = "/healthz"
[workers.jobs]
command = "work-v2"
[cron.nightly]
on_calendar = "daily"
command = "clean-v2"
`)
	_, err = eng.Deploy(t.Context(), Request{
		ManifestRaw: v2,
		Image:       "localhost/sublet-rec:v2",
		LocalImage:  true,
	})
	if err == nil {
		t.Fatal("expected v2 recreate deploy to fail healthcheck")
	}
	if !strings.Contains(err.Error(), "deploy.release already executed") {
		t.Fatalf("expected auto-rollback error to note deploy.release already executed, got: %v", err)
	}

	// Verify exclusive recreate window ordering: web, worker, cron .timer, and cron .service
	// MUST all be stopped BEFORE the release hook runs!
	releaseIdx := slices.IndexFunc(fr.cmds, func(c string) bool {
		return strings.Contains(c, "app_rec_release_")
	})
	if releaseIdx < 0 {
		t.Fatalf("expected release hook command in cmds: %v", fr.cmds)
	}
	for _, stoppedUnit := range []string{
		"stop app_rec_web-blue.service",
		"stop app_rec_worker-jobs.service",
		"disable --now app_rec_cron-nightly.timer",
		"stop app_rec_cron-nightly.service",
	} {
		idx := slices.IndexFunc(fr.cmds, func(c string) bool { return strings.Contains(c, stoppedUnit) })
		if idx < 0 || idx > releaseIdx {
			t.Fatalf("expected %q before release hook (idx=%d, releaseIdx=%d); cmds=%v", stoppedUnit, idx, releaseIdx, fr.cmds)
		}
	}

	// Verify auto_rollback restored web, worker, cron timer, and exact v1 Traefik route.
	afterRelease := fr.cmds[releaseIdx+1:]
	for _, wantRestore := range []string{
		"restart app_rec_web-blue.service",
		"restart app_rec_worker-jobs.service",
		"enable --now app_rec_cron-nightly.timer",
	} {
		if !slices.ContainsFunc(afterRelease, func(c string) bool { return strings.Contains(c, wantRestore) }) {
			t.Fatalf("expected auto_rollback command %q after release hook; cmds=%v", wantRestore, afterRelease)
		}
	}
	gotRoute, err := os.ReadFile(filepath.Join(traefikDir, "rec.yml"))
	if err != nil {
		t.Fatalf("read restored route: %v", err)
	}
	if string(gotRoute) != string(v1Route) {
		t.Fatalf("expected exact v1 route restored after auto_rollback:\nwant:\n%s\ngot:\n%s", v1Route, gotRoute)
	}
}

func TestPhase2RollbackSkipsReleaseHookByDefaultAndClaimsDomains(t *testing.T) {
	fr := &fakeRunner{}
	eng, _, _ := newTestEngine(t, fr, func(_ *http.Request) (*http.Response, error) {
		return httpResp(http.StatusOK), nil
	})

	v1 := []byte(`
app = "rbapp"
domains = ["v1.example.com"]
[deploy]
release = "migrate"
[web]
port = 3000
healthcheck = "/healthz"
`)
	v2 := []byte(`
app = "rbapp"
domains = ["v2.example.com"]
[deploy]
release = "migrate"
[web]
port = 3000
healthcheck = "/healthz"
`)
	if _, err := eng.Deploy(t.Context(), Request{ManifestRaw: v1, Image: "localhost/sublet-rbapp:v1", LocalImage: true}); err != nil {
		t.Fatalf("deploy v1: %v", err)
	}
	if _, err := eng.Deploy(t.Context(), Request{ManifestRaw: v2, Image: "localhost/sublet-rbapp:v2", LocalImage: true}); err != nil {
		t.Fatalf("deploy v2: %v", err)
	}

	// Default Rollback MUST skip deploy.release and reclaim v1.example.com.
	fr.cmds = nil
	if _, err := eng.Rollback(t.Context(), "rbapp", "", RollbackOptions{}); err != nil {
		t.Fatalf("default rollback: %v", err)
	}
	if slices.ContainsFunc(fr.cmds, func(c string) bool { return strings.Contains(c, "app_rbapp_release_") }) {
		t.Fatalf("default Rollback unexpectedly ran deploy.release! cmds=%v", fr.cmds)
	}

	// Rollback with RunReleaseHook=true MUST run deploy.release.
	fr.cmds = nil
	if _, err := eng.Rollback(t.Context(), "rbapp", "", RollbackOptions{RunReleaseHook: true}); err != nil {
		t.Fatalf("rollback with RunReleaseHook: %v", err)
	}
	if !slices.ContainsFunc(fr.cmds, func(c string) bool { return strings.Contains(c, "app_rbapp_release_") }) {
		t.Fatalf("expected Rollback(RunReleaseHook: true) to run deploy.release; cmds=%v", fr.cmds)
	}

	// Now rbapp is back on v2 (v2.example.com), so v1.example.com is free.
	// Claim v1.example.com from another app ("squatter") and verify Rollback rejects!
	squatter := []byte(`
app = "squatter"
domains = ["v1.example.com"]
[web]
port = 3000
healthcheck = "/healthz"
`)
	if _, err := eng.Deploy(t.Context(), Request{ManifestRaw: squatter, Image: "localhost/sublet-squatter:v1", LocalImage: true}); err != nil {
		t.Fatalf("deploy squatter: %v", err)
	}
	if _, err := eng.Rollback(t.Context(), "rbapp", "", RollbackOptions{}); err == nil || !strings.Contains(err.Error(), "v1.example.com") {
		t.Fatalf("expected domain conflict error mentioning v1.example.com, got %v", err)
	}
}

func TestPhase2VolumeOwnersDriftGateAndRuntimeChown(t *testing.T) {
	fr := &fakeRunner{}
	eng, _, _ := newTestEngine(t, fr, func(_ *http.Request) (*http.Response, error) {
		return httpResp(http.StatusOK), nil
	})

	manifestRaw := []byte(`
app = "volapp"
domains = ["volapp.example.com"]
[web]
port = 3000
healthcheck = "/healthz"
volumes = ["uploads:/app/uploads"]
`)
	// v1 deploys as UID 0 / GID 0 (ImageUserKnown=true).
	if _, err := eng.Deploy(t.Context(), Request{
		ManifestRaw:    manifestRaw,
		Image:          "localhost/sublet-volapp:v1",
		LocalImage:     true,
		ImageUID:       0,
		ImageGID:       0,
		ImageUserKnown: true,
	}); err != nil {
		t.Fatalf("deploy v1: %v", err)
	}

	// Verify meta recorded VolumeOwners["uploads"] = "0:0".
	meta, err := eng.Store.LoadMeta("volapp")
	if err != nil {
		t.Fatal(err)
	}
	if got := meta.VolumeOwners["uploads"]; got != "0:0" {
		t.Fatalf("VolumeOwners[uploads] = %q, want 0:0", got)
	}

	// v2 with same UID 0 / GID 0 succeeds cleanly even if container chowned mountpoint at runtime.
	if _, err := eng.Deploy(t.Context(), Request{
		ManifestRaw:    manifestRaw,
		Image:          "localhost/sublet-volapp:v2",
		LocalImage:     true,
		ImageUID:       0,
		ImageGID:       0,
		ImageUserKnown: true,
	}); err != nil {
		t.Fatalf("deploy v2 with same owner: %v", err)
	}

	// v3 switches image USER 0 -> 1000 without explicit uid/gid in manifest -> MUST fail fast with hint!
	_, err = eng.Deploy(t.Context(), Request{
		ManifestRaw:    manifestRaw,
		Image:          "localhost/sublet-volapp:v3",
		LocalImage:     true,
		ImageUID:       1000,
		ImageGID:       1000,
		ImageUserKnown: true,
	})
	if err == nil {
		t.Fatal("expected volume owner drift error on USER 0 -> 1000")
	}
	if !strings.Contains(err.Error(), "uploads:/app/uploads:uid=1000,gid=1000") {
		t.Fatalf("expected explicit volume hint in error, got: %v", err)
	}
}

func TestPhase2SaveMetaFailureRollsBackBlueGreenAndRecreate(t *testing.T) {
	for _, strat := range []string{"blue-green", "recreate"} {
		t.Run(strat, func(t *testing.T) {
			fr := &fakeRunner{}
			var onV2Health func()
			eng, _, traefikDir := newTestEngine(t, fr, func(_ *http.Request) (*http.Response, error) {
				if onV2Health != nil {
					onV2Health()
				}
				return httpResp(http.StatusOK), nil
			})

			v1 := []byte(fmt.Sprintf(`
app = "meta"
domains = ["v1.example.com"]
[deploy]
strategy = %q
[web]
port = 3000
healthcheck = "/healthz"
`, strat))
			if _, err := eng.Deploy(t.Context(), Request{ManifestRaw: v1, Image: "localhost/sublet-meta:v1", LocalImage: true}); err != nil {
				t.Fatalf("deploy v1: %v", err)
			}
			v1Route, err := os.ReadFile(filepath.Join(traefikDir, "meta.yml"))
			if err != nil {
				t.Fatal(err)
			}
			v1Web, err := quadlet.ReadTargetUnit(eng.Backend.Systemd(), "app_meta_web-blue.container")
			if err != nil {
				t.Fatal(err)
			}

			// Right as v2's healthcheck passes, chmod apps/meta to 0500 while leaving
			// apps/meta/releases at 0700: StageRelease and Traefik.WriteApp succeed,
			// then tx.SaveMeta fails atomically and rollbackBeforeCommit must restore v1!
			appDir := filepath.Join(eng.Store.BaseDir(), "apps", "meta")
			t.Cleanup(func() { _ = os.Chmod(appDir, 0o700) })
			var once sync.Once
			onV2Health = func() {
				once.Do(func() {
					_ = os.Chmod(appDir, 0o500)
				})
			}

			v2 := []byte(fmt.Sprintf(`
app = "meta"
domains = ["v2.example.com"]
[deploy]
strategy = %q
[web]
port = 3000
healthcheck = "/healthz"
`, strat))
			_, err = eng.Deploy(t.Context(), Request{ManifestRaw: v2, Image: "localhost/sublet-meta:v2", LocalImage: true})
			_ = os.Chmod(appDir, 0o700)
			if err == nil {
				t.Fatal("expected SaveMeta failure to fail deploy")
			}

			// Verify Traefik route and live units were rolled back to v1!
			gotRoute, err := os.ReadFile(filepath.Join(traefikDir, "meta.yml"))
			if err != nil {
				t.Fatal(err)
			}
			if string(gotRoute) != string(v1Route) {
				t.Fatalf("Traefik route was not rolled back on SaveMeta failure:\nwant:\n%s\ngot:\n%s", v1Route, gotRoute)
			}
			gotWeb, err := quadlet.ReadTargetUnit(eng.Backend.Systemd(), "app_meta_web-blue.container")
			if err != nil {
				t.Fatal(err)
			}
			if string(gotWeb) != string(v1Web) {
				t.Fatalf("web-blue unit was not restored on SaveMeta failure:\nwant:\n%s\ngot:\n%s", v1Web, gotWeb)
			}
			meta, err := eng.Store.LoadMeta("meta")
			if err != nil {
				t.Fatal(err)
			}
			if meta.ActiveImage != "localhost/sublet-meta:v1" {
				t.Fatalf("meta.ActiveImage = %q, want v1", meta.ActiveImage)
			}
		})
	}
}

func TestPhase2RemoveStopFailureAbortsAndClearsDomains(t *testing.T) {
	fr := &fakeRunner{}
	eng, _, _ := newTestEngine(t, fr, func(_ *http.Request) (*http.Response, error) {
		return httpResp(http.StatusOK), nil
	})

	manifestRaw := []byte(`
app = "rmapp"
domains = ["gone.example.com"]
[web]
port = 3000
healthcheck = "/healthz"
`)
	if _, err := eng.Deploy(t.Context(), Request{ManifestRaw: manifestRaw, Image: "localhost/sublet-rmapp:v1", LocalImage: true}); err != nil {
		t.Fatalf("deploy: %v", err)
	}

	// Non-purge Remove clears domains after unlocking app.lock so another app can claim gone.example.com.
	if err := eng.Remove(t.Context(), "rmapp", false); err != nil {
		t.Fatalf("remove (keep data): %v", err)
	}
	other := []byte(`
app = "other"
domains = ["gone.example.com"]
[web]
port = 3000
healthcheck = "/healthz"
`)
	if _, err := eng.Deploy(t.Context(), Request{ManifestRaw: other, Image: "localhost/sublet-other:v1", LocalImage: true}); err != nil {
		t.Fatalf("expected domain freed after Remove(purge=false), deploy other failed: %v", err)
	}

	// Now test purgeData=true when systemctl stop fails: MUST abort before deleting units/data and stay StatusPurging!
	fr.failWhen = func(cmd backend.Cmd) error {
		if cmd.Name == "systemctl" && slices.Contains(cmd.Args, "stop") {
			return errors.New("systemd bus busy")
		}
		return nil
	}
	if err := eng.Remove(t.Context(), "other", true); err == nil {
		t.Fatal("expected Remove(purge=true) to abort when stop fails")
	}
	meta, err := eng.Store.LoadMeta("other")
	if err != nil {
		t.Fatalf("expected app to remain in store as StatusPurging after aborted purge: %v", err)
	}
	if meta.Status != state.StatusPurging {
		t.Fatalf("expected StatusPurging, got %s", meta.Status)
	}
	if _, err := quadlet.ReadTargetUnit(eng.Backend.Systemd(), "app_other_web-blue.container"); err != nil {
		t.Fatalf("expected unit file preserved when stop aborted purge: %v", err)
	}

	// Retrying Remove(purge=true) once stop succeeds completes purge cleanly.
	fr.failWhen = nil
	if err := eng.Remove(t.Context(), "other", true); err != nil {
		t.Fatalf("retry Remove(purge=true): %v", err)
	}
	if _, err := eng.Store.LoadMeta("other"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected other purged from store, got err=%v", err)
	}
}

func TestPhase2OnDomainsChangedReentryNoDeadlock(t *testing.T) {
	fr := &fakeRunner{}
	eng, _, _ := newTestEngine(t, fr, func(_ *http.Request) (*http.Response, error) {
		return httpResp(http.StatusOK), nil
	})

	hookCalls := 0
	eng.OnDomainsChanged = func(_ context.Context, app string, _ []string) {
		hookCalls++
		// Re-enter both .alloc.lock (ListApps) and app.lock (WithExistingApp).
		if _, err := eng.Store.ListApps(); err != nil {
			t.Errorf("OnDomainsChanged ListApps: %v", err)
		}
		if err := eng.Store.WithExistingApp(app, func(tx *state.AppTx) error {
			_ = tx.Meta()
			return nil
		}); err != nil {
			t.Errorf("OnDomainsChanged WithExistingApp: %v", err)
		}
	}

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()

	m1 := []byte("app = \"hook\"\ndomains = [\"h1.example.com\"]\n[web]\nport = 3000\nhealthcheck = \"/healthz\"\n")
	m2 := []byte("app = \"hook\"\ndomains = [\"h2.example.com\"]\n[web]\nport = 3000\nhealthcheck = \"/healthz\"\n")
	if _, err := eng.Deploy(ctx, Request{ManifestRaw: m1, Image: "localhost/sublet-hook:v1", LocalImage: true}); err != nil {
		t.Fatalf("deploy v1: %v", err)
	}
	if _, err := eng.Deploy(ctx, Request{ManifestRaw: m2, Image: "localhost/sublet-hook:v2", LocalImage: true}); err != nil {
		t.Fatalf("deploy v2: %v", err)
	}
	if _, err := eng.Rollback(ctx, "hook", "", RollbackOptions{}); err != nil {
		t.Fatalf("rollback: %v", err)
	}
	if hookCalls != 3 {
		t.Fatalf("expected 3 OnDomainsChanged callbacks, got %d", hookCalls)
	}
}

func TestPhase2EnvValuesRedactedInFailedReleaseHookAndAuditLog(t *testing.T) {
	secretEnv := "top-secret-env-token-99999"
	fr := &fakeRunner{}
	fr.failWhen = func(cmd backend.Cmd) error {
		if cmd.Name == "systemd-run" && strings.Contains(DescribeCmd(cmd), "app_envapp_release_") {
			return fmt.Errorf("command %s %s failed: exit status 1", cmd.Name, strings.Join(cmd.RedactedArgs(), " "))
		}
		return nil
	}
	eng, _, _ := newTestEngine(t, fr, func(_ *http.Request) (*http.Response, error) {
		return httpResp(http.StatusOK), nil
	})

	manifestRaw := []byte(fmt.Sprintf(`
app = "envapp"
domains = ["envapp.example.com"]
[deploy]
release = "migrate"
[web]
port = 3000
healthcheck = "/healthz"
[env]
API_TOKEN = %q
`, secretEnv))
	_, err := eng.Deploy(t.Context(), Request{
		ManifestRaw: manifestRaw,
		Image:       "localhost/sublet-envapp:v1",
		LocalImage:  true,
	})
	if err == nil {
		t.Fatal("expected release hook failure")
	}
	if strings.Contains(err.Error(), secretEnv) {
		t.Fatalf("error leaked raw [env] value: %v", err)
	}
	if !strings.Contains(err.Error(), "API_TOKEN=[REDACTED]") {
		t.Fatalf("expected redacted API_TOKEN in error, got: %v", err)
	}
	events, rErr := eng.Telemetry.ReadDeploys("envapp", 5)
	if rErr != nil || len(events) == 0 {
		t.Fatalf("ReadDeploys: %v", rErr)
	}
	if strings.Contains(events[0].Error, secretEnv) {
		t.Fatalf("deploys.jsonl leaked raw [env] value: %+v", events[0])
	}
}

func TestQueryLiveStatusPurgingEmptySlotReportsStrayGreen(t *testing.T) {
	showOut := strings.Join([]string{
		"Id=app_purgeapp_web-blue.service",
		"LoadState=not-found",
		"ActiveState=inactive",
		"SubState=dead",
		"",
		"Id=app_purgeapp_web-green.service",
		"LoadState=loaded",
		"ActiveState=active",
		"SubState=running",
	}, "\n")
	fr := &fakeRunner{
		respondTo: func(cmd backend.Cmd) (backend.Result, bool) {
			if cmd.Name == "systemctl" && slices.Contains(cmd.Args, "show") {
				return backend.Result{Stdout: showOut}, true
			}
			return backend.Result{}, false
		},
	}
	sd := backend.SystemdTarget{UnitDir: t.TempDir()}
	meta := &state.Meta{
		App:    "purgeapp",
		Status: state.StatusPurging,
	}
	got := QueryLiveStatus(t.Context(), sd, fr, []*state.Meta{meta})
	ls, ok := got["purgeapp"]
	if !ok {
		t.Fatal("missing LiveStatus for purgeapp")
	}
	if !ls.Drifted || !strings.Contains(ls.Display, "stray green") {
		t.Fatalf("expected drifted status with 'stray green', got %+v", ls)
	}
}

func TestEnsureVolumesRechownsUncommittedVolumeDirOnRetry(t *testing.T) {
	failRestart := true
	fr := &fakeRunner{
		failWhen: func(cmd backend.Cmd) error {
			if failRestart && cmd.Name == "systemctl" && slices.Contains(cmd.Args, "restart") {
				return errors.New("simulated candidate start failure")
			}
			return nil
		},
	}
	eng, _, _ := newTestEngine(t, fr, func(_ *http.Request) (*http.Response, error) {
		return httpResp(http.StatusOK), nil
	})

	manifestRaw := []byte(`
app = "volretry"
domains = ["volretry.example.com"]
[web]
port = 3000
healthcheck = "/healthz"
volumes = ["data:/data"]
`)
	// First deploy creates and chowns the volume dir to 0:0, then fails before SaveMeta.
	if _, err := eng.Deploy(t.Context(), Request{
		ManifestRaw:    manifestRaw,
		Image:          "localhost/sublet-volretry:v1",
		LocalImage:     true,
		ImageUID:       0,
		ImageGID:       0,
		ImageUserKnown: true,
	}); err == nil {
		t.Fatal("expected first deploy to fail candidate start")
	}

	countChowns := func() int {
		n := 0
		for _, c := range fr.cmds {
			if strings.Contains(c, "unshare chown") {
				n++
			}
		}
		return n
	}

	// Second deploy uses 1000:1000: because meta.VolumeOwners was never committed,
	// ensureVolumes must re-chown the existing directory rather than skipping ChownVolume.
	failRestart = false
	beforeChowns := countChowns()
	if _, err := eng.Deploy(t.Context(), Request{
		ManifestRaw:    manifestRaw,
		Image:          "localhost/sublet-volretry:v2",
		LocalImage:     true,
		ImageUID:       1000,
		ImageGID:       1000,
		ImageUserKnown: true,
	}); err != nil {
		t.Fatalf("second deploy failed: %v", err)
	}
	if after := countChowns(); after <= beforeChowns {
		t.Fatalf("expected ChownVolume to re-chown uncommitted volume dir on retry (before=%d, after=%d)", beforeChowns, after)
	}
}

func TestPhase2SaveMetaFailureAfterFailedDrainStopsCandidate(t *testing.T) {
	runner := &statefulRunner{Runner: backendtest.NewRunner()}
	baseDir := t.TempDir()
	homeDir := t.TempDir()
	store, err := statetest.Open(baseDir)
	if err != nil {
		t.Fatalf("statetest.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	tw, err := traefik.Open(filepath.Join(baseDir, "traefik", "apps.d"))
	if err != nil {
		t.Fatalf("traefik.Open: %v", err)
	}
	t.Cleanup(func() { _ = tw.Close() })
	b := backend.NewRootless(backend.RootlessConfig{RuntimeUID: 1001, HomeDir: homeDir, Runner: runner})
	runner.BindSystemd(b.Systemd())
	eng := &Engine{
		Store:        store,
		Traefik:      tw,
		Backend:      b,
		Runner:       runner,
		Secrets:      secrets.NewManager(b, runner),
		HTTPClient:   &http.Client{Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) { return httpResp(http.StatusOK), nil })},
		PollInterval: 2 * time.Millisecond,
		CutoverDelay: -1,
	}

	manifestRaw := []byte(`
app = "drainmeta"
domains = ["drainmeta.example.com"]
[deploy]
strategy = "blue-green"
[web]
port = 3000
healthcheck = "/healthz"
`)

	// 1. Healthy blue-green deploy v1 -> active slot is blue.
	res1, err := eng.Deploy(t.Context(), Request{ManifestRaw: manifestRaw, Image: "localhost/sublet-drainmeta:v1", LocalImage: true})
	if err != nil {
		t.Fatalf("deploy v1: %v", err)
	}
	if res1.ActiveSlot != state.SlotBlue {
		t.Fatalf("v1 active slot = %q, want blue", res1.ActiveSlot)
	}

	// 2. Blue-green deploy v2 with failed drain of blue -> green active, web-blue.container
	// remains on disk (without [Install]) and web-blue.service remains active as a stray slot.
	runner.failDrainSlot = state.SlotBlue
	res2, err := eng.Deploy(t.Context(), Request{ManifestRaw: manifestRaw, Image: "localhost/sublet-drainmeta:v2", LocalImage: true})
	runner.failDrainSlot = ""
	if _, ok := errors.AsType[*PostCommitWarningError](err); !ok {
		t.Fatalf("deploy v2 expected *PostCommitWarningError, got %v", err)
	}
	if res2 == nil || res2.ActiveSlot != state.SlotGreen {
		t.Fatalf("deploy v2 active slot = %+v, want green", res2)
	}

	// 3. Blue-green deploy v3 (candidate = blue, which already exists in prevUnits!) fails SaveMeta.
	// rollbackBeforeCommit MUST stop the restarted candidate web-blue.service instead of leaving
	// the failed v3 candidate running as a stray active slot.
	failSaveMeta := true
	atomicfile.SetBeforeWriteHookForTesting(t, func(relPath string) error {
		if failSaveMeta && relPath == filepath.Join("apps", "drainmeta", "meta.toml") {
			failSaveMeta = false
			return errors.New("injected SaveMeta failure")
		}
		return nil
	})

	if _, err := eng.Deploy(t.Context(), Request{ManifestRaw: manifestRaw, Image: "localhost/sublet-drainmeta:v3", LocalImage: true}); err == nil {
		t.Fatal("deploy v3 expected SaveMeta failure")
	}

	meta, err := eng.Store.LoadMeta("drainmeta")
	if err != nil {
		t.Fatalf("LoadMeta: %v", err)
	}
	if meta.ActiveSlot != state.SlotGreen || meta.ActiveImage != "localhost/sublet-drainmeta:v2" {
		t.Fatalf("meta after rollback = slot:%s image:%s, want green/v2", meta.ActiveSlot, meta.ActiveImage)
	}

	live := QueryLiveStatus(t.Context(), eng.Backend.Systemd(), runner, []*state.Meta{meta})["drainmeta"]
	if live.Active != "active" {
		t.Fatalf("expected active slot green to remain active, got %+v", live)
	}
	if live.Drifted {
		t.Fatalf("expected candidate web-blue to be stopped on SaveMeta rollback (no stray-web drift), got %+v", live)
	}
}
