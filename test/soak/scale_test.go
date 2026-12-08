//go:build linux && podman && soak

package soak_test

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/benalbrecht/sublet/internal/state"
)

// TestSoakScale deploys N live apps (gated on SOAK_SCALE_APPS, default 0; 25-50 in scale soak)
// in a bounded worker pool to stress Traefik apps.d/ reload accuracy under concurrent publishRoute,
// sublet status latency with N units, full user@<runtime_uid>.service restart convergence across
// both pasta and bridge/addon Quadlets, sublet-stats RSS bounds, and parallel rm --purge-data cleanup.
func TestSoakScale(t *testing.T) {
	if soakDrainRequested() {
		t.Skip("drain requested before test start")
	}
	nApps := envInt("SOAK_SCALE_APPS", 0)
	if nApps <= 0 {
		t.Skip("SOAK_SCALE_APPS<=0; skipping Phase 6 scale soak test")
	}
	scaleDur := envDuration("SOAK_SCALE_DURATION", 0)

	const workers = 4
	seed := envSeed()
	apps := make([]string, nApps)
	addonApps := make(map[string]bool)
	for i := range nApps {
		name := fmt.Sprintf("soak-sc-%02d", i+1)
		apps[i] = name
		if (i+1)%5 == 0 {
			addonApps[name] = true
		}
	}

	env := newSoakEnv(t, "scale", seed, apps, "")
	env.forceCleanupAll()
	ctx := t.Context()
	fix, err := env.buildFixtures(ctx)
	if err != nil {
		t.Fatalf("buildFixtures: %v", err)
	}
	env.fixtures = fix

	hasO11y := env.hasO11y

	start := time.Now()
	var deadline time.Time
	if scaleDur > 0 {
		deadline = start.Add(scaleDur)
	}

	rounds := 0
	for round := 1; ctx.Err() == nil && !soakDrainRequested(); round++ {
		if round > 1 && (scaleDur <= 0 || !time.Now().Before(deadline)) {
			break
		}
		rounds = round
		env.metrics.Batches.Store(int64(round))
		env.logAction("=== SCALE ROUND %d START (n_apps=%d) ===", round, nApps)
		runScaleRound(ctx, t, env, round, workers, apps, addonApps, hasO11y)
	}

	elapsed := time.Since(start)
	env.printSummary(elapsed, nil)
	env.appendHistory("scale", elapsed, int64(rounds), int64(rounds*nApps), nil, 0)
}

