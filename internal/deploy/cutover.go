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
	"github.com/benalbrecht/sublet/internal/state"
	"github.com/benalbrecht/sublet/internal/telemetry"
)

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
			if err := e.daemonReload(ctx, p.sd); err != nil {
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
			return appendRollbackErr(cause, "auto_rollback=false teardown/state failed", extra)
		}
		return appendRollbackNote(cause, "(auto_rollback=false: app marked failed, all units stopped, and route removed; fix and redeploy or run `sublet rollback`)")
	}
}

func appendRollbackNote(cause error, note string) error {
	if strings.Contains(cause.Error(), "\n") {
		return fmt.Errorf("%w\n%s", cause, note)
	}
	return fmt.Errorf("%w %s", cause, note)
}

func appendRollbackErr(cause error, label string, rbErr error) error {
	if strings.Contains(cause.Error(), "\n") {
		return fmt.Errorf("%w\n(%s: %w)", cause, label, rbErr)
	}
	return fmt.Errorf("%w (%s: %w)", cause, label, rbErr)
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
		return appendRollbackErr(cause, "auto-rollback restore units failed", err)
	}
	if p.prior == priorRunning {
		if err := e.restartPriorRecreateUnits(ctx, tx, p, cause); err != nil {
			return err
		}
	} else {
		_ = e.Traefik.RemoveApp(p.m.App)
	}
	if p.releaseHookRan {
		return appendRollbackNote(cause, "(auto-rolled back to previous release; note: deploy.release already executed)")
	}
	return appendRollbackNote(cause, "(auto-rolled back to previous release)")
}

