//go:build linux && podman && soak

package soak_test

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/benalbrecht/sublet/internal/state"
	"hegel.dev/go/hegel"
)

type liveHegelSM struct {
	env    *soakEnv
	prober *liveProber
	ctx    context.Context
	round  int
	apps   []string
	seq    int
	states map[string]*appTracker
}

// failRule records a diagnostic bundle and event before failing the Hegel test case,
// so unconfirmed or drain-interrupted failures still preserve the original error and state.
func (m *liveHegelSM) failRule(tc hegel.TestCase, category, format string, args ...any) {
	m.env.recordFailure(m.round, category, format, args...)
	tc.Errorf(format, args...)
}

func (m *liveHegelSM) RuleDeploy(tc hegel.TestCase) {
	m.env.metrics.OpsTotal.Add(1)
	m.env.metrics.Deploys.Add(1)

	app := hegel.Draw(tc, hegel.SampledFrom(m.apps))
	st := m.states[app]
	strat := hegel.Draw(tc, hegel.SampledFrom([]string{"blue-green", "recreate"}))
	autoRollback := true
	if strat == "recreate" {
		autoRollback = hegel.Draw(tc, hegel.Booleans())
	}
	withAPIKeySecret := st.pendingHasAPIKey
	withVol := hegel.Draw(tc, hegel.Booleans())
	withFiles := hegel.Draw(tc, hegel.Booleans())
	withWorker := hegel.Draw(tc, hegel.Booleans())
	withCron := hegel.Draw(tc, hegel.Booleans())
	withCronVol := withCron && hegel.Draw(tc, hegel.Booleans())
	withAddon := hegel.Draw(tc, hegel.Booleans())
	withAddonHealth := withAddon && hegel.Draw(tc, hegel.Booleans())
	withAddonSecretEnv := withAddon && st.pendingHasAPIKey && hegel.Draw(tc, hegel.Booleans())
	addonBootDelay := ""
	if withAddonHealth && hegel.Draw(tc, hegel.Booleans()) {
		addonBootDelay = "300ms"
	}
	withO11y := false
	if m.env.hasO11y {
		withO11y = hegel.Draw(tc, hegel.Booleans())
	}
	faultChoices := []string{"none", "none", "none", "none", "healthcheck", "release"}
	if withAddon {
		faultChoices = append(faultChoices, "addon-health")
		if !st.pendingHasAPIKey {
			faultChoices = append(faultChoices, "missing-addon-secret")
		}
	}
	fault := hegel.Draw(tc, hegel.SampledFrom(faultChoices))
	if fault == "missing-addon-secret" {
		withAddonSecretEnv = true
	}

	m.seq++
	img := m.env.fixtures.imageV1
	if m.seq%2 == 0 {
		img = m.env.fixtures.imageV2
	}
	ver := fmt.Sprintf("h%d", m.seq)
	oldBody := st.expectedBody()
	candBody := st.expectedBodyFor(ver, withAPIKeySecret)
	wasLiveBG := strat == "blue-green" && st.isLive()
	var bgGateTok uint64
	if m.prober != nil {
		if wasLiveBG {
			m.prober.SetStrictHTTPBodies(app, oldBody, candBody)
			bgGateTok = m.prober.BeginBlueGreenDeploy(app)
		} else {
			m.prober.SetStrictHTTP(app, false)
		}
	}

	rel := ""
	if fault == "release" {
		rel = "release-fail"
	}
	addonImg := ""
	if withAddon {
		addonImg = m.env.fixtures.imageV1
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
		FailAddonHealth:      fault == "addon-health",
		AddonBootDelay:       addonBootDelay,
		FailHealth:           fault == "healthcheck",
		ReleaseHook:          rel,
	}
	raw := renderManifest(mOpts)
	stdinPayload, bundleFlags, encErr := encodeDeployStdin(raw, soakFilesFor(mOpts))
	if encErr != nil {
		m.failRule(tc, "hegel_deploy_encode", "encode bundle for %s: %v", app, encErr)
		return
	}

	m.env.logAction("hegel[r%d]: deploy %s ver=%s strat=%s auto_rb=%v vol=%v files=%v worker=%v cron=%v addon=%v addon_sec=%v addon_hc=%v o11y=%v fault=%s",
		m.round, app, ver, strat, autoRollback, withVol, withFiles, withWorker, withCron, withAddon, withAddonSecretEnv, withAddonHealth, withO11y, fault)
	deploySpan := m.env.events.Begin(soakEvent{
		Actor: "client", Op: "deploy", App: app, Batch: m.round,
		Strategy: strat, Version: ver, Detail: "fault=" + fault,
	})
	deployArgs := append([]string{m.env.subletBin, "_server", "deploy", "--app", app, "--local", "--image", img, "--git-sha", ver}, bundleFlags...)
	_, stderr, err := m.env.runAs(m.ctx, "sublet-runtime", stdinPayload, deployArgs...)
	finishBlueGreenDeployGate(m.ctx, m.env, m.prober, deploySpan, app, ver, err, bgGateTok)
	if fault == "none" {
		if err != nil {
			if m.prober != nil {
				m.prober.SetStrictHTTP(app, false)
			}
			m.failRule(tc, "hegel_deploy", "healthy deploy for %s (%s) failed: %v (%s)", app, strat, err, stderr)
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
			if err := checkTraefikBody(m.ctx, app+".sublet.test", wantBody); err != nil {
				if m.prober != nil {
					m.prober.SetStrictHTTP(app, false)
				}
				m.failRule(tc, "hegel_deploy_body", "post-deploy immediate Traefik check for %s failed: %v", app, err)
				return
			}
			if m.prober != nil {
				m.prober.SetStrictHTTPBodies(app, wantBody)
			}
		}
	} else {
		if err == nil {
			m.failRule(tc, "hegel_faulty_deploy", "faulty deploy (%s) for %s unexpectedly succeeded", fault, app)
		}
		if strat == "recreate" && !autoRollback && st.deployed && (fault == "healthcheck" || fault == "release") {
			st.stopped = false
			st.failed = true
			if m.prober != nil {
				m.prober.SetStrictHTTP(app, false)
			}
		} else if wasLiveBG && m.prober != nil {
			m.prober.SetStrictHTTPBodies(app, oldBody)
		}
	}
}

