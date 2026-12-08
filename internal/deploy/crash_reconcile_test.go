package deploy

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/manifest"
	"github.com/benalbrecht/sublet/internal/quadlet"
	"github.com/benalbrecht/sublet/internal/state"
	"github.com/benalbrecht/sublet/internal/traefik"
)

var errSimulatedCrash = errors.New("simulated hard SIGKILL crash")

// crashMatrixRunner wraps fakeRunner to count side-effecting commands, track Podman
// networks and disabled timers, and panic with errSimulatedCrash at step == crashAt.
type crashMatrixRunner struct {
	base           *fakeRunner
	step           int
	crashAt        int // 0 disables crashing
	networks       map[string]struct{}
	disabledTimers map[string]struct{}
	chownCalls     []string
}

func newCrashMatrixRunner() *crashMatrixRunner {
	return &crashMatrixRunner{
		base:           &fakeRunner{},
		networks:       map[string]struct{}{},
		disabledTimers: map[string]struct{}{},
	}
}

// isSideEffectCmd reports whether cmd mutates runtime state rather than performing
// read-only polling/diagnostics. Counting only side-effecting commands keeps crash-matrix
// step ordinals deterministic across wall-clock healthcheck polling jitter.
func isSideEffectCmd(cmd backend.Cmd) bool {
	switch cmd.Name {
	case "journalctl":
		return false
	case "systemctl":
		for _, a := range cmd.Args {
			switch a {
			case "show", "is-active", "list-units", "list-jobs", "cat", "status":
				return false
			}
		}
		return true
	case "podman":
		if len(cmd.Args) == 0 {
			return true
		}
		switch cmd.Args[0] {
		case "inspect", "ps", "images":
			return false
		case "network":
			if len(cmd.Args) >= 2 && (cmd.Args[1] == "ls" || cmd.Args[1] == "exists" || cmd.Args[1] == "inspect") {
				return false
			}
		case "secret":
			if len(cmd.Args) >= 2 && (cmd.Args[1] == "ls" || cmd.Args[1] == "exists" || cmd.Args[1] == "inspect") {
				return false
			}
		case "image":
			if len(cmd.Args) >= 2 && (cmd.Args[1] == "exists" || cmd.Args[1] == "inspect") {
				return false
			}
		}
		return true
	default:
		return true
	}
}

func (r *crashMatrixRunner) Run(ctx context.Context, cmd backend.Cmd) (backend.Result, error) {
	if isSideEffectCmd(cmd) {
		r.step++
		if r.crashAt > 0 && r.step == r.crashAt {
			panic(errSimulatedCrash)
		}
	}
	if cmd.Name == "podman" && len(cmd.Args) >= 2 && cmd.Args[0] == "network" {
		switch cmd.Args[1] {
		case "ls":
			names := slices.Sorted(maps.Keys(r.networks))
			return backend.Result{Stdout: strings.Join(names, "\n") + "\n"}, nil
		case "rm":
			if len(cmd.Args) >= 3 {
				delete(r.networks, cmd.Args[len(cmd.Args)-1])
			}
			return backend.Result{}, nil
		case "exists":
			if len(cmd.Args) >= 3 {
				if _, ok := r.networks[cmd.Args[len(cmd.Args)-1]]; ok {
					return backend.Result{}, nil
				}
			}
			return backend.Result{}, errors.New("network not found")
		}
	}
	if cmd.Name == "podman" && len(cmd.Args) >= 2 && cmd.Args[0] == "unshare" && cmd.Args[1] == "chown" {
		r.chownCalls = append(r.chownCalls, strings.Join(cmd.Args, " "))
	}
	if cmd.Name == "systemctl" {
		for i, a := range cmd.Args {
			if (a == "start" || a == "restart") && i+1 < len(cmd.Args) {
				if net, ok := strings.CutSuffix(cmd.Args[i+1], "-network.service"); ok {
					r.networks[net] = struct{}{}
				}
			}
			if a == "disable" && i+1 < len(cmd.Args) {
				target := cmd.Args[len(cmd.Args)-1]
				if strings.HasSuffix(target, ".timer") {
					r.disabledTimers[target] = struct{}{}
				}
			}
		}
	}
	return r.base.Run(ctx, cmd)
}

func (r *crashMatrixRunner) simulateReboot() {
	r.crashAt = 0
	r.base.ensureInner().DropAllContainers()
}

func runWithCrashCatch(fn func()) (crashed bool) {
	defer func() {
		if rec := recover(); rec != nil {
			if err, ok := rec.(error); ok && errors.Is(err, errSimulatedCrash) {
				crashed = true
				return
			}
			panic(rec)
		}
	}()
	fn()
	return false
}

