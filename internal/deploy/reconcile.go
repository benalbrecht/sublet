package deploy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/egress"
	"github.com/benalbrecht/sublet/internal/manifest"
	"github.com/benalbrecht/sublet/internal/quadlet"
	"github.com/benalbrecht/sublet/internal/state"
	"github.com/benalbrecht/sublet/internal/traefik"
	"github.com/benalbrecht/sublet/internal/validate"
)

type committedRenderPlan struct {
	meta       *state.Meta
	snap       *state.ReleaseSnapshot
	manifest   *manifest.Manifest
	egressSpec *egress.AppSidecarSpec
	fullUnits  map[string]string
	routeCfg   traefik.RouteConfig
	sd         backend.SystemdTarget
}

// ensureBootReconciled establishes sublet-reconcile@<app>.service outside app.lock so
// starting candidate or active workload units (which declare Requires=sublet-reconcile@<app>.service)
// never deadlocks on app.lock during a first deploy, rollback, or start.
func (e *Engine) ensureBootReconciled(ctx context.Context, app string) error {
	if e.Backend == nil || e.Runner == nil {
		return nil
	}
	sd := e.Backend.Systemd()
	if err := e.runCmd(ctx, defaultCmdTimeout, sd.SystemctlCmd("start", quadlet.ReconcileServiceName(app))); err != nil {
		if backend.IsUnitNotFoundError(err) {
			return nil
		}
		return fmt.Errorf("reconcile gate %s: %w", quadlet.ReconcileServiceName(app), err)
	}
	return nil
}

// ReconcilePrestart repairs an app's on-disk Quadlet units and Traefik route to match its
// committed release strictly before any workload unit of app starts (invoked by
// sublet-reconcile@<app>.service). It always runs daemon-reload before opening the gate
// so systemd is guaranteed to have loaded the on-disk definitions, never runs deploy.release
// hooks, and fails closed (canceling queued jobs for app) if committed state cannot be loaded.
func (e *Engine) ReconcilePrestart(ctx context.Context, app string) error {
	if err := validate.AppName(app); err != nil {
		return err
	}
	sd := e.Backend.Systemd()

	err := e.Store.WithAppLock(app, func(tx *state.AppTx, metaErr error) error {
		if metaErr != nil {
			if errors.Is(metaErr, os.ErrNotExist) {
				return e.cleanupAbsentAppPrestart(ctx, sd, app)
			}
			return metaErr
		}
		if tx.Meta().Status == state.StatusPurging {
			return e.quiescePrestartUnits(ctx, sd, app, false, "")
		}
		return e.reconcilePrestartLocked(ctx, sd, tx)
	})
	if err == nil {
		return nil
	}
	e.cancelQueuedAppStarts(ctx, sd, app)
	return err
}

func (e *Engine) cleanupAbsentAppPrestart(ctx context.Context, sd backend.SystemdTarget, app string) error {
	if e.Traefik != nil {
		if err := e.Traefik.RemoveApp(app); err != nil {
			return fmt.Errorf("remove orphaned route for %q: %w", app, err)
		}
	}
	names, err := quadlet.ListTargetUnits(sd, app)
	if err != nil {
		return fmt.Errorf("list orphaned units for %q: %w", app, err)
	}
	if len(names) == 0 {
		return nil
	}
	e.disableTimerUnitFiles(ctx, sd, names)
	if _, err := quadlet.SyncTargetUnits(sd, app, map[string]string{}, nil); err != nil {
		return fmt.Errorf("remove orphaned units for %q: %w", app, err)
	}
	if err := e.runCmd(ctx, defaultCmdTimeout, sd.SystemctlCmd("daemon-reload")); err != nil {
		return fmt.Errorf("daemon-reload after orphan cleanup for %q: %w", app, err)
	}
	e.stopUnitFilesNoBlock(ctx, sd, names)
	return nil
}

