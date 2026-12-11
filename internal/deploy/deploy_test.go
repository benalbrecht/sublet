package deploy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/iotest"
	"time"

	"github.com/benalbrecht/sublet/internal/atomicfile"
	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/backend/backendtest"
	"github.com/benalbrecht/sublet/internal/manifest"
	"github.com/benalbrecht/sublet/internal/quadlet"
	"github.com/benalbrecht/sublet/internal/secrets"
	"github.com/benalbrecht/sublet/internal/state"
	"github.com/benalbrecht/sublet/internal/state/statetest"
	"github.com/benalbrecht/sublet/internal/telemetry"
	"github.com/benalbrecht/sublet/internal/traefik"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func httpResp(status int) *http.Response {
	return &http.Response{
		StatusCode: status,
		Body:       io.NopCloser(strings.NewReader("")),
		Header:     make(http.Header),
	}
}

type fakeRunner struct {
	mu sync.Mutex
	*backendtest.Runner
	cmds      []string
	secrets   map[string]struct{}
	failWhen  func(cmd backend.Cmd) error
	respondTo func(cmd backend.Cmd) (backend.Result, bool)
}

func (f *fakeRunner) ensureInner() *backendtest.Runner {
	if f.Runner == nil {
		f.Runner = backendtest.NewRunner()
		for k := range f.secrets {
			f.SeedSecret(k, "", nil)
		}
	}
	return f.Runner
}

func (f *fakeRunner) Run(ctx context.Context, cmd backend.Cmd) (backend.Result, error) {
	f.mu.Lock()
	f.cmds = append(f.cmds, DescribeCmd(cmd))
	failWhen := f.failWhen
	respondTo := f.respondTo
	f.mu.Unlock()

	if failWhen != nil {
		if err := failWhen(cmd); err != nil {
			return backend.Result{}, err
		}
	}
	if respondTo != nil {
		if res, ok := respondTo(cmd); ok {
			return res, nil
		}
	}
	f.mu.Lock()
	inner := f.ensureInner()
	for k := range f.secrets {
		if !inner.HasSecret(k) {
			inner.SeedSecret(k, "", nil)
		}
	}
	f.mu.Unlock()

	res, err := inner.Run(ctx, cmd)

	f.mu.Lock()
	if f.secrets != nil && cmd.Name == "podman" && len(cmd.Args) >= 2 && cmd.Args[0] == "secret" {
		clear(f.secrets)
		for _, name := range inner.SecretNames() {
			f.secrets[name] = struct{}{}
		}
	}
	f.mu.Unlock()
	return res, err
}

func newTestEngine(t *testing.T, fr *fakeRunner, rt roundTripFunc) (*Engine, string, string) {
	t.Helper()
	atomicfile.SetSkipSyncForTesting(t, true)
	telemetry.SetSkipSyncForTesting(t, true)
	baseDir := t.TempDir()
	homeDir := t.TempDir()
	traefikDir := filepath.Join(baseDir, "traefik", "apps.d")

	store, err := statetest.Open(baseDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	store.PortAvailable = func(int) bool { return true }

	tw, err := traefik.Open(traefikDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tw.Close() })

	tel, err := telemetry.Open(filepath.Join(baseDir, "telemetry"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tel.Close() })

	b := backend.NewRootless(backend.RootlessConfig{RuntimeUID: 1001, HomeDir: homeDir, Runner: fr})
	if fr != nil {
		fr.ensureInner().BindSystemd(b.Systemd())
	}
	eng := &Engine{
		Store:        store,
		Traefik:      tw,
		Telemetry:    tel,
		Backend:      b,
		Runner:       fr,
		Secrets:      secrets.NewManager(b, fr),
		HTTPClient:   &http.Client{Transport: rt},
		PollInterval: 5 * time.Millisecond,
		CutoverDelay: -1,
	}
	return eng, b.Systemd().UnitDir, traefikDir
}

func TestBlueGreenCutoverAndRebootSafeCleanup(t *testing.T) {
	var hits atomic.Int32
	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/healthz" && hits.Add(1) >= 2 {
			return httpResp(http.StatusOK), nil
		}
		return httpResp(http.StatusServiceUnavailable), nil
	})

	fr := &fakeRunner{secrets: map[string]struct{}{
		"myapp_API_KEY_old11111": {},
	}}
	eng, unitDir, traefikDir := newTestEngine(t, fr, rt)
	var domainHookCalls int
	eng.OnDomainsChanged = func(_ context.Context, _ string, _ []string) { domainHookCalls++ }

	// Pre-register active v1 secret before initial deploy.
	if err := eng.Store.WithEnsuredApp("myapp", eng.Backend.UIDOffsetForApp, func(tx *state.AppTx) error {
		m := tx.Meta()
		m.ActiveSecrets["API_KEY"] = "myapp_API_KEY_old11111"
		return tx.SaveMeta(m)
	}); err != nil {
		t.Fatal(err)
	}

	rawManifest := []byte(`
app = "myapp"
[deploy]
strategy = "blue-green"
deploy_timeout = "2s"
[[routes]]
port = 3000
domains = ["myapp.app.example.com"]
[web]
healthcheck = "/healthz"
volumes = ["uploads:/app/uploads"]
`)

	// First deploy lands on blue (PortA = 18002) using v1 secret.
	res1, err := eng.Deploy(t.Context(), Request{
		ManifestRaw: rawManifest,
		Image:       "localhost/sublet-myapp:v1",
		LocalImage:  true,
		ImageUID:    1000,
		ImageGID:    1000,
	})
	if err != nil {
		t.Fatalf("first deploy failed: %v", err)
	}
	if res1.ActiveSlot != state.SlotBlue || res1.ActivePorts[3000] != 18002 {
		t.Fatalf("first deploy = %+v, want slot=blue port[3000]=18002", res1)
	}

	// Simulate rotating secret to v2 before second deploy.
	fr.secrets["myapp_API_KEY_new22222"] = struct{}{}
	if err := eng.Store.WithExistingApp("myapp", func(tx *state.AppTx) error {
		m := tx.Meta()
		m.ActiveSecrets["API_KEY"] = "myapp_API_KEY_new22222"
		return tx.SaveMeta(m)
	}); err != nil {
		t.Fatal(err)
	}

	// Second deploy cuts over to green (PortB = 18003), removes blue unit, and prunes old secret.
	hits.Store(0)
	res2, err := eng.Deploy(t.Context(), Request{
		ManifestRaw: rawManifest,
		Image:       "localhost/sublet-myapp:v2",
		LocalImage:  true,
	})
	if err != nil {
		t.Fatalf("second deploy failed: %v", err)
	}
	if res2.ActiveSlot != state.SlotGreen || res2.ActivePorts[3000] != 18003 || domainHookCalls != 2 {
		t.Fatalf("second deploy = %+v (domainHookCalls=%d)", res2, domainHookCalls)
	}

	// Reboot safety: only web-green unit remains on disk.
	if _, err := os.Stat(filepath.Join(unitDir, quadlet.WebUnitFile("myapp", state.SlotBlue))); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("old blue slot Quadlet should have been removed after drain")
	}
	if _, err := os.Stat(filepath.Join(unitDir, quadlet.WebUnitFile("myapp", state.SlotGreen))); err != nil {
		t.Fatal("active green slot Quadlet missing")
	}

	// Traefik points at green port and slot-scoped service name.
	routeRaw, err := os.ReadFile(filepath.Join(traefikDir, "myapp.yml"))
	if err != nil || !strings.Contains(string(routeRaw), "18003") || !strings.Contains(string(routeRaw), "app-myapp_0-green") {
		t.Fatalf("expected traefik route to point at green port 18003 / app-myapp_0-green, got:\n%s", routeRaw)
	}

	// Telemetry wide events recorded both deploys and pre-created 0640 k8s-file logs.
	events, err := eng.Telemetry.ReadDeploys("myapp", 10)
	if err != nil || len(events) != 2 {
		t.Fatalf("ReadDeploys = (%+v, %v), want 2 events", events, err)
	}
	if events[0].SlotFrom != string(state.SlotBlue) || events[0].SlotTo != string(state.SlotGreen) || events[0].SecretsPruned != 1 || events[0].HealthcheckAttempts != 2 {
		t.Fatalf("unexpected wide event for second deploy: %+v", events[0])
	}
	logInfo, err := os.Stat(filepath.Join(eng.Telemetry.Dir(), "apps", "myapp", "web-green.log"))
	if err != nil || logInfo.Mode().Perm() != 0o640 {
		t.Fatalf("expected pre-created 0640 web-green.log, got err=%v mode=%v", err, logInfo)
	}

	// Obsolete secret was pruned while active secret remains.
	if _, stillThere := fr.secrets["myapp_API_KEY_old11111"]; stillThere {
		t.Fatal("obsolete secret should have been pruned after drain")
	}
	if _, ok := fr.secrets["myapp_API_KEY_new22222"]; !ok {
		t.Fatal("active secret was unexpectedly pruned")
	}
}

func TestBlueGreenHealthcheckFailureLeavesActiveSlotAndWorkersUntouched(t *testing.T) {
	var healthy atomic.Bool
	healthy.Store(true)
	rt := roundTripFunc(func(_ *http.Request) (*http.Response, error) {
		if healthy.Load() {
			return httpResp(http.StatusOK), nil
		}
		return httpResp(http.StatusInternalServerError), nil
	})

	fr := &fakeRunner{secrets: map[string]struct{}{}}
	eng, unitDir, traefikDir := newTestEngine(t, fr, rt)

	rawManifest := []byte(`
app = "safe"
[deploy]
strategy = "blue-green"
deploy_timeout = "50ms"
[[routes]]
port = 3000
domains = ["safe.example.com"]
[web]
healthcheck = "/health"
[workers.default]
command = "npm run worker"
[cron.nightly]
on_calendar = "daily"
command = "npm run cleanup"
`)

	if _, err := eng.Deploy(t.Context(), Request{ManifestRaw: rawManifest, Image: "localhost/sublet-safe:v1", LocalImage: true}); err != nil {
		t.Fatalf("initial deploy failed: %v", err)
	}

	// Break healthcheck for candidate green slot.
	healthy.Store(false)
	if _, err := eng.Deploy(t.Context(), Request{ManifestRaw: rawManifest, Image: "localhost/sublet-safe:v2", LocalImage: true}); err == nil {
		t.Fatal("expected deploy error on failing healthcheck")
	}

	// Active slot must still be blue, green unit cleaned up, Traefik still on PortA (18002),
	// AND worker/cron Quadlets on disk must STILL point to v1 and blue (two-phase sync!).
	meta, _ := eng.Store.LoadMeta("safe")
	if meta.ActiveSlot != state.SlotBlue || meta.ActiveImage != "localhost/sublet-safe:v1" {
		t.Fatalf("active slot mutated on failed deploy: %+v", meta)
	}
	if _, err := os.Stat(filepath.Join(unitDir, quadlet.WebUnitFile("safe", state.SlotGreen))); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("failed green slot unit should be removed")
	}
	workerRaw, err := os.ReadFile(filepath.Join(unitDir, quadlet.WorkerUnitFile("safe", "default")))
	if err != nil || !strings.Contains(string(workerRaw), "Image=localhost/sublet-safe:v1") || strings.Contains(string(workerRaw), "PartOf=") || !strings.Contains(string(workerRaw), "WantedBy=default.target") {
		t.Fatalf("worker unit was corrupted by failed blue-green candidate:\n%s (err=%v)", workerRaw, err)
	}
	cronRaw, err := os.ReadFile(filepath.Join(unitDir, quadlet.CronUnitFile("safe", "nightly")))
	if err != nil || !strings.Contains(string(cronRaw), "Image=localhost/sublet-safe:v1") {
		t.Fatalf("cron unit was corrupted by failed blue-green candidate:\n%s (err=%v)", cronRaw, err)
	}
	routeRaw, _ := os.ReadFile(filepath.Join(traefikDir, "safe.yml"))
	if !strings.Contains(string(routeRaw), "18002") {
		t.Fatalf("traefik route changed during failed deploy:\n%s", routeRaw)
	}
}

func TestPostCutoverWorkerFailureKeepsMetaConsistentAndRemovedUnitsStopped(t *testing.T) {
	rt := roundTripFunc(func(_ *http.Request) (*http.Response, error) {
		return httpResp(http.StatusOK), nil
	})
	fr := &fakeRunner{secrets: map[string]struct{}{}}
	eng, unitDir, _ := newTestEngine(t, fr, rt)

	mWithWorker := []byte(`
app = "wk"
[[routes]]
port = 3000
domains = ["wk.example.com"]
[web]
[workers.default]
command = "npm run worker"
[cron.nightly]
on_calendar = "daily"
command = "npm run cleanup"
`)
	if _, err := eng.Deploy(t.Context(), Request{ManifestRaw: mWithWorker, Image: "localhost/sublet-wk:v1", LocalImage: true}); err != nil {
		t.Fatal(err)
	}

	// Inject post-cutover worker restart failure on v2: meta.toml must STILL reflect live green/v2!
	fr.failWhen = func(cmd backend.Cmd) error {
		if cmd.Name == "systemctl" && slices.Contains(cmd.Args, "restart") && slices.Contains(cmd.Args, quadlet.WorkerServiceName("wk", "default")) {
			return errors.New("worker crash")
		}
		return nil
	}
	if _, err := eng.Deploy(t.Context(), Request{ManifestRaw: mWithWorker, Image: "localhost/sublet-wk:v2", LocalImage: true}); err == nil {
		t.Fatal("expected worker restart failure")
	}
	meta, _ := eng.Store.LoadMeta("wk")
	if meta.ActiveSlot != state.SlotGreen || meta.ActiveImage != "localhost/sublet-wk:v2" {
		t.Fatalf("meta.toml went split-brain after post-cutover failure: %+v", meta)
	}

	// Now redeploy without worker or cron: removed units must be stopped/disabled and deleted!
	fr.failWhen = nil
	fr.cmds = nil
	mMinimal := []byte("app = \"wk\"\n[[routes]]\nport = 3000\ndomains = [\"wk.example.com\"]\n[web]\n")
	if _, err := eng.Deploy(t.Context(), Request{ManifestRaw: mMinimal, Image: "localhost/sublet-wk:v3", LocalImage: true}); err != nil {
		t.Fatalf("deploy v3 removing worker/cron failed: %v", err)
	}
	joined := strings.Join(fr.cmds, "\n")
	if !strings.Contains(joined, "stop "+quadlet.WorkerServiceName("wk", "default")) {
		t.Errorf("removed worker was never stopped:\n%s", joined)
	}
	if !strings.Contains(joined, "disable --now "+quadlet.CronTimerName("wk", "nightly")) {
		t.Errorf("removed cron timer was never disabled:\n%s", joined)
	}
	if _, err := os.Stat(filepath.Join(unitDir, quadlet.WorkerUnitFile("wk", "default"))); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("removed worker unit file still on disk")
	}
}

