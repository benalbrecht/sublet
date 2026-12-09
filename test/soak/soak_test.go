//go:build linux && podman && soak

package soak_test

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"fmt"
	"maps"
	"math/rand/v2"
	"net/http"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/benalbrecht/sublet/internal/deploy"
	"github.com/benalbrecht/sublet/internal/quadlet"
	"github.com/benalbrecht/sublet/internal/state"
)

func TestSoakChaosDuration(t *testing.T) {
	if soakDrainRequested() {
		t.Skip("drain requested before test start")
	}
	duration := envDuration("SOAK_DURATION", 2*time.Minute)
	batchOps := envInt("SOAK_BATCH_OPS", 14)
	if batchOps < 4 {
		batchOps = 4
	}
	seed := envSeed()
	rng := rand.New(rand.NewPCG(uint64(seed), uint64(seed)^0x9e3779b97f4a7c15))

	soakApps := []string{"soak-a", "soak-a-v2", "soak-b", "soak-c"}
	const wsApp = "soak-ws"

	t.Logf("Starting timed chaos soak: duration=%s batch_ops=%d seed=%d", duration, batchOps, seed)

	env := newSoakEnv(t, "chaos", seed, soakApps, wsApp)
	env.forceCleanupAll()

	fx, err := env.buildFixtures(t.Context())
	if err != nil {
		t.Fatalf("build fixtures: %v", err)
	}
	env.fixtures = fx

	// Deploy untouched sibling WebSocket app once and verify it responds before starting prober.
	wsManifest := renderManifest(manifestOpts{App: wsApp, Version: "ws-v1", Strategy: "blue-green"})
	if _, stderr, err := env.runAs(t.Context(), "sublet-runtime", wsManifest,
		env.subletBin, "_server", "deploy", "--app", wsApp, "--local", "--image", fx.imageV1, "--git-sha", "wsv1"); err != nil {
		t.Fatalf("deploy sibling wsApp %s failed: %v (%s)", wsApp, err, stderr)
	}
	if err := checkTraefikStatus(t.Context(), wsApp+".sublet.test", http.StatusOK); err != nil {
		t.Fatalf("wsApp route not ready: %v", err)
	}
	env.baselineMount = env.countFuseMounts(t.Context())
	hostHasSwap := env.hostHasSwap()
	if hostHasSwap {
		t.Logf("Note: host has swap enabled (/proc/swaps); skipping OOM-kill fault gate")
	}

	prober := newLiveProber(env)
	prober.StartWithSwap(t.Context(), soakApps, wsApp, "soak-a")
	defer prober.Stop()

	vw := newVolWriter(env, "soak-a")
	vw.Start(t.Context())
	defer vw.Stop()

	asyncNem := newAsyncNemesisController(env, seed)
	defer asyncNem.StopBatch()
	nemesisBag := newShuffleBag(rng, 19)

	start := time.Now()
	deadline := start.Add(duration)
	seq := 0

	for batch := 1; time.Now().Before(deadline) && t.Context().Err() == nil && !soakDrainRequested(); batch++ {
		env.metrics.Batches.Store(int64(batch))
		env.logAction("=== BATCH %d START (remaining=%s) ===", batch, time.Until(deadline).Round(time.Second))
		vw.ResetBatch(batch)

		states := make(map[string]*appTracker, len(soakApps))
		for _, app := range soakApps {
			states[app] = newAppTracker()
			prober.SetStrictHTTP(app, false)
		}

		// Ensure soak-a has an initial healthy deploy with /data volume early in the batch
		// so blue-green cutovers, contention, and isolation checks always have rich state.
		seq++
		initVer := fmt.Sprintf("b%d-init", batch)
		initManifest := renderManifest(manifestOpts{
			App:        "soak-a",
			Version:    initVer,
			Strategy:   "blue-green",
			WithVolume: true,
		})
		if _, stderr, err := env.runAs(t.Context(), "sublet-runtime", initManifest,
			env.subletBin, "_server", "deploy", "--app", "soak-a", "--local", "--image", fx.imageV1, "--git-sha", fmt.Sprintf("b%di", batch)); err != nil {
			env.recordFailure(batch, "batch_init_deploy", "initial deploy soak-a failed: %v (%s)", err, stderr)
		} else {
			states["soak-a"].recordDeployOK(releaseExpectation{
				ver:        initVer,
				gitSHA:     fmt.Sprintf("b%di", batch),
				strategy:   "blue-green",
				withVolume: true,
			})
			wantBody := states["soak-a"].expectedBody()
			if err := checkTraefikBody(t.Context(), "soak-a.sublet.test", wantBody); err != nil {
				env.recordFailure(batch, "batch_init_body", "initial deploy soak-a immediate Traefik check failed: %v", err)
			} else {
				prober.SetStrictHTTPBodies("soak-a", wantBody)
				vw.SetEnabled(true)
			}
		}

		batchIgnoreSIGTERM := false
		asyncNem.StartBatch(t.Context())
		for step := 0; step < batchOps && time.Now().Before(deadline) && t.Context().Err() == nil && !soakDrainRequested(); step++ {
			env.metrics.OpsTotal.Add(1)
			app := soakApps[rng.IntN(len(soakApps))]
			st := states[app]

			roll := rng.IntN(100)
			switch {
			case roll < 24:
				// Deploy (blue-green, recreate, auto_rollback, occasional fault or full builder rebuild)
				seq++
				runChaosDeploy(t.Context(), env, prober, rng, batch, seq, app, st)
			case roll < 32:
				// Redeploy active release (clean or with staged secret pickup)
				seq++
				runChaosRedeploy(t.Context(), env, prober, rng, batch, seq, app, st, states)
			case roll < 41:
				// Phase 4.1: misbehaving apps (BOOT_DELAY, EXIT_ON_BOOT, OOM-kill, GET /crash, IGNORE_SIGTERM)
				seq++
				runChaosMisbehavingApp(t.Context(), env, prober, rng, batch, seq, app, st, states, hostHasSwap, &batchIgnoreSIGTERM)
			case roll < 47:
				// Phase 4.2: offline build diversity (multi-stage, ~24MB multi-layer, deterministic failing build)
				seq++
				runChaosBuildVariant(t.Context(), env, prober, rng, batch, seq, app, st)
			case roll < 55:
				// Secret set / import / unset with tracked sentinel
				seq++
				runChaosSecret(t.Context(), env, rng, batch, seq, app, st)
			case roll < 63:
				// Rollback
				runChaosRollback(t.Context(), env, prober, batch, app, st)
			case roll < 69:
				// Maintenance on / off
				runChaosMaintenance(t.Context(), env, prober, rng, batch, app, st)
			case roll < 75:
				// Stop / Start
				runChaosStopStart(t.Context(), env, prober, rng, batch, app, st)
			case roll < 80:
				// Runtime or builder prune
				if rng.IntN(4) == 0 {
					env.metrics.BuilderPrunes.Add(1)
					env.logAction("op: _prune --role builder")
					if _, stderr, err := env.runAs(t.Context(), "sublet-builder", "", env.subletBin, "_prune", "--role", "builder"); err != nil {
						env.recordFailure(batch, "builder_prune_err", "_prune builder failed: %v (%s)", err, stderr)
					}
				} else {
					env.metrics.Prunes.Add(1)
					env.logAction("op: _prune --role runtime")
					if _, stderr, err := env.runAs(t.Context(), "sublet-runtime", "", env.subletBin, "_prune", "--role", "runtime"); err != nil {
						env.recordFailure(batch, "prune_err", "_prune runtime failed: %v (%s)", err, stderr)
					}
				}
			case roll < 86:
				// Same-app concurrent contention burst (2-3 overlapping commands, including occasional rm --purge-data)
				seq++
				runContentionBurst(t.Context(), env, prober, rng, batch, seq, app, st)
			case roll < 89:
				// Cross-app concurrent contention burst across sibling apps + duplicate-domain race
				seq++
				runCrossAppContentionBurst(t.Context(), env, prober, rng, batch, seq, states)
			default:
				// Foreground nemesis fault injection + recovery check (pause async host nemeses so
				// conflicting host mutations like user@<uid> restart vs async daemon-reload never race).
				seq++
				resumeAsync := asyncNem.PauseForeground()
				runNemesisFault(t.Context(), env, prober, rng, nemesisBag, batch, seq, app, st, states)
				resumeAsync()
			}
			// Keep continuous volume writer strictly gated on soak-a being live with /data volume.
			soakASt := states["soak-a"]
			vw.SetEnabled(soakASt.isLive() && soakASt.withVolume)
		}

		// Drain any in-flight async host nemesis cleanly without canceling its command context.
		asyncNem.StopBatch()

		// Synchronously disable and drain any in-flight volume write before end-of-batch checks & teardown.
		ackedVolWrites := vw.Drain()

		// End-of-batch checkers (always run even if ops failed).
		for _, app := range soakApps {
			prober.SetStrictHTTP(app, false)
			env.checkAppConsistency(t.Context(), batch, app)
			env.checkReleasesParity(t.Context(), batch, app, states[app], false)
		}
		env.checkStatusNoDrift(t.Context(), batch, soakApps)
		env.checkCrossAppInvariants(t.Context(), batch, env.allManagedApps())
		env.checkNoSecretLeaks(t.Context(), batch)

		// Guarantee soak-a is live with /data volume for Tier 3 isolation & durability checks under churn.
		soakA := states["soak-a"]
		if !soakA.deployed || soakA.stopped || soakA.failed || !soakA.withVolume {
			seq++
			isoVer := fmt.Sprintf("b%d-iso", batch)
			isoManifest := renderManifest(manifestOpts{
				App:              "soak-a",
				Version:          isoVer,
				Strategy:         "blue-green",
				WithAPIKeySecret: soakA.pendingHasAPIKey,
				WithVolume:       true,
			})
			if _, stderr, err := env.runAs(t.Context(), "sublet-runtime", isoManifest,
				env.subletBin, "_server", "deploy", "--app", "soak-a", "--local", "--image", fx.imageV1, "--git-sha", fmt.Sprintf("b%diso", batch)); err != nil {
				env.recordFailure(batch, "iso_prep_deploy", "end-of-batch isolation prep deploy for soak-a failed: %v (%s)", err, stderr)
			} else {
				soakA.recordDeployOK(releaseExpectation{
					ver:              isoVer,
					gitSHA:           fmt.Sprintf("b%diso", batch),
					strategy:         "blue-green",
					withAPIKeySecret: soakA.pendingHasAPIKey,
					withVolume:       true,
				})
			}
		}
		env.checkVolumeDurability(t.Context(), batch, "soak-a", fmt.Sprintf("init-b%d-init", batch))
		env.checkVolLogDurability(t.Context(), batch, "soak-a", ackedVolWrites)
		env.checkIsolationUnderChurn(t.Context(), batch, "soak-a")
		env.checkSecurityBoundaries(t.Context(), batch, "soak-a")
		if batch == 1 || batch%5 == 0 {
			env.checkAdversarialInputs(t.Context(), batch, "soak-a")
		}
		env.checkStatsHealth(t.Context(), batch)
		env.checkStatsIngestionAndSSE(t.Context(), batch)

		// Clean teardown of batch apps via normal `sublet rm --purge-data` -> verify zero leaks.
		for _, app := range soakApps {
			env.metrics.Removes.Add(1)
			env.logAction("teardown: rm --purge-data %s", app)
			if _, stderr, err := env.runAs(t.Context(), "sublet-runtime", "", env.subletBin, "rm", "--purge-data", "--yes", app); err != nil {
				// Non-existent app is fine if never deployed in this batch or already purged by a nemesis.
				lowErr := strings.ToLower(stderr)
				if !strings.Contains(lowErr, "no such file") && !strings.Contains(lowErr, "not exist") && !strings.Contains(lowErr, "not found") {
					env.recordFailure(batch, "rm_err", "rm --purge-data %s failed: %v (%s)", app, err, stderr)
				}
			}
		}
		beforeLeaks := env.failureCount()
		env.checkZeroLeaks(t.Context(), batch, soakApps)
		if env.failureCount() > beforeLeaks {
			// Force-clean any leak so the next batch begins from a pristine state.
			env.cleanupApps(soakApps)
		}
		// Keep telemetry app log dirs from growing unbounded over 8–12 hours.
		for _, app := range soakApps {
			_, _, _ = env.runAs(t.Context(), "root", "", "rm", "-rf", "/var/lib/sublet/telemetry/apps/"+app)
		}
	}

	vw.Stop()
	prober.Stop()
	asyncOverlaps := env.verifyAvailabilityAndOverlaps(int(env.metrics.Batches.Load()))
	elapsed := time.Since(start)
	if !soakDrainRequested() && duration >= 4*time.Minute {
		gates := map[string]int64{
			"deploys":                       env.metrics.Deploys.Load(),
			"redeploys":                     env.metrics.Redeploys.Load(),
			"rollbacks":                     env.metrics.Rollbacks.Load(),
			"secrets":                       env.metrics.Secrets.Load(),
			"secret_imports":                env.metrics.SecretImports.Load(),
			"maintenance":                   env.metrics.Maintenance.Load(),
			"stop_start":                    env.metrics.StopStart.Load(),
			"prunes":                        env.metrics.Prunes.Load(),
			"contention_bursts":             env.metrics.ContentionBursts.Load(),
			"cross_app_bursts":              env.metrics.CrossAppBursts.Load(),
			"linearizability_domain_checks": env.metrics.LinearizabilityDomainChecks.Load(),
			"linearizability_meta_checks":   env.metrics.LinearizabilityMetaChecks.Load(),
			"linearizability_ops":           env.metrics.LinearizabilityOps.Load(),
			"body_assertions":               env.metrics.BodyAssertions.Load(),
			"addon_checks":                  env.metrics.AddonChecks.Load(),
			"worker_checks":                 env.metrics.WorkerChecks.Load(),
			"cron_checks":                   env.metrics.CronChecks.Load(),
			"releases_checks":               env.metrics.ReleasesChecks.Load(),
			"vol_writes_acked":              env.metrics.VolWritesAcked.Load(),
			"slow_inflight_ok":              env.metrics.SlowInFlightOK.Load(),
			"swap_ws_reconnects":            env.metrics.SwapWSReconnects.Load(),
			"fault_boot_delay_ok":           env.metrics.FaultBootDelayOK.Load(),
			"fault_boot_delay_timeout":      env.metrics.FaultBootDelayTimeout.Load(),
			"fault_exit_on_boot":            env.metrics.FaultExitOnBoot.Load(),
			"fault_crash_revive":            env.metrics.FaultCrashRevive.Load(),
			"fault_ignore_sigterm":          env.metrics.FaultIgnoreSIGTERM.Load(),
			"build_multi_stage":             env.metrics.BuildMultiStage.Load(),
			"build_multi_layer":             env.metrics.BuildMultiLayer.Load(),
			"build_fail":                    env.metrics.BuildFail.Load(),
			"nemesis_total":                 env.metrics.nemesisTotal(),
			"nemesis_kill_rollback":         env.metrics.NemesisKillRollback.Load(),
			"nemesis_kill_rm":               env.metrics.NemesisKillRm.Load(),
			"nemesis_kill_secret":           env.metrics.NemesisKillSecret.Load(),
			"nemesis_pause_same_app":        env.metrics.NemesisPauseSameApp.Load(),
			"nemesis_pause_domain_claim":    env.metrics.NemesisPauseDomainClaim.Load(),
			"nemesis_async_overlap":         asyncOverlaps,
			"isolation_checks":              env.metrics.IsolationChecks.Load(),
			"zero_leak_sweeps":              env.metrics.ZeroLeakSweeps.Load(),
		}
		if egOut, _, egErr := env.runAs(t.Context(), "root", "", "systemctl", "is-active", "sublet-egress.service"); egErr == nil && strings.TrimSpace(egOut) == "active" {
			gates["nemesis_kill_egress"] = env.metrics.NemesisKillEgress.Load()
			gates["nemesis_pause_egress"] = env.metrics.NemesisPauseEgress.Load()
		}
		if !hostHasSwap {
			gates["fault_oom_kill"] = env.metrics.FaultOOMKill.Load()
		}
		if env.hasO11y {
			gates["o11y_checks"] = env.metrics.O11yChecks.Load()
		}
		env.checkCoverageGates(t, gates)
	}
	env.printSummary(elapsed, prober)
	env.appendHistory("chaos", elapsed, env.metrics.Batches.Load(), 0, prober, 0)
}