func runScaleRound(
	ctx context.Context,
	t *testing.T,
	env *soakEnv,
	round, workers int,
	apps []string,
	addonApps map[string]bool,
	hasO11y bool,
) {
	t.Helper()
	nApps := len(apps)
	expectedBody := make(map[string]string, nApps)
	for i, name := range apps {
		expectedBody[name] = fmt.Sprintf("r%d-scv1-%02d:%s", round, i+1, secretHash(""))
	}

	// 1. Deploy wave 1: N apps in a bounded worker pool (assert 0 deploy errors under concurrent publishRoute).
	wave1Start := time.Now()
	runBoundedPool(ctx, workers, nApps, func(i int) {
		app := apps[i]
		ver := fmt.Sprintf("r%d-scv1-%02d", round, i+1)
		opts := manifestOpts{
			App:          app,
			Version:      ver,
			Strategy:     "blue-green",
			AutoRollback: true,
		}
		if addonApps[app] {
			opts.WithAddonImg = env.fixtures.imageV1
			opts.WithO11y = hasO11y
		}
		raw := renderManifest(opts)
		env.metrics.OpsTotal.Add(1)
		env.metrics.Deploys.Add(1)
		if _, stderr, dErr := env.runAs(ctx, "sublet-runtime", raw,
			env.subletBin, "_server", "deploy", "--app", app, "--local", "--image", env.fixtures.imageV1, "--git-sha", ver); dErr != nil {
			env.recordFailure(round, "scale_deploy_v1", "deploy v1 for %s failed: %v (%s)", app, dErr, stderr)
		}
	})
	wave1Dur := time.Since(wave1Start)
	t.Logf("Scale round %d wave 1: deployed %d apps (%d with addons) in %s (avg %s/app)",
		round, nApps, len(addonApps), wave1Dur.Round(time.Millisecond), (wave1Dur / time.Duration(nApps)).Round(time.Millisecond))

	// Verify all N hosts answer 200 OK with exact expected body through Traefik + cross-app invariants.
	verifyAllScaleBodies(ctx, env, round, apps, expectedBody, 15*time.Second)
	verifyScaleAddons(ctx, env, round, addonApps, hasO11y)
	env.checkCrossAppInvariants(ctx, round, apps)

	if !soakDrainRequested() {
		// 2. Rolling wave 2: blue-green redeploy half the apps to v2 to verify zero stale routes under N-app load.
		wave2Start := time.Now()
		half := max(nApps/2, 1)
		runBoundedPool(ctx, workers, half, func(i int) {
			app := apps[i]
			ver := fmt.Sprintf("r%d-scv2-%02d", round, i+1)
			opts := manifestOpts{
				App:          app,
				Version:      ver,
				Strategy:     "blue-green",
				AutoRollback: true,
			}
			if addonApps[app] {
				opts.WithAddonImg = env.fixtures.imageV1
				opts.WithO11y = hasO11y
			}
			raw := renderManifest(opts)
			env.metrics.OpsTotal.Add(1)
			env.metrics.Deploys.Add(1)
			if _, stderr, dErr := env.runAs(ctx, "sublet-runtime", raw,
				env.subletBin, "_server", "deploy", "--app", app, "--local", "--image", env.fixtures.imageV2, "--git-sha", ver); dErr != nil {
				env.recordFailure(round, "scale_deploy_v2", "deploy v2 for %s failed: %v (%s)", app, dErr, stderr)
			}
		})
		for i := range half {
			expectedBody[apps[i]] = fmt.Sprintf("r%d-scv2-%02d:%s", round, i+1, secretHash(""))
		}
		t.Logf("Scale round %d wave 2: blue-green redeployed %d apps to v2 in %s", round, half, time.Since(wave2Start).Round(time.Millisecond))
		verifyAllScaleBodies(ctx, env, round, apps, expectedBody, 15*time.Second)
		env.checkCrossAppInvariants(ctx, round, apps)

		// 3. Measure `sublet status` latency with N live units + verify zero drift + sublet-stats RSS at peak load.
		checkScaleStatusAndRSS(ctx, t, env, round, apps)
	}

	if !soakDrainRequested() {
		// 4. Restart user@<runtime_uid>.service with all N Quadlets active and verify 100% convergence.
		checkScaleUserManagerRestart(ctx, t, env, round, apps, addonApps, expectedBody, hasO11y)
	}

	// 5. Full parallel `rm --purge-data` teardown + zero-leak sweep across all N apps.
	rmStart := time.Now()
	runBoundedPool(ctx, workers, nApps, func(i int) {
		app := apps[i]
		env.metrics.Removes.Add(1)
		if _, stderr, rErr := env.runAs(ctx, "sublet-runtime", "", env.subletBin, "rm", "--purge-data", "--yes", app); rErr != nil {
			env.recordFailure(round, "scale_rm", "rm --purge-data %s failed: %v (%s)", app, rErr, stderr)
		}
		_, _, _ = env.runAs(ctx, "root", "", "rm", "-rf", "/var/lib/sublet/telemetry/apps/"+app)
	})
	t.Logf("Scale round %d teardown: removed %d apps in %s", round, nApps, time.Since(rmStart).Round(time.Millisecond))
	beforeLeaks := env.failureCount()
	env.checkZeroLeaks(ctx, round, apps)
	if env.failureCount() > beforeLeaks {
		env.cleanupApps(apps)
	}
}

