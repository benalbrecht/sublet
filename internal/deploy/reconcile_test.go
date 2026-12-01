package deploy

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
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
domains = ["demo.example.com"]
[web]
port = 3000
healthcheck = "/healthz"
[workers.jobs]
command = "work --v1"
`)
	v2Manifest := []byte(`
app = "demo"
domains = ["demo.example.com"]
[web]
port = 3000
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
	v1WebBytes, err := quadlet.ReadUnit(unitDir, quadlet.WebUnitFile("demo", res1.ActiveSlot))
	if err != nil {
		t.Fatal(err)
	}
	v1WorkerBytes, err := quadlet.ReadUnit(unitDir, quadlet.WorkerUnitFile("demo", "jobs"))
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
	if err := quadlet.WriteUnits(unitDir, "demo", map[string]string{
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
	gotGreen, err := quadlet.ReadUnit(unitDir, quadlet.WebUnitFile("demo", state.SlotGreen))
	if err != nil {
		t.Fatalf("read web-green after prestart: %v", err)
	}
	if !strings.Contains(string(gotGreen), "Image=localhost/sublet-demo:v2") || !strings.Contains(string(gotGreen), "[Install]") {
		t.Fatalf("web-green not restored to v2 + [Install]:\n%s", gotGreen)
	}
	// Worker must be restored to v2 (not stale v1).
	gotWorker, err := quadlet.ReadUnit(unitDir, quadlet.WorkerUnitFile("demo", "jobs"))
	if err != nil {
		t.Fatalf("read worker after prestart: %v", err)
	}
	if !strings.Contains(string(gotWorker), "Image=localhost/sublet-demo:v2") || !strings.Contains(string(gotWorker), "--v2") {
		t.Fatalf("worker not restored to v2:\n%s", gotWorker)
	}
	// Obsolete web-blue must be removed from disk and canceled with stop --no-block.
	if _, err := quadlet.ReadUnit(unitDir, quadlet.WebUnitFile("demo", state.SlotBlue)); !errors.Is(err, os.ErrNotExist) {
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

	// Converge must start web-green and worker-jobs and confirm route.
	fr.cmds = nil
	if err := eng.ReconcileConverge(t.Context()); err != nil {
		t.Fatalf("ReconcileConverge: %v", err)
	}
	sawStartGreen, sawStartWorker := false, false
	for _, c := range fr.cmds {
		if strings.Contains(c, "start app_demo_web-green.service") {
			sawStartGreen = true
		}
		if strings.Contains(c, "start app_demo_worker-jobs.service") {
			sawStartWorker = true
		}
	}
	if !sawStartGreen || !sawStartWorker {
		t.Fatalf("expected converge to start web-green and worker-jobs, cmds=%v", fr.cmds)
	}
}

func TestReconcilePrestartRestoresPreSaveMetaRouteDrift(t *testing.T) {
	fr := &fakeRunner{}
	eng, _, _ := newTestEngine(t, fr, func(*http.Request) (*http.Response, error) {
		return httpResp(http.StatusOK), nil
	})
	eng.Store.RouteDomains = eng.Traefik.ReadDomains

	v1Manifest := []byte("app = \"demo\"\ndomains = [\"demo.example.com\"]\n[web]\nport = 3000\nhealthcheck = \"/healthz\"\n")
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
		App:          "demo",
		Slot:         state.SlotGreen,
		Domains:      []string{"demo.example.com"},
		UpstreamPort: res1.ActivePort + 1,
		TLS:          true,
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
	if !strings.Contains(string(raw), "app-demo-blue") {
		t.Fatalf("expected Traefik route restored to committed blue slot:\n%s", raw)
	}
}

func TestReconcileRestoresInterruptedRecreateWithoutRunningReleaseHook(t *testing.T) {
	fr := &fakeRunner{}
	eng, _, _ := newTestEngine(t, fr, func(*http.Request) (*http.Response, error) {
		return httpResp(http.StatusOK), nil
	})
	eng.Store.RouteDomains = eng.Traefik.ReadDomains
	unitDir := eng.Backend.Systemd().UnitDir

	v1Manifest := []byte(`
app = "demo"
domains = ["demo.example.com"]
[deploy]
strategy = "recreate"
release = "echo should-never-run-during-reconcile"
[web]
port = 3000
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
	if err := quadlet.WriteUnits(unitDir, "demo", map[string]string{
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

	gotWeb, err := quadlet.ReadUnit(unitDir, quadlet.WebUnitFile("demo", state.SlotBlue))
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

func TestReconcilePreservesDeployedSecretsAndFailsClosedIfUnrecorded(t *testing.T) {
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
	unitDir := eng.Backend.Systemd().UnitDir

	// Seed secret v1 before deploy.
	if err := eng.Store.WithEnsuredApp("demo", eng.Backend.UIDOffsetForApp, func(tx *state.AppTx) error {
		tx.Meta().ActiveSecrets["API_KEY"] = "demo_API_KEY_1111111111111111"
		return tx.SaveMeta(tx.Meta())
	}); err != nil {
		t.Fatal(err)
	}

	manifestRaw := []byte("app = \"demo\"\ndomains = [\"demo.example.com\"]\n[web]\nport = 3000\nhealthcheck = \"/healthz\"\n[workers.jobs]\ncommand = \"work\"\n")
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
		raw, err := quadlet.ReadUnit(unitDir, f)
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

	// If release.json lacks secrets_recorded, ReconcilePrestart must fail closed explicitly.
	relPath := filepath.Join(eng.Store.BaseDir(), "apps", "demo", "releases", res.ReleaseID, "release.json")
	if err := os.WriteFile(relPath, []byte(`{"id":"`+res.ReleaseID+`","app":"demo","image":"localhost/sublet-demo:v1","local_image":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := eng.ReconcilePrestart(t.Context(), "demo"); err == nil {
		t.Fatal("expected ReconcilePrestart to fail closed when release.json does not record deployed secrets")
	}
}

func TestReconcileConvergeIdempotentAfterStartFailure(t *testing.T) {
	fr := &fakeRunner{}
	eng, _, _ := newTestEngine(t, fr, func(*http.Request) (*http.Response, error) {
		return httpResp(http.StatusOK), nil
	})
	eng.Store.RouteDomains = eng.Traefik.ReadDomains

	manifestRaw := []byte("app = \"demo\"\ndomains = [\"demo.example.com\"]\n[web]\nport = 3000\nhealthcheck = \"/healthz\"\n")
	if _, err := eng.Deploy(t.Context(), Request{
		ManifestRaw: manifestRaw,
		Image:       "localhost/sublet-demo:v1",
		LocalImage:  true,
	}); err != nil {
		t.Fatalf("deploy: %v", err)
	}

	failFirstStart := true
	fr.failWhen = func(cmd backend.Cmd) error {
		if failFirstStart && cmd.Name == "systemctl" && strings.Contains(strings.Join(cmd.Args, " "), "start app_demo_web-blue.service") {
			failFirstStart = false
			return errors.New("injected transient start failure")
		}
		return nil
	}

	// First converge writes/checks files and fails starting web-blue.
	if err := eng.ReconcileConverge(t.Context()); err == nil {
		t.Fatal("expected first ReconcileConverge to return injected start failure")
	}

	// Second converge sees NO file changes and must STILL start, health-check, and confirm route.
	fr.cmds = nil
	if err := eng.ReconcileConverge(t.Context()); err != nil {
		t.Fatalf("second ReconcileConverge failed: %v", err)
	}
	sawStart := false
	for _, c := range fr.cmds {
		if strings.Contains(c, "start app_demo_web-blue.service") {
			sawStart = true
		}
	}
	if !sawStart {
		t.Fatalf("expected second ReconcileConverge to still start web-blue despite no file diffs, cmds=%v", fr.cmds)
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
		m := []byte("app = \"" + app + "\"\ndomains = [\"" + app + ".example.com\"]\n[web]\nport = 3000\nhealthcheck = \"/healthz\"\n")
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
	gotHealthy, readErr := quadlet.ReadUnit(unitDir, quadlet.WebUnitFile("healthy", state.SlotBlue))
	if readErr != nil {
		t.Fatal(readErr)
	}
	if !strings.Contains(string(gotHealthy), "[Install]") {
		t.Fatalf("expected healthy sibling to be repaired despite broken siblings:\n%s", gotHealthy)
	}
}