func (m *liveHegelSM) RuleSecret(tc hegel.TestCase) {
	m.env.metrics.OpsTotal.Add(1)
	m.env.metrics.Secrets.Add(1)

	app := hegel.Draw(tc, hegel.SampledFrom(m.apps))
	st := m.states[app]
	unset := hegel.Draw(tc, hegel.Booleans())
	if unset {
		if !st.deployed {
			return
		}
		m.env.logAction("hegel[r%d]: secret unset %s API_KEY", m.round, app)
		if _, stderr, err := m.env.runAs(m.ctx, "sublet-runtime", "", m.env.subletBin, "secret", "unset", "-a", app, "API_KEY"); err != nil {
			m.failRule(tc, "hegel_secret", "secret unset %s failed: %v (%s)", app, err, stderr)
			return
		}
		st.unsetSecret()
		return
	}
	m.seq++
	sentinel := fmt.Sprintf("SOAK_SENTINEL_H_%d", m.seq)
	m.env.trackSentinel(sentinel)
	useImport := hegel.Draw(tc, hegel.SampledFrom([]bool{false, false, true}))
	if useImport {
		m.env.metrics.SecretImports.Add(1)
		m.env.logAction("hegel[r%d]: secret import %s API_KEY=[REDACTED#%d]", m.round, app, m.seq)
		if _, stderr, err := m.env.runAs(m.ctx, "sublet-runtime", "API_KEY="+sentinel+"\n", m.env.subletBin, "secret", "import", "-a", app); err != nil {
			m.failRule(tc, "hegel_secret", "secret import %s failed: %v (%s)", app, err, stderr)
			return
		}
	} else {
		m.env.logAction("hegel[r%d]: secret set --stdin %s API_KEY=[REDACTED#%d]", m.round, app, m.seq)
		if _, stderr, err := m.env.runAs(m.ctx, "sublet-runtime", sentinel+"\n", m.env.subletBin, "secret", "set", "--stdin", "-a", app, "API_KEY"); err != nil {
			m.failRule(tc, "hegel_secret", "secret set --stdin %s failed: %v (%s)", app, err, stderr)
			return
		}
	}
	st.setSecret(sentinel)
}

func (m *liveHegelSM) RuleRedeploy(tc hegel.TestCase) {
	m.env.metrics.OpsTotal.Add(1)

	app := hegel.Draw(tc, hegel.SampledFrom(m.apps))
	st := m.states[app]
	if !st.deployed {
		m.env.logAction("hegel[r%d]: redeploy %s (expect rejected: undeployed)", m.round, app)
		_, stderr, err := m.env.runAs(m.ctx, "sublet-runtime", "", m.env.subletBin, "redeploy", "-a", app)
		if err == nil {
			m.failRule(tc, "hegel_redeploy", "redeploy %s unexpectedly succeeded while undeployed", app)
			return
		}
		low := strings.ToLower(stderr)
		if !strings.Contains(low, "no such file") && !strings.Contains(low, "not exist") &&
			!strings.Contains(low, "not found") && !strings.Contains(low, "undeployed") &&
			!strings.Contains(low, "no active release") {
			m.failRule(tc, "hegel_redeploy", "redeploy %s on undeployed app returned unexpected error: %v (%s)", app, err, stderr)
		}
		return
	}

	m.env.metrics.Redeploys.Add(1)
	curRel, hasCur := st.activeRelease()
	oldBody := st.expectedBody()
	candBody := st.expectedBodyFor(curRel.ver, curRel.withAPIKeySecret)
	wasLiveBG := st.isLive() && hasCur && curRel.strategy == "blue-green"
	var bgGateTok uint64
	if m.prober != nil {
		if wasLiveBG {
			m.prober.SetStrictHTTPBodies(app, oldBody, candBody)
			bgGateTok = m.prober.BeginBlueGreenDeploy(app)
		} else {
			m.prober.SetStrictHTTP(app, false)
		}
	}

	gitSHA := cmp.Or(curRel.gitSHA, curRel.ver)
	m.env.logAction("hegel[r%d]: redeploy %s ver=%s strat=%s stopped=%v maint=%v failed=%v",
		m.round, app, curRel.ver, curRel.strategy, st.stopped, st.maintenance, st.failed)
	redeploySpan := m.env.events.Begin(soakEvent{
		Actor: "client", Op: "redeploy", App: app, Batch: m.round,
		Strategy: curRel.strategy, Version: curRel.ver,
	})
	_, stderr, err := m.env.runAs(m.ctx, "sublet-runtime", "", m.env.subletBin, "redeploy", "-a", app)
	finishBlueGreenDeployGate(m.ctx, m.env, m.prober, redeploySpan, app, gitSHA, err, bgGateTok)
	expectMissingSec := hasCur && curRel.requiresAPIKey() && !st.pendingHasAPIKey
	if expectMissingSec {
		if err == nil {
			m.failRule(tc, "hegel_redeploy_missing_sec", "redeploy %s unexpectedly succeeded with unset referenced secret API_KEY", app)
		} else if !isMissingAPIKeyErr(stderr) {
			m.failRule(tc, "hegel_redeploy_missing_sec", "redeploy %s missing actionable secret hint: %v (%s)", app, err, stderr)
		}
		if wasLiveBG && m.prober != nil {
			m.prober.SetStrictHTTPBodies(app, oldBody)
		}
		return
	}
	if err != nil {
		if m.prober != nil {
			m.prober.SetStrictHTTP(app, false)
		}
		m.failRule(tc, "hegel_redeploy", "redeploy %s (%s) failed: %v (%s)", app, curRel.strategy, err, stderr)
		return
	}
	st.recordRedeployOK()
	if st.maintenance {
		if err := checkTraefikStatus(m.ctx, app+".sublet.test", http.StatusServiceUnavailable); err != nil {
			m.failRule(tc, "hegel_redeploy_maint", "post-redeploy maintenance 503 check for %s failed: %v", app, err)
		}
		return
	}
	wantBody := st.expectedBody()
	if err := checkTraefikBody(m.ctx, app+".sublet.test", wantBody); err != nil {
		if m.prober != nil {
			m.prober.SetStrictHTTP(app, false)
		}
		m.failRule(tc, "hegel_redeploy_body", "post-redeploy immediate Traefik check for %s failed: %v", app, err)
		return
	}
	if m.prober != nil {
		m.prober.SetStrictHTTPBodies(app, wantBody)
	}
}