func TestRecreateAutoRollbackTrueAndFalse(t *testing.T) {
	var unitDir string
	rt := roundTripFunc(func(_ *http.Request) (*http.Response, error) {
		raw, err := os.ReadFile(filepath.Join(unitDir, quadlet.WebUnitFile("sqliteapp", state.SlotBlue)))
		if err == nil && (strings.Contains(string(raw), ":v1") || strings.Contains(string(raw), ":v4")) {
			return httpResp(http.StatusOK), nil
		}
		return httpResp(http.StatusServiceUnavailable), nil
	})
	fr := &fakeRunner{secrets: map[string]struct{}{}}
	var traefikDir string
	eng, uDir, tDir := newTestEngine(t, fr, rt)
	unitDir, traefikDir = uDir, tDir

	// 1. Default auto_rollback = true restores v1 unit on v2 healthcheck failure.
	mAutoTrue := []byte(`
app = "sqliteapp"
[deploy]
strategy = "recreate"
deploy_timeout = "40ms"
[[routes]]
port = 8080
domains = ["sqlite.example.com"]
[web]
healthcheck = "/health"
`)
	res, err := eng.Deploy(t.Context(), Request{ManifestRaw: mAutoTrue, Image: "localhost/sublet-sqliteapp:v1", LocalImage: true})
	if err != nil || res.Strategy != manifest.StrategyRecreate {
		t.Fatalf("initial recreate deploy = (%+v, %v)", res, err)
	}
	routeRaw, _ := os.ReadFile(filepath.Join(traefikDir, "sqliteapp.yml"))
	if !strings.Contains(string(routeRaw), "initialInterval: 200ms") {
		t.Fatalf("expected retry middleware in recreate route:\n%s", routeRaw)
	}

	_, err = eng.Deploy(t.Context(), Request{ManifestRaw: mAutoTrue, Image: "localhost/sublet-sqliteapp:v2", LocalImage: true})
	if err == nil || !strings.Contains(err.Error(), "auto-rolled back") {
		t.Fatalf("expected auto-rollback error, got %v", err)
	}
	webRaw, err := os.ReadFile(filepath.Join(unitDir, quadlet.WebUnitFile("sqliteapp", state.SlotBlue)))
	if err != nil || !strings.Contains(string(webRaw), "Image=localhost/sublet-sqliteapp:v1") {
		t.Fatalf("expected v1 unit restored on disk, got err=%v:\n%s", err, webRaw)
	}
	meta, _ := eng.Store.LoadMeta("sqliteapp")
	if meta.ActiveImage != "localhost/sublet-sqliteapp:v1" || meta.Status != state.StatusRunning {
		t.Fatalf("unexpected meta after auto-rollback: %+v", meta)
	}

	// 2. auto_rollback = false stops app, removes candidate unit (reboot safety), and removes Traefik route.
	mAutoFalse := []byte(`
app = "sqliteapp"
[deploy]
strategy = "recreate"
auto_rollback = false
deploy_timeout = "40ms"
[[routes]]
port = 8080
domains = ["sqlite.example.com"]
[web]
healthcheck = "/health"
`)
	_, err = eng.Deploy(t.Context(), Request{ManifestRaw: mAutoFalse, Image: "localhost/sublet-sqliteapp:v3", LocalImage: true})
	if err == nil || !strings.Contains(err.Error(), "auto_rollback=false") {
		t.Fatalf("expected auto_rollback=false error, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(unitDir, quadlet.WebUnitFile("sqliteapp", state.SlotBlue))); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("broken candidate unit should be removed on auto_rollback=false")
	}
	if _, err := os.Stat(filepath.Join(traefikDir, "sqliteapp.yml")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("traefik route should be removed on auto_rollback=false")
	}
	meta, _ = eng.Store.LoadMeta("sqliteapp")
	if meta.Status != state.StatusFailed {
		t.Fatalf("expected status=failed after auto_rollback=false, got %q", meta.Status)
	}
	if err := eng.Start(t.Context(), "sqliteapp"); err == nil || !strings.Contains(err.Error(), "failed state") {
		t.Fatalf("expected Start to reject failed app with actionable error, got: %v", err)
	}
	if err := eng.SetMaintenance(t.Context(), "sqliteapp", true); err == nil || !strings.Contains(err.Error(), "failed state") {
		t.Fatalf("expected SetMaintenance to reject failed app, got: %v", err)
	}
	if err := eng.Stop(t.Context(), "sqliteapp"); err == nil || !strings.Contains(err.Error(), "failed state") {
		t.Fatalf("expected Stop to reject failed app without corrupting status to stopped, got: %v", err)
	}
	meta, _ = eng.Store.LoadMeta("sqliteapp")
	if meta.Status != state.StatusFailed {
		t.Fatalf("Stop on failed app mutated status to %q", meta.Status)
	}

	// Recovery via redeploy works cleanly once healthy.
	if _, err := eng.Deploy(t.Context(), Request{ManifestRaw: mAutoFalse, Image: "localhost/sublet-sqliteapp:v4", LocalImage: true}); err != nil {
		t.Fatalf("recovery deploy after auto_rollback=false failed: %v", err)
	}
}

func TestPrefixOverlappingAppsNeverInterfere(t *testing.T) {
	rt := roundTripFunc(func(_ *http.Request) (*http.Response, error) {
		return httpResp(http.StatusOK), nil
	})
	fr := &fakeRunner{secrets: map[string]struct{}{}}
	eng, unitDir, _ := newTestEngine(t, fr, rt)

	m1 := []byte("app = \"api\"\n[[routes]]\nport = 3000\ndomains = [\"api.example.com\"]\n[web]\n")
	m2 := []byte("app = \"api-v2\"\n[[routes]]\nport = 3000\ndomains = [\"api-v2.example.com\"]\n[web]\n")
	if _, err := eng.Deploy(t.Context(), Request{ManifestRaw: m1, Image: "localhost/sublet-api:v1", LocalImage: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Deploy(t.Context(), Request{ManifestRaw: m2, Image: "localhost/sublet-api-v2:v1", LocalImage: true}); err != nil {
		t.Fatal(err)
	}

	fr.cmds = nil
	if err := eng.Remove(t.Context(), "api", true); err != nil {
		t.Fatalf("Remove(api) failed: %v", err)
	}
	for _, cmd := range fr.cmds {
		if strings.Contains(cmd, "api-v2") {
			t.Fatalf("Remove(api) touched sibling app api-v2: %s", cmd)
		}
	}
	if _, err := os.Stat(filepath.Join(unitDir, quadlet.WebUnitFile("api-v2", state.SlotBlue))); err != nil {
		t.Fatalf("Remove(api) deleted sibling app api-v2 unit: %v", err)
	}
}

func TestRemoveAndPurgeData(t *testing.T) {
	rt := roundTripFunc(func(_ *http.Request) (*http.Response, error) {
		return httpResp(http.StatusOK), nil
	})
	fr := &fakeRunner{secrets: map[string]struct{}{
		"rmapp_API_KEY_11112222": {},
	}}
	eng, unitDir, traefikDir := newTestEngine(t, fr, rt)

	if err := eng.Store.WithEnsuredApp("rmapp", eng.Backend.UIDOffsetForApp, func(tx *state.AppTx) error {
		m := tx.Meta()
		m.ActiveSecrets["API_KEY"] = "rmapp_API_KEY_11112222"
		return tx.SaveMeta(m)
	}); err != nil {
		t.Fatal(err)
	}

	rawManifest := []byte(`
app = "rmapp"
[[routes]]
port = 3000
domains = ["rmapp.example.com"]
[web]
volumes = ["data:/data"]
[cron.nightly]
on_calendar = "daily"
command = "echo hi"
`)
	if _, err := eng.Deploy(t.Context(), Request{ManifestRaw: rawManifest, Image: "localhost/sublet-rmapp:v1", LocalImage: true}); err != nil {
		t.Fatalf("deploy failed: %v", err)
	}

	// Remove without --purge-data keeps volumes/meta while clearing units, route, and secrets.
	if err := eng.Remove(t.Context(), "rmapp", false); err != nil {
		t.Fatalf("Remove(purge=false) failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(traefikDir, "rmapp.yml")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("traefik route should be removed")
	}
	if _, err := os.Stat(filepath.Join(unitDir, quadlet.WebUnitFile("rmapp", state.SlotBlue))); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("web unit should be removed")
	}
	if len(fr.secrets) != 0 {
		t.Fatalf("expected all app secrets pruned, got %v", fr.secrets)
	}
	if _, err := os.Stat(filepath.Join(eng.Store.BaseDir(), "apps", "rmapp", "volumes", "data")); err != nil {
		t.Fatal("volume dir should be preserved when purgeData=false")
	}

	// Remove with --purge-data deletes /var/lib/sublet/apps/<app> entirely.
	if err := eng.Remove(t.Context(), "rmapp", true); err != nil {
		t.Fatalf("Remove(purge=true) failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(eng.Store.BaseDir(), "apps", "rmapp")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("expected app directory purged when purgeData=true")
	}
}

func TestRollbackMaintenanceAndStopStart(t *testing.T) {
	rt := roundTripFunc(func(_ *http.Request) (*http.Response, error) {
		return httpResp(http.StatusOK), nil
	})
	fr := &fakeRunner{secrets: map[string]struct{}{}}
	eng, _, traefikDir := newTestEngine(t, fr, rt)
	var lastHookDomains []string
	eng.OnDomainsChanged = func(_ context.Context, _ string, domains []string) { lastHookDomains = domains }

	mV1 := []byte("app = \"life\"\n[env]\nV = \"1\"\n[[routes]]\nport = 3000\ndomains = [\"life-v1.example.com\"]\n[web]\nhealthcheck = \"/healthz\"\n[addons.redis]\nimage = \"docker.io/library/redis:7-alpine\"\n[workers.bg]\ncommand = \"echo bg\"\n[cron.tick]\non_calendar = \"hourly\"\ncommand = \"echo tick\"\n")
	mV2 := []byte("app = \"life\"\n[env]\nV = \"2\"\n[[routes]]\nport = 3000\ndomains = [\"life-v2.example.com\"]\n[web]\nhealthcheck = \"/healthz\"\n[addons.redis]\nimage = \"docker.io/library/redis:7-alpine\"\n[workers.bg]\ncommand = \"echo bg\"\n[cron.tick]\non_calendar = \"hourly\"\ncommand = \"echo tick\"\n")

	if _, err := eng.Deploy(t.Context(), Request{ManifestRaw: mV1, Image: "localhost/sublet-life:v1", LocalImage: true}); err != nil {
		t.Fatalf("deploy v1: %v", err)
	}
	if _, err := eng.Deploy(t.Context(), Request{ManifestRaw: mV2, Image: "localhost/sublet-life:v2", LocalImage: true}); err != nil {
		t.Fatalf("deploy v2: %v", err)
	}

	// Toggle maintenance on -> servers: [] (Traefik 503), then off -> restored.
	if err := eng.SetMaintenance(t.Context(), "life", true); err != nil {
		t.Fatalf("SetMaintenance(true): %v", err)
	}
	rawRoute, _ := os.ReadFile(filepath.Join(traefikDir, "life.yml"))
	if !strings.Contains(string(rawRoute), "servers: []") {
		t.Fatalf("expected maintenance 503 route, got:\n%s", rawRoute)
	}
	if err := eng.SetMaintenance(t.Context(), "life", false); err != nil {
		t.Fatalf("SetMaintenance(false): %v", err)
	}
	rawRoute, _ = os.ReadFile(filepath.Join(traefikDir, "life.yml"))
	if !strings.Contains(string(rawRoute), "127.0.0.1:18003") {
		t.Fatalf("expected restored green port 18003, got:\n%s", rawRoute)
	}

	// Rollback restores v1 onto blue slot, emits sublet.rollback, and fires OnDomainsChanged with v1 domains.
	rb, err := eng.Rollback(t.Context(), "life", "", RollbackOptions{})
	if err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	if rb.ActiveSlot != state.SlotBlue || rb.Event.Event != telemetry.EventRollback || rb.Event.Image != "localhost/sublet-life:v1" {
		t.Fatalf("unexpected rollback result: %+v", rb)
	}
	if !slices.Equal(lastHookDomains, []string{"life-v1.example.com"}) {
		t.Fatalf("rollback did not invoke OnDomainsChanged with v1 domains: %v", lastHookDomains)
	}

	// Stop removes route, strips [Install] WantedBy=default.target, & marks status=stopped;
	// retrying Stop after a transient daemon-reload failure still runs daemon-reload even
	// though [Install] was already stripped on disk.
	failNextReload := true
	fr.failWhen = func(cmd backend.Cmd) error {
		if failNextReload && cmd.Name == "systemctl" && slices.Contains(cmd.Args, "daemon-reload") {
			failNextReload = false
			return errors.New("transient dbus timeout")
		}
		return nil
	}
	if err := eng.Stop(t.Context(), "life"); err == nil {
		t.Fatal("expected first Stop to fail on transient daemon-reload error")
	}
	fr.failWhen = nil
	cmdCountBeforeRetry := len(fr.cmds)
	if err := eng.Stop(t.Context(), "life"); err != nil {
		t.Fatalf("Stop retry: %v", err)
	}
	if !slices.ContainsFunc(fr.cmds[cmdCountBeforeRetry:], func(c string) bool { return strings.Contains(c, "daemon-reload") }) {
		t.Fatalf("expected Stop retry to still run daemon-reload, got cmds: %v", fr.cmds[cmdCountBeforeRetry:])
	}
	if _, err := os.Stat(filepath.Join(traefikDir, "life.yml")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("expected traefik route removed on Stop")
	}
	if rawWeb, err := quadlet.ReadTargetUnit(eng.Backend.Systemd(), quadlet.WebUnitFile("life", state.SlotBlue)); err != nil || strings.Contains(string(rawWeb), "WantedBy=default.target") {
		t.Fatalf("expected Stopped web unit to have [Install] stripped (err=%v):\n%s", err, rawWeb)
	}
	if err := eng.SetMaintenance(t.Context(), "life", true); err == nil {
		t.Fatal("expected SetMaintenance on stopped app to fail")
	}
	if err := eng.Start(t.Context(), "life"); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if rawWeb, err := quadlet.ReadTargetUnit(eng.Backend.Systemd(), quadlet.WebUnitFile("life", state.SlotBlue)); err != nil || !strings.Contains(string(rawWeb), "WantedBy=default.target") {
		t.Fatalf("expected Started web unit to restore [Install] WantedBy=default.target (err=%v):\n%s", err, rawWeb)
	}
	rawRoute, readErr := os.ReadFile(filepath.Join(traefikDir, "life.yml"))
	if readErr != nil || !strings.Contains(string(rawRoute), "127.0.0.1:18002") {
		t.Fatalf("expected route restored on Start (port 18002), err=%v:\n%s", readErr, rawRoute)
	}

	// Typo on nonexistent app must NOT create an orphan apps/typo directory.
	if err := eng.Stop(t.Context(), "typo-app"); err == nil {
		t.Fatal("expected Stop(typo-app) error")
	}
	if _, err := os.Stat(filepath.Join(eng.Store.BaseDir(), "apps", "typo-app")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("Stop on nonexistent app created orphan directory")
	}
}

func TestEnsureVolumesAddonUserAndExplicitRechown(t *testing.T) {
	rt := roundTripFunc(func(_ *http.Request) (*http.Response, error) {
		return httpResp(http.StatusOK), nil
	})
	fr := &fakeRunner{
		secrets: map[string]struct{}{},
		respondTo: func(cmd backend.Cmd) (backend.Result, bool) {
			if cmd.Name == "podman" && len(cmd.Args) >= 2 && cmd.Args[0] == "image" && cmd.Args[1] == "inspect" {
				if cmd.Args[len(cmd.Args)-1] == "docker.io/library/redis:7-alpine" {
					if slices.Contains(cmd.Args, "{{json .Config.Env}}") {
						return backend.Result{Stdout: "[]\n"}, true
					}
					return backend.Result{Stdout: "999:999\n"}, true
				}
			}
			return backend.Result{}, false
		},
	}
	eng, _, _ := newTestEngine(t, fr, rt)

	m1 := []byte(`
app = "volapp"
[[routes]]
port = 3000
domains = ["volapp.example.com"]
[web]
volumes = ["uploads:/app/uploads"]
[addons.redis]
image = "docker.io/library/redis:7-alpine"
volumes = ["redis-data:/data"]
`)
	if _, err := eng.Deploy(t.Context(), Request{
		ManifestRaw: m1,
		Image:       "localhost/sublet-volapp:v1",
		LocalImage:  true,
		ImageUID:    1000,
		ImageGID:    1000,
	}); err != nil {
		t.Fatalf("deploy v1: %v", err)
	}
	joined := strings.Join(fr.cmds, "\n")
	// App 1 has uidOffset=1: web volume -> 1001:1001, redis addon volume -> 1000:1000 (999+1), NOT 1001:1001!
	if !strings.Contains(joined, "unshare chown 1001:1001 -- ") || !strings.Contains(joined, "/volumes/uploads") {
		t.Fatalf("expected web volume chowned to 1001:1001:\n%s", joined)
	}
	if !strings.Contains(joined, "unshare chown 1000:1000 -- ") || !strings.Contains(joined, "/volumes/redis-data") {
		t.Fatalf("expected addon volume chowned to addon user 1000:1000 (999+1):\n%s", joined)
	}

	// Redeploy with explicit :uid=2000,gid=2000 on existing uploads volume must re-chown it under recreate.
	fr.cmds = nil
	m2 := []byte(`
app = "volapp"
[deploy]
strategy = "recreate"
[[routes]]
port = 3000
domains = ["volapp.example.com"]
[web]
volumes = ["uploads:/app/uploads:uid=2000,gid=2000"]
[addons.redis]
image = "docker.io/library/redis:7-alpine"
volumes = ["redis-data:/data"]
`)
	if _, err := eng.Deploy(t.Context(), Request{
		ManifestRaw: m2,
		Image:       "localhost/sublet-volapp:v2",
		LocalImage:  true,
		ImageUID:    1000,
		ImageGID:    1000,
	}); err != nil {
		t.Fatalf("deploy v2: %v", err)
	}
	joined2 := strings.Join(fr.cmds, "\n")
	if !strings.Contains(joined2, "unshare chown 2001:2001 -- ") {
		t.Fatalf("expected existing volume with explicit :uid/:gid override to be re-chowned to 2001:2001:\n%s", joined2)
	}
	if strings.Contains(joined2, "/volumes/redis-data") {
		t.Fatalf("existing addon volume without explicit :uid/:gid should not be re-chowned:\n%s", joined2)
	}
}

// Regression test for multi-step Hegel counterexample:
// blue-green -> stop -> recreate (auto_rollback=true) healthcheck failure
// must NOT leave a dangling Traefik route or restart the stopped app.
func TestRecreateStoppedAppHealthcheckFailureLeavesNoDanglingRoute(t *testing.T) {
	healthy := true
	rt := roundTripFunc(func(_ *http.Request) (*http.Response, error) {
		if healthy {
			return httpResp(http.StatusOK), nil
		}
		return httpResp(http.StatusInternalServerError), nil
	})
	fr := &fakeRunner{secrets: map[string]struct{}{}}
	eng, _, traefikDir := newTestEngine(t, fr, rt)

	mBG := []byte("app = \"stoprec\"\n[deploy]\nstrategy = \"blue-green\"\n[[routes]]\nport = 3000\ndomains = [\"stoprec.example.com\"]\n[web]\nhealthcheck = \"/healthz\"\n")
	if _, err := eng.Deploy(t.Context(), Request{ManifestRaw: mBG, Image: "localhost/sublet-stoprec:v1", LocalImage: true}); err != nil {
		t.Fatalf("initial deploy: %v", err)
	}
	if err := eng.Stop(t.Context(), "stoprec"); err != nil {
		t.Fatalf("stop: %v", err)
	}

	healthy = false
	mRec := []byte("app = \"stoprec\"\n[deploy]\nstrategy = \"recreate\"\nauto_rollback = true\ndeploy_timeout = \"20ms\"\n[[routes]]\nport = 3000\ndomains = [\"stoprec.example.com\"]\n[web]\nhealthcheck = \"/healthz\"\n")
	if _, err := eng.Deploy(t.Context(), Request{ManifestRaw: mRec, Image: "localhost/sublet-stoprec:v2", LocalImage: true}); err == nil {
		t.Fatal("expected unhealthy recreate deploy to fail")
	}

	if _, err := os.Stat(filepath.Join(traefikDir, "stoprec.yml")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected no dangling Traefik route for stopped app after failed recreate, stat err=%v", err)
	}
	meta, err := eng.Store.LoadMeta("stoprec")
	if err != nil {
		t.Fatalf("LoadMeta: %v", err)
	}
	if meta.Status != state.StatusStopped {
		t.Fatalf("status = %q, want stopped", meta.Status)
	}
}

// Regression test for multi-step Hegel counterexample:
// blue-green -> recreate (auto_rollback=false) healthcheck fail (deletes web unit)
// -> recreate release-hook failure must clean up the newly staged web unit (len(prevWebUnit) == 0).
func TestRecreateReleaseFailAfterAutoRollbackFalseCleansUpUnit(t *testing.T) {
	healthy := true
	rt := roundTripFunc(func(_ *http.Request) (*http.Response, error) {
		if healthy {
			return httpResp(http.StatusOK), nil
		}
		return httpResp(http.StatusInternalServerError), nil
	})
	failRelease := false
	fr := &fakeRunner{secrets: map[string]struct{}{}}
	eng, _, _ := newTestEngine(t, fr, rt)
	eng.Runner = runnerFunc(func(ctx context.Context, cmd backend.Cmd) (backend.Result, error) {
		if failRelease && cmd.Name == "systemd-run" && slices.Contains(cmd.Args, "podman") && slices.Contains(cmd.Args, "run") {
			return backend.Result{}, errors.New("injected release hook failure")
		}
		return fr.Run(ctx, cmd)
	})

	mBG := []byte("app = \"relrec\"\n[deploy]\nstrategy = \"blue-green\"\n[[routes]]\nport = 3000\ndomains = [\"relrec.example.com\"]\n[web]\nhealthcheck = \"/healthz\"\n")
	if _, err := eng.Deploy(t.Context(), Request{ManifestRaw: mBG, Image: "localhost/sublet-relrec:v1", LocalImage: true}); err != nil {
		t.Fatalf("initial deploy: %v", err)
	}

	// Step 2: recreate with auto_rollback=false fails healthcheck -> web unit deleted.
	healthy = false
	mRecNoRB := []byte("app = \"relrec\"\n[deploy]\nstrategy = \"recreate\"\nauto_rollback = false\ndeploy_timeout = \"20ms\"\n[[routes]]\nport = 3000\ndomains = [\"relrec.example.com\"]\n[web]\nhealthcheck = \"/healthz\"\n")
	if _, err := eng.Deploy(t.Context(), Request{ManifestRaw: mRecNoRB, Image: "localhost/sublet-relrec:v2", LocalImage: true}); err == nil {
		t.Fatal("expected unhealthy recreate deploy to fail")
	}

	// Step 3: recreate with release hook fails during release_hook -> must clean up newly staged web unit.
	failRelease = true
	mRecRel := []byte("app = \"relrec\"\n[deploy]\nstrategy = \"recreate\"\nauto_rollback = false\nrelease = \"/app migrate\"\ndeploy_timeout = \"20ms\"\n[[routes]]\nport = 3000\ndomains = [\"relrec.example.com\"]\n[web]\nhealthcheck = \"/healthz\"\n")
	if _, err := eng.Deploy(t.Context(), Request{ManifestRaw: mRecRel, Image: "localhost/sublet-relrec:v3", LocalImage: true}); err == nil {
		t.Fatal("expected release-hook failure")
	}

	units, err := quadlet.ListTargetUnits(eng.Backend.Systemd(), "relrec")
	if err != nil {
		t.Fatalf("ListTargetUnits: %v", err)
	}
	for _, u := range units {
		if strings.Contains(u, "_web-") {
			t.Fatalf("stale web unit left on disk after pre-start release failure: %v", units)
		}
	}
}

// Regression test for live soak finding:
// runReleaseHook must override image ENTRYPOINT (--entrypoint "") and bound execution
// with deploy_timeout + force-remove the container on timeout.
func TestReleaseHookEntrypointOverrideAndTimeoutCleanup(t *testing.T) {
	rt := roundTripFunc(func(_ *http.Request) (*http.Response, error) {
		return httpResp(http.StatusOK), nil
	})
	var runArgs []string
	var rmCtrs []string
	fr := &fakeRunner{secrets: map[string]struct{}{}}
	eng, _, _ := newTestEngine(t, fr, rt)
	// Override Runner so systemd-run podman run blocks until hookCtx expires, proving deploy_timeout is enforced.
	eng.Runner = runnerFunc(func(ctx context.Context, cmd backend.Cmd) (backend.Result, error) {
		if cmd.Name == "systemd-run" && slices.Contains(cmd.Args, "podman") && slices.Contains(cmd.Args, "run") {
			runArgs = slices.Clone(cmd.Args)
			<-ctx.Done()
			return backend.Result{}, ctx.Err()
		}
		if cmd.Name == "podman" && len(cmd.Args) >= 3 && cmd.Args[0] == "rm" && cmd.Args[1] == "-f" {
			rmCtrs = append(rmCtrs, cmd.Args[len(cmd.Args)-1])
		}
		return fr.Run(ctx, cmd)
	})

	m := []byte("app = \"hookto\"\n[deploy]\nrelease = \"sleep 999\"\nrelease_entrypoint = \"\"\ndeploy_timeout = \"30ms\"\n[[routes]]\nport = 3000\ndomains = [\"hookto.example.com\"]\n[web]\nhealthcheck = \"/healthz\"\n")
	_, err := eng.Deploy(t.Context(), Request{ManifestRaw: m, Image: "localhost/sublet-hookto:v1", LocalImage: true})
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("expected deploy.release timeout error, got: %v", err)
	}
	joined := strings.Join(runArgs, " ")
	if !strings.Contains(joined, "--wait --collect --pipe") || !strings.Contains(joined, "--entrypoint ") || !strings.Contains(joined, "--name app_hookto_release_") {
		t.Fatalf("expected systemd-run + --entrypoint + --name in release hook args, got: %v", runArgs)
	}
	if !slices.ContainsFunc(rmCtrs, func(s string) bool { return strings.HasPrefix(s, "app_hookto_release_") }) {
		t.Fatalf("expected timed-out release container force-removed via podman rm -f, got %v", rmCtrs)
	}
}

type runnerFunc func(ctx context.Context, cmd backend.Cmd) (backend.Result, error)

func (f runnerFunc) Run(ctx context.Context, cmd backend.Cmd) (backend.Result, error) {
	return f(ctx, cmd)
}

func TestQueryLiveStatusAndDrift(t *testing.T) {
	apps := []*state.Meta{
		{App: "ok-app", ActiveSlot: state.SlotBlue, ActiveImage: "img:1", Status: state.StatusRunning},
		{App: "maint-app", ActiveSlot: state.SlotGreen, ActiveImage: "img:1", Status: state.StatusMaintenance, Maintenance: true},
		{App: "crashed-app", ActiveSlot: state.SlotBlue, ActiveImage: "img:1", Status: state.StatusRunning},
		{App: "stopped-app", ActiveSlot: state.SlotBlue, ActiveImage: "img:1", Status: state.StatusStopped},
		{App: "failed-app", ActiveSlot: state.SlotGreen, ActiveImage: "img:1", Status: state.StatusFailed},
		{App: "fresh-app", ActiveSlot: state.SlotBlue, Status: state.StatusUndeployed},
	}

	showOut := strings.Join([]string{
		"Id=app_ok-app_web-blue.service",
		"LoadState=loaded",
		"ActiveState=active",
		"SubState=running",
		"",
		"Id=app_maint-app_web-green.service",
		"LoadState=loaded",
		"ActiveState=active",
		"SubState=running",
		"",
		"Id=app_crashed-app_web-blue.service",
		"LoadState=loaded",
		"ActiveState=activating",
		"SubState=auto-restart",
		"",
		"Id=app_stopped-app_web-blue.service",
		"LoadState=loaded",
		"ActiveState=inactive",
		"SubState=dead",
		"",
		"Id=app_failed-app_web-green.service",
		"LoadState=not-found",
		"ActiveState=inactive",
		"SubState=dead",
	}, "\n")

	var calls int
	runner := runnerFunc(func(_ context.Context, cmd backend.Cmd) (backend.Result, error) {
		calls++
		if cmd.Name != "systemctl" || !slices.Contains(cmd.Args, "show") {
			t.Fatalf("unexpected cmd: %v", cmd)
		}
		return backend.Result{Stdout: showOut}, nil
	})
	sd := backend.NewRootless(backend.RootlessConfig{RuntimeUID: 1002, HomeDir: t.TempDir()}).Systemd()

	got := QueryLiveStatus(t.Context(), sd, runner, apps)
	if calls != 1 {
		t.Fatalf("expected 1 batched systemctl show call, got %d", calls)
	}
	if got["ok-app"].Display != "active (running)" || got["ok-app"].Drifted {
		t.Fatalf("unexpected ok-app live status: %+v", got["ok-app"])
	}
	if got["maint-app"].Display != "active (running)" || got["maint-app"].Drifted {
		t.Fatalf("unexpected maint-app live status: %+v", got["maint-app"])
	}
	if got["crashed-app"].Display != "activating (auto-restart)" || !got["crashed-app"].Drifted {
		t.Fatalf("expected crashed-app to be drifted, got %+v", got["crashed-app"])
	}
	if got["stopped-app"].Display != "inactive (dead)" || got["stopped-app"].Drifted {
		t.Fatalf("unexpected stopped-app live status: %+v", got["stopped-app"])
	}
	if got["failed-app"].Display != "not-found" || got["failed-app"].Drifted {
		t.Fatalf("unexpected failed-app live status: %+v", got["failed-app"])
	}
	if got["fresh-app"].Display != "-" || got["fresh-app"].Drifted {
		t.Fatalf("unexpected fresh-app live status: %+v", got["fresh-app"])
	}

	// Graceful fallback when systemd is unreachable.
	errRunner := runnerFunc(func(_ context.Context, _ backend.Cmd) (backend.Result, error) {
		return backend.Result{}, errors.New("dbus unavailable")
	})
	fallback := QueryLiveStatus(t.Context(), sd, errRunner, apps)
	if fallback["ok-app"].Display != "unknown" || fallback["ok-app"].Drifted {
		t.Fatalf("expected unknown fallback on systemd error, got %+v", fallback["ok-app"])
	}
}

func TestTraefikAPICutoverConfirmationAndFallback(t *testing.T) {
	var apiPolls atomic.Int32
	var oldSlotStoppedAtPoll atomic.Int32

	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if strings.Contains(req.URL.Path, "/api/http/routers/app-demo_0@file") {
			n := apiPolls.Add(1)
			body := `{"service":"app-demo_0-blue","status":"enabled"}`
			if n >= 3 {
				body = `{"service":"app-demo_0-green","status":"enabled"}`
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(body)),
				Header:     make(http.Header),
			}, nil
		}
		return httpResp(http.StatusOK), nil
	})
	fr := &fakeRunner{secrets: map[string]struct{}{}}
	eng, _, _ := newTestEngine(t, fr, rt)
	eng.TraefikAPIURL = "http://127.0.0.1:18000"
	eng.CutoverDelay = 5 * time.Millisecond
	eng.CutoverSettleDelay = -1
	eng.PollInterval = 5 * time.Millisecond
	eng.Runner = runnerFunc(func(ctx context.Context, cmd backend.Cmd) (backend.Result, error) {
		if cmd.Name == "systemctl" && slices.Contains(cmd.Args, "stop") && slices.Contains(cmd.Args, "app_demo_web-blue.service") {
			oldSlotStoppedAtPoll.Store(apiPolls.Load())
		}
		return fr.Run(ctx, cmd)
	})

	raw := []byte("app = \"demo\"\n[[routes]]\nport = 3000\ndomains = [\"demo.example.com\"]\n[web]\nhealthcheck = \"/healthz\"\n")
	if _, err := eng.Deploy(t.Context(), Request{ManifestRaw: raw, Image: "localhost/sublet-demo:v1", LocalImage: true}); err != nil {
		t.Fatalf("v1 deploy: %v", err)
	}
	if _, err := eng.Deploy(t.Context(), Request{ManifestRaw: raw, Image: "localhost/sublet-demo:v2", LocalImage: true}); err != nil {
		t.Fatalf("v2 deploy: %v", err)
	}
	if got := oldSlotStoppedAtPoll.Load(); got < 3 {
		t.Fatalf("old slot stopped at API poll %d, want >= 3 (after Traefik confirmed green)", got)
	}

	// Fallback path: if Traefik loopback API refuses connections, CutoverDelay fallback still succeeds cleanly.
	eng.HTTPClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if strings.Contains(req.URL.Path, "/api/http/routers/") {
			return nil, syscall.ECONNREFUSED
		}
		return httpResp(http.StatusOK), nil
	})}
	if _, err := eng.Deploy(t.Context(), Request{ManifestRaw: raw, Image: "localhost/sublet-demo:v3", LocalImage: true}); err != nil {
		t.Fatalf("v3 deploy with API fallback failed: %v", err)
	}

	// Visibility transition (public -> internal under recreate): pollTraefikRouter MUST wait
	// until Traefik reports entryPoints=["sublet-internal"], not confirm on stale ["websecure"].
	var epPolls atomic.Int32
	eng.HTTPClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if strings.Contains(req.URL.Path, "/api/http/routers/app-demo_0@file") {
			n := epPolls.Add(1)
			body := `{"service":"app-demo_0-blue","status":"enabled","entryPoints":["websecure"],"tls":{"options":"default"},"middlewares":["app-demo-retry@file"]}`
			if n >= 3 {
				body = `{"service":"app-demo_0-blue","status":"enabled","entryPoints":["sublet-internal"],"middlewares":["app-demo-retry@file"]}`
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(body)),
				Header:     make(http.Header),
			}, nil
		}
		return httpResp(http.StatusOK), nil
	})}
	intRaw := []byte("app = \"demo\"\n[[routes]]\nport = 3000\ndomains = [\"demo.example.com\"]\nvisibility = \"internal\"\n[deploy]\nstrategy = \"recreate\"\n[web]\nhealthcheck = \"/healthz\"\n")
	if _, err := eng.Deploy(t.Context(), Request{ManifestRaw: intRaw, Image: "localhost/sublet-demo:v4", LocalImage: true}); err != nil {
		t.Fatalf("v4 deploy (public -> internal) failed: %v", err)
	}
	if got := epPolls.Load(); got < 3 {
		t.Fatalf("pollTraefikRouter confirmed on poll %d before entryPoints switched to sublet-internal", got)
	}
}