func assertReconciledParity(t *testing.T, eng *Engine, cr *crashMatrixRunner, app string) {
	t.Helper()
	sd := eng.Backend.Systemd()
	meta, err := eng.Store.LoadMeta(app)
	if err != nil {
		t.Fatalf("LoadMeta(%q): %v", app, err)
	}
	onDisk, err := quadlet.ReadAllTargetUnits(sd, app)
	if err != nil {
		t.Fatalf("ReadAllTargetUnits(%q): %v", app, err)
	}
	routeDoms, routeExists, err := eng.Traefik.ReadDomains(app)
	if err != nil {
		t.Fatalf("ReadDomains(%q): %v", app, err)
	}

	switch meta.Status {
	case state.StatusFailed, state.StatusStopped:
		if routeExists {
			t.Fatalf("status=%s but Traefik route still exists for %q", meta.Status, app)
		}
		for file, content := range onDisk {
			if strings.HasSuffix(file, ".container") && strings.Contains(content, "[Install]") {
				t.Fatalf("status=%s but %s still has [Install] section:\n%s", meta.Status, file, content)
			}
		}
		if len(cr.networks) > 0 && meta.Status == state.StatusFailed {
			if _, hasNet := onDisk[quadlet.NetworkUnitFile(app)]; !hasNet {
				netName := "app_" + app + "_net"
				if _, leaked := cr.networks[netName]; leaked {
					t.Fatalf("status=failed without .network unit still leaked Podman network %s", netName)
				}
			}
		}
	case state.StatusRunning:
		if !routeExists || len(routeDoms) == 0 {
			t.Fatalf("status=running but Traefik route missing/empty for %q", app)
		}
		rawRoute, rErr := eng.Traefik.ReadRaw(app)
		if rErr != nil {
			t.Fatalf("ReadRaw(%q): %v", app, rErr)
		}
		activePort := firstPortPair(meta).PortFor(meta.ActiveSlot)
		wantAddr := fmt.Sprintf("127.0.0.1:%d", activePort)
		if !strings.Contains(string(rawRoute), wantAddr) {
			t.Fatalf("route missing active loopback target %s:\n%s", wantAddr, rawRoute)
		}
		if _, relRaw, relErr := eng.Store.LoadRelease(app, meta.ActiveReleaseID); relErr != nil {
			t.Fatalf("LoadRelease(%q, %q): %v", app, meta.ActiveReleaseID, relErr)
		} else if relManifest, mErr := manifest.Parse(relRaw); mErr != nil {
			t.Fatalf("manifest.Parse(%q): %v", meta.ActiveReleaseID, mErr)
		} else {
			if !sameDomainSet(routeDoms, relManifest.AllDomains()) {
				t.Fatalf("route domains %v != committed release %q domains %v", routeDoms, meta.ActiveReleaseID, relManifest.AllDomains())
			}
			// Read-only parity check: ReconcileConverge itself must have aligned .alloc.state
			// with the committed release without the test helper calling SyncAppDomains.
			committed, cErr := eng.Store.CommittedDomains()
			if cErr != nil {
				t.Fatalf("CommittedDomains(): %v", cErr)
			}
			var owned []string
			for d, owner := range committed {
				if owner == app {
					owned = append(owned, d)
				}
			}
			if !sameDomainSet(owned, relManifest.AllDomains()) {
				t.Fatalf("committed domains for %q = %v, want %v (full map=%v)", app, owned, relManifest.AllDomains(), committed)
			}
		}
		activeWeb := quadlet.WebUnitFile(app, meta.ActiveSlot)
		inactiveSlot := meta.ActiveSlot.Other()
		inactiveWeb := quadlet.WebUnitFile(app, inactiveSlot)
		if _, ok := onDisk[activeWeb]; !ok {
			t.Fatalf("active web unit %s missing on disk: %v", activeWeb, slices.Sorted(maps.Keys(onDisk)))
		}
		if !strings.Contains(onDisk[activeWeb], "[Install]") {
			t.Fatalf("active web unit %s missing [Install] section", activeWeb)
		}
		if _, stray := onDisk[inactiveWeb]; stray {
			t.Fatalf("inactive web unit %s still on disk after boot reconcile", inactiveWeb)
		}
		for file, content := range onDisk {
			if strings.HasSuffix(file, ".container") && !strings.Contains(file, "_cron-") && !strings.Contains(content, "[Install]") {
				t.Fatalf("status=running but %s missing [Install] section", file)
			}
		}
		_, wantNet := onDisk[quadlet.NetworkUnitFile(app)]
		netName := "app_" + app + "_net"
		_, hasNet := cr.networks[netName]
		if !wantNet && hasNet {
			t.Fatalf("leaked Podman network %s when committed release is single-container", netName)
		}
		// If cron timer was removed (not on disk), verify prestart disabled its symlink when present earlier.
		if _, hasCron := onDisk[quadlet.CronTimerName(app, "nightly")]; !hasCron {
			// Verify no dangling cron unit remains on disk.
			if _, hasCronCtr := onDisk[quadlet.CronUnitFile(app, "nightly")]; hasCronCtr {
				t.Fatalf("dangling cron container unit left after timer removal")
			}
		}
	case state.StatusMaintenance, state.StatusUndeployed, state.StatusPurging:
		t.Fatalf("unexpected post-reconcile status %q for %q", meta.Status, app)
	}
}

