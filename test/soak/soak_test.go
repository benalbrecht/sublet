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
	"sync/atomic"
	"testing"
	"time"

	"hegel.dev/go/hegel"

	"github.com/benalbrecht/sublet/internal/secrets"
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
	App             string
	ExtraDomains    []string
	Version         string
	Strategy        string // "blue-green" or "recreate"
	AutoRollback    bool
	WithVolume      bool
	WithWorker      bool
	WithCron        bool
	WithO11y        bool
	WithAddonImg    string // non-empty adds [addons.cache] running `/app addon`
	FailHealth      bool
	ReleaseHook     string // "", "release-ok", "release-fail"
	DeployTimeout   string // overrides default deploy_timeout ("20s" or "3s" when FailHealth)
	ResourcesMemory string // non-empty renders [resources] memory = ...
	BootDelay       string // non-empty sets BOOT_DELAY env var
	ExitOnBoot      bool   // sets EXIT_ON_BOOT = "1"
	AllocMB         int    // >0 sets ALLOC_MB env var
	IgnoreSIGTERM   bool   // sets IGNORE_SIGTERM = "1"
}

func renderManifest(o manifestOpts) string {
	var b strings.Builder
	fmt.Fprintf(&b, "app = %q\n", o.App)
	doms := make([]string, 0, 1+len(o.ExtraDomains))
	doms = append(doms, fmt.Sprintf("%q", o.App+".sublet.test"))
	for _, d := range o.ExtraDomains {
		if strings.TrimSpace(d) != "" {
			doms = append(doms, fmt.Sprintf("%q", d))
		}
	}
	fmt.Fprintf(&b, "domains = [%s]\n\n", strings.Join(doms, ", "))
	fmt.Fprintf(&b, "[env]\nAPP_VER = %q\n", o.Version)
	if o.FailHealth {
		fmt.Fprintf(&b, "FAIL_HEALTH = \"1\"\n")
	}
	if o.BootDelay != "" {
		fmt.Fprintf(&b, "BOOT_DELAY = %q\n", o.BootDelay)
	}
	if o.ExitOnBoot {
		fmt.Fprintf(&b, "EXIT_ON_BOOT = \"1\"\n")
	}
	if o.AllocMB > 0 {
		fmt.Fprintf(&b, "ALLOC_MB = \"%d\"\n", o.AllocMB)
	}
	if o.IgnoreSIGTERM {
		fmt.Fprintf(&b, "IGNORE_SIGTERM = \"1\"\n")
	}
	fmt.Fprintf(&b, "\n[deploy]\nstrategy = %q\n", o.Strategy)
	if o.Strategy == "recreate" && !o.AutoRollback {
		fmt.Fprintf(&b, "auto_rollback = false\n")
	}
	switch {
	case o.DeployTimeout != "":
		fmt.Fprintf(&b, "deploy_timeout = %q\n", o.DeployTimeout)
	case o.FailHealth:
		// Short timeout so intentional healthcheck failure steps finish quickly.
		fmt.Fprintf(&b, "deploy_timeout = \"3s\"\n")
	default:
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
	if o.ResourcesMemory != "" {
		fmt.Fprintf(&b, "\n[resources]\nmemory = %q\n", o.ResourcesMemory)
	}
	fmt.Fprintf(&b, "\n[web]\nport = 3000\nhealthcheck = \"/healthz\"\n")
	if o.WithVolume {
		fmt.Fprintf(&b, "volumes = [\"data:/data\"]\n")
	}
	if o.WithWorker {
		fmt.Fprintf(&b, "\n[workers.bg]\ncommand = [\"worker\"]\n")
	}
	if o.WithCron {
		fmt.Fprintf(&b, "\n[cron.tick]\nschedule = \"0 0 * * *\"\ncommand = [\"release-ok\"]\n")
	}
	if o.WithAddonImg != "" {
		fmt.Fprintf(&b, "\n[addons.cache]\nimage = %q\ncommand = \"addon\"\n", o.WithAddonImg)
	}
	if o.WithO11y {
		fmt.Fprintf(&b, "\n[telemetry]\notlp = true\nmetrics_path = \"/metrics\"\nmetrics_interval = \"10s\"\n")
	}
	return b.String()
}

func checkTraefikStatus(ctx context.Context, host string, wantStatus int) error {
	client := traefikHTTPClient(host)
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+host+"/", nil)
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("GET https://%s/ failed: %w", host, err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != wantStatus {
		return fmt.Errorf("GET https://%s/ returned status=%d, want %d", host, resp.StatusCode, wantStatus)
	}
	return nil
}

func checkTraefikBody(ctx context.Context, host, wantBody string) error {
	wantBody = strings.TrimSpace(wantBody)
	client := traefikHTTPClient(host)
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+host+"/", nil)
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("GET https://%s/ failed: %w", host, err)
	}
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()
	gotBody := strings.TrimSpace(string(b))
	if resp.StatusCode != http.StatusOK || (wantBody != "" && gotBody != wantBody) {
		return fmt.Errorf("GET https://%s/ returned status=%d body=%q, want status=200 body=%q", host, resp.StatusCode, gotBody, wantBody)
	}
	return nil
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

