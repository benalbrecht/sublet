package deploy

import (
	"context"
	"encoding/json/v2"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/quadlet"
	"github.com/benalbrecht/sublet/internal/state"
	"github.com/benalbrecht/sublet/internal/traefik"
)

func TestReconcileBootInterruptedBlueGreenAndWorkerRestore(t *testing.T) {
	fr := &fakeRunner{}
	eng, _, _ := newTestEngine(t, fr, func(*http.Request) (*http.Response, error) {
		return httpResp(http.StatusOK), nil
	})
	eng.Store.RouteDomains = eng.Traefik.ReadDomains
	unitDir := eng.Backend.Systemd().UnitDir

	v1Manifest := []byte(`
app = "demo"
[[routes]]
port = 3000
domains = ["demo.example.com"]
[web]
healthcheck = "/healthz"
[workers.jobs]
command = "work --v1"
`)
	v2Manifest := []byte(`
app = "demo"
[[routes]]
port = 3000
domains = ["demo.example.com"]
[web]
healthcheck = "/healthz"
[workers.jobs]
command = "work --v2"
`)

	res1, err := eng.Deploy(t.Context(), Request{
		ManifestRaw: v1Manifest,
		Image:       "localhost/sublet-demo:v1",
		LocalImage:  true,
	})
	if err != nil {
		t.Fatalf("v1 deploy: %v", err)
	}
	v1WebBytes, err := quadlet.ReadTargetUnit(eng.Backend.Systemd(), quadlet.WebUnitFile("demo", res1.ActiveSlot))
	if err != nil {
		t.Fatal(err)
	}
	v1WorkerBytes, err := quadlet.ReadTargetUnit(eng.Backend.Systemd(), quadlet.WorkerUnitFile("demo", "jobs"))
	if err != nil {
		t.Fatal(err)
	}

	res2, err := eng.Deploy(t.Context(), Request{
		ManifestRaw: v2Manifest,
		Image:       "localhost/sublet-demo:v2",
		LocalImage:  true,
	})
	if err != nil {
		t.Fatalf("v2 deploy: %v", err)
	}
	if res2.ActiveSlot != state.SlotGreen {
		t.Fatalf("expected v2 on green slot, got %s", res2.ActiveSlot)
	}

	// Simulate power loss right after SaveMeta:
	// - old web-blue still on disk WITH [Install]
	// - new web-green on disk WITHOUT [Install]
	// - worker-jobs still on v1 unit content
	if err := quadlet.WriteTargetUnits(eng.Backend.Systemd(), "demo", map[string]string{
		quadlet.WebUnitFile("demo", state.SlotBlue): string(v1WebBytes),
		quadlet.WorkerUnitFile("demo", "jobs"):      string(v1WorkerBytes),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := quadlet.DisableUnitAutostart(unitDir, quadlet.WebUnitFile("demo", state.SlotGreen)); err != nil {
		t.Fatal(err)
	}

	fr.cmds = nil
	if err := eng.ReconcilePrestart(t.Context(), "demo"); err != nil {
		t.Fatalf("ReconcilePrestart: %v", err)
	}

	// Active web-green must be restored with [Install] and v2 image.
	gotGreen, err := quadlet.ReadTargetUnit(eng.Backend.Systemd(), quadlet.WebUnitFile("demo", state.SlotGreen))
	if err != nil {
		t.Fatalf("read web-green after prestart: %v", err)
	}
	if !strings.Contains(string(gotGreen), "Image=localhost/sublet-demo:v2") || !strings.Contains(string(gotGreen), "[Install]") {
		t.Fatalf("web-green not restored to v2 + [Install]:\n%s", gotGreen)
	}
	// Worker must be restored to v2 (not stale v1).
	gotWorker, err := quadlet.ReadTargetUnit(eng.Backend.Systemd(), quadlet.WorkerUnitFile("demo", "jobs"))
	if err != nil {
		t.Fatalf("read worker after prestart: %v", err)
	}
	if !strings.Contains(string(gotWorker), "Image=localhost/sublet-demo:v2") || !strings.Contains(string(gotWorker), "--v2") {
		t.Fatalf("worker not restored to v2:\n%s", gotWorker)
	}
	// Obsolete web-blue must be removed from disk and canceled with stop --no-block.
	if _, err := quadlet.ReadTargetUnit(eng.Backend.Systemd(), quadlet.WebUnitFile("demo", state.SlotBlue)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected obsolete web-blue removed, got err=%v", err)
	}
	sawCancelBlue := false
	for _, c := range fr.cmds {
		if strings.Contains(c, "stop --no-block app_demo_web-blue.service") {
			sawCancelBlue = true
		}
	}
	if !sawCancelBlue {
		t.Fatalf("expected stop --no-block for obsolete web-blue.service, cmds=%v", fr.cmds)
	}

	// Simulate host reboot (no containers running) before running ReconcileConverge.
	fr.DropAllContainers()

	// Converge must start (not restart) stopped web-green and worker-jobs and confirm route.
	fr.cmds = nil
	if err := eng.ReconcileConverge(t.Context()); err != nil {
		t.Fatalf("ReconcileConverge: %v", err)
	}
	sawStartGreen, sawStartWorker := false, false
	for _, c := range fr.cmds {
		if strings.Contains(c, "start app_demo_web-green.service") && !strings.Contains(c, "restart app_demo_web-green.service") {
			sawStartGreen = true
		}
		if strings.Contains(c, "start app_demo_worker-jobs.service") && !strings.Contains(c, "restart app_demo_worker-jobs.service") {
			sawStartWorker = true
		}
	}
	if !sawStartGreen || !sawStartWorker {
		t.Fatalf("expected converge to start web-green and worker-jobs without redundant restart, cmds=%v", fr.cmds)
	}
}

func TestReconcilePrestartRestoresPreSaveMetaRouteDrift(t *testing.T) {
	fr := &fakeRunner{}
	eng, _, _ := newTestEngine(t, fr, func(*http.Request) (*http.Response, error) {
		return httpResp(http.StatusOK), nil
	})
	eng.Store.RouteDomains = eng.Traefik.ReadDomains

	v1Manifest := []byte("app = \"demo\"\n[[routes]]\nport = 3000\ndomains = [\"demo.example.com\"]\n[web]\nhealthcheck = \"/healthz\"\n")
	res1, err := eng.Deploy(t.Context(), Request{
		ManifestRaw: v1Manifest,
		Image:       "localhost/sublet-demo:v1",
		LocalImage:  true,
	})
	if err != nil {
		t.Fatalf("v1 deploy: %v", err)
	}

	// Simulate crash after publishRoute (green) and before SaveMeta (meta still points to blue).
	if err := eng.Traefik.WriteApp(traefik.RouteConfig{
		App:    "demo",
		Slot:   state.SlotGreen,
		Routes: []traefik.Route{{Domains: []string{"demo.example.com"}, UpstreamPort: firstActivePort(res1.ActivePorts) + 1}},
		TLS:    true,
	}); err != nil {
		t.Fatal(err)
	}

	if err := eng.ReconcilePrestart(t.Context(), "demo"); err != nil {
		t.Fatalf("ReconcilePrestart: %v", err)
	}
	raw, err := eng.Traefik.ReadRaw("demo")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "app-demo_0-blue") {
		t.Fatalf("expected Traefik route restored to committed blue slot:\n%s", raw)
	}
}

func TestReconcileRestoresInterruptedRecreateWithoutRunningReleaseHook(t *testing.T) {
	fr := &fakeRunner{}
	eng, _, _ := newTestEngine(t, fr, func(*http.Request) (*http.Response, error) {
		return httpResp(http.StatusOK), nil
	})
	eng.Store.RouteDomains = eng.Traefik.ReadDomains

	v1Manifest := []byte(`
app = "demo"
[deploy]
strategy = "recreate"
release = "echo should-never-run-during-reconcile"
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
		t.Fatalf("v1 deploy: %v", err)
	}

	// Simulate crash in verifyRecreateCandidate after overwriting web-blue with candidate v2
	// and OmitWebAutostart=true, BEFORE SaveMeta.
	corruptCandidate := "[Unit]\nDescription=cand\n[Container]\nImage=localhost/sublet-demo:v2\n"
	if err := quadlet.WriteTargetUnits(eng.Backend.Systemd(), "demo", map[string]string{
		quadlet.WebUnitFile("demo", state.SlotBlue): corruptCandidate,
	}); err != nil {
		t.Fatal(err)
	}

	fr.cmds = nil
	if err := eng.ReconcilePrestart(t.Context(), "demo"); err != nil {
		t.Fatalf("ReconcilePrestart: %v", err)
	}
	if err := eng.ReconcileConverge(t.Context()); err != nil {
		t.Fatalf("ReconcileConverge: %v", err)
	}

	gotWeb, err := quadlet.ReadTargetUnit(eng.Backend.Systemd(), quadlet.WebUnitFile("demo", state.SlotBlue))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(gotWeb), "Image=localhost/sublet-demo:v1") || !strings.Contains(string(gotWeb), "[Install]") {
		t.Fatalf("expected committed v1 web unit with [Install] restored:\n%s", gotWeb)
	}
	for _, c := range fr.cmds {
		if strings.Contains(c, "should-never-run-during-reconcile") {
			t.Fatalf("reconcile must never run deploy.release hook, saw cmd: %s", c)
		}
	}
}

func TestReconcilePreservesDeployedSecrets(t *testing.T) {
	fr := &fakeRunner{
		secrets: map[string]struct{}{
			"demo_API_KEY_1111111111111111": {},
			"demo_API_KEY_2222222222222222": {},
		},
	}
	eng, _, _ := newTestEngine(t, fr, func(*http.Request) (*http.Response, error) {
		return httpResp(http.StatusOK), nil
	})
	eng.Store.RouteDomains = eng.Traefik.ReadDomains

	// Seed secret v1 before deploy.
	if err := eng.Store.WithEnsuredApp("demo", eng.Backend.UIDOffsetForApp, func(tx *state.AppTx) error {
		tx.Meta().ActiveSecrets["API_KEY"] = "demo_API_KEY_1111111111111111"
		return tx.SaveMeta(tx.Meta())
	}); err != nil {
		t.Fatal(err)
	}

	manifestRaw := []byte("app = \"demo\"\n[env]\nAPI_KEY = \"${secret:API_KEY}\"\n[[routes]]\nport = 3000\ndomains = [\"demo.example.com\"]\n[web]\nhealthcheck = \"/healthz\"\n[workers.jobs]\ncommand = \"work\"\n")
	res, err := eng.Deploy(t.Context(), Request{
		ManifestRaw: manifestRaw,
		Image:       "localhost/sublet-demo:v1",
		LocalImage:  true,
	})
	if err != nil {
		t.Fatalf("deploy: %v", err)
	}

	// Stage secret v2 in meta.ActiveSecrets WITHOUT deploying.
	if err := eng.Store.WithExistingApp("demo", func(tx *state.AppTx) error {
		tx.Meta().ActiveSecrets["API_KEY"] = "demo_API_KEY_2222222222222222"
		return tx.SaveMeta(tx.Meta())
	}); err != nil {
		t.Fatal(err)
	}

	if err := eng.ReconcilePrestart(t.Context(), "demo"); err != nil {
		t.Fatalf("ReconcilePrestart: %v", err)
	}
	for _, f := range []string{quadlet.WebUnitFile("demo", res.ActiveSlot), quadlet.WorkerUnitFile("demo", "jobs")} {
		raw, err := quadlet.ReadTargetUnit(eng.Backend.Systemd(), f)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(raw), "Secret=demo_API_KEY_1111111111111111,type=env,target=API_KEY") {
			t.Fatalf("%s did not preserve deployed secret v1:\n%s", f, raw)
		}
		if strings.Contains(string(raw), "2222222222222222") {
			t.Fatalf("%s must not apply staged-but-undeployed secret v2:\n%s", f, raw)
		}
	}
}

func TestReconcileConvergeIdempotentAfterStartFailure(t *testing.T) {
	fr := &fakeRunner{}
	eng, _, _ := newTestEngine(t, fr, func(*http.Request) (*http.Response, error) {
		return httpResp(http.StatusOK), nil
	})
	eng.Store.RouteDomains = eng.Traefik.ReadDomains

	manifestRaw := []byte("app = \"demo\"\n[[routes]]\nport = 3000\ndomains = [\"demo.example.com\"]\n[web]\nhealthcheck = \"/healthz\"\n")
	if _, err := eng.Deploy(t.Context(), Request{
		ManifestRaw: manifestRaw,
		Image:       "localhost/sublet-demo:v1",
		LocalImage:  true,
	}); err != nil {
		t.Fatalf("deploy: %v", err)
	}

	// Simulate host reboot (web-blue not running yet).
	fr.DropAllContainers()

	failFirstConverge := true
	fr.failWhen = func(cmd backend.Cmd) error {
		if failFirstConverge && cmd.Name == "systemctl" &&
			slices.Contains(cmd.Args, "app_demo_web-blue.service") &&
			(slices.Contains(cmd.Args, "start") || slices.Contains(cmd.Args, "restart")) {
			return errors.New("injected transient start failure")
		}
		return nil
	}

	// First converge writes/checks files and fails starting web-blue (both initial start and restart fallback).
	if err := eng.ReconcileConverge(t.Context()); err == nil {
		t.Fatal("expected first ReconcileConverge to return injected start failure")
	}
	failFirstConverge = false

	// Second converge sees NO file changes and must STILL start, health-check, and confirm route.
	fr.cmds = nil
	if err := eng.ReconcileConverge(t.Context()); err != nil {
		t.Fatalf("second ReconcileConverge failed: %v", err)
	}
	sawStart := false
	for _, c := range fr.cmds {
		if strings.Contains(c, "start app_demo_web-blue.service") && !strings.Contains(c, "restart app_demo_web-blue.service") {
			sawStart = true
		}
	}
	if !sawStart {
		t.Fatalf("expected second ReconcileConverge to still start stopped web-blue despite no file diffs, cmds=%v", fr.cmds)
	}
}

func TestReconcileSiblingIsolationAndBrandNewAppPrestart(t *testing.T) {
	fr := &fakeRunner{}
	eng, _, _ := newTestEngine(t, fr, func(*http.Request) (*http.Response, error) {
		return httpResp(http.StatusOK), nil
	})
	eng.Store.RouteDomains = eng.Traefik.ReadDomains
	unitDir := eng.Backend.Systemd().UnitDir

	// Brand-new app prestart gate must succeed as a clean no-op before first deploy acquires app.lock.
	if err := eng.ReconcilePrestart(t.Context(), "brand-new"); err != nil {
		t.Fatalf("ReconcilePrestart(brand-new) failed: %v", err)
	}

	deployOne := func(app string) *Result {
		t.Helper()
		m := []byte("app = \"" + app + "\"\n[[routes]]\nport = 3000\ndomains = [\"" + app + ".example.com\"]\n[web]\nhealthcheck = \"/healthz\"\n")
		res, err := eng.Deploy(t.Context(), Request{
			ManifestRaw: m,
			Image:       "localhost/sublet-" + app + ":v1",
			LocalImage:  true,
		})
		if err != nil {
			t.Fatalf("deploy %s: %v", app, err)
		}
		return res
	}

	_ = deployOne("healthy")
	relBroken := deployOne("broken-rel")
	_ = deployOne("broken-meta")

	// Corrupt broken-rel's release.json and broken-meta's meta.toml.
	if err := os.WriteFile(filepath.Join(eng.Store.BaseDir(), "apps", "broken-rel", "releases", relBroken.ReleaseID, "release.json"), []byte("{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(eng.Store.BaseDir(), "apps", "broken-meta", "meta.toml"), []byte("[[[corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Strip [Install] from healthy to prove converge still reaches and repairs healthy despite broken siblings.
	if _, err := quadlet.DisableUnitAutostart(unitDir, quadlet.WebUnitFile("healthy", state.SlotBlue)); err != nil {
		t.Fatal(err)
	}

	if err := eng.ReconcilePrestart(t.Context(), "broken-rel"); err == nil {
		t.Fatal("expected ReconcilePrestart(broken-rel) to fail on corrupt release.json")
	}
	if err := eng.ReconcilePrestart(t.Context(), "broken-meta"); err == nil {
		t.Fatal("expected ReconcilePrestart(broken-meta) to fail on corrupt meta.toml")
	}

	// Simulate systemd invoking sublet-reconcile@<app>.service during ReconcileConverge.
	fr.failWhen = func(cmd backend.Cmd) error {
		joined := strings.Join(cmd.Args, " ")
		if cmd.Name == "systemctl" && (strings.Contains(joined, "sublet-reconcile@broken-rel.service") || strings.Contains(joined, "sublet-reconcile@broken-meta.service")) {
			return errors.New("prestart unit failed")
		}
		return nil
	}

	err := eng.ReconcileConverge(t.Context())
	if err == nil {
		t.Fatal("expected ReconcileConverge to report errors for broken siblings")
	}
	// Healthy sibling must still have been repaired with [Install].
	gotHealthy, readErr := quadlet.ReadTargetUnit(eng.Backend.Systemd(), quadlet.WebUnitFile("healthy", state.SlotBlue))
	if readErr != nil {
		t.Fatal(readErr)
	}
	if !strings.Contains(string(gotHealthy), "[Install]") {
		t.Fatalf("expected healthy sibling to be repaired despite broken siblings:\n%s", gotHealthy)
	}
}

func TestReconcileConvergeWritesMissingTimerToTimerDir(t *testing.T) {
	fr := &fakeRunner{}
	eng, _, _ := newTestEngine(t, fr, func(*http.Request) (*http.Response, error) {
		return httpResp(http.StatusOK), nil
	})
	eng.Store.RouteDomains = eng.Traefik.ReadDomains
	sd := eng.Backend.Systemd()
	if sd.TimerDir() == sd.UnitDir {
		t.Fatalf("expected distinct UnitDir (%q) and TimerDir (%q) in rootless backend", sd.UnitDir, sd.TimerDir())
	}

	manifestRaw := []byte(`
app = "cronapp"
[[routes]]
port = 3000
domains = ["cronapp.example.com"]
[web]
healthcheck = "/healthz"
[cron.nightly]
schedule = "@daily"
command = "run-nightly"
`)
	if _, err := eng.Deploy(t.Context(), Request{
		ManifestRaw: manifestRaw,
		Image:       "localhost/sublet-cronapp:v1",
		LocalImage:  true,
	}); err != nil {
		t.Fatalf("deploy: %v", err)
	}

	timerFile := quadlet.CronTimerName("cronapp", "nightly")
	if err := os.Remove(filepath.Join(sd.TimerDir(), timerFile)); err != nil {
		t.Fatalf("remove timer file: %v", err)
	}

	if err := eng.ReconcileConverge(t.Context()); err != nil {
		t.Fatalf("ReconcileConverge: %v", err)
	}
	if _, err := os.Stat(filepath.Join(sd.TimerDir(), timerFile)); err != nil {
		t.Fatalf("expected missing timer restored in TimerDir (%s), stat err=%v", sd.TimerDir(), err)
	}
	if _, err := os.Stat(filepath.Join(sd.UnitDir, timerFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("timer file must NOT be written into UnitDir (%s), stat err=%v", sd.UnitDir, err)
	}
}

func TestReconcileConvergeRetryReplacesActiveStaleWorker(t *testing.T) {
	fr := &fakeRunner{}
	healthFail := false
	eng, _, _ := newTestEngine(t, fr, func(*http.Request) (*http.Response, error) {
		if healthFail {
			return httpResp(http.StatusServiceUnavailable), nil
		}
		return httpResp(http.StatusOK), nil
	})
	eng.Store.RouteDomains = eng.Traefik.ReadDomains

	v1Manifest := []byte("app = \"demo\"\n[deploy]\ndeploy_timeout = \"1s\"\n[[routes]]\nport = 3000\ndomains = [\"demo.example.com\"]\n[web]\nhealthcheck = \"/healthz\"\n[workers.jobs]\ncommand = \"work --v1\"\n")
	v2Manifest := []byte("app = \"demo\"\n[deploy]\ndeploy_timeout = \"1s\"\n[[routes]]\nport = 3000\ndomains = [\"demo.example.com\"]\n[web]\nhealthcheck = \"/healthz\"\n[workers.jobs]\ncommand = \"work --v2\"\n")

	if _, err := eng.Deploy(t.Context(), Request{ManifestRaw: v1Manifest, Image: "localhost/sublet-demo:v1", LocalImage: true}); err != nil {
		t.Fatalf("v1 deploy: %v", err)
	}
	v1WorkerUnit, err := quadlet.ReadTargetUnit(eng.Backend.Systemd(), quadlet.WorkerUnitFile("demo", "jobs"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Deploy(t.Context(), Request{ManifestRaw: v2Manifest, Image: "localhost/sublet-demo:v2", LocalImage: true}); err != nil {
		t.Fatalf("v2 deploy: %v", err)
	}

	// Simulate stale worker v1 on disk AND actively running v1 in systemd/Podman.
	if err := quadlet.WriteTargetUnits(eng.Backend.Systemd(), "demo", map[string]string{
		quadlet.WorkerUnitFile("demo", "jobs"): string(v1WorkerUnit),
	}); err != nil {
		t.Fatal(err)
	}
	v1Hash := quadlet.ExtractUnitHash(string(v1WorkerUnit))
	fr.SetContainer("systemd-app_demo_worker-jobs", true, map[string]string{quadlet.UnitHashLabel: v1Hash})
	runningWorkerVersion := "v1"
	fr.respondTo = func(cmd backend.Cmd) (backend.Result, bool) {
		if cmd.Name != "systemctl" {
			return backend.Result{}, false
		}
		joined := strings.Join(cmd.Args, " ")
		if strings.Contains(joined, "restart app_demo_worker-jobs.service") {
			raw, _ := quadlet.ReadTargetUnit(eng.Backend.Systemd(), quadlet.WorkerUnitFile("demo", "jobs"))
			if strings.Contains(string(raw), "--v2") {
				runningWorkerVersion = "v2"
			} else {
				runningWorkerVersion = "v1"
			}
			fr.SetContainer("systemd-app_demo_worker-jobs", true, map[string]string{quadlet.UnitHashLabel: quadlet.ExtractUnitHash(string(raw))})
			return backend.Result{}, true
		}
		return backend.Result{}, false
	}

	// Attempt 1: converge rewrites worker unit to v2 on disk, then fails at web healthcheck.
	healthFail = true
	if err := eng.ReconcileConverge(t.Context()); err == nil {
		t.Fatal("expected attempt 1 of ReconcileConverge to fail at web healthcheck")
	}
	if runningWorkerVersion != "v1" {
		t.Fatalf("expected worker to still be running v1 after failed attempt 1, got %s", runningWorkerVersion)
	}

	// Attempt 2: files on disk now match v2 (zero diffs); converge must STILL replace the active v1 worker with v2.
	healthFail = false
	if err := eng.ReconcileConverge(t.Context()); err != nil {
		t.Fatalf("attempt 2 of ReconcileConverge failed: %v", err)
	}
	if runningWorkerVersion != "v2" {
		t.Fatalf("retry left stale worker running: got %s, want v2", runningWorkerVersion)
	}
}

func TestStopThenDeployRecoversCorruptRelease(t *testing.T) {
	fr := &fakeRunner{}
	eng, _, _ := newTestEngine(t, fr, func(*http.Request) (*http.Response, error) {
		return httpResp(http.StatusOK), nil
	})
	eng.Store.RouteDomains = eng.Traefik.ReadDomains

	manifestRaw := []byte("app = \"broken\"\n[[routes]]\nport = 3000\ndomains = [\"broken.example.com\"]\n[web]\nhealthcheck = \"/healthz\"\n")
	res, err := eng.Deploy(t.Context(), Request{
		ManifestRaw: manifestRaw,
		Image:       "localhost/sublet-broken:v1",
		LocalImage:  true,
	})
	if err != nil {
		t.Fatalf("initial deploy: %v", err)
	}

	// Corrupt release.json so sublet-reconcile@broken.service fails closed.
	relPath := filepath.Join(eng.Store.BaseDir(), "apps", "broken", "releases", res.ReleaseID, "release.json")
	if err := os.WriteFile(relPath, []byte("{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}

	fr.failWhen = func(cmd backend.Cmd) error {
		if cmd.Name == "systemctl" && strings.Contains(strings.Join(cmd.Args, " "), "start sublet-reconcile@broken.service") {
			return eng.ReconcilePrestart(t.Context(), "broken")
		}
		return nil
	}

	// Ordinary in-place deploy fails closed at the reconcile gate.
	if _, err := eng.Deploy(t.Context(), Request{
		ManifestRaw: manifestRaw,
		Image:       "localhost/sublet-broken:v2",
		LocalImage:  true,
	}); err == nil {
		t.Fatal("expected in-place deploy to fail closed on corrupt release.json")
	}

	// Explicit recovery: Stop (ungated) transitions to StatusStopped, then Deploy succeeds cleanly.
	if err := eng.Stop(t.Context(), "broken"); err != nil {
		t.Fatalf("Stop(broken): %v", err)
	}
	if _, err := eng.Deploy(t.Context(), Request{
		ManifestRaw: manifestRaw,
		Image:       "localhost/sublet-broken:v2",
		LocalImage:  true,
	}); err != nil {
		t.Fatalf("recovery Deploy after Stop failed: %v", err)
	}
}

func TestConvergeOneUnitFallsThroughToRestartOnExitedContainer(t *testing.T) {
	fr := &fakeRunner{}
	eng, _, _ := newTestEngine(t, fr, func(*http.Request) (*http.Response, error) {
		return httpResp(http.StatusOK), nil
	})
	eng.Store.RouteDomains = eng.Traefik.ReadDomains

	manifestRaw := []byte("app = \"flaky\"\n[[routes]]\nport = 3000\ndomains = [\"flaky.example.com\"]\n[web]\nhealthcheck = \"/healthz\"\n")
	if _, err := eng.Deploy(t.Context(), Request{
		ManifestRaw: manifestRaw,
		Image:       "localhost/sublet-flaky:v1",
		LocalImage:  true,
	}); err != nil {
		t.Fatalf("initial deploy: %v", err)
	}

	// Simulate a container that exits immediately on `start` (matching hash, running=false),
	// then comes up cleanly on `restart`.
	fr.DropAllContainers()
	sd := eng.Backend.Systemd()
	unitFile := quadlet.WebUnitFile("flaky", state.SlotBlue)
	units, err := quadlet.ReadAllTargetUnits(sd, "flaky")
	if err != nil {
		t.Fatalf("ReadAllTargetUnits: %v", err)
	}
	desired := units[unitFile]
	wantHash := quadlet.ExtractUnitHash(desired)
	if wantHash == "" {
		t.Fatal("expected non-empty unit hash")
	}

	fr.cmds = nil
	// Intercept the post-start `podman inspect` to simulate a container that exited
	// immediately after `start` with a matching unit hash (running=false, got==want),
	// verifying convergeOneUnit falls through to `restart` rather than returning nil.
	seenStart := false
	simulatedExit := false
	origFailWhen := fr.failWhen
	fr.failWhen = func(cmd backend.Cmd) error {
		args := strings.Join(cmd.Args, " ")
		if cmd.Name == "systemctl" && strings.Contains(args, "start app_flaky_web-blue.service") && !strings.Contains(args, "restart") {
			seenStart = true
		} else if seenStart && !simulatedExit && cmd.Name == "podman" && strings.Contains(args, "inspect") {
			simulatedExit = true
			fr.SetContainer("systemd-app_flaky_web-blue", false, map[string]string{"sublet.unit_hash": wantHash})
		}
		if origFailWhen != nil {
			return origFailWhen(cmd)
		}
		return nil
	}

	if err := eng.convergeOneUnit(t.Context(), sd, unitFile, desired, "app_flaky_web-blue.service", false); err != nil {
		t.Fatalf("convergeOneUnit: %v", err)
	}
	sawStart, sawRestart := false, false
	for _, c := range fr.cmds {
		if strings.Contains(c, "restart app_flaky_web-blue.service") {
			sawRestart = true
		} else if strings.Contains(c, "start app_flaky_web-blue.service") {
			sawStart = true
		}
	}
	if !sawStart || !sawRestart {
		t.Fatalf("expected start followed by restart fallback when container exited after start, cmds=%v", fr.cmds)
	}
}

func TestConvergeOneUnitFallsThroughToRestartOnStartError(t *testing.T) {
	fr := &fakeRunner{}
	eng, _, _ := newTestEngine(t, fr, func(*http.Request) (*http.Response, error) {
		return httpResp(http.StatusOK), nil
	})
	eng.Store.RouteDomains = eng.Traefik.ReadDomains

	manifestRaw := []byte("app = \"flaky\"\n[[routes]]\nport = 3000\ndomains = [\"flaky.example.com\"]\n[web]\nhealthcheck = \"/healthz\"\n")
	if _, err := eng.Deploy(t.Context(), Request{
		ManifestRaw: manifestRaw,
		Image:       "localhost/sublet-flaky:v1",
		LocalImage:  true,
	}); err != nil {
		t.Fatalf("initial deploy: %v", err)
	}

	fr.DropAllContainers()
	sd := eng.Backend.Systemd()
	unitFile := quadlet.WebUnitFile("flaky", state.SlotBlue)
	units, err := quadlet.ReadAllTargetUnits(sd, "flaky")
	if err != nil {
		t.Fatalf("ReadAllTargetUnits: %v", err)
	}
	desired := units[unitFile]

	fr.cmds = nil
	origFailWhen := fr.failWhen
	fr.failWhen = func(cmd backend.Cmd) error {
		args := strings.Join(cmd.Args, " ")
		if cmd.Name == "systemctl" && strings.Contains(args, "start app_flaky_web-blue.service") && !strings.Contains(args, "restart") {
			return errors.New("exit status 1 (stderr: Job for app_flaky_web-blue.service failed because the control process exited with error code.)")
		}
		if origFailWhen != nil {
			return origFailWhen(cmd)
		}
		return nil
	}

	if err := eng.convergeOneUnit(t.Context(), sd, unitFile, desired, "app_flaky_web-blue.service", false); err != nil {
		t.Fatalf("convergeOneUnit should recover via restart after transient start error: %v", err)
	}
	startIdx, restartIdx, restartCount := -1, -1, 0
	for i, c := range fr.cmds {
		if strings.Contains(c, "restart app_flaky_web-blue.service") {
			if restartIdx == -1 {
				restartIdx = i
			}
			restartCount++
		} else if strings.Contains(c, "start app_flaky_web-blue.service") && startIdx == -1 {
			startIdx = i
		}
	}
	if startIdx == -1 || restartIdx == -1 || startIdx >= restartIdx || restartCount != 1 {
		t.Fatalf("expected start followed by single restart fallback on start error (startIdx=%d restartIdx=%d restartCount=%d), cmds=%v", startIdx, restartIdx, restartCount, fr.cmds)
	}

	// Verify both errors are preserved when both start and restart fail.
	fr.DropAllContainers()
	fr.cmds = nil
	startFailure := errors.New("start failed: netavark setns EINVAL")
	restartFailure := errors.New("restart failed: unit start limit hit")
	fr.failWhen = func(cmd backend.Cmd) error {
		args := strings.Join(cmd.Args, " ")
		if cmd.Name == "systemctl" && strings.Contains(args, "restart app_flaky_web-blue.service") {
			return restartFailure
		}
		if cmd.Name == "systemctl" && strings.Contains(args, "start app_flaky_web-blue.service") {
			return startFailure
		}
		if origFailWhen != nil {
			return origFailWhen(cmd)
		}
		return nil
	}
	err = eng.convergeOneUnit(t.Context(), sd, unitFile, desired, "app_flaky_web-blue.service", false)
	if !errors.Is(err, startFailure) || !errors.Is(err, restartFailure) {
		t.Fatalf("expected error wrapping both start and restart failures, got %v", err)
	}

	// Verify canceled context aborts after start error without attempting restart.
	fr.DropAllContainers()
	fr.cmds = nil
	ctx, cancel := context.WithCancel(t.Context())
	fr.failWhen = func(cmd backend.Cmd) error {
		args := strings.Join(cmd.Args, " ")
		if cmd.Name == "systemctl" && strings.Contains(args, "start app_flaky_web-blue.service") && !strings.Contains(args, "restart") {
			cancel()
			return context.Canceled
		}
		if origFailWhen != nil {
			return origFailWhen(cmd)
		}
		return nil
	}
	err = eng.convergeOneUnit(ctx, sd, unitFile, desired, "app_flaky_web-blue.service", false)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled from start error, got %v", err)
	}
	for _, c := range fr.cmds {
		if strings.Contains(c, "restart app_flaky_web-blue.service") {
			t.Fatalf("canceled context must not fall through to restart, cmds=%v", fr.cmds)
		}
	}
}

func TestReconcilePrunesUncommittedWebSlotForStoppedApp(t *testing.T) {
	fr := &fakeRunner{}
	eng, _, _ := newTestEngine(t, fr, func(*http.Request) (*http.Response, error) {
		return httpResp(http.StatusOK), nil
	})
	eng.Store.RouteDomains = eng.Traefik.ReadDomains

	manifestRaw := []byte("app = \"stoppedapp\"\n[[routes]]\nport = 3000\ndomains = [\"stoppedapp.example.com\"]\n[web]\nhealthcheck = \"/healthz\"\n")
	if _, err := eng.Deploy(t.Context(), Request{
		ManifestRaw: manifestRaw,
		Image:       "localhost/sublet-stoppedapp:v1",
		LocalImage:  true,
	}); err != nil {
		t.Fatalf("initial deploy: %v", err)
	}
	if err := eng.Stop(t.Context(), "stoppedapp"); err != nil {
		t.Fatalf("stop: %v", err)
	}

	sd := eng.Backend.Systemd()
	blueFile := quadlet.WebUnitFile("stoppedapp", state.SlotBlue)
	greenFile := quadlet.WebUnitFile("stoppedapp", state.SlotGreen)
	greenPath := filepath.Join(sd.UnitDir, greenFile)

	// Simulate SIGKILL mid-blue-green deploy onto a stopped app: uncommitted green unit left on disk.
	if err := os.WriteFile(greenPath, []byte("[Unit]\nDescription=orphan green\n[Install]\nWantedBy=default.target\n"), 0o600); err != nil {
		t.Fatalf("write orphan green unit: %v", err)
	}

	if err := eng.ReconcilePrestart(t.Context(), "stoppedapp"); err != nil {
		t.Fatalf("ReconcilePrestart: %v", err)
	}
	if _, err := os.Stat(greenPath); !os.IsNotExist(err) {
		t.Fatalf("expected ReconcilePrestart to prune uncommitted %s, stat err=%v", greenFile, err)
	}
	if _, err := os.Stat(filepath.Join(sd.UnitDir, blueFile)); err != nil {
		t.Fatalf("expected committed %s to remain on disk: %v", blueFile, err)
	}

	// Re-inject uncommitted green unit and verify ReconcileConverge also prunes it.
	if err := os.WriteFile(greenPath, []byte("[Unit]\nDescription=orphan green\n"), 0o600); err != nil {
		t.Fatalf("re-write orphan green unit: %v", err)
	}
	if err := eng.ReconcileConverge(t.Context()); err != nil {
		t.Fatalf("ReconcileConverge: %v", err)
	}
	if _, err := os.Stat(greenPath); !os.IsNotExist(err) {
		t.Fatalf("expected ReconcileConverge to prune uncommitted %s, stat err=%v", greenFile, err)
	}
}

func TestReconcileConvergeHealsMissingUIDMapEntry(t *testing.T) {
	fr := &fakeRunner{}
	eng, _, _ := newTestEngine(t, fr, func(*http.Request) (*http.Response, error) {
		return httpResp(http.StatusOK), nil
	})

	var wantOffset int
	if err := eng.Store.WithEnsuredApp("orphan-alloc", func(id int) int { return (id-1)*65536 + 1 }, func(tx *state.AppTx) error {
		wantOffset = tx.Meta().UIDOffset
		return nil
	}); err != nil {
		t.Fatalf("WithEnsuredApp: %v", err)
	}

	// Simulate SIGKILL between saveMetaUnlocked and writeUIDMapLocked: uidmap.json lacks orphan-alloc.
	uidMapPath := filepath.Join(eng.Store.BaseDir(), "egress", "uidmap.json")
	if err := os.WriteFile(uidMapPath, []byte(`{"generation":1,"apps":{}}`), 0o640); err != nil {
		t.Fatalf("overwrite stale uidmap.json: %v", err)
	}

	if err := eng.ReconcileConverge(t.Context()); err != nil {
		t.Fatalf("ReconcileConverge: %v", err)
	}

	raw, err := os.ReadFile(uidMapPath)
	if err != nil {
		t.Fatalf("read uidmap.json: %v", err)
	}
	var got struct {
		Apps map[string]int `json:"apps"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("unmarshal uidmap.json: %v", err)
	}
	if got.Apps["orphan-alloc"] != wantOffset {
		t.Fatalf("uidmap.json for orphan-alloc = %d, want %d (raw=%s)", got.Apps["orphan-alloc"], wantOffset, raw)
	}
}
