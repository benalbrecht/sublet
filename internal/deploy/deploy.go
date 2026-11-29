package deploy

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/build"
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
	Image           string
	LocalImage      bool
	ImageUID        int // auto-detected from image Config.User (default 0)
	ImageGID        int // auto-detected from image Config.User (default 0)
	DeployID        string
	GitSHA          string
	EventName       string // optional override (e.g. telemetry.EventRollback)
	RsyncMS         int64
	BuildMS         int64
	StageTransferMS int64
}

// Result reports the settled state after a successful deploy.
type Result struct {
	App        string
	ActiveSlot state.Slot
	ActivePort int
	Strategy   manifest.Strategy
	Event      telemetry.DeployEvent
}

// Engine reconciles Quadlets, Traefik routes, secrets, and systemd lifecycle for deploys.
type Engine struct {
	Store            *state.Store
	Traefik          *traefik.Writer
	Telemetry        *telemetry.Store
	Backend          backend.Backend
	Runner           backend.Runner
	Secrets          *secrets.Manager
	HTTPClient       *http.Client
	PollInterval     time.Duration
	CutoverDelay     time.Duration // wait after writing Traefik YAML before stopping old blue/green slot (default 500ms; negative disables)
	HealthURLFunc    func(port int, healthPath string) string
	OnDomainsChanged func(ctx context.Context, app string, domains []string)
}

// deployPlan captures all immutable inputs and staged artifacts for a single locked deploy transition.
type deployPlan struct {
	req            Request
	m              *manifest.Manifest
	meta           *state.Meta
	sd             backend.SystemdTarget
	strat          manifest.Strategy
	firstDeploy    bool
	oldSlot        state.Slot
	targetSlot     state.Slot
	targetPort     int
	volDir         string
	routeCfg       traefik.RouteConfig
	candidateUnits map[string]string
	fullUnits      map[string]string
	prevWebUnit    []byte // saved before overwriting in recreate mode for auto_rollback
	prevRoute      []byte // saved before pre-bounce retry write in recreate mode for auto_rollback
	wasRunning     bool   // true when app had live traffic before this deploy started
}

// Deploy executes a locked, phased blue/green or recreate deployment.
func (e *Engine) Deploy(ctx context.Context, req Request) (res *Result, retErr error) {
	m := req.Manifest
	if m == nil {
		var err error
		m, err = manifest.Parse(req.ManifestRaw)
		if err != nil {
			e.recordEarlyFailure(req, "", "manifest", err)
			return nil, err
		}
	}
	if req.Image == "" {
		err := fmt.Errorf("deploy %q: image is required", m.App)
		e.recordEarlyFailure(req, m.App, "validate", err)
		return nil, err
	}

	var out *Result
	err := e.Store.WithEnsuredApp(m.App, e.Backend.UIDOffsetForApp, func(tx *state.AppTx) error {
		var depErr error
		out, depErr = e.deployLocked(ctx, tx, m, req)
		return depErr
	})
	if err != nil {
		return nil, err
	}
	return out, nil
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
	fail := func(stage string, err error) (*Result, error) {
		ev.Result = "error"
		ev.ErrorStage = stage
		ev.Error = err.Error()
		return nil, err
	}
	defer func() {
		ev.DurationMS = time.Since(started).Milliseconds()
		if res != nil {
			res.Event = ev
		}
		if e.Telemetry != nil && ev.App != "" {
			_ = e.Telemetry.RecordDeploy(ev)
		}
	}()

	// Phase 1: Prepare plan (volumes, log files, unit rendering, previous unit snapshot).
	// No existing systemd units or Traefik routes are modified during Prepare.
	plan, stage, err := e.prepareDeploy(ctx, tx, m, req, &ev)
	if err != nil {
		return fail(stage, err)
	}

	// Phase 2: Stage candidate & verify healthcheck (blue-green leaves workers/cron/old web untouched).
	if stage, err := e.stageAndVerifyCandidate(ctx, tx, plan, &ev); err != nil {
		return fail(stage, err)
	}

	// Phase 3: Atomic commit (Traefik live swap + SaveMeta/Manifest/Release together so state never splits).
	if stage, err := e.commitLiveTraffic(tx, plan); err != nil {
		return fail(stage, err)
	}

	// Phase 4: Post-commit convergence (drain old slot, sync workers/cron, stop removed units, prune secrets).
	if stage, err := e.convergePostCommit(ctx, plan, &ev); err != nil {
		return fail(stage, err)
	}

	if e.OnDomainsChanged != nil {
		e.OnDomainsChanged(ctx, m.App, m.Domains)
	}

	return &Result{
		App:        m.App,
		ActiveSlot: plan.targetSlot,
		ActivePort: plan.targetPort,
		Strategy:   plan.strat,
	}, nil
}