func waitTraefikBody(ctx context.Context, host, wantBody string, timeout time.Duration) error {
	wantBody = strings.TrimSpace(wantBody)
	client := traefikHTTPClient(host)
	deadline := time.Now().Add(timeout)
	var lastStatus int
	var lastBody string
	var lastErr error
	for time.Now().Before(deadline) && ctx.Err() == nil {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+host+"/", nil)
		resp, err := client.Do(req)
		if err == nil {
			b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			lastStatus = resp.StatusCode
			lastBody = strings.TrimSpace(string(b))
			if resp.StatusCode == http.StatusOK && (wantBody == "" || lastBody == wantBody) {
				return nil
			}
		} else {
			lastErr = err
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("timed out waiting for https://%s/ body=%q (last status=%d body=%q err=%v)",
		host, wantBody, lastStatus, lastBody, lastErr)
}

func fetchDirectBody(ctx context.Context, port int) (string, error) {
	client := &http.Client{Timeout: 2 * time.Second}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/", port), nil)
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("direct GET :%d/ returned HTTP %d", port, resp.StatusCode)
	}
	return strings.TrimSpace(string(b)), nil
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
	strategy   string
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

func (a *appTracker) expectedBody() string {
	if len(a.releases) == 0 {
		return ""
	}
	cur := a.releases[len(a.releases)-1]
	return cur.ver + ":" + cur.secretHash
}

func (a *appTracker) expectedBodyFor(ver string) string {
	return ver + ":" + a.pendingSecretHash
}

func (a *appTracker) prevRelease() (releaseExpectation, bool) {
	if len(a.releases) < 2 {
		return releaseExpectation{}, false
	}
	return a.releases[len(a.releases)-2], true
}

func (a *appTracker) setSecret(val string) {
	a.pendingSecretHash = secretHash(val)
}

func (a *appTracker) unsetSecret() {
	a.pendingSecretHash = secretHash("")
}

func (a *appTracker) recordDeployOK(ver, strategy string, withVol, withWorker, withCron, withAddon bool) {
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
		strategy:   strategy,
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
			strategy:   prev.strategy,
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

// reconcileAppTracker syncs an appTracker from on-disk state.Meta, release manifests,
// and live loopback GET / after concurrent contention bursts.
func reconcileAppTracker(ctx context.Context, env *soakEnv, app string, st *appTracker, secretHint string) {
	meta, pres, metaErr := env.readMeta(ctx, app)
	switch pres {
	case PresenceAbsent:
		st.resetUndeployed()
		return
	case PresenceUnknown, PresenceCorrupt:
		// Never reset an app as purged when meta.toml could not be read or decoded;
		// leave tracker state untouched so checkAppConsistency surfaces the failure.
		env.logAction("warning: reconcileAppTracker(%s) skipped: presence=%s err=%v", app, pres, metaErr)
		return
	case PresencePresent:
	}
	prevPending := st.pendingSecretHash
	syncPendingSecret := func() {
		activeName, hasAPIKey := meta.ActiveSecrets["API_KEY"]
		if !hasAPIKey {
			st.unsetSecret()
			return
		}
		if secretHint != "" {
			if wantName, err := secrets.VersionedName(app, "API_KEY", secrets.NewSecretValue(secretHint)); err == nil && activeName == wantName {
				st.setSecret(secretHint)
				return
			}
		}
		st.pendingSecretHash = prevPending
	}
	if meta.Status == state.StatusUndeployed || meta.ActiveSlot == "" {
		st.resetUndeployed()
		syncPendingSecret()
		return
	}

	st.deployed = true
	st.stopped = meta.Status == state.StatusStopped
	st.failed = meta.Status == state.StatusFailed
	st.maintenance = meta.Maintenance
	st.deploysOK = len(meta.Releases)
	syncPendingSecret()

	// Reconstruct up to the 2 most recent releases (oldest -> newest) from meta.Releases (newest -> oldest).
	var rebuilt []releaseExpectation
	limit := min(len(meta.Releases), 2)
	for i := limit - 1; i >= 0; i-- {
		relID := meta.Releases[i]
		m, err := env.readReleaseManifest(ctx, app, relID)
		if err != nil {
			continue
		}
		strat := string(m.Deploy.Strategy)
		if strat == "" {
			strat = "blue-green"
		}
		rebuilt = append(rebuilt, releaseExpectation{
			ver:        m.Env["APP_VER"],
			secretHash: st.liveSecretHash,
			strategy:   strat,
			withVolume: len(m.Web.Volumes) > 0,
			withWorker: len(m.Workers) > 0,
			withCron:   len(m.Cron) > 0,
			withAddon:  len(m.Addons) > 0,
		})
	}
	if len(rebuilt) > 0 {
		cur := &rebuilt[len(rebuilt)-1]
		st.withVolume = cur.withVolume
		st.withWorker = cur.withWorker
		st.withCron = cur.withCron
		st.withAddon = cur.withAddon
		if (meta.Status == state.StatusRunning || meta.Status == state.StatusMaintenance) && meta.ActivePort() >= state.MinAppPort {
			if body, err := fetchDirectBody(ctx, meta.ActivePort()); err == nil {
				if ver, hash, ok := strings.Cut(body, ":"); ok && ver != "" && hash != "" {
					cur.ver = ver
					cur.secretHash = hash
					st.liveSecretHash = hash
				}
			}
		}
		st.releases = rebuilt
	} else {
		st.withVolume = app == "soak-a"
		st.withWorker = false
		st.withCron = false
		st.withAddon = false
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

	m.seq++
	img := m.env.fixtures.imageV1
	if m.seq%2 == 0 {
		img = m.env.fixtures.imageV2
	}
	ver := fmt.Sprintf("h%d", m.seq)
	oldBody := st.expectedBody()
	candBody := ver + ":" + st.pendingSecretHash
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
	deploySpan := m.env.events.Begin(soakEvent{
		Actor: "client", Op: "deploy", App: app, Batch: m.round,
		Strategy: strat, Version: ver, Detail: "fault=" + fault,
	})
	_, stderr, err := m.env.runAs(m.ctx, "sublet-runtime", raw,
		m.env.subletBin, "_server", "deploy", "--app", app, "--local", "--image", img, "--git-sha", ver)
	finishBlueGreenDeployGate(m.ctx, m.env, m.prober, deploySpan, app, ver, err, bgGateTok)
	if fault == "none" {
		if err != nil {
			if m.prober != nil {
				m.prober.SetStrictHTTP(app, false)
			}
			tc.Errorf("healthy deploy for %s (%s) failed: %v (%s)", app, strat, err, stderr)
			return
		}
		st.recordDeployOK(ver, strat, withVol, withWorker, withCron, withAddon)
		if !st.maintenance {
			wantBody := st.expectedBody()
			if err := checkTraefikBody(m.ctx, app+".sublet.test", wantBody); err != nil {
				if m.prober != nil {
					m.prober.SetStrictHTTP(app, false)
				}
				tc.Errorf("post-deploy immediate Traefik check for %s failed: %v", app, err)
				return
			}
			if m.prober != nil {
				m.prober.SetStrictHTTPBodies(app, wantBody)
			}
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
			m.prober.SetStrictHTTPBodies(app, st.expectedBody(), prevRel.ver+":"+st.pendingSecretHash)
		} else {
			m.prober.SetStrictHTTP(app, false)
		}
	}
	m.env.logAction("hegel[r%d]: rollback %s", m.round, app)
	if _, stderr, err := m.env.runAs(m.ctx, "sublet-runtime", "", m.env.subletBin, "rollback", app); err != nil {
		if m.prober != nil {
			m.prober.SetStrictHTTP(app, false)
		}
		tc.Errorf("rollback %s failed: %v (%s)", app, err, stderr)
		return
	}
	st.recordRollbackOK()
	if !st.maintenance {
		wantBody := st.expectedBody()
		if err := checkTraefikBody(m.ctx, app+".sublet.test", wantBody); err != nil {
			if m.prober != nil {
				m.prober.SetStrictHTTP(app, false)
			}
			tc.Errorf("post-rollback immediate Traefik check for %s failed: %v", app, err)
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
			if err := checkTraefikStatus(m.ctx, app+".sublet.test", http.StatusServiceUnavailable); err != nil {
				tc.Errorf("maintenance %s on immediate 503 check failed: %v", app, err)
			}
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
			wantBody := st.expectedBody()
			if err := checkTraefikBody(m.ctx, app+".sublet.test", wantBody); err != nil {
				if m.prober != nil {
					m.prober.SetStrictHTTP(app, false)
				}
				tc.Errorf("maintenance %s off immediate Traefik check failed: %v", app, err)
				return
			}
			if m.prober != nil {
				m.prober.SetStrictHTTPBodies(app, wantBody)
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
			if !st.maintenance {
				wantBody := st.expectedBody()
				if err := checkTraefikBody(m.ctx, app+".sublet.test", wantBody); err != nil {
					if m.prober != nil {
						m.prober.SetStrictHTTP(app, false)
					}
					tc.Errorf("start %s immediate Traefik check failed: %v", app, err)
					return
				}
				if m.prober != nil {
					m.prober.SetStrictHTTPBodies(app, wantBody)
				}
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
				tc.Errorf("hegel nemesis kill-ctr: %s did not revive with body %q: %v", app, wantBody, err)
				return
			}
			if m.prober != nil {
				m.prober.SetStrictHTTPBodies(app, wantBody)
			}
		} else if meta, pres, err := m.env.readMeta(m.ctx, app); err == nil && pres == PresencePresent && meta.ActivePort() >= 18000 {
			if err := waitDirectHealth(m.ctx, meta.ActivePort(), 10*time.Second); err != nil {
				tc.Errorf("hegel nemesis kill-ctr: maintenance-mode %s did not revive: %v", app, err)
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
		if m.prober != nil {
			m.prober.SetStrictHTTP(app, false)
		}
		svc := fmt.Sprintf("app_%s_web-%s.service", app, meta.ActiveSlot)
		m.env.logAction("hegel[r%d]: nemesis external systemctl stop %s -> verify drift -> start", m.round, svc)
		_, _, _ = m.env.runAs(m.ctx, "sublet-runtime", "", "bash", "-c", fmt.Sprintf(
			`export XDG_RUNTIME_DIR=/run/user/$(id -u) DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/$(id -u)/bus; systemctl --user stop %q`, svc))

		statusOut, _, sErr := m.env.runAs(m.ctx, "sublet-runtime", "", m.env.subletBin, "status")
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
			tc.Errorf("hegel nemesis ext-stop: sublet status did not flag `!` drift for %s:\n%s", svc, statusOut)
		}
		if _, stderr, startErr := m.env.runAs(m.ctx, "sublet-runtime", "", m.env.subletBin, "start", app); startErr != nil {
			tc.Errorf("hegel nemesis ext-stop: sublet start %s recovery failed: %v (%s)", app, startErr, stderr)
			return
		}
		if !st.maintenance {
			wantBody := st.expectedBody()
			if err := checkTraefikBody(m.ctx, app+".sublet.test", wantBody); err != nil {
				tc.Errorf("hegel nemesis ext-stop: post-start Traefik check for %s failed: %v", app, err)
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
			tc.Errorf("hegel nemesis daemon-reload failed: %v (%s)", err, stderr)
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
			tc.Errorf("hegel nemesis reload sublet-egress.service failed: %v (%s)", rErr, stderr)
			return
		}
		if stOut, _, sErr := m.env.runAs(m.ctx, "root", "", "systemctl", "is-active", "sublet-egress.service"); sErr != nil || strings.TrimSpace(stOut) != "active" {
			tc.Errorf("hegel nemesis sublet-egress.service not active after reload: state=%q err=%v", strings.TrimSpace(stOut), sErr)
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
				if soakDrainRequested() {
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
						targetSt.recordDeployOK(fmt.Sprintf("h-iso-%d", round), "blue-green", true, false, false, false)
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
		env.checkCoverageGates(t, map[string]int64{
			"deploys":          env.metrics.Deploys.Load(),
			"rollbacks":        env.metrics.Rollbacks.Load(),
			"secrets":          env.metrics.Secrets.Load(),
			"secret_imports":   env.metrics.SecretImports.Load(),
			"body_assertions":  env.metrics.BodyAssertions.Load(),
			"addon_checks":     env.metrics.AddonChecks.Load(),
			"worker_checks":    env.metrics.WorkerChecks.Load(),
			"cron_checks":      env.metrics.CronChecks.Load(),
			"hegel_nemeses":    env.metrics.HegelNemeses.Load(),
			"isolation_checks": env.metrics.IsolationChecks.Load(),
			"zero_leak_sweeps": env.metrics.ZeroLeakSweeps.Load(),
		})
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
	t.Logf("Hegel soak summary: seed=%d elapsed=%s rounds=%d passed_cases=%d cases_budget=%d duration_budget=%s failed_rounds=%d rollbacks=%d secret_imports=%d hegel_nemeses=%d addon=%d worker=%d cron=%d http_req=%d http_5xx=%d body_assert=%d body_err=%d ws_frames=%d ws_drops=%d isolation=%d",
		seed, elapsed.Round(time.Millisecond), rounds, totalPassed, cases, hegelDur, failedRounds,
		env.metrics.Rollbacks.Load(), env.metrics.SecretImports.Load(), env.metrics.HegelNemeses.Load(),
		env.metrics.AddonChecks.Load(), env.metrics.WorkerChecks.Load(), env.metrics.CronChecks.Load(),
		prober.httpTotal.Load(), prober.httpUnexpected5xx.Load(), env.metrics.BodyAssertions.Load(), prober.httpBodyMismatches.Load(),
		prober.wsFrames.Load(), prober.wsUnexpectedDrops.Load(),
		env.metrics.IsolationChecks.Load())
}

// ============================================================================
// Mode B: Timed Mini-Jepsen Chaos Soak (continue-on-error for full 8h+)
// ============================================================================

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
			states["soak-a"].recordDeployOK(initVer, "blue-green", true, false, false, false)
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
			case roll < 28:
				// Deploy (blue-green, recreate, auto_rollback, occasional fault or full builder rebuild)
				seq++
				runChaosDeploy(t.Context(), env, prober, rng, batch, seq, app, st)
			case roll < 37:
				// Phase 4.1: misbehaving apps (BOOT_DELAY, EXIT_ON_BOOT, OOM-kill, GET /crash, IGNORE_SIGTERM)
				seq++
				runChaosMisbehavingApp(t.Context(), env, prober, rng, batch, seq, app, st, states, hostHasSwap, &batchIgnoreSIGTERM)
			case roll < 43:
				// Phase 4.2: offline build diversity (multi-stage, ~24MB multi-layer, deterministic failing build)
				seq++
				runChaosBuildVariant(t.Context(), env, prober, rng, batch, seq, app, st)
			case roll < 53:
				// Secret set / import / unset with tracked sentinel
				seq++
				runChaosSecret(t.Context(), env, rng, batch, seq, app, st)
			case roll < 62:
				// Rollback
				runChaosRollback(t.Context(), env, prober, batch, app, st)
			case roll < 68:
				// Maintenance on / off
				runChaosMaintenance(t.Context(), env, prober, rng, batch, app, st)
			case roll < 74:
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
				App:        "soak-a",
				Version:    isoVer,
				Strategy:   "blue-green",
				WithVolume: true,
			})
			if _, stderr, err := env.runAs(t.Context(), "sublet-runtime", isoManifest,
				env.subletBin, "_server", "deploy", "--app", "soak-a", "--local", "--image", fx.imageV1, "--git-sha", fmt.Sprintf("b%diso", batch)); err != nil {
				env.recordFailure(batch, "iso_prep_deploy", "end-of-batch isolation prep deploy for soak-a failed: %v (%s)", err, stderr)
			} else {
				soakA.recordDeployOK(isoVer, "blue-green", true, false, false, false)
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

	// Only keep strict HTTP 5xx + body assertions enabled during hitless blue-green cutovers on already-live apps.
	oldBody := st.expectedBody()
	candBody := ver + ":" + st.pendingSecretHash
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

	env.logAction("op: deploy %s strat=%s auto_rb=%v fault=%s stage=%s", app, strat, autoRollback, fault, stageName)
	deploySpan := env.events.Begin(soakEvent{
		Actor: "client", Op: "deploy", App: app, Batch: batch,
		Strategy: strat, Version: ver, Detail: "fault=" + fault,
	})
	_, stderr, err := env.runAs(ctx, "sublet-runtime", raw, args...)
	finishBlueGreenDeployGate(ctx, env, prober, deploySpan, app, ver, err, bgGateTok)
	if fault == "none" {
		if err != nil {
			env.recordFailure(batch, "deploy_err", "healthy deploy %s (%s) failed: %v (%s)", app, strat, err, stderr)
			prober.SetStrictHTTP(app, false)
			return
		}
		st.recordDeployOK(ver, strat, withVol, withWorker, withCron, withAddon)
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
	oldBody := st.expectedBody()
	prevRel, hasPrev := st.prevRelease()
	wasLiveBG := st.isLive() && hasPrev && prevRel.strategy == "blue-green"
	if wasLiveBG {
		prober.SetStrictHTTPBodies(app, oldBody, prevRel.ver+":"+st.pendingSecretHash)
	} else {
		prober.SetStrictHTTP(app, false)
	}
	env.logAction("op: rollback %s", app)
	if _, stderr, err := env.runAs(ctx, "sublet-runtime", "", env.subletBin, "rollback", app); err != nil {
		// Rollback can legitimately fail if the previous release used a pruned builder tag or failed release;
		// only flag unexpected errors on pre-baked images.
		if !strings.Contains(stderr, "no previous release") {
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
	if _, stderr, err := env.runAs(ctx, "sublet-runtime", "", env.subletBin, "maintenance", app, mode); err != nil {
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

// runNemesisFault injects real OS/runtime chaos (SIGKILL mid-deploy, SIGKILL container,
// SIGKILL mid-prune, daemon-reload, Traefik restart, SIGKILL mid-build, external drift)
// and verifies recovery & convergence.
func runNemesisFault(ctx context.Context, env *soakEnv, prober *liveProber, rng *rand.Rand, bag *shuffleBag, batch, seq int, app string, st *appTracker, states map[string]*appTracker) {
	choice := bag.Next()
	switch choice {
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
		// SIGKILL a running soak container -> systemd Restart=on-failure should revive it or deploy recovers.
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
		} else if meta, pres, err := env.readMeta(ctx, app); err == nil && pres == PresencePresent && meta.ActivePort() >= 18000 {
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
		// Negative drift detection check: stop active web unit directly via systemctl (bypassing sublet),
		// verify `sublet status` flags `!` live drift, then recover with `sublet start` and verify drift clears.
		if !st.deployed || st.stopped || st.failed {
			bag.Requeue(choice)
			return
		}
		meta, pres, err := env.readMeta(ctx, app)
		if err != nil || pres != PresencePresent || meta.ActiveSlot == "" {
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
		if !st.maintenance {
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
		nemesisRestartStats(ctx, env, batch)

	case 17:
		nemesisKillDeployAndRestartUserManager(ctx, env, prober, rng, batch, seq, app, states)

	case 18:
		nemesisPauseDeployContention(ctx, env, prober, rng, batch, seq, app, states, 2)
	}
}