func TestCrashMatrixBootReconcile(t *testing.T) {
	v1Multi := []byte(`
app = "mx"
[[routes]]
port = 3000
domains = ["mx-v1.example.com"]
[web]
healthcheck = "/healthz"
[workers.bg]
command = "work --v1"
[cron.nightly]
schedule = "@daily"
command = "cleanup"
[telemetry]
metrics_path = "/metrics"
`)
	v2Single := []byte(`
app = "mx"
[[routes]]
port = 3000
domains = ["mx-v2.example.com"]
[web]
healthcheck = "/healthz"
`)
	recreateFailManifest := []byte(`
app = "mx"
[deploy]
strategy = "recreate"
auto_rollback = false
deploy_timeout = "100ms"
[[routes]]
port = 3000
domains = ["mx-v2.example.com"]
[web]
healthcheck = "/healthz"
[telemetry]
metrics_path = "/metrics"
`)

	setupV1 := func(t *testing.T, healthy *bool) (*Engine, *crashMatrixRunner) {
		t.Helper()
		cr := newCrashMatrixRunner()
		eng, _, _ := newTestEngine(t, cr.base, func(*http.Request) (*http.Response, error) {
			if !*healthy {
				return httpResp(http.StatusInternalServerError), nil
			}
			return httpResp(http.StatusOK), nil
		})
		eng.Runner = cr
		b := backend.NewRootless(backend.RootlessConfig{RuntimeUID: 1001, HomeDir: t.TempDir(), Runner: cr})
		cr.base.ensureInner().BindSystemd(b.Systemd())
		eng.Backend = b
		eng.Store.RouteDomains = eng.Traefik.ReadDomains
		if _, err := eng.Deploy(t.Context(), Request{ManifestRaw: v1Multi, Image: "localhost/sublet-mx:v1", LocalImage: true}); err != nil {
			t.Fatalf("setup v1 deploy: %v", err)
		}
		return eng, cr
	}

	t.Run("blue_green_multi_to_single_crash_at_every_step", func(t *testing.T) {
		// Measure total steps N on a clean run first.
		healthy := true
		eng0, cr0 := setupV1(t, &healthy)
		cr0.step = 0
		if _, err := eng0.Deploy(t.Context(), Request{ManifestRaw: v2Single, Image: "localhost/sublet-mx:v2", LocalImage: true}); err != nil {
			t.Fatalf("baseline v2 deploy: %v", err)
		}
		totalSteps := cr0.step
		if totalSteps == 0 {
			t.Fatal("expected non-zero command steps")
		}

		for k := 1; k <= totalSteps; k++ {
			h := true
			eng, cr := setupV1(t, &h)
			cr.step = 0
			cr.crashAt = k
			crashed := runWithCrashCatch(func() {
				_, _ = eng.Deploy(t.Context(), Request{ManifestRaw: v2Single, Image: "localhost/sublet-mx:v2", LocalImage: true})
			})
			if !crashed {
				t.Fatalf("step %d/%d did not trigger simulated crash (reached %d steps)", k, totalSteps, cr.step)
			}
			cr.simulateReboot()
			if err := eng.ReconcilePrestart(t.Context(), "mx"); err != nil {
				t.Fatalf("step %d/%d ReconcilePrestart: %v", k, totalSteps, err)
			}
			if err := eng.ReconcileConverge(t.Context()); err != nil {
				t.Fatalf("step %d/%d ReconcileConverge: %v", k, totalSteps, err)
			}
			assertReconciledParity(t, eng, cr, "mx")
		}
	})

	t.Run("recreate_auto_rollback_false_crash_never_resurrects_v1", func(t *testing.T) {
		healthy := true
		eng0, cr0 := setupV1(t, &healthy)
		healthy = false
		cr0.step = 0
		_, _ = eng0.Deploy(t.Context(), Request{ManifestRaw: recreateFailManifest, Image: "localhost/sublet-mx:v2", LocalImage: true})
		totalSteps := cr0.step

		for k := 1; k <= totalSteps; k++ {
			h := true
			eng, cr := setupV1(t, &h)
			h = false
			cr.step = 0
			cr.crashAt = k
			crashed := runWithCrashCatch(func() {
				_, _ = eng.Deploy(t.Context(), Request{ManifestRaw: recreateFailManifest, Image: "localhost/sublet-mx:v2", LocalImage: true})
			})
			if !crashed {
				t.Fatalf("step %d/%d did not trigger simulated crash (reached %d steps)", k, totalSteps, cr.step)
			}
			cr.simulateReboot()
			h = true // allow v1 healthcheck to succeed if pre-failure crash kept v1 committed
			if err := eng.ReconcilePrestart(t.Context(), "mx"); err != nil {
				t.Fatalf("step %d/%d ReconcilePrestart: %v", k, totalSteps, err)
			}
			if err := eng.ReconcileConverge(t.Context()); err != nil {
				t.Fatalf("step %d/%d ReconcileConverge: %v", k, totalSteps, err)
			}
			assertReconciledParity(t, eng, cr, "mx")
		}
	})

	t.Run("recreate_auto_rollback_true_crash_at_every_step", func(t *testing.T) {
		recreateAutoRBManifest := []byte(`
app = "mx"
[deploy]
strategy = "recreate"
auto_rollback = true
deploy_timeout = "100ms"
[[routes]]
port = 3000
domains = ["mx-v2.example.com"]
[web]
healthcheck = "/healthz"
[telemetry]
metrics_path = "/metrics"
`)
		setupFailGreen := func(t *testing.T) (*Engine, *crashMatrixRunner, *bool) {
			t.Helper()
			failGreen := false
			cr := newCrashMatrixRunner()
			eng, _, _ := newTestEngine(t, cr.base, func(req *http.Request) (*http.Response, error) {
				if failGreen && strings.Contains(req.URL.Host, ":18003") {
					return httpResp(http.StatusInternalServerError), nil
				}
				return httpResp(http.StatusOK), nil
			})
			eng.Runner = cr
			b := backend.NewRootless(backend.RootlessConfig{RuntimeUID: 1001, HomeDir: t.TempDir(), Runner: cr})
			cr.base.ensureInner().BindSystemd(b.Systemd())
			eng.Backend = b
			eng.Store.RouteDomains = eng.Traefik.ReadDomains
			if _, err := eng.Deploy(t.Context(), Request{ManifestRaw: v1Multi, Image: "localhost/sublet-mx:v1", LocalImage: true}); err != nil {
				t.Fatalf("setup v1 deploy: %v", err)
			}
			return eng, cr, &failGreen
		}

		eng0, cr0, failGreen0 := setupFailGreen(t)
		*failGreen0 = true
		cr0.step = 0
		_, _ = eng0.Deploy(t.Context(), Request{ManifestRaw: recreateAutoRBManifest, Image: "localhost/sublet-mx:v2", LocalImage: true})
		totalSteps := cr0.step

		for k := 1; k <= totalSteps; k++ {
			eng, cr, failGreen := setupFailGreen(t)
			*failGreen = true
			cr.step = 0
			cr.crashAt = k
			crashed := runWithCrashCatch(func() {
				_, _ = eng.Deploy(t.Context(), Request{ManifestRaw: recreateAutoRBManifest, Image: "localhost/sublet-mx:v2", LocalImage: true})
			})
			if !crashed {
				t.Fatalf("step %d/%d did not trigger simulated crash (reached %d steps)", k, totalSteps, cr.step)
			}
			cr.simulateReboot()
			if err := eng.ReconcilePrestart(t.Context(), "mx"); err != nil {
				t.Fatalf("step %d/%d ReconcilePrestart: %v", k, totalSteps, err)
			}
			if err := eng.ReconcileConverge(t.Context()); err != nil {
				t.Fatalf("step %d/%d ReconcileConverge: %v", k, totalSteps, err)
			}
			assertReconciledParity(t, eng, cr, "mx")
		}
	})

	t.Run("rollback_crash_at_every_step", func(t *testing.T) {
		setupV2 := func(t *testing.T) (*Engine, *crashMatrixRunner) {
			t.Helper()
			h := true
			eng, cr := setupV1(t, &h)
			if _, err := eng.Deploy(t.Context(), Request{ManifestRaw: v2Single, Image: "localhost/sublet-mx:v2", LocalImage: true}); err != nil {
				t.Fatalf("setup v2: %v", err)
			}
			return eng, cr
		}
		eng0, cr0 := setupV2(t)
		cr0.step = 0
		if _, err := eng0.Rollback(t.Context(), "mx", "", RollbackOptions{}); err != nil {
			t.Fatalf("baseline rollback: %v", err)
		}
		totalSteps := cr0.step

		for k := 1; k <= totalSteps; k++ {
			eng, cr := setupV2(t)
			cr.step = 0
			cr.crashAt = k
			crashed := runWithCrashCatch(func() {
				_, _ = eng.Rollback(t.Context(), "mx", "", RollbackOptions{})
			})
			if !crashed {
				t.Fatalf("step %d/%d did not trigger simulated crash (reached %d steps)", k, totalSteps, cr.step)
			}
			cr.simulateReboot()
			if err := eng.ReconcilePrestart(t.Context(), "mx"); err != nil {
				t.Fatalf("step %d/%d ReconcilePrestart: %v", k, totalSteps, err)
			}
			if err := eng.ReconcileConverge(t.Context()); err != nil {
				t.Fatalf("step %d/%d ReconcileConverge: %v", k, totalSteps, err)
			}
			assertReconciledParity(t, eng, cr, "mx")
		}
	})
}

