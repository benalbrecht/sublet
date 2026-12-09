package deploy

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/egress"
	"github.com/benalbrecht/sublet/internal/manifest"
	"github.com/benalbrecht/sublet/internal/o11y"
	"github.com/benalbrecht/sublet/internal/quadlet"
	"github.com/benalbrecht/sublet/internal/state"
	"github.com/benalbrecht/sublet/internal/telemetry"
	"github.com/benalbrecht/sublet/internal/validate"
)

func (e *Engine) checkImplicitStrategyFlip(tx *state.AppTx, m *manifest.Manifest, req Request, strat manifest.Strategy) error {
	if req.EventName != "" && req.EventName != telemetry.EventDeploy {
		return nil
	}
	if m.Deploy.StrategyExplicit || strat != manifest.StrategyRecreate {
		return nil
	}
	activeID := tx.Meta().ActiveReleaseID
	if activeID == "" {
		return nil
	}
	_, prevRaw, err := tx.LoadRelease(activeID)
	if err != nil {
		return fmt.Errorf("load active release %q manifest to verify deploy strategy: %w", activeID, err)
	}
	prevManifest, err := manifest.Parse(prevRaw)
	if err != nil {
		return fmt.Errorf("parse active release %q manifest to verify deploy strategy: %w", activeID, err)
	}
	if prevManifest.EffectiveStrategy() == manifest.StrategyBlueGreen {
		return fmt.Errorf(
			"app %q was last deployed with strategy=%q, but adding web volumes changes the default strategy to %q; set strategy = %q or strategy = %q explicitly under [deploy] in sublet.toml",
			m.App, manifest.StrategyBlueGreen, manifest.StrategyRecreate, manifest.StrategyRecreate, manifest.StrategyBlueGreen,
		)
	}
	return nil
}

func (e *Engine) prepareDeploy(ctx context.Context, tx *state.AppTx, m *manifest.Manifest, req Request, ev *telemetry.DeployEvent) (*deployPlan, string, error) {
	meta := tx.Meta()
	strat := m.EffectiveStrategy()
	ev.Strategy = string(strat)
	if err := e.checkImplicitStrategyFlip(tx, m, req, strat); err != nil {
		return nil, "validate", err
	}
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

	if err := m.ValidateAllSecretRefs(meta.ActiveSecrets); err != nil {
		return nil, "secrets", err
	}
	var secretWarnings []string
	if unused := m.UnreferencedActiveSecrets(meta.ActiveSecrets); len(unused) > 0 {
		secretWarnings = append(secretWarnings, fmt.Sprintf(
			"active secret(s) not referenced by any ${secret:KEY} in sublet.toml (not injected): %s",
			strings.Join(unused, ", "),
		))
	}

	deployedFiles, err := resolveDeployFiles(tx, m, req)
	if err != nil {
		return nil, "files", err
	}

	volRes, err := e.ensureVolumes(ctx, tx, m, meta, req, strat, prior)
	if err != nil {
		return nil, "volumes", err
	}

	targetSlot := state.SlotBlue
	if !firstDeploy {
		ev.SlotFrom = string(oldSlot)
		if strat == manifest.StrategyBlueGreen {
			targetSlot = oldSlot.Other()
		} else {
			targetSlot = oldSlot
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

	routeCfg, err := desiredRoute(m, meta, targetSlot, meta.Maintenance)
	if err != nil {
		return nil, "manifest", err
	}

	if m.HasTelemetry() {
		if err := e.checkO11yReady(); err != nil {
			return nil, "o11y", err
		}
	}

	renderOpts, err := e.buildRenderOptions(renderOptionsInput{
		Manifest:      m,
		Meta:          meta,
		Slot:          targetSlot,
		Image:         req.Image,
		LocalImage:    req.LocalImage,
		DeployedFiles: deployedFiles,
		LogDir:        logDir,
		EgressSpec:    egressSpec,
	})
	if err != nil {
		return nil, "ports", err
	}
	volDir := renderOpts.VolumeDir
	configDir := renderOpts.ConfigDir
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
		targetPorts:    renderOpts.HostPorts,
		volDir:         volDir,
		configDir:      configDir,
		deployedFiles:  deployedFiles,
		volumeOwners:   volRes.owners,
		pendingChowns:  volRes.pending,
		warnings:       append(secretWarnings, volRes.warnings...),
		routeCfg:       routeCfg,
		egressSpec:     egressSpec,
		egressChanged:  egChanged,
		o11yChanged:    o11yChanged,
		candidateUnits: candUnits,
		fullUnits:      fullUnits,
		prevUnits:      prevUnits,
	}, "", nil
}

func resolveDeployFiles(tx *state.AppTx, m *manifest.Manifest, req Request) (map[string]string, error) {
	if !m.HasFiles() {
		if len(req.Files) > 0 {
			return nil, fmt.Errorf("files: unexpected file payloads provided for manifest without files")
		}
		return nil, nil
	}
	if len(req.DeployedFiles) > 0 {
		for _, src := range m.AllUniqueFileSources() {
			hash, ok := req.DeployedFiles[src]
			if !ok || !validate.IsSHA256Hex(hash) {
				return nil, fmt.Errorf("files: release snapshot is missing valid hash for %q", src)
			}
		}
		if err := tx.VerifyConfigFiles(req.DeployedFiles); err != nil {
			return nil, err
		}
		return maps.Clone(req.DeployedFiles), nil
	}
	if err := manifest.ValidateFilePayloads(m, req.Files); err != nil {
		return nil, err
	}
	return tx.WriteConfigFiles(req.Files)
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
		if err := e.daemonReload(ctx, p.sd); err != nil {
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

	addonStartAt := time.Now()
	if stage, err := e.startStageInfraUnits(ctx, p, displaced); err != nil {
		e.rollbackStagedUnits(ctx, p)
		return stage, err
	}
	if err := e.waitForAddonHealthchecks(ctx, p.sd, p.m, addonStartAt); err != nil {
		e.rollbackStagedUnits(ctx, p)
		return "addons", err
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
		detachReloadErr := e.daemonReload(ctx, p.sd)
		detachErr = errors.Join(detachWriteErr, detachReloadErr)
	}

	toStop := unitsToStopOnRestore(p, added)
	var stopErr error
	if len(toStop) > 0 {
		_, stopErr = e.stopUnitFilesOrdered(ctx, p.sd, toStop, defaultCmdTimeout)
	}
	e.restoreDeferredChowns(ctx, p)

	_, syncErr := quadlet.SyncTargetUnits(p.sd, p.m.App, p.prevUnits, nil)
	reloadErr := e.daemonReload(ctx, p.sd)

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
	webEnv, _ := m.RoleEnvAndSecrets("web", "")
	webSecrets, err := m.ResolveRoleSecrets("web", "", meta.ActiveSecrets)
	if err != nil {
		return fmt.Errorf("deploy.release secrets: %w", err)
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
		Env:            webEnv,
		Secrets:        webSecrets,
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