func (m *liveHegelSM) RuleRollback(tc hegel.TestCase) {
	var eligible []string
	for _, a := range m.apps {
		if st := m.states[a]; st.deployed && st.deploysOK >= 2 {
			eligible = append(eligible, a)
		}
	}
	if len(eligible) == 0 {
		return
	}
	app := hegel.Draw(tc, hegel.SampledFrom(eligible))
	st := m.states[app]
	m.env.metrics.OpsTotal.Add(1)
	m.env.metrics.Rollbacks.Add(1)
	prevRel, hasPrev := st.prevRelease()
	if m.prober != nil {
		if st.isLive() && hasPrev && prevRel.strategy == "blue-green" {
			m.prober.SetStrictHTTPBodies(app, st.expectedBody(), st.expectedBodyFor(prevRel.ver, prevRel.withAPIKeySecret))
		} else {
			m.prober.SetStrictHTTP(app, false)
		}
	}
	m.env.logAction("hegel[r%d]: rollback %s", m.round, app)
	oldBody := st.expectedBody()
	wasLiveBG := st.isLive() && hasPrev && prevRel.strategy == "blue-green"
	_, stderr, err := m.env.runAs(m.ctx, "sublet-runtime", "", m.env.subletBin, "rollback", "-a", app)
	expectMissingSec := hasPrev && prevRel.requiresAPIKey() && !st.pendingHasAPIKey
	if expectMissingSec {
		if err == nil {
			m.failRule(tc, "hegel_rollback_missing_sec", "rollback %s unexpectedly succeeded with unset referenced secret API_KEY", app)
		} else if !isMissingAPIKeyErr(stderr) {
			m.failRule(tc, "hegel_rollback_missing_sec", "rollback %s missing actionable secret hint: %v (%s)", app, err, stderr)
		}
		if wasLiveBG && m.prober != nil {
			m.prober.SetStrictHTTPBodies(app, oldBody)
		}
		return
	}
	if err != nil {
		if m.prober != nil {
			m.prober.SetStrictHTTP(app, false)
		}
		m.failRule(tc, "hegel_rollback", "rollback %s failed: %v (%s)", app, err, stderr)
		return
	}
	st.recordRollbackOK()
	if !st.maintenance {
		wantBody := st.expectedBody()
		if err := checkTraefikBody(m.ctx, app+".sublet.test", wantBody); err != nil {
			if m.prober != nil {
				m.prober.SetStrictHTTP(app, false)
			}
			m.failRule(tc, "hegel_rollback_body", "post-rollback immediate Traefik check for %s failed: %v", app, err)
			return
		}
		if m.prober != nil {
			m.prober.SetStrictHTTPBodies(app, wantBody)
		}
	}
}

