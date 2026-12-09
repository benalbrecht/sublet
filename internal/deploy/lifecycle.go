package deploy

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/benalbrecht/sublet/internal/atomicfile"
	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/manifest"
	"github.com/benalbrecht/sublet/internal/quadlet"
	"github.com/benalbrecht/sublet/internal/secrets"
	"github.com/benalbrecht/sublet/internal/state"
	"github.com/benalbrecht/sublet/internal/telemetry"
	"github.com/benalbrecht/sublet/internal/validate"
)

// RollbackOptions configures Engine.Rollback behavior.
type RollbackOptions struct {
	RunReleaseHook bool // default false: skip deploy.release during rollback unless explicitly requested
}

// RedeployOptions configures Engine.Redeploy behavior.
type RedeployOptions struct {
	RunReleaseHook bool // default false: skip deploy.release during redeploy unless explicitly requested
}

func rejectUndeployedOrPurging(app, op string, meta *state.Meta) error {
	if meta.Status == state.StatusPurging {
		return fmt.Errorf("%s %q: %w", op, app, state.ErrAppPurging)
	}
	if meta.Status == state.StatusUndeployed {
		return fmt.Errorf("%s %q: app is undeployed; run 'sublet deploy' instead", op, app)
	}
	return nil
}

func earlyStatusFailureResult(app string, err error) *Result {
	res := earlyFailureResult(app, "")
	if errors.Is(err, state.ErrAppPurging) {
		res.MetaEffect = MetaEffectPurgingRejected
	}
	return res
}

func lockedRejectionResult(app string, strat manifest.Strategy, err error) *Result {
	res := earlyFailureResult(app, strat)
	if errors.Is(err, state.ErrAppPurging) {
		res.MetaEffect = MetaEffectPurgingRejected
	} else {
		res.MetaEffect = MetaEffectRejected
	}
	return res
}

