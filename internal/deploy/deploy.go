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
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/build"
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
	EgressConfigPath      string                                       // optional host egress.toml path (empty disables; CLI sets egress.DefaultConfigPath)
	EgressSocketDir       string                                       // optional override for host UDS directory
	EgressRootfsDir       string                                       // optional override for sidecar empty rootfs
	EgressSubletBin       string                                       // optional override for static sublet binary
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

// deployPlan captures all immutable inputs and staged artifacts for a single locked deploy transition.
type deployPlan struct {
	req            Request
	m              *manifest.Manifest
	meta           *state.Meta
	sd             backend.SystemdTarget
	strat          manifest.Strategy
	prior          priorState
	oldSlot        state.Slot
	targetSlot     state.Slot
	targetPort     int
	volDir         string
	routeCfg       traefik.RouteConfig
	egressSpec     *egress.AppSidecarSpec
	egressChanged  bool
	candidateUnits map[string]string
	stagedUnits    map[string]string // subset of candidateUnits actually written to disk so far
	fullUnits      map[string]string
	prevUnits      map[string]string // full on-disk unit snapshot captured before Phase 2 for transactional rollback
	prevRoute      []byte            // saved before pre-bounce retry write in recreate mode for auto_rollback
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
	if err := e.Backend.Preflight(ctx); err != nil {
		e.recordEarlyFailure(req, m.App, "preflight", err)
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
		if ce, ok := errors.AsType[*CandidateFailureError](err); ok {
			ev.Error = ce.TelemetrySummary()
		} else {
			ev.Error = err.Error()
		}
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
	if stage, err := e.commitLiveTraffic(ctx, tx, plan); err != nil {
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
	prevUnits, err := quadlet.ReadAllTargetUnits(sd, m.App)
	if err != nil {
		return nil, "quadlet", fmt.Errorf("snapshot existing units: %w", err)
	}
	var prior priorState
	if !firstDeploy {
		if prevWeb := prevUnits[quadlet.WebUnitFile(m.App, oldSlot)]; prevWeb != "" {
			if meta.EffectiveStatus() == state.StatusStopped {
				prior = priorStopped
			} else {
				prior = priorRunning
			}
		}
	}

	egFile := quadlet.EgressUnitFile(m.App)
	egChanged := egressSpec != nil && prevUnits[egFile] != candUnits[egFile]

	routeCfg := traefik.RouteConfig{
		App:          m.App,
		Slot:         targetSlot,
		Domains:      m.Domains,
		UpstreamPort: targetPort,
		EntryPoints:  traefik.EntryPointsForIngress(m.Ingress.InternalEgress),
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
		prior:          prior,
		oldSlot:        oldSlot,
		targetSlot:     targetSlot,
		targetPort:     targetPort,
		volDir:         volDir,
		routeCfg:       routeCfg,
		egressSpec:     egressSpec,
		egressChanged:  egChanged,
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
	// Pre-validate all rendered Quadlets for this app in an isolated QUADLET_UNIT_DIRS
	// dry-run before writing anything to disk or reloading systemd.
	if err := e.Backend.ValidateQuadlets(ctx, p.candidateUnits, expectedQuadletServices(p.candidateUnits)); err != nil {
		return "quadlet", err
	}

	// Write ONLY pre-cutover units safe to stage while the live app is serving traffic:
	// - blue-green / first deploy / stopped app: network, egress, addons, and candidate web slot.
	// - recreate on a live app: ONLY prereq infra units (network, egress, addons); the live
	//   web-<slot>.container stays completely untouched on disk until verifyRecreateCandidate
	//   has drained and stopped the running container.
	initialUnits := maps.Clone(p.candidateUnits)
	if p.strat == manifest.StrategyRecreate && p.prior == priorRunning {
		delete(initialUnits, quadlet.WebUnitFile(p.m.App, p.targetSlot))
	}
	p.stagedUnits = make(map[string]string, len(p.candidateUnits))

	if len(initialUnits) > 0 {
		if err := quadlet.WriteUnits(p.sd.UnitDir, p.m.App, initialUnits); err != nil {
			return "quadlet", fmt.Errorf("write candidate quadlets: %w", err)
		}
		maps.Copy(p.stagedUnits, initialUnits)

		reloadStart := time.Now()
		if err := e.runCmd(ctx, defaultCmdTimeout, p.sd.SystemctlCmd("daemon-reload")); err != nil {
			ev.DaemonReloadMS = time.Since(reloadStart).Milliseconds()
			e.rollbackPreStart(ctx, p)
			return "daemon_reload", fmt.Errorf("systemd daemon-reload: %w", err)
		}
		ev.DaemonReloadMS = time.Since(reloadStart).Milliseconds()
	}

	if p.egressSpec != nil {
		// Only restart an already-existing egress sidecar when its rendered unit actually changed;
		// unchanged sidecars use idempotent "start" so blue/green deploys never sever live egress connections.
		egAction := "start"
		if p.egressChanged && p.prevUnits[quadlet.EgressUnitFile(p.m.App)] != "" {
			egAction = "restart"
		}
		if err := e.resetAndStart(ctx, p.sd, egAction, quadlet.EgressServiceName(p.m.App)); err != nil {
			e.rollbackPreStart(ctx, p)
			return "egress", fmt.Errorf("start egress sidecar: %w", err)
		}
	}

	for _, name := range slices.Sorted(maps.Keys(p.m.Addons)) {
		if err := e.resetAndStart(ctx, p.sd, "start", quadlet.AddonServiceName(p.m.App, name)); err != nil {
			e.rollbackPreStart(ctx, p)
			return "addons", fmt.Errorf("start addon %q: %w", name, err)
		}
	}

	if !p.m.Deploy.Release.IsZero() {
		relStart := time.Now()
		if err := e.runReleaseHook(ctx, p.m, p.meta, p.req.Image, p.volDir, p.egressSpec != nil); err != nil {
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

// restoreUnitSnapshot transactionally restores the exact pre-deploy unit set on disk,
// stopping and removing any newly introduced units (candidate web slot, egress sidecar,
// network) and restarting a restored egress sidecar if Phase 2 had modified it.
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
		detachWriteErr := quadlet.WriteUnits(p.sd.UnitDir, p.m.App, modified)
		detachReloadErr := e.runCmd(ctx, defaultCmdTimeout, p.sd.SystemctlCmd("daemon-reload"))
		detachErr = errors.Join(detachWriteErr, detachReloadErr)
	}

	if len(added) > 0 {
		e.stopUnitFilesOrdered(ctx, p.sd, added)
	}

	_, syncErr := quadlet.SyncTargetUnits(p.sd, p.m.App, p.prevUnits, nil)
	reloadErr := e.runCmd(ctx, defaultCmdTimeout, p.sd.SystemctlCmd("daemon-reload"))

	var netErr error
	netFile := quadlet.NetworkUnitFile(p.m.App)
	if _, existed := p.prevUnits[netFile]; !existed {
		if _, staged := p.stagedUnits[netFile]; staged {
			netErr = e.Backend.RemoveNetwork(ctx, p.m.App)
		}
	}

	var egErr error
	egFile := quadlet.EgressUnitFile(p.m.App)
	if p.egressChanged && p.prevUnits[egFile] != "" && p.prior == priorRunning {
		egErr = e.resetAndStart(ctx, p.sd, "restart", quadlet.EgressServiceName(p.m.App))
	}
	return errors.Join(detachErr, syncErr, reloadErr, netErr, egErr)
}

func (e *Engine) rollbackPreStart(ctx context.Context, p *deployPlan) {
	_ = e.restoreUnitSnapshot(ctx, p)
}

func (e *Engine) verifyBlueGreenCandidate(ctx context.Context, p *deployPlan, ev *telemetry.DeployEvent) (string, error) {
	targetSvc := quadlet.WebServiceName(p.m.App, p.targetSlot)
	if err := e.resetAndStart(ctx, p.sd, "start", targetSvc); err != nil {
		wrapped := e.wrapCandidateFailure(ctx, p, targetSvc, fmt.Sprintf("start %s", targetSvc), err)
		_ = e.restoreUnitSnapshot(ctx, p)
		return "start", wrapped
	}

	hcStart := time.Now()
	attempts, err := e.waitCandidateReady(ctx, p.sd, targetSvc, p.targetPort, p.m.Web.Healthcheck, p.m.DeployTimeoutDuration())
	ev.HealthcheckMS = time.Since(hcStart).Milliseconds()
	ev.HealthcheckAttempts = attempts
	if err != nil {
		wrapped := e.wrapCandidateFailure(ctx, p, targetSvc, fmt.Sprintf("healthcheck failed for %s (previous slot untouched)", targetSvc), err)
		_ = e.restoreUnitSnapshot(ctx, p)
		return "healthcheck", wrapped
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
			e.rollbackPreStart(ctx, p)
			return "traefik", fmt.Errorf("write traefik route (retry): %w", err)
		}
		drainStart := time.Now()
		if err := e.runCmd(ctx, p.m.DrainTimeoutDuration()+15*time.Second, p.sd.SystemctlCmd("stop", svc)); err != nil {
			ev.DrainMS = time.Since(drainStart).Milliseconds()
			if len(p.prevRoute) > 0 {
				_ = e.Traefik.WriteRaw(p.m.App, p.prevRoute)
			}
			e.rollbackPreStart(ctx, p)
			return "drain", fmt.Errorf("stop %s: %w", svc, err)
		}
		ev.DrainMS = time.Since(drainStart).Milliseconds()

		// Now that the old live web container is stopped, stage and reload the new web unit.
		webFile := quadlet.WebUnitFile(p.m.App, p.targetSlot)
		if webContent, ok := p.candidateUnits[webFile]; ok {
			if err := quadlet.WriteUnits(p.sd.UnitDir, p.m.App, map[string]string{webFile: webContent}); err != nil {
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
	if err := e.resetAndStart(ctx, p.sd, "start", svc); err != nil {
		wrapped := e.wrapCandidateFailure(ctx, p, svc, fmt.Sprintf("start %s", svc), err)
		return "start", e.handleRecreateFailure(ctx, tx, p, wrapped)
	}
	hcStart := time.Now()
	attempts, err := e.waitCandidateReady(ctx, p.sd, svc, p.targetPort, p.m.Web.Healthcheck, p.m.DeployTimeoutDuration())
	ev.HealthcheckMS = time.Since(hcStart).Milliseconds()
	ev.HealthcheckAttempts = attempts
	if err != nil {
		wrapped := e.wrapCandidateFailure(ctx, p, svc, fmt.Sprintf("healthcheck failed after recreate for %s", svc), err)
		return "healthcheck", e.handleRecreateFailure(ctx, tx, p, wrapped)
	}
	return "", nil
}

func (e *Engine) handleRecreateFailure(ctx context.Context, tx *state.AppTx, p *deployPlan, cause error) error {
	switch {
	case p.prior == priorNone:
		_ = e.Traefik.RemoveApp(p.m.App)
		_ = e.restoreUnitSnapshot(ctx, p)
		return cause

	case p.m.EffectiveAutoRollback():
		svc := quadlet.WebServiceName(p.m.App, p.targetSlot)
		_ = e.runCmd(ctx, defaultCmdTimeout, p.sd.SystemctlCmd("stop", svc))
		if err := e.restoreUnitSnapshot(ctx, p); err != nil {
			return fmt.Errorf("%w (auto-rollback restore units failed: %w)", cause, err)
		}
		if p.prior == priorRunning {
			if err := e.resetAndStart(ctx, p.sd, "start", svc); err != nil {
				return fmt.Errorf("%w (auto-rollback start previous slot failed: %w)", cause, err)
			}
			if len(p.prevRoute) > 0 {
				_ = e.Traefik.WriteRaw(p.m.App, p.prevRoute)
			}
		} else {
			_ = e.Traefik.RemoveApp(p.m.App)
		}
		return fmt.Errorf("%w (auto-rolled back to previous release)", cause)

	default:
		// auto_rollback = false: enforce the full StatusFailed invariant — remove Traefik route,
		// stop all running app units (workers/cron/addons/egress/web), and remove all app Quadlets
		// so neither the broken image nor sidecars/workers/timers remain active or auto-boot on reboot.
		_ = e.Traefik.RemoveApp(p.m.App)
		_ = e.stopExistingAppUnits(ctx, p.sd, p.m.App)
		_, _ = quadlet.SyncTargetUnits(p.sd, p.m.App, map[string]string{}, nil)
		_ = e.runCmd(ctx, defaultCmdTimeout, p.sd.SystemctlCmd("daemon-reload"))
		_ = p.meta.Apply(state.EventRecreateFailNoRollback)
		_ = tx.SaveMeta(p.meta)
		return fmt.Errorf("%w (auto_rollback=false: app marked failed, all units stopped, and route removed; fix and redeploy or run `sublet rollback`)", cause)
	}
}

func (e *Engine) commitLiveTraffic(ctx context.Context, tx *state.AppTx, p *deployPlan) (string, error) {
	isBlueGreenSwap := p.strat == manifest.StrategyBlueGreen && p.prior != priorNone && p.oldSlot != p.targetSlot
	var prevRoute []byte
	if isBlueGreenSwap {
		if raw, err := e.Traefik.ReadRaw(p.m.App); err == nil {
			prevRoute = raw
		}
	}

	if err := e.Traefik.WriteApp(p.routeCfg); err != nil {
		if p.strat == manifest.StrategyBlueGreen || p.prior != priorRunning {
			_ = e.restoreUnitSnapshot(context.WithoutCancel(ctx), p)
		}
		return "traefik", fmt.Errorf("write traefik route: %w", err)
	}

	// Confirm Traefik actually activated the target slot BEFORE persisting meta.toml
	// or draining the old slot so a rejected/stalled route never causes split-brain.
	if isBlueGreenSwap {
		if err := e.waitForTraefikCutover(ctx, p.m.App, p.targetSlot); err != nil {
			if len(prevRoute) > 0 {
				_ = e.Traefik.WriteRaw(p.m.App, prevRoute)
			} else {
				_ = e.Traefik.RemoveApp(p.m.App)
			}
			_ = e.restoreUnitSnapshot(context.WithoutCancel(ctx), p)
			return "traefik", err
		}
	}

	// Persist meta.toml immediately alongside the confirmed live Traefik route so post-commit
	// errors (worker/cron/prune) can never leave meta.toml out of sync with live traffic.
	p.meta.ActiveSlot = p.targetSlot
	p.meta.ActiveImage = p.req.Image
	if err := p.meta.Apply(state.EventDeployOK); err != nil {
		return "state", err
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
	// Cutover confirmation already completed in commitLiveTraffic before meta.toml was saved.
	if p.strat == manifest.StrategyBlueGreen && p.prior != priorNone && p.oldSlot != p.targetSlot {
		drainStart := time.Now()
		oldSvc := quadlet.WebServiceName(p.m.App, p.oldSlot)
		if err := e.runCmd(ctx, p.m.DrainTimeoutDuration()+15*time.Second, p.sd.SystemctlCmd("stop", oldSvc)); err != nil {
			ev.DrainMS = time.Since(drainStart).Milliseconds()
			return "drain", fmt.Errorf("drain/stop old slot %s: %w", oldSvc, err)
		}
		if err := quadlet.RemoveUnit(p.sd.UnitDir, quadlet.WebUnitFile(p.m.App, p.oldSlot)); err != nil {
			ev.DrainMS = time.Since(drainStart).Milliseconds()
			return "drain", fmt.Errorf("remove old slot unit: %w", err)
		}
		if err := e.runCmd(ctx, defaultCmdTimeout, p.sd.SystemctlCmd("daemon-reload")); err != nil {
			ev.DrainMS = time.Since(drainStart).Milliseconds()
			return "drain", fmt.Errorf("post-drain daemon-reload: %w", err)
		}
		_ = e.runCmd(ctx, defaultCmdTimeout, p.sd.SystemctlCmd("reset-failed", oldSvc))
		ev.DrainMS = time.Since(drainStart).Milliseconds()
	}

	// 2. Sync full desired units (Quadlets in UnitDir, .timer units in TimerDir), and
	// stop/disable any units removed from sublet.toml (timers -> containers -> network last).
	existingBefore, _ := quadlet.ListTargetUnits(p.sd, p.m.App)
	var obsolete []string
	for _, oldFile := range existingBefore {
		if _, stillWanted := p.fullUnits[oldFile]; !stillWanted {
			obsolete = append(obsolete, oldFile)
		}
	}
	e.stopUnitFilesOrdered(ctx, p.sd, obsolete)
	removed, err := quadlet.SyncTargetUnits(p.sd, p.m.App, p.fullUnits, nil)
	if err != nil {
		return "quadlet", fmt.Errorf("sync final quadlets: %w", err)
	}
	if len(p.m.Workers) > 0 || len(p.m.Cron) > 0 || len(removed) > 0 {
		if err := e.runCmd(ctx, defaultCmdTimeout, p.sd.SystemctlCmd("daemon-reload")); err != nil {
			return "daemon_reload", fmt.Errorf("post-cutover daemon-reload: %w", err)
		}
	}
	// If the app downgraded from multi-container to single-container, clean up the unused Podman network.
	if slices.Contains(removed, quadlet.NetworkUnitFile(p.m.App)) {
		if err := e.Backend.RemoveNetwork(ctx, p.m.App); err != nil {
			return "network", err
		}
	}

	// 3. Restart workers and enable cron timers after web cutover.
	for _, name := range slices.Sorted(maps.Keys(p.m.Workers)) {
		if err := e.resetAndStart(ctx, p.sd, "restart", quadlet.WorkerServiceName(p.m.App, name)); err != nil {
			return "workers", fmt.Errorf("restart worker %q: %w", name, err)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(p.m.Cron)) {
		if err := e.runCmd(ctx, defaultCmdTimeout, p.sd.SystemctlCmd("enable", "--now", quadlet.CronTimerName(p.m.App, name))); err != nil {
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

func (e *Engine) waitForTraefikCutover(ctx context.Context, app string, targetSlot state.Slot) error {
	apiURL := strings.TrimSpace(e.TraefikAPIURL)
	if apiURL == "" && e.CutoverDelay >= 0 {
		apiURL = traefik.DefaultAPIURL
	}
	if apiURL != "" && !strings.EqualFold(apiURL, "off") {
		confirmed, fallback, err := e.pollTraefikRouterSlot(ctx, apiURL, app, targetSlot)
		if err != nil {
			return err
		}
		if confirmed {
			floor := e.CutoverSettleDelay
			if floor == 0 {
				floor = defaultCutoverSettleFloor
			}
			return sleepContext(ctx, floor)
		}
		if !fallback {
			return fmt.Errorf("traefik loopback API at %s did not confirm router app-%s@file for slot %s", apiURL, app, targetSlot)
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

func (e *Engine) pollTraefikRouterSlot(ctx context.Context, apiURL, app string, targetSlot state.Slot) (confirmed bool, fallback bool, err error) {
	client := e.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 1 * time.Second}
	}
	endpoint := fmt.Sprintf("%s/api/http/routers/app-%s@file", strings.TrimRight(apiURL, "/"), app)
	wantService := fmt.Sprintf("app-%s-%s", app, targetSlot)

	poll := 25 * time.Millisecond
	if e.PollInterval > 0 && e.PollInterval < poll {
		poll = e.PollInterval
	}
	confirmLimit := cmp.Or(e.CutoverConfirmTimeout, defaultCutoverConfirmLimit)
	deadline := time.Now().Add(confirmLimit)
	ticker := time.NewTicker(poll)
	defer ticker.Stop()

	for {
		st, probeErr := probeTraefikRouterOnce(ctx, client, endpoint, app, wantService)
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
			return false, false, fmt.Errorf("traefik loopback API at %s did not activate router app-%s@file -> %s within %s (previous slot preserved)", apiURL, app, wantService, confirmLimit)
		}
		select {
		case <-ctx.Done():
			return false, false, ctx.Err()
		case <-ticker.C:
		}
	}
}

func probeTraefikRouterOnce(ctx context.Context, client *http.Client, endpoint, app, wantService string) (routerProbeState, error) {
	type routerResp struct {
		Service string   `json:"service"`
		Status  string   `json:"status"`
		Error   []string `json:"error"`
	}

	reqCtx, cancel := context.WithTimeout(ctx, 1*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return routerFallback, nil //nolint:nilerr // malformed API URL degrades to CutoverDelay
	}
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return routerPending, ctx.Err()
		}
		// Loopback API not configured or unreachable: fall back to fixed CutoverDelay.
		return routerFallback, nil
	}
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, 16*1024))
	_ = resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return routerPending, nil
	}
	if resp.StatusCode != http.StatusOK {
		return routerFallback, nil
	}
	if readErr != nil {
		return routerPending, nil
	}

	var rr routerResp
	if json.Unmarshal(body, &rr) != nil {
		return routerPending, nil
	}
	if rr.Status == "enabled" && rr.Service == wantService && len(rr.Error) == 0 {
		return routerConfirmed, nil
	}
	if rr.Status == "disabled" || rr.Status == "warning" || len(rr.Error) > 0 {
		detail := cmp.Or(strings.Join(rr.Error, "; "), "status="+rr.Status)
		return routerPending, fmt.Errorf("traefik rejected router app-%s@file (%s); previous slot preserved", app, detail)
	}
	return routerPending, nil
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

type imageUIDGID struct{ uid, gid int }

// addonOnlyVolumeImages maps volume names used exclusively by addons (never web/workers/cron)
// to their owning addon's image so addon volumes never inherit the web image's UID/GID.
func addonOnlyVolumeImages(m *manifest.Manifest) map[string]string {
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
			if _, sharedWithApp := appVols[vm.Name]; sharedWithApp {
				continue
			}
			if _, seen := addonVolImage[vm.Name]; !seen {
				addonVolImage[vm.Name] = addon.Image
			}
		}
	}
	return addonVolImage
}

func (e *Engine) resolveVolumeOwner(ctx context.Context, vm manifest.VolumeMount, imgUID, imgGID int, addonVolImage map[string]string, inspectedAddons map[string]imageUIDGID) (int, int) {
	uid, gid := imgUID, imgGID
	if addonImg, isAddonOnly := addonVolImage[vm.Name]; isAddonOnly {
		if vm.UID == nil || vm.GID == nil {
			cached, ok := inspectedAddons[addonImg]
			if !ok {
				if u, g, err := build.InspectImageUser(ctx, e.Backend, e.Runner, addonImg); err == nil {
					cached = imageUIDGID{uid: u, gid: g}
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
	return uid, gid
}

func (e *Engine) ensureVolumes(ctx context.Context, tx *state.AppTx, m *manifest.Manifest, meta *state.Meta, imgUID, imgGID int) error {
	addonVolImage := addonOnlyVolumeImages(m)
	inspectedAddons := make(map[string]imageUIDGID)

	for _, vm := range m.AllUniqueVolumes() {
		hostPath, created, err := tx.EnsureVolumeDir(vm.Name)
		if err != nil {
			return err
		}
		if !created && vm.UID == nil && vm.GID == nil {
			continue
		}
		uid, gid := e.resolveVolumeOwner(ctx, vm, imgUID, imgGID, addonVolImage, inspectedAddons)
		if err := e.Backend.ChownVolume(ctx, hostPath, uid, gid, meta.UIDOffset); err != nil {
			return err
		}
	}
	return nil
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

func (e *Engine) oneOffContainerArgs(m *manifest.Manifest, meta *state.Meta, image, volDir string, interactive, hasEgress bool, cmdArgs []string) []string {
	uidMap := fmt.Sprintf("0:%d:%d", meta.UIDOffset, backend.UIDSliceSize)
	networkArg := e.Backend.PodmanNetworkArg(m.App, m.IsMultiContainer() || hasEgress)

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

func (e *Engine) runReleaseHook(ctx context.Context, m *manifest.Manifest, meta *state.Meta, image, volDir string, hasEgress bool) error {
	timeout := m.DeployTimeoutDuration()
	hookCtx, cancel := context.WithTimeoutCause(ctx, timeout, fmt.Errorf("deploy.release timed out after %s", timeout))
	defer cancel()

	var nonce [4]byte
	_, _ = rand.Read(nonce[:])
	ctrName := fmt.Sprintf("app_%s_release_%s", m.App, hex.EncodeToString(nonce[:]))

	baseArgs := e.oneOffContainerArgs(m, meta, image, volDir, false, hasEgress, m.Deploy.Release.ExecArgv())
	// Insert --name and --entrypoint "" right after `run --rm` so ENTRYPOINT images don't
	// swallow `sh -c` and timed-out hooks can be force-removed cleanly.
	args := make([]string, 0, len(baseArgs)+4)
	args = append(args, baseArgs[:2]...)
	args = append(args, "--name", ctrName, "--entrypoint", "")
	args = append(args, baseArgs[2:]...)

	cmd := e.Backend.ReleaseRunCmd(m.App, ctrName, m.IsMultiContainer() || hasEgress, m.Resources.Memory, m.Resources.CPU, args)
	if _, err := e.Runner.Run(hookCtx, cmd); err != nil {
		if hookCtx.Err() != nil {
			cleanCtx, cleanCancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cleanCancel()
			_, _ = e.Runner.Run(cleanCtx, backend.Cmd{
				Name: "podman",
				Args: []string{"rm", "-f", ctrName},
				Env:  e.Backend.Systemd().Env,
			})
			return fmt.Errorf("deploy.release failed: %w", context.Cause(hookCtx))
		}
		return fmt.Errorf("deploy.release failed: %w", err)
	}
	return nil
}

// DescribeCmd returns a concise string for test diagnostics.
func DescribeCmd(c backend.Cmd) string {
	return c.Name + " " + strings.Join(c.Args, " ")
}