func (m *liveHegelSM) RuleLifecycle(tc hegel.TestCase) {
	m.env.metrics.OpsTotal.Add(1)

	app := hegel.Draw(tc, hegel.SampledFrom(m.apps))
	st := m.states[app]
	if !st.deployed {
		return
	}
	op := hegel.Draw(tc, hegel.SampledFrom([]string{"maint-on", "maint-off", "stop", "start", "prune", "run-cron"}))
	switch op {
	case "maint-on":
		m.env.metrics.Maintenance.Add(1)
		expectOK := !st.stopped && !st.failed
		if m.prober != nil && expectOK {
			m.prober.SetStrictHTTP(app, false)
		}
		m.env.logAction("hegel[r%d]: maintenance %s on (expectOK=%v)", m.round, app, expectOK)
		_, stderr, err := m.env.runAs(m.ctx, "sublet-runtime", "", m.env.subletBin, "maintenance", "-a", app, "on")
		if expectOK {
			if err != nil {
				m.failRule(tc, "hegel_maint", "maintenance %s on failed: %v (%s)", app, err, stderr)
				return
			}
			st.maintenance = true
			if err := checkTraefikStatus(m.ctx, app+".sublet.test", http.StatusServiceUnavailable); err != nil {
				m.failRule(tc, "hegel_maint", "maintenance %s on immediate 503 check failed: %v", app, err)
			}
		} else if err == nil {
			m.failRule(tc, "hegel_maint", "maintenance %s on unexpectedly succeeded (stopped=%v failed=%v)", app, st.stopped, st.failed)
		}
	case "maint-off":
		m.env.metrics.Maintenance.Add(1)
		expectOK := !st.stopped && !st.failed
		m.env.logAction("hegel[r%d]: maintenance %s off (expectOK=%v)", m.round, app, expectOK)
		_, stderr, err := m.env.runAs(m.ctx, "sublet-runtime", "", m.env.subletBin, "maintenance", "-a", app, "off")
		if expectOK {
			if err != nil {
				m.failRule(tc, "hegel_maint", "maintenance %s off failed: %v (%s)", app, err, stderr)
				return
			}
			st.maintenance = false
			wantBody := st.expectedBody()
			if err := checkTraefikBody(m.ctx, app+".sublet.test", wantBody); err != nil {
				if m.prober != nil {
					m.prober.SetStrictHTTP(app, false)
				}
				m.failRule(tc, "hegel_maint", "maintenance %s off immediate Traefik check failed: %v", app, err)
				return
			}
			if m.prober != nil {
				m.prober.SetStrictHTTPBodies(app, wantBody)
			}
		} else if err == nil {
			m.failRule(tc, "hegel_maint", "maintenance %s off unexpectedly succeeded (stopped=%v failed=%v)", app, st.stopped, st.failed)
		}
	case "stop":
		m.env.metrics.StopStart.Add(1)
		expectOK := !st.failed
		if m.prober != nil && expectOK {
			m.prober.SetStrictHTTP(app, false)
		}
		m.env.logAction("hegel[r%d]: stop %s (expectOK=%v)", m.round, app, expectOK)
		_, stderr, err := m.env.runAs(m.ctx, "sublet-runtime", "", m.env.subletBin, "stop", "-a", app)
		if expectOK {
			if err != nil {
				m.failRule(tc, "hegel_stop", "stop %s failed: %v (%s)", app, err, stderr)
				return
			}
			st.stopped = true
		} else if err == nil {
			m.failRule(tc, "hegel_stop", "stop %s unexpectedly succeeded while in failed state", app)
		}
	case "start":
		m.env.metrics.StopStart.Add(1)
		expectOK := !st.failed
		m.env.logAction("hegel[r%d]: start %s (expectOK=%v)", m.round, app, expectOK)
		_, stderr, err := m.env.runAs(m.ctx, "sublet-runtime", "", m.env.subletBin, "start", "-a", app)
		if expectOK {
			if err != nil {
				m.failRule(tc, "hegel_start", "start %s failed: %v (%s)", app, err, stderr)
				return
			}
			st.stopped = false
			st.failed = false
			if !st.maintenance {
				wantBody := st.expectedBody()
				if err := checkTraefikBody(m.ctx, app+".sublet.test", wantBody); err != nil {
					if m.prober != nil {
						m.prober.SetStrictHTTP(app, false)
					}
					m.failRule(tc, "hegel_start", "start %s immediate Traefik check failed: %v", app, err)
					return
				}
				if m.prober != nil {
					m.prober.SetStrictHTTPBodies(app, wantBody)
				}
			}
		} else if err == nil {
			m.failRule(tc, "hegel_start", "start %s unexpectedly succeeded while in failed state", app)
		}
	case "prune":
		m.env.metrics.Prunes.Add(1)
		m.env.logAction("hegel[r%d]: _prune --role runtime", m.round)
		if _, stderr, err := m.env.runAs(m.ctx, "sublet-runtime", "", m.env.subletBin, "_prune", "--role", "runtime"); err != nil {
			m.failRule(tc, "hegel_prune", "_prune runtime failed: %v (%s)", err, stderr)
		}
	case "run-cron":
		m.runHegelCronService(tc, app, st)
	}
}

func (m *liveHegelSM) runHegelCronService(tc hegel.TestCase, app string, st *appTracker) {
	curRel, hasCur := st.activeRelease()
	if !st.isLive() || !hasCur || !curRel.withCron {
		return
	}
	m.env.logAction("hegel[r%d]: run --service cron:tick %s (vol=%v files=%v)", m.round, app, curRel.withCronVol, curRel.withFiles)
	out, stderr, err := m.env.runAs(m.ctx, "sublet-runtime", "", m.env.subletBin, "run", "-a", app, "--service", "cron:tick")
	if err != nil || !strings.HasPrefix(strings.TrimSpace(out), "CRON_OK:") {
		m.failRule(tc, "hegel_run_cron", "sublet run --service cron:tick %s failed: out=%q err=%v (%s)", app, out, err, stderr)
		return
	}
	if curRel.withCronVol {
		readOut, readErrStr, readErr := m.env.runAs(m.ctx, "sublet-runtime", "", m.env.subletBin, "run", "-a", app, "--service", "cron:tick", "--", "read", "/cron-data/marker.txt")
		if readErr != nil || !strings.Contains(readOut, "READ: cron-ok") {
			m.failRule(tc, "hegel_run_cron_vol", "sublet run --service cron:tick volume read %s failed: out=%q err=%v (%s)", app, readOut, readErr, readErrStr)
		}
	}
}