func TestDeployWithEgressSidecarAndInternalIngress(t *testing.T) {
	var healthy atomic.Bool
	healthy.Store(true)

	fr := &fakeRunner{secrets: map[string]struct{}{}}
	eng, unitDir, traefikDir := newTestEngine(t, fr, roundTripFunc(func(*http.Request) (*http.Response, error) {
		if !healthy.Load() {
			return httpResp(http.StatusInternalServerError), nil
		}
		return httpResp(http.StatusOK), nil
	}))
	eng.Store.PortAvailable = func(int) bool { return true }

	egCfg := filepath.Join(t.TempDir(), "egress.toml")
	writeEgressCfg := func(body string) {
		t.Helper()
		if err := os.WriteFile(egCfg, []byte(body), 0o640); err != nil {
			t.Fatal(err)
		}
	}
	writeEgressCfg(`
[services.keycloak]
target     = "127.0.0.1:17443"
sni        = ["auth.example.com"]
alias      = "auth.example.com"
port       = 443
allow_apps = ["client", "firstfail"]
`)
	eng.EgressConfigPath = egCfg

	// 1. Deploy keycloak with [[routes]] visibility = "internal" (verifies sublet-internal only + per-app tls.options).
	kcRaw := []byte("app = \"keycloak\"\n[[routes]]\nport = 8080\ndomains = [\"auth.example.com\"]\nvisibility = \"internal\"\n[web]\n")
	if _, err := eng.Deploy(t.Context(), Request{ManifestRaw: kcRaw, Image: "localhost/sublet-keycloak:v1", LocalImage: true}); err != nil {
		t.Fatalf("deploy keycloak: %v", err)
	}
	kcRoute, err := os.ReadFile(filepath.Join(traefikDir, "keycloak.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(kcRoute), "- sublet-internal") || !strings.Contains(string(kcRoute), "options: app-keycloak") {
		t.Fatalf("expected keycloak route to include sublet-internal and per-app tls.options:\n%s", kcRoute)
	}
	if strings.Contains(string(kcRoute), "- websecure") {
		t.Fatalf("visibility=internal keycloak route must not include websecure:\n%s", kcRoute)
	}

	// 2. Deploy client app authorized in egress.toml -> renders sidecar + network + uidmap.json.
	clRaw := []byte("app = \"client\"\n[[routes]]\nport = 3000\ndomains = [\"client.example.com\"]\n[web]\nhealthcheck = \"/healthz\"\n[deploy]\ndeploy_timeout = \"50ms\"\n")
	if _, err := eng.Deploy(t.Context(), Request{ManifestRaw: clRaw, Image: "localhost/sublet-client:v1", LocalImage: true}); err != nil {
		t.Fatalf("deploy client v1: %v", err)
	}
	egUnitPath := filepath.Join(unitDir, quadlet.EgressUnitFile("client"))
	egUnitV1, err := os.ReadFile(egUnitPath)
	if err != nil {
		t.Fatalf("expected egress sidecar unit on disk: %v", err)
	}
	if _, err := os.Stat(filepath.Join(unitDir, quadlet.NetworkUnitFile("client"))); err != nil {
		t.Fatalf("expected isolated network unit for client: %v", err)
	}
	uidMapRaw, err := os.ReadFile(filepath.Join(eng.Store.BaseDir(), "egress", "uidmap.json"))
	if err != nil {
		t.Fatalf("expected uidmap.json written by Store: %v", err)
	}
	if !strings.Contains(string(uidMapRaw), `"client"`) || !strings.Contains(string(uidMapRaw), `"keycloak"`) {
		t.Fatalf("uidmap.json missing apps:\n%s", uidMapRaw)
	}

	// 3. Zero-drop blue/green v2 deploy with UNCHANGED egress.toml must NOT run `restart` on egress sidecar.
	cmdsBeforeV2 := len(fr.cmds)
	if _, err := eng.Deploy(t.Context(), Request{ManifestRaw: clRaw, Image: "localhost/sublet-client:v2", LocalImage: true}); err != nil {
		t.Fatalf("deploy client v2: %v", err)
	}
	for _, cmd := range fr.cmds[cmdsBeforeV2:] {
		if strings.Contains(cmd, "restart "+quadlet.EgressServiceName("client")) {
			t.Fatalf("unchanged egress sidecar was needlessly restarted during blue/green deploy: %s", cmd)
		}
	}

	// 4. Failed blue/green v3 deploy AFTER editing egress.toml must roll back egress unit to v1 content!
	writeEgressCfg(`
[services.keycloak]
target     = "127.0.0.1:17443"
sni        = ["auth.example.com"]
alias      = "auth.example.com"
port       = 443
allow_apps = ["client", "firstfail"]

[services.shared-pg]
target     = "192.168.10.20:5432"
alias      = "shared-pg"
port       = 5432
allow_apps = ["client"]
`)
	healthy.Store(false)
	if _, err := eng.Deploy(t.Context(), Request{ManifestRaw: clRaw, Image: "localhost/sublet-client:v3-bad", LocalImage: true}); err == nil {
		t.Fatal("expected v3-bad deploy to fail healthcheck")
	}
	egUnitAfterFail, err := os.ReadFile(egUnitPath)
	if err != nil {
		t.Fatalf("expected previous egress unit restored after failed deploy: %v", err)
	}
	if string(egUnitAfterFail) != string(egUnitV1) {
		t.Fatalf("egress unit not rolled back to prior version:\ngot:\n%s\nwant:\n%s", egUnitAfterFail, egUnitV1)
	}

	// 5. Failed FIRST deploy with egress must NOT leak egress unit or network unit on disk.
	ffRaw := []byte("app = \"firstfail\"\n[[routes]]\nport = 3000\ndomains = [\"ff.example.com\"]\n[web]\nhealthcheck = \"/healthz\"\n[deploy]\ndeploy_timeout = \"50ms\"\n")
	if _, err := eng.Deploy(t.Context(), Request{ManifestRaw: ffRaw, Image: "localhost/sublet-firstfail:v1", LocalImage: true}); err == nil {
		t.Fatal("expected firstfail deploy to fail healthcheck")
	}
	if _, err := os.Stat(filepath.Join(unitDir, quadlet.EgressUnitFile("firstfail"))); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed first deploy leaked egress unit: err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(unitDir, quadlet.NetworkUnitFile("firstfail"))); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed first deploy leaked network unit: err=%v", err)
	}

	// 6. sublet run uses deployed topology (not live egress.toml): adding keycloak to egress.toml
	//    before redeploying keycloak must NOT force --network app_keycloak_net on single-container keycloak.
	writeEgressCfg(`
[services.keycloak]
target     = "127.0.0.1:17443"
sni        = ["auth.example.com"]
alias      = "auth.example.com"
port       = 443
allow_apps = ["client", "keycloak"]
`)
	runCmd, err := eng.RunCommand("keycloak", RunOptions{}, []string{"echo", "hi"})
	if err != nil {
		t.Fatalf("RunCommand(keycloak): %v", err)
	}
	if slices.Contains(runCmd.Args, "app_keycloak_net") {
		t.Fatalf("RunCommand used undeployed egress network from live egress.toml: %v", runCmd.Args)
	}
	clRunCmd, err := eng.RunCommand("client", RunOptions{}, []string{"echo", "hi"})
	if err != nil {
		t.Fatalf("RunCommand(client): %v", err)
	}
	if !slices.Contains(clRunCmd.Args, "app_client_net") {
		t.Fatalf("RunCommand(client) missing deployed egress network app_client_net: %v", clRunCmd.Args)
	}

	// 7. Recreate with auto_rollback=false (StatusFailed) removes egress unit so it never auto-boots.
	recManifest := []byte("app = \"client\"\n[[routes]]\nport = 3000\ndomains = [\"client.example.com\"]\n[web]\nhealthcheck = \"/healthz\"\n[deploy]\nstrategy = \"recreate\"\nauto_rollback = false\ndeploy_timeout = \"50ms\"\n")
	healthy.Store(false)
	if _, err := eng.Deploy(t.Context(), Request{ManifestRaw: recManifest, Image: "localhost/sublet-client:v4-broken", LocalImage: true}); err == nil {
		t.Fatal("expected recreate auto_rollback=false deploy to fail")
	}
	if _, err := os.Stat(egUnitPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("StatusFailed app still has egress unit on disk: err=%v", err)
	}

	// 8. Remove client -> egress unit removed and client purged from uidmap.json.
	if err := eng.Remove(t.Context(), "client", true); err != nil {
		t.Fatalf("remove client: %v", err)
	}
	if _, err := os.Stat(egUnitPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected egress unit removed, stat err=%v", err)
	}
	uidMapAfter, err := os.ReadFile(filepath.Join(eng.Store.BaseDir(), "egress", "uidmap.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(uidMapAfter), `"client"`) {
		t.Fatalf("removed app still in uidmap.json:\n%s", uidMapAfter)
	}
}

