package deploy

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/quadlet"
)

func reviewEngine(t *testing.T, apps ...string) (*Engine, *fakeRunner, string) {
	t.Helper()
	fr := &fakeRunner{}
	e, dir, _ := newTestEngine(t, fr, func(*http.Request) (*http.Response, error) { return httpResp(200), nil })
	e.Store.RouteDomains = e.Traefik.ReadDomains
	for _, app := range apps {
		raw := fmt.Appendf(nil, "app = %q\n[[routes]]\nport = 3000\ndomains = [%q]\n[web]\nhealthcheck = \"/healthz\"\n[workers.jobs]\ncommand = \"work --v2\"\n", app, app+".example.com")
		if _, err := e.Deploy(t.Context(), Request{ManifestRaw: raw, Image: "localhost/sublet-" + app + ":v2", LocalImage: true}); err != nil {
			t.Fatal(err)
		}
	}
	return e, fr, dir
}

func TestReviewReloadRetry(t *testing.T) {
	e, fr, _ := reviewEngine(t, "demo")
	file := quadlet.WorkerUnitFile("demo", "jobs")
	desired, err := quadlet.ReadTargetUnit(e.Backend.Systemd(), file)
	if err != nil {
		t.Fatal(err)
	}
	old := strings.Replace(string(desired), "work --v2", "work --v1", 1)
	if old == string(desired) {
		t.Fatal("fixture did not change")
	}
	if err := quadlet.WriteTargetUnits(e.Backend.Systemd(), "demo", map[string]string{file: old}); err != nil {
		t.Fatal(err)
	}
	// Model running & loaded worker at v1 hash.
	oldHash := quadlet.UnitHash(old)
	fr.SetLoadedLabels("app_demo_worker-jobs", map[string]string{quadlet.UnitHashLabel: oldHash})
	fr.SetContainer("systemd-app_demo_worker-jobs", true, map[string]string{quadlet.UnitHashLabel: oldHash})

	loaded := "v1"
	running := "v1"
	failReload := true
	fr.failWhen = func(c backend.Cmd) error {
		if c.Name != "systemctl" {
			return nil
		}
		if slices.Contains(c.Args, "daemon-reload") {
			if failReload {
				failReload = false
				return errors.New("injected reload failure before manager update")
			}
			data, err := quadlet.ReadTargetUnit(e.Backend.Systemd(), file)
			if err != nil {
				return err
			}
			if strings.Contains(string(data), "--v2") {
				loaded = "v2"
			}
		}
		if slices.Contains(c.Args, "restart") && slices.Contains(c.Args, "app_demo_worker-jobs.service") {
			running = loaded
		}
		return nil
	}
	if err := e.ReconcileConverge(t.Context()); err == nil || !strings.Contains(err.Error(), "injected reload failure") {
		t.Fatalf("first converge: %v", err)
	}
	got, err := quadlet.ReadTargetUnit(e.Backend.Systemd(), file)
	if err != nil || string(got) != string(desired) {
		t.Fatalf("file not repaired: %v", err)
	}
	if err := e.ReconcileConverge(t.Context()); err != nil {
		t.Fatal(err)
	}
	if running != "v2" {
		t.Fatalf("retry returned success, disk=v2 manager=%s worker=%s", loaded, running)
	}
}

func TestReviewHealthySiblingRetry(t *testing.T) {
	e, fr, _ := reviewEngine(t, "healthy", "broken")
	var restarts []string
	fr.failWhen = func(c backend.Cmd) error {
		if c.Name != "systemctl" {
			return nil
		}
		if slices.Contains(c.Args, "sublet-reconcile@broken.service") {
			return errors.New("broken release")
		}
		if slices.Contains(c.Args, "restart") && strings.HasPrefix(c.Args[len(c.Args)-1], "app_healthy_") {
			restarts = append(restarts, c.Args[len(c.Args)-1])
		}
		return nil
	}
	if err := e.ReconcileConverge(t.Context()); err == nil || !strings.Contains(err.Error(), "broken release") {
		t.Fatalf("first converge: %v", err)
	}
	restarts = nil
	if err := e.ReconcileConverge(t.Context()); err == nil || !strings.Contains(err.Error(), "broken release") {
		t.Fatalf("retry: %v", err)
	}
	if len(restarts) > 0 {
		t.Fatalf("retry restarted unchanged healthy sibling: %v", restarts)
	}
}