func (e *Engine) restartPriorRecreateUnits(ctx context.Context, tx *state.AppTx, p *deployPlan, cause error) error {
	svc := quadlet.WebServiceName(p.m.App, p.targetSlot)
	oomBaseline := e.captureCgroupOOMBaseline(ctx, p.sd, svc)
	if err := e.resetAndStart(ctx, p.sd, "restart", svc); err != nil {
		return appendRollbackErr(cause, "auto-rollback start previous slot failed", errors.Join(err, e.restorePrevRoute(p)))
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
		return appendRollbackErr(cause, "auto-rollback previous slot healthcheck failed", errors.Join(err, e.restorePrevRoute(p)))
	}
	prevWorkers, prevCrons := workerAndCronNamesFromUnits(p.prevUnits)
	if err := e.startWorkersAndCron(ctx, p.sd, p.m.App, prevWorkers, prevCrons, "restart"); err != nil {
		return appendRollbackErr(cause, "auto-rollback restore workers/cron failed", errors.Join(err, e.restorePrevRoute(p)))
	}
	if err := e.restorePrevRoute(p); err != nil {
		return appendRollbackErr(cause, "auto-rollback", err)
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
			DeployedFiles:   maps.Clone(p.deployedFiles),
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
	if err := e.daemonReload(ctx, p.sd); err != nil {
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
	if err := e.daemonReload(ctx, p.sd); err != nil {
		p.addWarning("daemon_reload", fmt.Errorf("post-cutover daemon-reload: %w", err))
	}
	if slices.Contains(removed, quadlet.NetworkUnitFile(p.m.App)) {
		if err := e.Backend.RemoveNetwork(ctx, p.m.App); err != nil {
			p.addWarning("network", err)
		}
	}
}

func (e *Engine) convergePostCommitWorkers(ctx context.Context, p *deployPlan) {
	if len(p.m.Workers) == 0 {
		return
	}
	workerNames := slices.Sorted(maps.Keys(p.m.Workers))
	workerUnits := make(map[string]string, len(workerNames))
	for _, name := range workerNames {
		file := quadlet.WorkerUnitFile(p.m.App, name)
		if content, ok := p.fullUnits[file]; ok {
			workerUnits[file] = content
		}
	}
	if len(workerUnits) > 0 {
		if err := quadlet.WriteTargetUnits(p.sd, p.m.App, workerUnits); err != nil {
			p.addWarning("workers", fmt.Errorf("write worker quadlets: %w", err))
			return
		}
		if err := e.daemonReload(ctx, p.sd); err != nil {
			p.addWarning("workers", fmt.Errorf("worker daemon-reload: %w", err))
			return
		}
	}
	for _, name := range workerNames {
		if err := e.resetAndStart(ctx, p.sd, "restart", quadlet.WorkerServiceName(p.m.App, name)); err != nil {
			p.addWarning("workers", fmt.Errorf("restart worker %q: %w", name, err))
		}
	}
}

func committedBridgeServices(p *deployPlan) []string {
	svcs := []string{quadlet.WebServiceName(p.m.App, p.targetSlot)}
	for _, name := range slices.Sorted(maps.Keys(p.m.Workers)) {
		svcs = append(svcs, quadlet.WorkerServiceName(p.m.App, name))
	}
	for _, name := range slices.Sorted(maps.Keys(p.m.Addons)) {
		svcs = append(svcs, quadlet.AddonServiceName(p.m.App, name))
	}
	if p.egressSpec != nil {
		svcs = append(svcs, quadlet.EgressServiceName(p.m.App))
	}
	if p.m.HasTelemetry() {
		svcs = append(svcs, quadlet.O11yServiceName(p.m.App))
	}
	return svcs
}

func (e *Engine) filterRunningServices(ctx context.Context, sd backend.SystemdTarget, svcs []string) []string {
	if len(svcs) == 0 {
		return nil
	}
	qCtx, cancel := context.WithTimeout(ctx, liveStatusQueryTimeout)
	defer cancel()
	args := make([]string, 0, len(svcs)+2)
	args = append(args, "show", "--property=Id,ActiveState,SubState")
	args = append(args, svcs...)
	res, err := e.Runner.Run(qCtx, sd.SystemctlCmd(args...))
	if err != nil || strings.TrimSpace(res.Stdout) == "" {
		return nil
	}
	parsed := parseSystemctlShow(res.Stdout)
	var running []string
	for _, svc := range svcs {
		if raw, ok := parsed[svc]; ok && raw.active == "active" && raw.sub == "running" {
			running = append(running, svc)
		}
	}
	return running
}

// warnPostCommitNetNSSplit emits a post-commit warning if the committed
// long-running bridge units appear split between displaced and running live
// rootless-netns instances. It never restarts units automatically (so it
// cannot disrupt the only routed web slot or unmount a shared netns).
func (e *Engine) warnPostCommitNetNSSplit(ctx context.Context, p *deployPlan) {
	if p.fullUnits[quadlet.NetworkUnitFile(p.m.App)] == "" {
		return
	}
	committed := committedBridgeServices(p)
	if len(committed) < 2 {
		return
	}
	displaced, err := e.displacedUnitsMap(ctx, p.m.App)
	if err != nil || len(displaced) == 0 {
		return
	}
	var displacedUnits, candidateLive []string
	for _, svc := range committed {
		if displaced[svc] {
			displacedUnits = append(displacedUnits, svc)
		} else {
			candidateLive = append(candidateLive, svc)
		}
	}
	if len(displacedUnits) == 0 || len(candidateLive) == 0 {
		return
	}
	liveUnits := e.filterRunningServices(ctx, p.sd, candidateLive)
	if len(liveUnits) == 0 {
		return
	}
	p.addWarning("network", fmt.Errorf(
		"possible post-commit rootless-netns split for %s (displaced: %s; live: %s)",
		p.m.App, strings.Join(displacedUnits, ", "), strings.Join(liveUnits, ", "),
	))
}

func (e *Engine) convergePostCommit(ctx context.Context, tx *state.AppTx, p *deployPlan, ev *telemetry.DeployEvent) (string, error) {
	keepFiles := map[string]bool{}

	// 1. Write and restart committed workers before draining the old blue-green web
	// slot so worker stop/start happens while the live rootless-netns ref-count is
	// still elevated (avoiding a 2 -> 1 -> 0 unmount under prior REL-007 drift).
	// Obsolete-unit stops, cron activation, and secret pruning stay after drain.
	e.convergePostCommitWorkers(ctx, p)

	// 2. Drain old blue-green web slot; if stop fails, preserve its unit file (already
	// stripped of [Install]) so reboot stays safe and secret/visibility tracking remain intact.
	e.drainOldBlueGreenSlot(ctx, p, ev, keepFiles)

	// 3. Stop obsolete units and sync full desired units while keeping any failed-stop files.
	e.syncPostCommitUnits(ctx, p, keepFiles)

	// 4. Enable and start cron timers best-effort even if earlier steps warned.
	for _, name := range slices.Sorted(maps.Keys(p.m.Cron)) {
		if err := e.runCmd(ctx, defaultCmdTimeout, p.sd.SystemctlCmd("enable", "--now", quadlet.CronTimerName(p.m.App, name))); err != nil {
			p.addWarning("cron", fmt.Errorf("enable cron timer %q: %w", name, err))
		}
	}

	// 5. Warning-only check for a mixed displaced/live netns split among committed units.
	e.warnPostCommitNetNSSplit(ctx, p)

	// 6. Prune only secrets unreferenced by meta.ActiveSecrets AND any surviving on-disk units.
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

	// 7. Fail-closed GC of unused content-addressed config files under apps/<app>/configs/.
	e.pruneUnusedConfigsPostCommit(tx, p)

	if len(p.warnErrs) > 0 {
		return p.warnStage, errors.Join(p.warnErrs...)
	}
	return "", nil
}

func (e *Engine) pruneUnusedConfigsPostCommit(tx *state.AppTx, p *deployPlan) {
	if !tx.HasConfigsDir() {
		return
	}
	rels, err := tx.ListReleases()
	if err != nil {
		p.addWarning("files", fmt.Errorf("list releases for config gc (fail-closed): %w", err))
		return
	}
	refConfigs, err := quadlet.ReferencedConfigs(p.sd.UnitDir, p.m.App, p.configDir)
	if err != nil {
		p.addWarning("files", fmt.Errorf("scan referenced configs for gc (fail-closed): %w", err))
		return
	}
	keep := make(map[string]struct{})
	for _, hash := range p.deployedFiles {
		if hash != "" {
			keep[hash] = struct{}{}
		}
	}
	for i, r := range rels {
		if r.ID == p.meta.ActiveReleaseID || i < state.DefaultReleaseRetention {
			for _, hash := range r.DeployedFiles {
				if hash != "" {
					keep[hash] = struct{}{}
				}
			}
		}
	}
	for _, hash := range refConfigs {
		keep[hash] = struct{}{}
	}
	if _, err := tx.PruneUnusedConfigs(keep); err != nil {
		p.addWarning("files", fmt.Errorf("prune unused config files: %w", err))
	}
}