func TestConcurrentEgressDeployAndPurgeNoLockDeadlock(t *testing.T) {
	fr := &fakeRunner{secrets: map[string]struct{}{}}
	eng, _, _ := newTestEngine(t, fr, roundTripFunc(func(*http.Request) (*http.Response, error) {
		return httpResp(http.StatusOK), nil
	}))
	egCfg := filepath.Join(t.TempDir(), "egress.toml")
	if err := os.WriteFile(egCfg, []byte(`
[services.keycloak]
target     = "127.0.0.1:17443"
sni        = ["auth.example.com"]
alias      = "auth.example.com"
port       = 443
allow_apps = ["raceapp"]
`), 0o640); err != nil {
		t.Fatal(err)
	}
	eng.EgressConfigPath = egCfg

	raw := []byte("app = \"raceapp\"\n[[routes]]\nport = 3000\ndomains = [\"race.example.com\"]\n[web]\nhealthcheck = \"/healthz\"\n")
	// Initial deploy writes uidmap.json atomically on allocation.
	if _, err := eng.Deploy(t.Context(), Request{ManifestRaw: raw, Image: "localhost/sublet-raceapp:v0", LocalImage: true}); err != nil {
		t.Fatalf("initial deploy: %v", err)
	}
	uidMapPath := filepath.Join(eng.Store.BaseDir(), "egress", "uidmap.json")
	if _, err := os.Stat(uidMapPath); err != nil {
		t.Fatalf("expected uidmap.json written on initial deploy: %v", err)
	}

	// Hammer concurrent Deploy (with egress) and Remove(purgeData=true) on the same app.
	// Any AB-BA lock inversion between .alloc.lock and app.lock will deadlock this test.
	done := make(chan struct{})
	go func() {
		defer close(done)
		var wg sync.WaitGroup
		for range 3 {
			wg.Go(func() {
				for range 8 {
					_, _ = eng.Deploy(t.Context(), Request{ManifestRaw: raw, Image: "localhost/sublet-raceapp:v2", LocalImage: true})
				}
			})
		}
		for range 2 {
			wg.Go(func() {
				for range 8 {
					_ = eng.Remove(t.Context(), "raceapp", true)
				}
			})
		}
		wg.Wait()
	}()

	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("deadlock detected between concurrent egress Deploy and Remove --purge-data")
	}
}

func TestRecreateReleaseHookFailureNeverMutatesLiveWebUnit(t *testing.T) {
	runner := &fakeRunner{}
	eng, unitDir, _ := newTestEngine(t, runner, roundTripFunc(func(_ *http.Request) (*http.Response, error) {
		return httpResp(http.StatusOK), nil
	}))

	// 1. Deploy single-container v1 on blue (no app_demo_net.network, Network=pasta:--no-map-gw).
	v1Manifest := []byte(`
app = "demo"
[[routes]]
port = 3000
domains = ["demo.example.com"]
[web]
healthcheck = "/healthz"
`)
	if _, err := eng.Deploy(t.Context(), Request{
		ManifestRaw: v1Manifest,
		Image:       "localhost/sublet-demo:v1",
		LocalImage:  true,
	}); err != nil {
		t.Fatalf("v1 deploy failed: %v", err)
	}
	v1WebUnit, err := quadlet.ReadTargetUnit(eng.Backend.Systemd(), "app_demo_web-blue.container")
	if err != nil {
		t.Fatalf("read v1 web unit: %v", err)
	}

	// 2. Deploy v2 with strategy="recreate", adding a worker (introducing app_demo_net.network)
	// plus a failing release hook. The live web-blue.container MUST remain completely untouched
	// during the release hook and during rollback of the newly added network unit.
	var webUnitDuringRelease string
	var webUnitAtNetworkStop string
	sawNetworkStop := false

	runner.failWhen = func(cmd backend.Cmd) error {
		desc := DescribeCmd(cmd)
		if cmd.Name == "systemd-run" && strings.Contains(desc, "app_demo_release_") {
			raw, _ := quadlet.ReadTargetUnit(eng.Backend.Systemd(), "app_demo_web-blue.container")
			webUnitDuringRelease = string(raw)
			return errors.New("release hook exited 1")
		}
		if cmd.Name == "systemctl" && slices.Contains(cmd.Args, "stop") && slices.Contains(cmd.Args, "app_demo_net-network.service") {
			sawNetworkStop = true
			raw, _ := quadlet.ReadTargetUnit(eng.Backend.Systemd(), "app_demo_web-blue.container")
			webUnitAtNetworkStop = string(raw)
		}
		return nil
	}

	v2Manifest := []byte(`
app = "demo"
[deploy]
strategy = "recreate"
release = "false"
[[routes]]
port = 3000
domains = ["demo.example.com"]
[web]
healthcheck = "/healthz"
[workers.jobs]
command = "work"
`)
	if _, err := eng.Deploy(t.Context(), Request{
		ManifestRaw: v2Manifest,
		Image:       "localhost/sublet-demo:v2",
		LocalImage:  true,
	}); err == nil {
		t.Fatal("expected v2 deploy with failing release hook to fail")
	}

	if webUnitDuringRelease != string(v1WebUnit) {
		t.Fatalf("live web-blue unit was mutated BEFORE release hook finished!\nwant:\n%s\ngot:\n%s", string(v1WebUnit), webUnitDuringRelease)
	}
	if !sawNetworkStop {
		t.Fatal("expected rollback to stop newly added app_demo_net-network.service")
	}
	if webUnitAtNetworkStop != string(v1WebUnit) {
		t.Fatalf("live web-blue unit differed when stopping app_demo_net-network.service:\n%s", webUnitAtNetworkStop)
	}
	if _, err := os.Stat(filepath.Join(unitDir, "app_demo_net.network")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected app_demo_net.network removed after rollback, stat err=%v", err)
	}
}

func TestConcurrentFirstRollbackRaceFree(t *testing.T) {
	fr := &fakeRunner{}
	eng, _, _ := newTestEngine(t, fr, func(*http.Request) (*http.Response, error) {
		return httpResp(http.StatusOK), nil
	})
	// Ensure Store.RouteDomains is wired once before exposing the engine (not lazily during RPCs).
	eng.Store.RouteDomains = eng.Traefik.ReadDomains

	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			_, _ = eng.Rollback(t.Context(), "nonexistent-app", "", RollbackOptions{})
		})
	}
	wg.Wait()
}

func TestConcurrentRollbackPreventsInversion(t *testing.T) {
	fr := &fakeRunner{}
	eng, _, _ := newTestEngine(t, fr, func(*http.Request) (*http.Response, error) {
		return httpResp(http.StatusOK), nil
	})
	rawManifest := []byte("app = \"rb\"\n[[routes]]\nport = 3000\ndomains = [\"rb.example.com\"]\n[web]\nhealthcheck = \"/healthz\"\n")
	if _, err := eng.Deploy(t.Context(), Request{ManifestRaw: rawManifest, Image: "localhost/sublet-rb:v1", LocalImage: true}); err != nil {
		t.Fatalf("deploy v1: %v", err)
	}
	if _, err := eng.Deploy(t.Context(), Request{ManifestRaw: rawManifest, Image: "localhost/sublet-rb:v2", LocalImage: true}); err != nil {
		t.Fatalf("deploy v2: %v", err)
	}

	// Hold app.lock while both rollbacks complete pre-lock PreviousRelease() + ClaimDomains()
	// so both deterministically contend on app.lock with the same preActiveID.
	holdReady := make(chan struct{})
	releaseLock := make(chan struct{})
	lockDone := make(chan struct{})
	go func() {
		defer close(lockDone)
		_ = eng.Store.WithAppLock("rb", func(*state.AppTx, error) error {
			close(holdReady)
			<-releaseLock
			return nil
		})
	}()
	<-holdReady

	var (
		wg        sync.WaitGroup
		succeeded atomic.Int32
		failed    atomic.Int32
	)
	for range 2 {
		wg.Go(func() {
			_, err := eng.Rollback(t.Context(), "rb", "", RollbackOptions{})
			if err == nil {
				succeeded.Add(1)
			} else {
				failed.Add(1)
			}
		})
	}
	// Give both goroutines time to pass pre-lock PreviousRelease + ClaimDomains and block on app.lock.
	time.Sleep(80 * time.Millisecond)
	close(releaseLock)
	<-lockDone
	wg.Wait()

	if succeeded.Load() != 1 || failed.Load() != 1 {
		t.Fatalf("concurrent rollbacks: succeeded=%d failed=%d, want 1 and 1", succeeded.Load(), failed.Load())
	}
	meta, err := eng.Store.LoadMeta("rb")
	if err != nil {
		t.Fatal(err)
	}
	if meta.ActiveImage != "localhost/sublet-rb:v1" {
		t.Fatalf("rollback inversion: ActiveImage=%q, want localhost/sublet-rb:v1", meta.ActiveImage)
	}
}

func TestReconcilePrestartAbsentAppSerializedWithDeploy(t *testing.T) {
	fr := &fakeRunner{}
	eng, unitDir, traefikDir := newTestEngine(t, fr, func(*http.Request) (*http.Response, error) {
		return httpResp(http.StatusOK), nil
	})
	rawManifest := []byte("app = \"raceapp\"\n[[routes]]\nport = 3000\ndomains = [\"race.example.com\"]\n[web]\nhealthcheck = \"/healthz\"\n")

	var (
		wg        sync.WaitGroup
		deployErr error
	)
	start := make(chan struct{})
	wg.Go(func() {
		<-start
		deployErr = func() error {
			_, err := eng.Deploy(t.Context(), Request{ManifestRaw: rawManifest, Image: "localhost/sublet-raceapp:v1", LocalImage: true})
			return err
		}()
	})
	wg.Go(func() {
		<-start
		_ = eng.ReconcilePrestart(t.Context(), "raceapp")
	})
	close(start)
	wg.Wait()

	if deployErr != nil {
		t.Fatalf("deploy failed under concurrent ReconcilePrestart: %v", deployErr)
	}
	if _, err := os.Stat(filepath.Join(traefikDir, "raceapp.yml")); err != nil {
		t.Fatalf("traefik route missing after concurrent ReconcilePrestart: %v", err)
	}
	if _, err := os.Stat(filepath.Join(unitDir, quadlet.WebUnitFile("raceapp", state.SlotBlue))); err != nil {
		t.Fatalf("web unit missing after concurrent ReconcilePrestart: %v", err)
	}
}