func TestReviewPostcommitWorkerRetry(t *testing.T) {
	e, fr, _ := reviewEngine(t, "demo")
	f := quadlet.WorkerUnitFile("demo", "jobs")
	svc := quadlet.WorkerServiceName("demo", "jobs")
	running := "v2"
	refused := false
	fr.failWhen = func(c backend.Cmd) error {
		if c.Name != "systemctl" || !slices.Contains(c.Args, svc) || !slices.Contains(c.Args, "restart") {
			return nil
		}
		if !refused {
			refused = true
			return errors.New("restart not dispatched")
		}
		raw, err := quadlet.ReadTargetUnit(e.Backend.Systemd(), f)
		if err == nil && strings.Contains(string(raw), "work --v3") {
			running = "v3"
		}
		return err
	}
	m := []byte("app = \"demo\"\n[[routes]]\nport = 3000\ndomains = [\"demo.example.com\"]\n[web]\nhealthcheck = \"/healthz\"\n[workers.jobs]\ncommand = \"work --v3\"\n")
	res, err := e.Deploy(t.Context(), Request{ManifestRaw: m, Image: "localhost/sublet-demo:v3", LocalImage: true})
	if res == nil || err == nil || !strings.Contains(err.Error(), "restart not dispatched") {
		t.Fatalf("not the expected postcommit warning: %v, %v", res, err)
	}
	raw, err := quadlet.ReadTargetUnit(e.Backend.Systemd(), f)
	if err != nil || !strings.Contains(string(raw), "work --v3") {
		t.Fatalf("missing v3 unit on disk: %v", err)
	}
	if err := e.ReconcileConverge(t.Context()); err != nil {
		t.Fatal(err)
	}
	if running != "v3" {
		t.Fatalf("converge succeeded after postcommit warning but worker still %s, wanted v3", running)
	}
}

func TestReviewPostcommitReloadFailWorkerRetry(t *testing.T) {
	e, fr, _ := reviewEngine(t, "demo")
	f := quadlet.WorkerUnitFile("demo", "jobs")
	svc := quadlet.WorkerServiceName("demo", "jobs")
	loaded := "v2"
	running := "v2"
	failPostCutoverReload := true
	fr.failWhen = func(c backend.Cmd) error {
		if c.Name != "systemctl" {
			return nil
		}
		if slices.Contains(c.Args, "daemon-reload") {
			raw, _ := quadlet.ReadTargetUnit(e.Backend.Systemd(), f)
			if strings.Contains(string(raw), "work --v3") {
				if failPostCutoverReload {
					failPostCutoverReload = false
					return errors.New("post-cutover daemon-reload failed")
				}
				loaded = "v3"
			}
		}
		if slices.Contains(c.Args, "restart") && slices.Contains(c.Args, svc) {
			running = loaded
		}
		return nil
	}
	m := []byte("app = \"demo\"\n[[routes]]\nport = 3000\ndomains = [\"demo.example.com\"]\n[web]\nhealthcheck = \"/healthz\"\n[workers.jobs]\ncommand = \"work --v3\"\n")
	res, err := e.Deploy(t.Context(), Request{ManifestRaw: m, Image: "localhost/sublet-demo:v3", LocalImage: true})
	if res == nil || err == nil || !strings.Contains(err.Error(), "post-cutover daemon-reload failed") {
		t.Fatalf("expected post-cutover reload warning, got res=%v err=%v", res, err)
	}
	// Even though deploy restarted the old loaded v2 worker after reload failed,
	// ReconcileConverge must reload systemd, detect running hash v2 != desired v3, and restart to v3.
	if running != "v2" {
		t.Fatalf("expected worker still running v2 after failed reload, got %s", running)
	}
	if err := e.ReconcileConverge(t.Context()); err != nil {
		t.Fatalf("ReconcileConverge: %v", err)
	}
	if loaded != "v3" || running != "v3" {
		t.Fatalf("expected manager=v3 worker=v3 after converge, got manager=%s worker=%s", loaded, running)
	}
}