func runChaosDeploy(ctx context.Context, env *soakEnv, prober *liveProber, rng *rand.Rand, batch, seq int, app string, st *appTracker) {
	env.metrics.Deploys.Add(1)
	strat := "blue-green"
	autoRollback := true
	if rng.IntN(3) == 0 {
		strat = "recreate"
		autoRollback = rng.IntN(2) == 0
	}
	fault := "none"
	switch rng.IntN(10) {
	case 0:
		fault = "healthcheck"
	case 1:
		fault = "release"
	}

	img := env.fixtures.imageV1
	if seq%2 == 0 {
		img = env.fixtures.imageV2
	}
	// ~5% of deploys exercise the full sublet-builder -> /var/lib/sublet/oci-stage -> sublet-runtime pipeline.
	var stageName string
	if fault == "none" && rng.IntN(20) == 0 {
		env.metrics.BuilderRebuilds.Add(1)
		tag := fmt.Sprintf("r%d", seq)
		env.logAction("op: full _build %s:%s", app, tag)
		out, stderr, err := env.runAs(ctx, "sublet-builder", "", env.subletBin, "_build", "--app", app, "--tag", tag, "--src", env.fixtures.srcDir)
		if err != nil {
			env.recordFailure(batch, "builder_err", "full _build %s:%s failed: %v (%s)", app, tag, err, stderr)
			return
		}
		var bres struct {
			Image     string `json:"image"`
			StageName string `json:"stage_name"`
		}
		if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &bres); err != nil || bres.StageName == "" {
			env.recordFailure(batch, "builder_json", "bad _build json: %v (%s)", err, out)
			return
		}
		img = bres.Image
		stageName = bres.StageName
		defer func() {
			cleanCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			_, _, _ = env.runAs(cleanCtx, "sublet-builder", "", env.subletBin, "_build", "--cleanup", stageName)
		}()
	}

	ver := fmt.Sprintf("v%d", seq)
	rel := ""
	if fault == "release" {
		rel = "release-fail"
	} else if rng.IntN(4) == 0 {
		rel = "release-ok"
	}
	withAPIKeySecret := st.pendingHasAPIKey
	withVol := app == "soak-a" || rng.IntN(2) == 0
	withFiles := rng.IntN(3) == 0
	withWorker := rng.IntN(3) == 0
	withCron := rng.IntN(4) == 0
	withCronVol := withCron && rng.IntN(2) == 0
	withAddon := rng.IntN(5) == 0
	withAddonHealth := withAddon && rng.IntN(2) == 0
	withAddonSecretEnv := withAddon && st.pendingHasAPIKey && rng.IntN(2) == 0
	addonBootDelay := ""
	if withAddonHealth && rng.IntN(2) == 0 {
		addonBootDelay = "300ms"
	}
	withO11y := env.hasO11y && rng.IntN(100) < 35
	addonImg := ""
	if withAddon {
		addonImg = env.fixtures.imageV1
	}
	mOpts := manifestOpts{
		App:                  app,
		Version:              ver,
		Strategy:             strat,
		AutoRollback:         autoRollback,
		WithAPIKeySecret:     withAPIKeySecret,
		WithVolume:           withVol,
		WithFiles:            withFiles,
		WithWorker:           withWorker,
		WithCron:             withCron,
		WithCronVolume:       withCronVol,
		WithO11y:             withO11y,
		WithAddonImg:         addonImg,
		WithAddonSecretEnv:   withAddonSecretEnv,
		WithAddonHealthcheck: withAddonHealth,
		AddonBootDelay:       addonBootDelay,
		FailHealth:           fault == "healthcheck",
		ReleaseHook:          rel,
	}
	raw := renderManifest(mOpts)
	stdinPayload, bundleFlags, encErr := encodeDeployStdin(raw, soakFilesFor(mOpts))
	if encErr != nil {
		env.recordFailure(batch, "deploy_encode", "encode bundle %s: %v", app, encErr)
		return
	}

	// Only keep strict HTTP 5xx + body assertions enabled during hitless blue-green cutovers on already-live apps.
	oldBody := st.expectedBody()
	candBody := st.expectedBodyFor(ver, withAPIKeySecret)
	wasLiveBG := strat == "blue-green" && st.isLive()
	var bgGateTok uint64
	if wasLiveBG {
		prober.SetStrictHTTPBodies(app, oldBody, candBody)
		bgGateTok = prober.BeginBlueGreenDeploy(app)
	} else {
		prober.SetStrictHTTP(app, false)
	}

	args := []string{env.subletBin, "_server", "deploy", "--app", app, "--image", img, "--git-sha", ver}
	if stageName != "" {
		args = append(args, "--stage", stageName)
	} else {
		args = append(args, "--local")
	}
	args = append(args, bundleFlags...)

	env.logAction("op: deploy %s strat=%s auto_rb=%v files=%v addon_sec=%v addon_hc=%v o11y=%v fault=%s stage=%s", app, strat, autoRollback, withFiles, withAddonSecretEnv, withAddonHealth, withO11y, fault, stageName)
	deploySpan := env.events.Begin(soakEvent{
		Actor: "client", Op: "deploy", App: app, Batch: batch,
		Strategy: strat, Version: ver, Detail: "fault=" + fault,
	})
	_, stderr, err := env.runAs(ctx, "sublet-runtime", stdinPayload, args...)
	finishBlueGreenDeployGate(ctx, env, prober, deploySpan, app, ver, err, bgGateTok)
	if fault == "none" {
		if err != nil {
			env.recordFailure(batch, "deploy_err", "healthy deploy %s (%s) failed: %v (%s)", app, strat, err, stderr)
			prober.SetStrictHTTP(app, false)
			return
		}
		st.recordDeployOK(releaseExpectation{
			ver:                ver,
			strategy:           strat,
			withAPIKeySecret:   withAPIKeySecret,
			withVolume:         withVol,
			withFiles:          withFiles,
			withWorker:         withWorker,
			withCron:           withCron,
			withCronVol:        withCronVol,
			withAddon:          withAddon,
			withAddonSecretEnv: withAddonSecretEnv,
			withAddonHealth:    withAddonHealth,
			withO11y:           withO11y,
		})
		if !st.maintenance {
			wantBody := st.expectedBody()
			if err := checkTraefikBody(ctx, app+".sublet.test", wantBody); err != nil {
				env.recordFailure(batch, "deploy_body_settle", "deploy %s immediate Traefik check failed: %v", app, err)
				prober.SetStrictHTTP(app, false)
			} else {
				prober.SetStrictHTTPBodies(app, wantBody)
			}
		}
	} else {
		if err == nil {
			env.recordFailure(batch, "fault_deploy_succeeded", "faulty deploy (%s) on %s unexpectedly succeeded", fault, app)
		}
		if strat == "recreate" && !autoRollback && st.deployed && (fault == "healthcheck" || fault == "release") {
			st.stopped = false
			st.failed = true
			prober.SetStrictHTTP(app, false)
		} else if wasLiveBG {
			prober.SetStrictHTTPBodies(app, oldBody)
		}
	}
	env.checkAppConsistency(ctx, batch, app)
}