func TestUnsortedDomainsAndSupersededDeployOnDomainsChanged(t *testing.T) {
	fr := &fakeRunner{}
	eng, _, _ := newTestEngine(t, fr, func(*http.Request) (*http.Response, error) {
		return httpResp(http.StatusOK), nil
	})
	eng.Store.RouteDomains = eng.Traefik.ReadDomains

	var hookCalls [][]string
	eng.OnDomainsChanged = func(_ context.Context, _ string, domains []string) {
		hookCalls = append(hookCalls, slices.Clone(domains))
	}

	// Unsorted domains in TOML: both initial deploy and unchanged redeploy must invoke OnDomainsChanged.
	unsorted := []byte("app = \"domord\"\n[[routes]]\nport = 3000\ndomains = [\"z.example.com\", \"a.example.com\"]\n[web]\nhealthcheck = \"/healthz\"\n")
	if _, err := eng.Deploy(t.Context(), Request{ManifestRaw: unsorted, Image: "localhost/sublet-domord:v1", LocalImage: true}); err != nil {
		t.Fatalf("deploy v1: %v", err)
	}
	if _, err := eng.Deploy(t.Context(), Request{ManifestRaw: unsorted, Image: "localhost/sublet-domord:v2", LocalImage: true}); err != nil {
		t.Fatalf("deploy v2 (same unsorted domains): %v", err)
	}
	if len(hookCalls) != 2 {
		t.Fatalf("expected 2 OnDomainsChanged calls for unsorted unchanged redeploy, got %d: %v", len(hookCalls), hookCalls)
	}
	if !slices.Equal(hookCalls[1], []string{"a.example.com", "z.example.com"}) {
		t.Fatalf("unexpected normalized hook domains: %v", hookCalls[1])
	}

	// Superseded deploy: simulate Deploy A having committed d1, then Deploy B superseding with d2,
	// before Deploy A's SyncAppDomains runs. Deploy A must see changed=false and authDomains=[d2] != [d1].
	mD2 := []byte("app = \"domord\"\n[[routes]]\nport = 3000\ndomains = [\"d2.example.com\"]\n[web]\nhealthcheck = \"/healthz\"\n")
	staleClaim, err := eng.Store.ClaimDomains("domord", []string{"stale.example.com"})
	if err != nil {
		t.Fatalf("ClaimDomains(stale): %v", err)
	}
	if _, err := eng.Deploy(t.Context(), Request{ManifestRaw: mD2, Image: "localhost/sublet-domord:v3", LocalImage: true}); err != nil {
		t.Fatalf("deploy v3 (d2): %v", err)
	}
	authDoms, domChanged, err := eng.Store.SyncAppDomains("domord", staleClaim)
	if err != nil {
		t.Fatalf("delayed SyncAppDomains(stale): %v", err)
	}
	if domChanged || sameDomainSet(authDoms, []string{"stale.example.com"}) {
		t.Fatalf("superseded deploy should suppress OnDomainsChanged: domChanged=%v authDoms=%v", domChanged, authDoms)
	}
}

func TestConcurrentRollbackAndDeploySameDomainsFenced(t *testing.T) {
	fr := &fakeRunner{}
	eng, _, _ := newTestEngine(t, fr, func(*http.Request) (*http.Response, error) {
		return httpResp(http.StatusOK), nil
	})
	rawManifest := []byte("app = \"rbdep\"\n[[routes]]\nport = 3000\ndomains = [\"rbdep.example.com\"]\n[web]\nhealthcheck = \"/healthz\"\n")
	if _, err := eng.Deploy(t.Context(), Request{ManifestRaw: rawManifest, Image: "localhost/sublet-rbdep:v1", LocalImage: true}); err != nil {
		t.Fatalf("deploy v1: %v", err)
	}
	if _, err := eng.Deploy(t.Context(), Request{ManifestRaw: rawManifest, Image: "localhost/sublet-rbdep:v2", LocalImage: true}); err != nil {
		t.Fatalf("deploy v2: %v", err)
	}

	// Hold app.lock while Rollback completes pre-lock PreviousRelease() + ClaimDomains(),
	// then advance active release to v3 inside the lock before releasing it.
	holdReady := make(chan struct{})
	advanceNow := make(chan struct{})
	lockDone := make(chan struct{})
	var deployV3Err error
	go func() {
		defer close(lockDone)
		_ = eng.Store.WithExistingApp("rbdep", func(tx *state.AppTx) error {
			close(holdReady)
			<-advanceNow
			snap, err := tx.StageRelease(state.ReleaseSnapshot{Image: "localhost/sublet-rbdep:v3"}, rawManifest)
			if err != nil {
				deployV3Err = err
				return err
			}
			meta := tx.Meta()
			meta.ActiveImage = "localhost/sublet-rbdep:v3"
			meta.RecordRelease(snap.ID, state.DefaultReleaseRetention)
			deployV3Err = tx.SaveMeta(meta)
			return deployV3Err
		})
	}()
	<-holdReady

	rbDone := make(chan error, 1)
	go func() {
		_, err := eng.Rollback(t.Context(), "rbdep", "", RollbackOptions{})
		rbDone <- err
	}()
	time.Sleep(60 * time.Millisecond)
	close(advanceNow)
	<-lockDone

	if deployV3Err != nil {
		t.Fatalf("simulated v3 deploy: %v", deployV3Err)
	}
	if rbErr := <-rbDone; rbErr == nil || !strings.Contains(rbErr.Error(), "changed concurrently") {
		t.Fatalf("expected rollback to be fenced by concurrent v3 deploy, got: %v", rbErr)
	}
	meta, err := eng.Store.LoadMeta("rbdep")
	if err != nil {
		t.Fatal(err)
	}
	if meta.ActiveImage != "localhost/sublet-rbdep:v3" {
		t.Fatalf("expected v3 preserved after fenced rollback, got %q", meta.ActiveImage)
	}
}

type ctxStrictRunner struct {
	inner *fakeRunner
}

func (r *ctxStrictRunner) Run(ctx context.Context, cmd backend.Cmd) (backend.Result, error) {
	if err := ctx.Err(); err != nil {
		return backend.Result{}, err
	}
	return r.inner.Run(ctx, cmd)
}

func TestRecreateDrainFailureRestoresPriorWebAndRouteOrMarksFailed(t *testing.T) {
	rt := roundTripFunc(func(_ *http.Request) (*http.Response, error) {
		return httpResp(http.StatusOK), nil
	})
	fr := &fakeRunner{secrets: map[string]struct{}{}}
	eng, unitDir, traefikDir := newTestEngine(t, fr, rt)

	mV1 := []byte(`
app = "recdrain"
[deploy]
strategy = "recreate"
deploy_timeout = "50ms"
[[routes]]
port = 8080
domains = ["old.example.com"]
[web]
healthcheck = "/health"
[workers.bg]
command = ["/app/worker"]
[cron.tick]
schedule = "@hourly"
command = ["/app/tick"]
`)
	if _, err := eng.Deploy(t.Context(), Request{ManifestRaw: mV1, Image: "localhost/sublet-recdrain:v1", LocalImage: true}); err != nil {
		t.Fatalf("initial deploy: %v", err)
	}

	workerSvc := quadlet.WorkerServiceName("recdrain", "bg")
	webSvc := quadlet.WebServiceName("recdrain", state.SlotBlue)
	cronTimer := quadlet.CronTimerName("recdrain", "tick")

	// 1. auto_rollback = true: worker stop fails after web was already stopped.
	// Previous web, worker, cron timer, and previous route (old.example.com) must all be restored.
	var failWorkerStop atomic.Bool
	failWorkerStop.Store(true)
	fr.failWhen = func(cmd backend.Cmd) error {
		d := DescribeCmd(cmd)
		if failWorkerStop.Load() && strings.Contains(d, "stop "+workerSvc) {
			return errors.New("simulated hung worker stop")
		}
		return nil
	}
	fr.mu.Lock()
	fr.cmds = nil
	fr.mu.Unlock()

	mV2 := []byte(`
app = "recdrain"
[deploy]
strategy = "recreate"
deploy_timeout = "50ms"
[[routes]]
port = 8080
domains = ["new.example.com"]
[web]
healthcheck = "/health"
[workers.bg]
command = ["/app/worker"]
[cron.tick]
schedule = "@hourly"
command = ["/app/tick"]
`)
	_, err := eng.Deploy(t.Context(), Request{ManifestRaw: mV2, Image: "localhost/sublet-recdrain:v2", LocalImage: true})
	if err == nil || !strings.Contains(err.Error(), "stop live units before recreate") || !strings.Contains(err.Error(), "auto-rolled back") {
		t.Fatalf("expected recreate drain auto-rollback error, got: %v", err)
	}

	fr.mu.Lock()
	cmds := slices.Clone(fr.cmds)
	fr.mu.Unlock()
	if !slices.ContainsFunc(cmds, func(s string) bool { return strings.Contains(s, "restart "+webSvc) }) {
		t.Fatalf("expected previous web unit restarted after drain failure; cmds=%v", cmds)
	}
	if !slices.ContainsFunc(cmds, func(s string) bool { return strings.Contains(s, "restart "+workerSvc) }) {
		t.Fatalf("expected previous worker unit restarted after drain failure; cmds=%v", cmds)
	}
	if !slices.ContainsFunc(cmds, func(s string) bool { return strings.Contains(s, "enable --now "+cronTimer) }) {
		t.Fatalf("expected previous cron timer re-enabled after drain failure; cmds=%v", cmds)
	}
	routeRaw, err := os.ReadFile(filepath.Join(traefikDir, "recdrain.yml"))
	if err != nil || !strings.Contains(string(routeRaw), "old.example.com") || strings.Contains(string(routeRaw), "new.example.com") {
		t.Fatalf("expected previous route restored (old.example.com), got err=%v:\n%s", err, routeRaw)
	}
	meta, err := eng.Store.LoadMeta("recdrain")
	if err != nil || meta.Status != state.StatusRunning || meta.ActiveImage != "localhost/sublet-recdrain:v1" {
		t.Fatalf("unexpected meta after drain auto-rollback: (%+v, %v)", meta, err)
	}

	// 2. auto_rollback = false: drain failure must mark app failed and remove route (never running with stopped web).
	var failWorkerOnce atomic.Bool
	failWorkerOnce.Store(true)
	fr.failWhen = func(cmd backend.Cmd) error {
		d := DescribeCmd(cmd)
		if strings.Contains(d, "stop "+workerSvc) && failWorkerOnce.CompareAndSwap(true, false) {
			return errors.New("simulated hung worker stop")
		}
		return nil
	}
	mV2NoRollback := []byte(`
app = "recdrain"
[deploy]
strategy = "recreate"
auto_rollback = false
deploy_timeout = "50ms"
[[routes]]
port = 8080
domains = ["new.example.com"]
[web]
healthcheck = "/health"
[workers.bg]
command = ["/app/worker"]
[cron.tick]
schedule = "@hourly"
command = ["/app/tick"]
`)
	_, err = eng.Deploy(t.Context(), Request{ManifestRaw: mV2NoRollback, Image: "localhost/sublet-recdrain:v2", LocalImage: true})
	if err == nil || !strings.Contains(err.Error(), "auto_rollback=false") {
		t.Fatalf("expected auto_rollback=false error on drain failure, got: %v", err)
	}
	meta, err = eng.Store.LoadMeta("recdrain")
	if err != nil || meta.Status != state.StatusFailed {
		t.Fatalf("expected status=failed after auto_rollback=false drain failure, got (%+v, %v)", meta, err)
	}
	if _, err := os.Stat(filepath.Join(traefikDir, "recdrain.yml")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected traefik route removed after auto_rollback=false drain failure, stat err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(unitDir, quadlet.WebUnitFile("recdrain", state.SlotBlue))); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected web unit removed after auto_rollback=false drain failure, stat err=%v", err)
	}
}

func TestRecreateAutoRollbackRestoresRouteOnCancelAndPriorHealthFailure(t *testing.T) {
	var failAllHealth atomic.Bool
	var cancelDeploy context.CancelFunc
	var cancelOnce sync.Once
	rt := roundTripFunc(func(_ *http.Request) (*http.Response, error) {
		if failAllHealth.Load() {
			cancelOnce.Do(func() {
				if cancelDeploy != nil {
					cancelDeploy()
				}
			})
			return httpResp(http.StatusServiceUnavailable), nil
		}
		return httpResp(http.StatusOK), nil
	})
	fr := &fakeRunner{secrets: map[string]struct{}{}}
	eng, _, traefikDir := newTestEngine(t, fr, rt)
	eng.Runner = &ctxStrictRunner{inner: fr}

	mV1 := []byte(`
app = "reccancel"
[deploy]
strategy = "recreate"
deploy_timeout = "40ms"
[[routes]]
port = 8080
domains = ["old.example.com"]
[web]
healthcheck = "/health"
`)
	if _, err := eng.Deploy(t.Context(), Request{ManifestRaw: mV1, Image: "localhost/sublet-reccancel:v1", LocalImage: true}); err != nil {
		t.Fatalf("initial deploy: %v", err)
	}

	// Cancel caller context during v2 healthcheck AND fail prior-slot healthcheck during auto-rollback.
	// Auto-rollback must still run under WithoutCancel and restore old.example.com route.
	failAllHealth.Store(true)
	deployCtx, cancel := context.WithCancel(t.Context())
	cancelDeploy = cancel
	defer cancel()

	mV2 := []byte(`
app = "reccancel"
[deploy]
strategy = "recreate"
deploy_timeout = "40ms"
[[routes]]
port = 8080
domains = ["new.example.com"]
[web]
healthcheck = "/health"
`)
	_, err := eng.Deploy(deployCtx, Request{ManifestRaw: mV2, Image: "localhost/sublet-reccancel:v2", LocalImage: true})
	if err == nil || !strings.Contains(err.Error(), "previous slot healthcheck failed") {
		t.Fatalf("expected prior slot healthcheck failure during auto-rollback, got: %v", err)
	}
	routeRaw, err := os.ReadFile(filepath.Join(traefikDir, "reccancel.yml"))
	if err != nil || !strings.Contains(string(routeRaw), "old.example.com") || strings.Contains(string(routeRaw), "new.example.com") {
		t.Fatalf("expected previous route restored even when prior healthcheck & caller ctx failed, got err=%v:\n%s", err, routeRaw)
	}
}

func TestBlueGreenCanceledHealthcheckStopsCandidateUnderWithoutCancel(t *testing.T) {
	var cancelDeploy context.CancelFunc
	var cancelOnce sync.Once
	var failGreen atomic.Bool
	rt := roundTripFunc(func(_ *http.Request) (*http.Response, error) {
		if failGreen.Load() {
			cancelOnce.Do(func() {
				if cancelDeploy != nil {
					cancelDeploy()
				}
			})
			return httpResp(http.StatusServiceUnavailable), nil
		}
		return httpResp(http.StatusOK), nil
	})
	fr := &fakeRunner{secrets: map[string]struct{}{}}
	eng, unitDir, _ := newTestEngine(t, fr, rt)
	eng.Runner = &ctxStrictRunner{inner: fr}

	m := []byte(`
app = "bgcancel"
[deploy]
deploy_timeout = "100ms"
[[routes]]
port = 8080
domains = ["bg.example.com"]
[web]
healthcheck = "/health"
`)
	if _, err := eng.Deploy(t.Context(), Request{ManifestRaw: m, Image: "localhost/sublet-bgcancel:v1", LocalImage: true}); err != nil {
		t.Fatalf("initial deploy: %v", err)
	}

	fr.mu.Lock()
	fr.cmds = nil
	fr.mu.Unlock()
	failGreen.Store(true)
	deployCtx, cancel := context.WithCancel(t.Context())
	cancelDeploy = cancel
	defer cancel()

	if _, err := eng.Deploy(deployCtx, Request{ManifestRaw: m, Image: "localhost/sublet-bgcancel:v2", LocalImage: true}); err == nil {
		t.Fatal("expected canceled blue/green deploy to fail")
	}

	fr.mu.Lock()
	cmds := slices.Clone(fr.cmds)
	fr.mu.Unlock()
	greenSvc := quadlet.WebServiceName("bgcancel", state.SlotGreen)
	if !slices.ContainsFunc(cmds, func(s string) bool { return strings.Contains(s, "stop "+greenSvc) }) {
		t.Fatalf("expected candidate web-green stopped under WithoutCancel; cmds=%v", cmds)
	}
	if _, err := os.Stat(filepath.Join(unitDir, quadlet.WebUnitFile("bgcancel", state.SlotGreen))); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected candidate web-green unit removed after cancel, stat err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(unitDir, quadlet.WebUnitFile("bgcancel", state.SlotBlue))); err != nil {
		t.Fatalf("expected live web-blue unit preserved after cancel: %v", err)
	}
}

