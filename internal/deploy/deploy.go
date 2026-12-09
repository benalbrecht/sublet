package deploy

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/benalbrecht/sublet/internal/atomicfile"
	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/egress"
	"github.com/benalbrecht/sublet/internal/manifest"
	"github.com/benalbrecht/sublet/internal/quadlet"
	"github.com/benalbrecht/sublet/internal/secrets"
	"github.com/benalbrecht/sublet/internal/state"
	"github.com/benalbrecht/sublet/internal/telemetry"
	"github.com/benalbrecht/sublet/internal/traefik"
)

// Request specifies an app deployment against an already-built or pulled image.
type Request struct {
	ManifestRaw     []byte
	Manifest        *manifest.Manifest
	Files           map[string][]byte // raw config file payloads from sublet deploy (rel_path -> bytes)
	DeployedFiles   map[string]string // pre-hashed rel_path -> 64-hex sha256 (for rollback/redeploy)
	Image           string
	LocalImage      bool
	ImageUID        int  // auto-detected from image Config.User (default 0)
	ImageGID        int  // auto-detected from image Config.User (default 0)
	ImageUserKnown  bool // true when ImageUID/ImageGID came from an authoritative image inspect or release snapshot
	SkipReleaseHook bool // when true, skips manifest [deploy].release hook (default on Rollback)
	DeployID        string
	GitSHA          string
	EventName       string // optional override (e.g. telemetry.EventRollback)
	RsyncMS         int64
	BuildMS         int64
	StageTransferMS int64
	StoreLockWaitMS int64
	LockWaitMS      int64
}

// MetaEffect reports what a deploy or rollback operation published to meta.toml.
type MetaEffect string

const (
	MetaEffectNotAttempted          MetaEffect = "not_attempted"
	MetaEffectRejected              MetaEffect = "rejected"
	MetaEffectPurgingRejected       MetaEffect = "purging_rejected"
	MetaEffectNewReleasePublished   MetaEffect = "new_release_published"
	MetaEffectFailedStatusPublished MetaEffect = "failed_status_published"
)

// DomainDisposition reports the domain-claim outcome of a deploy or rollback operation.
type DomainDisposition string

const (
	DomainDispositionNotAttempted   DomainDisposition = "not_attempted"
	DomainDispositionConflict       DomainDisposition = "conflict"
	DomainDispositionReleased       DomainDisposition = "released"
	DomainDispositionRetained       DomainDisposition = "retained"
	DomainDispositionCleanupUnknown DomainDisposition = "cleanup_unknown"
	DomainDispositionSynced         DomainDisposition = "synced"
)

// Result reports the settled state and machine-readable write-site dispositions of a deploy or rollback.
type Result struct {
	App                       string                `json:"app,omitempty"`
	ActiveSlot                state.Slot            `json:"active_slot,omitempty"`
	ActivePorts               map[int]int           `json:"active_ports,omitempty"`
	ReleaseID                 string                `json:"release_id,omitempty"`
	Strategy                  manifest.Strategy     `json:"strategy,omitempty"`
	Event                     telemetry.DeployEvent `json:"event"`
	Warning                   string                `json:"warning,omitempty"`
	WarningStage              string                `json:"warning_stage,omitempty"`
	Warnings                  []string              `json:"warnings,omitempty"`
	MetaEffect                MetaEffect            `json:"meta_effect,omitempty"`
	MetaDurabilityUncertain   bool                  `json:"meta_durability_uncertain,omitzero"`
	MetaAllocations           int                   `json:"meta_allocations,omitzero"`
	DomainDisposition         DomainDisposition     `json:"domain_disposition,omitempty"`
	DomainDurabilityUncertain bool                  `json:"domain_durability_uncertain,omitzero"`
	ClaimID                   string                `json:"claim_id,omitempty"`
	AuthoritativeDomains      []string              `json:"authoritative_domains,omitempty"`
	Error                     string                `json:"error,omitempty"`
	Hint                      string                `json:"hint,omitempty"`
	RecentLogs                []string              `json:"recent_logs,omitempty"`
}