func pickDeployedApp(app string, st *appTracker, states map[string]*appTracker, rng *rand.Rand) (string, *appTracker) {
	if st != nil && st.deployed {
		return app, st
	}
	var cands []string
	for _, name := range slices.Sorted(maps.Keys(states)) {
		if cand := states[name]; cand != nil && cand.deployed {
			cands = append(cands, name)
		}
	}
	if len(cands) == 0 {
		return "", nil
	}
	chosen := cands[rng.IntN(len(cands))]
	return chosen, states[chosen]
}

func runChaosRedeploy(ctx context.Context, env *soakEnv, prober *liveProber, rng *rand.Rand, batch, seq int, app string, st *appTracker, states map[string]*appTracker) {
	target, targetSt := pickDeployedApp(app, st, states, rng)
	if target == "" {
		return
	}
	env.metrics.Redeploys.Add(1)

	stagedSecret := false
	if rng.IntN(5) < 2 {
		sentinel := fmt.Sprintf("SOAK_SENTINEL_RD_%d", seq)
		env.trackSentinel(sentinel)
		env.metrics.Secrets.Add(1)
		env.logAction("op: secret set --stdin %s API_KEY=[REDACTED#rd%d] (pre-redeploy)", target, seq)
		if _, stderr, err := env.runAs(ctx, "sublet-runtime", sentinel+"\n", env.subletBin, "secret", "set", "--stdin", "-a", target, "API_KEY"); err != nil {
			env.recordFailure(batch, "redeploy_secret_set_err", "pre-redeploy secret set --stdin %s failed: %v (%s)", target, err, stderr)
			return
		}
		targetSt.setSecret(sentinel)
		stagedSecret = true
	}

	curRel, hasCur := targetSt.activeRelease()
	oldBody := targetSt.expectedBody()
	candBody := targetSt.expectedBodyFor(curRel.ver, curRel.withAPIKeySecret)
	wasLiveBG := targetSt.isLive() && hasCur && curRel.strategy == "blue-green"
	var bgGateTok uint64
	if wasLiveBG {
		prober.SetStrictHTTPBodies(target, oldBody, candBody)
		bgGateTok = prober.BeginBlueGreenDeploy(target)
	} else {
		prober.SetStrictHTTP(target, false)
	}

	gitSHA := cmp.Or(curRel.gitSHA, curRel.ver)
	env.logAction("op: redeploy %s strat=%s ver=%s staged_secret=%v stopped=%v maint=%v failed=%v",
		target, curRel.strategy, curRel.ver, stagedSecret, targetSt.stopped, targetSt.maintenance, targetSt.failed)
	redeploySpan := env.events.Begin(soakEvent{
		Actor: "client", Op: "redeploy", App: target, Batch: batch,
		Strategy: curRel.strategy, Version: curRel.ver,
	})
	_, stderr, err := env.runAs(ctx, "sublet-runtime", "", env.subletBin, "redeploy", "-a", target)
	finishBlueGreenDeployGate(ctx, env, prober, redeploySpan, target, gitSHA, err, bgGateTok)
	if hasCur && curRel.requiresAPIKey() && !targetSt.pendingHasAPIKey {
		if err == nil {
			env.recordFailure(batch, "redeploy_missing_sec", "redeploy %s unexpectedly succeeded with unset referenced secret API_KEY", target)
		} else if !isMissingAPIKeyErr(stderr) {
			env.recordFailure(batch, "redeploy_missing_sec", "redeploy %s missing actionable secret hint: %v (%s)", target, err, stderr)
		}
		if wasLiveBG {
			prober.SetStrictHTTPBodies(target, oldBody)
		}
		env.checkAppConsistency(ctx, batch, target)
		return
	}
	if err != nil {
		env.recordFailure(batch, "redeploy_err", "redeploy %s (%s) failed: %v (%s)", target, curRel.strategy, err, stderr)
		prober.SetStrictHTTP(target, false)
		env.checkAppConsistency(ctx, batch, target)
		return
	}

	targetSt.recordRedeployOK()
	if targetSt.maintenance {
		if err := checkTraefikStatus(ctx, target+".sublet.test", http.StatusServiceUnavailable); err != nil {
			env.recordFailure(batch, "redeploy_maint_503", "redeploy %s in maintenance immediate 503 check failed: %v", target, err)
		}
	} else {
		wantBody := targetSt.expectedBody()
		if err := checkTraefikBody(ctx, target+".sublet.test", wantBody); err != nil {
			env.recordFailure(batch, "redeploy_body_settle", "redeploy %s immediate Traefik check failed: %v", target, err)
			prober.SetStrictHTTP(target, false)
		} else {
			prober.SetStrictHTTPBodies(target, wantBody)
		}
	}
	env.checkAppConsistency(ctx, batch, target)
}