func (e *Engine) quiescePrestartUnits(ctx context.Context, sd backend.SystemdTarget, app string, deleteUnits bool, pruneWebUnit string) error {
	if e.Traefik != nil {
		if err := e.Traefik.RemoveApp(app); err != nil {
			return fmt.Errorf("remove route for %q: %w", app, err)
		}
	}
	names, err := quadlet.ListTargetUnits(sd, app)
	if err != nil {
		return err
	}
	changed := false
	e.disableTimerUnitFiles(ctx, sd, names)
	if deleteUnits {
		removed, sErr := quadlet.SyncTargetUnits(sd, app, map[string]string{}, nil)
		if sErr != nil {
			return fmt.Errorf("remove units for %q: %w", app, sErr)
		}
		changed = len(removed) > 0
	} else {
		if pruneWebUnit != "" && slices.Contains(names, pruneWebUnit) {
			if rErr := quadlet.RemoveTargetUnit(sd, pruneWebUnit); rErr != nil {
				return fmt.Errorf("remove uncommitted web slot %q for %q: %w", pruneWebUnit, app, rErr)
			}
			changed = true
		}
		disabled, dErr := quadlet.DisableAppAutostart(sd.UnitDir, app)
		if dErr != nil {
			return fmt.Errorf("disable autostart for %q: %w", app, dErr)
		}
		changed = changed || disabled
	}
	if changed {
		if err := e.runCmd(ctx, defaultCmdTimeout, sd.SystemctlCmd("daemon-reload")); err != nil {
			return fmt.Errorf("daemon-reload for %q: %w", app, err)
		}
	}
	e.stopUnitFilesNoBlock(ctx, sd, names)
	return nil
}

func inactiveWebSlotUnit(meta *state.Meta) string {
	if meta.ActiveSlot != state.SlotBlue && meta.ActiveSlot != state.SlotGreen {
		return ""
	}
	return quadlet.WebUnitFile(meta.App, meta.ActiveSlot.Other())
}

func (e *Engine) reconcilePrestartLocked(ctx context.Context, sd backend.SystemdTarget, tx *state.AppTx) error {
	meta := tx.Meta()
	switch meta.Status {
	case state.StatusUndeployed:
		return e.quiescePrestartUnits(ctx, sd, meta.App, true, "")
	case state.StatusStopped, state.StatusFailed:
		return e.quiescePrestartUnits(ctx, sd, meta.App, false, inactiveWebSlotUnit(meta))
	case state.StatusRunning, state.StatusMaintenance:
		plan, err := e.loadCommittedRenderPlan(tx)
		if err != nil {
			return err
		}
		onDiskBefore, err := quadlet.ReadAllTargetUnits(sd, meta.App)
		if err != nil {
			return fmt.Errorf("read existing units for %q: %w", meta.App, err)
		}
		obsolete := obsoleteUnitFiles(onDiskBefore, plan.fullUnits)
		changed := changedOrMissingUnits(onDiskBefore, plan.fullUnits)
		if len(changed) > 0 || len(obsolete) > 0 {
			e.disableTimerUnitFiles(ctx, sd, obsolete)
			if _, err := quadlet.SyncTargetUnits(sd, meta.App, plan.fullUnits, nil); err != nil {
				return fmt.Errorf("sync committed units for %q: %w", meta.App, err)
			}
		}
		// Always confirm systemd has loaded the on-disk definitions before opening the gate;
		// if a prior prestart wrote files and failed during daemon-reload, retry must reload.
		if err := e.runCmd(ctx, defaultCmdTimeout, sd.SystemctlCmd("daemon-reload")); err != nil {
			return fmt.Errorf("daemon-reload for %q: %w", meta.App, err)
		}
		e.stopUnitFilesNoBlock(ctx, sd, obsolete)
		return e.syncRouteFileIfDrifted(meta.App, plan.routeCfg)
	default:
		return fmt.Errorf("app %q has unexpected status %q", meta.App, meta.Status)
	}
}