// RuleNemesis injects deterministic, state-based faults into Hegel sequences so
// Hegel can shrink container-kill, external-stop drift, daemon-reload, and egress-reload
// regressions without wall-clock SIGKILL non-determinism.
func (m *liveHegelSM) RuleNemesis(tc hegel.TestCase) {
	kind := hegel.Draw(tc, hegel.SampledFrom([]string{"kill-ctr", "ext-stop", "daemon-reload", "reload-egress"}))
	m.env.metrics.OpsTotal.Add(1)

	switch kind {
	case "kill-ctr":
		app := hegel.Draw(tc, hegel.SampledFrom(m.apps))
		st := m.states[app]
		tc.Assume(st.deployed && !st.stopped && !st.failed)
		m.env.metrics.HegelNemeses.Add(1)
		m.env.metrics.NemesisKillCtr.Add(1)
		if m.prober != nil {
			m.prober.SetStrictHTTP(app, false)
		}
		m.env.logAction("hegel[r%d]: nemesis podman kill web container for %s", m.round, app)
		_, _, _ = m.env.runAs(m.ctx, "sublet-runtime", "", "bash", "-c", fmt.Sprintf(
			`export XDG_RUNTIME_DIR=/run/user/$(id -u)
			for c in $(podman ps -q --filter "name=app_%s_web"); do podman kill "$c" 2>/dev/null || true; done`, app))
		if !st.maintenance {
			wantBody := st.expectedBody()
			if err := waitTraefikBody(m.ctx, app+".sublet.test", wantBody, 10*time.Second); err != nil {
				m.failRule(tc, "hegel_nemesis_kill_ctr", "hegel nemesis kill-ctr: %s did not revive with body %q: %v", app, wantBody, err)
				return
			}
			if m.prober != nil {
				m.prober.SetStrictHTTPBodies(app, wantBody)
			}
		} else if meta, pres, err := m.env.readMeta(m.ctx, app); err == nil && pres == PresencePresent && soakActivePort(meta) >= state.MinAppPort {
			if err := waitDirectHealth(m.ctx, soakActivePort(meta), 10*time.Second); err != nil {
				m.failRule(tc, "hegel_nemesis_kill_ctr", "hegel nemesis kill-ctr: maintenance-mode %s did not revive: %v", app, err)
			}
		}

	case "ext-stop":
		app := hegel.Draw(tc, hegel.SampledFrom(m.apps))
		st := m.states[app]
		tc.Assume(st.deployed && !st.stopped && !st.failed)
		meta, pres, err := m.env.readMeta(m.ctx, app)
		if err != nil || pres != PresencePresent || meta.ActiveSlot == "" {
			return
		}
		m.env.metrics.HegelNemeses.Add(1)
		m.env.metrics.NemesisDriftCheck.Add(1)

		roles := []string{"web"}
		if st.withWorker {
			roles = append(roles, "worker:bg")
		}
		if st.withAddon {
			roles = append(roles, "addon:cache")
		}
		targetRole := hegel.Draw(tc, hegel.SampledFrom(roles))
		svc, wantToken := externalStopTargetInfo(app, meta.ActiveSlot, targetRole)
		if targetRole == "web" && m.prober != nil {
			m.prober.SetStrictHTTP(app, false)
		}
		m.env.logAction("hegel[r%d]: nemesis external systemctl stop %s (role=%s) -> verify drift -> start", m.round, svc, targetRole)
		_, _, _ = m.env.runAs(m.ctx, "sublet-runtime", "", "bash", "-c", fmt.Sprintf(
			`export XDG_RUNTIME_DIR=/run/user/$(id -u) DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/$(id -u)/bus; systemctl --user stop %q`, svc))

		statusOut, _, sErr := m.env.runAs(m.ctx, "sublet-runtime", "", m.env.subletBin, "status", "--json")
		if sErr != nil || !statusJSONHasRoleDrift(statusOut, app, targetRole) {
			m.failRule(tc, "hegel_nemesis_ext_stop", "hegel nemesis ext-stop: sublet status --json did not flag %q drift for %s:\n%s", wantToken, svc, statusOut)
		}
		if targetRole == "addon:cache" && soakActivePort(meta) >= state.MinAppPort {
			if err := checkAddonEndpointDown(m.ctx, soakActivePort(meta)); err != nil {
				m.failRule(tc, "hegel_nemesis_ext_stop", "hegel nemesis ext-stop: GET /addon on %s unexpectedly succeeded while %s was stopped: %v", app, svc, err)
			}
		}
		if _, stderr, startErr := m.env.runAs(m.ctx, "sublet-runtime", "", m.env.subletBin, "start", "-a", app); startErr != nil {
			m.failRule(tc, "hegel_nemesis_ext_stop", "hegel nemesis ext-stop: sublet start %s recovery failed: %v (%s)", app, startErr, stderr)
			return
		}
		beforeDrift := m.env.failureCount()
		m.env.checkStatusNoDrift(m.ctx, m.round, []string{app})
		if m.env.failureCount() > beforeDrift {
			if last, ok := m.env.lastFailure(); ok {
				tc.Errorf("hegel nemesis ext-stop: status drift persisted after start [%s]: %s", last.Category, last.Message)
			}
			return
		}
		if targetRole == "addon:cache" && soakActivePort(meta) >= state.MinAppPort {
			if _, err := pollAddonEndpoint(m.ctx, soakActivePort(meta), 5*time.Second); err != nil {
				m.failRule(tc, "hegel_nemesis_ext_stop", "hegel nemesis ext-stop: GET /addon on %s did not recover after start: %v", app, err)
				return
			}
		}
		if targetRole == "web" && !st.maintenance {
			wantBody := st.expectedBody()
			if err := checkTraefikBody(m.ctx, app+".sublet.test", wantBody); err != nil {
				m.failRule(tc, "hegel_nemesis_ext_stop", "hegel nemesis ext-stop: post-start Traefik check for %s failed: %v", app, err)
				return
			}
			if m.prober != nil {
				m.prober.SetStrictHTTPBodies(app, wantBody)
			}
		}

	case "daemon-reload":
		m.env.metrics.HegelNemeses.Add(1)
		m.env.metrics.NemesisReload.Add(1)
		m.env.logAction("hegel[r%d]: nemesis systemctl --user daemon-reload", m.round)
		if _, stderr, err := m.env.runAs(m.ctx, "sublet-runtime", "", "bash", "-c",
			`export XDG_RUNTIME_DIR=/run/user/$(id -u) DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/$(id -u)/bus; systemctl --user daemon-reload`); err != nil {
			m.failRule(tc, "hegel_nemesis_reload", "hegel nemesis daemon-reload failed: %v (%s)", err, stderr)
		}

	case "reload-egress":
		out, _, err := m.env.runAs(m.ctx, "root", "", "systemctl", "is-active", "sublet-egress.service")
		if err != nil || strings.TrimSpace(out) != "active" {
			return
		}
		m.env.metrics.HegelNemeses.Add(1)
		m.env.metrics.NemesisEgress.Add(1)
		m.env.logAction("hegel[r%d]: nemesis systemctl reload sublet-egress.service", m.round)
		if _, stderr, rErr := m.env.runAs(m.ctx, "root", "", "systemctl", "reload", "sublet-egress.service"); rErr != nil {
			m.failRule(tc, "hegel_nemesis_egress", "hegel nemesis reload sublet-egress.service failed: %v (%s)", rErr, stderr)
			return
		}
		if stOut, _, sErr := m.env.runAs(m.ctx, "root", "", "systemctl", "is-active", "sublet-egress.service"); sErr != nil || strings.TrimSpace(stOut) != "active" {
			m.failRule(tc, "hegel_nemesis_egress", "hegel nemesis sublet-egress.service not active after reload: state=%q err=%v", strings.TrimSpace(stOut), sErr)
		}
	}
}