func runChaosSecret(ctx context.Context, env *soakEnv, rng *rand.Rand, batch, seq int, app string, st *appTracker) {
	env.metrics.Secrets.Add(1)
	if rng.IntN(3) == 0 && st.deployed {
		env.logAction("op: secret unset %s API_KEY", app)
		if _, stderr, err := env.runAs(ctx, "sublet-runtime", "", env.subletBin, "secret", "unset", "-a", app, "API_KEY"); err != nil {
			env.recordFailure(batch, "secret_unset_err", "secret unset %s failed: %v (%s)", app, err, stderr)
			return
		}
		st.unsetSecret()
		return
	}
	sentinel := fmt.Sprintf("SOAK_SENTINEL_C_%d", seq)
	env.trackSentinel(sentinel)
	if rng.IntN(3) == 0 {
		env.metrics.SecretImports.Add(1)
		env.logAction("op: secret import %s API_KEY=[REDACTED#%d]", app, seq)
		if _, stderr, err := env.runAs(ctx, "sublet-runtime", "API_KEY="+sentinel+"\n", env.subletBin, "secret", "import", "-a", app); err != nil {
			env.recordFailure(batch, "secret_import_err", "secret import %s failed: %v (%s)", app, err, stderr)
			return
		}
	} else {
		env.logAction("op: secret set --stdin %s API_KEY=[REDACTED#%d]", app, seq)
		if _, stderr, err := env.runAs(ctx, "sublet-runtime", sentinel+"\n", env.subletBin, "secret", "set", "--stdin", "-a", app, "API_KEY"); err != nil {
			env.recordFailure(batch, "secret_set_err", "secret set --stdin %s failed: %v (%s)", app, err, stderr)
			return
		}
	}
	st.setSecret(sentinel)
}