// ReconcileConverge converges every app's runtime state after boot (invoked by
// sublet-boot-converge.service). It enumerates app names independently via ListAppNames,
// repairs any drifted unit files on disk, runs one shared daemon-reload before runtime
// convergence (plus one batched daemon-reload if obsolete units are removed during cleanup),
// and verifies each running container's sublet.unit_hash label against the desired unit
// so only stale or inactive workloads are restarted while healthy siblings stay untouched.
func (e *Engine) ReconcileConverge(ctx context.Context) error {
	var errs []error
	// Heal any meta.toml <-> uidmap.json drift from a SIGKILL mid-allocation (REL-015).
	// Runs outside any per-app lock to preserve strict .alloc.lock -> app.lock ordering.
	if err := e.Store.SyncEgressUIDMap(); err != nil {
		errs = append(errs, fmt.Errorf("sync egress uidmap: %w", err))
	}

	names, err := e.Store.ListAppNames()
	if err != nil {
		return errors.Join(append(errs, fmt.Errorf("list app names: %w", err))...)
	}
	if len(names) == 0 {
		e.sweepOrphanAppNetworks(ctx)
		return errors.Join(errs...)
	}

	sd := e.Backend.Systemd()
	ready := make([]string, 0, len(names))

	// Pass 1: verify each app's prestart gate and write any drifted/missing unit files.
	for _, app := range names {
		if gateErr := e.ensureBootReconciled(ctx, app); gateErr != nil {
			errs = append(errs, fmt.Errorf("app %q: %w", app, gateErr))
			continue
		}
		if sErr := e.stageConvergeUnits(sd, app); sErr != nil {
			errs = append(errs, fmt.Errorf("app %q: %w", app, sErr))
			continue
		}
		ready = append(ready, app)
	}
	if len(ready) == 0 {
		e.sweepOrphanAppNetworks(ctx)
		return errors.Join(errs...)
	}

	// Single shared daemon-reload before runtime convergence so systemd always loads the
	// latest on-disk Quadlets before any container inspection or restart.
	if err := e.runCmd(ctx, defaultCmdTimeout, sd.SystemctlCmd("daemon-reload")); err != nil {
		return errors.Join(append(errs, fmt.Errorf("daemon-reload: %w", err))...)
	}

	// Pass 2: converge runtime state for each ready app, batching any post-cleanup reload.
	needsCleanupReload := false
	for _, app := range ready {
		cleaned, cErr := e.convergeOneApp(ctx, app)
		if cleaned {
			needsCleanupReload = true
		}
		if cErr != nil {
			errs = append(errs, fmt.Errorf("app %q: %w", app, cErr))
			continue
		}
		// Repair committed domain ownership and confirmed-dead pending claims strictly OUTSIDE
		// convergeOneApp's app.lock (preserving .alloc.lock -> app.lock ordering) and AFTER
		// route reconciliation has completed.
		if _, _, dErr := syncAppDomainsWithBoundedRetry(ctx, e.Store, app, "", 2*time.Second); dErr != nil {
			errs = append(errs, fmt.Errorf("app %q domain sync: %w", app, dErr))
		}
	}
	if needsCleanupReload {
		if err := e.runCmd(ctx, defaultCmdTimeout, sd.SystemctlCmd("daemon-reload")); err != nil {
			errs = append(errs, fmt.Errorf("post-cleanup daemon-reload: %w", err))
		}
	}
	e.sweepOrphanAppNetworks(ctx)
	return errors.Join(errs...)
}

// disableTimerUnitFiles removes timers.target.wants/ symlinks for obsolete `.timer` units
// WITHOUT `--now` so boot prestart never blocks synchronously on systemd's boot job queue.
func (e *Engine) disableTimerUnitFiles(ctx context.Context, sd backend.SystemdTarget, files []string) {
	for _, f := range files {
		if strings.HasSuffix(f, ".timer") {
			_ = e.runCmd(ctx, defaultCmdTimeout, sd.SystemctlCmd("disable", f))
		}
	}
}

// sweepOrphanAppNetworks lists Podman networks once and removes any `app_<app>_net` whose
// app is absent or has no `.network` unit in its committed plan. Each candidate is verified
// under a non-blocking per-app flock (TryWithAppLock) so in-flight deploys are never touched.
func (e *Engine) sweepOrphanAppNetworks(ctx context.Context) {
	if e.Backend == nil || e.Runner == nil {
		return
	}
	cmdCtx, cancel := context.WithTimeout(ctx, defaultCmdTimeout)
	res, err := e.Runner.Run(cmdCtx, e.Backend.ListAppNetworksCmd())
	cancel()
	if err != nil {
		return
	}
	for line := range strings.SplitSeq(res.Stdout, "\n") {
		netName := strings.TrimSpace(line)
		mid, ok := strings.CutPrefix(netName, "app_")
		if !ok {
			continue
		}
		app, ok := strings.CutSuffix(mid, "_net")
		if !ok || validate.AppName(app) != nil {
			continue
		}
		_, _ = e.Store.TryWithAppLock(app, func(tx *state.AppTx, metaErr error) error {
			if e.appNeedsNetworkLocked(tx, metaErr) {
				return nil
			}
			_ = e.Backend.RemoveNetwork(ctx, app)
			return nil
		})
	}
}