func (e *Engine) prepareDeploy(ctx context.Context, tx *state.AppTx, m *manifest.Manifest, req Request, ev *telemetry.DeployEvent) (*deployPlan, string, error) {
	meta := tx.Meta()
	if err := e.ensureVolumes(ctx, tx, m, meta, req.ImageUID, req.ImageGID); err != nil {
		return nil, "volumes", err
	}

	strat := m.EffectiveStrategy()
	ev.Strategy = string(strat)
	firstDeploy := meta.ActiveImage == ""
	oldSlot := meta.ActiveSlot
	if !oldSlot.Valid() {
		oldSlot = state.SlotBlue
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

	var logDir string
	if e.Telemetry != nil {
		var err error
		logDir, err = e.Telemetry.AppLogDir(m.App)
		if err != nil {
			return nil, "telemetry", err
		}
		for _, logFile := range quadlet.LogFiles(m, targetSlot) {
			if _, err := e.Telemetry.EnsureAppLogFile(m.App, logFile); err != nil {
				return nil, "telemetry", err
			}
		}
	}

	var maxBody int64
	if m.Ingress.MaxBodySize != "" {
		var err error
		maxBody, err = manifest.ParseByteSize(m.Ingress.MaxBodySize)
		if err != nil {
			return nil, "manifest", err
		}
	}

	volDir := filepath.Join(e.Store.BaseDir(), "apps", m.App, "volumes")
	renderOpts := quadlet.RenderOptions{
		Manifest:   m,
		Meta:       meta,
		Backend:    e.Backend,
		Image:      req.Image,
		LocalImage: req.LocalImage,
		Slot:       targetSlot,
		HostPort:   targetPort,
		VolumeDir:  volDir,
		LogDir:     logDir,
	}
	candUnits, err := quadlet.RenderCandidate(renderOpts)
	if err != nil {
		return nil, "quadlet", err
	}
	fullUnits, err := quadlet.RenderApp(renderOpts)
	if err != nil {
		return nil, "quadlet", err
	}

	sd := e.Backend.Systemd()
	var prevWebUnit []byte
	if !firstDeploy && strat == manifest.StrategyRecreate {
		if raw, err := quadlet.ReadUnit(sd.UnitDir, quadlet.WebUnitFile(m.App, targetSlot)); err == nil {
			prevWebUnit = raw
		}
	}

	routeCfg := traefik.RouteConfig{
		App:          m.App,
		Slot:         targetSlot,
		Domains:      m.Domains,
		UpstreamPort: targetPort,
		Retry:        strat == manifest.StrategyRecreate,
		MaxBodyBytes: maxBody,
		Maintenance:  meta.Maintenance,
		TLS:          true,
	}

	return &deployPlan{
		req:            req,
		m:              m,
		meta:           meta,
		sd:             sd,
		strat:          strat,
		firstDeploy:    firstDeploy,
		oldSlot:        oldSlot,
		targetSlot:     targetSlot,
		targetPort:     targetPort,
		volDir:         volDir,
		routeCfg:       routeCfg,
		candidateUnits: candUnits,
		fullUnits:      fullUnits,
		prevWebUnit:    prevWebUnit,
	}, "", nil
}

func (e *Engine) stageAndVerifyCandidate(ctx context.Context, tx *state.AppTx, p *deployPlan, ev *telemetry.DeployEvent) (string, error) {
	// Write ONLY pre-cutover candidate units (network, addons, candidate web slot).
	// Existing workers, cron timers, and the live blue-green web slot stay untouched on disk.
	if err := quadlet.WriteUnits(p.sd.UnitDir, p.m.App, p.candidateUnits); err != nil {
		return "quadlet", fmt.Errorf("write candidate quadlets: %w", err)
	}
	reloadStart := time.Now()
	if _, err := e.Runner.Run(ctx, p.sd.SystemctlCmd("daemon-reload")); err != nil {
		ev.DaemonReloadMS = time.Since(reloadStart).Milliseconds()
		e.rollbackPreStart(ctx, p)
		return "daemon_reload", fmt.Errorf("systemd daemon-reload: %w", err)
	}
	ev.DaemonReloadMS = time.Since(reloadStart).Milliseconds()

	for _, name := range slices.Sorted(maps.Keys(p.m.Addons)) {
		if _, err := e.Runner.Run(ctx, p.sd.SystemctlCmd("start", quadlet.AddonServiceName(p.m.App, name))); err != nil {
			e.rollbackPreStart(ctx, p)
			return "addons", fmt.Errorf("start addon %q: %w", name, err)
		}
	}

	if p.m.Deploy.Release != "" {
		relStart := time.Now()
		if err := e.runReleaseHook(ctx, p.m, p.meta, p.req.Image, p.volDir); err != nil {
			ev.ReleaseHookMS = time.Since(relStart).Milliseconds()
			e.rollbackPreStart(ctx, p)
			return "release_hook", err
		}
		ev.ReleaseHookMS = time.Since(relStart).Milliseconds()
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

func (e *Engine) rollbackPreStart(ctx context.Context, p *deployPlan) {
	if p.firstDeploy || p.strat == manifest.StrategyBlueGreen {
		_ = e.cleanupFailedSlot(ctx, p.sd, p.m.App, p.targetSlot)
		return
	}
	// Recreate failed before stopping the live slot: restore previous web unit file on disk.
	if len(p.prevWebUnit) > 0 {
		_ = quadlet.WriteUnits(p.sd.UnitDir, p.m.App, map[string]string{
			quadlet.WebUnitFile(p.m.App, p.targetSlot): string(p.prevWebUnit),
		})
		_, _ = e.Runner.Run(ctx, p.sd.SystemctlCmd("daemon-reload"))
	}
}

func (e *Engine) verifyBlueGreenCandidate(ctx context.Context, p *deployPlan, ev *telemetry.DeployEvent) (string, error) {
	targetSvc := quadlet.WebServiceName(p.m.App, p.targetSlot)
	if _, err := e.Runner.Run(ctx, p.sd.SystemctlCmd("start", targetSvc)); err != nil {
		_ = e.cleanupFailedSlot(ctx, p.sd, p.m.App, p.targetSlot)
		return "start", fmt.Errorf("start %s: %w", targetSvc, err)
	}

	hcStart := time.Now()
	attempts, err := e.waitHealthy(ctx, p.targetPort, p.m.Web.Healthcheck, p.m.DeployTimeoutDuration())
	ev.HealthcheckMS = time.Since(hcStart).Milliseconds()
	ev.HealthcheckAttempts = attempts
	if err != nil {
		_ = e.cleanupFailedSlot(ctx, p.sd, p.m.App, p.targetSlot)
		return "healthcheck", fmt.Errorf("healthcheck failed for %s (previous slot untouched): %w", targetSvc, err)
	}
	return "", nil
}

func (e *Engine) verifyRecreateCandidate(ctx context.Context, tx *state.AppTx, p *deployPlan, ev *telemetry.DeployEvent) (string, error) {
	p.wasRunning = !p.firstDeploy && p.meta.EffectiveStatus() != state.StatusStopped
	if p.wasRunning {
		// Snapshot existing route before enabling retry middleware so auto_rollback
		// can restore the exact pre-deploy route (domains/middlewares) on failure.
		if raw, err := e.Traefik.ReadRaw(p.m.App); err == nil {
			p.prevRoute = raw
		}
		if err := e.Traefik.WriteApp(p.routeCfg); err != nil {
			e.rollbackPreStart(ctx, p)
			return "traefik", fmt.Errorf("write traefik route (retry): %w", err)
		}
	}
	svc := quadlet.WebServiceName(p.m.App, p.targetSlot)
	if p.wasRunning {
		drainStart := time.Now()
		if _, err := e.Runner.Run(ctx, p.sd.SystemctlCmd("stop", svc)); err != nil {
			ev.DrainMS = time.Since(drainStart).Milliseconds()
			if len(p.prevRoute) > 0 {
				_ = e.Traefik.WriteRaw(p.m.App, p.prevRoute)
			}
			e.rollbackPreStart(ctx, p)
			return "drain", fmt.Errorf("stop %s: %w", svc, err)
		}
		ev.DrainMS = time.Since(drainStart).Milliseconds()
	}
	if _, err := e.Runner.Run(ctx, p.sd.SystemctlCmd("start", svc)); err != nil {
		return "start", e.handleRecreateFailure(ctx, tx, p, fmt.Errorf("start %s: %w", svc, err))
	}
	hcStart := time.Now()
	attempts, err := e.waitHealthy(ctx, p.targetPort, p.m.Web.Healthcheck, p.m.DeployTimeoutDuration())
	ev.HealthcheckMS = time.Since(hcStart).Milliseconds()
	ev.HealthcheckAttempts = attempts
	if err != nil {
		return "healthcheck", e.handleRecreateFailure(ctx, tx, p, fmt.Errorf("healthcheck failed after recreate for %s: %w", svc, err))
	}
	return "", nil
}

func (e *Engine) handleRecreateFailure(ctx context.Context, tx *state.AppTx, p *deployPlan, cause error) error {
	if p.firstDeploy {
		_ = e.Traefik.RemoveApp(p.m.App)
		_ = e.cleanupFailedSlot(ctx, p.sd, p.m.App, p.targetSlot)
		return cause
	}
	if p.m.EffectiveAutoRollback() && len(p.prevWebUnit) > 0 {
		svc := quadlet.WebServiceName(p.m.App, p.targetSlot)
		_, _ = e.Runner.Run(ctx, p.sd.SystemctlCmd("stop", svc))
		if err := quadlet.WriteUnits(p.sd.UnitDir, p.m.App, map[string]string{
			quadlet.WebUnitFile(p.m.App, p.targetSlot): string(p.prevWebUnit),
		}); err != nil {
			return fmt.Errorf("%w (auto-rollback write unit failed: %v)", cause, err)
		}
		if _, err := e.Runner.Run(ctx, p.sd.SystemctlCmd("daemon-reload")); err != nil {
			return fmt.Errorf("%w (auto-rollback daemon-reload failed: %v)", cause, err)
		}
		if p.wasRunning {
			if _, err := e.Runner.Run(ctx, p.sd.SystemctlCmd("start", svc)); err != nil {
				return fmt.Errorf("%w (auto-rollback start previous slot failed: %v)", cause, err)
			}
			if len(p.prevRoute) > 0 {
				_ = e.Traefik.WriteRaw(p.m.App, p.prevRoute)
			}
		} else {
			_ = e.Traefik.RemoveApp(p.m.App)
		}
		return fmt.Errorf("%w (auto-rolled back to previous release)", cause)
	}

	// auto_rollback = false: stop & remove the broken candidate unit and remove Traefik route
	// so neither the broken image nor an incompatible old binary auto-boots on host reboot.
	_ = e.Traefik.RemoveApp(p.m.App)
	_ = e.cleanupFailedSlot(ctx, p.sd, p.m.App, p.targetSlot)
	p.meta.Status = state.StatusStopped
	_ = tx.SaveMeta(p.meta)
	return fmt.Errorf("%w (auto_rollback=false: app stopped and route removed; fix and redeploy or run `sublet rollback`)", cause)
}

func (e *Engine) commitLiveTraffic(tx *state.AppTx, p *deployPlan) (string, error) {
	if err := e.Traefik.WriteApp(p.routeCfg); err != nil {
		if p.strat == manifest.StrategyBlueGreen || p.firstDeploy || !p.wasRunning {
			_ = e.cleanupFailedSlot(context.Background(), p.sd, p.m.App, p.targetSlot)
		}
		return "traefik", fmt.Errorf("write traefik route: %w", err)
	}

	// Persist meta.toml immediately alongside the live Traefik route so post-commit
	// errors (worker/cron/prune) can never leave meta.toml out of sync with live traffic.
	p.meta.ActiveSlot = p.targetSlot
	p.meta.ActiveImage = p.req.Image
	if p.meta.Maintenance {
		p.meta.Status = state.StatusMaintenance
	} else {
		p.meta.Status = state.StatusRunning
	}
	if err := tx.SaveMeta(p.meta); err != nil {
		return "state", err
	}
	if len(p.req.ManifestRaw) > 0 {
		if err := tx.SaveManifest(p.req.ManifestRaw); err != nil {
			return "state", err
		}
		if _, err := tx.SaveRelease(state.ReleaseSnapshot{
			Image:      p.req.Image,
			LocalImage: p.req.LocalImage,
			ImageUID:   p.req.ImageUID,
			ImageGID:   p.req.ImageGID,
			GitSHA:     p.req.GitSHA,
		}, p.req.ManifestRaw, state.DefaultReleaseRetention); err != nil {
			return "state", err
		}
	}
	return "", nil
}

func (e *Engine) convergePostCommit(ctx context.Context, p *deployPlan, ev *telemetry.DeployEvent) (string, error) {
	// 1. Drain and delete old blue-green web slot (reboot safety).
	if p.strat == manifest.StrategyBlueGreen && !p.firstDeploy && p.oldSlot != p.targetSlot {
		settle := e.CutoverDelay
		if settle == 0 {
			settle = 500 * time.Millisecond
		}
		if settle > 0 {
			timer := time.NewTimer(settle)
			select {
			case <-ctx.Done():
				timer.Stop()
				return "drain", ctx.Err()
			case <-timer.C:
			}
		}
		drainStart := time.Now()
		oldSvc := quadlet.WebServiceName(p.m.App, p.oldSlot)
		if _, err := e.Runner.Run(ctx, p.sd.SystemctlCmd("stop", oldSvc)); err != nil {
			ev.DrainMS = time.Since(drainStart).Milliseconds()
			return "drain", fmt.Errorf("drain/stop old slot %s: %w", oldSvc, err)
		}
		if err := quadlet.RemoveUnit(p.sd.UnitDir, quadlet.WebUnitFile(p.m.App, p.oldSlot)); err != nil {
			ev.DrainMS = time.Since(drainStart).Milliseconds()
			return "drain", fmt.Errorf("remove old slot unit: %w", err)
		}
		if _, err := e.Runner.Run(ctx, p.sd.SystemctlCmd("daemon-reload")); err != nil {
			ev.DrainMS = time.Since(drainStart).Milliseconds()
			return "drain", fmt.Errorf("post-drain daemon-reload: %w", err)
		}
		_, _ = e.Runner.Run(ctx, p.sd.SystemctlCmd("reset-failed", oldSvc))
		ev.DrainMS = time.Since(drainStart).Milliseconds()
	}

	// 2. Sync full desired units (including workers and cron), and stop/disable any units
	// that were removed from sublet.toml so removed workers/addons/cron never linger.
	existingBefore, _ := quadlet.ListAppUnits(p.sd.UnitDir, p.m.App)
	for _, oldFile := range existingBefore {
		if _, stillWanted := p.fullUnits[oldFile]; stillWanted {
			continue
		}
		if unitName, isTimer, ok := quadlet.SystemdUnitFromFile(oldFile); ok {
			if isTimer {
				_, _ = e.Runner.Run(ctx, p.sd.SystemctlCmd("disable", "--now", unitName))
			} else {
				_, _ = e.Runner.Run(ctx, p.sd.SystemctlCmd("stop", unitName))
			}
		}
	}
	removed, err := quadlet.SyncUnits(p.sd.UnitDir, p.m.App, p.fullUnits, nil)
	if err != nil {
		return "quadlet", fmt.Errorf("sync final quadlets: %w", err)
	}
	if len(p.m.Workers) > 0 || len(p.m.Cron) > 0 || len(removed) > 0 {
		if _, err := e.Runner.Run(ctx, p.sd.SystemctlCmd("daemon-reload")); err != nil {
			return "daemon_reload", fmt.Errorf("post-cutover daemon-reload: %w", err)
		}
	}

	// 3. Restart workers and enable cron timers after web cutover.
	for _, name := range slices.Sorted(maps.Keys(p.m.Workers)) {
		if _, err := e.Runner.Run(ctx, p.sd.SystemctlCmd("restart", quadlet.WorkerServiceName(p.m.App, name))); err != nil {
			return "workers", fmt.Errorf("restart worker %q: %w", name, err)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(p.m.Cron)) {
		if _, err := e.Runner.Run(ctx, p.sd.SystemctlCmd("enable", "--now", quadlet.CronTimerName(p.m.App, name))); err != nil {
			return "cron", fmt.Errorf("enable cron timer %q: %w", name, err)
		}
	}

	// 4. Prune superseded secret versions after old slot drain.
	if e.Secrets != nil {
		pruned, err := e.Secrets.PruneUnused(ctx, p.meta)
		if err != nil {
			return "secrets", fmt.Errorf("prune superseded secrets: %w", err)
		}
		ev.SecretsPruned = len(pruned)
	}
	return "", nil
}

func (e *Engine) cleanupFailedSlot(ctx context.Context, sd backend.SystemdTarget, app string, slot state.Slot) error {
	_, stopErr := e.Runner.Run(ctx, sd.SystemctlCmd("stop", quadlet.WebServiceName(app, slot)))
	rmErr := quadlet.RemoveUnit(sd.UnitDir, quadlet.WebUnitFile(app, slot))
	_, reloadErr := e.Runner.Run(ctx, sd.SystemctlCmd("daemon-reload"))
	return errors.Join(stopErr, rmErr, reloadErr)
}

func (e *Engine) ensureVolumes(ctx context.Context, tx *state.AppTx, m *manifest.Manifest, meta *state.Meta, imgUID, imgGID int) error {
	// Identify volumes used by web/workers/cron vs addon-only volumes so addon volumes
	// never inherit the web image's UID/GID.
	appVols := make(map[string]struct{})
	for _, vm := range m.Web.ParsedVolumes {
		appVols[vm.Name] = struct{}{}
	}
	for _, wk := range m.Workers {
		for _, vm := range wk.ParsedVolumes {
			appVols[vm.Name] = struct{}{}
		}
	}
	for _, c := range m.Cron {
		for _, vm := range c.ParsedVolumes {
			appVols[vm.Name] = struct{}{}
		}
	}
	addonVolImage := make(map[string]string)
	for _, name := range slices.Sorted(maps.Keys(m.Addons)) {
		addon := m.Addons[name]
		for _, vm := range addon.ParsedVolumes {
			if _, sharedWithApp := appVols[vm.Name]; !sharedWithApp {
				if _, seen := addonVolImage[vm.Name]; !seen {
					addonVolImage[vm.Name] = addon.Image
				}
			}
		}
	}

	type uidgid struct{ uid, gid int }
	inspectedAddons := make(map[string]uidgid)

	for _, vm := range m.AllUniqueVolumes() {
		hostPath, created, err := tx.EnsureVolumeDir(vm.Name)
		if err != nil {
			return err
		}
		explicitOwner := vm.UID != nil || vm.GID != nil
		if !created && !explicitOwner {
			continue
		}

		uid, gid := imgUID, imgGID
		if addonImg, isAddonOnly := addonVolImage[vm.Name]; isAddonOnly {
			if vm.UID == nil || vm.GID == nil {
				cached, ok := inspectedAddons[addonImg]
				if !ok {
					if u, g, err := build.InspectImageUser(ctx, e.Backend, e.Runner, addonImg); err == nil {
						cached = uidgid{uid: u, gid: g}
					}
					inspectedAddons[addonImg] = cached
				}
				uid, gid = cached.uid, cached.gid
			} else {
				uid, gid = 0, 0
			}
		}
		if vm.UID != nil {
			uid = *vm.UID
		}
		if vm.GID != nil {
			gid = *vm.GID
		}
		if err := e.Backend.ChownVolume(ctx, hostPath, uid, gid, meta.UIDOffset); err != nil {
			return err
		}
	}
	return nil
}

func (e *Engine) oneOffContainerArgs(m *manifest.Manifest, meta *state.Meta, image, volDir string, interactive bool, cmdArgs []string) []string {
	uidMap := fmt.Sprintf("0:%d:%d", meta.UIDOffset, backend.UIDSliceSize)
	networkArg := e.Backend.PodmanNetworkArg(m.App, m.IsMultiContainer())

	args := []string{"run", "--rm"}
	if interactive {
		args = append(args, "-it")
	}
	args = append(args,
		"--uidmap", uidMap,
		"--gidmap", uidMap,
		"--security-opt", "no-new-privileges",
		"--network", networkArg,
	)
	for _, k := range slices.Sorted(maps.Keys(m.Env)) {
		args = append(args, "-e", k+"="+m.Env[k])
	}
	for _, k := range slices.Sorted(maps.Keys(meta.ActiveSecrets)) {
		args = append(args, "--secret", fmt.Sprintf("%s,type=env,target=%s", meta.ActiveSecrets[k], k))
	}
	for _, v := range m.Web.ParsedVolumes {
		args = append(args, "-v", filepath.Join(volDir, v.Name)+":"+v.Target)
	}
	args = append(args, image)
	args = append(args, cmdArgs...)
	return args
}

func (e *Engine) runReleaseHook(ctx context.Context, m *manifest.Manifest, meta *state.Meta, image, volDir string) error {
	args := e.oneOffContainerArgs(m, meta, image, volDir, false, []string{"sh", "-c", m.Deploy.Release})
	if _, err := e.Runner.Run(ctx, backend.Cmd{
		Name: "podman",
		Args: args,
		Env:  e.Backend.Systemd().Env,
	}); err != nil {
		return fmt.Errorf("deploy.release failed: %w", err)
	}
	return nil
}

func (e *Engine) waitHealthy(ctx context.Context, port int, healthPath string, timeout time.Duration) (int, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, timeout, fmt.Errorf("timed out after %s waiting for %s", timeout, healthPath))
	defer cancel()

	client := e.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 2 * time.Second}
	}
	poll := cmp.Or(e.PollInterval, 250*time.Millisecond)
	urlFn := e.HealthURLFunc
	if urlFn == nil {
		urlFn = func(p int, path string) string {
			return fmt.Sprintf("http://127.0.0.1:%d%s", p, path)
		}
	}
	targetURL := urlFn(port, healthPath)

	var lastErr error
	attempts := 0
	ticker := time.NewTicker(poll)
	defer ticker.Stop()

	for {
		attempts++
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
		if err != nil {
			return attempts, err
		}
		resp, err := client.Do(req)
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode >= 200 && resp.StatusCode < 400 {
				return attempts, nil
			}
			lastErr = fmt.Errorf("HTTP %d from %s", resp.StatusCode, targetURL)
		} else {
			lastErr = err
		}

		select {
		case <-ctx.Done():
			return attempts, fmt.Errorf("%w (last probe: %v)", context.Cause(ctx), lastErr)
		case <-ticker.C:
		}
	}
}

// DescribeCmd returns a concise string for test diagnostics.
func DescribeCmd(c backend.Cmd) string {
	return c.Name + " " + strings.Join(c.Args, " ")
}