func runChaosRollback(ctx context.Context, env *soakEnv, prober *liveProber, batch int, app string, st *appTracker) {
	if !st.deployed || st.deploysOK < 2 {
		return
	}
	env.metrics.Rollbacks.Add(1)
	oldBody := st.expectedBody()
	prevRel, hasPrev := st.prevRelease()
	wasLiveBG := st.isLive() && hasPrev && prevRel.strategy == "blue-green"
	if wasLiveBG {
		prober.SetStrictHTTPBodies(app, oldBody, st.expectedBodyFor(prevRel.ver, prevRel.withAPIKeySecret))
	} else {
		prober.SetStrictHTTP(app, false)
	}
	env.logAction("op: rollback %s", app)
	if _, stderr, err := env.runAs(ctx, "sublet-runtime", "", env.subletBin, "rollback", "-a", app); err != nil {
		// Rollback can legitimately fail if the previous release used a pruned builder tag, failed release,
		// or requires an unset referenced secret key.
		expectMissingSec := hasPrev && prevRel.requiresAPIKey() && !st.pendingHasAPIKey
		if !strings.Contains(stderr, "no previous release") && !(expectMissingSec && isMissingAPIKeyErr(stderr)) {
			env.recordFailure(batch, "rollback_err", "rollback %s failed: %v (%s)", app, err, stderr)
		}
		if wasLiveBG {
			prober.SetStrictHTTPBodies(app, oldBody)
		} else {
			prober.SetStrictHTTP(app, false)
		}
		return
	}
	st.recordRollbackOK()
	if !st.maintenance {
		wantBody := st.expectedBody()
		if err := checkTraefikBody(ctx, app+".sublet.test", wantBody); err != nil {
			env.recordFailure(batch, "rollback_body_settle", "rollback %s immediate Traefik check failed: %v", app, err)
			prober.SetStrictHTTP(app, false)
		} else {
			prober.SetStrictHTTPBodies(app, wantBody)
		}
	}
	env.checkAppConsistency(ctx, batch, app)
}

func runChaosMaintenance(ctx context.Context, env *soakEnv, prober *liveProber, rng *rand.Rand, batch int, app string, st *appTracker) {
	if !st.deployed || st.stopped || st.failed {
		return
	}
	env.metrics.Maintenance.Add(1)
	on := !st.maintenance
	if rng.IntN(2) == 0 {
		on = true
	}
	mode := "off"
	if on {
		mode = "on"
		prober.SetStrictHTTP(app, false)
	}
	env.logAction("op: maintenance %s %s", app, mode)
	if _, stderr, err := env.runAs(ctx, "sublet-runtime", "", env.subletBin, "maintenance", "-a", app, mode); err != nil {
		env.recordFailure(batch, "maint_err", "maintenance %s %s failed: %v (%s)", app, mode, err, stderr)
		return
	}
	st.maintenance = on
	if on {
		if err := checkTraefikStatus(ctx, app+".sublet.test", http.StatusServiceUnavailable); err != nil {
			env.recordFailure(batch, "maint_503_err", "maintenance on for %s immediate 503 check failed: %v", app, err)
		}
	} else {
		wantBody := st.expectedBody()
		if err := checkTraefikBody(ctx, app+".sublet.test", wantBody); err != nil {
			env.recordFailure(batch, "maint_200_err", "maintenance off for %s immediate Traefik check failed: %v", app, err)
		} else {
			prober.SetStrictHTTPBodies(app, wantBody)
		}
	}
}

func runChaosStopStart(ctx context.Context, env *soakEnv, prober *liveProber, rng *rand.Rand, batch int, app string, st *appTracker) {
	if !st.deployed {
		return
	}
	env.metrics.StopStart.Add(1)
	if st.failed {
		// Verify `sublet start` rejects a failed recreate (auto_rollback=false) with an actionable error.
		env.logAction("op: start %s (expect rejected in failed state)", app)
		if _, stderr, err := env.runAs(ctx, "sublet-runtime", "", env.subletBin, "start", "-a", app); err == nil {
			env.recordFailure(batch, "start_failed_app_succeeded", "start %s unexpectedly succeeded while app was in failed state", app)
		} else if !strings.Contains(stderr, "failed state") && !strings.Contains(stderr, "no active web unit") {
			env.recordFailure(batch, "start_err", "start %s on failed app returned unexpected error: %v (%s)", app, err, stderr)
		}
		env.checkAppConsistency(ctx, batch, app)
		return
	}
	if !st.stopped {
		prober.SetStrictHTTP(app, false)
		env.logAction("op: stop %s", app)
		if _, stderr, err := env.runAs(ctx, "sublet-runtime", "", env.subletBin, "stop", "-a", app); err != nil {
			env.recordFailure(batch, "stop_err", "stop %s failed: %v (%s)", app, err, stderr)
			return
		}
		st.stopped = true
	} else {
		env.logAction("op: start %s", app)
		if _, stderr, err := env.runAs(ctx, "sublet-runtime", "", env.subletBin, "start", "-a", app); err != nil {
			env.recordFailure(batch, "start_err", "start %s failed: %v (%s)", app, err, stderr)
			return
		}
		st.stopped = false
		if !st.maintenance {
			wantBody := st.expectedBody()
			if err := checkTraefikBody(ctx, app+".sublet.test", wantBody); err != nil {
				env.recordFailure(batch, "start_body_settle", "start %s immediate Traefik check failed: %v", app, err)
				prober.SetStrictHTTP(app, false)
			} else {
				prober.SetStrictHTTPBodies(app, wantBody)
			}
		}
	}
	env.checkAppConsistency(ctx, batch, app)
}