func TestTraefikRouterConfirmationExplicitCases(t *testing.T) {
	cfg := traefik.RouteConfig{
		App:    "demo",
		Slot:   state.SlotBlue,
		Routes: []traefik.Route{{Domains: []string{"demo.example.com"}, UpstreamPort: 18002}},
	}

	t.Run("401_403_500_fail_closed", func(t *testing.T) {
		for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusInternalServerError, http.StatusBadGateway} {
			eng := &Engine{
				TraefikAPIURL:         "http://127.0.0.1:18000",
				CutoverConfirmTimeout: 50 * time.Millisecond,
				CutoverDelay:          time.Millisecond,
				HTTPClient:            &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) { return httpResp(status), nil })},
			}
			if err := eng.confirmTraefikRoute(t.Context(), cfg, false); err == nil {
				t.Fatalf("expected HTTP %d from Traefik API to fail closed", status)
			}
		}
	})

	t.Run("malformed_url_and_timeout_fail_closed", func(t *testing.T) {
		for _, badURL := range []string{"http://[::1", "http://169.254.169.254:18000", "https://127.0.0.1:18000"} {
			engBadURL := &Engine{
				TraefikAPIURL:         badURL,
				CutoverConfirmTimeout: 50 * time.Millisecond,
				CutoverDelay:          time.Millisecond,
			}
			if err := engBadURL.confirmTraefikRoute(t.Context(), cfg, false); err == nil {
				t.Fatalf("expected invalid/non-loopback Traefik API URL %q to fail closed", badURL)
			}
		}

		engTimeout := &Engine{
			TraefikAPIURL:         "http://127.0.0.1:18000",
			CutoverConfirmTimeout: 50 * time.Millisecond,
			CutoverDelay:          time.Millisecond,
			HTTPClient: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return nil, context.DeadlineExceeded
			})},
		}
		if err := engTimeout.confirmTraefikRoute(t.Context(), cfg, false); err == nil {
			t.Fatal("expected Traefik API request timeout to fail closed")
		}
	})

	t.Run("404_retries_then_confirms_on_200", func(t *testing.T) {
		var calls atomic.Int32
		eng := &Engine{
			TraefikAPIURL:         "http://127.0.0.1:18000",
			PollInterval:          5 * time.Millisecond,
			CutoverConfirmTimeout: 200 * time.Millisecond,
			HTTPClient: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				if calls.Add(1) < 3 {
					return httpResp(http.StatusNotFound), nil
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(`{"service":"app-demo_0-blue","rule":"Host(` + "`demo.example.com`" + `)","status":"enabled"}`)),
					Header:     make(http.Header),
				}, nil
			})},
		}
		if err := eng.confirmTraefikRoute(t.Context(), cfg, false); err != nil {
			t.Fatalf("expected 404 -> 200 to confirm cutover, got: %v", err)
		}
		if calls.Load() != 3 {
			t.Fatalf("expected 3 probes, got %d", calls.Load())
		}
	})

	t.Run("connection_refused_falls_back_to_cutover_delay", func(t *testing.T) {
		eng := &Engine{
			TraefikAPIURL:         "http://127.0.0.1:18000",
			CutoverConfirmTimeout: 50 * time.Millisecond,
			CutoverDelay:          time.Millisecond,
			HTTPClient: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return nil, syscall.ECONNREFUSED
			})},
		}
		if err := eng.confirmTraefikRoute(t.Context(), cfg, false); err != nil {
			t.Fatalf("expected ECONNREFUSED to fall back to CutoverDelay, got: %v", err)
		}
	})
}

func TestTraefikCutoverKeepsOldSlotOnRedirectOrBodyTimeout(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
	}{
		{"redirect", http.StatusFound},
		{"body_timeout", http.StatusOK},
		{"not_found_body_timeout", http.StatusNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fr := &fakeRunner{}
			apiCalls := 0
			eng, _, _ := newTestEngine(t, fr, func(req *http.Request) (*http.Response, error) {
				if req.URL.Path == "/health" {
					return httpResp(http.StatusOK), nil
				}
				apiCalls++
				if apiCalls == 1 {
					resp := httpResp(tc.status)
					if tc.status == http.StatusFound {
						resp.Header.Set("Location", "/redirected")
					} else {
						resp.Body = io.NopCloser(iotest.ErrReader(context.DeadlineExceeded))
					}
					return resp, nil
				}
				// Following the redirect or retrying the timed-out read would wrongly authorize drain.
				resp := httpResp(http.StatusOK)
				resp.Body = io.NopCloser(strings.NewReader("{\"status\":\"enabled\",\"service\":\"app-demo_0-green\",\"rule\":\"Host(`demo.example.com`)\"}"))
				return resp, nil
			})
			req := Request{ManifestRaw: []byte("app = \"demo\"\n[[routes]]\nport = 8080\ndomains = [\"demo.example.com\"]\n[web]\nhealthcheck = \"/health\"\n"), Image: "localhost/sublet-demo:v1", LocalImage: true}
			prev, err := eng.Deploy(t.Context(), req)
			if err != nil {
				t.Fatal(err)
			}
			eng.TraefikAPIURL = "http://127.0.0.1:18000"
			eng.CutoverSettleDelay = -1
			req.Image = "localhost/sublet-demo:v2"
			_, err = eng.Deploy(t.Context(), req)
			if err == nil || apiCalls != 1 {
				t.Fatalf("cutover err=%v, API requests=%d; want failure on the first response", err, apiCalls)
			}
			if tc.status != http.StatusFound && !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("expected body timeout, got %v", err)
			}
			meta, err := eng.Store.LoadMeta("demo")
			if err != nil || meta.ActiveReleaseID != prev.ReleaseID {
				t.Fatalf("previous release not preserved: meta=%+v err=%v", meta, err)
			}
			if st := fr.UnitState(quadlet.WebServiceName("demo", prev.ActiveSlot)); st.Active != "active" {
				t.Fatalf("previous slot drained: %+v", st)
			}
			if route, err := eng.Traefik.ReadRaw("demo"); err != nil || !strings.Contains(string(route), "app-demo_0-blue") {
				t.Fatalf("previous route not restored: %s err=%v", route, err)
			}
		})
	}
}

func TestCgroupOOMBaselineDelta(t *testing.T) {
	var oomCount atomic.Uint64
	oomCount.Store(2) // stale OOM count from an earlier deploy on the same slot

	fr := &fakeRunner{
		secrets: map[string]struct{}{},
		respondTo: func(cmd backend.Cmd) (backend.Result, bool) {
			if cmd.Name == "systemctl" && slices.Contains(cmd.Args, "show") {
				return backend.Result{
					Stdout: "ActiveState=activating\nSubState=start\nResult=success\nExecMainStatus=0\nNRestarts=0\nControlGroup=/user.slice/app_oom_web-blue.service\n",
				}, true
			}
			return backend.Result{}, false
		},
	}
	var probes atomic.Int32
	eng, _, _ := newTestEngine(t, fr, roundTripFunc(func(*http.Request) (*http.Response, error) {
		if probes.Add(1) >= 4 {
			return httpResp(http.StatusOK), nil
		}
		return httpResp(http.StatusServiceUnavailable), nil
	}))
	eng.ReadCgroupOOMKills = func(string) (uint64, bool) {
		return oomCount.Load(), true
	}

	sd := eng.Backend.Systemd()
	svc := quadlet.WebServiceName("oom", state.SlotBlue)
	baseline := eng.captureCgroupOOMBaseline(t.Context(), sd, svc)
	if baseline != 2 {
		t.Fatalf("captureCgroupOOMBaseline = %d, want 2", baseline)
	}

	// Unchanged stale OOM count (2 == baseline 2) must not trigger a false OOM kill.
	if _, err := eng.waitCandidateReady(t.Context(), sd, candidateReadySpec{
		targetSvc:     svc,
		port:          18002,
		healthPath:    "/health",
		allowRedirect: true,
		timeout:       200 * time.Millisecond,
		oomBaseline:   baseline,
	}); err != nil {
		t.Fatalf("stale OOM count triggered false failure: %v", err)
	}

	// Incrementing OOM count above baseline (3 > 2) must abort immediately as OOM-killed.
	probes.Store(0)
	oomCount.Store(3)
	eng.HTTPClient = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return httpResp(http.StatusServiceUnavailable), nil
	})}
	_, err := eng.waitCandidateReady(t.Context(), sd, candidateReadySpec{
		targetSvc:     svc,
		port:          18002,
		healthPath:    "/health",
		allowRedirect: true,
		timeout:       200 * time.Millisecond,
		oomBaseline:   baseline,
	})
	if err == nil || !strings.Contains(err.Error(), "OOM-killed") {
		t.Fatalf("expected OOM-killed error when cgroup count rises above baseline, got: %v", err)
	}
}

func TestDeployStartAndReconcileHealthcheckRedirectPolicy(t *testing.T) {
	const wantDiag = "GET / returned 302 -> /login; set [web] healthcheck or remove healthcheck_allow_redirect = false"
	redirResp := func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusFound,
			Header:     http.Header{"Location": []string{"/login"}},
			Body:       io.NopCloser(strings.NewReader("")),
		}, nil
	}

	makeManifest := func(app, strategy string, strict bool) []byte {
		strictLine := ""
		if strict {
			strictLine = "healthcheck_allow_redirect = false\n"
		}
		return []byte("app = \"" + app + "\"\n" +
			"[[routes]]\nport = 3000\ndomains = [\"" + app + ".example.com\"]\n" +
			"[deploy]\nstrategy = \"" + strategy + "\"\ndeploy_timeout = \"150ms\"\n" +
			"[web]\n" + strictLine)
	}

	// 1. Blue-green & recreate Deploy: 302 succeeds by default, fails with Location hint when strict.
	for _, strat := range []string{"blue-green", "recreate"} {
		t.Run("deploy_"+strat, func(t *testing.T) {
			fr := &fakeRunner{}
			eng, _, _ := newTestEngine(t, fr, redirResp)
			eng.PollInterval = 15 * time.Millisecond

			okApp := "redir-ok-" + strat
			if _, err := eng.Deploy(t.Context(), Request{
				ManifestRaw: makeManifest(okApp, strat, false),
				Image:       "ghcr.io/org/app:v1",
			}); err != nil {
				t.Fatalf("%s deploy with default 3xx policy failed: %v", strat, err)
			}

			strictApp := "redir-strict-" + strat
			_, err := eng.Deploy(t.Context(), Request{
				ManifestRaw: makeManifest(strictApp, strat, true),
				Image:       "ghcr.io/org/app:v1",
			})
			if err == nil || !strings.Contains(err.Error(), wantDiag) {
				t.Fatalf("%s deploy with healthcheck_allow_redirect=false got err=%v, want substring %q", strat, err, wantDiag)
			}
		})
	}

	// 2. Start (lifecycle.go) and ReconcileConverge (reconcile.go) forward HealthcheckAllowsRedirect().
	for _, tc := range []struct {
		name   string
		strict bool
	}{
		{name: "default_allows_302", strict: false},
		{name: "strict_rejects_302", strict: true},
	} {
		t.Run("start_and_reconcile_"+tc.name, func(t *testing.T) {
			fr := &fakeRunner{}
			var allow200 atomic.Bool
			allow200.Store(true)
			eng, _, _ := newTestEngine(t, fr, func(r *http.Request) (*http.Response, error) {
				if allow200.Load() {
					return httpResp(http.StatusOK), nil
				}
				return redirResp(r)
			})
			eng.PollInterval = 15 * time.Millisecond

			raw := makeManifest("redir-life", "blue-green", tc.strict)
			if _, err := eng.Deploy(t.Context(), Request{
				ManifestRaw: raw,
				Image:       "ghcr.io/org/app:v1",
			}); err != nil {
				t.Fatalf("seed deploy failed: %v", err)
			}
			if err := eng.Stop(t.Context(), "redir-life"); err != nil {
				t.Fatalf("Stop failed: %v", err)
			}

			// Switch health endpoint to 302 -> /login and verify Start().
			allow200.Store(false)
			startErr := eng.Start(t.Context(), "redir-life")
			if tc.strict {
				if startErr == nil || !strings.Contains(startErr.Error(), wantDiag) {
					t.Fatalf("Start (strict) got err=%v, want substring %q", startErr, wantDiag)
				}
				// Re-start with 200 so status is running before testing ReconcileConverge.
				allow200.Store(true)
				if err := eng.Start(t.Context(), "redir-life"); err != nil {
					t.Fatalf("Start recovery failed: %v", err)
				}
				allow200.Store(false)
			} else if startErr != nil {
				t.Fatalf("Start (default) failed on 302: %v", startErr)
			}

			// Force ReconcileConverge to restart and healthcheck the running web unit.
			fr.respondTo = func(cmd backend.Cmd) (backend.Result, bool) {
				if cmd.Name == "systemctl" && slices.Contains(cmd.Args, "show") {
					return backend.Result{Stdout: "LoadState=loaded\nActiveState=inactive\nSubState=dead\n"}, true
				}
				return backend.Result{}, false
			}
			recErr := eng.ReconcileConverge(t.Context())
			if tc.strict {
				if recErr == nil || !strings.Contains(recErr.Error(), wantDiag) {
					t.Fatalf("ReconcileConverge (strict) got err=%v, want substring %q", recErr, wantDiag)
				}
			} else if recErr != nil {
				t.Fatalf("ReconcileConverge (default) failed on 302: %v", recErr)
			}
		})
	}
}

