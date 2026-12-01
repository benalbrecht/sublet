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
	if e.Backend == nil {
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
// sublet-reconcile@<app>.service). It never runs deploy.release hooks and fails closed
// (canceling queued jobs for app) if committed state or recorded secret references cannot be loaded.
func (e *Engine) ReconcilePrestart(ctx context.Context, app string) error {
	if err := validate.AppName(app); err != nil {
		return err
	}
	sd := e.Backend.Systemd()

	entered := false
	err := e.Store.WithExistingApp(app, func(tx *state.AppTx) error {
		entered = true
		return e.reconcilePrestartLocked(ctx, sd, tx)
	})
	if err == nil {
		return nil
	}
	if !entered {
		if errors.Is(err, os.ErrNotExist) {
			// Brand-new app (or fully purged): remove any orphaned artifacts and succeed so
			// RemainAfterExit=yes establishes the gate cleanly before first deploy acquires app.lock.
			return e.cleanupAbsentAppPrestart(ctx, sd, app)
		}
		if errors.Is(err, state.ErrAppPurging) {
			return e.quiescePrestartUnits(ctx, sd, app, false)
		}
	}
	e.cancelQueuedAppUnits(ctx, sd, app)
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
	if _, err := quadlet.SyncTargetUnits(sd, app, map[string]string{}, nil); err != nil {
		return fmt.Errorf("remove orphaned units for %q: %w", app, err)
	}
	if err := e.runCmd(ctx, defaultCmdTimeout, sd.SystemctlCmd("daemon-reload")); err != nil {
		return fmt.Errorf("daemon-reload after orphan cleanup for %q: %w", app, err)
	}
	e.cancelQueuedUnitFiles(ctx, sd, names)
	return nil
}

func (e *Engine) quiescePrestartUnits(ctx context.Context, sd backend.SystemdTarget, app string, deleteUnits bool) error {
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
	if deleteUnits {
		removed, sErr := quadlet.SyncTargetUnits(sd, app, map[string]string{}, nil)
		if sErr != nil {
			return fmt.Errorf("remove units for %q: %w", app, sErr)
		}
		changed = len(removed) > 0
	} else {
		disabled, dErr := quadlet.DisableAppAutostart(sd.UnitDir, app)
		if dErr != nil {
			return fmt.Errorf("disable autostart for %q: %w", app, dErr)
		}
		changed = disabled
	}
	if changed {
		if err := e.runCmd(ctx, defaultCmdTimeout, sd.SystemctlCmd("daemon-reload")); err != nil {
			return fmt.Errorf("daemon-reload for %q: %w", app, err)
		}
	}
	e.cancelQueuedUnitFiles(ctx, sd, names)
	return nil
}

func (e *Engine) reconcilePrestartLocked(ctx context.Context, sd backend.SystemdTarget, tx *state.AppTx) error {
	meta := tx.Meta()
	switch meta.EffectiveStatus() {
	case state.StatusUndeployed:
		return e.quiescePrestartUnits(ctx, sd, meta.App, true)
	case state.StatusStopped, state.StatusFailed:
		return e.quiescePrestartUnits(ctx, sd, meta.App, false)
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
		if _, err := quadlet.SyncTargetUnits(sd, meta.App, plan.fullUnits, nil); err != nil {
			return fmt.Errorf("sync committed units for %q: %w", meta.App, err)
		}
		if err := e.runCmd(ctx, defaultCmdTimeout, sd.SystemctlCmd("daemon-reload")); err != nil {
			return fmt.Errorf("daemon-reload for %q: %w", meta.App, err)
		}
		e.cancelQueuedUnitFiles(ctx, sd, obsolete)
		return e.syncRouteFileIfDrifted(meta.App, plan.routeCfg)
	default:
		return fmt.Errorf("app %q has unexpected status %q", meta.App, meta.EffectiveStatus())
	}
}

// ReconcileConverge converges every app's runtime state after boot (invoked by
// sublet-boot-converge.service). It enumerates app names independently via ListAppNames
// so a corrupt meta.toml or release.json in one app never blocks healthy siblings from converging.
func (e *Engine) ReconcileConverge(ctx context.Context) error {
	names, err := e.Store.ListAppNames()
	if err != nil {
		return fmt.Errorf("list app names: %w", err)
	}
	var errs []error
	for _, app := range names {
		if gateErr := e.ensureBootReconciled(ctx, app); gateErr != nil {
			errs = append(errs, fmt.Errorf("app %q: %w", app, gateErr))
			continue
		}
		if cErr := e.convergeOneApp(ctx, app); cErr != nil {
			errs = append(errs, fmt.Errorf("app %q: %w", app, cErr))
		}
	}
	return errors.Join(errs...)
}

func (e *Engine) convergeOneApp(ctx context.Context, app string) error {
	sd := e.Backend.Systemd()
	entered := false
	err := e.Store.WithExistingApp(app, func(tx *state.AppTx) error {
		entered = true
		return e.convergeAppLocked(ctx, sd, tx)
	})
	if err != nil && !entered && (errors.Is(err, os.ErrNotExist) || errors.Is(err, state.ErrAppPurging)) {
		return nil
	}
	return err
}

func (e *Engine) convergeAppLocked(ctx context.Context, sd backend.SystemdTarget, tx *state.AppTx) error {
	meta := tx.Meta()
	switch meta.EffectiveStatus() {
	case state.StatusUndeployed:
		return e.teardownRuntime(ctx, sd, meta.App, true)
	case state.StatusStopped, state.StatusFailed:
		return e.teardownRuntime(ctx, sd, meta.App, false)
	case state.StatusRunning, state.StatusMaintenance:
		return e.convergeRunningAppLocked(ctx, sd, tx)
	default:
		return fmt.Errorf("unexpected status %q", meta.EffectiveStatus())
	}
}

func (e *Engine) convergeRunningAppLocked(ctx context.Context, sd backend.SystemdTarget, tx *state.AppTx) error {
	plan, err := e.loadCommittedRenderPlan(tx)
	if err != nil {
		return err
	}
	app := plan.meta.App
	beforeUnits, err := quadlet.ReadAllTargetUnits(sd, app)
	if err != nil {
		return fmt.Errorf("read existing units: %w", err)
	}

	changedFiles := changedOrMissingUnits(beforeUnits, plan.fullUnits)
	if len(changedFiles) > 0 {
		if err := quadlet.WriteUnits(sd.UnitDir, app, plan.fullUnits); err != nil {
			return fmt.Errorf("write committed units: %w", err)
		}
		if err := e.runCmd(ctx, defaultCmdTimeout, sd.SystemctlCmd("daemon-reload")); err != nil {
			return fmt.Errorf("daemon-reload: %w", err)
		}
	}

	// Always verify runtime state independently of whether files changed on disk.
	hasNetwork := plan.fullUnits[quadlet.NetworkUnitFile(app)] != ""
	if err := e.ensureAppNetwork(ctx, sd, app, hasNetwork); err != nil {
		return err
	}
	if plan.egressSpec != nil {
		action := unitStartAction(changedFiles, quadlet.EgressUnitFile(app))
		if err := e.resetAndStart(ctx, sd, action, quadlet.EgressServiceName(app)); err != nil {
			return fmt.Errorf("%s egress sidecar: %w", action, err)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(plan.manifest.Addons)) {
		action := unitStartAction(changedFiles, quadlet.AddonUnitFile(app, name))
		if err := e.resetAndStart(ctx, sd, action, quadlet.AddonServiceName(app, name)); err != nil {
			return fmt.Errorf("%s addon %q: %w", action, name, err)
		}
	}

	// Start/restart and health-check the committed active web slot, then confirm its route
	// BEFORE stopping any surviving inactive slot or obsolete units.
	webFile := quadlet.WebUnitFile(app, plan.meta.ActiveSlot)
	webSvc := quadlet.WebServiceName(app, plan.meta.ActiveSlot)
	webAction := unitStartAction(changedFiles, webFile)
	if err := e.resetAndStart(ctx, sd, webAction, webSvc); err != nil {
		return fmt.Errorf("%s %s: %w", webAction, webSvc, err)
	}
	if _, err := e.waitCandidateReady(ctx, sd, webSvc, plan.meta.ActivePort(), plan.manifest.Web.Healthcheck, plan.manifest.DeployTimeoutDuration()); err != nil {
		return fmt.Errorf("healthcheck %s: %w", webSvc, err)
	}
	if e.Traefik != nil {
		if err := e.publishRoute(ctx, plan.routeCfg, false); err != nil {
			return fmt.Errorf("confirm traefik route: %w", err)
		}
	}

	if err := e.cleanupObsoleteAfterConverge(ctx, sd, app, beforeUnits, plan.fullUnits); err != nil {
		return err
	}
	return e.convergeWorkersAndCron(ctx, sd, app, plan.manifest, changedFiles)
}

func (e *Engine) cleanupObsoleteAfterConverge(ctx context.Context, sd backend.SystemdTarget, app string, beforeUnits, fullUnits map[string]string) error {
	obsolete := obsoleteUnitFiles(beforeUnits, fullUnits)
	if len(obsolete) == 0 {
		return nil
	}
	failed, stopErr := e.stopUnitFilesOrdered(ctx, sd, obsolete, defaultCmdTimeout)
	syncDesired := maps.Clone(fullUnits)
	for _, f := range failed {
		if content, ok := beforeUnits[f]; ok {
			syncDesired[f] = content
		}
	}
	removed, syncErr := quadlet.SyncTargetUnits(sd, app, syncDesired, nil)
	reloadErr := e.runCmd(ctx, defaultCmdTimeout, sd.SystemctlCmd("daemon-reload"))
	var netErr error
	if slices.Contains(removed, quadlet.NetworkUnitFile(app)) {
		netErr = e.Backend.RemoveNetwork(ctx, app)
	}
	return errors.Join(stopErr, syncErr, reloadErr, netErr)
}

func (e *Engine) convergeWorkersAndCron(ctx context.Context, sd backend.SystemdTarget, app string, m *manifest.Manifest, changedFiles map[string]bool) error {
	for _, name := range slices.Sorted(maps.Keys(m.Workers)) {
		action := unitStartAction(changedFiles, quadlet.WorkerUnitFile(app, name))
		if err := e.resetAndStart(ctx, sd, action, quadlet.WorkerServiceName(app, name)); err != nil {
			return fmt.Errorf("%s worker %q: %w", action, name, err)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(m.Cron)) {
		if err := e.runCmd(ctx, defaultCmdTimeout, sd.SystemctlCmd("enable", "--now", quadlet.CronTimerName(app, name))); err != nil {
			return fmt.Errorf("enable cron timer %q: %w", name, err)
		}
	}
	return nil
}

func (e *Engine) loadCommittedRenderPlan(tx *state.AppTx) (*committedRenderPlan, error) {
	meta := tx.Meta()
	if meta.ActiveReleaseID == "" {
		return nil, fmt.Errorf("app %q has no active_release_id in meta.toml", meta.App)
	}
	snap, manifestRaw, err := tx.LoadRelease(meta.ActiveReleaseID)
	if err != nil {
		return nil, fmt.Errorf("load active release %q: %w", meta.ActiveReleaseID, err)
	}
	if !snap.SecretsRecorded {
		return nil, fmt.Errorf("release %q for %q does not record deployed secret references; refusing to guess from mutable meta.ActiveSecrets", snap.ID, meta.App)
	}
	m, err := manifest.Parse(manifestRaw)
	if err != nil {
		return nil, fmt.Errorf("parse active release %q manifest: %w", snap.ID, err)
	}
	egressSpec, err := e.loadEgressSpec(meta.App)
	if err != nil {
		return nil, fmt.Errorf("load egress spec: %w", err)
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

	renderMeta := cloneMeta(meta)
	renderMeta.ActiveSecrets = maps.Clone(snap.DeployedSecrets)
	if renderMeta.ActiveSecrets == nil {
		renderMeta.ActiveSecrets = map[string]string{}
	}

	volDir := filepath.Join(e.Store.BaseDir(), "apps", meta.App, "volumes")
	fullUnits, err := quadlet.RenderApp(quadlet.RenderOptions{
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
	})
	if err != nil {
		return nil, fmt.Errorf("render committed units: %w", err)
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

func (e *Engine) cancelQueuedAppUnits(ctx context.Context, sd backend.SystemdTarget, app string) {
	names, err := quadlet.ListTargetUnits(sd, app)
	if err != nil || len(names) == 0 {
		return
	}
	e.cancelQueuedUnitFiles(ctx, sd, names)
}

func (e *Engine) cancelQueuedUnitFiles(ctx context.Context, sd backend.SystemdTarget, filenames []string) {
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

func unitStartAction(changed map[string]bool, unitFile string) string {
	if changed[unitFile] {
		return "restart"
	}
	return "start"
}
