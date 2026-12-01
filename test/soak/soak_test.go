//go:build linux && podman && soak

package soak_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"hegel.dev/go/hegel"

	"github.com/benalbrecht/sublet/internal/state"
)

func envInt(key string, def int) int {
	if raw := strings.TrimSpace(os.Getenv(key)); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n >= 0 {
			return n
		}
	}
	return def
}

func envDuration(key string, def time.Duration) time.Duration {
	if raw := strings.TrimSpace(os.Getenv(key)); raw != "" {
		if d, err := time.ParseDuration(raw); err == nil && d > 0 {
			return d
		}
	}
	return def
}

func envSeed() int64 {
	if raw := strings.TrimSpace(os.Getenv("SOAK_SEED")); raw != "" {
		if n, err := strconv.ParseInt(raw, 10, 64); err == nil {
			return n
		}
	}
	return time.Now().UTC().UnixNano()
}

type manifestOpts struct {
	App          string
	Version      string
	Strategy     string // "blue-green" or "recreate"
	AutoRollback bool
	WithVolume   bool
	WithWorker   bool
	WithCron     bool
	WithAddonImg string // non-empty adds [addons.cache] running `/app addon`
	FailHealth   bool
	ReleaseHook  string // "", "/app release-ok", "/app release-fail"
}

func renderManifest(o manifestOpts) string {
	var b strings.Builder
	fmt.Fprintf(&b, "app = %q\n", o.App)
	fmt.Fprintf(&b, "domains = [%q]\n\n", o.App+".sublet.test")
	fmt.Fprintf(&b, "[env]\nAPP_VER = %q\n", o.Version)
	if o.FailHealth {
		fmt.Fprintf(&b, "FAIL_HEALTH = \"1\"\n")
	}
	fmt.Fprintf(&b, "\n[deploy]\nstrategy = %q\n", o.Strategy)
	if o.Strategy == "recreate" && !o.AutoRollback {
		fmt.Fprintf(&b, "auto_rollback = false\n")
	}
	if o.FailHealth {
		// Short timeout so intentional healthcheck failure steps finish quickly.
		fmt.Fprintf(&b, "deploy_timeout = \"3s\"\n")
	} else {
		fmt.Fprintf(&b, "deploy_timeout = \"20s\"\n")
	}
	fmt.Fprintf(&b, "drain_timeout = \"5s\"\n")
	if o.ReleaseHook != "" {
		// Use exec/argv array form so FROM scratch images work without /bin/sh.
		parts := strings.Fields(o.ReleaseHook)
		quoted := make([]string, len(parts))
		for i, p := range parts {
			quoted[i] = fmt.Sprintf("%q", p)
		}
		fmt.Fprintf(&b, "release = [%s]\n", strings.Join(quoted, ", "))
	}
	fmt.Fprintf(&b, "\n[web]\nport = 3000\nhealthcheck = \"/healthz\"\n")
	if o.WithVolume {
		fmt.Fprintf(&b, "volumes = [\"data:/data\"]\n")
	}
	if o.WithWorker {
		fmt.Fprintf(&b, "\n[workers.bg]\ncommand = [\"/app\", \"worker\"]\n")
	}
	if o.WithCron {
		fmt.Fprintf(&b, "\n[cron.tick]\non_calendar = \"daily\"\ncommand = [\"/app\", \"release-ok\"]\n")
	}
	if o.WithAddonImg != "" {
		fmt.Fprintf(&b, "\n[addons.cache]\nimage = %q\ncommand = \"addon\"\n", o.WithAddonImg)
	}
	return b.String()
}

func waitTraefikStatus(ctx context.Context, host string, wantStatus int, timeout time.Duration) error {
	client := traefikHTTPClient(host)
	deadline := time.Now().Add(timeout)
	var lastStatus int
	var lastErr error
	for time.Now().Before(deadline) && ctx.Err() == nil {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+host+"/", nil)
		resp, err := client.Do(req)
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			lastStatus = resp.StatusCode
			if resp.StatusCode == wantStatus {
				return nil
			}
		} else {
			lastErr = err
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("timed out waiting for https://%s/ status=%d (last status=%d err=%v)", host, wantStatus, lastStatus, lastErr)
}

