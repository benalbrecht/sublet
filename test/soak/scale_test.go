//go:build linux && podman && soak

package soak_test

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestSoakScale deploys N live apps (gated on SOAK_SCALE_APPS, default 0; 25-50 in scale soak)
// in a bounded worker pool to stress Traefik apps.d/ reload accuracy under concurrent publishRoute,
// sublet status latency with N units, full user@<runtime_uid>.service restart convergence across
// both pasta and bridge/addon Quadlets, sublet-stats RSS bounds, and parallel rm --purge-data cleanup.
func TestSoakScale(t *testing.T) {
	nApps := envInt("SOAK_SCALE_APPS", 0)
	if nApps <= 0 {
		t.Skip("SOAK_SCALE_APPS<=0; skipping Phase 6 scale soak test")
	}

	const workers = 4
	seed := envSeed()
	apps := make([]string, nApps)
	addonApps := make(map[string]bool)
	expectedBody := make(map[string]string, nApps)
	for i := range nApps {
		name := fmt.Sprintf("soak-sc-%02d", i+1)
		apps[i] = name
		if (i+1)%5 == 0 {
			addonApps[name] = true
		}
		expectedBody[name] = fmt.Sprintf("scv1-%02d:%s", i+1, secretHash(""))
	}

	env := newSoakEnv(t, "scale", seed, apps, "")
	env.forceCleanupAll()
	ctx := t.Context()
	fix, err := env.buildFixtures(ctx)
	if err != nil {
		t.Fatalf("buildFixtures: %v", err)
	}
	env.fixtures = fix

	o11yOut, _, _ := env.runAs(ctx, "root", "", "bash", "-c", `test -S /run/sublet-o11y/otlp.sock && echo yes || true`)
	hasO11y := strings.TrimSpace(o11yOut) == "yes"

	start := time.Now()

	// 1. Deploy wave 1: N apps in a bounded worker pool (assert 0 deploy errors under concurrent publishRoute).
	wave1Start := time.Now()
	runBoundedPool(ctx, workers, len(apps), func(i int) {
		app := apps[i]
		ver := fmt.Sprintf("scv1-%02d", i+1)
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
			env.recordFailure(1, "scale_deploy_v1", "deploy v1 for %s failed: %v (%s)", app, dErr, stderr)
		}
	})
	wave1Dur := time.Since(wave1Start)
	t.Logf("Scale wave 1: deployed %d apps (%d with addons) in %s (avg %s/app)",
		nApps, len(addonApps), wave1Dur.Round(time.Millisecond), (wave1Dur / time.Duration(nApps)).Round(time.Millisecond))

	// Verify all N hosts answer 200 OK with exact expected body through Traefik + cross-app invariants.
	verifyAllScaleBodies(ctx, env, 1, apps, expectedBody, 15*time.Second)
	verifyScaleAddons(ctx, env, 1, addonApps, hasO11y)
	env.checkCrossAppInvariants(ctx, 1, apps)

	// 2. Rolling wave 2: blue-green redeploy half the apps to v2 to verify zero stale routes under N-app load.
	wave2Start := time.Now()
	half := max(nApps/2, 1)
	runBoundedPool(ctx, workers, half, func(i int) {
		app := apps[i]
		ver := fmt.Sprintf("scv2-%02d", i+1)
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
			env.recordFailure(2, "scale_deploy_v2", "deploy v2 for %s failed: %v (%s)", app, dErr, stderr)
		}
	})
	for i := range half {
		expectedBody[apps[i]] = fmt.Sprintf("scv2-%02d:%s", i+1, secretHash(""))
	}
	t.Logf("Scale wave 2: blue-green redeployed %d apps to v2 in %s", half, time.Since(wave2Start).Round(time.Millisecond))
	verifyAllScaleBodies(ctx, env, 2, apps, expectedBody, 15*time.Second)
	env.checkCrossAppInvariants(ctx, 2, apps)

	// 3. Measure `sublet status` latency with N live units + verify zero drift + sublet-stats RSS at peak load.
	statusStart := time.Now()
	statusOut, statusErrOut, statusErr := env.runAs(ctx, "sublet-runtime", "", env.subletBin, "status")
	statusDur := time.Since(statusStart)
	if statusErr != nil {
		env.recordFailure(2, "scale_status_err", "sublet status failed with %d apps: %v (%s)", nApps, statusErr, statusErrOut)
	} else {
		t.Logf("Scale status latency (%d live apps): %s", nApps, statusDur.Round(time.Millisecond))
		if statusDur > 10*time.Second {
			env.recordFailure(2, "scale_status_slow", "sublet status took %s (>10s) with %d apps", statusDur, nApps)
		}
		for _, app := range apps {
			if !strings.Contains(statusOut, app) {
				env.recordFailure(2, "scale_status_missing", "sublet status output missing app %s", app)
			}
		}
	}
	env.checkStatusNoDrift(ctx, 2, apps)
	env.checkStatsHealth(ctx, 2)
	t.Logf("Scale peak sublet-stats RSS (%d live apps): %d KB", nApps, env.metrics.PeakStatsRSSKB.Load())

	// 4. Restart user@<runtime_uid>.service with all N Quadlets active and verify 100% convergence.
	uidOut, _, uidErr := env.runAs(ctx, "root", "", "id", "-u", "sublet-runtime")
	if uidErr == nil && strings.TrimSpace(uidOut) != "" {
		userSvc := "user@" + strings.TrimSpace(uidOut) + ".service"
		env.metrics.NemesisUserMgr.Add(1)
		env.logAction("scale: systemctl restart %s with %d active apps", userSvc, nApps)
		restartStart := time.Now()
		if _, stderr, rErr := env.runAs(ctx, "root", "", "systemctl", "restart", userSvc); rErr != nil {
			env.recordFailure(3, "scale_usermgr_restart", "systemctl restart %s failed: %v (%s)", userSvc, rErr, stderr)
		} else {
			convergeTimeout := max(45*time.Second, time.Duration(nApps)*2*time.Second)
			if cErr := waitBootConvergeSucceeded(ctx, env, convergeTimeout); cErr != nil {
				env.recordFailure(3, "scale_boot_converge", "sublet-boot-converge.service did not succeed after %s restart at scale: %v", userSvc, cErr)
			}
			verifyAllScaleBodies(ctx, env, 3, apps, expectedBody, convergeTimeout)
			verifyScaleAddons(ctx, env, 3, addonApps, hasO11y)
			t.Logf("Scale %s restart -> 100%% convergence (%d apps, %d addons) in %s",
				userSvc, nApps, len(addonApps), time.Since(restartStart).Round(time.Millisecond))
			env.checkStatusNoDrift(ctx, 3, apps)
			if out, stderr, dErr := env.runAs(ctx, "root", "", "sublet", "doctor", "--probe"); dErr != nil {
				env.recordFailure(3, "scale_doctor", "sublet doctor --probe failed after %s restart at scale: %v (%s %s)", userSvc, dErr, out, stderr)
			}
		}
	}

	// 5. Full parallel `rm --purge-data` teardown + zero-leak sweep across all N apps.
	rmStart := time.Now()
	runBoundedPool(ctx, workers, len(apps), func(i int) {
		app := apps[i]
		env.metrics.Removes.Add(1)
		if _, stderr, rErr := env.runAs(ctx, "sublet-runtime", "", env.subletBin, "rm", "--purge-data", app); rErr != nil {
			env.recordFailure(4, "scale_rm", "rm --purge-data %s failed: %v (%s)", app, rErr, stderr)
		}
		_, _, _ = env.runAs(ctx, "root", "", "rm", "-rf", "/var/lib/sublet/telemetry/apps/"+app)
	})
	t.Logf("Scale teardown: removed %d apps in %s", nApps, time.Since(rmStart).Round(time.Millisecond))
	env.checkZeroLeaks(ctx, 4, apps)

	elapsed := time.Since(start)
	env.printSummary(elapsed, nil)
	env.appendHistory("scale", elapsed, 4, int64(nApps), nil, 0)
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
		meta, ok, err := env.readMeta(ctx, app)
		if err != nil || !ok || meta.ActivePort() < 18000 {
			env.recordFailure(batch, "scale_addon_meta", "cannot read active port for addon app %s: ok=%v err=%v", app, ok, err)
			continue
		}
		if err := pollLocalEndpoint(ctx, meta.ActivePort(), "/addon", "ADDON_OK", 15*time.Second); err != nil {
			env.recordFailure(batch, "scale_addon_dns", "addon check failed for %s: %v", app, err)
		} else {
			env.metrics.AddonChecks.Add(1)
		}
		if hasO11y {
			if err := pollLocalEndpoint(ctx, meta.ActivePort(), "/otlp-emit", "OTLP_OK", 15*time.Second); err != nil {
				env.recordFailure(batch, "scale_o11y_emit", "o11y /otlp-emit failed for %s: %v", app, err)
			}
		}
	}
}

func pollLocalEndpoint(ctx context.Context, port int, path, wantBody string, timeout time.Duration) error {
	client := &http.Client{Timeout: 5 * time.Second}
	var lastErr error
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d%s", port, path), nil)
		resp, rErr := client.Do(req)
		if rErr == nil {
			var buf [64]byte
			n, _ := resp.Body.Read(buf[:])
			_ = resp.Body.Close()
			got := strings.TrimSpace(string(buf[:n]))
			if resp.StatusCode == http.StatusOK && got == wantBody {
				return nil
			}
			lastErr = fmt.Errorf("status=%d body=%q", resp.StatusCode, got)
		} else {
			lastErr = rErr
		}
		time.Sleep(250 * time.Millisecond)
	}
	return lastErr
}