func TestReviewDeployPreservesPendingAddon(t *testing.T) {
	fr := &fakeRunner{}
	e, _, _ := newTestEngine(t, fr, func(*http.Request) (*http.Response, error) { return httpResp(200), nil })
	e.Store.RouteDomains = e.Traefik.ReadDomains
	m := []byte("app = \"demo\"\n[[routes]]\nport = 3000\ndomains = [\"demo.example.com\"]\n[web]\nhealthcheck = \"/healthz\"\n[addons.redis]\nimage = \"docker.io/library/redis:7-alpine\"\n")
	deploy := func(image string) {
		t.Helper()
		if _, err := e.Deploy(t.Context(), Request{ManifestRaw: m, Image: image, LocalImage: true}); err != nil {
			t.Fatal(err)
		}
	}
	deploy("localhost/sublet-demo:v1")
	file := quadlet.AddonUnitFile("demo", "redis")
	svc := quadlet.AddonServiceName("demo", "redis")
	canonical, err := quadlet.ReadTargetUnit(e.Backend.Systemd(), file)
	if err != nil {
		t.Fatal(err)
	}
	stale := strings.Replace(string(canonical), "redis:7-alpine", "redis:6-alpine", 1)
	if stale == string(canonical) {
		t.Fatal("wrong fixture")
	}
	if err := quadlet.WriteTargetUnits(e.Backend.Systemd(), "demo", map[string]string{file: stale}); err != nil {
		t.Fatal(err)
	}
	staleHash := quadlet.UnitHash(stale)
	fr.SetLoadedLabels("app_demo_addon-redis", map[string]string{quadlet.UnitHashLabel: staleHash})
	fr.SetContainer("systemd-app_demo_addon-redis", true, map[string]string{quadlet.UnitHashLabel: staleHash})

	version := 6
	refused := false
	fr.failWhen = func(c backend.Cmd) error {
		if c.Name != "systemctl" || !slices.Contains(c.Args, svc) || !slices.Contains(c.Args, "restart") {
			return nil
		}
		if !refused {
			refused = true
			return errors.New("addon restart not dispatched")
		}
		raw, err := quadlet.ReadTargetUnit(e.Backend.Systemd(), file)
		if err == nil && strings.Contains(string(raw), "redis:7-alpine") {
			version = 7
		}
		return err
	}
	if err := e.ReconcileConverge(t.Context()); err == nil || !strings.Contains(err.Error(), "addon restart not dispatched") {
		t.Fatalf("first converge: %v", err)
	}
	// Web-only deploy sees Redis running with stale hash (redis:6) != desired hash (redis:7) and restarts it.
	deploy("localhost/sublet-demo:v2")
	if err := e.ReconcileConverge(t.Context()); err != nil {
		t.Fatal(err)
	}
	if version != 7 {
		t.Fatalf("expected Redis 7 running after deploy + converge, got Redis %d", version)
	}
}

func TestHashReviewPrestartReloadRetry(t *testing.T) {
	e, fr, _ := reviewEngine(t, "demo")
	file := quadlet.WorkerUnitFile("demo", "jobs")
	base := strings.TrimSuffix(file, ".container")
	raw, err := quadlet.ReadTargetUnit(e.Backend.Systemd(), file)
	if err != nil {
		t.Fatal(err)
	}
	want := quadlet.ExtractUnitHash(string(raw))
	old := strings.ReplaceAll(strings.Replace(string(raw), "--v2", "--v1", 1), want, "0000000000000001")
	if err := quadlet.WriteTargetUnits(e.Backend.Systemd(), "demo", map[string]string{file: old}); err != nil {
		t.Fatal(err)
	}
	fr.SetLoadedLabels(base, map[string]string{quadlet.UnitHashLabel: "0000000000000001"})
	fail := true
	fr.failWhen = func(c backend.Cmd) error {
		if c.Name == "systemctl" && slices.Contains(c.Args, "daemon-reload") && fail {
			fail = false
			return errors.New("reload was not dispatched")
		}
		return nil
	}
	if err := e.ReconcilePrestart(t.Context(), "demo"); err == nil || !strings.Contains(err.Error(), "reload was not dispatched") {
		t.Fatalf("expected failed gate: %v", err)
	}
	if err := e.ReconcilePrestart(t.Context(), "demo"); err != nil {
		t.Fatal(err)
	}
	fr.DropContainer("systemd-" + base)
	if _, err := fr.Run(t.Context(), e.Backend.Systemd().SystemctlCmd("start", base+".service")); err != nil {
		t.Fatal(err)
	}
	if cs, ok := fr.Container("systemd-" + base); !ok || cs.Labels[quadlet.UnitHashLabel] != want {
		t.Fatalf("retried gate succeeded, worker started with %+v (ok=%v), wanted %s", cs, ok, want)
	}
}

