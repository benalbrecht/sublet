package deploy

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/benalbrecht/sublet/internal/atomicfile"
	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/build"
	"github.com/benalbrecht/sublet/internal/egress"
	"github.com/benalbrecht/sublet/internal/manifest"
	"github.com/benalbrecht/sublet/internal/o11y"
	"github.com/benalbrecht/sublet/internal/probe"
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
	App                       string            `json:"App,omitempty"`
	ActiveSlot                state.Slot        `json:"ActiveSlot,omitempty"`
	ActivePort                int               `json:"ActivePort,omitzero"`
	ReleaseID                 string            `json:"ReleaseID,omitempty"`
	Strategy                  manifest.Strategy `json:"Strategy,omitempty"`
	Event                     telemetry.DeployEvent
	Warning                   string            `json:"Warning,omitempty"`
	WarningStage              string            `json:"WarningStage,omitempty"`
	Warnings                  []string          `json:"Warnings,omitempty"`
	MetaEffect                MetaEffect        `json:"MetaEffect,omitempty"`
	MetaDurabilityUncertain   bool              `json:"MetaDurabilityUncertain,omitzero"`
	MetaAllocations           int               `json:"MetaAllocations,omitzero"`
	DomainDisposition         DomainDisposition `json:"DomainDisposition,omitempty"`
	DomainDurabilityUncertain bool              `json:"DomainDurabilityUncertain,omitzero"`
	ClaimID                   string            `json:"ClaimID,omitempty"`
	AuthoritativeDomains      []string          `json:"AuthoritativeDomains,omitempty"`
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
	targetPort              int
	volDir                  string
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

