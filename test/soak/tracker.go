//go:build linux && podman && soak

package soak_test

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"

	"github.com/benalbrecht/sublet/internal/secrets"
	"github.com/benalbrecht/sublet/internal/state"
)

type releaseExpectation struct {
	ver                string
	gitSHA             string
	secretHash         string
	hasAPIKey          bool
	strategy           string
	withAPIKeySecret   bool
	withVolume         bool
	withFiles          bool
	withWorker         bool
	withCron           bool
	withCronVol        bool
	withAddon          bool
	withAddonSecretEnv bool
	withAddonHealth    bool
	withO11y           bool
}

func (r releaseExpectation) requiresAPIKey() bool {
	return r.withAPIKeySecret || r.withAddonSecretEnv
}

// isMissingAPIKeyErr reports whether stderr contains the fail-closed unset-secret
// diagnostic for API_KEY emitted by manifest.ValidateAllSecretRefs / ResolveRoleSecrets.
func isMissingAPIKeyErr(stderr string) bool {
	return strings.Contains(stderr, "references unset secret(s):") &&
		strings.Contains(stderr, "API_KEY") &&
		strings.Contains(stderr, "sublet secret set")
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
	withO11y    bool
	deploysOK   int

	pendingSecretHash string // updated immediately on secret set/import/unset
	pendingHasAPIKey  bool   // true when API_KEY is currently staged/active in meta.ActiveSecrets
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

func (a *appTracker) expectedSecretHash(withAPIKeySecret bool) string {
	if withAPIKeySecret {
		return a.pendingSecretHash
	}
	return secretHash("")
}

func (a *appTracker) expectedBodyFor(ver string, withAPIKeySecret bool) string {
	return ver + ":" + a.expectedSecretHash(withAPIKeySecret)
}

func (a *appTracker) activeRelease() (releaseExpectation, bool) {
	if len(a.releases) == 0 {
		return releaseExpectation{}, false
	}
	return a.releases[len(a.releases)-1], true
}

func (a *appTracker) prevRelease() (releaseExpectation, bool) {
	if len(a.releases) < 2 {
		return releaseExpectation{}, false
	}
	return a.releases[len(a.releases)-2], true
}

func (a *appTracker) setSecret(val string) {
	a.pendingSecretHash = secretHash(val)
	a.pendingHasAPIKey = true
}

func (a *appTracker) unsetSecret() {
	a.pendingSecretHash = secretHash("")
	a.pendingHasAPIKey = false
}

func (a *appTracker) recordDeployOK(rel releaseExpectation) {
	a.deployed = true
	a.stopped = false
	a.failed = false
	a.withVolume = rel.withVolume
	a.withWorker = rel.withWorker
	a.withCron = rel.withCron
	a.withAddon = rel.withAddon
	a.withO11y = rel.withO11y
	a.deploysOK++
	if rel.gitSHA == "" {
		rel.gitSHA = rel.ver
	}
	rel.secretHash = a.expectedSecretHash(rel.withAPIKeySecret)
	rel.hasAPIKey = rel.requiresAPIKey()
	a.liveSecretHash = rel.secretHash
	a.releases = append(a.releases, rel)
}

func (a *appTracker) recordRedeployOK() {
	a.stopped = false
	a.failed = false
	a.deploysOK++
	if len(a.releases) > 0 {
		cur := a.releases[len(a.releases)-1]
		a.withVolume = cur.withVolume
		a.withWorker = cur.withWorker
		a.withCron = cur.withCron
		a.withAddon = cur.withAddon
		a.withO11y = cur.withO11y
		cur.secretHash = a.expectedSecretHash(cur.withAPIKeySecret)
		cur.hasAPIKey = cur.requiresAPIKey()
		a.liveSecretHash = cur.secretHash
		a.releases = append(a.releases, cur)
	}
}

func (a *appTracker) recordRollbackOK() {
	a.stopped = false
	a.failed = false
	if len(a.releases) >= 2 {
		prev := a.releases[len(a.releases)-2]
		a.withVolume = prev.withVolume
		a.withWorker = prev.withWorker
		a.withCron = prev.withCron
		a.withAddon = prev.withAddon
		a.withO11y = prev.withO11y
		secHash := a.expectedSecretHash(prev.withAPIKeySecret)
		a.liveSecretHash = secHash
		a.releases = append(a.releases, releaseExpectation{
			ver:                prev.ver,
			gitSHA:             prev.gitSHA,
			secretHash:         secHash,
			hasAPIKey:          prev.requiresAPIKey(),
			strategy:           prev.strategy,
			withAPIKeySecret:   prev.withAPIKeySecret,
			withVolume:         prev.withVolume,
			withFiles:          prev.withFiles,
			withWorker:         prev.withWorker,
			withCron:           prev.withCron,
			withCronVol:        prev.withCronVol,
			withAddon:          prev.withAddon,
			withAddonSecretEnv: prev.withAddonSecretEnv,
			withAddonHealth:    prev.withAddonHealth,
			withO11y:           prev.withO11y,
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
		st.pendingHasAPIKey = true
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
		strat := string(m.EffectiveStrategy())
		addon, hasAddon := m.Addons["cache"]
		cronJob, hasCron := m.Cron["tick"]
		withAPIKeySecret := len(m.SecretRefs) > 0
		withAddonSecretEnv := hasAddon && len(addon.SecretRefs) > 0
		rebuilt = append(rebuilt, releaseExpectation{
			ver:                m.Env["APP_VER"],
			gitSHA:             cmp.Or(env.readReleaseGitSHA(ctx, app, relID), m.Env["APP_VER"]),
			secretHash:         st.expectedSecretHash(withAPIKeySecret),
			hasAPIKey:          withAPIKeySecret || withAddonSecretEnv,
			strategy:           strat,
			withAPIKeySecret:   withAPIKeySecret,
			withVolume:         len(m.Web.Volumes) > 0,
			withFiles:          m.HasFiles(),
			withWorker:         len(m.Workers) > 0,
			withCron:           hasCron,
			withCronVol:        hasCron && len(cronJob.Volumes) > 0,
			withAddon:          hasAddon,
			withAddonSecretEnv: withAddonSecretEnv,
			withAddonHealth:    hasAddon && !addon.Healthcheck.IsZero(),
			withO11y:           m.HasTelemetry(),
		})
	}
	if len(rebuilt) > 0 {
		cur := &rebuilt[len(rebuilt)-1]
		st.withVolume = cur.withVolume
		st.withWorker = cur.withWorker
		st.withCron = cur.withCron
		st.withAddon = cur.withAddon
		st.withO11y = cur.withO11y
		if (meta.Status == state.StatusRunning || meta.Status == state.StatusMaintenance) && soakActivePort(meta) >= state.MinAppPort {
			if body, err := fetchDirectBody(ctx, soakActivePort(meta)); err == nil {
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
		st.withO11y = false
	}
}

// ============================================================================
// Mode A: Live Hegel Stateful Model (deterministic shrinking against Podman)
// ============================================================================