func (e *Engine) appNeedsNetworkLocked(tx *state.AppTx, metaErr error) bool {
	if metaErr != nil {
		// Fail closed on corrupt meta.toml (only sweep when absent or committed without network).
		return !errors.Is(metaErr, os.ErrNotExist)
	}
	st := tx.Meta().Status
	if st == state.StatusUndeployed || st == state.StatusPurging {
		return false
	}
	if st == state.StatusFailed {
		// Preserve network while StatusFailed still retains its .network unit on disk;
		// sweep if teardownRuntime already deleted the units.
		_, err := quadlet.ReadTargetUnit(e.Backend.Systemd(), quadlet.NetworkUnitFile(tx.Meta().App))
		return err == nil
	}
	plan, err := e.loadCommittedRenderPlan(tx)
	if err != nil {
		return true
	}
	_, hasNet := plan.fullUnits[quadlet.NetworkUnitFile(tx.Meta().App)]
	return hasNet
}

func (e *Engine) stageConvergeUnits(sd backend.SystemdTarget, app string) error {
	entered := false
	err := e.Store.WithExistingApp(app, func(tx *state.AppTx) error {
		entered = true
		return e.stageConvergeUnitsLocked(sd, app, tx)
	})
	if err != nil && !entered && (errors.Is(err, os.ErrNotExist) || errors.Is(err, state.ErrAppPurging)) {
		return nil
	}
	return err
}

func (e *Engine) stageConvergeUnitsLocked(sd backend.SystemdTarget, app string, tx *state.AppTx) error {
	meta := tx.Meta()
	st := meta.Status
	if st == state.StatusStopped || st == state.StatusFailed {
		if pruneWeb := inactiveWebSlotUnit(meta); pruneWeb != "" {
			names, lErr := quadlet.ListTargetUnits(sd, app)
			if lErr != nil {
				return lErr
			}
			if slices.Contains(names, pruneWeb) {
				if rErr := quadlet.RemoveTargetUnit(sd, pruneWeb); rErr != nil {
					return fmt.Errorf("remove uncommitted web slot %q for %q: %w", pruneWeb, app, rErr)
				}
			}
		}
		return nil
	}
	if st != state.StatusRunning && st != state.StatusMaintenance {
		return nil
	}
	plan, pErr := e.loadCommittedRenderPlan(tx)
	if pErr != nil {
		return pErr
	}
	beforeUnits, rErr := quadlet.ReadAllTargetUnits(sd, app)
	if rErr != nil {
		return fmt.Errorf("read existing units: %w", rErr)
	}
	if len(changedOrMissingUnits(beforeUnits, plan.fullUnits)) == 0 {
		return nil
	}
	if wErr := quadlet.WriteTargetUnits(sd, app, plan.fullUnits); wErr != nil {
		return fmt.Errorf("write committed units: %w", wErr)
	}
	return nil
}

func (e *Engine) convergeOneApp(ctx context.Context, app string) (cleaned bool, err error) {
	sd := e.Backend.Systemd()
	entered := false
	err = e.Store.WithExistingApp(app, func(tx *state.AppTx) error {
		entered = true
		var cErr error
		cleaned, cErr = e.convergeAppLocked(ctx, sd, tx)
		return cErr
	})
	if err != nil && !entered && (errors.Is(err, os.ErrNotExist) || errors.Is(err, state.ErrAppPurging)) {
		return false, nil
	}
	return cleaned, err
}

func (e *Engine) convergeAppLocked(ctx context.Context, sd backend.SystemdTarget, tx *state.AppTx) (bool, error) {
	meta := tx.Meta()
	switch meta.Status {
	case state.StatusUndeployed:
		return false, e.teardownRuntime(ctx, sd, meta.App, true)
	case state.StatusStopped, state.StatusFailed:
		return e.convergeStoppedAppLocked(ctx, sd, meta.App)
	case state.StatusRunning, state.StatusMaintenance:
		return e.convergeRunningAppLocked(ctx, sd, tx)
	default:
		return false, fmt.Errorf("unexpected status %q", meta.Status)
	}
}