func TestRollbackSecretWarnings(t *testing.T) {
	fr := &fakeRunner{}
	eng, _, _ := newTestEngine(t, fr, func(*http.Request) (*http.Response, error) {
		return httpResp(http.StatusOK), nil
	})
	manifestRaw := []byte(`
app = "rbwarn"
[env]
TOKEN = "${secret:TOKEN}"
[[routes]]
port = 3000
domains = ["rbwarn.example.com"]
[web]
healthcheck = "/healthz"
`)

	// Seed initial TOKEN v1 before v1/v2 deploys.
	if err := eng.Store.WithEnsuredApp("rbwarn", eng.Backend.UIDOffsetForApp, func(tx *state.AppTx) error {
		meta := tx.Meta()
		meta.ActiveSecrets = map[string]string{"TOKEN": "rbwarn_TOKEN_1111111111111111"}
		return tx.SaveMeta(meta)
	}); err != nil {
		t.Fatal(err)
	}

	// Deploy v1 and v2 with identical secrets -> rollback emits zero warnings.
	if _, err := eng.Deploy(t.Context(), Request{ManifestRaw: manifestRaw, Image: "ghcr.io/org/rbwarn:v1"}); err != nil {
		t.Fatalf("deploy v1: %v", err)
	}
	if _, err := eng.Deploy(t.Context(), Request{ManifestRaw: manifestRaw, Image: "ghcr.io/org/rbwarn:v2"}); err != nil {
		t.Fatalf("deploy v2: %v", err)
	}
	rbClean, err := eng.Rollback(t.Context(), "rbwarn", "", RollbackOptions{})
	if err != nil {
		t.Fatalf("clean rollback: %v", err)
	}
	if len(rbClean.Warnings) != 0 {
		t.Fatalf("expected no warnings when secrets match active and target release, got %v", rbClean.Warnings)
	}

	// Rotate secret between v2 and v3 (deployed, nothing staged) -> rolling back to v2 warns
	// that current active_secrets differs from target release's deployed_secrets.
	if err := eng.Store.WithExistingApp("rbwarn", func(tx *state.AppTx) error {
		meta := tx.Meta()
		meta.ActiveSecrets = map[string]string{"TOKEN": "rbwarn_TOKEN_2222222222222222"}
		return tx.SaveMeta(meta)
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Deploy(t.Context(), Request{ManifestRaw: manifestRaw, Image: "ghcr.io/org/rbwarn:v3"}); err != nil {
		t.Fatalf("deploy v3: %v", err)
	}
	rbDiffTarget, err := eng.Rollback(t.Context(), "rbwarn", "", RollbackOptions{})
	if err != nil {
		t.Fatalf("rollback with target secret diff: %v", err)
	}
	if len(rbDiffTarget.Warnings) != 1 || !strings.Contains(rbDiffTarget.Warnings[0], "TOKEN") {
		t.Fatalf("expected warning naming TOKEN when active_secrets differs from target release, got %v", rbDiffTarget.Warnings)
	}

	// Unreadable active release snapshot must report unknown staged status rather than
	// falsely reporting already-deployed active_secrets as newly staged.
	metaBefore, err := eng.Store.LoadMeta("rbwarn")
	if err != nil {
		t.Fatal(err)
	}
	activeRelJSON := filepath.Join(eng.Store.BaseDir(), "apps", "rbwarn", "releases", metaBefore.ActiveReleaseID, "release.json")
	if err := os.Remove(activeRelJSON); err != nil {
		t.Fatalf("remove active release.json: %v", err)
	}
	rbUnknownActive, err := eng.Rollback(t.Context(), "rbwarn", "", RollbackOptions{})
	if err != nil {
		t.Fatalf("rollback with unreadable active release: %v", err)
	}
	if len(rbUnknownActive.Warnings) != 1 ||
		!strings.Contains(rbUnknownActive.Warnings[0], "could not be read") ||
		!strings.Contains(rbUnknownActive.Warnings[0], "unknown") ||
		strings.Contains(rbUnknownActive.Warnings[0], "staged keys applied") {
		t.Fatalf("expected unknown-active-release warning without false staged-keys claim, got %v", rbUnknownActive.Warnings)
	}
}

func TestReleaseHookBlueGreenVolumeWarningAndVolumeOverride(t *testing.T) {
	rt := roundTripFunc(func(_ *http.Request) (*http.Response, error) {
		return httpResp(http.StatusOK), nil
	})
	var hookArgs []string
	var rmCtrs []string
	fr := &fakeRunner{secrets: map[string]struct{}{}}
	eng, _, _ := newTestEngine(t, fr, rt)
	eng.Runner = runnerFunc(func(ctx context.Context, cmd backend.Cmd) (backend.Result, error) {
		if cmd.Name == "systemd-run" && slices.Contains(cmd.Args, "podman") && slices.Contains(cmd.Args, "run") {
			hookArgs = slices.Clone(cmd.Args)
		}
		if cmd.Name == "podman" && len(cmd.Args) >= 3 && cmd.Args[0] == "rm" && cmd.Args[1] == "-f" {
			rmCtrs = append(rmCtrs, cmd.Args[len(cmd.Args)-1])
		}
		return fr.Run(ctx, cmd)
	})

	// 1. Blue-green with deploy.release and mounted web.volumes emits a concise warning and cleans up container on exit.
	res, err := eng.Deploy(t.Context(), Request{
		ManifestRaw: []byte(`
app = "bgrel"
[deploy]
strategy = "blue-green"
release = "migrate"
[[routes]]
port = 3000
domains = ["bgrel.example.com"]
[web]
healthcheck = "/healthz"
volumes = ["data:/data"]
`),
		Image:      "localhost/sublet-bgrel:v1",
		LocalImage: true,
	})
	if err != nil {
		t.Fatalf("deploy bgrel v1: %v", err)
	}
	if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "blue-green") || !strings.Contains(res.Warnings[0], "mounted volumes") || strings.Contains(res.Warnings[0], "while the previous slot was live") {
		t.Fatalf("expected first-deploy blue-green volume warning without live-slot claim, got: %v", res.Warnings)
	}
	if !slices.ContainsFunc(rmCtrs, func(s string) bool { return strings.HasPrefix(s, "app_bgrel_release_") }) {
		t.Fatalf("expected release container force-removed on normal exit, got %v", rmCtrs)
	}
	if !strings.Contains(strings.Join(hookArgs, " "), "/volumes/data:/data") {
		t.Fatalf("expected default web volume mounted on release hook, got: %v", hookArgs)
	}
	if strings.Contains(strings.Join(hookArgs, " "), "--entrypoint") {
		t.Fatalf("expected release hook to preserve image ENTRYPOINT by default, got: %v", hookArgs)
	}

	// 2. Explicit release_volumes = [] mounts zero volumes and emits no blue-green volume warning.
	hookArgs = nil
	resNoVol, err := eng.Deploy(t.Context(), Request{
		ManifestRaw: []byte(`
app = "bgrel"
[deploy]
strategy = "blue-green"
release = "migrate"
release_volumes = []
[[routes]]
port = 3000
domains = ["bgrel.example.com"]
[web]
healthcheck = "/healthz"
volumes = ["data:/data"]
`),
		Image:      "localhost/sublet-bgrel:v2",
		LocalImage: true,
	})
	if err != nil {
		t.Fatalf("deploy bgrel v2: %v", err)
	}
	if len(resNoVol.Warnings) != 0 {
		t.Fatalf("expected no warning when release_volumes=[], got %v", resNoVol.Warnings)
	}
	if strings.Contains(strings.Join(hookArgs, " "), "-v ") {
		t.Fatalf("expected zero volume mounts with release_volumes=[], got %v", hookArgs)
	}

	// 3. Explicit release_volumes = ["mig:/mig"] overrides web.volumes.
	hookArgs = nil
	resOverride, err := eng.Deploy(t.Context(), Request{
		ManifestRaw: []byte(`
app = "bgrel"
[deploy]
strategy = "blue-green"
release = "migrate"
release_volumes = ["mig:/mig"]
[[routes]]
port = 3000
domains = ["bgrel.example.com"]
[web]
healthcheck = "/healthz"
volumes = ["data:/data"]
`),
		Image:      "localhost/sublet-bgrel:v3",
		LocalImage: true,
	})
	if err != nil {
		t.Fatalf("deploy bgrel v3: %v", err)
	}
	if len(resOverride.Warnings) != 1 || !strings.Contains(resOverride.Warnings[0], "while the previous slot was live") {
		t.Fatalf("expected live-slot blue-green warning on redeploy with explicit release_volumes, got %v", resOverride.Warnings)
	}
	joinedOverride := strings.Join(hookArgs, " ")
	if !strings.Contains(joinedOverride, "/volumes/mig:/mig") || strings.Contains(joinedOverride, "/volumes/data:/data") {
		t.Fatalf("expected only mig:/mig mounted on release hook, got: %v", hookArgs)
	}
}

func TestDeployFailsOnMissingAddonSecretEnvBeforeWritingUnits(t *testing.T) {
	rt := roundTripFunc(func(_ *http.Request) (*http.Response, error) {
		return httpResp(http.StatusOK), nil
	})
	fr := &fakeRunner{secrets: map[string]struct{}{}}
	eng, _, _ := newTestEngine(t, fr, rt)
	raw := []byte(`
app = "addonsec"
[[routes]]
port = 8080
domains = ["addonsec.example.com"]
[web]
[addons.db]
image = "docker.io/library/postgres:16-alpine"
env = { POSTGRES_PASSWORD = "${secret:DB_PASSWORD}" }
`)
	_, err := eng.Deploy(t.Context(), Request{
		ManifestRaw: raw,
		Image:       "localhost/sublet-addonsec:v1",
		LocalImage:  true,
	})
	if err == nil {
		t.Fatal("expected deploy to fail when addon env references unstaged secret")
	}
	for _, want := range []string{"DB_PASSWORD", "sublet secret set"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error = %q, want substring %q", err.Error(), want)
		}
	}
	units, readErr := quadlet.ReadAllTargetUnits(eng.Backend.Systemd(), "addonsec")
	if readErr != nil {
		t.Fatalf("ReadAllTargetUnits: %v", readErr)
	}
	if len(units) != 0 {
		t.Fatalf("expected zero units written on missing addon secret_env, got %v", units)
	}
}

func TestDeployFilesRollbackPreflightEgressAndGC(t *testing.T) {
	rt := roundTripFunc(func(_ *http.Request) (*http.Response, error) {
		return httpResp(http.StatusOK), nil
	})
	fr := &fakeRunner{secrets: map[string]struct{}{}}
	eng, _, _ := newTestEngine(t, fr, rt)
	baseDir := eng.Store.BaseDir()

	rawManifest := []byte(`
app = "cfgapp"
[deploy]
strategy = "recreate"
[[routes]]
port = 8080
domains = ["cfgapp.example.com"]
[web]
files = ["./Caddyfile:/etc/caddy/Caddyfile"]
[addons.pgb]
image = "docker.io/edoburu/pgbouncer:latest"
files = ["pgbouncer.ini:/etc/pgbouncer/pgbouncer.ini"]
`)

	// Release 1
	r1, err := eng.Deploy(t.Context(), Request{
		ManifestRaw: rawManifest,
		Files: map[string][]byte{
			"Caddyfile":     []byte("v1-caddy\n"),
			"pgbouncer.ini": []byte("v1-pgb\n"),
		},
		Image:      "localhost/sublet-cfgapp:v1",
		LocalImage: true,
	})
	if err != nil {
		t.Fatalf("deploy v1: %v", err)
	}
	snap1, _, err := eng.Store.LoadRelease("cfgapp", r1.ReleaseID)
	if err != nil {
		t.Fatalf("LoadRelease v1: %v", err)
	}
	hash1Caddy := snap1.DeployedFiles["Caddyfile"]
	hash1Pgb := snap1.DeployedFiles["pgbouncer.ini"]
	if hash1Caddy == "" || hash1Pgb == "" {
		t.Fatalf("expected DeployedFiles in release 1 snapshot, got %+v", snap1.DeployedFiles)
	}

	// Verify 0444 file mode inside 0750 configs dir.
	cfgDir := filepath.Join(baseDir, "apps", "cfgapp", "configs")
	dirInfo, err := os.Stat(cfgDir)
	if err != nil || dirInfo.Mode().Perm() != 0o750 {
		t.Fatalf("configs dir mode = %v (err=%v), want 0750", dirInfo, err)
	}
	fileInfo, err := os.Stat(filepath.Join(cfgDir, hash1Caddy))
	if err != nil || fileInfo.Mode().Perm() != 0o444 {
		t.Fatalf("config file mode = %v (err=%v), want 0444", fileInfo, err)
	}

	// CheckAppEgressStatus reports no false drift for apps with files.
	egStatus, err := eng.CheckAppEgressStatus("cfgapp", nil)
	if err != nil {
		t.Fatalf("CheckAppEgressStatus: %v", err)
	}
	if egStatus.Classification != EgressApplyUnchanged || egStatus.EgressStale {
		t.Fatalf("expected no drift in CheckAppEgressStatus, got %+v", egStatus)
	}

	// Release 2 updates Caddyfile only (pgbouncer.ini unchanged).
	r2, err := eng.Deploy(t.Context(), Request{
		ManifestRaw: rawManifest,
		Files: map[string][]byte{
			"Caddyfile":     []byte("v2-caddy\n"),
			"pgbouncer.ini": []byte("v1-pgb\n"),
		},
		Image:      "localhost/sublet-cfgapp:v2",
		LocalImage: true,
	})
	if err != nil {
		t.Fatalf("deploy v2: %v", err)
	}
	snap2, _, err := eng.Store.LoadRelease("cfgapp", r2.ReleaseID)
	if err != nil {
		t.Fatal(err)
	}
	hash2Caddy := snap2.DeployedFiles["Caddyfile"]
	if hash2Caddy == hash1Caddy || snap2.DeployedFiles["pgbouncer.ini"] != hash1Pgb {
		t.Fatalf("unexpected v2 hashes: %+v", snap2.DeployedFiles)
	}

	// Rollback rewinds Caddyfile atomically to hash1Caddy.
	rb, err := eng.Rollback(t.Context(), "cfgapp", r1.ReleaseID, RollbackOptions{})
	if err != nil {
		t.Fatalf("rollback to v1: %v", err)
	}
	snapRB, _, err := eng.Store.LoadRelease("cfgapp", rb.ReleaseID)
	if err != nil {
		t.Fatal(err)
	}
	if snapRB.DeployedFiles["Caddyfile"] != hash1Caddy {
		t.Fatalf("rollback DeployedFiles[Caddyfile] = %q, want %q", snapRB.DeployedFiles["Caddyfile"], hash1Caddy)
	}

	// Redeploy preserves DeployedFiles.
	redep, err := eng.Redeploy(t.Context(), "cfgapp", RedeployOptions{})
	if err != nil {
		t.Fatalf("redeploy: %v", err)
	}
	snapRedep, _, err := eng.Store.LoadRelease("cfgapp", redep.ReleaseID)
	if err != nil {
		t.Fatal(err)
	}
	if snapRedep.DeployedFiles["Caddyfile"] != hash1Caddy {
		t.Fatalf("redeploy DeployedFiles[Caddyfile] = %q, want %q", snapRedep.DeployedFiles["Caddyfile"], hash1Caddy)
	}

	// Missing-file *os.Root preflight fails rollback BEFORE stopping live units in recreate mode.
	if err := os.Remove(filepath.Join(cfgDir, hash2Caddy)); err != nil {
		t.Fatal(err)
	}
	fr.mu.Lock()
	fr.cmds = nil
	fr.mu.Unlock()
	if _, err := eng.Rollback(t.Context(), "cfgapp", r2.ReleaseID, RollbackOptions{}); err == nil || !strings.Contains(err.Error(), "missing config file") {
		t.Fatalf("expected missing config file preflight error, got: %v", err)
	}
	fr.mu.Lock()
	cmdsAfterFail := slices.Clone(fr.cmds)
	fr.mu.Unlock()
	if slices.ContainsFunc(cmdsAfterFail, func(s string) bool { return strings.Contains(s, " stop ") }) {
		t.Fatalf("rollback preflight stopped live units despite missing config file: cmds=%v", cmdsAfterFail)
	}
}

func TestMultiPortDeployCutoverMaintenancePruneAndRollback(t *testing.T) {
	fr := &fakeRunner{secrets: map[string]struct{}{}}
	var healthPorts []string
	var mu sync.Mutex
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		mu.Lock()
		healthPorts = append(healthPorts, req.URL.Host+req.URL.Path)
		mu.Unlock()
		return httpResp(http.StatusOK), nil
	})
	eng, unitDir, traefikDir := newTestEngine(t, fr, rt)

	// v1: two routes (8080 public, 9001 with max_body_size + visibility="both") plus separate healthcheck_port 9000.
	manifestV1 := []byte(`
app = "multi"

[[routes]]
port = 8080
domains = ["app.example.com"]

[[routes]]
port = 9001
domains = ["admin.example.com"]
max_body_size = "10mb"
visibility = "both"

[web]
healthcheck = "/healthz"
healthcheck_port = 9000

[telemetry]
metrics_path = "/metrics"
metrics_port = 9000
`)
	res1, err := eng.Deploy(t.Context(), Request{
		ManifestRaw: manifestV1,
		Image:       "localhost/sublet-multi:v1",
		LocalImage:  true,
	})
	if err != nil {
		t.Fatalf("v1 deploy: %v", err)
	}
	if res1.ActiveSlot != state.SlotBlue || len(res1.ActivePorts) != 3 {
		t.Fatalf("v1 res = %+v, want blue with 3 container ports (8080, 9000, 9001)", res1)
	}
	for _, cp := range []int{8080, 9000, 9001} {
		if res1.ActivePorts[cp] == 0 {
			t.Fatalf("v1 missing active host port for container port %d: %+v", cp, res1.ActivePorts)
		}
	}

	// Verify healthcheck probed the 9000 host port, not 8080.
	wantHealth := fmt.Sprintf("127.0.0.1:%d/healthz", res1.ActivePorts[9000])
	mu.Lock()
	gotHealth := slices.Clone(healthPorts)
	mu.Unlock()
	if !slices.Contains(gotHealth, wantHealth) {
		t.Fatalf("expected healthcheck on %q, got %v", wantHealth, gotHealth)
	}

	// Verify Quadlet publishes all 3 ports and does NOT auto-inject PORT= for multi-port apps.
	unitRaw, err := os.ReadFile(filepath.Join(unitDir, quadlet.WebUnitFile("multi", state.SlotBlue)))
	if err != nil {
		t.Fatal(err)
	}
	for _, cp := range []int{8080, 9000, 9001} {
		wantPub := fmt.Sprintf("PublishPort=127.0.0.1:%d:%d", res1.ActivePorts[cp], cp)
		if !strings.Contains(string(unitRaw), wantPub) {
			t.Fatalf("unit missing %q:\n%s", wantPub, unitRaw)
		}
	}
	if strings.Contains(string(unitRaw), "Environment=PORT=") {
		t.Fatalf("multi-port app must not auto-inject PORT=:\n%s", unitRaw)
	}

	// Verify Traefik renders both indexed routers with per-route middleware and visibility="both".
	routeRaw, err := os.ReadFile(filepath.Join(traefikDir, "multi.yml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"app-multi_0:", "app-multi_1:", "app-multi_0-blue", "app-multi_1-blue", "app-multi_1-body", "- sublet-internal", "options: app-multi"} {
		if !strings.Contains(string(routeRaw), want) {
			t.Fatalf("traefik route missing %q:\n%s", want, routeRaw)
		}
	}

	// SetMaintenance(true) -> both routers switch to -maint; SetMaintenance(false) -> back to -blue.
	if err := eng.SetMaintenance(t.Context(), "multi", true); err != nil {
		t.Fatalf("SetMaintenance(true): %v", err)
	}
	maintRaw, err := os.ReadFile(filepath.Join(traefikDir, "multi.yml"))
	if err != nil || !strings.Contains(string(maintRaw), "app-multi_0-maint") || !strings.Contains(string(maintRaw), "app-multi_1-maint") {
		t.Fatalf("expected both routers in maintenance, err=%v:\n%s", err, maintRaw)
	}
	if err := eng.SetMaintenance(t.Context(), "multi", false); err != nil {
		t.Fatalf("SetMaintenance(false): %v", err)
	}

	// Stop + Start preserves all 3 ports (including unrouted healthcheck/metrics port 9000) and re-publishes both routes.
	if err := eng.Stop(t.Context(), "multi"); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	stoppedMeta, err := eng.Store.LoadMeta("multi")
	if err != nil {
		t.Fatal(err)
	}
	stoppedStatuses := eng.CollectAppStatuses(t.Context(), []*state.Meta{stoppedMeta})
	if len(stoppedStatuses) != 1 || !maps.Equal(stoppedStatuses[0].ActivePorts, res1.ActivePorts) {
		t.Fatalf("stopped status ActivePorts = %+v, want %+v", stoppedStatuses[0].ActivePorts, res1.ActivePorts)
	}
	if err := eng.Start(t.Context(), "multi"); err != nil {
		t.Fatalf("Start: %v", err)
	}

	// v2: remove route on 9001 -> blue/green cutover to green prunes 9001 from Meta.Ports after old slot stops.
	manifestV2 := []byte(`
app = "multi"

[[routes]]
port = 8080
domains = ["app.example.com"]

[web]
healthcheck = "/healthz"
healthcheck_port = 9000
`)
	res2, err := eng.Deploy(t.Context(), Request{
		ManifestRaw: manifestV2,
		Image:       "localhost/sublet-multi:v2",
		LocalImage:  true,
	})
	if err != nil {
		t.Fatalf("v2 deploy: %v", err)
	}
	if res2.ActiveSlot != state.SlotGreen || len(res2.ActivePorts) != 2 {
		t.Fatalf("v2 res = %+v, want green with 2 ports (8080, 9000)", res2)
	}
	metaV2, err := eng.Store.LoadMeta("multi")
	if err != nil {
		t.Fatal(err)
	}
	if _, stillHas9001 := metaV2.Ports["9001"]; stillHas9001 {
		t.Fatalf("expected port 9001 pruned from meta.Ports after old slot stopped, got %+v", metaV2.Ports)
	}
	if len(metaV2.Ports) != 2 {
		t.Fatalf("expected 2 port pairs in meta.Ports after pruning, got %+v", metaV2.Ports)
	}

	// Rollback to v1 re-allocates port 9001 cleanly and restores both Traefik routers.
	rbRes, err := eng.Rollback(t.Context(), "multi", res1.ReleaseID, RollbackOptions{})
	if err != nil {
		t.Fatalf("rollback to v1: %v", err)
	}
	if rbRes.ActiveSlot != state.SlotBlue || len(rbRes.ActivePorts) != 3 || rbRes.ActivePorts[9001] == 0 {
		t.Fatalf("rollback res = %+v, want blue with re-allocated 9001", rbRes)
	}
	routeAfterRB, err := os.ReadFile(filepath.Join(traefikDir, "multi.yml"))
	if err != nil || !strings.Contains(string(routeAfterRB), "app-multi_1-blue") {
		t.Fatalf("expected second router restored on rollback, err=%v:\n%s", err, routeAfterRB)
	}
}