type hashReviewRunner struct {
	backend.Runner
	afterReload func()
}

func (r *hashReviewRunner) Run(ctx context.Context, c backend.Cmd) (backend.Result, error) {
	res, err := r.Runner.Run(ctx, c)
	if err == nil && c.Name == "systemctl" && slices.Contains(c.Args, "daemon-reload") && r.afterReload != nil {
		f := r.afterReload
		r.afterReload = nil
		f()
	}
	return res, err
}

func TestHashReviewOverlappingDeploy(t *testing.T) {
	e, fr, _ := reviewEngine(t, "demo")
	file := quadlet.WorkerUnitFile("demo", "jobs")
	base := strings.TrimSuffix(file, ".container")
	const m = "app = \"demo\"\n[[routes]]\nport = 3000\ndomains = [\"demo.example.com\"]\n[web]\nhealthcheck = \"/healthz\"\n[workers.jobs]\ncommand = \"work --v3\"\n"
	r := &hashReviewRunner{Runner: fr}
	e.Runner = r
	r.afterReload = func() {
		fr.failWhen = func(c backend.Cmd) error {
			if c.Name == "systemctl" && slices.Contains(c.Args, "daemon-reload") {
				raw, err := quadlet.ReadTargetUnit(e.Backend.Systemd(), file)
				if err == nil && strings.Contains(string(raw), "--v3") {
					return errors.New("postcommit reload refused")
				}
			}
			return nil
		}
		res, err := e.Deploy(t.Context(), Request{ManifestRaw: []byte(m), Image: "localhost/sublet-demo:v3", LocalImage: true})
		if res == nil || err == nil || !strings.Contains(err.Error(), "postcommit reload refused") {
			t.Fatalf("expected committed deploy with warning: %v", err)
		}
		fr.failWhen = nil
	}
	if err := e.ReconcileConverge(t.Context()); err == nil {
		t.Fatal("expected ReconcileConverge to return retryable error when restarted worker still ran stale v2 hash")
	}
	// A subsequent converge reloads systemd and brings the worker to v3 cleanly.
	if err := e.ReconcileConverge(t.Context()); err != nil {
		t.Fatalf("retry ReconcileConverge: %v", err)
	}
	raw, err := quadlet.ReadTargetUnit(e.Backend.Systemd(), file)
	if err != nil {
		t.Fatal(err)
	}
	want := quadlet.ExtractUnitHash(string(raw))
	if cs, ok := fr.Container("systemd-" + base); !ok || cs.Labels[quadlet.UnitHashLabel] != want {
		t.Fatalf("expected running=%s (v3) after retry, got %+v (ok=%v)", want, cs, ok)
	}
}

func TestHashReviewInspectErrorPropagated(t *testing.T) {
	fr := &fakeRunner{}
	e, _, _ := newTestEngine(t, fr, func(*http.Request) (*http.Response, error) { return httpResp(200), nil })
	e.Store.RouteDomains = e.Traefik.ReadDomains
	m := []byte("app = \"demo\"\n[[routes]]\nport = 3000\ndomains = [\"demo.example.com\"]\n[web]\nhealthcheck = \"/healthz\"\n[addons.redis]\nimage = \"docker.io/library/redis:7-alpine\"\n")
	deploy := func(img string) error {
		_, err := e.Deploy(t.Context(), Request{ManifestRaw: m, Image: img, LocalImage: true})
		return err
	}
	if err := deploy("localhost/sublet-demo:v1"); err != nil {
		t.Fatal(err)
	}
	file := quadlet.AddonUnitFile("demo", "redis")
	base := strings.TrimSuffix(file, ".container")
	fr.SetContainer("systemd-"+base, true, map[string]string{quadlet.UnitHashLabel: "0000000000000006"})
	fr.failWhen = func(c backend.Cmd) error {
		if c.Name == "podman" && slices.Contains(c.Args, "inspect") && slices.Contains(c.Args, "systemd-"+base) {
			return errors.New("runtime storage temporarily unavailable")
		}
		return nil
	}
	if err := deploy("localhost/sublet-demo:v2"); err == nil || !strings.Contains(err.Error(), "runtime storage temporarily unavailable") {
		t.Fatalf("expected deploy to propagate inspect error instead of skipping stale addon, got: %v", err)
	}
	// Converge must also propagate inspect error without restarting healthy containers blindly.
	if err := e.ReconcileConverge(t.Context()); err == nil || !strings.Contains(err.Error(), "runtime storage temporarily unavailable") {
		t.Fatalf("expected ReconcileConverge to propagate inspect error, got: %v", err)
	}
}

