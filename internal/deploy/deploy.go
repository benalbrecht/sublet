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
	ActiveSlot string
	ActivePort int
	Strategy   manifest.Strategy
	Event      telemetry.DeployEvent
}

// Engine reconciles Quadlets, Traefik routes, secrets, and systemd lifecycle for deploys.
type Engine struct {
	Store         *state.Store
	Traefik       *traefik.Writer
	Telemetry     *telemetry.Store
	Backend       backend.Backend
	Runner        backend.Runner
	Secrets       *secrets.Manager
	HTTPClient    *http.Client
	PollInterval  time.Duration
	CutoverDelay  time.Duration // wait after writing Traefik YAML before stopping old blue/green slot (default 500ms; negative disables)
	HealthURLFunc func(port int, healthPath string) string
}

// Deploy executes a locked, atomic blue/green or recreate deployment.
func (e *Engine) Deploy(ctx context.Context, req Request) (res *Result, retErr error) {
	started := time.Now()
	ev := telemetry.DeployEvent{
		Timestamp:       started.UTC(),
		Event:           cmp.Or(req.EventName, telemetry.EventDeploy),
		DeployID:        req.DeployID,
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

	m := req.Manifest
	if m == nil {
		var err error
		m, err = manifest.Parse(req.ManifestRaw)
		if err != nil {
			return fail("manifest", err)
		}
	}
	ev.App = m.App
	if req.Image == "" {
		return fail("validate", fmt.Errorf("deploy %q: image is required", m.App))
	}

	meta, _, err := e.Store.EnsureApp(m.App, e.Backend.UIDOffsetForApp)
	if err != nil {
		return fail("state", err)
	}
	lock, err := e.Store.LockApp(m.App)
	if err != nil {
		return fail("lock", err)
	}
	defer func() { _ = lock.Unlock() }()

	// Reload meta under the per-app lock to observe latest slot/secrets.
	meta, err = e.Store.LoadMeta(m.App)
	if err != nil {
		return fail("state", err)
	}

	if err := e.ensureVolumes(ctx, m, meta, req.ImageUID, req.ImageGID); err != nil {
		return fail("volumes", err)
	}

	strat := m.EffectiveStrategy()
	ev.Strategy = string(strat)
	firstDeploy := meta.ActiveImage == ""
	oldSlot := meta.ActiveSlot
	targetSlot := state.SlotBlue
	targetPort := meta.PortA

	if !firstDeploy {
		ev.SlotFrom = oldSlot
	}
	if strat == manifest.StrategyBlueGreen && !firstDeploy {
		targetSlot, targetPort = meta.InactiveSlot()
	} else if !firstDeploy {
		targetSlot = meta.ActiveSlot
		targetPort = meta.ActivePort()
	}
	ev.SlotTo = targetSlot

	var logDir string
	if e.Telemetry != nil {
		logDir, err = e.Telemetry.AppLogDir(m.App)
		if err != nil {
			return fail("telemetry", err)
		}
		for _, logFile := range quadlet.LogFiles(m, targetSlot) {
			if _, err := e.Telemetry.EnsureAppLogFile(m.App, logFile); err != nil {
				return fail("telemetry", err)
			}
		}
	}

	volDir := filepath.Join(e.Store.BaseDir(), "apps", m.App, "volumes")
	units, err := quadlet.RenderApp(quadlet.RenderOptions{
		Manifest:   m,
		Meta:       meta,
		Backend:    e.Backend,
		Image:      req.Image,
		LocalImage: req.LocalImage,
		Slot:       targetSlot,
		HostPort:   targetPort,
		VolumeDir:  volDir,
		LogDir:     logDir,
	})
	if err != nil {
		return fail("quadlet", err)
	}

	preserve := map[string]struct{}{}
	if strat == manifest.StrategyBlueGreen && !firstDeploy {
		preserve[quadlet.WebUnitFile(m.App, oldSlot)] = struct{}{}
	}

	sd := e.Backend.Systemd()
	if _, err := quadlet.SyncUnits(sd.UnitDir, m.App, units, preserve); err != nil {
		return fail("quadlet", fmt.Errorf("sync quadlets: %w", err))
	}
	reloadStart := time.Now()
	if _, err := e.Runner.Run(ctx, sd.SystemctlCmd("daemon-reload")); err != nil {
		ev.DaemonReloadMS = time.Since(reloadStart).Milliseconds()
		return fail("daemon_reload", fmt.Errorf("systemd daemon-reload: %w", err))
	}
	ev.DaemonReloadMS = time.Since(reloadStart).Milliseconds()

	for _, name := range slices.Sorted(maps.Keys(m.Addons)) {
		if _, err := e.Runner.Run(ctx, sd.SystemctlCmd("start", quadlet.AddonServiceName(m.App, name))); err != nil {
			if firstDeploy || strat == manifest.StrategyBlueGreen {
				_ = e.cleanupFailedSlot(ctx, sd, m.App, targetSlot)
			}
			return fail("addons", fmt.Errorf("start addon %q: %w", name, err))
		}
	}

	if m.Deploy.Release != "" {
		relStart := time.Now()
		if err := e.runReleaseHook(ctx, m, meta, req.Image, volDir); err != nil {
			ev.ReleaseHookMS = time.Since(relStart).Milliseconds()
			if firstDeploy || strat == manifest.StrategyBlueGreen {
				_ = e.cleanupFailedSlot(ctx, sd, m.App, targetSlot)
			}
			return fail("release_hook", err)
		}
		ev.ReleaseHookMS = time.Since(relStart).Milliseconds()
	}

	var maxBody int64
	if m.Ingress.MaxBodySize != "" {
		maxBody, err = manifest.ParseByteSize(m.Ingress.MaxBodySize)
		if err != nil {
			if firstDeploy || strat == manifest.StrategyBlueGreen {
				_ = e.cleanupFailedSlot(ctx, sd, m.App, targetSlot)
			}
			return fail("manifest", err)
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

	switch strat {
	case manifest.StrategyBlueGreen:
		if stage, err := e.cutoverBlueGreen(ctx, m, meta, sd, targetSlot, targetPort, oldSlot, firstDeploy, routeCfg, &ev); err != nil {
			return fail(stage, err)
		}
	case manifest.StrategyRecreate:
		if stage, err := e.cutoverRecreate(ctx, m, sd, targetSlot, targetPort, firstDeploy, routeCfg, &ev); err != nil {
			return fail(stage, err)
		}
	default:
		return fail("validate", fmt.Errorf("unsupported strategy %q", strat))
	}

	// Restart workers and enable cron timers after web cutover.
	for _, name := range slices.Sorted(maps.Keys(m.Workers)) {
		if _, err := e.Runner.Run(ctx, sd.SystemctlCmd("restart", quadlet.WorkerServiceName(m.App, name))); err != nil {
			return fail("workers", fmt.Errorf("restart worker %q: %w", name, err))
		}
	}
	for _, name := range slices.Sorted(maps.Keys(m.Cron)) {
		if _, err := e.Runner.Run(ctx, sd.SystemctlCmd("enable", "--now", quadlet.CronTimerName(m.App, name))); err != nil {
			return fail("cron", fmt.Errorf("enable cron timer %q: %w", name, err))
		}
	}

	if e.Secrets != nil {
		pruned, err := e.Secrets.PruneUnused(ctx, meta)
		if err != nil {
			return fail("secrets", fmt.Errorf("prune superseded secrets: %w", err))
		}
		ev.SecretsPruned = len(pruned)
	}

	meta.ActiveSlot = targetSlot
	meta.ActiveImage = req.Image
	if err := e.Store.SaveMeta(meta); err != nil {
		return fail("state", err)
	}
	if len(req.ManifestRaw) > 0 {
		if err := e.Store.SaveManifest(m.App, req.ManifestRaw); err != nil {
			return fail("state", err)
		}
		if _, err := e.Store.SaveRelease(m.App, state.ReleaseSnapshot{
			Image:      req.Image,
			LocalImage: req.LocalImage,
			ImageUID:   req.ImageUID,
			ImageGID:   req.ImageGID,
			GitSHA:     req.GitSHA,
		}, req.ManifestRaw, state.DefaultReleaseRetention); err != nil {
			return fail("state", err)
		}
	}

	return &Result{
		App:        m.App,
		ActiveSlot: targetSlot,
		ActivePort: targetPort,
		Strategy:   strat,
	}, nil
}

func (e *Engine) cutoverBlueGreen(
	ctx context.Context,
	m *manifest.Manifest,
	_ *state.Meta,
	sd backend.SystemdTarget,
	targetSlot string,
	targetPort int,
	oldSlot string,
	firstDeploy bool,
	routeCfg traefik.RouteConfig,
	ev *telemetry.DeployEvent,
) (string, error) {
	targetSvc := quadlet.WebServiceName(m.App, targetSlot)
	if _, err := e.Runner.Run(ctx, sd.SystemctlCmd("start", targetSvc)); err != nil {
		_ = e.cleanupFailedSlot(ctx, sd, m.App, targetSlot)
		return "start", fmt.Errorf("start %s: %w", targetSvc, err)
	}

	hcStart := time.Now()
	attempts, err := e.waitHealthy(ctx, targetPort, m.Web.Healthcheck, m.DeployTimeoutDuration())
	ev.HealthcheckMS = time.Since(hcStart).Milliseconds()
	ev.HealthcheckAttempts = attempts
	if err != nil {
		_ = e.cleanupFailedSlot(ctx, sd, m.App, targetSlot)
		return "healthcheck", fmt.Errorf("healthcheck failed for %s (previous slot untouched): %w", targetSvc, err)
	}

	if err := e.Traefik.WriteApp(routeCfg); err != nil {
		_ = e.cleanupFailedSlot(ctx, sd, m.App, targetSlot)
		return "traefik", fmt.Errorf("write traefik route: %w", err)
	}

	if !firstDeploy && oldSlot != targetSlot {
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
		oldSvc := quadlet.WebServiceName(m.App, oldSlot)
		if _, err := e.Runner.Run(ctx, sd.SystemctlCmd("stop", oldSvc)); err != nil {
			ev.DrainMS = time.Since(drainStart).Milliseconds()
			return "drain", fmt.Errorf("drain/stop old slot %s: %w", oldSvc, err)
		}
		// Remove old slot Quadlet so a host reboot never starts both blue and green.
		if err := quadlet.RemoveUnit(sd.UnitDir, quadlet.WebUnitFile(m.App, oldSlot)); err != nil {
			ev.DrainMS = time.Since(drainStart).Milliseconds()
			return "drain", fmt.Errorf("remove old slot unit: %w", err)
		}
		if _, err := e.Runner.Run(ctx, sd.SystemctlCmd("daemon-reload")); err != nil {
			ev.DrainMS = time.Since(drainStart).Milliseconds()
			return "drain", fmt.Errorf("post-drain daemon-reload: %w", err)
		}
		_, _ = e.Runner.Run(ctx, sd.SystemctlCmd("reset-failed", oldSvc))
		ev.DrainMS = time.Since(drainStart).Milliseconds()
	}
	return "", nil
}

func (e *Engine) cutoverRecreate(
	ctx context.Context,
	m *manifest.Manifest,
	sd backend.SystemdTarget,
	slot string,
	port int,
	firstDeploy bool,
	routeCfg traefik.RouteConfig,
	ev *telemetry.DeployEvent,
) (string, error) {
	// Ensure retry middleware is active before bouncing the single SQLite-safe slot.
	if err := e.Traefik.WriteApp(routeCfg); err != nil {
		if firstDeploy {
			_ = e.cleanupFailedSlot(ctx, sd, m.App, slot)
		}
		return "traefik", fmt.Errorf("write traefik route (retry): %w", err)
	}
	svc := quadlet.WebServiceName(m.App, slot)
	if !firstDeploy {
		drainStart := time.Now()
		if _, err := e.Runner.Run(ctx, sd.SystemctlCmd("stop", svc)); err != nil {
			ev.DrainMS = time.Since(drainStart).Milliseconds()
			return "drain", fmt.Errorf("stop %s: %w", svc, err)
		}
		ev.DrainMS = time.Since(drainStart).Milliseconds()
	}
	if _, err := e.Runner.Run(ctx, sd.SystemctlCmd("start", svc)); err != nil {
		if firstDeploy {
			_ = e.Traefik.RemoveApp(m.App)
			_ = e.cleanupFailedSlot(ctx, sd, m.App, slot)
		}
		return "start", fmt.Errorf("start %s: %w", svc, err)
	}
	hcStart := time.Now()
	attempts, err := e.waitHealthy(ctx, port, m.Web.Healthcheck, m.DeployTimeoutDuration())
	ev.HealthcheckMS = time.Since(hcStart).Milliseconds()
	ev.HealthcheckAttempts = attempts
	if err != nil {
		if firstDeploy {
			_ = e.Traefik.RemoveApp(m.App)
			_ = e.cleanupFailedSlot(ctx, sd, m.App, slot)
		}
		return "healthcheck", fmt.Errorf("healthcheck failed after recreate for %s: %w", svc, err)
	}
	return "", nil
}

func (e *Engine) cleanupFailedSlot(ctx context.Context, sd backend.SystemdTarget, app, slot string) error {
	_, stopErr := e.Runner.Run(ctx, sd.SystemctlCmd("stop", quadlet.WebServiceName(app, slot)))
	rmErr := quadlet.RemoveUnit(sd.UnitDir, quadlet.WebUnitFile(app, slot))
	_, reloadErr := e.Runner.Run(ctx, sd.SystemctlCmd("daemon-reload"))
	return errors.Join(stopErr, rmErr, reloadErr)
}

func (e *Engine) ensureVolumes(ctx context.Context, m *manifest.Manifest, meta *state.Meta, imgUID, imgGID int) error {
	for _, vm := range m.AllUniqueVolumes() {
		hostPath, created, err := e.Store.EnsureVolumeDir(m.App, vm.Name)
		if err != nil {
			return err
		}
		if !created {
			continue
		}
		uid := imgUID
		gid := imgGID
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

func (e *Engine) runReleaseHook(ctx context.Context, m *manifest.Manifest, meta *state.Meta, image, volDir string) error {
	uidMap := fmt.Sprintf("0:%d:%d", meta.UIDOffset, backend.UIDSliceSize)
	networkArg := "pasta:--no-map-gw"
	if m.IsMultiContainer() {
		networkArg = "app-" + m.App + "-net"
	}
	args := []string{
		"run", "--rm",
		"--uidmap", uidMap,
		"--gidmap", uidMap,
		"--security-opt", "no-new-privileges",
		"--network", networkArg,
	}
	for _, k := range slices.Sorted(maps.Keys(m.Env)) {
		args = append(args, "-e", k+"="+m.Env[k])
	}
	for _, k := range slices.Sorted(maps.Keys(meta.ActiveSecrets)) {
		args = append(args, "--secret", fmt.Sprintf("%s,type=env,target=%s", meta.ActiveSecrets[k], k))
	}
	for _, v := range m.Web.ParsedVolumes {
		args = append(args, "-v", filepath.Join(volDir, v.Name)+":"+v.Target)
	}
	args = append(args, image, "sh", "-c", m.Deploy.Release)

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