func (e *Engine) convergeStoppedAppLocked(ctx context.Context, sd backend.SystemdTarget, app string) (bool, error) {
	if e.Traefik != nil {
		if err := e.Traefik.RemoveApp(app); err != nil {
			return false, fmt.Errorf("remove traefik route: %w", err)
		}
	}
	disabled, err := quadlet.DisableAppAutostart(sd.UnitDir, app)
	if err != nil {
		return false, fmt.Errorf("disable app autostart: %w", err)
	}
	names, err := quadlet.ListTargetUnits(sd, app)
	if err != nil {
		return disabled, err
	}
	if _, err := e.stopUnitFilesOrdered(ctx, sd, names, defaultCmdTimeout); err != nil {
		return disabled, err
	}
	return disabled, nil
}

func (e *Engine) convergeRunningAppLocked(ctx context.Context, sd backend.SystemdTarget, tx *state.AppTx) (bool, error) {
	plan, err := e.loadCommittedRenderPlan(tx)
	if err != nil {
		return false, err
	}
	app := plan.meta.App
	beforeUnits, err := quadlet.ReadAllTargetUnits(sd, app)
	if err != nil {
		return false, fmt.Errorf("read existing units: %w", err)
	}

	hasNetwork := plan.fullUnits[quadlet.NetworkUnitFile(app)] != ""
	displaced, err := e.ensureAppNetwork(ctx, sd, app, hasNetwork)
	if err != nil {
		return false, err
	}
	if err := e.convergeInfraUnits(ctx, sd, plan, displaced); err != nil {
		return false, err
	}

	webFile := quadlet.WebUnitFile(app, plan.meta.ActiveSlot)
	webSvc := quadlet.WebServiceName(app, plan.meta.ActiveSlot)
	oomBaseline := e.captureCgroupOOMBaseline(ctx, sd, webSvc)
	if err := e.convergeOneUnit(ctx, sd, webFile, plan.fullUnits[webFile], webSvc, displaced[webSvc]); err != nil {
		return false, err
	}
	if _, err := e.waitCandidateReady(ctx, sd, candidateReadySpec{
		targetSvc:     webSvc,
		port:          plan.meta.ActivePort(),
		healthPath:    plan.manifest.Web.Healthcheck,
		allowRedirect: plan.manifest.Web.HealthcheckAllowsRedirect(),
		timeout:       plan.manifest.DeployTimeoutDuration(),
		oomBaseline:   oomBaseline,
	}); err != nil {
		return false, fmt.Errorf("healthcheck %s: %w", webSvc, err)
	}
	if e.Traefik != nil {
		if err := e.publishRoute(ctx, plan.routeCfg, false); err != nil {
			return false, fmt.Errorf("confirm traefik route: %w", err)
		}
	}

	cleaned, err := e.cleanupObsoleteAfterConverge(ctx, sd, app, beforeUnits, plan.fullUnits)
	if err != nil {
		return cleaned, err
	}
	return cleaned, e.convergeWorkersAndCron(ctx, sd, app, plan, displaced)
}

