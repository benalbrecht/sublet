//go:build linux && podman && soak

package soak_test

import (
	"fmt"
	"math/rand/v2"
	"net/http"
	"strings"
	"testing"
	"time"
)

// TestSoakJepsenSmoke deterministically exercises Sublet's Jepsen-inspired soak checks
// on a Linux Podman host in < 90s:
//  1. Continuous probe observation during Traefik restart (ProbeAttempts > 0, sibling WS
//     echo frames before and after restart, 0 unexcused offline availability violations).
//  2. SIGSTOP/SIGCONT Mode A (same-app flock holder+waiter verified in /proc/locks) and
//     Mode B (shared-domain pre-resume in-flight claim rejection).
//  3. Independent systemd-run resume watchdog survival (SIGSTOP sublet-egress.service without
//     in-process SIGCONT; verify independent watchdog resumes it within its bound).
//  4. Async non-disruptive host nemeses overlapping live client deploys (overlap >= 1).
//  5. Deterministic contention burst with offline linearizability checking (domain >= 1,
//     meta >= 1, ops >= 1, inconclusive == 0).
func TestSoakJepsenSmoke(t *testing.T) {
	if soakDrainRequested() {
		t.Skip("drain requested before test start")
	}
	soakApps := []string{"soak-a", "soak-b"}
	wsApp := "soak-ws"
	seed := int64(424242)
	rng := rand.New(rand.NewPCG(uint64(seed), uint64(seed)^0x12345678))

	env := newSoakEnv(t, "jepsen-smoke", seed, soakApps, wsApp)
	env.forceCleanupAll()
	fx, err := env.buildFixtures(t.Context())
	if err != nil {
		t.Fatalf("buildFixtures: %v", err)
	}
	env.fixtures = fx
	env.metrics.Batches.Store(1)

	// Deploy untouched sibling WS app + initial soak-a / soak-b.
	wsManifest := renderManifest(manifestOpts{App: wsApp, Version: "ws-init", Strategy: "blue-green"})
	if _, stderr, err := env.runAs(t.Context(), "sublet-runtime", wsManifest,
		env.subletBin, "_server", "deploy", "--app", wsApp, "--local", "--image", fx.imageV1, "--git-sha", "ws1"); err != nil {
		t.Fatalf("deploy %s failed: %v (%s)", wsApp, err, stderr)
	}

	states := map[string]*appTracker{
		"soak-a": newAppTracker(),
		"soak-b": newAppTracker(),
	}
	for _, app := range soakApps {
		raw := renderManifest(manifestOpts{App: app, Version: "init", Strategy: "blue-green", WithVolume: app == "soak-a"})
		if _, stderr, err := env.runAs(t.Context(), "sublet-runtime", raw,
			env.subletBin, "_server", "deploy", "--app", app, "--local", "--image", fx.imageV1, "--git-sha", "init"); err != nil {
			t.Fatalf("initial deploy %s failed: %v (%s)", app, err, stderr)
		}
		states[app].recordDeployOK(releaseExpectation{ver: "init", strategy: "blue-green", withVolume: app == "soak-a"})
	}

	prober := newLiveProber(env)
	prober.StartWithSwap(t.Context(), soakApps, wsApp, "soak-a")
	defer prober.Stop()
	for _, app := range soakApps {
		prober.SetStrictHTTPBodies(app, states[app].expectedBody())
	}

	// Wait for sibling WS readiness before restart (proves soak-ws is independently active).
	wsReadyDeadline := time.Now().Add(8 * time.Second)
	for prober.WSFramesOK() < 2 && time.Now().Before(wsReadyDeadline) {
		time.Sleep(100 * time.Millisecond)
	}
	wsBefore := prober.WSFramesOK()
	if wsBefore < 2 {
		t.Fatalf("expected sibling %s WS frames before restart >= 2, got %d", wsApp, wsBefore)
	}

	// 1. Continuous probe observation during Traefik restart.
	beforeAttempts := prober.HTTPAttempts()
	trSpan := env.events.Begin(soakEvent{Actor: "nemesis", Op: "traefik_restart", Batch: 1, Impact: "ingress"})
	if _, stderr, err := env.runAs(t.Context(), "root", "", "systemctl", "restart", "sublet-traefik.service"); err != nil {
		trSpan.End("error", err.Error())
		t.Fatalf("systemctl restart sublet-traefik.service failed: %v (%s)", err, stderr)
	}
	if err := waitTraefikStatus(t.Context(), wsApp+".sublet.test", http.StatusOK, 8*time.Second); err != nil {
		trSpan.End("error", err.Error())
		t.Fatalf("wsApp did not recover after Traefik restart: %v", err)
	}
	for _, app := range soakApps {
		if err := waitTraefikStatus(t.Context(), app+".sublet.test", http.StatusOK, 8*time.Second); err != nil {
			trSpan.End("error", err.Error())
			t.Fatalf("app %s did not recover after Traefik restart: %v", app, err)
		}
	}
	time.Sleep(300 * time.Millisecond)
	restartAttempts := prober.HTTPAttempts() - beforeAttempts
	trSpan.End("ok", "", func(ev *soakEvent) {
		ev.ProbeAttempts = restartAttempts
	})
	if restartAttempts <= 0 {
		t.Fatalf("expected HTTP probe attempts during Traefik restart > 0, got %d", restartAttempts)
	}
	// Assert sibling WS echo frames resume after restart.
	wsAfterDeadline := time.Now().Add(8 * time.Second)
	for prober.WSFramesOK() <= wsBefore && time.Now().Before(wsAfterDeadline) {
		time.Sleep(100 * time.Millisecond)
	}
	if prober.WSFramesOK() <= wsBefore {
		t.Fatalf("expected sibling %s WS frames to advance after restart (before=%d after=%d)", wsApp, wsBefore, prober.WSFramesOK())
	}

	// 2. SIGSTOP/SIGCONT Mode A (same-app flock holder+waiter in /proc/locks) and Mode B (shared-domain claim).
	modeAOK := false
	for attempt := range 3 {
		if nemesisPauseDeployContention(t.Context(), env, prober, rng, 1, 100+attempt, "soak-a", states, 1) {
			modeAOK = true
			break
		}
	}
	if !modeAOK || env.metrics.NemesisPauseSameApp.Load() < 1 {
		t.Fatalf("SIGSTOP Mode A (same-app flock holder+waiter) did not observe lock contention (count=%d)", env.metrics.NemesisPauseSameApp.Load())
	}

	modeBOK := false
	for attempt := range 3 {
		if nemesisPauseDeployContention(t.Context(), env, prober, rng, 1, 200+attempt, "soak-a", states, 2) {
			modeBOK = true
			break
		}
	}
	if !modeBOK || env.metrics.NemesisPauseDomainClaim.Load() < 1 {
		t.Fatalf("SIGSTOP Mode B (shared-domain pending claim) did not observe pre-resume rejection (count=%d)", env.metrics.NemesisPauseDomainClaim.Load())
	}

	// 3. Independent systemd-run watchdog survival test: arm the independent timer and
	//    SIGSTOP sublet-egress.service from a child subprocess that immediately kills itself
	//    with SIGKILL (no in-process SIGCONT). Leave the watchdog armed unless sublet-egress
	//    is positively confirmed running (State: R/S/D/I) and active.
	if egOut, _, egErr := env.runAs(t.Context(), "root", "", "systemctl", "is-active", "sublet-egress.service"); egErr == nil && strings.TrimSpace(egOut) == "active" {
		pidOut, _, pErr := env.runAs(t.Context(), "root", "", "systemctl", "show", "-p", "MainPID", "--value", "sublet-egress.service")
		if pErr == nil && strings.TrimSpace(pidOut) != "" && strings.TrimSpace(pidOut) != "0" {
			egPID := 0
			_, _ = fmt.Sscanf(strings.TrimSpace(pidOut), "%d", &egPID)
			if egPID <= 0 {
				t.Fatalf("unexpected sublet-egress MainPID %q", strings.TrimSpace(pidOut))
			}
			wdUnit := fmt.Sprintf("sublet-soak-resume-smoke-egress-%d", time.Now().UnixNano())
			// Child process arms independent timer, pauses sublet-egress.service, then SIGKILLs itself.
			childScript := fmt.Sprintf(
				`systemd-run --unit=%q --on-active=3s --timer-property=AccuracySec=1s --collect /bin/bash -c "systemctl kill -s CONT sublet-egress.service 2>/dev/null || true" && systemctl kill -s STOP sublet-egress.service && kill -9 $$`,
				wdUnit,
			)
			_, _, _ = env.runAs(t.Context(), "root", "", "bash", "-c", childScript)

			// Positively confirm sublet-egress entered State: T (stopped).
			stopDeadline := time.Now().Add(2 * time.Second)
			for readPIDState(egPID) != pidStateStopped && time.Now().Before(stopDeadline) {
				time.Sleep(50 * time.Millisecond)
			}
			if st := readPIDState(egPID); st != pidStateStopped {
				// Leave watchdog armed on early failure so sublet-egress is guaranteed to resume.
				t.Fatalf("expected sublet-egress MainPID %d to enter stopped state after child SIGSTOP, got state=%q", egPID, st)
			}

			// Do NOT send in-process SIGCONT; wait for the independent systemd timer to restore
			// MainPID positively to pidStateRunning AND systemd state active.
			wdDeadline := time.Now().Add(10 * time.Second)
			resumedOK := false
			for time.Now().Before(wdDeadline) {
				if readPIDState(egPID) == pidStateRunning {
					if stOut, _, sErr := env.runAs(t.Context(), "root", "", "systemctl", "is-active", "sublet-egress.service"); sErr == nil && strings.TrimSpace(stOut) == "active" {
						resumedOK = true
						break
					}
				}
				time.Sleep(200 * time.Millisecond)
			}
			if !resumedOK {
				// Leave watchdog armed on failure; also attempt best-effort SIGCONT before failing.
				_, _, _ = env.runAs(t.Context(), "root", "", "systemctl", "kill", "-s", "CONT", "sublet-egress.service")
				t.Fatalf("independent systemd-run watchdog did not positively restore sublet-egress MainPID %d to running+active within 10s (state=%q)", egPID, readPIDState(egPID))
			}
			// Only clean up the transient watchdog unit after positive running+active confirmation.
			_, _, _ = env.runAs(t.Context(), "root", "", "systemctl", "stop", wdUnit+".timer", wdUnit+".service")
			_, _, _ = env.runAs(t.Context(), "root", "", "systemctl", "reset-failed", wdUnit+".timer", wdUnit+".service")
			t.Logf("PASS: independent systemd-run watchdog restored sublet-egress MainPID %d after child SIGKILL", egPID)
		}
	}

	// 4. Async non-disruptive host nemeses overlapping live client deploys.
	asyncNem := newAsyncNemesisController(env, seed)
	asyncNem.minDelay = 400 * time.Millisecond
	asyncNem.maxDelay = 900 * time.Millisecond
	asyncNem.StartBatch(t.Context())
	for i := range 3 {
		ver := fmt.Sprintf("async%d", i)
		oldBody := states["soak-a"].expectedBody()
		prober.SetStrictHTTPBodies("soak-a", oldBody, states["soak-a"].expectedBodyFor(ver, false))
		span := env.events.Begin(soakEvent{Actor: "client", Op: "deploy", App: "soak-a", Batch: 1, Strategy: "blue-green", Version: ver})
		raw := renderManifest(manifestOpts{App: "soak-a", Version: ver, Strategy: "blue-green", WithVolume: true, BootDelay: "800ms"})
		_, stderr, err := env.runAs(t.Context(), "sublet-runtime", raw,
			env.subletBin, "_server", "deploy", "--app", "soak-a", "--local", "--image", fx.imageV2, "--git-sha", ver)
		if err != nil {
			span.End("error", err.Error())
			t.Fatalf("deploy %s under async nemesis failed: %v (%s)", ver, err, stderr)
		}
		span.End("ok", "")
		states["soak-a"].recordDeployOK(releaseExpectation{ver: ver, strategy: "blue-green", withVolume: true})
		prober.SetStrictHTTPBodies("soak-a", states["soak-a"].expectedBody())
	}
	asyncNem.StopBatch()

	// 5. Deterministic contention bursts with offline linearizability verification:
	//    - deploy + secret set + deploy (DomainClaimModel + AppMetaModel + domain parity)
	//    - deploy + secret set + maintenance on/off (OpMetaMaintenanceOn/Off)
	//    - deploy + secret set + stop/start (OpMetaStop/Start)
	runContentionBurstWithOp(t.Context(), env, prober, 1, 300, "soak-b", states["soak-b"], burstOpDeploy)
	runContentionBurstWithOp(t.Context(), env, prober, 1, 301, "soak-b", states["soak-b"], burstOpMaintenanceOn)
	runContentionBurstWithOp(t.Context(), env, prober, 1, 302, "soak-b", states["soak-b"], burstOpStop)
	linDom := env.metrics.LinearizabilityDomainChecks.Load()
	linMeta := env.metrics.LinearizabilityMetaChecks.Load()
	linOps := env.metrics.LinearizabilityOps.Load()
	linNotChecked := env.metrics.LinearizabilityNotChecked.Load()
	linInconclusive := env.metrics.LinearizabilityInconclusive.Load()
	if linDom < 3 || linMeta < 3 || linOps < 1 || linInconclusive != 0 {
		t.Fatalf("linearizability smoke check failed: domain=%d meta=%d ops=%d not_checked=%d inconclusive=%d (want domain>=3 meta>=3 ops>=1 inconclusive==0)",
			linDom, linMeta, linOps, linNotChecked, linInconclusive)
	}
	t.Logf("PASS: contention burst linearizability verified (domain=%d meta=%d ops=%d not_checked=%d inconclusive=%d)",
		linDom, linMeta, linOps, linNotChecked, linInconclusive)

	prober.Stop()
	overlaps := env.verifyAvailabilityAndOverlaps(1)
	if overlaps < 1 {
		t.Fatalf("expected async host nemesis to overlap >= 1 live client deploy, got %d", overlaps)
	}
	if n := env.failureCount(); n > 0 {
		last, _ := env.lastFailure()
		t.Fatalf("TestSoakJepsenSmoke recorded %d failure(s); last=[%s] %s", n, last.Category, last.Message)
	}
}