func checkScaleStatusAndRSS(ctx context.Context, t *testing.T, env *soakEnv, round int, apps []string) {
	t.Helper()
	nApps := len(apps)
	statusStart := time.Now()
	statusOut, statusErrOut, statusErr := env.runAs(ctx, "sublet-runtime", "", env.subletBin, "status")
	statusDur := time.Since(statusStart)
	if statusErr != nil {
		env.recordFailure(round, "scale_status_err", "sublet status failed with %d apps: %v (%s)", nApps, statusErr, statusErrOut)
	} else {
		t.Logf("Scale round %d status latency (%d live apps): %s", round, nApps, statusDur.Round(time.Millisecond))
		if statusDur > 10*time.Second {
			env.recordFailure(round, "scale_status_slow", "sublet status took %s (>10s) with %d apps", statusDur, nApps)
		}
		for _, app := range apps {
			if !strings.Contains(statusOut, app) {
				env.recordFailure(round, "scale_status_missing", "sublet status output missing app %s", app)
			}
		}
	}
	env.checkStatusNoDrift(ctx, round, apps)
	env.checkStatsHealth(ctx, round)
	env.checkStatsIngestionAndSSE(ctx, round)
	t.Logf("Scale round %d peak sublet-stats RSS (%d live apps): %d KB", round, nApps, env.metrics.PeakStatsRSSKB.Load())
}

func checkScaleUserManagerRestart(
	ctx context.Context,
	t *testing.T,
	env *soakEnv,
	round int,
	apps []string,
	addonApps map[string]bool,
	expectedBody map[string]string,
	hasO11y bool,
) {
	t.Helper()
	nApps := len(apps)
	uidOut, _, uidErr := env.runAs(ctx, "root", "", "id", "-u", "sublet-runtime")
	if uidErr != nil || strings.TrimSpace(uidOut) == "" {
		return
	}
	userSvc := "user@" + strings.TrimSpace(uidOut) + ".service"
	env.metrics.NemesisUserMgr.Add(1)
	env.logAction("scale: systemctl restart %s with %d active apps", userSvc, nApps)
	restartStart := time.Now()
	if _, stderr, rErr := env.runAs(ctx, "root", "", "systemctl", "restart", userSvc); rErr != nil {
		env.recordFailure(round, "scale_usermgr_restart", "systemctl restart %s failed: %v (%s)", userSvc, rErr, stderr)
		return
	}
	convergeTimeout := max(45*time.Second, time.Duration(nApps)*2*time.Second)
	if cErr := waitBootConvergeSucceeded(ctx, env, convergeTimeout); cErr != nil {
		env.recordFailure(round, "scale_boot_converge", "sublet-boot-converge.service did not succeed after %s restart at scale: %v", userSvc, cErr)
	}
	verifyAllScaleBodies(ctx, env, round, apps, expectedBody, convergeTimeout)
	verifyScaleAddons(ctx, env, round, addonApps, hasO11y)
	verifyScaleNetNSParity(ctx, env, round, addonApps)
	t.Logf("Scale round %d %s restart -> 100%% convergence (%d apps, %d addons) in %s",
		round, userSvc, nApps, len(addonApps), time.Since(restartStart).Round(time.Millisecond))
	env.checkStatusNoDrift(ctx, round, apps)
	if out, stderr, dErr := env.runAs(ctx, "root", "", "sublet", "doctor", "--probe"); dErr != nil {
		env.recordFailure(round, "scale_doctor", "sublet doctor --probe failed after %s restart at scale: %v (%s %s)", userSvc, dErr, out, stderr)
	}
}

func runBoundedPool(ctx context.Context, workers, total int, fn func(i int)) {
	ch := make(chan int, total)
	for i := range total {
		ch <- i
	}
	close(ch)

	var wg sync.WaitGroup
	for range min(workers, max(total, 1)) {
		wg.Go(func() {
			for idx := range ch {
				if ctx.Err() != nil {
					return
				}
				fn(idx)
			}
		})
	}
	wg.Wait()
}

