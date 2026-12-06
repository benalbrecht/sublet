//go:build linux && podman && soak

package soak_test

import (
	"context"
	"fmt"
	"math/rand/v2"
	"sync"
	"sync/atomic"
)

// runContentionBurst fires 2-3 overlapping sublet operations concurrently against the same app
// to stress real flock / .alloc.lock serialization under live Podman + systemd.
func runContentionBurst(ctx context.Context, env *soakEnv, prober *liveProber, rng *rand.Rand, batch, seq int, app string, st *appTracker) {
	// Exercise concurrent rm --purge-data, maintenance on/off, and stop/start vs deploy/secret
	// on non-soak-a apps to stress apps/.locks/<app>.lock + Store.FinalizePurge + lifecycle
	// transitions under real Podman/systemd/Traefik load while preserving soak-a's /data volume
	// marker and strict live availability.
	secondOp := burstOpSecretSet
	thirdOp := burstOpPrune
	if app != "soak-a" {
		switch rng.IntN(10) {
		case 0, 1:
			thirdOp = burstOpPurge
			if rng.IntN(2) == 0 {
				if rng.IntN(2) == 0 {
					secondOp = burstOpMaintenanceOn
				} else {
					secondOp = burstOpStop
				}
			}
		case 2, 3:
			thirdOp = burstOpMaintenanceOn
		case 4, 5:
			thirdOp = burstOpStop
		case 6, 7:
			thirdOp = burstOpDeploy
		default:
			thirdOp = burstOpPrune
		}
	} else if rng.IntN(2) == 0 {
		thirdOp = burstOpDeploy
	}
	runContentionBurstWithOps(ctx, env, prober, batch, seq, app, st, secondOp, thirdOp)
}

func runContentionBurstWithOp(ctx context.Context, env *soakEnv, prober *liveProber, batch, seq int, app string, st *appTracker, thirdOp burstOpKind) {
	runContentionBurstWithOps(ctx, env, prober, batch, seq, app, st, burstOpSecretSet, thirdOp)
}