// runNemesisFault injects real OS/runtime chaos (SIGKILL mid-deploy, SIGKILL container,
// SIGKILL mid-prune, daemon-reload, Traefik restart, SIGKILL mid-build, external drift)
// and verifies recovery & convergence.
func runNemesisFault(ctx context.Context, env *soakEnv, prober *liveProber, rng *rand.Rand, bag *shuffleBag, batch, seq int, app string, st *appTracker, states map[string]*appTracker) {
	choice := bag.Next()
	switch choice {
	case 0:
		// SIGKILL `sublet _server deploy` or `sublet redeploy` mid-flight, then verify .lock recovers and next deploy/redeploy converges.
		if target, targetSt := pickDeployedApp(app, st, states, rng); target != "" && rng.IntN(2) == 0 {
			killAndRecoverRedeploy(ctx, env, prober, rng, batch, target, targetSt)
			return
		}
		env.metrics.NemesisKillSrv.Add(1)
		prober.SetStrictHTTP(app, false)
		delay := time.Duration(150+rng.IntN(900)) * time.Millisecond
		env.logAction("nemesis: SIGKILL _server deploy on %s after %s", app, delay)

		killOpts := manifestOpts{App: app, Version: fmt.Sprintf("kill%d", seq), Strategy: "blue-green", WithVolume: app == "soak-a", WithFiles: seq%2 == 0}
		killRaw := renderManifest(killOpts)
		killStdin, killFlags, _ := encodeDeployStdin(killRaw, soakFilesFor(killOpts))
		killArgs := append([]string{"-n", "-H", "-u", "sublet-runtime", "--",
			env.subletBin, "_server", "deploy", "--app", app, "--local", "--image", env.fixtures.imageV2, "--git-sha", fmt.Sprintf("k%d", seq)}, killFlags...)
		cmd := exec.CommandContext(ctx, "sudo", killArgs...)
		cmd.Dir = "/tmp"
		cmd.Stdin = strings.NewReader(killStdin)
		if err := cmd.Start(); err == nil {
			time.Sleep(delay)
			// Kill the child sublet process owned by sublet-runtime via pkill/sudo kill.
			_, _, _ = env.runAs(ctx, "root", "", "kill", "-9", strconv.Itoa(cmd.Process.Pid))
			_, _, _ = env.runAs(ctx, "sublet-runtime", "", "pkill", "-9", "-f", "_server deploy")
			_ = cmd.Wait()
		}

		// Recovery check: lock must NOT stay wedged, and a subsequent clean deploy must converge cleanly.
		recVer := fmt.Sprintf("rec%d", seq)
		recRaw := renderManifest(manifestOpts{App: app, Version: recVer, Strategy: "blue-green", WithVolume: app == "soak-a"})
		recCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		if _, stderr, err := env.runAs(recCtx, "sublet-runtime", recRaw,
			env.subletBin, "_server", "deploy", "--app", app, "--local", "--image", env.fixtures.imageV1, "--git-sha", recVer); err != nil {
			env.recordFailure(batch, "nemesis_lock_or_recover",
				"recovery deploy on %s after SIGKILL failed: %v (%s)", app, err, stderr)
			return
		}
		// Reconcile from on-disk meta/releases rather than calling recordDeployOK because
		// the SIGKILLed deploy may or may not have committed meta.toml before dying.
		reconcileAppTracker(ctx, env, app, st, "")
		env.checkAppConsistency(ctx, batch, app)
		if st.isLive() {
			wantBody := st.expectedBody()
			if err := checkTraefikBody(ctx, app+".sublet.test", wantBody); err != nil {
				env.recordFailure(batch, "nemesis_recover_body", "post-SIGKILL recovery deploy immediate Traefik check for %s failed: %v", app, err)
				prober.SetStrictHTTP(app, false)
			} else {
				prober.SetStrictHTTPBodies(app, wantBody)
			}
		}

	case 1:
		// SIGKILL a running soak container -> systemd Restart=always/on-failure should revive it.
		// Occasionally kill an active O11y sidecar instead of web and verify revival + netns parity.
		if o11yApp := pickActiveO11yApp(app, st, states, rng); o11yApp != "" && rng.IntN(3) == 0 {
			killAndVerifyO11ySidecar(ctx, env, batch, o11yApp)
			return
		}
		if !st.deployed || st.stopped || st.failed {
			bag.Requeue(choice)
			return
		}
		env.metrics.NemesisKillCtr.Add(1)
		prober.SetStrictHTTP(app, false)
		env.logAction("nemesis: podman kill running container for %s", app)
		_, _, _ = env.runAs(ctx, "sublet-runtime", "", "bash", "-c", fmt.Sprintf(
			`export XDG_RUNTIME_DIR=/run/user/$(id -u)
			for c in $(podman ps -q --filter "name=app_%s_web"); do podman kill "$c" 2>/dev/null || true; done`, app))
		// Always wait for systemd Restart=on-failure to revive the container — via Traefik when live,
		// or via the direct loopback port when maintenance mode is active (so Traefik serves 503).
		if !st.maintenance {
			wantBody := st.expectedBody()
			if err := waitTraefikBody(ctx, app+".sublet.test", wantBody, 10*time.Second); err != nil {
				env.recordFailure(batch, "nemesis_ctr_revive", "container for %s did not revive with body %q after podman kill: %v", app, wantBody, err)
			} else {
				prober.SetStrictHTTPBodies(app, wantBody)
			}
		} else if meta, pres, err := env.readMeta(ctx, app); err == nil && pres == PresencePresent && soakActivePort(meta) >= state.MinAppPort {
			if err := waitDirectHealth(ctx, soakActivePort(meta), 10*time.Second); err != nil {
				env.recordFailure(batch, "nemesis_ctr_revive", "maintenance-mode container for %s did not revive after podman kill: %v", app, err)
			}
		}

	case 2:
		// SIGKILL our spawned `sublet _prune --role runtime` mid-flight (scoped to this sudo
		// parent PID so we never kill systemd's daily sublet-prune-runtime.service), then
		// verify a subsequent clean prune succeeds.
		env.metrics.NemesisKillPrune.Add(1)
		env.logAction("nemesis: SIGKILL _prune mid-run")
		cmd := exec.CommandContext(ctx, "sudo", "-n", "-H", "-u", "sublet-runtime", "--", env.subletBin, "_prune", "--role", "runtime")
		cmd.Dir = "/tmp"
		if err := cmd.Start(); err == nil {
			time.Sleep(time.Duration(50+rng.IntN(200)) * time.Millisecond)
			_, _, _ = env.runAs(ctx, "sublet-runtime", "", "pkill", "-9", "-P", strconv.Itoa(cmd.Process.Pid))
			_ = cmd.Wait()
		}
		// Subsequent clean prune must succeed.
		if _, stderr, err := env.runAs(ctx, "sublet-runtime", "", env.subletBin, "_prune", "--role", "runtime"); err != nil {
			env.recordFailure(batch, "nemesis_prune_recover", "subsequent _prune after SIGKILL failed: %v (%s)", err, stderr)
		}

	case 3:
		// Random systemd --user daemon-reload churn.
		env.metrics.NemesisReload.Add(1)
		env.logAction("nemesis: systemctl --user daemon-reload")
		if _, stderr, err := env.runAs(ctx, "sublet-runtime", "", "bash", "-c",
			`export XDG_RUNTIME_DIR=/run/user/$(id -u) DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/$(id -u)/bus; systemctl --user daemon-reload`); err != nil {
			env.recordFailure(batch, "nemesis_daemon_reload", "daemon-reload failed: %v (%s)", err, stderr)
		}

	case 4:
		// Restart sublet-traefik.service and verify all active routes recover cleanly.
		env.metrics.NemesisTraefik.Add(1)
		env.logAction("nemesis: systemctl restart sublet-traefik.service")
		beforeAttempts := prober.HTTPAttempts()
		trSpan := env.events.Begin(soakEvent{Actor: "nemesis", Op: "traefik_restart", Batch: batch, Impact: "ingress"})
		trResult, trErr := "ok", ""
		prober.SetTraefikPaused(true)
		if _, stderr, err := env.runAs(ctx, "root", "", "systemctl", "restart", "sublet-traefik.service"); err != nil {
			prober.SetTraefikPaused(false)
			trSpan.End("error", err.Error(), func(ev *soakEvent) {
				ev.ProbeAttempts = prober.HTTPAttempts() - beforeAttempts
			})
			env.recordFailure(batch, "nemesis_traefik_restart", "restart sublet-traefik.service failed: %v (%s)", err, stderr)
			return
		}
		if err := waitTraefikStatus(ctx, env.wsApp+".sublet.test", http.StatusOK, 8*time.Second); err != nil {
			trResult, trErr = "error", err.Error()
			env.recordFailure(batch, "nemesis_traefik_recover", "Traefik did not recover wsApp route after restart: %v", err)
		}
		for _, strictApp := range prober.StrictApps() {
			if err := waitTraefikStatus(ctx, strictApp+".sublet.test", http.StatusOK, 8*time.Second); err != nil {
				trResult, trErr = "error", err.Error()
				env.recordFailure(batch, "nemesis_traefik_recover", "Traefik did not recover %s route after restart: %v", strictApp, err)
			}
		}
		// Give WS prober one cycle before closing restart window.
		time.Sleep(250 * time.Millisecond)
		prober.SetTraefikPaused(false)
		trSpan.End(trResult, trErr, func(ev *soakEvent) {
			ev.ProbeAttempts = prober.HTTPAttempts() - beforeAttempts
		})

	case 5:
		// SIGKILL `sublet _build` mid-flight, then verify `_prune --role builder` reclaims stale stages cleanly.
		env.metrics.NemesisKillBuild.Add(1)
		tag := fmt.Sprintf("kb%d", seq)
		env.logAction("nemesis: SIGKILL _build %s:%s mid-run", app, tag)
		cmd := exec.CommandContext(ctx, "sudo", "-n", "-H", "-u", "sublet-builder", "--",
			env.subletBin, "_build", "--app", app, "--tag", tag, "--src", env.fixtures.srcDir)
		cmd.Dir = "/tmp"
		if err := cmd.Start(); err == nil {
			time.Sleep(time.Duration(100+rng.IntN(300)) * time.Millisecond)
			_, _, _ = env.runAs(ctx, "sublet-builder", "", "pkill", "-9", "-f", "_build --app")
			_, _, _ = env.runAs(ctx, "sublet-builder", "", "pkill", "-9", "-f", "podman build")
			_ = cmd.Wait()
		}
		env.metrics.BuilderPrunes.Add(1)
		if _, stderr, err := env.runAs(ctx, "sublet-builder", "", env.subletBin, "_prune", "--role", "builder", "--max-stage-age", "1ms"); err != nil {
			env.recordFailure(batch, "nemesis_build_prune_recover", "_prune builder after SIGKILL _build failed: %v (%s)", err, stderr)
		}

	case 6:
		// Negative drift detection check: stop active web, worker:bg, or addon:cache unit directly
		// via systemctl (bypassing sublet), verify `sublet status` flags exact drift, then recover
		// with `sublet start` and verify drift clears.
		if !st.deployed || st.stopped || st.failed {
			bag.Requeue(choice)
			return
		}
		meta, pres, err := env.readMeta(ctx, app)
		if err != nil || pres != PresencePresent || meta.ActiveSlot == "" {
			return
		}
		env.metrics.NemesisDriftCheck.Add(1)
		targetRole, svc, wantToken := pickExternalStopTarget(ctx, env, app, meta, rng)
		if targetRole == "web" {
			prober.SetStrictHTTP(app, false)
		}
		env.logAction("nemesis: external systemctl stop %s (role=%s) -> verify drift alert", svc, targetRole)
		_, _, _ = env.runAs(ctx, "sublet-runtime", "", "bash", "-c", fmt.Sprintf(
			`export XDG_RUNTIME_DIR=/run/user/$(id -u) DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/$(id -u)/bus; systemctl --user stop %q`, svc))

		statusOut, _, sErr := env.runAs(ctx, "sublet-runtime", "", env.subletBin, "status", "--json")
		if sErr != nil || !statusJSONHasRoleDrift(statusOut, app, targetRole) {
			env.recordFailure(batch, "nemesis_drift_undetected", "sublet status --json did not flag %q drift after external stop of %s:\n%s", wantToken, svc, statusOut)
		}
		if targetRole == "addon:cache" && soakActivePort(meta) >= state.MinAppPort {
			if err := checkAddonEndpointDown(ctx, soakActivePort(meta)); err != nil {
				env.recordFailure(batch, "nemesis_addon_drift_probe", "GET /addon on %s unexpectedly succeeded while %s was stopped: %v", app, svc, err)
			}
		}
		if _, stderr, err := env.runAs(ctx, "sublet-runtime", "", env.subletBin, "start", "-a", app); err != nil {
			env.recordFailure(batch, "nemesis_drift_recover", "sublet start %s failed recovering from external stop of %s: %v (%s)", app, svc, err, stderr)
			return
		}
		env.checkStatusNoDrift(ctx, batch, []string{app})
		if targetRole == "addon:cache" && soakActivePort(meta) >= state.MinAppPort {
			if _, err := pollAddonEndpoint(ctx, soakActivePort(meta), 5*time.Second); err != nil {
				env.recordFailure(batch, "nemesis_addon_drift_recover", "GET /addon on %s did not recover after sublet start: %v", app, err)
			}
		}
		if targetRole == "web" && !st.maintenance {
			wantBody := st.expectedBody()
			if err := checkTraefikBody(ctx, app+".sublet.test", wantBody); err != nil {
				env.recordFailure(batch, "nemesis_drift_body", "post-drift start immediate Traefik check for %s failed: %v", app, err)
				prober.SetStrictHTTP(app, false)
			} else {
				prober.SetStrictHTTPBodies(app, wantBody)
			}
		}

	case 7:
		nemesisRestartNFTables(ctx, env, batch)

	case 8:
		nemesisReloadEgress(ctx, env, batch)

	case 9:
		nemesisRestartRuntimeUserManager(ctx, env, prober, batch, states)

	case 10:
		if !nemesisKillRollback(ctx, env, prober, rng, batch, seq, states) {
			bag.Requeue(choice)
			nemesisKillSecret(ctx, env, rng, batch, seq, app, st)
		}

	case 11:
		if !nemesisKillRm(ctx, env, prober, rng, batch, states) {
			bag.Requeue(choice)
			nemesisKillSecret(ctx, env, rng, batch, seq, app, st)
		}

	case 12:
		nemesisKillSecret(ctx, env, rng, batch, seq, app, st)

	case 13:
		nemesisKillEgress(ctx, env, batch)

	case 14:
		nemesisPauseDeployContention(ctx, env, prober, rng, batch, seq, app, states, 1)

	case 15:
		nemesisPauseEgress(ctx, env, batch)

	case 16:
		nemesisRestartStats(ctx, env, batch, states)

	case 17:
		nemesisKillDeployAndRestartUserManager(ctx, env, prober, rng, batch, seq, app, states)

	case 18:
		nemesisPauseDeployContention(ctx, env, prober, rng, batch, seq, app, states, 2)
	}
}