func waitDirectHealth(ctx context.Context, port int, timeout time.Duration) error {
	client := &http.Client{Timeout: 2 * time.Second}
	url := fmt.Sprintf("http://127.0.0.1:%d/healthz", port)
	deadline := time.Now().Add(timeout)
	var lastStatus int
	var lastErr error
	for time.Now().Before(deadline) && ctx.Err() == nil {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		resp, err := client.Do(req)
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			lastStatus = resp.StatusCode
			if resp.StatusCode == http.StatusOK {
				return nil
			}
		} else {
			lastErr = err
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("timed out waiting for %s (last status=%d err=%v)", url, lastStatus, lastErr)
}

// ============================================================================
// Shared Shadow State Model (used by both Hegel and Chaos suites)
// ============================================================================

type releaseExpectation struct {
	ver        string
	secretHash string
	withVolume bool
	withWorker bool
	withCron   bool
	withAddon  bool
}

func secretHash(val string) string {
	sum := sha256.Sum256([]byte(val))
	return hex.EncodeToString(sum[:8])
}

type appTracker struct {
	deployed    bool
	stopped     bool
	failed      bool
	maintenance bool
	withVolume  bool
	withWorker  bool
	withCron    bool
	withAddon   bool
	deploysOK   int

	pendingSecretHash string // updated immediately on secret set/import/unset
	liveSecretHash    string // updated only on successful deploy or rollback
	releases          []releaseExpectation
}

func newAppTracker() *appTracker {
	emptyHash := secretHash("")
	return &appTracker{
		pendingSecretHash: emptyHash,
		liveSecretHash:    emptyHash,
	}
}

func (a *appTracker) isLive() bool {
	return a.deployed && !a.stopped && !a.maintenance && !a.failed
}

func (a *appTracker) setSecret(val string) {
	a.pendingSecretHash = secretHash(val)
}

func (a *appTracker) unsetSecret() {
	a.pendingSecretHash = secretHash("")
}

func (a *appTracker) recordDeployOK(ver string, withVol, withWorker, withCron, withAddon bool) {
	a.deployed = true
	a.stopped = false
	a.failed = false
	a.withVolume = withVol
	a.withWorker = withWorker
	a.withCron = withCron
	a.withAddon = withAddon
	a.deploysOK++
	a.liveSecretHash = a.pendingSecretHash
	a.releases = append(a.releases, releaseExpectation{
		ver:        ver,
		secretHash: a.liveSecretHash,
		withVolume: withVol,
		withWorker: withWorker,
		withCron:   withCron,
		withAddon:  withAddon,
	})
}

func (a *appTracker) recordRollbackOK() {
	a.stopped = false
	a.failed = false
	a.liveSecretHash = a.pendingSecretHash
	if len(a.releases) >= 2 {
		prev := a.releases[len(a.releases)-2]
		a.withVolume = prev.withVolume
		a.withWorker = prev.withWorker
		a.withCron = prev.withCron
		a.withAddon = prev.withAddon
		a.releases = append(a.releases, releaseExpectation{
			ver:        prev.ver,
			secretHash: a.liveSecretHash,
			withVolume: prev.withVolume,
			withWorker: prev.withWorker,
			withCron:   prev.withCron,
			withAddon:  prev.withAddon,
		})
	}
}

func (a *appTracker) resetUndeployed() {
	emptyHash := secretHash("")
	*a = appTracker{
		pendingSecretHash: emptyHash,
		liveSecretHash:    emptyHash,
	}
}

// ============================================================================
// Mode A: Live Hegel Stateful Model (deterministic shrinking against Podman)
// ============================================================================

type liveHegelSM struct {
	env    *soakEnv
	prober *liveProber
	ctx    context.Context
	round  int
	apps   []string
	seq    int
	states map[string]*appTracker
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
	withVol := hegel.Draw(tc, hegel.Booleans())
	withWorker := hegel.Draw(tc, hegel.Booleans())
	withCron := hegel.Draw(tc, hegel.Booleans())
	withAddon := hegel.Draw(tc, hegel.Booleans())
	fault := hegel.Draw(tc, hegel.SampledFrom([]string{"none", "none", "none", "healthcheck", "release"}))

	if m.prober != nil && (strat == "recreate" || !st.isLive()) {
		m.prober.SetStrictHTTP(app, false)
	}

	m.seq++
	img := m.env.fixtures.imageV1
	if m.seq%2 == 0 {
		img = m.env.fixtures.imageV2
	}
	ver := fmt.Sprintf("h%d", m.seq)
	rel := ""
	if fault == "release" {
		rel = "/app release-fail"
	}
	addonImg := ""
	if withAddon {
		addonImg = m.env.fixtures.imageV1
	}
	raw := renderManifest(manifestOpts{
		App:          app,
		Version:      ver,
		Strategy:     strat,
		AutoRollback: autoRollback,
		WithVolume:   withVol,
		WithWorker:   withWorker,
		WithCron:     withCron,
		WithAddonImg: addonImg,
		FailHealth:   fault == "healthcheck",
		ReleaseHook:  rel,
	})

	m.env.logAction("hegel[r%d]: deploy %s ver=%s strat=%s auto_rb=%v vol=%v worker=%v cron=%v addon=%v fault=%s",
		m.round, app, ver, strat, autoRollback, withVol, withWorker, withCron, withAddon, fault)
	_, stderr, err := m.env.runAs(m.ctx, "sublet-runtime", raw,
		m.env.subletBin, "_server", "deploy", "--app", app, "--local", "--image", img, "--git-sha", ver)
	if fault == "none" {
		if err != nil {
			if m.prober != nil {
				m.prober.SetStrictHTTP(app, false)
			}
			tc.Errorf("healthy deploy for %s (%s) failed: %v (%s)", app, strat, err, stderr)
			return
		}
		st.recordDeployOK(ver, withVol, withWorker, withCron, withAddon)
		if m.prober != nil && !st.maintenance && waitTraefikStatus(m.ctx, app+".sublet.test", http.StatusOK, 5*time.Second) == nil {
			m.prober.SetStrictHTTP(app, true)
		}
	} else {
		if err == nil {
			tc.Errorf("faulty deploy (%s) for %s unexpectedly succeeded", fault, app)
		}
		if strat == "recreate" && !autoRollback && st.deployed && (fault == "healthcheck" || fault == "release") {
			st.stopped = false
			st.failed = true
			if m.prober != nil {
				m.prober.SetStrictHTTP(app, false)
			}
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
		if _, stderr, err := m.env.runAs(m.ctx, "sublet-runtime", "", m.env.subletBin, "secret", "unset", app, "API_KEY"); err != nil {
			tc.Errorf("secret unset %s failed: %v (%s)", app, err, stderr)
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
		if _, stderr, err := m.env.runAs(m.ctx, "sublet-runtime", "API_KEY="+sentinel+"\n", m.env.subletBin, "secret", "import", app); err != nil {
			tc.Errorf("secret import %s failed: %v (%s)", app, err, stderr)
			return
		}
	} else {
		m.env.logAction("hegel[r%d]: secret set --stdin %s API_KEY=[REDACTED#%d]", m.round, app, m.seq)
		if _, stderr, err := m.env.runAs(m.ctx, "sublet-runtime", sentinel+"\n", m.env.subletBin, "secret", "set", "--stdin", app, "API_KEY"); err != nil {
			tc.Errorf("secret set --stdin %s failed: %v (%s)", app, err, stderr)
			return
		}
	}
	st.setSecret(sentinel)
}

func (m *liveHegelSM) RuleRollback(tc hegel.TestCase) {
	app := hegel.Draw(tc, hegel.SampledFrom(m.apps))
	st := m.states[app]
	if !st.deployed || st.deploysOK < 2 {
		return
	}
	m.env.metrics.OpsTotal.Add(1)
	m.env.metrics.Rollbacks.Add(1)
	if m.prober != nil {
		m.prober.SetStrictHTTP(app, false)
	}
	m.env.logAction("hegel[r%d]: rollback %s", m.round, app)
	if _, stderr, err := m.env.runAs(m.ctx, "sublet-runtime", "", m.env.subletBin, "rollback", app); err != nil {
		tc.Errorf("rollback %s failed: %v (%s)", app, err, stderr)
		return
	}
	st.recordRollbackOK()
	if m.prober != nil && !st.maintenance && waitTraefikStatus(m.ctx, app+".sublet.test", http.StatusOK, 5*time.Second) == nil {
		m.prober.SetStrictHTTP(app, true)
	}
}

func (m *liveHegelSM) RuleLifecycle(tc hegel.TestCase) {
	m.env.metrics.OpsTotal.Add(1)

	app := hegel.Draw(tc, hegel.SampledFrom(m.apps))
	st := m.states[app]
	if !st.deployed {
		return
	}
	op := hegel.Draw(tc, hegel.SampledFrom([]string{"maint-on", "maint-off", "stop", "start", "prune"}))
	switch op {
	case "maint-on":
		m.env.metrics.Maintenance.Add(1)
		expectOK := !st.stopped && !st.failed
		if m.prober != nil && expectOK {
			m.prober.SetStrictHTTP(app, false)
		}
		m.env.logAction("hegel[r%d]: maintenance %s on (expectOK=%v)", m.round, app, expectOK)
		_, stderr, err := m.env.runAs(m.ctx, "sublet-runtime", "", m.env.subletBin, "maintenance", app, "on")
		if expectOK {
			if err != nil {
				tc.Errorf("maintenance %s on failed: %v (%s)", app, err, stderr)
				return
			}
			st.maintenance = true
		} else if err == nil {
			tc.Errorf("maintenance %s on unexpectedly succeeded (stopped=%v failed=%v)", app, st.stopped, st.failed)
		}
	case "maint-off":
		m.env.metrics.Maintenance.Add(1)
		expectOK := !st.stopped && !st.failed
		m.env.logAction("hegel[r%d]: maintenance %s off (expectOK=%v)", m.round, app, expectOK)
		_, stderr, err := m.env.runAs(m.ctx, "sublet-runtime", "", m.env.subletBin, "maintenance", app, "off")
		if expectOK {
			if err != nil {
				tc.Errorf("maintenance %s off failed: %v (%s)", app, err, stderr)
				return
			}
			st.maintenance = false
			if m.prober != nil && waitTraefikStatus(m.ctx, app+".sublet.test", http.StatusOK, 5*time.Second) == nil {
				m.prober.SetStrictHTTP(app, true)
			}
		} else if err == nil {
			tc.Errorf("maintenance %s off unexpectedly succeeded (stopped=%v failed=%v)", app, st.stopped, st.failed)
		}
	case "stop":
		m.env.metrics.StopStart.Add(1)
		expectOK := !st.failed
		if m.prober != nil && expectOK {
			m.prober.SetStrictHTTP(app, false)
		}
		m.env.logAction("hegel[r%d]: stop %s (expectOK=%v)", m.round, app, expectOK)
		_, stderr, err := m.env.runAs(m.ctx, "sublet-runtime", "", m.env.subletBin, "stop", app)
		if expectOK {
			if err != nil {
				tc.Errorf("stop %s failed: %v (%s)", app, err, stderr)
				return
			}
			st.stopped = true
		} else if err == nil {
			tc.Errorf("stop %s unexpectedly succeeded while in failed state", app)
		}
	case "start":
		m.env.metrics.StopStart.Add(1)
		expectOK := !st.failed
		m.env.logAction("hegel[r%d]: start %s (expectOK=%v)", m.round, app, expectOK)
		_, stderr, err := m.env.runAs(m.ctx, "sublet-runtime", "", m.env.subletBin, "start", app)
		if expectOK {
			if err != nil {
				tc.Errorf("start %s failed: %v (%s)", app, err, stderr)
				return
			}
			st.stopped = false
			st.failed = false
			if m.prober != nil && !st.maintenance && waitTraefikStatus(m.ctx, app+".sublet.test", http.StatusOK, 5*time.Second) == nil {
				m.prober.SetStrictHTTP(app, true)
			}
		} else if err == nil {
			tc.Errorf("start %s unexpectedly succeeded while in failed state", app)
		}
	case "prune":
		m.env.metrics.Prunes.Add(1)
		m.env.logAction("hegel[r%d]: _prune --role runtime", m.round)
		if _, stderr, err := m.env.runAs(m.ctx, "sublet-runtime", "", m.env.subletBin, "_prune", "--role", "runtime"); err != nil {
			tc.Errorf("_prune runtime failed: %v (%s)", err, stderr)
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

func TestSoakHegelLifecycle(t *testing.T) {
	hegelDur := envDuration("SOAK_HEGEL_DURATION", 0)
	cases := envInt("SOAK_HEGEL_CASES", 3)
	if hegelDur == 0 && cases == 0 {
		t.Skip("SOAK_HEGEL_CASES=0 and SOAK_HEGEL_DURATION unset; skipping Hegel soak")
	}
	steps := envInt("SOAK_HEGEL_STEPS", 6)

	seed := envSeed()
	t.Logf("Starting Hegel soak: seed=%d cases=%d duration=%s steps=%d", seed, cases, hegelDur, steps)

	apps := []string{"soak-h", "soak-h-v2"}
	const wsApp = "soak-h-ws"
	env := newSoakEnv(t, "hegel", seed, apps, wsApp)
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
	if err := waitTraefikStatus(t.Context(), wsApp+".sublet.test", http.StatusOK, 8*time.Second); err != nil {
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
	for round := 1; t.Context().Err() == nil; round++ {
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

				// End-of-case Tier 3 isolation, privilege-separation, and stats checks under Hegel churn.
				targetApp := apps[0]
				targetSt := sm.states[targetApp]
				if !targetSt.deployed || targetSt.stopped || targetSt.failed || !targetSt.withVolume {
					isoManifest := renderManifest(manifestOpts{
						App:        targetApp,
						Version:    fmt.Sprintf("h-iso-%d", round),
						Strategy:   "blue-green",
						WithVolume: true,
					})
					if _, stderr, dErr := env.runAs(t.Context(), "sublet-runtime", isoManifest,
						env.subletBin, "_server", "deploy", "--app", targetApp, "--local", "--image", fx.imageV1, "--git-sha", fmt.Sprintf("hiso%d", round)); dErr != nil {
						ht.Errorf("hegel isolation prep deploy %s failed: %v (%s)", targetApp, dErr, stderr)
					} else {
						targetSt.recordDeployOK(fmt.Sprintf("h-iso-%d", round), true, false, false, false)
					}
				}
				beforeIso := env.failureCount()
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
					_, _, _ = env.runAs(t.Context(), "sublet-runtime", "", env.subletBin, "rm", "--purge-data", app)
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
	if hegelDur >= 4*time.Minute {
		env.checkCoverageGates(t, map[string]int64{
			"deploys":          env.metrics.Deploys.Load(),
			"rollbacks":        env.metrics.Rollbacks.Load(),
			"secrets":          env.metrics.Secrets.Load(),
			"secret_imports":   env.metrics.SecretImports.Load(),
			"isolation_checks": env.metrics.IsolationChecks.Load(),
			"zero_leak_sweeps": env.metrics.ZeroLeakSweeps.Load(),
		})
	}
	if env.failureCount() > 0 {
		t.Errorf("Hegel soak recorded %d background/checker failure(s) (http_5xx=%d ws_drops=%d)",
			env.failureCount(), prober.httpUnexpected5xx.Load(), prober.wsUnexpectedDrops.Load())
	}
	extraFailures := 0
	if env.failureCount() == 0 {
		extraFailures = failedRounds
	}
	env.appendHistory("hegel", elapsed, int64(rounds), int64(totalPassed+failedRounds), prober, extraFailures)
	t.Logf("Hegel soak summary: seed=%d elapsed=%s rounds=%d passed_cases=%d cases_budget=%d duration_budget=%s failed_rounds=%d rollbacks=%d secret_imports=%d http_req=%d http_5xx=%d ws_frames=%d ws_drops=%d isolation=%d",
		seed, elapsed.Round(time.Millisecond), rounds, totalPassed, cases, hegelDur, failedRounds,
		env.metrics.Rollbacks.Load(), env.metrics.SecretImports.Load(),
		prober.httpTotal.Load(), prober.httpUnexpected5xx.Load(), prober.wsFrames.Load(), prober.wsUnexpectedDrops.Load(),
		env.metrics.IsolationChecks.Load())
}

// ============================================================================
// Mode B: Timed Mini-Jepsen Chaos Soak (continue-on-error for full 8h+)
// ============================================================================

func TestSoakChaosDuration(t *testing.T) {
	duration := envDuration("SOAK_DURATION", 2*time.Minute)
	batchOps := envInt("SOAK_BATCH_OPS", 14)
	if batchOps < 4 {
		batchOps = 4
	}
	seed := envSeed()
	rng := rand.New(rand.NewPCG(uint64(seed), uint64(seed)^0x9e3779b97f4a7c15))

	soakApps := []string{"soak-a", "soak-a-v2"}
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
	if err := waitTraefikStatus(t.Context(), wsApp+".sublet.test", http.StatusOK, 8*time.Second); err != nil {
		t.Fatalf("wsApp route not ready: %v", err)
	}
	env.baselineMount = env.countFuseMounts(t.Context())

	prober := newLiveProber(env)
	prober.Start(t.Context(), soakApps, wsApp)
	defer prober.Stop()

	start := time.Now()
	deadline := start.Add(duration)
	seq := 0

	for batch := 1; time.Now().Before(deadline) && t.Context().Err() == nil; batch++ {
		env.metrics.Batches.Store(int64(batch))
		env.logAction("=== BATCH %d START (remaining=%s) ===", batch, time.Until(deadline).Round(time.Second))

		states := map[string]*appTracker{
			"soak-a":    newAppTracker(),
			"soak-a-v2": newAppTracker(),
		}
		for _, app := range soakApps {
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
			states["soak-a"].recordDeployOK(initVer, true, false, false, false)
			if waitTraefikStatus(t.Context(), "soak-a.sublet.test", http.StatusOK, 5*time.Second) == nil {
				prober.SetStrictHTTP("soak-a", true)
			}
		}

		for step := 0; step < batchOps && time.Now().Before(deadline) && t.Context().Err() == nil; step++ {
			env.metrics.OpsTotal.Add(1)
			app := soakApps[rng.IntN(len(soakApps))]
			st := states[app]

			roll := rng.IntN(100)
			switch {
			case roll < 38:
				// Deploy (blue-green, recreate, auto_rollback, occasional fault or full builder rebuild)
				seq++
				runChaosDeploy(t.Context(), env, prober, rng, batch, seq, app, st)
			case roll < 50:
				// Secret set / import / unset with tracked sentinel
				seq++
				runChaosSecret(t.Context(), env, rng, batch, seq, app, st)
			case roll < 60:
				// Rollback
				runChaosRollback(t.Context(), env, prober, batch, app, st)
			case roll < 68:
				// Maintenance on / off
				runChaosMaintenance(t.Context(), env, prober, rng, batch, app, st)
			case roll < 76:
				// Stop / Start
				runChaosStopStart(t.Context(), env, prober, rng, batch, app, st)
			case roll < 82:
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
			case roll < 90:
				// Concurrent contention burst (2-3 overlapping commands, including occasional rm --purge-data on soak-a-v2)
				seq++
				runContentionBurst(t.Context(), env, prober, rng, batch, seq, app, st)
			default:
				// Nemesis fault injection + recovery check
				seq++
				runNemesisFault(t.Context(), env, prober, rng, batch, seq, app, st)
			}
		}

		// End-of-batch checkers (always run even if ops failed).
		for _, app := range soakApps {
			prober.SetStrictHTTP(app, false)
			env.checkAppConsistency(t.Context(), batch, app)
		}
		env.checkStatusNoDrift(t.Context(), batch, soakApps)
		env.checkNoSecretLeaks(t.Context(), batch)

		// Guarantee soak-a is live with /data volume for Tier 3 isolation & durability checks under churn.
		soakA := states["soak-a"]
		if !soakA.deployed || soakA.stopped || soakA.failed || !soakA.withVolume {
			seq++
			isoVer := fmt.Sprintf("b%d-iso", batch)
			isoManifest := renderManifest(manifestOpts{
				App:        "soak-a",
				Version:    isoVer,
				Strategy:   "blue-green",
				WithVolume: true,
			})
			if _, stderr, err := env.runAs(t.Context(), "sublet-runtime", isoManifest,
				env.subletBin, "_server", "deploy", "--app", "soak-a", "--local", "--image", fx.imageV1, "--git-sha", fmt.Sprintf("b%diso", batch)); err != nil {
				env.recordFailure(batch, "iso_prep_deploy", "end-of-batch isolation prep deploy for soak-a failed: %v (%s)", err, stderr)
			} else {
				soakA.recordDeployOK(isoVer, true, false, false, false)
			}
		}
		env.checkVolumeDurability(t.Context(), batch, "soak-a", fmt.Sprintf("init-b%d-init", batch))
		env.checkIsolationUnderChurn(t.Context(), batch, "soak-a")
		env.checkSecurityBoundaries(t.Context(), batch, "soak-a")
		if batch == 1 || batch%5 == 0 {
			env.checkAdversarialInputs(t.Context(), batch, "soak-a")
		}
		env.checkStatsHealth(t.Context(), batch)

		// Clean teardown of batch apps via normal `sublet rm --purge-data` -> verify zero leaks.
		for _, app := range soakApps {
			env.metrics.Removes.Add(1)
			env.logAction("teardown: rm --purge-data %s", app)
			if _, stderr, err := env.runAs(t.Context(), "sublet-runtime", "", env.subletBin, "rm", "--purge-data", app); err != nil {
				// Non-existent app is fine if never deployed in this batch.
				if !strings.Contains(strings.ToLower(stderr), "no such file") && !strings.Contains(strings.ToLower(stderr), "not exist") {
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

	prober.Stop()
	elapsed := time.Since(start)
	if duration >= 4*time.Minute {
		env.checkCoverageGates(t, map[string]int64{
			"deploys":           env.metrics.Deploys.Load(),
			"rollbacks":         env.metrics.Rollbacks.Load(),
			"secrets":           env.metrics.Secrets.Load(),
			"secret_imports":    env.metrics.SecretImports.Load(),
			"maintenance":       env.metrics.Maintenance.Load(),
			"stop_start":        env.metrics.StopStart.Load(),
			"prunes":            env.metrics.Prunes.Load(),
			"contention_bursts": env.metrics.ContentionBursts.Load(),
			"nemesis_total":     env.metrics.nemesisTotal(),
			"isolation_checks":  env.metrics.IsolationChecks.Load(),
			"zero_leak_sweeps":  env.metrics.ZeroLeakSweeps.Load(),
		})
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
		rel = "/app release-fail"
	} else if rng.IntN(4) == 0 {
		rel = "/app release-ok"
	}
	withVol := app == "soak-a" || rng.IntN(2) == 0
	withWorker := rng.IntN(3) == 0
	withCron := rng.IntN(4) == 0
	withAddon := rng.IntN(5) == 0
	addonImg := ""
	if withAddon {
		addonImg = env.fixtures.imageV1
	}
	raw := renderManifest(manifestOpts{
		App:          app,
		Version:      ver,
		Strategy:     strat,
		AutoRollback: autoRollback,
		WithVolume:   withVol,
		WithWorker:   withWorker,
		WithCron:     withCron,
		WithAddonImg: addonImg,
		FailHealth:   fault == "healthcheck",
		ReleaseHook:  rel,
	})

	// Only keep strict HTTP 5xx probing enabled during hitless blue-green cutovers on already-live apps.
	if strat == "recreate" || !st.isLive() {
		prober.SetStrictHTTP(app, false)
	}

	args := []string{env.subletBin, "_server", "deploy", "--app", app, "--image", img, "--git-sha", ver}
	if stageName != "" {
		args = append(args, "--stage", stageName)
	} else {
		args = append(args, "--local")
	}

	env.logAction("op: deploy %s strat=%s auto_rb=%v fault=%s stage=%s", app, strat, autoRollback, fault, stageName)
	_, stderr, err := env.runAs(ctx, "sublet-runtime", raw, args...)
	if fault == "none" {
		if err != nil {
			env.recordFailure(batch, "deploy_err", "healthy deploy %s (%s) failed: %v (%s)", app, strat, err, stderr)
			prober.SetStrictHTTP(app, false)
			return
		}
		st.recordDeployOK(ver, withVol, withWorker, withCron, withAddon)
		if !st.maintenance && waitTraefikStatus(ctx, app+".sublet.test", http.StatusOK, 5*time.Second) == nil {
			prober.SetStrictHTTP(app, true)
		}
	} else {
		if err == nil {
			env.recordFailure(batch, "fault_deploy_succeeded", "faulty deploy (%s) on %s unexpectedly succeeded", fault, app)
		}
		if strat == "recreate" && !autoRollback && st.deployed && (fault == "healthcheck" || fault == "release") {
			st.stopped = false
			st.failed = true
			prober.SetStrictHTTP(app, false)
		}
	}
	env.checkAppConsistency(ctx, batch, app)
}

func runChaosSecret(ctx context.Context, env *soakEnv, rng *rand.Rand, batch, seq int, app string, st *appTracker) {
	env.metrics.Secrets.Add(1)
	if rng.IntN(3) == 0 && st.deployed {
		env.logAction("op: secret unset %s API_KEY", app)
		if _, stderr, err := env.runAs(ctx, "sublet-runtime", "", env.subletBin, "secret", "unset", app, "API_KEY"); err != nil {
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
		if _, stderr, err := env.runAs(ctx, "sublet-runtime", "API_KEY="+sentinel+"\n", env.subletBin, "secret", "import", app); err != nil {
			env.recordFailure(batch, "secret_import_err", "secret import %s failed: %v (%s)", app, err, stderr)
			return
		}
	} else {
		env.logAction("op: secret set --stdin %s API_KEY=[REDACTED#%d]", app, seq)
		if _, stderr, err := env.runAs(ctx, "sublet-runtime", sentinel+"\n", env.subletBin, "secret", "set", "--stdin", app, "API_KEY"); err != nil {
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
	prober.SetStrictHTTP(app, false)
	env.logAction("op: rollback %s", app)
	if _, stderr, err := env.runAs(ctx, "sublet-runtime", "", env.subletBin, "rollback", app); err != nil {
		// Rollback can legitimately fail if the previous release used a pruned builder tag or failed release;
		// only flag unexpected errors on pre-baked images.
		if !strings.Contains(stderr, "no previous release") {
			env.recordFailure(batch, "rollback_err", "rollback %s failed: %v (%s)", app, err, stderr)
		}
		return
	}
	st.recordRollbackOK()
	if !st.maintenance && waitTraefikStatus(ctx, app+".sublet.test", http.StatusOK, 5*time.Second) == nil {
		prober.SetStrictHTTP(app, true)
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
	if _, stderr, err := env.runAs(ctx, "sublet-runtime", "", env.subletBin, "maintenance", app, mode); err != nil {
		env.recordFailure(batch, "maint_err", "maintenance %s %s failed: %v (%s)", app, mode, err, stderr)
		return
	}
	st.maintenance = on
	if on {
		if err := waitTraefikStatus(ctx, app+".sublet.test", http.StatusServiceUnavailable, 5*time.Second); err != nil {
			env.recordFailure(batch, "maint_503_err", "maintenance on for %s did not return 503: %v", app, err)
		}
	} else {
		if err := waitTraefikStatus(ctx, app+".sublet.test", http.StatusOK, 5*time.Second); err != nil {
			env.recordFailure(batch, "maint_200_err", "maintenance off for %s did not restore 200: %v", app, err)
		} else {
			prober.SetStrictHTTP(app, true)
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
		if _, stderr, err := env.runAs(ctx, "sublet-runtime", "", env.subletBin, "start", app); err == nil {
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
		if _, stderr, err := env.runAs(ctx, "sublet-runtime", "", env.subletBin, "stop", app); err != nil {
			env.recordFailure(batch, "stop_err", "stop %s failed: %v (%s)", app, err, stderr)
			return
		}
		st.stopped = true
	} else {
		env.logAction("op: start %s", app)
		if _, stderr, err := env.runAs(ctx, "sublet-runtime", "", env.subletBin, "start", app); err != nil {
			env.recordFailure(batch, "start_err", "start %s failed: %v (%s)", app, err, stderr)
			return
		}
		st.stopped = false
		if !st.maintenance && waitTraefikStatus(ctx, app+".sublet.test", http.StatusOK, 5*time.Second) == nil {
			prober.SetStrictHTTP(app, true)
		}
	}
	env.checkAppConsistency(ctx, batch, app)
}

// runContentionBurst fires 2-3 overlapping sublet operations concurrently against the same app
// to stress real flock / .alloc.lock serialization under live Podman + systemd.
func runContentionBurst(ctx context.Context, env *soakEnv, prober *liveProber, rng *rand.Rand, batch, seq int, app string, st *appTracker) {
	env.metrics.ContentionBursts.Add(1)
	prober.SetStrictHTTP(app, false)
	env.logAction("op: contention burst on %s (seq=%d)", app, seq)

	sentinel := fmt.Sprintf("SOAK_SENTINEL_CONC_%d", seq)
	env.trackSentinel(sentinel)

	raw1 := renderManifest(manifestOpts{App: app, Version: fmt.Sprintf("c%da", seq), Strategy: "blue-green", WithVolume: app == "soak-a"})
	raw2 := renderManifest(manifestOpts{App: app, Version: fmt.Sprintf("c%db", seq), Strategy: "blue-green", WithVolume: app == "soak-a"})

	// Exercise concurrent rm --purge-data vs deploy/secret on soak-a-v2 (~25% of bursts)
	// to stress apps/.locks/<app>.lock + Store.FinalizePurge under real Podman/systemd load.
	withPurgeRace := app == "soak-a-v2" && rng.IntN(4) == 0
	var wg sync.WaitGroup
	wg.Go(func() {
		_, _, _ = env.runAs(ctx, "sublet-runtime", raw1, env.subletBin, "_server", "deploy", "--app", app, "--local", "--image", env.fixtures.imageV1, "--git-sha", fmt.Sprintf("c%da", seq))
	})
	wg.Go(func() {
		_, _, _ = env.runAs(ctx, "sublet-runtime", sentinel+"\n", env.subletBin, "secret", "set", "--stdin", app, "API_KEY")
	})
	switch {
	case withPurgeRace:
		wg.Go(func() {
			_, _, _ = env.runAs(ctx, "sublet-runtime", "", env.subletBin, "rm", "--purge-data", app)
		})
	case rng.IntN(2) == 0:
		wg.Go(func() {
			_, _, _ = env.runAs(ctx, "sublet-runtime", raw2, env.subletBin, "_server", "deploy", "--app", app, "--local", "--image", env.fixtures.imageV2, "--git-sha", fmt.Sprintf("c%db", seq))
		})
	default:
		wg.Go(func() {
			_, _, _ = env.runAs(ctx, "sublet-runtime", "", env.subletBin, "_prune", "--role", "runtime")
		})
	}
	wg.Wait()

	// After concurrent operations settle, reconcile local tracker with actual meta.toml and verify invariants.
	meta, exists, _ := env.readMeta(ctx, app)
	if !exists || meta.EffectiveStatus() == state.StatusUndeployed || meta.ActiveSlot == "" {
		st.resetUndeployed()
	} else {
		st.deployed = true
		st.stopped = meta.Status == state.StatusStopped
		st.failed = meta.Status == state.StatusFailed
		st.maintenance = meta.Maintenance
		st.withVolume = app == "soak-a"
		st.deploysOK++
		if _, hasAPIKey := meta.ActiveSecrets["API_KEY"]; hasAPIKey {
			st.setSecret(sentinel)
		}
	}
	env.checkAppConsistency(ctx, batch, app)
	if st.isLive() && waitTraefikStatus(ctx, app+".sublet.test", http.StatusOK, 5*time.Second) == nil {
		prober.SetStrictHTTP(app, true)
	}
}

// runNemesisFault injects real OS/runtime chaos (SIGKILL mid-deploy, SIGKILL container,
// SIGKILL mid-prune, daemon-reload, Traefik restart, SIGKILL mid-build, external drift)
// and verifies recovery & convergence.
func runNemesisFault(ctx context.Context, env *soakEnv, prober *liveProber, rng *rand.Rand, batch, seq int, app string, st *appTracker) {
	switch rng.IntN(10) {
	case 0:
		// SIGKILL `sublet _server deploy` mid-flight, then verify .lock recovers and next deploy converges.
		env.metrics.NemesisKillSrv.Add(1)
		prober.SetStrictHTTP(app, false)
		delay := time.Duration(150+rng.IntN(900)) * time.Millisecond
		env.logAction("nemesis: SIGKILL _server deploy on %s after %s", app, delay)

		raw := renderManifest(manifestOpts{App: app, Version: fmt.Sprintf("kill%d", seq), Strategy: "blue-green", WithVolume: app == "soak-a"})
		cmd := exec.CommandContext(ctx, "sudo", "-n", "-H", "-u", "sublet-runtime", "--",
			env.subletBin, "_server", "deploy", "--app", app, "--local", "--image", env.fixtures.imageV2, "--git-sha", fmt.Sprintf("k%d", seq))
		cmd.Dir = "/tmp"
		cmd.Stdin = strings.NewReader(raw)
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
		st.recordDeployOK(recVer, app == "soak-a", false, false, false)
		env.checkAppConsistency(ctx, batch, app)
		if !st.maintenance && waitTraefikStatus(ctx, app+".sublet.test", http.StatusOK, 5*time.Second) == nil {
			prober.SetStrictHTTP(app, true)
		}

	case 1:
		// SIGKILL a running soak container -> systemd Restart=on-failure should revive it or deploy recovers.
		if !st.deployed || st.stopped || st.failed {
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
			if err := waitTraefikStatus(ctx, app+".sublet.test", http.StatusOK, 10*time.Second); err != nil {
				env.recordFailure(batch, "nemesis_ctr_revive", "container for %s did not revive after podman kill: %v", app, err)
			} else {
				prober.SetStrictHTTP(app, true)
			}
		} else if meta, ok, err := env.readMeta(ctx, app); err == nil && ok && meta.ActivePort() >= 18000 {
			if err := waitDirectHealth(ctx, meta.ActivePort(), 10*time.Second); err != nil {
				env.recordFailure(batch, "nemesis_ctr_revive", "maintenance-mode container for %s did not revive after podman kill: %v", app, err)
			}
		}

	case 2:
		// SIGKILL `sublet _prune --role runtime` mid-flight, then verify active images still deploy cleanly.
		env.metrics.NemesisKillPrune.Add(1)
		env.logAction("nemesis: SIGKILL _prune mid-run")
		cmd := exec.CommandContext(ctx, "sudo", "-n", "-H", "-u", "sublet-runtime", "--", env.subletBin, "_prune", "--role", "runtime")
		cmd.Dir = "/tmp"
		if err := cmd.Start(); err == nil {
			time.Sleep(time.Duration(50+rng.IntN(200)) * time.Millisecond)
			_, _, _ = env.runAs(ctx, "sublet-runtime", "", "pkill", "-9", "-f", "_prune --role runtime")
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
		prober.SetTraefikPaused(true)
		if _, stderr, err := env.runAs(ctx, "root", "", "systemctl", "restart", "sublet-traefik.service"); err != nil {
			prober.SetTraefikPaused(false)
			env.recordFailure(batch, "nemesis_traefik_restart", "restart sublet-traefik.service failed: %v (%s)", err, stderr)
			return
		}
		if err := waitTraefikStatus(ctx, env.wsApp+".sublet.test", http.StatusOK, 8*time.Second); err != nil {
			env.recordFailure(batch, "nemesis_traefik_recover", "Traefik did not recover wsApp route after restart: %v", err)
		}
		for _, strictApp := range prober.StrictApps() {
			if err := waitTraefikStatus(ctx, strictApp+".sublet.test", http.StatusOK, 8*time.Second); err != nil {
				env.recordFailure(batch, "nemesis_traefik_recover", "Traefik did not recover %s route after restart: %v", strictApp, err)
			}
		}
		// Give WS prober one cycle before unpausing strict checks.
		time.Sleep(250 * time.Millisecond)
		prober.SetTraefikPaused(false)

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
		// Negative drift detection check: stop active web unit directly via systemctl (bypassing sublet),
		// verify `sublet status` flags `!` live drift, then recover with `sublet start` and verify drift clears.
		if !st.deployed || st.stopped || st.failed {
			return
		}
		meta, ok, err := env.readMeta(ctx, app)
		if err != nil || !ok || meta.ActiveSlot == "" {
			return
		}
		env.metrics.NemesisDriftCheck.Add(1)
		prober.SetStrictHTTP(app, false)
		svc := fmt.Sprintf("app_%s_web-%s.service", app, meta.ActiveSlot)
		env.logAction("nemesis: external systemctl stop %s -> verify drift alert", svc)
		_, _, _ = env.runAs(ctx, "sublet-runtime", "", "bash", "-c", fmt.Sprintf(
			`export XDG_RUNTIME_DIR=/run/user/$(id -u) DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/$(id -u)/bus; systemctl --user stop %q`, svc))

		statusOut, _, sErr := env.runAs(ctx, "sublet-runtime", "", env.subletBin, "status")
		driftDetected := false
		if sErr == nil {
			for line := range strings.SplitSeq(statusOut, "\n") {
				fields := strings.Fields(line)
				if len(fields) >= 4 && fields[0] == app && strings.Contains(line, " !") {
					driftDetected = true
					break
				}
			}
		}
		if !driftDetected {
			env.recordFailure(batch, "nemesis_drift_undetected", "sublet status did not flag `!` drift after external stop of %s:\n%s", svc, statusOut)
		}
		if _, stderr, err := env.runAs(ctx, "sublet-runtime", "", env.subletBin, "start", app); err != nil {
			env.recordFailure(batch, "nemesis_drift_recover", "sublet start %s failed recovering from external stop: %v (%s)", app, err, stderr)
			return
		}
		env.checkStatusNoDrift(ctx, batch, []string{app})
		if !st.maintenance && waitTraefikStatus(ctx, app+".sublet.test", http.StatusOK, 5*time.Second) == nil {
			prober.SetStrictHTTP(app, true)
		}

	case 7:
		nemesisRestartNFTables(ctx, env, batch)

	case 8:
		nemesisReloadEgress(ctx, env, batch)

	case 9:
		nemesisRestartRuntimeUserManager(ctx, env, prober, batch)
	}
}