func (e *Engine) convergeInfraUnits(ctx context.Context, sd backend.SystemdTarget, plan *committedRenderPlan, displaced map[string]bool) error {
	app := plan.meta.App
	if plan.egressSpec != nil {
		egFile := quadlet.EgressUnitFile(app)
		egSvc := quadlet.EgressServiceName(app)
		if err := e.convergeOneUnit(ctx, sd, egFile, plan.fullUnits[egFile], egSvc, displaced[egSvc]); err != nil {
			return fmt.Errorf("egress sidecar: %w", err)
		}
	}
	if plan.manifest.HasTelemetry() {
		o11yFile := quadlet.O11yUnitFile(app)
		o11ySvc := quadlet.O11yServiceName(app)
		if err := e.convergeOneUnit(ctx, sd, o11yFile, plan.fullUnits[o11yFile], o11ySvc, displaced[o11ySvc]); err != nil {
			return fmt.Errorf("o11y sidecar: %w", err)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(plan.manifest.Addons)) {
		addonFile := quadlet.AddonUnitFile(app, name)
		addonSvc := quadlet.AddonServiceName(app, name)
		if err := e.convergeOneUnit(ctx, sd, addonFile, plan.fullUnits[addonFile], addonSvc, displaced[addonSvc]); err != nil {
			return fmt.Errorf("addon %q: %w", name, err)
		}
	}
	return nil
}

func (e *Engine) convergeOneUnit(ctx context.Context, sd backend.SystemdTarget, unitFile, desiredContent, svc string, forceRestart bool) error {
	want := quadlet.ExtractUnitHash(desiredContent)
	var startErr error
	if !forceRestart {
		running, got, inspected, err := e.inspectContainerUnitHash(ctx, unitFile)
		if err != nil {
			return fmt.Errorf("inspect %s: %w", svc, err)
		}
		if inspected && running && want != "" && got == want {
			return nil
		}
		if !running && want != "" {
			// Container is not running yet (e.g. still activating during user@<uid> boot).
			// Use `start` rather than `restart` so an in-flight boot start job is joined
			// instead of stopped and bounced; then verify positive running + hash match.
			// If `start` fails (e.g., joined a boot start job that exited 125 with a
			// transient netavark setns EINVAL while removing a stale pre-restart container),
			// fall through to `restart` once so boot convergence self-heals.
			if startErr = e.resetAndStart(ctx, sd, "start", svc); startErr == nil {
				runningAfter, gotAfter, inspectedAfter, err := e.inspectContainerUnitHash(ctx, unitFile)
				if err != nil {
					return fmt.Errorf("verify %s after start: %w", svc, err)
				}
				if inspectedAfter && runningAfter && gotAfter == want {
					return nil
				}
			} else if ctx.Err() != nil {
				return fmt.Errorf("start %s: %w", svc, startErr)
			}
		}
	}
	if err := e.resetAndStart(ctx, sd, "restart", svc); err != nil {
		if startErr != nil {
			return fmt.Errorf("restart %s (after start failed: %w): %w", svc, startErr, err)
		}
		return fmt.Errorf("restart %s: %w", svc, err)
	}
	// Re-verify positive evidence that the restarted container is running with the desired hash.
	runningAfter, gotAfter, inspectedAfter, err := e.inspectContainerUnitHash(ctx, unitFile)
	if err != nil {
		return fmt.Errorf("verify %s after restart: %w", svc, err)
	}
	if want != "" && (!inspectedAfter || !runningAfter || gotAfter != want) {
		return fmt.Errorf("%s not running desired unit hash %q after restart (present=%v running=%v got=%q); retry convergence", svc, want, inspectedAfter, runningAfter, gotAfter)
	}
	return nil
}

// inspectContainerUnitHash queries the running container's sublet.unit_hash label via Backend.
// It returns inspected=false, err=nil only when the container is confirmed absent;
// all other inspect errors or malformed/empty outputs are returned as errors.
func (e *Engine) inspectContainerUnitHash(ctx context.Context, unitFile string) (running bool, hash string, inspected bool, err error) {
	if e.Backend == nil || e.Runner == nil {
		return false, "", false, nil
	}
	base, isCtr := strings.CutSuffix(unitFile, ".container")
	if !isCtr {
		return false, "", false, nil
	}
	ctrName := "systemd-" + base
	cmdCtx, cancel := context.WithTimeout(ctx, defaultCmdTimeout)
	defer cancel()
	res, err := e.Runner.Run(cmdCtx, e.Backend.InspectContainerLabelCmd(ctrName, quadlet.UnitHashLabel))
	if err != nil {
		if isContainerNotFoundError(err) {
			return false, "", false, nil
		}
		return false, "", false, err
	}
	fields := strings.Fields(strings.TrimSpace(res.Stdout))
	if len(fields) == 0 || (fields[0] != "true" && fields[0] != "false") {
		return false, "", false, fmt.Errorf("unexpected podman inspect output for %s: %q", ctrName, strings.TrimSpace(res.Stdout))
	}
	running = fields[0] == "true"
	if len(fields) >= 2 && fields[1] != "<no" {
		hash = fields[1]
	}
	return running, hash, true, nil
}

func isContainerNotFoundError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "no such container") ||
		strings.Contains(msg, "no such object") ||
		strings.Contains(msg, "no container with name")
}