func runContentionBurstWithOps(ctx context.Context, env *soakEnv, prober *liveProber, batch, seq int, app string, st *appTracker, secondOp, thirdOp burstOpKind) {
	env.metrics.ContentionBursts.Add(1)
	prober.SetStrictHTTP(app, false)
	env.logAction("op: contention burst on %s (seq=%d, second=%s, third=%s)", app, seq, secondOp, thirdOp)

	sentinel := fmt.Sprintf("SOAK_SENTINEL_CONC_%d", seq)
	env.trackSentinel(sentinel)

	raw1 := renderManifest(manifestOpts{App: app, Version: fmt.Sprintf("c%da", seq), Strategy: "blue-green", WithVolume: app == "soak-a"})
	raw2 := renderManifest(manifestOpts{App: app, Version: fmt.Sprintf("c%db", seq), Strategy: "blue-green", WithVolume: app == "soak-a"})

	apps := []string{app}
	priorClear := env.linWriters.reconcileBeforeBurst(apps, true, func() bool {
		return env.probeSubletWritersDead(ctx)
	})
	var initSnap burstSnapshot
	if priorClear {
		initSnap = env.captureBurstSnapshot(ctx, apps, false)
	}

	appDomains := []string{app + ".sublet.test"}
	var opsMu sync.Mutex
	var burstOps []burstOpRecord
	recordOp := func(rec burstOpRecord) {
		opsMu.Lock()
		burstOps = append(burstOps, rec)
		opsMu.Unlock()
	}

	runClientOp := func(clientID int, kind burstOpKind) {
		switch kind {
		case burstOpSecretSet:
			recordOp(env.runBurstSecretSet(ctx, batch, clientID, app, "API_KEY", sentinel))
		case burstOpPurge:
			recordOp(env.runBurstPurge(ctx, batch, clientID, app))
		case burstOpDeploy:
			recordOp(env.runBurstDeploy(ctx, batch, clientID, app, raw2, appDomains, env.fixtures.imageV2, fmt.Sprintf("c%db", seq)))
		case burstOpMaintenanceOn:
			recordOp(env.runBurstLifecycle(ctx, batch, clientID, app, burstOpMaintenanceOn))
			recordOp(env.runBurstLifecycle(ctx, batch, clientID, app, burstOpMaintenanceOff))
		case burstOpStop:
			recordOp(env.runBurstLifecycle(ctx, batch, clientID, app, burstOpStop))
			recordOp(env.runBurstLifecycle(ctx, batch, clientID, app, burstOpStart))
		default:
			recordOp(env.runBurstPrune(ctx, batch, clientID, app))
		}
	}

	var wg sync.WaitGroup
	wg.Go(func() {
		recordOp(env.runBurstDeploy(ctx, batch, 0, app, raw1, appDomains, env.fixtures.imageV1, fmt.Sprintf("c%da", seq)))
	})
	wg.Go(func() {
		runClientOp(1, secondOp)
	})
	wg.Go(func() {
		runClientOp(2, thirdOp)
	})
	wg.Wait()

	// Check linearizability on read-only snapshots BEFORE reconcileAppTracker.
	env.finishBurstLinearizability(ctx, batch, fmt.Sprintf("contention(%s,seq=%d)", app, seq), apps, priorClear, initSnap, burstOps)

	// After concurrent operations settle, reconcile local tracker with actual meta.toml,
	// release manifests, and live GET / body, then verify invariants.
	reconcileAppTracker(ctx, env, app, st, sentinel)
	env.checkAppConsistency(ctx, batch, app)
	if st.isLive() {
		wantBody := st.expectedBody()
		if err := checkTraefikBody(ctx, app+".sublet.test", wantBody); err != nil {
			env.recordFailure(batch, "contention_body_settle", "post-contention immediate Traefik check for %s failed: %v", app, err)
			prober.SetStrictHTTP(app, false)
		} else {
			prober.SetStrictHTTPBodies(app, wantBody)
		}
	}
}