func pickActiveO11yApp(app string, st *appTracker, states map[string]*appTracker, rng *rand.Rand) string {
	if st != nil && st.deployed && !st.stopped && !st.failed && st.withO11y {
		return app
	}
	var cands []string
	for _, name := range slices.Sorted(maps.Keys(states)) {
		if cand := states[name]; cand != nil && cand.deployed && !cand.stopped && !cand.failed && cand.withO11y {
			cands = append(cands, name)
		}
	}
	if len(cands) == 0 {
		return ""
	}
	return cands[rng.IntN(len(cands))]
}

func killAndVerifyO11ySidecar(ctx context.Context, env *soakEnv, batch int, target string) {
	meta, pres, err := env.readMeta(ctx, target)
	if err != nil || pres != PresencePresent || meta.ActiveSlot == "" || meta.ActiveReleaseID == "" {
		return
	}
	m, mErr := env.readReleaseManifest(ctx, target, meta.ActiveReleaseID)
	if mErr != nil || !m.HasTelemetry() {
		return
	}
	env.metrics.NemesisKillCtr.Add(1)
	env.logAction("nemesis: podman kill o11y sidecar for %s", target)

	oldCIDOut, _, _ := env.runAs(ctx, "sublet-runtime", "", "bash", "-c", fmt.Sprintf(
		`export XDG_RUNTIME_DIR=/run/user/$(id -u); podman ps -q --filter "name=app_%s_o11y" | head -n 1`, target))
	oldCID := strings.TrimSpace(oldCIDOut)

	_, _, _ = env.runAs(ctx, "sublet-runtime", "", "bash", "-c", fmt.Sprintf(
		`export XDG_RUNTIME_DIR=/run/user/$(id -u)
		for c in $(podman ps -q --filter "name=app_%s_o11y"); do podman kill "$c" 2>/dev/null || true; done`, target))

	o11ySvc := quadlet.O11yServiceName(target)
	deadline := time.Now().Add(10 * time.Second)
	revived := false
	for time.Now().Before(deadline) && ctx.Err() == nil {
		stOut, _, sErr := env.runAs(ctx, "sublet-runtime", "", "bash", "-c", fmt.Sprintf(
			`export XDG_RUNTIME_DIR=/run/user/$(id -u) DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/$(id -u)/bus; systemctl --user is-active %q || true`, o11ySvc))
		cidOut, _, _ := env.runAs(ctx, "sublet-runtime", "", "bash", "-c", fmt.Sprintf(
			`export XDG_RUNTIME_DIR=/run/user/$(id -u); podman ps -q --filter "name=app_%s_o11y" | head -n 1`, target))
		newCID := strings.TrimSpace(cidOut)
		if sErr == nil && strings.TrimSpace(stOut) == "active" && newCID != "" && (oldCID == "" || newCID != oldCID) {
			revived = true
			break
		}
		time.Sleep(250 * time.Millisecond)
	}
	if !revived {
		diag := env.describeInactiveUnit(ctx, o11ySvc)
		env.recordFailure(batch, "nemesis_o11y_revive", "o11y sidecar %s for %s did not revive after podman kill%s", o11ySvc, target, diag)
		return
	}
	if m.Telemetry.OTLP && env.hasO11y && soakActivePort(meta) >= state.MinAppPort {
		if err := pollLocalEndpoint(ctx, soakActivePort(meta), "/otlp-emit", "OTLP_OK", 10*time.Second); err != nil {
			env.recordFailure(batch, "nemesis_o11y_emit", "o11y /otlp-emit for %s failed after sidecar podman kill: %v", target, err)
		} else {
			env.metrics.O11yChecks.Add(1)
		}
	}
	env.checkAppNetNSParity(ctx, batch, target, meta.ActiveSlot, m, env.appHasHostEgress(ctx, target))
}