// resetAndStart clears any prior systemd start-limit/failed state before an explicit
// deploy or lifecycle start/restart so rapid redeploys never trip StartLimitBurst,
// while still leaving systemd's crash-loop rate limiting intact for runtime crashes.
func (e *Engine) resetAndStart(ctx context.Context, sd backend.SystemdTarget, action, svc string) error {
	_ = e.runCmd(ctx, defaultCmdTimeout, sd.SystemctlCmd("reset-failed", svc))
	return e.runCmd(ctx, defaultCmdTimeout, sd.SystemctlCmd(action, svc))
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
	if err := e.ensureBootReconciled(ctx, m.App); err != nil {
		e.recordEarlyFailure(req, m.App, "reconcile", err)
		return earlyFailureResult(m.App, strat), err
	}

	claimID, err := e.Store.ClaimDomains(m.App, m.Domains)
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
	allocations, lockErr := e.Store.WithEnsuredAppTracked(m.App, e.Backend.UIDOffsetForApp, func(tx *state.AppTx) error {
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
	out.ClaimID = claimID

	if !didCommit {
		if errors.Is(lockErr, state.ErrAppPurging) && out.MetaEffect == MetaEffectNotAttempted {
			out.MetaEffect = MetaEffectPurgingRejected
		}
		if uncertainCommit {
			out.DomainDisposition = DomainDispositionRetained
		} else {
			out.DomainDisposition, out.DomainDurabilityUncertain = releaseClaimDisposition(e.Store, claimID)
			claimSettled = true
		}
		return out, lockErr
	}

	claimSettled = true
	authDomains, domChanged, cErr := syncAppDomainsWithRetry(ctx, e.Store, m.App, claimID)
	applyDomainSyncDisposition(out, authDomains, cErr)
	if cErr != nil {
		depErr = attachDomainCommitWarning(out, depErr, cErr)
	} else if e.OnDomainsChanged != nil && (domChanged || sameDomainSet(authDomains, m.Domains)) {
		e.OnDomainsChanged(ctx, m.App, authDomains)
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
		Result:          "ok",
	}
	var plan *deployPlan
	fail := func(stage string, err error) (*Result, error) {
		ev.Result = "error"
		ev.ErrorStage = stage
		if ce, ok := errors.AsType[*CandidateFailureError](err); ok {
			ev.Error = ce.TelemetrySummary()
		} else {
			ev.Error = err.Error()
		}
		failRes := &Result{
			App:        m.App,
			Strategy:   m.EffectiveStrategy(),
			MetaEffect: MetaEffectRejected,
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

	// Phase 4: Best-effort post-commit convergence (drain old slot, sync workers/cron, stop removed units, prune secrets).
	warnStage, warnErr := e.convergePostCommit(ctx, plan, &ev)

	out := &Result{
		App:        m.App,
		ActiveSlot: plan.targetSlot,
		ActivePort: plan.targetPort,
		ReleaseID:  plan.meta.ActiveReleaseID,
		Strategy:   plan.strat,
		Warnings:   plan.warnings,
		MetaEffect: MetaEffectNewReleasePublished,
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

func (e *Engine) prepareDeploy(ctx context.Context, tx *state.AppTx, m *manifest.Manifest, req Request, ev *telemetry.DeployEvent) (*deployPlan, string, error) {
	meta := tx.Meta()
	strat := m.EffectiveStrategy()
	ev.Strategy = string(strat)
	firstDeploy := meta.ActiveImage == ""
	oldSlot := meta.ActiveSlot
	if !oldSlot.Valid() {
		oldSlot = state.SlotBlue
	}

	sd := e.Backend.Systemd()
	prevUnits, err := quadlet.ReadAllTargetUnits(sd, m.App)
	if err != nil {
		return nil, "quadlet", fmt.Errorf("snapshot existing units: %w", err)
	}
	prior := classifyPriorState(firstDeploy, m.App, oldSlot, meta, prevUnits)

	volOwners, pendingChowns, err := e.ensureVolumes(ctx, tx, m, meta, req, strat, prior)
	if err != nil {
		return nil, "volumes", err
	}

	targetSlot := state.SlotBlue
	targetPort := meta.PortA
	if !firstDeploy {
		ev.SlotFrom = string(oldSlot)
		if strat == manifest.StrategyBlueGreen {
			targetSlot, targetPort = meta.InactiveSlot()
		} else {
			targetSlot = oldSlot
			targetPort = meta.ActivePort()
		}
	}
	ev.SlotTo = string(targetSlot)

	egressSpec, err := e.loadEgressSpec(m.App)
	if err != nil {
		return nil, "egress", err
	}

	var logDir string
	if e.Telemetry != nil {
		var err error
		logDir, err = e.Telemetry.AppLogDir(m.App)
		if err != nil {
			return nil, "telemetry", err
		}
		logFiles := quadlet.LogFiles(m, targetSlot)
		if egressSpec != nil {
			logFiles = append(logFiles, quadlet.EgressLogFile)
		}
		for _, logFile := range logFiles {
			if _, err := e.Telemetry.EnsureAppLogFile(m.App, logFile); err != nil {
				return nil, "telemetry", err
			}
		}
	}

	routeCfg, err := desiredRoute(m, targetSlot, targetPort, meta.Maintenance)
	if err != nil {
		return nil, "manifest", err
	}

	if m.HasTelemetry() {
		if err := e.checkO11yReady(); err != nil {
			return nil, "o11y", err
		}
	}

	volDir := filepath.Join(e.Store.BaseDir(), "apps", m.App, "volumes")
	renderOpts := quadlet.RenderOptions{
		Manifest:        m,
		Meta:            meta,
		Backend:         e.Backend,
		Image:           req.Image,
		LocalImage:      req.LocalImage,
		Slot:            targetSlot,
		HostPort:        targetPort,
		VolumeDir:       volDir,
		LogDir:          logDir,
		EgressSpec:      egressSpec,
		EgressSocketDir: e.EgressSocketDir,
		EgressRootfsDir: e.EgressRootfsDir,
		EgressSubletBin: e.EgressSubletBin,
		O11ySocketDir:   e.O11ySocketDir,
	}
	candOpts := renderOpts
	candOpts.OmitWebAutostart = true
	candUnits, err := quadlet.RenderCandidate(candOpts)
	if err != nil {
		return nil, "quadlet", err
	}
	if err := validateRenderedUnitsFn(candOpts, quadlet.PhaseCandidate, candUnits); err != nil {
		return nil, "quadlet", fmt.Errorf("validate candidate units: %w", err)
	}
	fullUnits, err := quadlet.RenderApp(renderOpts)
	if err != nil {
		return nil, "quadlet", err
	}
	if err := validateRenderedUnitsFn(renderOpts, quadlet.PhaseFinal, fullUnits); err != nil {
		return nil, "quadlet", fmt.Errorf("validate final units: %w", err)
	}
	if err := verifyCandidateFinalSharedUnits(m.App, targetSlot, candUnits, fullUnits); err != nil {
		return nil, "quadlet", err
	}

	egFile := quadlet.EgressUnitFile(m.App)
	egChanged := egressSpec != nil && prevUnits[egFile] != candUnits[egFile]
	o11yFile := quadlet.O11yUnitFile(m.App)
	o11yChanged := m.HasTelemetry() && prevUnits[o11yFile] != candUnits[o11yFile]

	return &deployPlan{
		req:            req,
		m:              m,
		meta:           meta,
		sd:             sd,
		strat:          strat,
		prior:          prior,
		oldSlot:        oldSlot,
		targetSlot:     targetSlot,
		targetPort:     targetPort,
		volDir:         volDir,
		volumeOwners:   volOwners,
		pendingChowns:  pendingChowns,
		routeCfg:       routeCfg,
		egressSpec:     egressSpec,
		egressChanged:  egChanged,
		o11yChanged:    o11yChanged,
		candidateUnits: candUnits,
		fullUnits:      fullUnits,
		prevUnits:      prevUnits,
	}, "", nil
}

func expectedQuadletServices(units map[string]string) []string {
	out := make([]string, 0, len(units))
	for name := range units {
		switch {
		case strings.HasSuffix(name, ".container"):
			out = append(out, strings.TrimSuffix(name, ".container")+".service")
		case strings.HasSuffix(name, ".network"):
			out = append(out, strings.TrimSuffix(name, ".network")+"-network.service")
		}
	}
	slices.Sort(out)
	return out
}

func (e *Engine) stageAndVerifyCandidate(ctx context.Context, tx *state.AppTx, p *deployPlan, ev *telemetry.DeployEvent) (string, error) {
	// Pre-validate the complete target unit set (web, egress, addons, workers, cron) in an
	// isolated QUADLET_UNIT_DIRS dry-run before writing anything to disk or cutting over traffic.
	if err := e.Backend.ValidateQuadlets(ctx, p.fullUnits, expectedQuadletServices(p.fullUnits)); err != nil {
		return "quadlet", err
	}

	// Write ONLY pre-cutover units safe to stage while the live app is serving traffic:
	// - blue-green / first deploy / stopped app: network, egress, addons, and candidate web slot (OmitWebAutostart).
	// - recreate on a live app: ONLY prereq infra units (network, egress, addons); the live
	//   web-<slot>.container stays completely untouched on disk until verifyRecreateCandidate
	//   has drained and stopped the running container.
	initialUnits := maps.Clone(p.candidateUnits)
	if p.strat == manifest.StrategyRecreate && p.prior == priorRunning {
		delete(initialUnits, quadlet.WebUnitFile(p.m.App, p.targetSlot))
	}
	p.stagedUnits = make(map[string]string, len(p.candidateUnits))

	if len(initialUnits) > 0 {
		if err := quadlet.WriteTargetUnits(p.sd, p.m.App, initialUnits); err != nil {
			return "quadlet", fmt.Errorf("write candidate quadlets: %w", err)
		}
		maps.Copy(p.stagedUnits, initialUnits)

		reloadStart := time.Now()
		if err := e.runCmd(ctx, defaultCmdTimeout, p.sd.SystemctlCmd("daemon-reload")); err != nil {
			ev.DaemonReloadMS = time.Since(reloadStart).Milliseconds()
			e.rollbackStagedUnits(ctx, p)
			return "daemon_reload", fmt.Errorf("systemd daemon-reload: %w", err)
		}
		ev.DaemonReloadMS = time.Since(reloadStart).Milliseconds()
	}

	hasNetwork := p.candidateUnits[quadlet.NetworkUnitFile(p.m.App)] != ""
	displaced, err := e.ensureAppNetwork(ctx, p.sd, p.m.App, hasNetwork)
	if err != nil {
		e.rollbackStagedUnits(ctx, p)
		return "network", err
	}
	if p.strat == manifest.StrategyBlueGreen && p.prior == priorRunning && displaced[quadlet.WebServiceName(p.m.App, p.oldSlot)] {
		p.displacedOldWeb = true
	}

	if stage, err := e.startStageInfraUnits(ctx, p, displaced); err != nil {
		e.rollbackStagedUnits(ctx, p)
		return stage, err
	}

	switch p.strat {
	case manifest.StrategyBlueGreen:
		return e.verifyBlueGreenCandidate(ctx, p, ev)
	case manifest.StrategyRecreate:
		return e.verifyRecreateCandidate(ctx, tx, p, ev)
	default:
		return "validate", fmt.Errorf("unsupported strategy %q", p.strat)
	}
}

func (e *Engine) startStageInfraUnits(ctx context.Context, p *deployPlan, displaced map[string]bool) (string, error) {
	if p.egressSpec != nil {
		egFile := quadlet.EgressUnitFile(p.m.App)
		egSvc := quadlet.EgressServiceName(p.m.App)
		if err := e.startOneInfraUnit(ctx, p, egFile, egSvc, p.egressChanged, displaced[egSvc], "egress sidecar"); err != nil {
			return "egress", err
		}
	}
	if p.m.HasTelemetry() {
		o11yFile := quadlet.O11yUnitFile(p.m.App)
		o11ySvc := quadlet.O11yServiceName(p.m.App)
		if err := e.startOneInfraUnit(ctx, p, o11yFile, o11ySvc, p.o11yChanged, displaced[o11ySvc], "o11y sidecar"); err != nil {
			return "o11y", err
		}
	}
	for _, name := range slices.Sorted(maps.Keys(p.m.Addons)) {
		addonFile := quadlet.AddonUnitFile(p.m.App, name)
		addonSvc := quadlet.AddonServiceName(p.m.App, name)
		changed := p.prevUnits[addonFile] != p.candidateUnits[addonFile]
		if err := e.startOneInfraUnit(ctx, p, addonFile, addonSvc, changed, displaced[addonSvc], fmt.Sprintf("addon %q", name)); err != nil {
			return "addons", err
		}
	}
	return "", nil
}

func (e *Engine) startOneInfraUnit(ctx context.Context, p *deployPlan, unitFile, svc string, unitChanged, isDisplaced bool, label string) error {
	action, err := e.infraStartAction(ctx, unitFile, p.prevUnits[unitFile], p.candidateUnits[unitFile], unitChanged || isDisplaced)
	if err != nil {
		return fmt.Errorf("inspect %s: %w", label, err)
	}
	if err := e.resetAndStart(ctx, p.sd, action, svc); err != nil {
		return fmt.Errorf("%s %s: %w", action, label, err)
	}
	if isDisplaced && action == "restart" {
		p.restartedDisplacedInfra = true
	}
	return nil
}

func (e *Engine) infraStartAction(ctx context.Context, unitFile, prev, cand string, changed bool) (string, error) {
	if prev != "" && changed {
		return "restart", nil
	}
	stale, err := e.isContainerRunningStaleHash(ctx, unitFile, cand)
	if err != nil {
		return "", err
	}
	if stale {
		return "restart", nil
	}
	return "start", nil
}

// restoreUnitSnapshot transactionally restores the exact pre-deploy unit set on disk,
// stopping and removing any newly introduced units (candidate web slot, egress sidecar,
// addons, network) and restarting any modified pre-existing egress sidecar or addons.
func (e *Engine) restoreUnitSnapshot(ctx context.Context, p *deployPlan) error {
	if len(p.stagedUnits) == 0 {
		return nil
	}
	var added []string
	modified := make(map[string]string)
	for name, stagedContent := range p.stagedUnits {
		prevContent, existed := p.prevUnits[name]
		if !existed {
			added = append(added, name)
		} else if prevContent != stagedContent {
			modified[name] = prevContent
		}
	}
	slices.Sort(added)

	// Defense-in-depth: restore any overwritten pre-existing units and reload systemd
	// BEFORE stopping newly added units so systemd cannot propagate stop through Requires=
	// to any surviving unit.
	var detachErr error
	if len(added) > 0 && len(modified) > 0 {
		detachWriteErr := quadlet.WriteTargetUnits(p.sd, p.m.App, modified)
		detachReloadErr := e.runCmd(ctx, defaultCmdTimeout, p.sd.SystemctlCmd("daemon-reload"))
		detachErr = errors.Join(detachWriteErr, detachReloadErr)
	}

	toStop := unitsToStopOnRestore(p, added)
	var stopErr error
	if len(toStop) > 0 {
		_, stopErr = e.stopUnitFilesOrdered(ctx, p.sd, toStop, defaultCmdTimeout)
	}
	e.restoreDeferredChowns(ctx, p)

	_, syncErr := quadlet.SyncTargetUnits(p.sd, p.m.App, p.prevUnits, nil)
	reloadErr := e.runCmd(ctx, defaultCmdTimeout, p.sd.SystemctlCmd("daemon-reload"))

	var netErr error
	netFile := quadlet.NetworkUnitFile(p.m.App)
	if _, existed := p.prevUnits[netFile]; !existed {
		if _, staged := p.stagedUnits[netFile]; staged {
			netErr = e.Backend.RemoveNetwork(ctx, p.m.App)
		}
	}

	var restartErrs []error
	if p.prior == priorRunning {
		restartErrs = e.restartModifiedInfraUnits(ctx, p, modified)
		// After restoring infra units, inspect surviving units: if a blue-green
		// rollback leaves web-<oldSlot> displaced in an old rootless-netns while at
		// least one surviving addon/egress/o11y unit is in the live rootless-netns,
		// restart web-<oldSlot> now so it rejoins instead of staying permanently
		// split-brained. Report rejoinedDisplacedWeb only after a successful restart.
		if e.shouldRejoinDisplacedOldWeb(ctx, p) {
			oldWebSvc := quadlet.WebServiceName(p.m.App, p.oldSlot)
			if e.Logger != nil {
				e.Logger.Warn("restarting live web slot on blue-green rollback to rejoin live rootless-netns",
					"reason", "rootless-netns-split-brain-recovery",
					"app", p.m.App,
					"slot", p.oldSlot,
					"unit", oldWebSvc,
				)
			}
			if err := e.resetAndStart(ctx, p.sd, "restart", oldWebSvc); err != nil {
				restartErrs = append(restartErrs, fmt.Errorf("rejoin displaced %s after rollback: %w", oldWebSvc, err))
			} else {
				p.rejoinedDisplacedWeb = true
			}
		}
	}
	return errors.Join(append([]error{detachErr, stopErr, syncErr, reloadErr, netErr}, restartErrs...)...)
}

func (e *Engine) displacedUnitsMap(ctx context.Context, app string) (map[string]bool, error) {
	displacedSlice, err := e.Backend.DisplacedAppUnits(ctx, app)
	if err != nil {
		return nil, err
	}
	if len(displacedSlice) == 0 {
		return nil, nil
	}
	displaced := make(map[string]bool, len(displacedSlice))
	for _, svc := range displacedSlice {
		displaced[svc] = true
	}
	return displaced, nil
}

func infraServicesFromUnitFiles(app string, units map[string]string) []string {
	var svcs []string
	for _, name := range slices.Sorted(maps.Keys(units)) {
		u, ok := quadlet.ParseUnitFile(name)
		if !ok {
			continue
		}
		switch u.Role {
		case "egress":
			svcs = append(svcs, quadlet.EgressServiceName(app))
		case "o11y":
			svcs = append(svcs, quadlet.O11yServiceName(app))
		case "addon":
			svcs = append(svcs, quadlet.AddonServiceName(app, u.Name))
		}
	}
	return svcs
}

func (e *Engine) shouldRejoinDisplacedOldWeb(ctx context.Context, p *deployPlan) bool {
	if p.prior != priorRunning || p.strat != manifest.StrategyBlueGreen {
		return false
	}
	survivingInfra := infraServicesFromUnitFiles(p.m.App, p.prevUnits)
	if len(survivingInfra) == 0 {
		return false
	}
	oldWebSvc := quadlet.WebServiceName(p.m.App, p.oldSlot)
	displacedNow, err := e.displacedUnitsMap(ctx, p.m.App)
	if err != nil {
		return p.displacedOldWeb && p.restartedDisplacedInfra
	}
	if !displacedNow[oldWebSvc] {
		return false
	}
	if p.restartedDisplacedInfra {
		return true
	}
	for _, svc := range survivingInfra {
		if !displacedNow[svc] {
			return true
		}
	}
	return false
}

func classifyPriorState(firstDeploy bool, app string, oldSlot state.Slot, meta *state.Meta, prevUnits map[string]string) priorState {
	if firstDeploy || prevUnits[quadlet.WebUnitFile(app, oldSlot)] == "" {
		return priorNone
	}
	if meta.Status == state.StatusStopped {
		return priorStopped
	}
	return priorRunning
}

func (e *Engine) restartModifiedInfraUnits(ctx context.Context, p *deployPlan, modified map[string]string) []error {
	var restartErrs []error
	for _, name := range slices.Sorted(maps.Keys(modified)) {
		u, ok := quadlet.ParseUnitFile(name)
		if !ok {
			continue
		}
		var svc string
		switch u.Role {
		case "egress":
			svc = quadlet.EgressServiceName(p.m.App)
		case "o11y":
			svc = quadlet.O11yServiceName(p.m.App)
		case "addon":
			svc = quadlet.AddonServiceName(p.m.App, u.Name)
		default:
			continue
		}
		if err := e.resetAndStart(ctx, p.sd, "restart", svc); err != nil {
			restartErrs = append(restartErrs, err)
		}
	}
	return restartErrs
}

func unitsToStopOnRestore(p *deployPlan, added []string) []string {
	toStop := slices.Clone(added)
	if p.candidateStarted {
		toStop = append(toStop, quadlet.WebUnitFile(p.m.App, p.targetSlot))
	}
	if p.prior == priorStopped {
		for name := range p.stagedUnits {
			if _, existed := p.prevUnits[name]; !existed {
				continue
			}
			if u, ok := quadlet.ParseUnitFile(name); ok && (u.Role == "web" || u.Role == "egress" || u.Role == "o11y" || u.Role == "addon") {
				toStop = append(toStop, name)
			}
		}
	}
	slices.Sort(toStop)
	return slices.Compact(toStop)
}

func (e *Engine) checkO11yReady() error {
	sockDir := e.O11ySocketDir
	if e.CheckO11ySocket == nil && sockDir == "" {
		return nil
	}
	dir := cmp.Or(sockDir, o11y.DefaultSocketDir)
	sockPath := filepath.Join(dir, o11y.DefaultSocketName)
	if e.CheckO11ySocket != nil {
		return e.CheckO11ySocket(sockPath)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return fmt.Errorf("[telemetry] requires sublet-stats.service (%s unavailable: %w); install/start sublet-stats or disable [telemetry]", sockPath, err)
	}
	defer func() { _ = root.Close() }()
	if _, err := root.Stat(o11y.DefaultSocketName); err != nil {
		return fmt.Errorf("[telemetry] requires sublet-stats.service (%s unavailable: %w); install/start sublet-stats or disable [telemetry]", sockPath, err)
	}
	return nil
}

const rollbackCleanupTimeout = 2 * time.Minute

func detachRollbackCtx(ctx context.Context, extra time.Duration) (context.Context, context.CancelFunc) {
	timeout := max(rollbackCleanupTimeout, extra+time.Minute)
	return context.WithTimeout(context.WithoutCancel(ctx), timeout)
}

func (e *Engine) rollbackStagedUnits(ctx context.Context, p *deployPlan) {
	cleanCtx, cancel := detachRollbackCtx(ctx, 0)
	defer cancel()
	_ = e.restoreUnitSnapshot(cleanCtx, p)
}

func (e *Engine) verifyBlueGreenCandidate(ctx context.Context, p *deployPlan, ev *telemetry.DeployEvent) (string, error) {
	if err := e.applyDeferredChowns(ctx, p); err != nil {
		e.rollbackStagedUnits(ctx, p)
		return "volumes", err
	}
	if !p.req.SkipReleaseHook && hasReleaseHook(p.m) {
		if len(p.m.EffectiveReleaseVolumes()) > 0 {
			warn := "deploy.release ran under strategy=blue-green with mounted volumes; future live deploys will run it alongside the serving slot — ensure migrations are expand-and-contract or use strategy=recreate"
			if p.prior == priorRunning {
				warn = "deploy.release ran under strategy=blue-green with mounted volumes while the previous slot was live; ensure migrations are expand-and-contract or use strategy=recreate"
			}
			p.warnings = append(p.warnings, warn)
			if e.Logger != nil {
				e.Logger.Warn("deploy.release running under blue-green with mounted volumes", "app", p.m.App, "prior_running", p.prior == priorRunning)
			}
		}
		relStart := time.Now()
		if err := e.runReleaseHook(ctx, p.m, p.meta, p.req.Image, p.volDir, p.egressSpec != nil); err != nil {
			ev.ReleaseHookMS = time.Since(relStart).Milliseconds()
			e.rollbackStagedUnits(ctx, p)
			return "release_hook", err
		}
		ev.ReleaseHookMS = time.Since(relStart).Milliseconds()
	}

	targetSvc := quadlet.WebServiceName(p.m.App, p.targetSlot)
	// Always use "restart" so a stale container left running by a prior failed drain
	// is replaced with the candidate image rather than silently certified as healthy.
	p.candidateOOMBaseline = e.captureCgroupOOMBaseline(ctx, p.sd, targetSvc)
	p.candidateStartAt = time.Now()
	p.candidateStarted = true
	if err := e.resetAndStart(ctx, p.sd, "restart", targetSvc); err != nil {
		wrapped := e.wrapCandidateFailure(ctx, p, targetSvc, fmt.Sprintf("start %s", targetSvc), err)
		e.rollbackStagedUnits(ctx, p)
		return "start", wrapped
	}

	hcStart := time.Now()
	attempts, err := e.waitCandidateReady(ctx, p.sd, candidateReadySpec{
		targetSvc:     targetSvc,
		port:          p.targetPort,
		healthPath:    p.m.Web.Healthcheck,
		allowRedirect: p.m.Web.HealthcheckAllowsRedirect(),
		timeout:       p.m.DeployTimeoutDuration(),
		oomBaseline:   p.candidateOOMBaseline,
	})
	ev.HealthcheckMS = time.Since(hcStart).Milliseconds()
	ev.HealthcheckAttempts = attempts
	if err != nil {
		diag := e.captureCandidateFailure(ctx, p, targetSvc, err)
		e.rollbackStagedUnits(ctx, p)
		slotNote := blueGreenRollbackSlotNote(p.rejoinedDisplacedWeb)
		return "healthcheck", diag.errorWithPrefix(fmt.Sprintf("healthcheck failed for %s (%s)", targetSvc, slotNote))
	}
	if stage, err := e.verifyCandidateInfraNetNS(ctx, p); err != nil {
		return stage, err
	}
	return "", nil
}

// verifyCandidateInfraNetNS checks before Traefik cutover that none of the
// candidate's declared infra dependencies (addons, egress, o11y) became
// displaced into an old rootless-netns after startStageInfraUnits ran.
// When a prior slot is serving, moving a shared infra unit mid-deploy would
// split the serving slot; aborting before cutover preserves the live route.
func (e *Engine) verifyCandidateInfraNetNS(ctx context.Context, p *deployPlan) (string, error) {
	candInfra := infraServicesFromUnitFiles(p.m.App, p.candidateUnits)
	if len(candInfra) == 0 {
		return "", nil
	}
	displacedNow, err := e.displacedUnitsMap(ctx, p.m.App)
	if err != nil {
		e.rollbackStagedUnits(ctx, p)
		return "network", fmt.Errorf("check candidate dependencies before cutover: %w", err)
	}
	var displacedCandInfra []string
	for _, svc := range candInfra {
		if displacedNow[svc] {
			displacedCandInfra = append(displacedCandInfra, svc)
		}
	}
	if len(displacedCandInfra) == 0 {
		return "", nil
	}
	if p.prior == priorRunning {
		e.rollbackStagedUnits(ctx, p)
		slotNote := blueGreenRollbackSlotNote(p.rejoinedDisplacedWeb)
		return "network", fmt.Errorf(
			"candidate dependency %s displaced in an old rootless-netns before traffic cutover (%s)",
			strings.Join(displacedCandInfra, ", "),
			slotNote,
		)
	}
	for _, svc := range displacedCandInfra {
		if err := e.resetAndStart(ctx, p.sd, "restart", svc); err != nil {
			e.rollbackStagedUnits(ctx, p)
			return "network", fmt.Errorf("rejoin displaced candidate dependency %s: %w", svc, err)
		}
	}
	return "", nil
}

func (e *Engine) verifyRecreateCandidate(ctx context.Context, tx *state.AppTx, p *deployPlan, ev *telemetry.DeployEvent) (string, error) {
	svc := quadlet.WebServiceName(p.m.App, p.targetSlot)
	if p.prior == priorRunning {
		// Snapshot existing route before enabling retry middleware so auto_rollback
		// can restore the exact pre-deploy route (domains/middlewares) on failure.
		if raw, err := e.Traefik.ReadRaw(p.m.App); err == nil {
			p.prevRoute = raw
		}
		if err := e.Traefik.WriteApp(p.routeCfg); err != nil {
			e.rollbackStagedUnits(ctx, p)
			return "traefik", fmt.Errorf("write traefik route (retry): %w", err)
		}

		// Exclusive recreate window: stop live web, all workers, and both cron .timer and
		// .service units BEFORE running deploy.release so migrations never race old writers.
		drainStart := time.Now()
		toStop := recreatePreHookUnits(p.prevUnits)
		if _, err := e.stopUnitFilesOrdered(ctx, p.sd, toStop, p.m.DrainTimeoutDuration()+15*time.Second); err != nil {
			ev.DrainMS = time.Since(drainStart).Milliseconds()
			return "drain", e.handleRecreateFailure(ctx, tx, p, fmt.Errorf("stop live units before recreate: %w", err))
		}
		ev.DrainMS = time.Since(drainStart).Milliseconds()
	}

	// Apply any deferred existing-volume ownership changes now that live writers are stopped
	// (or for priorStopped apps, after ValidateQuadlets) and before deploy.release runs.
	if err := e.applyDeferredChowns(ctx, p); err != nil {
		return "volumes", e.handleRecreateFailure(ctx, tx, p, err)
	}

	// Run deploy.release inside the exclusive recreate window BEFORE mutating the
	// live web unit file on disk so a failing release hook never touches it.
	if !p.req.SkipReleaseHook && hasReleaseHook(p.m) {
		p.releaseHookRan = true
		relStart := time.Now()
		if err := e.runReleaseHook(ctx, p.m, p.meta, p.req.Image, p.volDir, p.egressSpec != nil); err != nil {
			ev.ReleaseHookMS = time.Since(relStart).Milliseconds()
			return "release_hook", e.handleRecreateFailure(ctx, tx, p, err)
		}
		ev.ReleaseHookMS = time.Since(relStart).Milliseconds()
	}

	if p.prior == priorRunning {
		// Now that old live units are stopped and deploy.release succeeded, stage
		// and reload the new web unit (with [Install] omitted until commit).
		webFile := quadlet.WebUnitFile(p.m.App, p.targetSlot)
		if webContent, ok := p.candidateUnits[webFile]; ok {
			if err := quadlet.WriteTargetUnits(p.sd, p.m.App, map[string]string{webFile: webContent}); err != nil {
				return "quadlet", e.handleRecreateFailure(ctx, tx, p, fmt.Errorf("write recreate web quadlet: %w", err))
			}
			p.stagedUnits[webFile] = webContent
			reloadStart := time.Now()
			if err := e.runCmd(ctx, defaultCmdTimeout, p.sd.SystemctlCmd("daemon-reload")); err != nil {
				ev.DaemonReloadMS += time.Since(reloadStart).Milliseconds()
				return "daemon_reload", e.handleRecreateFailure(ctx, tx, p, fmt.Errorf("systemd daemon-reload (recreate): %w", err))
			}
			ev.DaemonReloadMS += time.Since(reloadStart).Milliseconds()
		}
	}

	p.candidateOOMBaseline = e.captureCgroupOOMBaseline(ctx, p.sd, svc)
	p.candidateStartAt = time.Now()
	if err := e.resetAndStart(ctx, p.sd, "restart", svc); err != nil {
		wrapped := e.wrapCandidateFailure(ctx, p, svc, fmt.Sprintf("start %s", svc), err)
		return "start", e.handleRecreateFailure(ctx, tx, p, wrapped)
	}
	hcStart := time.Now()
	attempts, err := e.waitCandidateReady(ctx, p.sd, candidateReadySpec{
		targetSvc:     svc,
		port:          p.targetPort,
		healthPath:    p.m.Web.Healthcheck,
		allowRedirect: p.m.Web.HealthcheckAllowsRedirect(),
		timeout:       p.m.DeployTimeoutDuration(),
		oomBaseline:   p.candidateOOMBaseline,
	})
	ev.HealthcheckMS = time.Since(hcStart).Milliseconds()
	ev.HealthcheckAttempts = attempts
	if err != nil {
		wrapped := e.wrapCandidateFailure(ctx, p, svc, fmt.Sprintf("healthcheck failed after recreate for %s", svc), err)
		return "healthcheck", e.handleRecreateFailure(ctx, tx, p, wrapped)
	}
	return "", nil
}

func (e *Engine) handleRecreateFailure(ctx context.Context, tx *state.AppTx, p *deployPlan, cause error) error {
	_, prevTimeout, _ := prevHealthcheckConfig(tx, p.m)
	cleanCtx, cancel := detachRollbackCtx(ctx, prevTimeout)
	defer cancel()

	switch {
	case p.prior == priorNone:
		_ = e.Traefik.RemoveApp(p.m.App)
		_ = e.restoreUnitSnapshot(cleanCtx, p)
		return cause

	case p.m.EffectiveAutoRollback():
		return e.autoRollbackRecreate(cleanCtx, tx, p, cause)

	default:
		// auto_rollback = false: restore any deferred volume chowns so meta.VolumeOwners stays
		// consistent for a future `sublet rollback`, and persist StatusFailed BEFORE teardownRuntime
		// so a crash mid-teardown cannot cause boot reconciliation to resurrect the old release.
		e.restoreDeferredChowns(cleanCtx, p)
		applyErr := p.meta.Apply(state.EventRecreateFailNoRollback)
		var saveErr error
		if applyErr == nil {
			saveErr = tx.SaveMeta(p.meta)
			switch {
			case saveErr == nil:
				p.metaEffect = MetaEffectFailedStatusPublished
			case errors.Is(saveErr, atomicfile.ErrDirSync):
				p.metaEffect = MetaEffectFailedStatusPublished
				p.metaDurabilityUncertain = true
			}
		}
		tdErr := e.teardownRuntime(cleanCtx, p.sd, p.m.App, true)
		if extra := errors.Join(applyErr, saveErr, tdErr); extra != nil {
			return fmt.Errorf("%w (auto_rollback=false teardown/state failed: %w)", cause, extra)
		}
		return fmt.Errorf("%w (auto_rollback=false: app marked failed, all units stopped, and route removed; fix and redeploy or run `sublet rollback`)", cause)
	}
}

func (e *Engine) restorePrevRoute(p *deployPlan) error {
	if len(p.prevRoute) == 0 {
		return nil
	}
	if err := e.Traefik.WriteRaw(p.m.App, p.prevRoute); err != nil {
		return fmt.Errorf("restore traefik route: %w", err)
	}
	return nil
}

func (e *Engine) autoRollbackRecreate(ctx context.Context, tx *state.AppTx, p *deployPlan, cause error) error {
	webFile := quadlet.WebUnitFile(p.m.App, p.targetSlot)
	_, _ = e.stopUnitFilesOrdered(ctx, p.sd, []string{webFile}, defaultCmdTimeout)
	e.restoreDeferredChowns(ctx, p)
	if err := e.restoreUnitSnapshot(ctx, p); err != nil {
		if p.prior == priorRunning {
			err = errors.Join(err, e.restorePrevRoute(p))
		}
		return fmt.Errorf("%w (auto-rollback restore units failed: %w)", cause, err)
	}
	if p.prior == priorRunning {
		if err := e.restartPriorRecreateUnits(ctx, tx, p, cause); err != nil {
			return err
		}
	} else {
		_ = e.Traefik.RemoveApp(p.m.App)
	}
	if p.releaseHookRan {
		return fmt.Errorf("%w (auto-rolled back to previous release; note: deploy.release already executed)", cause)
	}
	return fmt.Errorf("%w (auto-rolled back to previous release)", cause)
}

func (e *Engine) restartPriorRecreateUnits(ctx context.Context, tx *state.AppTx, p *deployPlan, cause error) error {
	svc := quadlet.WebServiceName(p.m.App, p.targetSlot)
	oomBaseline := e.captureCgroupOOMBaseline(ctx, p.sd, svc)
	if err := e.resetAndStart(ctx, p.sd, "restart", svc); err != nil {
		return fmt.Errorf("%w (auto-rollback start previous slot failed: %w)", cause, errors.Join(err, e.restorePrevRoute(p)))
	}
	prevHealthPath, prevTimeout, prevAllowRedirect := prevHealthcheckConfig(tx, p.m)
	if _, err := e.waitCandidateReady(ctx, p.sd, candidateReadySpec{
		targetSvc:     svc,
		port:          p.targetPort,
		healthPath:    prevHealthPath,
		allowRedirect: prevAllowRedirect,
		timeout:       prevTimeout,
		oomBaseline:   oomBaseline,
	}); err != nil {
		return fmt.Errorf("%w (auto-rollback previous slot healthcheck failed: %w)", cause, errors.Join(err, e.restorePrevRoute(p)))
	}
	prevWorkers, prevCrons := workerAndCronNamesFromUnits(p.prevUnits)
	if err := e.startWorkersAndCron(ctx, p.sd, p.m.App, prevWorkers, prevCrons, "restart"); err != nil {
		return fmt.Errorf("%w (auto-rollback restore workers/cron failed: %w)", cause, errors.Join(err, e.restorePrevRoute(p)))
	}
	if err := e.restorePrevRoute(p); err != nil {
		return fmt.Errorf("%w (auto-rollback %w)", cause, err)
	}
	return nil
}

func prevHealthcheckConfig(tx *state.AppTx, fallback *manifest.Manifest) (string, time.Duration, bool) {
	if prevRaw, loadErr := tx.LoadManifest(); loadErr == nil {
		if prevM, parseErr := manifest.Parse(prevRaw); parseErr == nil {
			return prevM.Web.Healthcheck, prevM.DeployTimeoutDuration(), prevM.Web.HealthcheckAllowsRedirect()
		}
	}
	return fallback.Web.Healthcheck, fallback.DeployTimeoutDuration(), fallback.Web.HealthcheckAllowsRedirect()
}

func (e *Engine) commitLiveTraffic(ctx context.Context, tx *state.AppTx, p *deployPlan) (string, error) {
	isBlueGreenSwap := p.strat == manifest.StrategyBlueGreen && p.prior != priorNone && p.oldSlot != p.targetSlot
	prevRoute := p.prevRoute
	if isBlueGreenSwap {
		if raw, err := e.Traefik.ReadRaw(p.m.App); err == nil {
			prevRoute = raw
		}
	}

	rollbackBeforeCommit := func(cause error) error {
		cleanCtx := context.WithoutCancel(ctx)
		if p.strat == manifest.StrategyRecreate && p.prior == priorRunning {
			rbErr := e.handleRecreateFailure(cleanCtx, tx, p, cause)
			_ = tx.PruneReleases()
			return rbErr
		}
		if len(prevRoute) > 0 {
			_ = e.Traefik.WriteRaw(p.m.App, prevRoute)
		} else {
			_ = e.Traefik.RemoveApp(p.m.App)
		}
		e.rollbackStagedUnits(cleanCtx, p)
		_ = tx.PruneReleases()
		return cause
	}

	// Stage immutable release snapshot BEFORE writing live Traefik route so meta.toml is the single
	// canonical commit point (crash orphans stay invisible and are cleaned by PruneReleases).
	var stagedID string
	if len(p.req.ManifestRaw) > 0 {
		snap, err := tx.StageRelease(state.ReleaseSnapshot{
			Image:           p.req.Image,
			LocalImage:      p.req.LocalImage,
			ImageUID:        p.req.ImageUID,
			ImageGID:        p.req.ImageGID,
			GitSHA:          p.req.GitSHA,
			DeployedSecrets: maps.Clone(p.meta.ActiveSecrets),
		}, p.req.ManifestRaw)
		if err != nil {
			if p.strat == manifest.StrategyRecreate && p.prior == priorRunning {
				return "state", e.handleRecreateFailure(context.WithoutCancel(ctx), tx, p, err)
			}
			e.rollbackStagedUnits(ctx, p)
			return "state", err
		}
		stagedID = snap.ID
	}

	// Publish the Traefik route and confirm Traefik activated it BEFORE persisting meta.toml
	// or draining the old slot so a rejected/stalled route never causes split-brain or 404s.
	if err := e.publishRoute(ctx, p.routeCfg, isBlueGreenSwap); err != nil {
		return "traefik", rollbackBeforeCommit(err)
	}

	// Single canonical commit point: persist meta.toml alongside the confirmed live Traefik route.
	nextMeta := p.meta.Clone()
	nextMeta.ActiveSlot = p.targetSlot
	nextMeta.ActiveImage = p.req.Image
	nextMeta.VolumeOwners = maps.Clone(p.volumeOwners)
	if stagedID != "" {
		nextMeta.RecordRelease(stagedID, state.DefaultReleaseRetention)
	}
	if err := nextMeta.Apply(state.EventDeployOK); err != nil {
		return "state", rollbackBeforeCommit(err)
	}
	if err := tx.SaveMeta(nextMeta); err != nil {
		if errors.Is(err, atomicfile.ErrDirSync) {
			// Rename published nextMeta on disk, so Traefik route and visible meta.toml match,
			// but durability across power loss is uncertain. Retain both previous and new
			// releases, secrets, and domain reservations, and skip destructive cleanup.
			*p.meta = *nextMeta
			p.metaEffect = MetaEffectNewReleasePublished
			p.metaDurabilityUncertain = true
			p.publishedReleaseID = nextMeta.ActiveReleaseID
			return "state", fmt.Errorf("commit meta.toml durability uncertain: %w", err)
		}
		return "state", rollbackBeforeCommit(err)
	}
	*p.meta = *nextMeta
	p.metaEffect = MetaEffectNewReleasePublished
	p.publishedReleaseID = nextMeta.ActiveReleaseID

	// Immediately after SaveMeta commits (before slow old-slot drain in Phase 4):
	// promote the active web unit to reboot-safe [Install], demote oldWeb on disk,
	// and prune excess release directories. Any error here is a post-commit warning.
	newWebFile := quadlet.WebUnitFile(p.m.App, p.targetSlot)
	if newWebContent, ok := p.fullUnits[newWebFile]; ok {
		if err := quadlet.WriteTargetUnits(p.sd, p.m.App, map[string]string{newWebFile: newWebContent}); err != nil {
			p.addWarning("quadlet", fmt.Errorf("promote active web autostart: %w", err))
		}
	}
	if isBlueGreenSwap {
		oldWebFile := quadlet.WebUnitFile(p.m.App, p.oldSlot)
		if _, err := quadlet.DisableUnitAutostart(p.sd.UnitDir, oldWebFile); err != nil {
			p.addWarning("quadlet", fmt.Errorf("demote old web autostart: %w", err))
		}
	}
	if stagedID != "" {
		_ = tx.PruneReleases()
	}
	return "", nil
}

func (e *Engine) drainOldBlueGreenSlot(ctx context.Context, p *deployPlan, ev *telemetry.DeployEvent, keepFiles map[string]bool) {
	if p.strat != manifest.StrategyBlueGreen || p.prior == priorNone || p.oldSlot == p.targetSlot {
		return
	}
	drainStart := time.Now()
	oldWebFile := quadlet.WebUnitFile(p.m.App, p.oldSlot)
	oldSvc := quadlet.WebServiceName(p.m.App, p.oldSlot)
	failed, stopErr := e.stopUnitFilesOrdered(ctx, p.sd, []string{oldWebFile}, p.m.DrainTimeoutDuration()+15*time.Second)
	ev.DrainMS = time.Since(drainStart).Milliseconds()
	if stopErr != nil {
		p.addWarning("drain", fmt.Errorf("drain/stop old slot %s: %w", oldSvc, stopErr))
		for _, f := range failed {
			keepFiles[f] = true
		}
		keepFiles[oldWebFile] = true
		return
	}
	if err := quadlet.RemoveTargetUnit(p.sd, oldWebFile); err != nil {
		p.addWarning("drain", fmt.Errorf("remove old slot unit: %w", err))
		return
	}
	if err := e.runCmd(ctx, defaultCmdTimeout, p.sd.SystemctlCmd("daemon-reload")); err != nil {
		p.addWarning("drain", fmt.Errorf("post-drain daemon-reload: %w", err))
		return
	}
	_ = e.runCmd(ctx, defaultCmdTimeout, p.sd.SystemctlCmd("reset-failed", oldSvc))
}

func (e *Engine) syncPostCommitUnits(ctx context.Context, p *deployPlan, keepFiles map[string]bool) {
	onDiskBefore, _ := quadlet.ReadAllTargetUnits(p.sd, p.m.App)
	var obsolete []string
	for oldFile := range onDiskBefore {
		if _, stillWanted := p.fullUnits[oldFile]; !stillWanted && !keepFiles[oldFile] {
			obsolete = append(obsolete, oldFile)
		}
	}
	slices.Sort(obsolete)
	if len(obsolete) > 0 {
		if failedObs, stopErr := e.stopUnitFilesOrdered(ctx, p.sd, obsolete, defaultCmdTimeout); stopErr != nil {
			p.addWarning("stop", fmt.Errorf("stop obsolete units: %w", stopErr))
			for _, f := range failedObs {
				keepFiles[f] = true
			}
		}
	}

	syncDesired := maps.Clone(p.fullUnits)
	for f := range keepFiles {
		if content, ok := onDiskBefore[f]; ok {
			syncDesired[f] = content
		}
	}
	removed, syncErr := quadlet.SyncTargetUnits(p.sd, p.m.App, syncDesired, nil)
	if syncErr != nil {
		p.addWarning("quadlet", fmt.Errorf("sync final quadlets: %w", syncErr))
	}
	if err := e.runCmd(ctx, defaultCmdTimeout, p.sd.SystemctlCmd("daemon-reload")); err != nil {
		p.addWarning("daemon_reload", fmt.Errorf("post-cutover daemon-reload: %w", err))
	}
	if slices.Contains(removed, quadlet.NetworkUnitFile(p.m.App)) {
		if err := e.Backend.RemoveNetwork(ctx, p.m.App); err != nil {
			p.addWarning("network", err)
		}
	}
}

func (e *Engine) convergePostCommit(ctx context.Context, p *deployPlan, ev *telemetry.DeployEvent) (string, error) {
	keepFiles := map[string]bool{}

	// 1. Drain old blue-green web slot; if stop fails, preserve its unit file (already
	// stripped of [Install]) so reboot stays safe and secret/visibility tracking remain intact.
	e.drainOldBlueGreenSlot(ctx, p, ev, keepFiles)

	// 2. Stop obsolete units and sync full desired units while keeping any failed-stop files.
	e.syncPostCommitUnits(ctx, p, keepFiles)

	// 3. Converge workers and cron timers best-effort even if old-slot drain warned.
	for _, name := range slices.Sorted(maps.Keys(p.m.Workers)) {
		if err := e.resetAndStart(ctx, p.sd, "restart", quadlet.WorkerServiceName(p.m.App, name)); err != nil {
			p.addWarning("workers", fmt.Errorf("restart worker %q: %w", name, err))
		}
	}
	for _, name := range slices.Sorted(maps.Keys(p.m.Cron)) {
		if err := e.runCmd(ctx, defaultCmdTimeout, p.sd.SystemctlCmd("enable", "--now", quadlet.CronTimerName(p.m.App, name))); err != nil {
			p.addWarning("cron", fmt.Errorf("enable cron timer %q: %w", name, err))
		}
	}

	// 4. Prune only secrets unreferenced by meta.ActiveSecrets AND any surviving on-disk units.
	if e.Secrets != nil {
		refSecs, refErr := quadlet.ReferencedSecrets(p.sd.UnitDir, p.m.App)
		if refErr != nil {
			p.addWarning("secrets", fmt.Errorf("scan referenced secrets: %w", refErr))
		} else if pruned, err := e.Secrets.PruneUnused(ctx, p.meta, refSecs...); err != nil {
			p.addWarning("secrets", fmt.Errorf("prune superseded secrets: %w", err))
		} else {
			ev.SecretsPruned = len(pruned)
		}
	}

	if len(p.warnErrs) > 0 {
		return p.warnStage, errors.Join(p.warnErrs...)
	}
	return "", nil
}

// publishRoute atomically writes cfg to Traefik's apps.d/ and confirms Traefik activated
// the router via the loopback API before returning. When waitDrainSettle is true (blue-green
// slot swap), it also waits CutoverSettleDelay so in-flight requests finish on the old slot.
func (e *Engine) publishRoute(ctx context.Context, cfg traefik.RouteConfig, waitDrainSettle bool) error {
	if err := e.Traefik.WriteApp(cfg); err != nil {
		return fmt.Errorf("write traefik route: %w", err)
	}
	return e.confirmTraefikRoute(ctx, cfg, waitDrainSettle)
}

func (e *Engine) confirmTraefikRoute(ctx context.Context, cfg traefik.RouteConfig, waitDrainSettle bool) error {
	apiURL := strings.TrimSpace(e.TraefikAPIURL)
	if apiURL == "" && e.CutoverDelay >= 0 {
		apiURL = traefik.DefaultAPIURL
	}
	if apiURL != "" && !strings.EqualFold(apiURL, "off") {
		confirmed, fallback, err := e.pollTraefikRouter(ctx, apiURL, cfg)
		if err != nil {
			return err
		}
		if confirmed {
			if !waitDrainSettle {
				return nil
			}
			floor := e.CutoverSettleDelay
			if floor == 0 {
				floor = defaultCutoverSettleFloor
			}
			return sleepContext(ctx, floor)
		}
		if !fallback {
			return fmt.Errorf("traefik loopback API at %s did not confirm router app-%s@file -> %s", apiURL, cfg.App, traefik.ServiceName(cfg.App, cfg.Slot, cfg.Maintenance))
		}
	}

	fallbackDelay := e.CutoverDelay
	if fallbackDelay == 0 {
		fallbackDelay = defaultCutoverFallback
	}
	return sleepContext(ctx, fallbackDelay)
}

type routerProbeState uint8

const (
	routerPending routerProbeState = iota
	routerConfirmed
	routerFallback
)

func parseTraefikLoopbackEndpoint(apiURL, app string) (endpoint string, port int, pinIPv4 bool, err error) {
	u, err := url.Parse(apiURL)
	if err != nil || u.Scheme != "http" || u.Host == "" {
		return "", 0, false, fmt.Errorf("invalid traefik API URL %q", apiURL)
	}
	host := u.Hostname()
	addr, addrErr := netip.ParseAddr(host)
	if host != "localhost" && (addrErr != nil || !addr.IsLoopback()) {
		return "", 0, false, fmt.Errorf("traefik API URL %q must use a loopback host", apiURL)
	}
	port = 80
	if p := u.Port(); p != "" {
		port, err = strconv.Atoi(p)
		if err != nil || port <= 0 || port > 65535 {
			return "", 0, false, fmt.Errorf("invalid traefik API port in %q", apiURL)
		}
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/api/http/routers/app-" + url.PathEscape(app) + "@file"
	u.RawQuery = ""
	u.Fragment = ""
	return u.String(), port, host == "127.0.0.1", nil
}

func (e *Engine) pollTraefikRouter(ctx context.Context, apiURL string, cfg traefik.RouteConfig) (confirmed bool, fallback bool, err error) {
	endpoint, port, pinIPv4, err := parseTraefikLoopbackEndpoint(apiURL, cfg.App)
	if err != nil {
		return false, false, err
	}
	// Only the configured loopback API endpoint can confirm this router, never a redirect target.
	client := probe.NewLoopbackClient(port, e.HTTPClient, pinIPv4)
	wantService := traefik.ServiceName(cfg.App, cfg.Slot, cfg.Maintenance)
	wantRule := traefik.HostRule(cfg.Domains)
	wantRetryMW := cfg.Retry && !cfg.Maintenance

	poll := 25 * time.Millisecond
	if e.PollInterval > 0 && e.PollInterval < poll {
		poll = e.PollInterval
	}
	confirmLimit := cmp.Or(e.CutoverConfirmTimeout, defaultCutoverConfirmLimit)
	deadline := time.Now().Add(confirmLimit)
	ticker := time.NewTicker(poll)
	defer ticker.Stop()

	for {
		st, probeErr := probeTraefikRouterOnce(ctx, client, endpoint, cfg.App, wantService, wantRule, wantRetryMW)
		if probeErr != nil {
			return false, false, probeErr
		}
		if st == routerConfirmed {
			return true, false, nil
		}
		if st == routerFallback {
			return false, true, nil
		}
		if !time.Now().Before(deadline) {
			return false, false, fmt.Errorf("traefik loopback API at %s did not activate router app-%s@file -> %s within %s", apiURL, cfg.App, wantService, confirmLimit)
		}
		select {
		case <-ctx.Done():
			return false, false, ctx.Err()
		case <-ticker.C:
		}
	}
}

func probeTraefikRouterOnce(ctx context.Context, client *http.Client, endpoint, app, wantService, wantRule string, wantRetryMW bool) (routerProbeState, error) {
	type routerResp struct {
		Service     string   `json:"service"`
		Rule        string   `json:"rule"`
		Middlewares []string `json:"middlewares"`
		Status      string   `json:"status"`
		Error       []string `json:"error"`
	}

	reqCtx, cancel := context.WithTimeout(ctx, 1*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, endpoint, nil) // #nosec G704 -- endpoint is validated loopback Traefik API URL
	if err != nil {
		return routerPending, fmt.Errorf("invalid traefik API URL %q: %w", endpoint, err)
	}
	resp, err := client.Do(req) // #nosec G704 -- endpoint is validated loopback Traefik API URL
	if err != nil {
		if ctx.Err() != nil {
			return routerPending, ctx.Err()
		}
		if errors.Is(err, syscall.ECONNREFUSED) {
			// Loopback API disabled / not listening: fall back to fixed CutoverDelay.
			return routerFallback, nil
		}
		return routerPending, fmt.Errorf("query traefik loopback API %s: %w", endpoint, err)
	}
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, 16*1024))
	_ = resp.Body.Close()
	if readErr != nil {
		return routerPending, fmt.Errorf("read traefik router response for app-%s@file: %w", app, readErr)
	}

	if resp.StatusCode == http.StatusNotFound {
		return routerPending, nil
	}
	if resp.StatusCode != http.StatusOK {
		return routerPending, fmt.Errorf("traefik loopback API returned HTTP %d for app-%s@file", resp.StatusCode, app)
	}
	var rr routerResp
	if json.Unmarshal(body, &rr) != nil {
		return routerPending, nil
	}
	if rr.Status == "disabled" || rr.Status == "warning" || len(rr.Error) > 0 {
		detail := cmp.Or(strings.Join(rr.Error, "; "), "status="+rr.Status)
		return routerPending, fmt.Errorf("traefik rejected router app-%s@file (%s)", app, detail)
	}
	if rr.Status != "enabled" || rr.Service != wantService {
		return routerPending, nil
	}
	if rr.Rule != "" && wantRule != "" && rr.Rule != wantRule {
		return routerPending, nil
	}
	retryName := "app-" + app + "-retry"
	hasRetryMW := slices.ContainsFunc(rr.Middlewares, func(mw string) bool {
		return mw == retryName || mw == retryName+"@file"
	})
	if hasRetryMW != wantRetryMW {
		return routerPending, nil
	}
	return routerConfirmed, nil
}

func sleepContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

type imageUIDGID struct {
	uid   int
	gid   int
	known bool
}

func (e *Engine) inspectAddonImageUser(ctx context.Context, addonImg string) imageUIDGID {
	if u, g, err := build.InspectImageUser(ctx, e.Backend, e.Runner, addonImg); err == nil {
		return imageUIDGID{uid: u, gid: g, known: true}
	}
	// If the addon image is not yet in local storage, pull it once and retry inspect.
	if err := build.PullImage(ctx, e.Backend, e.Runner, addonImg); err == nil {
		if u, g, err := build.InspectImageUser(ctx, e.Backend, e.Runner, addonImg); err == nil {
			return imageUIDGID{uid: u, gid: g, known: true}
		}
	}
	return imageUIDGID{}
}

func (e *Engine) resolveVolumeOwner(ctx context.Context, vm manifest.VolumeMount, req Request, addonVolImage map[string]string, inspectedAddons map[string]imageUIDGID) (uid, gid int, known bool) {
	if vm.UID != nil && vm.GID != nil {
		return *vm.UID, *vm.GID, true
	}
	uid, gid = req.ImageUID, req.ImageGID
	known = req.ImageUserKnown || req.ImageUID != 0 || req.ImageGID != 0
	if addonImg, isAddonOnly := addonVolImage[vm.Name]; isAddonOnly {
		cached, ok := inspectedAddons[addonImg]
		if !ok {
			cached = e.inspectAddonImageUser(ctx, addonImg)
			inspectedAddons[addonImg] = cached
		}
		uid, gid, known = cached.uid, cached.gid, cached.known
	}
	if vm.UID != nil {
		uid = *vm.UID
	}
	if vm.GID != nil {
		gid = *vm.GID
	}
	return uid, gid, known
}

func (e *Engine) ensureVolumes(ctx context.Context, tx *state.AppTx, m *manifest.Manifest, meta *state.Meta, req Request, strat manifest.Strategy, prior priorState) (map[string]string, []pendingVolChown, error) {
	addonVolImage := m.AddonOnlyVolumeImages()
	inspectedAddons := make(map[string]imageUIDGID)
	volOwners := maps.Clone(meta.VolumeOwners)
	if volOwners == nil {
		volOwners = map[string]string{}
	}

	type volPlan struct {
		name      string
		hostPath  string
		uid, gid  int
		wantOwner string
		recorded  string
		hasRec    bool
		created   bool
	}
	vols := m.AllUniqueVolumes()
	plans := make([]volPlan, 0, len(vols))

	// Pass 1: validate every volume BEFORE mutating any filesystem ownership so a late
	// validation failure never partially mutates earlier volumes.
	for _, vm := range vols {
		hostPath, created, err := tx.EnsureVolumeDir(vm.Name)
		if err != nil {
			return nil, nil, err
		}
		uid, gid, known := e.resolveVolumeOwner(ctx, vm, req, addonVolImage, inspectedAddons)
		wantOwner := fmt.Sprintf("%d:%d", uid, gid)
		recorded, hasRec := meta.VolumeOwners[vm.Name]

		if !created && hasRec && recorded != wantOwner {
			if vm.UID == nil && vm.GID == nil {
				if known {
					return nil, nil, fmt.Errorf(
						"volume %q was provisioned for container uid:gid %s, but current image uses %s; add `%s:%s:uid=%d,gid=%d` in sublet.toml to re-chown",
						vm.Name, recorded, wantOwner, vm.Name, vm.Target, uid, gid,
					)
				}
				continue
			}
			if prior == priorRunning && strat == manifest.StrategyBlueGreen {
				return nil, nil, fmt.Errorf(
					"volume %q ownership change (%s -> %s) cannot run during blue-green deploy while previous slot is live; use strategy = \"recreate\" or run `sublet stop %s` first",
					vm.Name, recorded, wantOwner, m.App,
				)
			}
		}
		plans = append(plans, volPlan{
			name: vm.Name, hostPath: hostPath, uid: uid, gid: gid,
			wantOwner: wantOwner, recorded: recorded, hasRec: hasRec, created: created,
		})
	}

	// Pass 2: skip unchanged committed volumes, defer existing-volume re-chowns until
	// live writers are stopped (or ValidateQuadlets passes for priorStopped), and immediately
	// chown newly created or previously uncommitted volumes.
	var pendingChowns []pendingVolChown
	for _, vp := range plans {
		if !vp.created && vp.hasRec {
			if vp.recorded == vp.wantOwner {
				continue
			}
			oldUID, oldGID, hasOld := parseUIDGIDPair(vp.recorded)
			pendingChowns = append(pendingChowns, pendingVolChown{
				hostPath: vp.hostPath,
				newUID:   vp.uid,
				newGID:   vp.gid,
				oldUID:   oldUID,
				oldGID:   oldGID,
				hasOld:   hasOld,
			})
			volOwners[vp.name] = vp.wantOwner
			continue
		}
		if err := e.Backend.ChownVolume(ctx, vp.hostPath, vp.uid, vp.gid, meta.UIDOffset); err != nil {
			return nil, nil, err
		}
		volOwners[vp.name] = vp.wantOwner
	}
	return volOwners, pendingChowns, nil
}

func (e *Engine) applyDeferredChowns(ctx context.Context, p *deployPlan) error {
	for _, c := range p.pendingChowns {
		if err := e.Backend.ChownVolume(ctx, c.hostPath, c.newUID, c.newGID, p.meta.UIDOffset); err != nil {
			return err
		}
		p.appliedChowns = append(p.appliedChowns, c)
	}
	return nil
}

func (e *Engine) restoreDeferredChowns(ctx context.Context, p *deployPlan) {
	for _, c := range p.appliedChowns {
		if c.hasOld {
			_ = e.Backend.ChownVolume(ctx, c.hostPath, c.oldUID, c.oldGID, p.meta.UIDOffset)
		}
	}
	p.appliedChowns = nil
}

func parseUIDGIDPair(raw string) (uid, gid int, ok bool) {
	uStr, gStr, found := strings.Cut(raw, ":")
	if !found {
		return 0, 0, false
	}
	u, err := strconv.Atoi(uStr)
	if err != nil {
		return 0, 0, false
	}
	g, err := strconv.Atoi(gStr)
	if err != nil {
		return 0, 0, false
	}
	return u, g, true
}

func (e *Engine) loadEgressSpec(app string) (*egress.AppSidecarSpec, error) {
	if strings.TrimSpace(e.EgressConfigPath) == "" {
		return nil, nil
	}
	cfg, err := egress.LoadConfig(e.EgressConfigPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	return cfg.SpecForApp(app), nil
}

func hasReleaseHook(m *manifest.Manifest) bool {
	return !m.Deploy.Release.IsZero() || (m.Deploy.ReleaseEntrypoint.IsSet() && !m.Deploy.ReleaseEntrypoint.IsCleared())
}

func (e *Engine) runReleaseHook(ctx context.Context, m *manifest.Manifest, meta *state.Meta, image, volDir string, hasEgress bool) error {
	timeout := m.DeployTimeoutDuration()
	hookCtx, cancel := context.WithTimeoutCause(ctx, timeout, fmt.Errorf("deploy.release timed out after %s", timeout))
	defer cancel()

	var nonce [4]byte
	_, _ = rand.Read(nonce[:])
	ctrName := fmt.Sprintf("app_%s_release_%s", m.App, hex.EncodeToString(nonce[:]))

	// Always ensure the one-off release container is removed under context.WithoutCancel
	// on exit, failure, timeout, or caller cancellation.
	defer func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cleanCancel()
		_, _ = e.Runner.Run(cleanCtx, e.Backend.ForceRemoveContainerCmd(ctrName))
	}()

	releaseVols := m.EffectiveReleaseVolumes()
	vols := make([]backend.VolumeBind, 0, len(releaseVols))
	for _, v := range releaseVols {
		vols = append(vols, backend.VolumeBind{
			HostPath:      filepath.Join(volDir, v.Name),
			ContainerPath: v.Target,
		})
	}
	cmd := e.Backend.OneOffRunCmd(backend.OneOffRunSpec{
		App:            m.App,
		ContainerName:  ctrName,
		SystemdUnit:    ctrName,
		EntrypointSet:  m.Deploy.ReleaseEntrypoint.IsSet(),
		Entrypoint:     m.Deploy.ReleaseEntrypoint.Args(),
		MultiContainer: m.IsMultiContainer() || hasEgress,
		UIDOffset:      meta.UIDOffset,
		Image:          image,
		CmdArgs:        m.Deploy.Release.Args(),
		Env:            m.Env,
		Secrets:        meta.ActiveSecrets,
		Volumes:        vols,
		MemLimit:       m.Resources.Memory,
		CPUQuota:       m.Resources.CPU,
	})
	if _, err := e.Runner.Run(hookCtx, cmd); err != nil {
		if hookCtx.Err() != nil {
			return fmt.Errorf("deploy.release failed: %w", context.Cause(hookCtx))
		}
		return fmt.Errorf("deploy.release failed: %w", err)
	}
	return nil
}

// DescribeCmd returns a concise, env-redacted string for test and error diagnostics.
func DescribeCmd(c backend.Cmd) string {
	return c.Name + " " + strings.Join(c.RedactedArgs(), " ")
}