func (m *liveHegelSM) InvariantAppConsistency(tc hegel.TestCase) {
	before := m.env.failureCount()
	for _, app := range m.apps {
		m.env.checkAppConsistency(m.ctx, m.round, app)
	}
	if m.env.failureCount() > before {
		if last, ok := m.env.lastFailure(); ok {
			tc.Errorf("app consistency invariant failed [%s]: %s", last.Category, last.Message)
		}
	}
}

func (m *liveHegelSM) InvariantStatusNoDrift(tc hegel.TestCase) {
	before := m.env.failureCount()
	m.env.checkStatusNoDrift(m.ctx, m.round, m.apps)
	if m.env.failureCount() > before {
		if last, ok := m.env.lastFailure(); ok {
			tc.Errorf("status drift invariant failed [%s]: %s", last.Category, last.Message)
		}
	}
}

func (m *liveHegelSM) InvariantNoSecretLeaks(tc hegel.TestCase) {
	before := m.env.failureCount()
	m.env.checkNoSecretLeaks(m.ctx, m.round)
	if m.env.failureCount() > before {
		if last, ok := m.env.lastFailure(); ok {
			tc.Errorf("secret leak invariant failed [%s]: %s", last.Category, last.Message)
		}
	}
}

// shouldStopHegelCaseOnDrain controls Hegel callback behavior once graceful drain is requested.
// Before any failure in the round, it returns true so the callback exits early as a no-op.
// Once a failure has occurred in the round, it allows confirmation/shrinking replays up to
// shrinkBudget, then rejects further replays via ht.Assume(false) rather than returning a
// fake pass (which would otherwise turn a real failure into "failed 0 of 10 replays").
func shouldStopHegelCaseOnDrain(ht *hegel.T, roundSawFail bool, shrinkDeadline *time.Time, shrinkBudget time.Duration) bool {
	if !soakDrainRequested() {
		return false
	}
	if !roundSawFail {
		return true
	}
	if shrinkDeadline.IsZero() {
		*shrinkDeadline = time.Now().Add(shrinkBudget)
	}
	if !time.Now().Before(*shrinkDeadline) {
		ht.Assume(false)
	}
	return false
}