// runCrossAppContentionBurst fires concurrent deploy, rm --purge-data, secret set --stdin,
// and _prune operations across distinct sibling apps in parallel to genuinely contend on
// .alloc.lock, UID-slice allocation, loopback port allocation, and domain claims, including
// an intentional duplicate-domain race where at most one app may succeed.
func runCrossAppContentionBurst(ctx context.Context, env *soakEnv, prober *liveProber, rng *rand.Rand, batch, seq int, states map[string]*appTracker) {
	env.metrics.CrossAppBursts.Add(1)

	// Keep soak-a untouched so its live strict HTTP + body prober continues asserting
	// zero cross-app route interference while sibling apps contend in parallel.
	peers := []string{"soak-a-v2", "soak-b", "soak-c"}
	for _, p := range peers {
		prober.SetStrictHTTP(p, false)
	}

	raceDomain := fmt.Sprintf("soak-race-%d.sublet.test", seq)
	sentinelA2 := fmt.Sprintf("SOAK_SENTINEL_XA2_%d", seq)
	sentinelB := fmt.Sprintf("SOAK_SENTINEL_XB_%d", seq)
	env.trackSentinel(sentinelA2)
	env.trackSentinel(sentinelB)
	env.logAction("op: cross-app contention burst (seq=%d race_domain=%s)", seq, raceDomain)

	rawB := renderManifest(manifestOpts{
		App:          "soak-b",
		ExtraDomains: []string{raceDomain},
		Version:      fmt.Sprintf("xb%d", seq),
		Strategy:     "blue-green",
	})
	rawC := renderManifest(manifestOpts{
		App:          "soak-c",
		ExtraDomains: []string{raceDomain},
		Version:      fmt.Sprintf("xc%d", seq),
		Strategy:     "blue-green",
	})
	rawA2 := renderManifest(manifestOpts{
		App:      "soak-a-v2",
		Version:  fmt.Sprintf("xa2-%d", seq),
		Strategy: "blue-green",
	})

	purgeA2 := states["soak-a-v2"].deployed && rng.IntN(2) == 0
	doSecretB := rng.IntN(2) == 0

	priorClear := env.linWriters.reconcileBeforeBurst(peers, true, func() bool {
		return env.probeSubletWritersDead(ctx)
	})
	var initSnap burstSnapshot
	if priorClear {
		initSnap = env.captureBurstSnapshot(ctx, peers, false)
	}

	var opsMu sync.Mutex
	var burstOps []burstOpRecord
	recordOp := func(rec burstOpRecord) {
		opsMu.Lock()
		burstOps = append(burstOps, rec)
		opsMu.Unlock()
	}

	var bOK, cOK atomic.Bool
	var wg sync.WaitGroup
	wg.Go(func() {
		rec := env.runBurstDeploy(ctx, batch, 0, "soak-b", rawB, []string{"soak-b.sublet.test", raceDomain}, env.fixtures.imageV1, fmt.Sprintf("xb%d", seq))
		if rec.Run.Err == nil {
			bOK.Store(true)
		}
		recordOp(rec)
	})
	wg.Go(func() {
		rec := env.runBurstDeploy(ctx, batch, 1, "soak-c", rawC, []string{"soak-c.sublet.test", raceDomain}, env.fixtures.imageV2, fmt.Sprintf("xc%d", seq))
		if rec.Run.Err == nil {
			cOK.Store(true)
		}
		recordOp(rec)
	})
	wg.Go(func() {
		if purgeA2 {
			recordOp(env.runBurstPurge(ctx, batch, 2, "soak-a-v2"))
		} else {
			recordOp(env.runBurstSecretSet(ctx, batch, 2, "soak-a-v2", "API_KEY", sentinelA2))
			recordOp(env.runBurstDeploy(ctx, batch, 2, "soak-a-v2", rawA2, []string{"soak-a-v2.sublet.test"}, env.fixtures.imageV1, fmt.Sprintf("xa2%d", seq)))
		}
	})
	wg.Go(func() {
		if doSecretB {
			recordOp(env.runBurstSecretSet(ctx, batch, 3, "soak-b", "API_KEY", sentinelB))
		} else {
			recordOp(env.runBurstPrune(ctx, batch, 3, "soak-b"))
		}
	})
	wg.Wait()

	// Check linearizability on read-only snapshots BEFORE reconcileAppTracker.
	env.finishBurstLinearizability(ctx, batch, fmt.Sprintf("cross_app(seq=%d)", seq), peers, priorClear, initSnap, burstOps)

	if bOK.Load() && cOK.Load() {
		env.recordFailure(batch, "cross_app_dup_domain_race",
			"both soak-b and soak-c succeeded claiming duplicate domain %s concurrently", raceDomain)
	}

	hints := map[string]string{
		"soak-a-v2": sentinelA2,
		"soak-b":    sentinelB,
		"soak-c":    "",
	}
	for _, p := range peers {
		hint := ""
		if p == "soak-a-v2" && !purgeA2 {
			hint = hints[p]
		} else if p == "soak-b" && doSecretB {
			hint = hints[p]
		}
		reconcileAppTracker(ctx, env, p, states[p], hint)
		env.checkAppConsistency(ctx, batch, p)
		if states[p].isLive() {
			wantBody := states[p].expectedBody()
			if err := checkTraefikBody(ctx, p+".sublet.test", wantBody); err != nil {
				env.recordFailure(batch, "cross_app_body_settle", "post-cross-app immediate Traefik check for %s failed: %v", p, err)
				prober.SetStrictHTTP(p, false)
			} else {
				prober.SetStrictHTTPBodies(p, wantBody)
			}
		}
	}
	env.checkCrossAppInvariants(ctx, batch, env.allManagedApps())
}