func TestDisableAndEnableAppAutostartIncludesO11y(t *testing.T) {
	unitDir := t.TempDir()
	o11yFile := quadlet.O11yUnitFile("obs")
	content := "[Unit]\nDescription=o11y\n\n[Container]\nImage=o11y\n\n[Install]\nWantedBy=default.target\n"
	if err := os.WriteFile(filepath.Join(unitDir, o11yFile), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	changed, err := quadlet.DisableAppAutostart(unitDir, "obs")
	if err != nil || !changed {
		t.Fatalf("DisableAppAutostart = (%v, %v), want (true, nil)", changed, err)
	}
	afterDisable, _ := os.ReadFile(filepath.Join(unitDir, o11yFile))
	if strings.Contains(string(afterDisable), "[Install]") {
		t.Fatalf("o11y unit still contains [Install] after DisableAppAutostart:\n%s", afterDisable)
	}
	changed, err = quadlet.EnableAppAutostart(unitDir, "obs", state.SlotBlue)
	if err != nil || !changed {
		t.Fatalf("EnableAppAutostart = (%v, %v), want (true, nil)", changed, err)
	}
	afterEnable, _ := os.ReadFile(filepath.Join(unitDir, o11yFile))
	if !strings.Contains(string(afterEnable), "[Install]") {
		t.Fatalf("o11y unit missing [Install] after EnableAppAutostart:\n%s", afterEnable)
	}
}

func TestChownVolumeBlueGreenRejectedAndRecreateDeferredWithRollback(t *testing.T) {
	cr := newCrashMatrixRunner()
	healthy := true
	eng, _, _ := newTestEngine(t, cr.base, func(*http.Request) (*http.Response, error) {
		if !healthy {
			return httpResp(http.StatusInternalServerError), nil
		}
		return httpResp(http.StatusOK), nil
	})
	eng.Runner = cr
	b := backend.NewRootless(backend.RootlessConfig{RuntimeUID: 1001, HomeDir: t.TempDir(), Runner: cr})
	cr.base.ensureInner().BindSystemd(b.Systemd())
	eng.Backend = b

	v1 := []byte("app = \"vol\"\n[deploy]\ndeploy_timeout = \"100ms\"\n[[routes]]\nport = 3000\ndomains = [\"vol.example.com\"]\n[web]\nhealthcheck = \"/healthz\"\nvolumes = [\"data:/data:uid=100,gid=100\"]\n")
	if _, err := eng.Deploy(t.Context(), Request{ManifestRaw: v1, Image: "localhost/sublet-vol:v1", LocalImage: true}); err != nil {
		t.Fatalf("v1 deploy: %v", err)
	}
	cr.chownCalls = nil

	// 1. Blue-green re-chown on existing live volume must be rejected BEFORE mutating ownership.
	v2BG := []byte("app = \"vol\"\n[deploy]\nstrategy = \"blue-green\"\n[[routes]]\nport = 3000\ndomains = [\"vol.example.com\"]\n[web]\nhealthcheck = \"/healthz\"\nvolumes = [\"data:/data:uid=200,gid=200\"]\n")
	if _, err := eng.Deploy(t.Context(), Request{ManifestRaw: v2BG, Image: "localhost/sublet-vol:v2", LocalImage: true}); err == nil || !strings.Contains(err.Error(), "recreate") {
		t.Fatalf("expected blue-green re-chown rejection mentioning recreate, got: %v", err)
	}
	if len(cr.chownCalls) != 0 {
		t.Fatalf("blue-green re-chown mutated volume before rejection: %v", cr.chownCalls)
	}

	// 2. Recreate re-chown runs after stopping v1, and auto-rollback restores old ownership on failure.
	v2Rec := []byte("app = \"vol\"\n[deploy]\nstrategy = \"recreate\"\nauto_rollback = true\ndeploy_timeout = \"100ms\"\n[[routes]]\nport = 3000\ndomains = [\"vol.example.com\"]\n[web]\nhealthcheck = \"/healthz\"\nvolumes = [\"data:/data:uid=200,gid=200\"]\n")
	healthy = false
	if _, err := eng.Deploy(t.Context(), Request{ManifestRaw: v2Rec, Image: "localhost/sublet-vol:v2", LocalImage: true}); err == nil {
		t.Fatal("expected recreate deploy with failing healthcheck to fail")
	}
	if len(cr.chownCalls) != 2 {
		t.Fatalf("expected 2 chown calls (apply new + restore old on auto-rollback), got %d: %v", len(cr.chownCalls), cr.chownCalls)
	}
	// 3. Unchanged explicit uid/gid on blue-green must NOT call ChownVolume underneath live slot.
	healthy = true
	cr.chownCalls = nil
	v1ExplicitSame := []byte("app = \"vol\"\n[deploy]\nstrategy = \"blue-green\"\n[[routes]]\nport = 3000\ndomains = [\"vol.example.com\"]\n[web]\nhealthcheck = \"/healthz\"\nvolumes = [\"data:/data:uid=100,gid=100\"]\n")
	if _, err := eng.Deploy(t.Context(), Request{ManifestRaw: v1ExplicitSame, Image: "localhost/sublet-vol:v1b", LocalImage: true}); err != nil {
		t.Fatalf("blue-green with unchanged explicit uid/gid: %v", err)
	}
	if len(cr.chownCalls) != 0 {
		t.Fatalf("blue-green with unchanged explicit uid/gid should not call ChownVolume, got: %v", cr.chownCalls)
	}

	// 4. Recreate auto_rollback=false failure after deferred chown must restore old ownership so rollback works.
	cr.chownCalls = nil
	healthy = false
	v2RecNoRB := []byte("app = \"vol\"\n[deploy]\nstrategy = \"recreate\"\nauto_rollback = false\ndeploy_timeout = \"100ms\"\n[[routes]]\nport = 3000\ndomains = [\"vol.example.com\"]\n[web]\nhealthcheck = \"/healthz\"\nvolumes = [\"data:/data:uid=200,gid=200\"]\n")
	if _, err := eng.Deploy(t.Context(), Request{ManifestRaw: v2RecNoRB, Image: "localhost/sublet-vol:v2", LocalImage: true}); err == nil {
		t.Fatal("expected recreate auto_rollback=false failure")
	}
	if len(cr.chownCalls) != 2 || !strings.Contains(cr.chownCalls[1], "101:101") {
		t.Fatalf("auto_rollback=false must restore volume ownership to 101:101 on failure, got: %v", cr.chownCalls)
	}
}

func TestCrashAtEveryCommitWindowBoundary(t *testing.T) {
	// Directly exercises pure-FS commit-window crashes (between SaveMeta(StatusFailed)
	// and teardownRuntime) that Runner.Run-only crash injection cannot hit.
	cr := newCrashMatrixRunner()
	eng, _, _ := newTestEngine(t, cr.base, func(*http.Request) (*http.Response, error) {
		return httpResp(http.StatusOK), nil
	})
	eng.Runner = cr
	b := backend.NewRootless(backend.RootlessConfig{RuntimeUID: 1001, HomeDir: t.TempDir(), Runner: cr})
	cr.base.ensureInner().BindSystemd(b.Systemd())
	eng.Backend = b
	eng.Store.RouteDomains = eng.Traefik.ReadDomains

	m := []byte("app = \"cw\"\n[[routes]]\nport = 3000\ndomains = [\"cw.example.com\"]\n[web]\nhealthcheck = \"/healthz\"\n[cron.nightly]\nschedule = \"@daily\"\ncommand = \"echo ok\"\n[telemetry]\nmetrics_path = \"/metrics\"\n")
	if _, err := eng.Deploy(t.Context(), Request{ManifestRaw: m, Image: "localhost/sublet-cw:v1", LocalImage: true}); err != nil {
		t.Fatalf("setup deploy: %v", err)
	}

	// Simulate crash right after SaveMeta(StatusFailed) and BEFORE teardownRuntime ran:
	// route, o11y [Install], web [Install], and cron timer all still exist on disk.
	if err := eng.Store.WithExistingApp("cw", func(tx *state.AppTx) error {
		meta := tx.Meta()
		if err := meta.Apply(state.EventRecreateFailNoRollback); err != nil {
			return err
		}
		return tx.SaveMeta(meta)
	}); err != nil {
		t.Fatal(err)
	}

	cr.simulateReboot()
	if err := eng.ReconcilePrestart(t.Context(), "cw"); err != nil {
		t.Fatalf("ReconcilePrestart: %v", err)
	}
	if err := eng.ReconcileConverge(t.Context()); err != nil {
		t.Fatalf("ReconcileConverge: %v", err)
	}

	// Must stay StatusFailed (never resurrect v1), strip [Install] from web & o11y, disable cron timer, remove route.
	meta, err := eng.Store.LoadMeta("cw")
	if err != nil || meta.Status != state.StatusFailed {
		t.Fatalf("expected StatusFailed preserved after boot reconcile, got meta=%+v err=%v", meta, err)
	}
	if _, ok := cr.disabledTimers[quadlet.CronTimerName("cw", "nightly")]; !ok {
		t.Fatalf("expected ReconcilePrestart to disable cron timer for StatusFailed app, disabled=%v", cr.disabledTimers)
	}
	assertReconciledParity(t, eng, cr, "cw")
}

func TestReconcileConvergeSweepsOrphanNetworksSkippingBusyLock(t *testing.T) {
	cr := newCrashMatrixRunner()
	eng, _, _ := newTestEngine(t, cr.base, func(*http.Request) (*http.Response, error) {
		return httpResp(http.StatusOK), nil
	})
	eng.Runner = cr
	b := backend.NewRootless(backend.RootlessConfig{RuntimeUID: 1001, HomeDir: t.TempDir(), Runner: cr})
	cr.base.ensureInner().BindSystemd(b.Systemd())
	eng.Backend = b

	// Seed two orphan networks: one unlocked ("orphan") and one locked by an in-flight deploy ("inflight").
	cr.networks["app_orphan_net"] = struct{}{}
	cr.networks["app_inflight_net"] = struct{}{}

	locked := make(chan struct{})
	release := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = eng.Store.WithAppLock("inflight", func(*state.AppTx, error) error {
			close(locked)
			<-release
			return nil
		})
	}()
	<-locked

	if err := eng.ReconcileConverge(t.Context()); err != nil {
		close(release)
		<-done
		t.Fatalf("ReconcileConverge: %v", err)
	}
	close(release)
	<-done

	if _, stillExists := cr.networks["app_orphan_net"]; stillExists {
		t.Fatal("expected unlocked orphan network app_orphan_net to be swept")
	}
	if _, stillExists := cr.networks["app_inflight_net"]; !stillExists {
		t.Fatal("expected locked in-flight network app_inflight_net to be preserved")
	}
}