func (e *Engine) isContainerRunningStaleHash(ctx context.Context, unitFile, desiredContent string) (bool, error) {
	want := quadlet.ExtractUnitHash(desiredContent)
	if want == "" {
		return false, nil
	}
	running, got, inspected, err := e.inspectContainerUnitHash(ctx, unitFile)
	if err != nil {
		return false, err
	}
	return inspected && running && got != want, nil
}

func (e *Engine) cleanupObsoleteAfterConverge(ctx context.Context, sd backend.SystemdTarget, app string, beforeUnits, fullUnits map[string]string) (bool, error) {
	obsolete := obsoleteUnitFiles(beforeUnits, fullUnits)
	if len(obsolete) == 0 {
		return false, nil
	}
	failed, stopErr := e.stopUnitFilesOrdered(ctx, sd, obsolete, defaultCmdTimeout)
	syncDesired := maps.Clone(fullUnits)
	for _, f := range failed {
		if content, ok := beforeUnits[f]; ok {
			syncDesired[f] = content
		}
	}
	removed, syncErr := quadlet.SyncTargetUnits(sd, app, syncDesired, nil)
	var netErr error
	if slices.Contains(removed, quadlet.NetworkUnitFile(app)) {
		netErr = e.Backend.RemoveNetwork(ctx, app)
	}
	return len(removed) > 0, errors.Join(stopErr, syncErr, netErr)
}