func TestSoakHegelLifecycle(t *testing.T) {
	if soakDrainRequested() {
		t.Skip("drain requested before test start")
	}
	hegelDur := envDuration("SOAK_HEGEL_DURATION", 0)
	cases := envInt("SOAK_HEGEL_CASES", 3)
	if hegelDur == 0 && cases == 0 {
		t.Skip("SOAK_HEGEL_CASES=0 and SOAK_HEGEL_DURATION unset; skipping Hegel soak")
	}
	steps := envInt("SOAK_HEGEL_STEPS", 10)

	seed := envSeed()
	t.Logf("Starting Hegel soak: seed=%d cases=%d duration=%s steps=%d", seed, cases, hegelDur, steps)

	apps := []string{"soak-h", "soak-h-v2"}
	const wsApp = "soak-h-ws"
	env := newSoakEnv(t, "hegel", seed, apps, wsApp)
	env.maxBundlesPerBatch = 3 // cap shrink-replay bundles per round so later rounds keep slots
	env.forceCleanupAll()

	fx, err := env.buildFixtures(t.Context())
	if err != nil {
		t.Fatalf("build fixtures: %v", err)
	}
	env.fixtures = fx

	// Deploy untouched sibling WebSocket app once and run live HTTP/WS probers during Hegel churn.
	wsManifest := renderManifest(manifestOpts{App: wsApp, Version: "hws-v1", Strategy: "blue-green"})
	if _, stderr, err := env.runAs(t.Context(), "sublet-runtime", wsManifest,
		env.subletBin, "_server", "deploy", "--app", wsApp, "--local", "--image", fx.imageV1, "--git-sha", "hwsv1"); err != nil {
		t.Fatalf("deploy sibling wsApp %s failed: %v (%s)", wsApp, err, stderr)
	}
	if err := checkTraefikStatus(t.Context(), wsApp+".sublet.test", http.StatusOK); err != nil {
		t.Fatalf("wsApp route not ready: %v", err)
	}
	env.baselineMount = env.countFuseMounts(t.Context())

	prober := newLiveProber(env)
	prober.Start(t.Context(), apps, wsApp)
	defer prober.Stop()

	// Continue-on-failure Hegel runner: libhegel transitions from generation to shrinking
	// on the first failing case within a single hegel.Test call. Running inside per-round
	// subtests with fresh seeds and WithDatabase("") lets Hegel shrink each failure cleanly
	// while still exhausting the full SOAK_HEGEL_CASES or SOAK_HEGEL_DURATION budget.
	const durationChunkCases = 10
	start := time.Now()
	var deadline time.Time
	if hegelDur > 0 {
		deadline = start.Add(hegelDur)
	}

	remaining := cases
	rounds := 0
	totalPassed := 0
	failedRounds := 0
	for round := 1; t.Context().Err() == nil && !soakDrainRequested(); round++ {
		var roundBudget int
		if hegelDur > 0 {
			if !time.Now().Before(deadline) {
				break
			}
			roundBudget = durationChunkCases
		} else {
			if remaining <= 0 {
				break
			}
			roundBudget = remaining
		}

		rounds = round
		env.metrics.Batches.Store(int64(round))
		env.logAction("=== HEGEL ROUND %d START ===", round)
		roundSeed := seed + int64(round-1)
		passingBeforeFail := 0
		roundSawFail := false
		roundSubtestFailed := false
		const drainShrinkBudget = 60 * time.Second
		var drainShrinkDeadline time.Time

		t.Run(fmt.Sprintf("round_%d", round), func(st *testing.T) {
			defer func() {
				roundSubtestFailed = st.Failed()
			}()
			hegel.Test(st, func(ht *hegel.T) {
				completed := false
				defer func() {
					if !completed {
						roundSawFail = true
					}
				}()
				if shouldStopHegelCaseOnDrain(ht, roundSawFail, &drainShrinkDeadline, drainShrinkBudget) {
					completed = true
					return
				}

				for _, app := range apps {
					prober.SetStrictHTTP(app, false)
				}
				env.cleanupApps(apps)
				states := make(map[string]*appTracker, len(apps))
				for _, app := range apps {
					states[app] = newAppTracker()
				}
				sm := &liveHegelSM{
					env:    env,
					prober: prober,
					ctx:    t.Context(),
					round:  round,
					apps:   apps,
					states: states,
				}
				hegel.RunStateful(ht, sm,
					hegel.WithStatefulStepCount(steps),
					hegel.WithAlwaysCheckInvariants(
						"InvariantAppConsistency",
						"InvariantStatusNoDrift",
						"InvariantNoSecretLeaks",
					),
				)

				for _, app := range apps {
					prober.SetStrictHTTP(app, false)
				}

				// Verify exact `sublet releases --json` parity before the isolation prep deploy.
				beforeRel := env.failureCount()
				for _, app := range apps {
					env.checkReleasesParity(t.Context(), round, app, sm.states[app], true)
				}
				if env.failureCount() > beforeRel {
					if last, ok := env.lastFailure(); ok {
						ht.Errorf("end-of-case releases parity check failed [%s]: %s", last.Category, last.Message)
					}
				}

				// End-of-case Tier 3 isolation, privilege-separation, and stats checks under Hegel churn.
				targetApp := apps[0]
				targetSt := sm.states[targetApp]
				if !targetSt.deployed || targetSt.stopped || targetSt.failed || !targetSt.withVolume {
					isoManifest := renderManifest(manifestOpts{
						App:              targetApp,
						Version:          fmt.Sprintf("h-iso-%d", round),
						Strategy:         "blue-green",
						WithAPIKeySecret: targetSt.pendingHasAPIKey,
						WithVolume:       true,
					})
					if _, stderr, dErr := env.runAs(t.Context(), "sublet-runtime", isoManifest,
						env.subletBin, "_server", "deploy", "--app", targetApp, "--local", "--image", fx.imageV1, "--git-sha", fmt.Sprintf("hiso%d", round)); dErr != nil {
						env.recordFailure(round, "hegel_iso_prep", "hegel isolation prep deploy %s failed: %v (%s)", targetApp, dErr, stderr)
						ht.Errorf("hegel isolation prep deploy %s failed: %v (%s)", targetApp, dErr, stderr)
					} else {
						targetSt.recordDeployOK(releaseExpectation{
							ver:              fmt.Sprintf("h-iso-%d", round),
							gitSHA:           fmt.Sprintf("hiso%d", round),
							strategy:         "blue-green",
							withAPIKeySecret: targetSt.pendingHasAPIKey,
							withVolume:       true,
						})
					}
				}
				beforeIso := env.failureCount()
				env.checkCrossAppInvariants(t.Context(), round, env.allManagedApps())
				env.checkIsolationUnderChurn(t.Context(), round, targetApp)
				env.checkSecurityBoundaries(t.Context(), round, targetApp)
				env.checkStatsHealth(t.Context(), round)
				if env.failureCount() > beforeIso {
					if last, ok := env.lastFailure(); ok {
						ht.Errorf("end-of-case isolation/security check failed [%s]: %s", last.Category, last.Message)
					}
				}

				// End-of-case zero-leak verification.
				for _, app := range apps {
					env.metrics.Removes.Add(1)
					_, _, _ = env.runAs(t.Context(), "sublet-runtime", "", env.subletBin, "rm", "--purge-data", "--yes", app)
				}
				before := env.failureCount()
				env.checkZeroLeaks(t.Context(), round, apps)
				if env.failureCount() > before {
					if last, ok := env.lastFailure(); ok {
						ht.Errorf("zero-leak sweep failed [%s]: %s", last.Category, last.Message)
					}
				}
				for _, app := range apps {
					_, _, _ = env.runAs(t.Context(), "root", "", "rm", "-rf", "/var/lib/sublet/telemetry/apps/"+app)
				}

				completed = true
				if !roundSawFail {
					passingBeforeFail++
				}
			},
				hegel.WithTestCases(roundBudget),
				hegel.WithSeed(roundSeed),
				hegel.WithDatabase(""),
				hegel.WithReportMultipleFailures(true),
				hegel.SuppressHealthCheck(hegel.AllHealthChecks()...),
			)
		})

		if !soakDrainRequested() {
			env.checkStatsIngestionAndSSE(t.Context(), round)
		}

		totalPassed += passingBeforeFail
		if !roundSubtestFailed && !roundSawFail {
			if hegelDur > 0 {
				continue
			}
			break // all remaining cases passed in this round
		}
		failedRounds++
		if hegelDur == 0 {
			consumed := passingBeforeFail + 1
			remaining -= consumed
		}
	}

	prober.Stop()
	elapsed := time.Since(start)
	if !soakDrainRequested() && hegelDur >= 4*time.Minute {
		gates := map[string]int64{
			"deploys":          env.metrics.Deploys.Load(),
			"redeploys":        env.metrics.Redeploys.Load(),
			"rollbacks":        env.metrics.Rollbacks.Load(),
			"secrets":          env.metrics.Secrets.Load(),
			"secret_imports":   env.metrics.SecretImports.Load(),
			"body_assertions":  env.metrics.BodyAssertions.Load(),
			"addon_checks":     env.metrics.AddonChecks.Load(),
			"worker_checks":    env.metrics.WorkerChecks.Load(),
			"cron_checks":      env.metrics.CronChecks.Load(),
			"releases_checks":  env.metrics.ReleasesChecks.Load(),
			"hegel_nemeses":    env.metrics.HegelNemeses.Load(),
			"isolation_checks": env.metrics.IsolationChecks.Load(),
			"zero_leak_sweeps": env.metrics.ZeroLeakSweeps.Load(),
		}
		if env.hasO11y {
			gates["o11y_checks"] = env.metrics.O11yChecks.Load()
		}
		env.checkCoverageGates(t, gates)
	}
	if env.failureCount() > 0 {
		t.Errorf("Hegel soak recorded %d background/checker failure(s) (http_5xx=%d body_err=%d ws_drops=%d)",
			env.failureCount(), prober.httpUnexpected5xx.Load(), prober.httpBodyMismatches.Load(), prober.wsUnexpectedDrops.Load())
	}
	extraFailures := 0
	if env.failureCount() == 0 {
		extraFailures = failedRounds
	}
	env.appendHistory("hegel", elapsed, int64(rounds), int64(totalPassed+failedRounds), prober, extraFailures)
	t.Logf("Hegel soak summary: seed=%d elapsed=%s rounds=%d passed_cases=%d cases_budget=%d duration_budget=%s failed_rounds=%d redeploys=%d rollbacks=%d secret_imports=%d hegel_nemeses=%d addon=%d o11y=%d worker=%d cron=%d releases=%d http_req=%d http_5xx=%d body_assert=%d body_err=%d ws_frames=%d ws_drops=%d isolation=%d",
		seed, elapsed.Round(time.Millisecond), rounds, totalPassed, cases, hegelDur, failedRounds,
		env.metrics.Redeploys.Load(), env.metrics.Rollbacks.Load(), env.metrics.SecretImports.Load(), env.metrics.HegelNemeses.Load(),
		env.metrics.AddonChecks.Load(), env.metrics.O11yChecks.Load(), env.metrics.WorkerChecks.Load(), env.metrics.CronChecks.Load(),
		env.metrics.ReleasesChecks.Load(),
		prober.httpTotal.Load(), prober.httpUnexpected5xx.Load(), env.metrics.BodyAssertions.Load(), prober.httpBodyMismatches.Load(),
		prober.wsFrames.Load(), prober.wsUnexpectedDrops.Load(),
		env.metrics.IsolationChecks.Load())
}

// ============================================================================
// Mode B: Timed Mini-Jepsen Chaos Soak (continue-on-error for full 8h+)
// ============================================================================