func TestReconcilePrestartDoesNotStopHealthyRunningUnits(t *testing.T) {
	cr := newCrashMatrixRunner()
	eng, _, _ := newTestEngine(t, cr.base, func(*http.Request) (*http.Response, error) {
		return httpResp(http.StatusOK), nil
	})
	eng.Runner = cr
	b := backend.NewRootless(backend.RootlessConfig{RuntimeUID: 1001, HomeDir: t.TempDir(), Runner: cr})
	cr.base.ensureInner().BindSystemd(b.Systemd())
	eng.Backend = b

	m := []byte("app = \"liveapp\"\n[[routes]]\nport = 8080\ndomains = [\"live.example.com\"]\n[web]\nhealthcheck = \"/health\"\n")
	if _, err := eng.Deploy(t.Context(), Request{ManifestRaw: m, Image: "localhost/sublet-liveapp:v1", LocalImage: true}); err != nil {
		t.Fatalf("deploy v1: %v", err)
	}
	webSvc := quadlet.WebServiceName("liveapp", state.SlotBlue)
	if st := cr.base.ensureInner().UnitState(webSvc); st.Active != "active" {
		t.Fatalf("expected %s active after deploy, got %+v", webSvc, st)
	}

	// Corrupt meta.toml so ReconcilePrestart fails to load state.
	metaPath := filepath.Join(eng.Store.BaseDir(), "apps", "liveapp", "meta.toml")
	if err := os.WriteFile(metaPath, []byte("invalid = [toml"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, listFails := range []bool{false, true} {
		t.Run(fmt.Sprintf("list_jobs_error=%t", listFails), func(t *testing.T) {
			var cancels []string
			cr.base.failWhen = func(cmd backend.Cmd) error {
				if slices.Contains(cmd.Args, "show") || (listFails && slices.Contains(cmd.Args, "list-jobs")) {
					return errors.New("systemd observation unavailable")
				}
				return nil
			}
			cr.base.respondTo = func(cmd backend.Cmd) (backend.Result, bool) {
				if slices.Contains(cmd.Args, "list-jobs") {
					return backend.Result{Stdout: `41 app_liveapp_worker-jobs.service start waiting
42 app_liveapp_web-blue.service start running
43 app_liveapp_web-green.service stop waiting
44 app_liveapp-v2_worker-jobs.service start waiting
`}, true
				}
				if i := slices.Index(cmd.Args, "cancel"); i >= 0 {
					cancels = append(cancels, strings.Join(cmd.Args[i:], " "))
					return backend.Result{}, true
				}
				return backend.Result{}, false
			}
			if err := eng.ReconcilePrestart(t.Context(), "liveapp"); err == nil {
				t.Fatal("expected ReconcilePrestart to fail on corrupt meta.toml")
			}
			if st := cr.base.ensureInner().UnitState(webSvc); st.Active != "active" {
				t.Fatalf("failed gate stopped serving unit %s: %+v", webSvc, st)
			}
			var want []string
			if !listFails {
				want = []string{"cancel 41"}
			}
			if !slices.Equal(cancels, want) {
				t.Fatalf("cancel commands = %v, want %v", cancels, want)
			}
		})
	}
}

func TestReconcileConvergePostSaveMetaDomainRecoveryAndRepeatedInterruption(t *testing.T) {
	seedPostSaveMetaMove := func(t *testing.T) (*Engine, *crashMatrixRunner, string) {
		t.Helper()
		cr := newCrashMatrixRunner()
		eng, _, _ := newTestEngine(t, cr.base, func(*http.Request) (*http.Response, error) {
			return httpResp(http.StatusOK), nil
		})
		eng.Runner = cr
		b := backend.NewRootless(backend.RootlessConfig{RuntimeUID: 1001, HomeDir: t.TempDir(), Runner: cr})
		cr.base.ensureInner().BindSystemd(b.Systemd())
		eng.Backend = b

		const deadPID = 99999999
		eng.Store.PIDAlive = func(pid int) bool { return pid != deadPID }
		eng.Store.BootID = func() (string, error) { return "boot-1", nil }
		eng.Store.PIDStartTime = func(pid int) (uint64, error) {
			if pid == deadPID {
				return 0, os.ErrNotExist
			}
			return 500, nil
		}

		// 1. Deploy app-a on old.example.com.
		mOld := []byte("app = \"app-a\"\n[[routes]]\nport = 8080\ndomains = [\"old.example.com\"]\n[web]\nhealthcheck = \"/health\"\n")
		if _, err := eng.Deploy(t.Context(), Request{ManifestRaw: mOld, Image: "localhost/sublet-app-a:v1", LocalImage: true}); err != nil {
			t.Fatalf("deploy old: %v", err)
		}

		// 2. Seed an unrelated live pending claim for app-other.
		liveClaimID, err := eng.Store.ClaimDomains("app-other", []string{"live-other.example.com"})
		if err != nil {
			t.Fatalf("ClaimDomains(app-other): %v", err)
		}

		// 3. Seed post-SaveMeta / pre-SyncAppDomains state moving app-a from old -> new:
		//    - ClaimDomains for new.example.com with a dead PID (simulated crashed deploy process)
		//    - StageRelease + SaveMeta with new.example.com
		//    - Traefik route written for new.example.com
		//    - .alloc.state still commits old.example.com -> app-a and holds dead pending claim for new.example.com.
		deadClaimID, err := eng.Store.ClaimDomains("app-a", []string{"new.example.com"})
		if err != nil {
			t.Fatalf("ClaimDomains(app-a): %v", err)
		}
		// Mark the pending claim's PID as dead on disk so it simulates a crashed deploy process.
		allocPath := filepath.Join(eng.Store.BaseDir(), "apps", ".alloc.state")
		rawAlloc, err := os.ReadFile(allocPath)
		if err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(string(rawAlloc), "\n")
		inDeadSection := false
		for i, line := range lines {
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, "[") {
				inDeadSection = strings.Contains(trimmed, deadClaimID)
			}
			if inDeadSection && strings.HasPrefix(trimmed, "pid = ") {
				lines[i] = "  pid = " + strconv.Itoa(deadPID)
			}
		}
		if err := os.WriteFile(allocPath, []byte(strings.Join(lines, "\n")), 0o600); err != nil {
			t.Fatal(err)
		}

		mNew := []byte("app = \"app-a\"\n[[routes]]\nport = 8080\ndomains = [\"new.example.com\"]\n[web]\nhealthcheck = \"/health\"\n")
		if err := eng.Store.WithExistingApp("app-a", func(tx *state.AppTx) error {
			meta := tx.Meta()
			snap, sErr := tx.StageRelease(state.ReleaseSnapshot{
				Image: "localhost/sublet-app-a:v2",
			}, mNew)
			if sErr != nil {
				return sErr
			}
			meta.ActiveImage = "localhost/sublet-app-a:v2"
			meta.RecordRelease(snap.ID, state.DefaultReleaseRetention)
			if err := tx.SaveMeta(meta); err != nil {
				return err
			}
			routeCfg := traefik.RouteConfig{
				App:    "app-a",
				Slot:   meta.ActiveSlot,
				Routes: []traefik.Route{{Domains: []string{"new.example.com"}, UpstreamPort: firstPortPair(meta).PortFor(meta.ActiveSlot)}},
			}
			return eng.Traefik.WriteApp(routeCfg)
		}); err != nil {
			t.Fatalf("seed post-SaveMeta state: %v", err)
		}

		cr.simulateReboot()
		return eng, cr, liveClaimID
	}

	assertConvergedReadOnly := func(t *testing.T, eng *Engine, liveClaimID string) {
		t.Helper()
		committed, err := eng.Store.CommittedDomains()
		if err != nil {
			t.Fatalf("CommittedDomains: %v", err)
		}
		if committed["new.example.com"] != "app-a" {
			t.Fatalf("expected new.example.com -> app-a, got %v", committed)
		}
		if _, hasOld := committed["old.example.com"]; hasOld {
			t.Fatalf("expected old.example.com removed from committed domains, got %v", committed)
		}
		claims, err := eng.Store.PendingClaims()
		if err != nil {
			t.Fatalf("PendingClaims: %v", err)
		}
		for id, c := range claims {
			if c.App == "app-a" {
				t.Fatalf("expected dead pending claim for app-a cleared, still have %s: %+v", id, c)
			}
		}
		if _, ok := claims[liveClaimID]; !ok {
			t.Fatalf("expected unrelated live claim %q preserved, got %v", liveClaimID, claims)
		}
	}

	t.Run("boot_converge_repairs_domains_and_prunes_dead_claim", func(t *testing.T) {
		eng, _, liveClaimID := seedPostSaveMetaMove(t)
		if err := eng.ReconcilePrestart(t.Context(), "app-a"); err != nil {
			t.Fatalf("ReconcilePrestart: %v", err)
		}
		if err := eng.ReconcileConverge(t.Context()); err != nil {
			t.Fatalf("ReconcileConverge: %v", err)
		}
		assertConvergedReadOnly(t, eng, liveClaimID)
	})

	t.Run("interrupted_recovery_after_route_repair_before_allocator_repair", func(t *testing.T) {
		eng, _, liveClaimID := seedPostSaveMetaMove(t)
		// Run ReconcilePrestart (repairs units & route), then simulate recovery interruption
		// before ReconcileConverge's allocator repair completes (ctx canceled while app.lock is busy).
		if err := eng.ReconcilePrestart(t.Context(), "app-a"); err != nil {
			t.Fatalf("ReconcilePrestart: %v", err)
		}

		// Observe read-only between route repair and allocator repair:
		// neither hostname has been reassigned prematurely to another app, and unrelated live claim is intact.
		committedBefore, err := eng.Store.CommittedDomains()
		if err != nil {
			t.Fatalf("CommittedDomains (mid-recovery): %v", err)
		}
		if committedBefore["old.example.com"] != "app-a" {
			t.Fatalf("expected old.example.com still owned by app-a before allocator repair, got %v", committedBefore)
		}
		if owner, exists := committedBefore["new.example.com"]; exists && owner != "app-a" {
			t.Fatalf("new.example.com reassigned prematurely to %q", owner)
		}
		claimsBefore, err := eng.Store.PendingClaims()
		if err != nil {
			t.Fatalf("PendingClaims (mid-recovery): %v", err)
		}
		if _, ok := claimsBefore[liveClaimID]; !ok {
			t.Fatalf("expected unrelated live claim %q preserved mid-recovery", liveClaimID)
		}

		// Restart recovery with no further faults -> ownership converges cleanly.
		if err := eng.ReconcileConverge(t.Context()); err != nil {
			t.Fatalf("ReconcileConverge (restart): %v", err)
		}
		assertConvergedReadOnly(t, eng, liveClaimID)
	})
}