func TestBlueGreenSkipsRechownWhenOnDiskRootMatches(t *testing.T) {
	fr := &fakeRunner{secrets: map[string]struct{}{}}
	eng, _, _ := newTestEngine(t, fr, roundTripFunc(func(*http.Request) (*http.Response, error) {
		return httpResp(http.StatusOK), nil
	}))
	// Configure subuid/subgid starts = 1000000 (app 1 offset = 1 -> container 999:0 = host 1000999:1000000).
	eng.Store.SubIDProvider = func() (int, int, bool) { return 1000000, 1000000, true }

	v1Raw := []byte("app = \"volbg\"\n[deploy]\nstrategy = \"blue-green\"\n[[routes]]\nport = 3000\ndomains = [\"volbg.example.com\"]\n[web]\nhealthcheck = \"/healthz\"\nvolumes = [\"data:/data\"]\n")
	if _, err := eng.Deploy(t.Context(), Request{ManifestRaw: v1Raw, Image: "localhost/sublet-volbg:v1", LocalImage: true, ImageUID: 0, ImageGID: 0, ImageUserKnown: true}); err != nil {
		t.Fatalf("v1 deploy: %v", err)
	}

	// Count chown calls during v2.
	var chownCount atomic.Int32
	origRunner := eng.Runner
	eng.Runner = runnerFunc(func(ctx context.Context, cmd backend.Cmd) (backend.Result, error) {
		if cmd.Name == "podman" && slices.Contains(cmd.Args, "chown") {
			chownCount.Add(1)
		}
		return origRunner.Run(ctx, cmd)
	})

	// When on-disk root does NOT match 999:0 -> blue-green MUST still refuse.
	eng.StatOwner = func(string) (uint32, uint32, bool) { return 1000000, 1000000, true }
	v2Raw := []byte("app = \"volbg\"\n[deploy]\nstrategy = \"blue-green\"\n[[routes]]\nport = 3000\ndomains = [\"volbg.example.com\"]\n[web]\nhealthcheck = \"/healthz\"\nvolumes = [\"data:/data:uid=999,gid=0\"]\n")
	if _, err := eng.Deploy(t.Context(), Request{ManifestRaw: v2Raw, Image: "localhost/sublet-volbg:v2", LocalImage: true, ImageUID: 0, ImageGID: 0, ImageUserKnown: true}); err == nil || !strings.Contains(err.Error(), "cannot run during blue-green") {
		t.Fatalf("expected blue-green refusal when on-disk root differs, got: %v", err)
	}
	if chownCount.Load() != 0 {
		t.Fatalf("expected 0 chown calls on refused deploy, got %d", chownCount.Load())
	}

	// When on-disk root ALREADY matches 999:0 (host 1000999:1000000) -> blue-green succeeds with warning and 0 chowns!
	eng.StatOwner = func(string) (uint32, uint32, bool) { return 1000999, 1000000, true }
	res, err := eng.Deploy(t.Context(), Request{ManifestRaw: v2Raw, Image: "localhost/sublet-volbg:v2", LocalImage: true, ImageUID: 0, ImageGID: 0, ImageUserKnown: true})
	if err != nil {
		t.Fatalf("expected blue-green to succeed when on-disk root already matches, got: %v", err)
	}
	if chownCount.Load() != 0 {
		t.Fatalf("expected 0 chown calls when on-disk root already matched, got %d", chownCount.Load())
	}
	if !slices.ContainsFunc(res.Warnings, func(w string) bool { return strings.Contains(w, "skipped recursive re-chown") }) {
		t.Fatalf("expected skip-rechown warning, got warnings=%v", res.Warnings)
	}
	meta, err := eng.Store.LoadMeta("volbg")
	if err != nil || meta.VolumeOwners["data"] != "999:0" {
		t.Fatalf("meta.VolumeOwners[data] = %q (err=%v), want 999:0", meta.VolumeOwners["data"], err)
	}
}

func TestImplicitStrategyFlipGuardAndRollback(t *testing.T) {
	fr := &fakeRunner{secrets: map[string]struct{}{}}
	eng, _, _ := newTestEngine(t, fr, roundTripFunc(func(*http.Request) (*http.Response, error) {
		return httpResp(http.StatusOK), nil
	}))

	// 1. First deploy with web volumes and omitted strategy resolves to recreate automatically.
	volImplicit := []byte("app = \"flip\"\n[[routes]]\nport = 3000\ndomains = [\"flip.example.com\"]\n[web]\nhealthcheck = \"/healthz\"\nvolumes = [\"data:/data\"]\n")
	res1, err := eng.Deploy(t.Context(), Request{ManifestRaw: volImplicit, Image: "localhost/sublet-flip:v1", LocalImage: true})
	if err != nil {
		t.Fatalf("v1 deploy with implicit recreate: %v", err)
	}
	if res1.Strategy != manifest.StrategyRecreate {
		t.Fatalf("v1 strategy = %q, want %q", res1.Strategy, manifest.StrategyRecreate)
	}

	// 2. Removing web volumes (omitted strategy) cleanly transitions to blue-green.
	statelessImplicit := []byte("app = \"flip\"\n[[routes]]\nport = 3000\ndomains = [\"flip.example.com\"]\n[web]\nhealthcheck = \"/healthz\"\n")
	res2, err := eng.Deploy(t.Context(), Request{ManifestRaw: statelessImplicit, Image: "localhost/sublet-flip:v2", LocalImage: true})
	if err != nil {
		t.Fatalf("v2 deploy removing volume -> implicit blue-green: %v", err)
	}
	if res2.Strategy != manifest.StrategyBlueGreen {
		t.Fatalf("v2 strategy = %q, want %q", res2.Strategy, manifest.StrategyBlueGreen)
	}

	// 3. Forward deploy re-adding web volumes without explicit strategy MUST fail fast pre-cutover.
	rejRes, err := eng.Deploy(t.Context(), Request{ManifestRaw: volImplicit, Image: "localhost/sublet-flip:v3", LocalImage: true})
	if err == nil || !strings.Contains(err.Error(), `was last deployed with strategy="blue-green"`) {
		t.Fatalf("expected implicit blue-green->recreate rejection, got err=%v", err)
	}
	if rejRes == nil || rejRes.MetaEffect != MetaEffectRejected {
		t.Fatalf("expected MetaEffectRejected, got %+v", rejRes)
	}

	// 4. Rollback from blue-green v2 back to implicit-recreate v1 MUST succeed (never blocked by forward-deploy guard).
	rbRes, err := eng.Rollback(t.Context(), "flip", res1.ReleaseID, RollbackOptions{})
	if err != nil {
		t.Fatalf("rollback to prior implicit-recreate release failed: %v", err)
	}
	if rbRes.Strategy != manifest.StrategyRecreate {
		t.Fatalf("rollback strategy = %q, want %q", rbRes.Strategy, manifest.StrategyRecreate)
	}

	// 5. Transition back to stateless blue-green, then explicitly opt into recreate with volumes.
	if _, err := eng.Deploy(t.Context(), Request{ManifestRaw: statelessImplicit, Image: "localhost/sublet-flip:v4", LocalImage: true}); err != nil {
		t.Fatalf("v4 stateless deploy: %v", err)
	}
	volExplicit := []byte("app = \"flip\"\n[deploy]\nstrategy = \"recreate\"\n[[routes]]\nport = 3000\ndomains = [\"flip.example.com\"]\n[web]\nhealthcheck = \"/healthz\"\nvolumes = [\"data:/data\"]\n")
	res5, err := eng.Deploy(t.Context(), Request{ManifestRaw: volExplicit, Image: "localhost/sublet-flip:v5", LocalImage: true})
	if err != nil {
		t.Fatalf("v5 explicit recreate deploy: %v", err)
	}
	if res5.Strategy != manifest.StrategyRecreate {
		t.Fatalf("v5 strategy = %q, want %q", res5.Strategy, manifest.StrategyRecreate)
	}
}

func TestActivePortsDerivedFromActiveRelease(t *testing.T) {
	t.Run("rejected_candidate_port_omitted_from_status", func(t *testing.T) {
		fr := &fakeRunner{secrets: map[string]struct{}{}}
		var failHealth atomic.Bool
		rt := roundTripFunc(func(*http.Request) (*http.Response, error) {
			if failHealth.Load() {
				return httpResp(http.StatusServiceUnavailable), nil
			}
			return httpResp(http.StatusOK), nil
		})
		eng, _, _ := newTestEngine(t, fr, rt)

		manifestV1 := []byte("app = \"portview\"\n[deploy]\ndeploy_timeout = \"50ms\"\n[[routes]]\nport = 8080\ndomains = [\"portview.example.com\"]\n[web]\nhealthcheck = \"/healthz\"\n")
		res1, err := eng.Deploy(t.Context(), Request{
			ManifestRaw: manifestV1,
			Image:       "localhost/sublet-portview:v1",
			LocalImage:  true,
		})
		if err != nil {
			t.Fatalf("v1 deploy: %v", err)
		}

		// Rejected blue-green v2 introduces healthcheck_port = 9999.
		failHealth.Store(true)
		manifestV2 := []byte("app = \"portview\"\n[deploy]\ndeploy_timeout = \"50ms\"\n[[routes]]\nport = 8080\ndomains = [\"portview.example.com\"]\n[web]\nhealthcheck = \"/healthz\"\nhealthcheck_port = 9999\n")
		res2, err := eng.Deploy(t.Context(), Request{
			ManifestRaw: manifestV2,
			Image:       "localhost/sublet-portview:v2",
			LocalImage:  true,
		})
		if err == nil {
			t.Fatal("expected v2 deploy to fail healthcheck")
		}
		if res2.MetaEffect != MetaEffectRejected {
			t.Fatalf("v2 MetaEffect = %q, want %q", res2.MetaEffect, MetaEffectRejected)
		}

		meta, err := eng.Store.LoadMeta("portview")
		if err != nil {
			t.Fatal(err)
		}
		if meta.ActiveReleaseID != res1.ReleaseID {
			t.Fatalf("ActiveReleaseID = %q, want %q", meta.ActiveReleaseID, res1.ReleaseID)
		}
		statuses := eng.CollectAppStatuses(t.Context(), []*state.Meta{meta})
		if len(statuses) != 1 {
			t.Fatalf("expected 1 status, got %d", len(statuses))
		}
		if !maps.Equal(statuses[0].ActivePorts, res1.ActivePorts) {
			t.Fatalf("status ActivePorts = %+v, want v1 %+v (9999 must be omitted)", statuses[0].ActivePorts, res1.ActivePorts)
		}
	})

	t.Run("no_active_release_corrupt_manifest_and_missing_allocation", func(t *testing.T) {
		fr := &fakeRunner{secrets: map[string]struct{}{}}
		rt := roundTripFunc(func(*http.Request) (*http.Response, error) {
			return httpResp(http.StatusServiceUnavailable), nil
		})
		eng, _, _ := newTestEngine(t, fr, rt)

		// Failed first-ever deploy -> ActiveReleaseID == "", ActivePorts must be empty.
		manifestFirst := []byte("app = \"firstfail\"\n[deploy]\ndeploy_timeout = \"50ms\"\n[[routes]]\nport = 8080\ndomains = [\"firstfail.example.com\"]\n[web]\nhealthcheck = \"/healthz\"\n")
		if _, err := eng.Deploy(t.Context(), Request{
			ManifestRaw: manifestFirst,
			Image:       "localhost/sublet-firstfail:v1",
			LocalImage:  true,
		}); err == nil {
			t.Fatal("expected first deploy to fail")
		}
		metaFirst, err := eng.Store.LoadMeta("firstfail")
		if err != nil {
			t.Fatal(err)
		}
		if metaFirst.ActiveReleaseID != "" {
			t.Fatalf("expected empty ActiveReleaseID, got %q", metaFirst.ActiveReleaseID)
		}
		stFirst := eng.CollectAppStatuses(t.Context(), []*state.Meta{metaFirst})
		if len(stFirst[0].ActivePorts) != 0 {
			t.Fatalf("failed first deploy ActivePorts = %+v, want empty", stFirst[0].ActivePorts)
		}

		// Corrupt active manifest -> ActivePorts empty and PendingSecretsUnknown true.
		engOK, _, _ := newTestEngine(t, &fakeRunner{secrets: map[string]struct{}{}}, roundTripFunc(func(*http.Request) (*http.Response, error) {
			return httpResp(http.StatusOK), nil
		}))
		manifestGood := []byte("app = \"edgeapp\"\n[[routes]]\nport = 8080\ndomains = [\"edgeapp.example.com\"]\n[web]\nhealthcheck = \"/healthz\"\nhealthcheck_port = 9000\n")
		res, err := engOK.Deploy(t.Context(), Request{
			ManifestRaw: manifestGood,
			Image:       "localhost/sublet-edgeapp:v1",
			LocalImage:  true,
		})
		if err != nil {
			t.Fatalf("deploy edgeapp: %v", err)
		}
		metaEdge, err := engOK.Store.LoadMeta("edgeapp")
		if err != nil {
			t.Fatal(err)
		}

		// Missing required allocation -> ActivePorts must be omitted rather than inventing mappings.
		metaMissing := metaEdge.Clone()
		delete(metaMissing.Ports, "9000")
		stMissing := engOK.CollectAppStatuses(t.Context(), []*state.Meta{metaMissing})
		if len(stMissing[0].ActivePorts) != 0 {
			t.Fatalf("missing allocation ActivePorts = %+v, want empty", stMissing[0].ActivePorts)
		}

		// Corrupt the active release manifest on disk -> ActivePorts empty and PendingSecretsUnknown true.
		relManifestPath := filepath.Join(engOK.Store.BaseDir(), "apps", "edgeapp", "releases", res.ReleaseID, "sublet.toml")
		if err := os.WriteFile(relManifestPath, []byte("not valid toml [[["), 0o600); err != nil {
			t.Fatal(err)
		}
		stCorrupt := engOK.CollectAppStatuses(t.Context(), []*state.Meta{metaEdge})
		if len(stCorrupt[0].ActivePorts) != 0 {
			t.Fatalf("corrupt manifest ActivePorts = %+v, want empty", stCorrupt[0].ActivePorts)
		}
		if !stCorrupt[0].PendingSecretsUnknown {
			t.Fatal("expected PendingSecretsUnknown=true for corrupt active manifest")
		}
	})
}

func firstActivePort(ports map[int]int) int {
	for _, cp := range slices.Sorted(maps.Keys(ports)) {
		return ports[cp]
	}
	return 0
}

func firstPortPair(meta *state.Meta) state.PortPair {
	if meta == nil {
		return state.PortPair{}
	}
	for _, k := range slices.Sorted(maps.Keys(meta.Ports)) {
		return meta.Ports[k]
	}
	return state.PortPair{}
}