// Engine reconciles Quadlets, Traefik routes, secrets, and systemd lifecycle for deploys.
type Engine struct {
	Store                 *state.Store
	Traefik               *traefik.Writer
	Telemetry             *telemetry.Store
	Backend               backend.Backend
	Runner                backend.Runner
	Secrets               *secrets.Manager
	HTTPClient            *http.Client
	PollInterval          time.Duration
	CutoverDelay          time.Duration // fallback wait after writing Traefik YAML if Traefik API is unavailable (default 1s; negative disables unless TraefikAPIURL is explicitly set)
	TraefikAPIURL         string        // loopback Traefik router status API base URL (default traefik.DefaultAPIURL when CutoverDelay >= 0; "off" disables)
	CutoverSettleDelay    time.Duration // short floor wait after Traefik API confirms target slot (default 100ms; negative disables)
	CutoverConfirmTimeout time.Duration // max wait for reachable Traefik API to activate target slot (default 5s)
	HealthURLFunc         func(port int, healthPath string) string
	OnDomainsChanged      func(ctx context.Context, app string, domains []string)
	StatOwner             func(path string) (uid, gid uint32, ok bool) // optional override for volume owner mismatch hints
	ReadCgroupOOMKills    func(controlGroup string) (uint64, bool)     // optional override for cgroup v2 memory.events oom_kill lookup
	EgressConfigPath      string                                       // optional host egress.toml path (empty disables; CLI sets egress.DefaultConfigPath)
	EgressSocketDir       string                                       // optional override for host UDS directory
	EgressRootfsDir       string                                       // optional override for sidecar empty rootfs
	EgressSubletBin       string                                       // optional override for static sublet binary
	O11ySocketDir         string                                       // host O11y UDS directory (empty disables preflight stat; CLI sets o11y.DefaultSocketDir)
	CheckO11ySocket       func(sockPath string) error                  // optional override for O11y socket preflight check
	Logger                *slog.Logger                                 // optional structured logger for high-visibility recovery warnings
}

const (
	defaultCmdTimeout          = 60 * time.Second
	defaultCutoverFallback     = 1 * time.Second
	defaultCutoverSettleFloor  = 100 * time.Millisecond
	defaultCutoverConfirmLimit = 5 * time.Second
)

// priorState classifies the app's pre-deploy state so rollback and drain decisions
// are exhaustive rather than spread across overlapping booleans.
type priorState uint8

const (
	priorNone    priorState = iota // first deploy or no restorable web unit on disk (e.g. after auto_rollback=false)
	priorStopped                   // stopped app with a restorable web unit on disk
	priorRunning                   // live app (running or maintenance) with a restorable web unit on disk
)

type pendingVolChown struct {
	hostPath string
	newUID   int
	newGID   int
	oldUID   int
	oldGID   int
	hasOld   bool
}

// deployPlan captures all immutable inputs and staged artifacts for a single locked deploy transition.
type deployPlan struct {
	req                     Request
	m                       *manifest.Manifest
	meta                    *state.Meta
	sd                      backend.SystemdTarget
	strat                   manifest.Strategy
	prior                   priorState
	oldSlot                 state.Slot
	targetSlot              state.Slot
	targetPorts             map[int]int
	volDir                  string
	configDir               string
	deployedFiles           map[string]string // normalized rel_path -> 64-hex sha256 to persist in ReleaseSnapshot
	volumeOwners            map[string]string // target VolumeOwners to persist on SaveMeta commit
	pendingChowns           []pendingVolChown // existing-volume re-chowns deferred until recreate stops live writers
	appliedChowns           []pendingVolChown // subset of pendingChowns actually applied (restored on auto-rollback)
	routeCfg                traefik.RouteConfig
	egressSpec              *egress.AppSidecarSpec
	egressChanged           bool
	o11yChanged             bool
	displacedOldWeb         bool // live blue-green oldSlot was in a displaced rootless-netns at pre-start
	restartedDisplacedInfra bool // at least one displaced egress/o11y/addon restarted into the live rootless-netns
	rejoinedDisplacedWeb    bool // failed blue-green rollback restarted displaced oldSlot into the live rootless-netns
	candidateUnits          map[string]string
	stagedUnits             map[string]string // subset of candidateUnits actually written to disk so far
	fullUnits               map[string]string
	prevUnits               map[string]string // full on-disk unit snapshot captured before Phase 2 for transactional rollback
	prevRoute               []byte            // saved before pre-bounce retry write in recreate mode for auto_rollback
	releaseHookRan          bool              // set once deploy.release starts in recreate mode
	candidateStarted        bool              // set once blue-green candidate web service start has been attempted
	candidateStartAt        time.Time         // recorded right before starting candidate unit to scope logs and journalctl
	candidateOOMBaseline    uint64            // cgroup memory.events oom_kill baseline captured before starting candidate
	warnStage               string
	warnErrs                []error
	warnings                []string
	metaEffect              MetaEffect
	metaDurabilityUncertain bool
	publishedReleaseID      string
}