func killAndRecoverRedeploy(ctx context.Context, env *soakEnv, prober *liveProber, rng *rand.Rand, batch int, target string, targetSt *appTracker) {
	env.metrics.NemesisKillSrv.Add(1)
	prober.SetStrictHTTP(target, false)
	delay := time.Duration(150+rng.IntN(900)) * time.Millisecond
	env.logAction("nemesis: SIGKILL redeploy on %s after %s", target, delay)

	cmd := exec.CommandContext(ctx, "sudo", "-n", "-H", "-u", "sublet-runtime", "--", env.subletBin, "redeploy", "-a", target)
	cmd.Dir = "/tmp"
	if err := cmd.Start(); err == nil {
		time.Sleep(delay)
		_, _, _ = env.runAs(ctx, "root", "", "kill", "-9", strconv.Itoa(cmd.Process.Pid))
		_, _, _ = env.runAs(ctx, "sublet-runtime", "", "pkill", "-9", "-f", "redeploy -a "+target+"$")
		_ = cmd.Wait()
	}

	// Recovery check: lock must NOT stay wedged, and a subsequent clean redeploy must converge cleanly.
	recCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if _, stderr, err := env.runAs(recCtx, "sublet-runtime", "", env.subletBin, "redeploy", "-a", target); err != nil {
		env.recordFailure(batch, "nemesis_redeploy_recover",
			"recovery redeploy on %s after SIGKILL failed: %v (%s)", target, err, stderr)
		reconcileAppTracker(ctx, env, target, targetSt, "")
		return
	}
	reconcileAppTracker(ctx, env, target, targetSt, "")
	env.checkAppConsistency(ctx, batch, target)
	if targetSt.isLive() {
		wantBody := targetSt.expectedBody()
		if err := checkTraefikBody(ctx, target+".sublet.test", wantBody); err != nil {
			env.recordFailure(batch, "nemesis_redeploy_body", "post-SIGKILL recovery redeploy immediate Traefik check for %s failed: %v", target, err)
			prober.SetStrictHTTP(target, false)
		} else {
			prober.SetStrictHTTPBodies(target, wantBody)
		}
	}
}

func statusJSONHasRoleDrift(statusJSON, app, targetRole string) bool {
	var statuses []deploy.AppStatus
	if err := json.Unmarshal([]byte(statusJSON), &statuses); err != nil {
		return false
	}
	for _, st := range statuses {
		if st.App != app {
			continue
		}
		if targetRole == "web" {
			return st.Drifted
		}
		for _, r := range st.Roles {
			if r.Role == targetRole && r.Drifted && r.Active == "inactive" {
				return true
			}
		}
	}
	return false
}

func externalStopTargetInfo(app string, activeSlot state.Slot, role string) (svc, wantToken string) {
	switch role {
	case "worker:bg":
		return quadlet.WorkerServiceName(app, "bg"), "worker:bg=inactive !"
	case "addon:cache":
		return quadlet.AddonServiceName(app, "cache"), "addon:cache=inactive !"
	default:
		return quadlet.WebServiceName(app, activeSlot), " !"
	}
}

func pickExternalStopTarget(ctx context.Context, env *soakEnv, app string, meta state.Meta, rng *rand.Rand) (role, svc, wantToken string) {
	roles := []string{"web"}
	if meta.ActiveReleaseID != "" {
		if m, err := env.readReleaseManifest(ctx, app, meta.ActiveReleaseID); err == nil {
			if _, ok := m.Workers["bg"]; ok {
				roles = append(roles, "worker:bg")
			}
			if _, ok := m.Addons["cache"]; ok {
				roles = append(roles, "addon:cache")
			}
		}
	}
	role = roles[rng.IntN(len(roles))]
	svc, wantToken = externalStopTargetInfo(app, meta.ActiveSlot, role)
	return role, svc, wantToken
}

func checkAddonEndpointDown(ctx context.Context, port int) error {
	reqCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/addon", port), nil)
	if err != nil {
		return err
	}
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil // expected failure while addon:cache is stopped
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		return fmt.Errorf("HTTP 200 while addon:cache stopped")
	}
	return nil
}