// Redeploy re-deploys an app's currently active committed release through the full
// deploy pipeline (existing image + manifest snapshot) without requiring a local source
// checkout or build. Domain leases are claimed before acquiring app.lock and
// committed/notified after app.lock releases.
func (e *Engine) Redeploy(ctx context.Context, app string, opts RedeployOptions) (*Result, error) {
	if err := validate.AppName(app); err != nil {
		return earlyFailureResult(app, ""), err
	}
	if err := e.Backend.Preflight(ctx); err != nil {
		return earlyFailureResult(app, ""), err
	}
	unlockStore, storeWaitMS, err := e.acquireRuntimeStoreShared(ctx)
	if err != nil {
		return earlyFailureResult(app, ""), err
	}
	defer unlockStore()
	if err := e.ensureBootReconciled(ctx, app); err != nil {
		return earlyFailureResult(app, ""), err
	}

	preMeta, err := e.Store.LoadMeta(app)
	if err != nil {
		return earlyFailureResult(app, ""), err
	}
	if err := rejectUndeployedOrPurging(app, "redeploy", preMeta); err != nil {
		return earlyStatusFailureResult(app, err), err
	}
	if preMeta.ActiveReleaseID == "" {
		return earlyFailureResult(app, ""), fmt.Errorf("redeploy %q: app has no active release", app)
	}
	preActiveID := preMeta.ActiveReleaseID
	_, preRaw, err := e.Store.LoadRelease(app, preActiveID)
	if err != nil {
		return earlyFailureResult(app, ""), err
	}
	preManifest, err := manifest.Parse(preRaw)
	if err != nil {
		return earlyFailureResult(app, ""), err
	}

	claimID, err := e.Store.ClaimDomains(app, preManifest.AllDomains())
	if err != nil {
		disp, domUncertain := classifyClaimError(claimID, err)
		return &Result{
			App:                       app,
			Strategy:                  preManifest.EffectiveStrategy(),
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
	if err := e.Store.EnsurePorts(app, preManifest.ContainerPorts()); err != nil {
		return earlyFailureResult(app, preManifest.EffectiveStrategy()), err
	}
	lockStart := time.Now()
	lockErr := e.Store.WithExistingApp(app, func(tx *state.AppTx) error {
		lockWaitMS := time.Since(lockStart).Milliseconds()
		out, depErr = e.redeployLocked(ctx, tx, app, preActiveID, preManifest, opts, storeWaitMS, lockWaitMS)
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
		out = earlyFailureResult(app, preManifest.EffectiveStrategy())
	}
	return e.settleDomainClaim(ctx, app, claimID, preManifest.AllDomains(), out, depErr, lockErr, didCommit, uncertainCommit, &claimSettled)
}

func (e *Engine) redeployLocked(ctx context.Context, tx *state.AppTx, app, preActiveID string, preManifest *manifest.Manifest, opts RedeployOptions, storeWaitMS, lockWaitMS int64) (*Result, error) {
	strat := preManifest.EffectiveStrategy()
	meta := tx.Meta()
	if err := rejectUndeployedOrPurging(app, "redeploy", meta); err != nil {
		return lockedRejectionResult(app, strat, err), err
	}
	activeID := meta.ActiveReleaseID
	if activeID == "" {
		err := fmt.Errorf("redeploy %q: app has no active release", app)
		return lockedRejectionResult(app, strat, err), err
	}
	if activeID != preActiveID {
		err := fmt.Errorf("redeploy %q: active release changed concurrently (%s -> %s); retry redeploy", app, preActiveID, activeID)
		return lockedRejectionResult(app, strat, err), err
	}
	snap, raw, err := tx.LoadRelease(activeID)
	if err != nil {
		return lockedRejectionResult(app, strat, err), err
	}
	m, err := manifest.Parse(raw)
	if err != nil {
		return lockedRejectionResult(app, strat, err), err
	}
	if !slices.Equal(m.AllDomains(), preManifest.AllDomains()) {
		err := fmt.Errorf("redeploy %q: active release domains changed concurrently; retry redeploy", app)
		return lockedRejectionResult(app, strat, err), err
	}
	if !slices.Equal(m.ContainerPorts(), preManifest.ContainerPorts()) {
		err := fmt.Errorf("redeploy %q: active release ports changed concurrently; retry redeploy", app)
		return lockedRejectionResult(app, strat, err), err
	}
	return e.deployLocked(ctx, tx, m, Request{
		ManifestRaw:     raw,
		Manifest:        m,
		DeployedFiles:   maps.Clone(snap.DeployedFiles),
		Image:           snap.Image,
		LocalImage:      snap.LocalImage,
		ImageUID:        snap.ImageUID,
		ImageGID:        snap.ImageGID,
		ImageUserKnown:  true,
		SkipReleaseHook: !opts.RunReleaseHook,
		GitSHA:          snap.GitSHA,
		EventName:       telemetry.EventRedeploy,
		StoreLockWaitMS: storeWaitMS,
		LockWaitMS:      lockWaitMS,
	})
}

// Rollback restores either a specific release ID or the immediately preceding release snapshot.
// Domain leases are claimed before acquiring app.lock and committed/notified after app.lock releases.
func (e *Engine) Rollback(ctx context.Context, app, releaseID string, opts RollbackOptions) (*Result, error) {
	if err := validate.AppName(app); err != nil {
		return earlyFailureResult(app, ""), err
	}
	if releaseID != "" {
		if err := validate.ReleaseID(releaseID); err != nil {
			return earlyFailureResult(app, ""), err
		}
	}
	if err := e.Backend.Preflight(ctx); err != nil {
		return earlyFailureResult(app, ""), err
	}
	unlockStore, storeWaitMS, err := e.acquireRuntimeStoreShared(ctx)
	if err != nil {
		return earlyFailureResult(app, ""), err
	}
	defer unlockStore()
	if err := e.ensureBootReconciled(ctx, app); err != nil {
		return earlyFailureResult(app, ""), err
	}

	preMeta, err := e.Store.LoadMeta(app)
	if err != nil {
		return earlyFailureResult(app, ""), err
	}
	if err := rejectUndeployedOrPurging(app, "rollback", preMeta); err != nil {
		return earlyStatusFailureResult(app, err), err
	}

	// Pre-read the target release outside app.lock so ClaimDomains strictly preserves
	// lock ordering (.alloc.lock before app.lock).
	var (
		preSnap     *state.ReleaseSnapshot
		preRaw      []byte
		preErr      error
		preActiveID string
	)
	if releaseID != "" {
		preSnap, preRaw, preErr = e.Store.LoadRelease(app, releaseID)
	} else {
		preActiveID = preMeta.ActiveReleaseID
		preSnap, preRaw, preErr = e.Store.PreviousRelease(app)
	}
	if preErr != nil {
		return earlyFailureResult(app, ""), preErr
	}
	preManifest, err := manifest.Parse(preRaw)
	if err != nil {
		return earlyFailureResult(app, ""), err
	}

	claimID, err := e.Store.ClaimDomains(app, preManifest.AllDomains())
	if err != nil {
		disp, domUncertain := classifyClaimError(claimID, err)
		return &Result{
			App:                       app,
			Strategy:                  preManifest.EffectiveStrategy(),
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
	if err := e.Store.EnsurePorts(app, preManifest.ContainerPorts()); err != nil {
		return earlyFailureResult(app, preManifest.EffectiveStrategy()), err
	}
	lockStart := time.Now()
	lockErr := e.Store.WithExistingApp(app, func(tx *state.AppTx) error {
		lockWaitMS := time.Since(lockStart).Milliseconds()
		out, depErr = e.rollbackLocked(ctx, tx, app, releaseID, preActiveID, preSnap, preManifest, opts, storeWaitMS, lockWaitMS)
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
		out = earlyFailureResult(app, preManifest.EffectiveStrategy())
	}
	return e.settleDomainClaim(ctx, app, claimID, preManifest.AllDomains(), out, depErr, lockErr, didCommit, uncertainCommit, &claimSettled)
}

func (e *Engine) rollbackLocked(ctx context.Context, tx *state.AppTx, app, releaseID, preActiveID string, preSnap *state.ReleaseSnapshot, preManifest *manifest.Manifest, opts RollbackOptions, storeWaitMS, lockWaitMS int64) (*Result, error) {
	strat := preManifest.EffectiveStrategy()
	if err := rejectUndeployedOrPurging(app, "rollback", tx.Meta()); err != nil {
		return lockedRejectionResult(app, strat, err), err
	}
	var (
		snap *state.ReleaseSnapshot
		raw  []byte
		err  error
	)
	if releaseID != "" {
		snap, raw, err = tx.LoadRelease(releaseID)
	} else {
		if preActiveID != "" && tx.Meta().ActiveReleaseID != preActiveID {
			err := fmt.Errorf("rollback %q: active release changed concurrently (%s -> %s); retry rollback", app, preActiveID, tx.Meta().ActiveReleaseID)
			return lockedRejectionResult(app, strat, err), err
		}
		snap, raw, err = tx.PreviousRelease()
		if err == nil && preSnap != nil && snap.ID != preSnap.ID {
			err := fmt.Errorf("rollback %q: target release changed concurrently (%s -> %s); retry rollback", app, preSnap.ID, snap.ID)
			return lockedRejectionResult(app, strat, err), err
		}
	}
	if err != nil {
		return lockedRejectionResult(app, strat, err), err
	}
	m, err := manifest.Parse(raw)
	if err != nil {
		return lockedRejectionResult(app, strat, err), err
	}
	if !slices.Equal(m.AllDomains(), preManifest.AllDomains()) {
		err := fmt.Errorf("rollback %q: target release domains changed concurrently; retry rollback", app)
		return lockedRejectionResult(app, strat, err), err
	}
	if !slices.Equal(m.ContainerPorts(), preManifest.ContainerPorts()) {
		err := fmt.Errorf("rollback %q: target release ports changed concurrently; retry rollback", app)
		return lockedRejectionResult(app, strat, err), err
	}
	secretWarn := rollbackSecretWarning(tx, snap, m)
	out, depErr := e.deployLocked(ctx, tx, m, Request{
		ManifestRaw:     raw,
		Manifest:        m,
		DeployedFiles:   maps.Clone(snap.DeployedFiles),
		Image:           snap.Image,
		LocalImage:      snap.LocalImage,
		ImageUID:        snap.ImageUID,
		ImageGID:        snap.ImageGID,
		ImageUserKnown:  true,
		SkipReleaseHook: !opts.RunReleaseHook,
		GitSHA:          snap.GitSHA,
		EventName:       telemetry.EventRollback,
		StoreLockWaitMS: storeWaitMS,
		LockWaitMS:      lockWaitMS,
	})
	if secretWarn != "" && out != nil {
		out.Warnings = append(out.Warnings, secretWarn)
	}
	return out, depErr
}

// rollbackSecretWarning returns an explicit advisory warning naming changed/staged secret
// keys whenever meta.ActiveSecrets differs from the currently active release's or target
// release's deployed_secrets. Rollback is code/manifest-only and never rewinds secrets.
// If the active release snapshot cannot be read, it reports that status as unknown rather
// than treating deployed_secrets as empty.
func rollbackSecretWarning(tx *state.AppTx, target *state.ReleaseSnapshot, targetManifest *manifest.Manifest) string {
	meta := tx.Meta()
	var activeDeployed map[string]string
	var activeRefSecrets map[string]string
	activeKnown := true
	if meta.ActiveReleaseID != "" {
		activeSnap, activeRaw, err := tx.LoadRelease(meta.ActiveReleaseID)
		if err != nil {
			activeKnown = false
		} else {
			activeDeployed = activeSnap.DeployedSecrets
			if am, pErr := manifest.Parse(activeRaw); pErr == nil {
				activeRefSecrets = secrets.FilterMap(meta.ActiveSecrets, am.ReferencedSecrets())
			} else {
				activeRefSecrets = meta.ActiveSecrets
			}
		}
	}
	targetRefSecrets := meta.ActiveSecrets
	if targetManifest != nil {
		targetRefSecrets = secrets.FilterMap(meta.ActiveSecrets, targetManifest.ReferencedSecrets())
	}
	diffVsTarget := secrets.DiffKeys(targetRefSecrets, target.DeployedSecrets)
	if !activeKnown {
		if len(diffVsTarget) > 0 {
			return fmt.Sprintf("rollback is code/manifest-only and applied current active_secrets (not rewound); active release %s could not be read (staged secret status unknown); keys differing from target release %s: %s",
				meta.ActiveReleaseID, target.ID, strings.Join(diffVsTarget, ", "))
		}
		return fmt.Sprintf("rollback is code/manifest-only and applied current active_secrets (not rewound); active release %s could not be read (staged secret status unknown)",
			meta.ActiveReleaseID)
	}
	stagedVsActive := secrets.DiffKeys(activeRefSecrets, activeDeployed)
	switch {
	case len(stagedVsActive) == 0 && len(diffVsTarget) == 0:
		return ""
	case slices.Equal(stagedVsActive, diffVsTarget):
		return fmt.Sprintf("rollback is code/manifest-only and applied current active_secrets (not rewound); secret keys differing from active and target release %s: %s",
			target.ID, strings.Join(stagedVsActive, ", "))
	case len(stagedVsActive) > 0 && len(diffVsTarget) > 0:
		return fmt.Sprintf("rollback is code/manifest-only and applied current active_secrets (not rewound); staged keys vs active release: %s; keys differing from target release %s: %s",
			strings.Join(stagedVsActive, ", "), target.ID, strings.Join(diffVsTarget, ", "))
	case len(stagedVsActive) > 0:
		return fmt.Sprintf("rollback is code/manifest-only and applied current active_secrets (not rewound); staged keys applied: %s",
			strings.Join(stagedVsActive, ", "))
	default:
		return fmt.Sprintf("rollback is code/manifest-only and applied current active_secrets (not rewound); keys differing from target release %s: %s",
			target.ID, strings.Join(diffVsTarget, ", "))
	}
}

// SetMaintenance toggles 503 maintenance mode in Traefik without stopping running containers.
func (e *Engine) SetMaintenance(ctx context.Context, app string, on bool) error {
	return e.Store.WithExistingApp(app, func(tx *state.AppTx) error {
		return e.setMaintenanceLocked(ctx, tx, app, on)
	})
}

func (e *Engine) setMaintenanceLocked(ctx context.Context, tx *state.AppTx, app string, on bool) error {
	meta := tx.Meta()
	ev := state.EventMaintenanceOff
	if on {
		ev = state.EventMaintenanceOn
	}
	if err := meta.CanTransition(ev); err != nil {
		return err
	}
	raw, err := tx.LoadManifest()
	if err != nil {
		return fmt.Errorf("load manifest for %q: %w", app, err)
	}
	m, err := manifest.Parse(raw)
	if err != nil {
		return err
	}

	route, err := desiredRoute(m, meta, meta.ActiveSlot, on)
	if err != nil {
		return err
	}

	prevRoute, prevErr := e.Traefik.ReadRaw(m.App)
	restorePrevRoute := func() {
		if prevErr == nil && len(prevRoute) > 0 {
			_ = e.Traefik.WriteRaw(m.App, prevRoute)
		}
	}
	if err := e.publishRoute(ctx, route, false); err != nil {
		restorePrevRoute()
		return fmt.Errorf("update traefik route for maintenance=%v: %w", on, err)
	}
	if err := meta.Apply(ev); err != nil {
		restorePrevRoute()
		return err
	}
	if err := tx.SaveMeta(meta); err != nil {
		if errors.Is(err, atomicfile.ErrDirSync) {
			// The rename is already the visible meta.toml. Restoring the previous
			// route would disagree with it for the rest of this boot.
			return committedMetaWarning("maintenance", m.App, meta, err)
		}
		restorePrevRoute()
		return err
	}
	return nil
}

// Stop stops an app's running containers/timers, removes its Traefik route, and strips
// `[Install] WantedBy=default.target` from its Quadlet `.container` units so a host reboot
// or `user@<uid>.service` restart cannot resurrect the stopped app, without deleting
// Quadlet units, volumes, or secrets.
func (e *Engine) Stop(ctx context.Context, app string) error {
	return e.Store.WithExistingApp(app, func(tx *state.AppTx) error {
		meta := tx.Meta()
		if err := meta.Apply(state.EventStop); err != nil {
			return err
		}
		// Persist EventStop before teardown so a crash mid-teardown converges to stopped.
		// A pre-rename SaveMeta failure leaves the previous status. ErrDirSync means the
		// rename is already visible, so skip destructive teardown and report a post-commit warning.
		if err := tx.SaveMeta(meta); err != nil {
			if errors.Is(err, atomicfile.ErrDirSync) {
				return committedMetaWarning("stop", app, meta, err)
			}
			return err
		}
		if err := e.teardownRuntime(ctx, e.Backend.Systemd(), app, false); err != nil {
			return &PostCommitWarningError{
				Op:     "stop",
				Result: &Result{App: app, ActiveSlot: meta.ActiveSlot, ActivePorts: meta.ActivePorts()},
				Stage:  "teardown",
				Err:    err,
			}
		}
		return nil
	})
}

// Start starts a previously stopped app's addons, active web slot, workers, and cron timers,
// waits for the web healthcheck, and restores its Traefik route.
func (e *Engine) Start(ctx context.Context, app string) error {
	unlockStore, _, err := e.acquireRuntimeStoreShared(ctx)
	if err != nil {
		return err
	}
	defer unlockStore()
	if err := e.ensureBootReconciled(ctx, app); err != nil {
		return err
	}
	return e.Store.WithExistingApp(app, func(tx *state.AppTx) error {
		return e.startLocked(ctx, tx, app)
	})
}

func (e *Engine) startLocked(ctx context.Context, tx *state.AppTx, app string) error {
	meta := tx.Meta()
	if err := meta.CanTransition(state.EventStart); err != nil {
		return err
	}
	raw, err := tx.LoadManifest()
	if err != nil {
		return fmt.Errorf("load manifest for %q: %w", app, err)
	}
	m, err := manifest.Parse(raw)
	if err != nil {
		return err
	}

	sd := e.Backend.Systemd()
	if rawUnit, uErr := quadlet.ReadTargetUnit(sd, quadlet.WebUnitFile(m.App, meta.ActiveSlot)); uErr != nil || len(rawUnit) == 0 {
		return fmt.Errorf("app %q has no active web unit (%s) on disk; redeploy a fix or run `sublet rollback -a %s`", app, quadlet.WebUnitFile(m.App, meta.ActiveSlot), app)
	}
	netUnit, netErr := quadlet.ReadTargetUnit(sd, quadlet.NetworkUnitFile(m.App))
	displaced, err := e.ensureAppNetwork(ctx, sd, m.App, netErr == nil && len(netUnit) > 0)
	if err != nil {
		return err
	}
	addonStartAt := time.Now()
	hasInfraPeers, err := e.startAppInfraUnits(ctx, sd, m, displaced)
	if err != nil {
		return err
	}
	if err := e.waitForAddonHealthchecks(ctx, sd, m, addonStartAt); err != nil {
		return err
	}

	webSvc := quadlet.WebServiceName(m.App, meta.ActiveSlot)
	webAction := displacedStartAction(displaced, webSvc)
	if (meta.Status == state.StatusRunning || meta.Status == state.StatusMaintenance) && !hasInfraPeers {
		// Web is already serving and has no addon, egress, or o11y peer to
		// rejoin; displacement alone is no reason to interrupt live traffic
		// during an idempotent `sublet start`.
		webAction = "start"
	}
	oomBaseline := e.captureCgroupOOMBaseline(ctx, sd, webSvc)
	if err := e.resetAndStart(ctx, sd, webAction, webSvc); err != nil {
		return fmt.Errorf("start %s: %w", webSvc, err)
	}
	if _, err := e.waitWebReady(ctx, sd, m, meta, meta.ActiveSlot, oomBaseline); err != nil {
		return fmt.Errorf("healthcheck failed starting %s: %w", webSvc, err)
	}

	route, err := desiredRoute(m, meta, meta.ActiveSlot, meta.Maintenance)
	if err != nil {
		return err
	}
	if err := e.publishRoute(ctx, route, false); err != nil {
		_ = e.Traefik.RemoveApp(m.App)
		return fmt.Errorf("restore traefik route: %w", err)
	}

	// Restore `[Install] WantedBy=default.target` once the app is healthy and routed
	// so a subsequent host reboot or `user@<uid>.service` restart brings it back up.
	if _, err := quadlet.EnableAppAutostart(sd.UnitDir, m.App, meta.ActiveSlot); err != nil {
		return fmt.Errorf("enable app autostart: %w", err)
	}
	if err := e.daemonReload(ctx, sd); err != nil {
		return fmt.Errorf("systemd daemon-reload: %w", err)
	}

	if err := meta.Apply(state.EventStart); err != nil {
		return err
	}
	if err := tx.SaveMeta(meta); err != nil {
		if errors.Is(err, atomicfile.ErrDirSync) {
			return committedMetaWarning("start", app, meta, err)
		}
		return err
	}

	if err := e.startWorkersAndCron(ctx, sd, m.App, slices.Sorted(maps.Keys(m.Workers)), slices.Sorted(maps.Keys(m.Cron)), "restart"); err != nil {
		return &PostCommitWarningError{
			Op:     "start",
			Result: &Result{App: app, ActiveSlot: meta.ActiveSlot, ActivePorts: meta.ActivePorts()},
			Stage:  "workers",
			Err:    err,
		}
	}
	return nil
}

func displacedStartAction(displaced map[string]bool, svc string) string {
	if displaced[svc] {
		return "restart"
	}
	return "start"
}

func (e *Engine) startAppInfraUnits(ctx context.Context, sd backend.SystemdTarget, m *manifest.Manifest, displaced map[string]bool) (bool, error) {
	egUnit, egErr := quadlet.ReadTargetUnit(sd, quadlet.EgressUnitFile(m.App))
	hasEgress := egErr == nil && len(egUnit) > 0
	o11yUnit, o11yErr := quadlet.ReadTargetUnit(sd, quadlet.O11yUnitFile(m.App))
	hasO11y := o11yErr == nil && len(o11yUnit) > 0
	hasInfraPeers := hasEgress || hasO11y || len(m.Addons) > 0

	if hasEgress {
		egSvc := quadlet.EgressServiceName(m.App)
		if err := e.resetAndStart(ctx, sd, displacedStartAction(displaced, egSvc), egSvc); err != nil {
			return hasInfraPeers, fmt.Errorf("start egress sidecar: %w", err)
		}
	}
	if hasO11y {
		o11ySvc := quadlet.O11yServiceName(m.App)
		if err := e.resetAndStart(ctx, sd, displacedStartAction(displaced, o11ySvc), o11ySvc); err != nil {
			return hasInfraPeers, fmt.Errorf("start o11y sidecar: %w", err)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(m.Addons)) {
		addonSvc := quadlet.AddonServiceName(m.App, name)
		if err := e.resetAndStart(ctx, sd, displacedStartAction(displaced, addonSvc), addonSvc); err != nil {
			return hasInfraPeers, fmt.Errorf("start addon %q: %w", name, err)
		}
	}
	return hasInfraPeers, nil
}