func blueGreenRollbackSlotNote(rejoined bool) string {
	if rejoined {
		return "previous slot restarted for rootless-netns-split-brain-recovery"
	}
	return "previous slot untouched"
}

func (p *deployPlan) addWarning(stage string, err error) {
	if err == nil {
		return
	}
	if p.warnStage == "" {
		p.warnStage = stage
	}
	p.warnErrs = append(p.warnErrs, err)
}

// runCmd executes cmd with an explicit deadline (respecting any tighter parent deadline)
// so a wedged subprocess can never hold the per-app .lock indefinitely.
func (e *Engine) runCmd(ctx context.Context, timeout time.Duration, cmd backend.Cmd) error {
	if timeout <= 0 {
		timeout = defaultCmdTimeout
	}
	cmdCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	_, err := e.Runner.Run(cmdCtx, cmd)
	return err
}

// isSystemdReexecDisconnect reports whether a systemctl error indicates the
// systemd --user D-Bus connection was dropped or momentarily refused while
// re-executing (e.g. SIGRTMIN+25 daemon-reexec triggered by unattended-upgrades).
func isSystemdReexecDisconnect(err error) bool {
	if err == nil {
		return false
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "d-bus connection terminated") ||
		strings.Contains(lower, "connection reset by peer") ||
		strings.Contains(lower, "transport endpoint is not connected") ||
		(strings.Contains(lower, "user scope bus") && strings.Contains(lower, "connection refused"))
}

func isUnitActivatingStart(uh unitHealth, ok bool) bool {
	return ok && uh.ActiveState == "activating" && uh.SubState != "auto-restart"
}