func TestHashReviewBatchedCleanupReload(t *testing.T) {
	e, fr, _ := reviewEngine(t, "one", "two")
	for _, app := range []string{"one", "two"} {
		orig, err := quadlet.ReadTargetUnit(e.Backend.Systemd(), quadlet.WorkerUnitFile(app, "jobs"))
		if err != nil {
			t.Fatal(err)
		}
		if err := quadlet.WriteTargetUnits(e.Backend.Systemd(), app, map[string]string{quadlet.WorkerUnitFile(app, "obsolete"): string(orig)}); err != nil {
			t.Fatal(err)
		}
	}
	count := 0
	fr.failWhen = func(c backend.Cmd) error {
		if c.Name == "systemctl" && slices.Contains(c.Args, "daemon-reload") {
			count++
		}
		return nil
	}
	if err := e.ReconcileConverge(t.Context()); err != nil {
		t.Fatal(err)
	}
	// One shared reload before runtime convergence + one batched cleanup reload across both apps.
	if count != 2 {
		t.Fatalf("one convergence pass for two ready apps with obsolete units: %d daemon-reloads, want 2", count)
	}
}

func TestReviewWorkerDisappearsAfterRestart(t *testing.T) {
	e, fr, _ := reviewEngine(t, "demo")
	const base = "app_demo_worker-jobs"
	fr.SetContainer("systemd-"+base, true, map[string]string{quadlet.UnitHashLabel: "old"})
	inspections := 0
	restarted := false
	fr.failWhen = func(c backend.Cmd) error {
		if c.Name == "systemctl" && slices.Contains(c.Args, "restart") && slices.Contains(c.Args, base+".service") {
			restarted = true
		}
		if c.Name == "podman" && slices.Contains(c.Args, "inspect") && slices.Contains(c.Args, "systemd-"+base) {
			inspections++
			if restarted {
				fr.DropContainer("systemd-" + base)
				return errors.New("no such container: systemd-" + base)
			}
		}
		return nil
	}
	err := e.ReconcileConverge(t.Context())
	if !restarted || inspections < 2 {
		t.Fatalf("did not reach post-restart inspect: restarted=%v inspections=%d", restarted, inspections)
	}
	if err == nil {
		t.Fatal("convergence returned success after Podman confirmed worker absent following restart")
	}
}

func TestReviewReloadsForAlreadyStoppedApps(t *testing.T) {
	e, fr, _ := reviewEngine(t, "one", "two")
	for _, app := range []string{"one", "two"} {
		if err := e.Stop(t.Context(), app); err != nil {
			t.Fatal(err)
		}
	}
	n := 0
	fr.failWhen = func(c backend.Cmd) error {
		if c.Name == "systemctl" && slices.Contains(c.Args, "daemon-reload") {
			n++
		}
		return nil
	}
	if err := e.ReconcileConverge(t.Context()); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("already-stopped apps, no obsolete units: got %d explicit daemon-reloads, want 1", n)
	}
}

func TestInspectEmptyStdoutFailsClosed(t *testing.T) {
	e, fr, _ := reviewEngine(t, "demo")
	const base = "app_demo_worker-jobs"
	fr.respondTo = func(c backend.Cmd) (backend.Result, bool) {
		if c.Name == "podman" && slices.Contains(c.Args, "inspect") && slices.Contains(c.Args, "systemd-"+base) {
			return backend.Result{Stdout: ""}, true
		}
		return backend.Result{}, false
	}
	err := e.ReconcileConverge(t.Context())
	if err == nil || !strings.Contains(err.Error(), "unexpected podman inspect output") {
		t.Fatalf("expected ReconcileConverge to fail closed on empty podman inspect stdout, got: %v", err)
	}
}
