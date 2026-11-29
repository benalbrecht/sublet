package deploy

import (
	"context"
	"io"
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
	"github.com/benalbrecht/sublet/internal/secrets"
	"github.com/benalbrecht/sublet/internal/state"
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
	cmds    []string
	secrets map[string]struct{}
}

func (f *fakeRunner) Run(_ context.Context, cmd backend.Cmd) (backend.Result, error) {
	f.cmds = append(f.cmds, DescribeCmd(cmd))
	if cmd.Name == "podman" && len(cmd.Args) >= 2 && cmd.Args[0] == "secret" {
		switch cmd.Args[1] {
		case "ls":
			var out []string
			for k := range f.secrets {
				out = append(out, k)
			}
			slices.Sort(out)
			return backend.Result{Stdout: strings.Join(out, "\n") + "\n"}, nil
		case "rm":
			delete(f.secrets, cmd.Args[2])
		}
	}
	return backend.Result{}, nil
}

func newTestEngine(t *testing.T, fr *fakeRunner, rt roundTripFunc) (*Engine, string, string) {
	t.Helper()
	baseDir := t.TempDir()
	homeDir := t.TempDir()
	traefikDir := filepath.Join(baseDir, "traefik", "apps.d")

	store, err := state.Open(baseDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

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

	// Pre-register active v1 secret before initial deploy.
	meta0, _, err := eng.Store.EnsureApp("myapp", eng.Backend.UIDOffsetForApp)
	if err != nil {
		t.Fatal(err)
	}
	meta0.ActiveSecrets["API_KEY"] = "myapp_API_KEY_old11111"
	if err := eng.Store.SaveMeta(meta0); err != nil {
		t.Fatal(err)
	}

	rawManifest := []byte(`
app = "myapp"
domains = ["myapp.app.example.com"]
[deploy]
strategy = "blue-green"
deploy_timeout = "2s"
[web]
port = 3000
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
	if res1.ActiveSlot != state.SlotBlue || res1.ActivePort != 18002 {
		t.Fatalf("first deploy = %+v, want slot=blue port=18002", res1)
	}

	// Simulate rotating secret to v2 before second deploy.
	fr.secrets["myapp_API_KEY_new22222"] = struct{}{}
	meta, err := eng.Store.LoadMeta("myapp")
	if err != nil {
		t.Fatal(err)
	}
	meta.ActiveSecrets["API_KEY"] = "myapp_API_KEY_new22222"
	if err := eng.Store.SaveMeta(meta); err != nil {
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
	if res2.ActiveSlot != state.SlotGreen || res2.ActivePort != 18003 {
		t.Fatalf("second deploy = %+v, want slot=green port=18003", res2)
	}

	// Reboot safety: only web-green unit remains on disk.
	if _, err := os.Stat(filepath.Join(unitDir, quadlet.WebUnitFile("myapp", state.SlotBlue))); !os.IsNotExist(err) {
		t.Fatal("old blue slot Quadlet should have been removed after drain")
	}
	if _, err := os.Stat(filepath.Join(unitDir, quadlet.WebUnitFile("myapp", state.SlotGreen))); err != nil {
		t.Fatal("active green slot Quadlet missing")
	}

	// Traefik points at green port and slot-scoped service name.
	routeRaw, err := os.ReadFile(filepath.Join(traefikDir, "myapp.yml"))
	if err != nil || !strings.Contains(string(routeRaw), "18003") || !strings.Contains(string(routeRaw), "app-myapp-green") {
		t.Fatalf("expected traefik route to point at green port 18003 / app-myapp-green, got:\n%s", routeRaw)
	}

	// Telemetry wide events recorded both deploys and pre-created 0640 k8s-file logs.
	events, err := eng.Telemetry.ReadDeploys("myapp", 10)
	if err != nil || len(events) != 2 {
		t.Fatalf("ReadDeploys = (%+v, %v), want 2 events", events, err)
	}
	if events[0].SlotFrom != state.SlotBlue || events[0].SlotTo != state.SlotGreen || events[0].SecretsPruned != 1 || events[0].HealthcheckAttempts != 2 {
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

func TestBlueGreenHealthcheckFailureLeavesActiveSlotUntouched(t *testing.T) {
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
domains = ["safe.example.com"]
[deploy]
strategy = "blue-green"
deploy_timeout = "50ms"
[web]
port = 3000
healthcheck = "/health"
`)

	if _, err := eng.Deploy(t.Context(), Request{ManifestRaw: rawManifest, Image: "localhost/sublet-safe:v1", LocalImage: true}); err != nil {
		t.Fatalf("initial deploy failed: %v", err)
	}

	// Break healthcheck for candidate green slot.
	healthy.Store(false)
	if _, err := eng.Deploy(t.Context(), Request{ManifestRaw: rawManifest, Image: "localhost/sublet-safe:v2", LocalImage: true}); err == nil {
		t.Fatal("expected deploy error on failing healthcheck")
	}

	// Active slot must still be blue, green unit cleaned up, Traefik still on PortA (18002).
	meta, _ := eng.Store.LoadMeta("safe")
	if meta.ActiveSlot != state.SlotBlue || meta.ActiveImage != "localhost/sublet-safe:v1" {
		t.Fatalf("active slot mutated on failed deploy: %+v", meta)
	}
	if _, err := os.Stat(filepath.Join(unitDir, quadlet.WebUnitFile("safe", state.SlotGreen))); !os.IsNotExist(err) {
		t.Fatal("failed green slot unit should be removed")
	}
	routeRaw, _ := os.ReadFile(filepath.Join(traefikDir, "safe.yml"))
	if !strings.Contains(string(routeRaw), "18002") {
		t.Fatalf("traefik route changed during failed deploy:\n%s", routeRaw)
	}
}

func TestRecreateStrategyAttachesRetryMiddleware(t *testing.T) {
	rt := roundTripFunc(func(_ *http.Request) (*http.Response, error) {
		return httpResp(http.StatusOK), nil
	})

	fr := &fakeRunner{secrets: map[string]struct{}{}}
	eng, _, traefikDir := newTestEngine(t, fr, rt)

	rawManifest := []byte(`
app = "sqliteapp"
domains = ["sqlite.example.com"]
[web]
port = 8080
strategy = "recreate"
healthcheck = "/health"
`)
	res, err := eng.Deploy(t.Context(), Request{ManifestRaw: rawManifest, Image: "localhost/sublet-sqliteapp:v1", LocalImage: true})
	if err != nil {
		t.Fatalf("recreate deploy failed: %v", err)
	}
	if res.Strategy != manifest.StrategyRecreate {
		t.Fatalf("expected recreate strategy, got %q", res.Strategy)
	}
	routeRaw, _ := os.ReadFile(filepath.Join(traefikDir, "sqliteapp.yml"))
	if !strings.Contains(string(routeRaw), "initialInterval: 200ms") {
		t.Fatalf("expected retry middleware in recreate route:\n%s", routeRaw)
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

	meta0, _, err := eng.Store.EnsureApp("rmapp", eng.Backend.UIDOffsetForApp)
	if err != nil {
		t.Fatal(err)
	}
	meta0.ActiveSecrets["API_KEY"] = "rmapp_API_KEY_11112222"
	if err := eng.Store.SaveMeta(meta0); err != nil {
		t.Fatal(err)
	}

	rawManifest := []byte(`
app = "rmapp"
domains = ["rmapp.example.com"]
[web]
port = 3000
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
	if _, err := os.Stat(filepath.Join(traefikDir, "rmapp.yml")); !os.IsNotExist(err) {
		t.Fatal("traefik route should be removed")
	}
	if _, err := os.Stat(filepath.Join(unitDir, quadlet.WebUnitFile("rmapp", state.SlotBlue))); !os.IsNotExist(err) {
		t.Fatal("web unit should be removed")
	}
	if len(fr.secrets) != 0 {
		t.Fatalf("expected all app secrets pruned, got %v", fr.secrets)
	}
	if _, err := os.Stat(filepath.Join(eng.Store.BaseDir(), "apps", "rmapp", "volumes", "data")); err != nil {
		t.Fatal("volume dir should be preserved when purgeData=false")
	}

	// Remove with --purge-data deletes /srv/sublet/apps/<app> entirely.
	if err := eng.Remove(t.Context(), "rmapp", true); err != nil {
		t.Fatalf("Remove(purge=true) failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(eng.Store.BaseDir(), "apps", "rmapp")); !os.IsNotExist(err) {
		t.Fatal("expected app directory purged when purgeData=true")
	}
}

func TestRollbackMaintenanceAndStopStart(t *testing.T) {
	rt := roundTripFunc(func(_ *http.Request) (*http.Response, error) {
		return httpResp(http.StatusOK), nil
	})
	fr := &fakeRunner{secrets: map[string]struct{}{}}
	eng, _, traefikDir := newTestEngine(t, fr, rt)

	mV1 := []byte("app = \"life\"\ndomains = [\"life.example.com\"]\n[env]\nV = \"1\"\n[web]\nport = 3000\nhealthcheck = \"/healthz\"\n")
	mV2 := []byte("app = \"life\"\ndomains = [\"life.example.com\"]\n[env]\nV = \"2\"\n[web]\nport = 3000\nhealthcheck = \"/healthz\"\n")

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

	// Rollback restores v1 onto blue slot and emits sublet.rollback event.
	rb, err := eng.Rollback(t.Context(), "life", "")
	if err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	if rb.ActiveSlot != state.SlotBlue || rb.Event.Event != telemetry.EventRollback || rb.Event.Image != "localhost/sublet-life:v1" {
		t.Fatalf("unexpected rollback result: %+v", rb)
	}

	// Stop removes route; Start restores route.
	if err := eng.Stop(t.Context(), "life"); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if _, err := os.Stat(filepath.Join(traefikDir, "life.yml")); !os.IsNotExist(err) {
		t.Fatal("expected traefik route removed on Stop")
	}
	if err := eng.Start(t.Context(), "life"); err != nil {
		t.Fatalf("Start: %v", err)
	}
	var readErr error
	rawRoute, readErr = os.ReadFile(filepath.Join(traefikDir, "life.yml"))
	if readErr != nil || !strings.Contains(string(rawRoute), "127.0.0.1:18002") {
		t.Fatalf("expected route restored on Start (port 18002), err=%v:\n%s", readErr, rawRoute)
	}
}