func (e *Engine) retryBackoff(ctx context.Context, base time.Duration) error {
	if e.PollInterval > 0 && e.PollInterval < base {
		base = e.PollInterval
	}
	if base <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(base)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// runSystemctlWithReexecRetry runs an idempotent systemctl command, retrying up to 3 times
// (500ms, 1000ms, 1500ms) only when systemd --user drops the D-Bus connection during a
// concurrent daemon-reexec. Genuine unit or persistent bus failures still fail closed.
func (e *Engine) runSystemctlWithReexecRetry(ctx context.Context, timeout time.Duration, cmd backend.Cmd) error {
	err := e.runCmd(ctx, timeout, cmd)
	for attempt := 1; err != nil && ctx.Err() == nil && attempt <= 3 && isSystemdReexecDisconnect(err); attempt++ {
		if sleepErr := e.retryBackoff(ctx, time.Duration(attempt)*500*time.Millisecond); sleepErr != nil {
			return err
		}
		err = e.runCmd(ctx, timeout, cmd)
	}
	return err
}

// daemonReload runs `systemctl [--user] daemon-reload`, retrying briefly if
// systemd --user drops the D-Bus connection during a concurrent daemon-reexec.
func (e *Engine) daemonReload(ctx context.Context, sd backend.SystemdTarget) error {
	return e.runSystemctlWithReexecRetry(ctx, defaultCmdTimeout, sd.SystemctlCmd("daemon-reload"))
}

// resetAndStart clears any prior systemd start-limit/failed state before an explicit
// deploy or lifecycle start/restart so rapid redeploys never trip StartLimitBurst,
// while still leaving systemd's crash-loop rate limiting intact for runtime crashes.
//
// It also recovers from two host-level transients without log scraping:
//  1. systemd --user daemon-reexec dropping systemctl's D-Bus wait socket mid-job:
//     joins an actively starting unit via `start`, or re-issues `action` otherwise
//     so a `restart` can never silently certify a stale container.
//  2. Transient exit=126 container/network setup failures (e.g. upstream pasta
//     netlink sequence mismatch under concurrency): retries once.
func (e *Engine) resetAndStart(ctx context.Context, sd backend.SystemdTarget, action, svc string) error {
	_ = e.runCmd(ctx, defaultCmdTimeout, sd.SystemctlCmd("reset-failed", svc))
	err := e.runCmd(ctx, defaultCmdTimeout, sd.SystemctlCmd(action, svc))
	if err == nil || ctx.Err() != nil {
		return err
	}

	retriedExit126 := false
	reexecRetries := 0
	for err != nil && ctx.Err() == nil {
		uh, ok := e.queryUnitHealth(ctx, sd, svc, 0)
		stillStarting := isUnitActivatingStart(uh, ok)

		if (stillStarting || isSystemdReexecDisconnect(err)) && reexecRetries < 2 {
			reexecRetries++
			var done bool
			done, err = e.retryAfterReexecDisconnect(ctx, sd, action, svc, stillStarting, reexecRetries, err)
			if done {
				return err
			}
			continue
		}

		if !retriedExit126 && ok && uh.Result == "exit-code" && uh.ExecMainStatus == 126 {
			retriedExit126 = true
			_ = e.runCmd(ctx, defaultCmdTimeout, sd.SystemctlCmd("reset-failed", svc))
			err = e.runCmd(ctx, defaultCmdTimeout, sd.SystemctlCmd(action, svc))
			continue
		}

		break
	}
	return err
}

func (e *Engine) retryAfterReexecDisconnect(
	ctx context.Context,
	sd backend.SystemdTarget,
	action, svc string,
	observedActivating bool,
	attempt int,
	origErr error,
) (bool, error) {
	if sleepErr := e.retryBackoff(ctx, time.Duration(attempt)*500*time.Millisecond); sleepErr != nil {
		return true, origErr
	}
	uh, ok := e.queryUnitHealth(ctx, sd, svc, 0)
	if observedActivating && ok {
		if uh.ActiveState == "active" {
			return true, nil
		}
		if uh.ActiveState == "failed" || uh.SubState == "auto-restart" {
			// The in-flight start job actually failed during reexec; surface the
			// failure rather than re-entering the reexec retry branch.
			return true, origErr
		}
	}
	retryAction := action
	if isUnitActivatingStart(uh, ok) || (observedActivating && !ok) {
		retryAction = "start"
	}
	return false, e.runCmd(ctx, defaultCmdTimeout, sd.SystemctlCmd(retryAction, svc))
}

func earlyFailureResult(app string, strat manifest.Strategy) *Result {
	return &Result{
		App:               app,
		Strategy:          strat,
		MetaEffect:        MetaEffectNotAttempted,
		DomainDisposition: DomainDispositionNotAttempted,
	}
}

func classifyClaimError(claimID string, err error) (DomainDisposition, bool) {
	if errors.Is(err, atomicfile.ErrDirSync) && claimID != "" {
		return DomainDispositionRetained, true
	}
	if errors.Is(err, state.ErrDomainConflict) {
		return DomainDispositionConflict, false
	}
	return DomainDispositionNotAttempted, false
}

func releaseClaimDisposition(store *state.Store, claimID string) (DomainDisposition, bool) {
	err := store.ReleaseDomainClaim(claimID)
	if err == nil {
		return DomainDispositionReleased, false
	}
	if errors.Is(err, atomicfile.ErrDirSync) {
		// Rename already removed the pending claim on this boot; only parent dir sync failed.
		return DomainDispositionReleased, true
	}
	// Known pre-rename failure (lock acquisition or pre-rename I/O): claim remains on disk.
	return DomainDispositionRetained, false
}

func applyDomainSyncDisposition(res *Result, authDomains []string, syncErr error) {
	if syncErr == nil {
		res.DomainDisposition = DomainDispositionSynced
		res.AuthoritativeDomains = slices.Clone(authDomains)
		return
	}
	if errors.Is(syncErr, atomicfile.ErrDirSync) {
		res.DomainDisposition = DomainDispositionSynced
		res.DomainDurabilityUncertain = true
		res.AuthoritativeDomains = slices.Clone(authDomains)
		return
	}
	res.DomainDisposition = DomainDispositionRetained
}

// acquireRuntimeStoreShared acquires LOCK_SH on apps/.runtime-store.lock so concurrent
// deploys, rollbacks, redeploys, starts, and boot converges run in parallel while serializing
// against exclusive runtime image GC. Must be called outside .alloc.lock and app.lock.
func (e *Engine) acquireRuntimeStoreShared(ctx context.Context) (unlock func(), waitMS int64, err error) {
	if e.Store == nil {
		return func() {}, 0, nil
	}
	started := time.Now()
	h, err := e.Store.AcquireRuntimeStoreShared(ctx)
	if err != nil {
		return nil, time.Since(started).Milliseconds(), err
	}
	return func() { _ = h.Unlock() }, time.Since(started).Milliseconds(), nil
}

// Deploy executes a locked, phased blue/green or recreate deployment.
// Domain leases are claimed before acquiring app.lock and committed/notified after app.lock releases.
func (e *Engine) Deploy(ctx context.Context, req Request) (res *Result, retErr error) {
	m := req.Manifest
	if m == nil {
		var err error
		m, err = manifest.Parse(req.ManifestRaw)
		if err != nil {
			e.recordEarlyFailure(req, "", "manifest", err)
			return earlyFailureResult("", ""), err
		}
	}
	strat := m.EffectiveStrategy()
	if req.Image == "" {
		err := fmt.Errorf("deploy %q: image is required", m.App)
		e.recordEarlyFailure(req, m.App, "validate", err)
		return earlyFailureResult(m.App, strat), err
	}
	if err := e.Backend.Preflight(ctx); err != nil {
		e.recordEarlyFailure(req, m.App, "preflight", err)
		return earlyFailureResult(m.App, strat), err
	}
	unlockStore, storeWaitMS, err := e.acquireRuntimeStoreShared(ctx)
	if err != nil {
		req.StoreLockWaitMS += storeWaitMS
		e.recordEarlyFailure(req, m.App, "store_lock", err)
		return earlyFailureResult(m.App, strat), err
	}
	defer unlockStore()
	req.StoreLockWaitMS += storeWaitMS
	if err := e.ensureBootReconciled(ctx, m.App); err != nil {
		e.recordEarlyFailure(req, m.App, "reconcile", err)
		return earlyFailureResult(m.App, strat), err
	}

	claimID, err := e.Store.ClaimDomains(m.App, m.AllDomains())
	if err != nil {
		e.recordEarlyFailure(req, m.App, "domains", err)
		disp, domUncertain := classifyClaimError(claimID, err)
		return &Result{
			App:                       m.App,
			Strategy:                  strat,
			ClaimID:                   claimID,
			MetaEffect:                MetaEffectNotAttempted,
			DomainDisposition:         disp,
			DomainDurabilityUncertain: domUncertain,
		}, err
	}
	claimSettled := false
	uncertainCommit := false
	defer func() {
		if !claimSettled && !uncertainCommit {
			_ = e.Store.ReleaseDomainClaim(claimID)
		}
	}()

	var (
		out       *Result
		depErr    error
		didCommit bool
	)
	lockStart := time.Now()
	allocations, lockErr := e.Store.WithEnsuredAppPortsTracked(m.App, e.Backend.UIDOffsetForApp, m.ContainerPorts(), func(tx *state.AppTx) error {
		req.LockWaitMS = time.Since(lockStart).Milliseconds()
		out, depErr = e.deployLocked(ctx, tx, m, req)
		if depErr == nil {
			didCommit = true
			return nil
		}
		if out != nil && out.MetaDurabilityUncertain {
			uncertainCommit = true
		}
		if _, isWarn := errors.AsType[*PostCommitWarningError](depErr); isWarn {
			didCommit = true
		}
		return depErr
	})
	if out == nil {
		out = earlyFailureResult(m.App, strat)
	}
	out.MetaAllocations = allocations
	return e.settleDomainClaim(ctx, m.App, claimID, m.AllDomains(), out, depErr, lockErr, didCommit, uncertainCommit, &claimSettled)
}

// settleDomainClaim finalizes a pre-acquired domain claim after a locked deploy or rollback
// attempt completes, releasing the claim on pre-commit failure or syncing authoritative
// domains and notifying OnDomainsChanged on commit.
func (e *Engine) settleDomainClaim(ctx context.Context, app, claimID string, wantDomains []string, out *Result, depErr, lockErr error, didCommit, uncertainCommit bool, claimSettled *bool) (*Result, error) {
	out.ClaimID = claimID
	if !didCommit {
		if errors.Is(lockErr, state.ErrAppPurging) && out.MetaEffect == MetaEffectNotAttempted {
			out.MetaEffect = MetaEffectPurgingRejected
		}
		if uncertainCommit {
			out.DomainDisposition = DomainDispositionRetained
		} else {
			out.DomainDisposition, out.DomainDurabilityUncertain = releaseClaimDisposition(e.Store, claimID)
			*claimSettled = true
		}
		return out, lockErr
	}

	*claimSettled = true
	authDomains, domChanged, cErr := syncAppDomainsWithRetry(ctx, e.Store, app, claimID)
	applyDomainSyncDisposition(out, authDomains, cErr)
	if cErr != nil {
		depErr = attachDomainCommitWarning(out, depErr, cErr)
	} else if e.OnDomainsChanged != nil && (domChanged || sameDomainSet(authDomains, wantDomains)) {
		e.OnDomainsChanged(ctx, app, authDomains)
	}
	return out, depErr
}

// sameDomainSet compares a normalized domain slice against manifest domains
// independent of case or TOML declaration order.
func sameDomainSet(authDomains, manifestDomains []string) bool {
	if len(authDomains) != len(manifestDomains) {
		return false
	}
	norm := make([]string, len(manifestDomains))
	for i, d := range manifestDomains {
		norm[i] = strings.ToLower(strings.TrimSpace(d))
	}
	slices.Sort(norm)
	return slices.Equal(authDomains, norm)
}

// syncAppDomainsWithRetry retries Store.SyncAppDomains outside .alloc.lock when a
// contending deploy/rollback/remove immediately acquires app.lock after our lock releases.
func syncAppDomainsWithRetry(ctx context.Context, store *state.Store, app, claimID string) ([]string, bool, error) {
	return syncAppDomainsWithBoundedRetry(ctx, store, app, claimID, 15*time.Second)
}

func syncAppDomainsWithBoundedRetry(ctx context.Context, store *state.Store, app, claimID string, limit time.Duration) ([]string, bool, error) {
	deadline := time.Now().Add(limit)
	for {
		doms, changed, err := store.SyncAppDomains(app, claimID)
		if err == nil || !errors.Is(err, state.ErrAppLockBusy) {
			return doms, changed, err
		}
		if !time.Now().Before(deadline) {
			return nil, false, err
		}
		timer := time.NewTimer(50 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, false, err
		case <-timer.C:
		}
	}
}

func attachDomainCommitWarning(res *Result, existingErr, commitErr error) error {
	if existingErr != nil {
		if wErr, ok := errors.AsType[*PostCommitWarningError](existingErr); ok {
			wErr.Err = errors.Join(wErr.Err, commitErr)
			if res != nil {
				res.Warning = wErr.Err.Error()
				res.Event.Error = res.Warning
			}
			return wErr
		}
		return errors.Join(existingErr, commitErr)
	}
	if res != nil {
		res.WarningStage = "domains"
		res.Warning = commitErr.Error()
		res.Event.Result = "warn"
		res.Event.ErrorStage = "domains"
		res.Event.Error = commitErr.Error()
	}
	return &PostCommitWarningError{
		Result: res,
		Stage:  "domains",
		Err:    commitErr,
	}
}

func (e *Engine) recordEarlyFailure(req Request, app, stage string, err error) {
	if e.Telemetry == nil || app == "" {
		return
	}
	_ = e.Telemetry.RecordDeploy(telemetry.DeployEvent{
		Timestamp:       time.Now().UTC(),
		Event:           cmp.Or(req.EventName, telemetry.EventDeploy),
		DeployID:        req.DeployID,
		App:             app,
		Image:           req.Image,
		GitSHA:          req.GitSHA,
		RsyncMS:         req.RsyncMS,
		BuildMS:         req.BuildMS,
		StageTransferMS: req.StageTransferMS,
		Result:          "error",
		ErrorStage:      stage,
		Error:           err.Error(),
	})
}

func (e *Engine) deployLocked(ctx context.Context, tx *state.AppTx, m *manifest.Manifest, req Request) (res *Result, retErr error) {
	started := time.Now()
	ev := telemetry.DeployEvent{
		Timestamp:       started.UTC(),
		Event:           cmp.Or(req.EventName, telemetry.EventDeploy),
		DeployID:        req.DeployID,
		App:             m.App,
		Image:           req.Image,
		GitSHA:          req.GitSHA,
		RsyncMS:         req.RsyncMS,
		BuildMS:         req.BuildMS,
		StageTransferMS: req.StageTransferMS,
		StoreLockWaitMS: req.StoreLockWaitMS,
		LockWaitMS:      req.LockWaitMS,
		Result:          "ok",
	}
	var plan *deployPlan
	fail := func(stage string, err error) (*Result, error) {
		ev.Result = "error"
		ev.ErrorStage = stage
		failRes := &Result{
			App:        m.App,
			Strategy:   m.EffectiveStrategy(),
			MetaEffect: MetaEffectRejected,
		}
		if ce, ok := errors.AsType[*CandidateFailureError](err); ok {
			ev.Error = ce.TelemetrySummary()
			failRes.Error = ce.Summary
			if full := err.Error(); full != ce.Error() {
				if suffix, hasSuffix := strings.CutPrefix(full, ce.Error()); hasSuffix {
					if trimmed := strings.TrimSpace(suffix); trimmed != "" {
						failRes.Error = ce.Summary + " " + trimmed
					}
				}
			}
			failRes.Hint = ce.Hint
			failRes.RecentLogs = ce.RecentLogs
		} else {
			ev.Error = err.Error()
		}
		if plan != nil {
			failRes.Strategy = plan.strat
			if plan.metaEffect != "" {
				failRes.MetaEffect = plan.metaEffect
			}
			failRes.MetaDurabilityUncertain = plan.metaDurabilityUncertain
			failRes.ReleaseID = plan.publishedReleaseID
		}
		return failRes, err
	}
	defer func() {
		ev.DurationMS = time.Since(started).Milliseconds()
		if plan != nil {
			ev.RejoinedDisplacedWeb = plan.rejoinedDisplacedWeb
		}
		if res != nil {
			res.Event = ev
		}
		if e.Telemetry != nil && ev.App != "" {
			_ = e.Telemetry.RecordDeploy(ev)
		}
	}()

	// Phase 1: Prepare plan (volumes, log files, unit rendering, previous unit snapshot).
	// No existing systemd units or Traefik routes are modified during Prepare.
	var stage string
	var err error
	plan, stage, err = e.prepareDeploy(ctx, tx, m, req, &ev)
	if err != nil {
		return fail(stage, err)
	}

	// Phase 2: Stage candidate & verify healthcheck (blue-green leaves workers/cron/old web untouched).
	if stage, err := e.stageAndVerifyCandidate(ctx, tx, plan, &ev); err != nil {
		return fail(stage, err)
	}

	// Phase 3: Atomic commit (StageRelease + Traefik live swap + SaveMeta together so state never splits).
	if stage, err := e.commitLiveTraffic(ctx, tx, plan); err != nil {
		return fail(stage, err)
	}

	// Phase 4: Best-effort post-commit convergence (drain old slot, sync workers/cron, stop removed units, prune secrets & configs).
	warnStage, warnErr := e.convergePostCommit(ctx, tx, plan, &ev)

	out := &Result{
		App:         m.App,
		ActiveSlot:  plan.targetSlot,
		ActivePorts: plan.targetPorts,
		ReleaseID:   plan.meta.ActiveReleaseID,
		Strategy:    plan.strat,
		Warnings:    plan.warnings,
		MetaEffect:  MetaEffectNewReleasePublished,
	}
	if warnErr != nil {
		ev.Result = "warn"
		ev.ErrorStage = warnStage
		ev.Error = warnErr.Error()
		out.WarningStage = warnStage
		out.Warning = warnErr.Error()
		return out, &PostCommitWarningError{
			Result: out,
			Stage:  warnStage,
			Err:    warnErr,
		}
	}
	return out, nil
}

// validateRenderedUnitsFn is the pre-publication Quadlet validation hook (overridable in tests).
var validateRenderedUnitsFn = quadlet.ValidateRenderedUnits

func verifyCandidateFinalSharedUnits(app string, slot state.Slot, candUnits, fullUnits map[string]string) error {
	webFile := quadlet.WebUnitFile(app, slot)
	for name, candContent := range candUnits {
		if name == webFile {
			continue
		}
		finalContent, ok := fullUnits[name]
		if !ok || finalContent != candContent {
			return fmt.Errorf("candidate and final rendered unit %q diverged", name)
		}
	}
	return nil
}

// DescribeCmd returns a concise, env-redacted string for test and error diagnostics.
func DescribeCmd(c backend.Cmd) string {
	return c.Name + " " + strings.Join(c.RedactedArgs(), " ")
}