func (e *Engine) convergeWorkersAndCron(ctx context.Context, sd backend.SystemdTarget, app string, plan *committedRenderPlan, displaced map[string]bool) error {
	for _, name := range slices.Sorted(maps.Keys(plan.manifest.Workers)) {
		wf := quadlet.WorkerUnitFile(app, name)
		svc := quadlet.WorkerServiceName(app, name)
		if err := e.convergeOneUnit(ctx, sd, wf, plan.fullUnits[wf], svc, displaced[svc]); err != nil {
			return fmt.Errorf("worker %q: %w", name, err)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(plan.manifest.Cron)) {
		if err := e.runCmd(ctx, defaultCmdTimeout, sd.SystemctlCmd("enable", "--now", quadlet.CronTimerName(app, name))); err != nil {
			return fmt.Errorf("enable cron timer %q: %w", name, err)
		}
	}
	return nil
}

func (e *Engine) loadCommittedRenderPlan(tx *state.AppTx) (*committedRenderPlan, error) {
	egressSpec, err := e.loadEgressSpec(tx.Meta().App)
	if err != nil {
		return nil, fmt.Errorf("load egress spec: %w", err)
	}
	return e.loadCommittedRenderPlanWithEgress(tx, egressSpec)
}

func (e *Engine) loadCommittedRenderPlanWithEgress(tx *state.AppTx, egressSpec *egress.AppSidecarSpec) (*committedRenderPlan, error) {
	meta := tx.Meta()
	if meta.ActiveReleaseID == "" {
		return nil, fmt.Errorf("app %q has no active_release_id in meta.toml", meta.App)
	}
	snap, manifestRaw, err := tx.LoadRelease(meta.ActiveReleaseID)
	if err != nil {
		return nil, fmt.Errorf("load active release %q: %w", meta.ActiveReleaseID, err)
	}
	m, err := manifest.Parse(manifestRaw)
	if err != nil {
		return nil, fmt.Errorf("parse active release %q manifest: %w", snap.ID, err)
	}

	var logDir string
	if e.Telemetry != nil {
		logDir, err = e.Telemetry.AppLogDir(meta.App)
		if err != nil {
			return nil, fmt.Errorf("app log dir: %w", err)
		}
	}

	routeCfg, err := desiredRoute(m, meta.ActiveSlot, meta.ActivePort(), meta.Maintenance)
	if err != nil {
		return nil, fmt.Errorf("build route config: %w", err)
	}

	renderMeta := meta.Clone()
	renderMeta.ActiveSecrets = maps.Clone(snap.DeployedSecrets)
	if renderMeta.ActiveSecrets == nil {
		renderMeta.ActiveSecrets = map[string]string{}
	}

	volDir := filepath.Join(e.Store.BaseDir(), "apps", meta.App, "volumes")
	renderOpts := quadlet.RenderOptions{
		Manifest:        m,
		Meta:            renderMeta,
		Backend:         e.Backend,
		Image:           snap.Image,
		LocalImage:      snap.LocalImage,
		Slot:            meta.ActiveSlot,
		HostPort:        meta.ActivePort(),
		VolumeDir:       volDir,
		LogDir:          logDir,
		EgressSpec:      egressSpec,
		EgressSocketDir: e.EgressSocketDir,
		EgressRootfsDir: e.EgressRootfsDir,
		EgressSubletBin: e.EgressSubletBin,
		O11ySocketDir:   e.O11ySocketDir,
	}
	fullUnits, err := quadlet.RenderApp(renderOpts)
	if err != nil {
		return nil, fmt.Errorf("render committed units: %w", err)
	}
	if err := validateRenderedUnitsFn(renderOpts, quadlet.PhaseFinal, fullUnits); err != nil {
		return nil, fmt.Errorf("validate committed units: %w", err)
	}

	return &committedRenderPlan{
		meta:       meta,
		snap:       snap,
		manifest:   m,
		egressSpec: egressSpec,
		fullUnits:  fullUnits,
		routeCfg:   routeCfg,
		sd:         e.Backend.Systemd(),
	}, nil
}

func (e *Engine) syncRouteFileIfDrifted(app string, cfg traefik.RouteConfig) error {
	if e.Traefik == nil {
		return nil
	}
	want, err := traefik.RenderYAML(cfg)
	if err != nil {
		return fmt.Errorf("render canonical route for %q: %w", app, err)
	}
	cur, err := e.Traefik.ReadRaw(app)
	if err == nil && bytes.Equal(cur, want) {
		return nil
	}
	if err := e.Traefik.WriteApp(cfg); err != nil {
		return fmt.Errorf("restore canonical route for %q: %w", app, err)
	}
	return nil
}

// cancelQueuedAppStarts is best effort: workload starts already Require the failed gate.
// Cancel job IDs, never stop units by name: a job can finish between observation and
// cancellation, and a unit with unknown state may already be serving traffic.
func (e *Engine) cancelQueuedAppStarts(ctx context.Context, sd backend.SystemdTarget, app string) {
	if e.Runner == nil {
		return
	}
	qCtx, cancel := context.WithTimeout(ctx, unitHealthQueryTimeout)
	defer cancel()
	res, err := e.Runner.Run(qCtx, sd.SystemctlCmd("list-jobs", "--no-legend", "--no-pager", "--full", "app_"+app+"_*"))
	if err != nil {
		return
	}
	var ids []string
	for line := range strings.SplitSeq(res.Stdout, "\n") {
		// systemctl list-jobs columns: JOB UNIT TYPE STATE.
		fields := strings.Fields(line)
		if len(fields) != 4 || fields[2] != "start" || fields[3] != "waiting" || !quadlet.BelongsToApp(fields[1], app) {
			continue
		}
		if id, err := strconv.ParseUint(fields[0], 10, 32); err == nil && id != 0 {
			ids = append(ids, fields[0])
		}
	}
	// A bare `systemctl cancel` would cancel every job in the user manager.
	if len(ids) > 0 {
		_ = e.runCmd(qCtx, unitHealthQueryTimeout, sd.SystemctlCmd(append([]string{"cancel"}, ids...)...))
	}
}

func (e *Engine) stopUnitFilesNoBlock(ctx context.Context, sd backend.SystemdTarget, filenames []string) {
	for _, name := range filenames {
		unitName, _, ok := quadlet.SystemdUnitFromFile(name)
		if !ok {
			continue
		}
		_ = e.runCmd(ctx, defaultCmdTimeout, sd.SystemctlCmd("stop", "--no-block", unitName))
	}
}

func obsoleteUnitFiles(before, desired map[string]string) []string {
	var out []string
	for name := range before {
		if _, keep := desired[name]; !keep {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

func changedOrMissingUnits(before, desired map[string]string) map[string]bool {
	changed := map[string]bool{}
	for name, content := range desired {
		if before[name] != content {
			changed[name] = true
		}
	}
	return changed
}