func verifyAllScaleBodies(ctx context.Context, env *soakEnv, batch int, apps []string, want map[string]string, timeout time.Duration) {
	runBoundedPool(ctx, 8, len(apps), func(i int) {
		app := apps[i]
		body := want[app]
		if err := waitTraefikBody(ctx, app+".sublet.test", body, timeout); err != nil {
			env.recordFailure(batch, "scale_route_body", "app %s failed Traefik body check (want %q): %v", app, body, err)
			return
		}
		env.metrics.BodyAssertions.Add(1)
	})
}

func verifyScaleAddons(ctx context.Context, env *soakEnv, batch int, addonApps map[string]bool, hasO11y bool) {
	for app := range addonApps {
		meta, pres, err := env.readMeta(ctx, app)
		activePort := soakActivePort(meta)
		if err != nil || pres != PresencePresent || activePort < state.MinAppPort {
			env.recordFailure(batch, "scale_addon_meta", "cannot read active port for addon app %s: presence=%s err=%v", app, pres, err)
			continue
		}
		if _, err := pollAddonEndpoint(ctx, activePort, 15*time.Second); err != nil {
			env.recordFailure(batch, "scale_addon_dns", "addon check failed for %s: %v", app, err)
		} else {
			env.metrics.AddonChecks.Add(1)
		}
		if hasO11y {
			if err := pollLocalEndpoint(ctx, activePort, "/otlp-emit", "OTLP_OK", 15*time.Second); err != nil {
				env.recordFailure(batch, "scale_o11y_emit", "o11y /otlp-emit failed for %s: %v", app, err)
			} else {
				env.metrics.O11yChecks.Add(1)
			}
		}
	}
}

func verifyScaleNetNSParity(ctx context.Context, env *soakEnv, batch int, addonApps map[string]bool) {
	for app := range addonApps {
		meta, pres, err := env.readMeta(ctx, app)
		if err != nil || pres != PresencePresent || meta.ActiveSlot == "" || meta.ActiveReleaseID == "" {
			continue
		}
		m, err := env.readReleaseManifest(ctx, app, meta.ActiveReleaseID)
		if err != nil {
			continue
		}
		hasEgress := env.appHasHostEgress(ctx, app)
		env.checkAppNetNSParity(ctx, batch, app, meta.ActiveSlot, m, hasEgress)
	}
}

func TestAddonRecoveryProbe(t *testing.T) {
	t.Parallel()
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/stalled" {
			<-r.Context().Done()
			return
		}
		switch attempts.Add(1) {
		case 1:
			w.WriteHeader(http.StatusBadGateway)
			fmt.Fprint(w, "ADDON_OK:e3b0c44298fc1c14:none")
		case 2:
			fmt.Fprint(w, "not the addon")
		default:
			fmt.Fprint(w, "ADDON_OK:e3b0c44298fc1c14:none")
		}
	}))
	defer srv.Close()
	port := srv.Listener.Addr().(*net.TCPAddr).Port
	if body, err := pollAddonEndpoint(t.Context(), port, 3*time.Second); err != nil || attempts.Load() != 3 || body != "ADDON_OK:e3b0c44298fc1c14:none" {
		t.Fatalf("addon recovery: attempts=%d body=%q err=%v", attempts.Load(), body, err)
	}
	start := time.Now()
	err := pollLocalEndpoint(t.Context(), port, "/stalled", "ADDON_OK", 100*time.Millisecond)
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > time.Second {
		t.Fatalf("stalled probe: elapsed=%s err=%v", time.Since(start), err)
	}
	start = time.Now()
	_, err = pollAddonEndpoint(t.Context(), port, 100*time.Millisecond)
	if err != nil {
		// Port serves /addon immediately; verify stalled path via pollLocalEndpointMatch.
		t.Fatalf("immediate addon probe failed: %v", err)
	}
	_, err = pollLocalEndpointMatch(t.Context(), port, "/stalled", 100*time.Millisecond, func(got string) bool { return strings.HasPrefix(got, "ADDON_OK:") })
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > time.Second {
		t.Fatalf("stalled match probe: elapsed=%s err=%v", time.Since(start), err)
	}
}
