package deploy

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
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
)

// PostCommitWarningError is returned when live traffic and meta.toml committed
// successfully, but one or more post-commit convergence steps (old-slot drain,
// worker/cron sync, obsolete unit cleanup, domain registry commit, or secret
// pruning) failed. Stop, Start, and SetMaintenance also return it when SaveMeta
// fails with atomicfile.ErrDirSync: the rename is already visible, and
// Result.MetaDurabilityUncertain is set. Callers must surface both the committed
// state in Result and the warning error.
type PostCommitWarningError struct {
	Op     string // optional operation name (defaults to "deploy")
	Result *Result
	Stage  string
	Err    error
}

func (e *PostCommitWarningError) Error() string {
	if e == nil {
		return ""
	}
	stage := cmp.Or(e.Stage, "convergence")
	if e.Op != "" && e.Op != "deploy" {
		if e.Result != nil && e.Result.App != "" {
			return fmt.Sprintf("%s committed state for %s, but post-commit %s failed: %v", e.Op, e.Result.App, stage, e.Err)
		}
		return fmt.Sprintf("%s committed state, but post-commit %s failed: %v", e.Op, stage, e.Err)
	}
	if e.Result != nil && e.Result.App != "" {
		return fmt.Sprintf("deploy committed live traffic for %s (slot=%s ports=%s), but post-commit %s failed: %v",
			e.Result.App, e.Result.ActiveSlot, FormatPortMap(e.Result.ActivePorts), stage, e.Err)
	}
	return fmt.Sprintf("deploy committed live traffic, but post-commit %s failed: %v", stage, e.Err)
}

func (e *PostCommitWarningError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// committedMetaWarning reports a lifecycle SaveMeta whose rename is already visible
// while directory fsync failed.
func committedMetaWarning(op, app string, meta *state.Meta, err error) *PostCommitWarningError {
	return &PostCommitWarningError{
		Op:    op,
		Stage: "state",
		Result: &Result{
			App:                     app,
			ActiveSlot:              meta.ActiveSlot,
			ActivePorts:             meta.ActivePorts(),
			MetaDurabilityUncertain: true,
		},
		Err: fmt.Errorf("commit meta.toml durability uncertain: %w", err),
	}
}

// FormatPortMap renders containerPort -> hostPort mappings deterministically (e.g. "9000->18002, 9001->18004").
func FormatPortMap(ports map[int]int) string {
	if len(ports) == 0 {
		return "-"
	}
	parts := make([]string, 0, len(ports))
	for _, cp := range slices.Sorted(maps.Keys(ports)) {
		parts = append(parts, fmt.Sprintf("%d->%d", cp, ports[cp]))
	}
	return strings.Join(parts, ", ")
}

func hostPortsForSlot(m *manifest.Manifest, meta *state.Meta, slot state.Slot) (map[int]int, error) {
	want := m.ContainerPorts()
	if len(want) == 0 {
		return nil, fmt.Errorf("app %q manifest has no container ports", m.App)
	}
	out := make(map[int]int, len(want))
	for _, cp := range want {
		hp, ok := meta.PortFor(slot, cp)
		if !ok {
			return nil, fmt.Errorf("app %q missing allocated loopback port pair for container port %d", m.App, cp)
		}
		out[cp] = hp
	}
	return out, nil
}

// waitWebReady polls the web container's configured healthcheck endpoint for slot.
func (e *Engine) waitWebReady(ctx context.Context, sd backend.SystemdTarget, m *manifest.Manifest, meta *state.Meta, slot state.Slot, oomBaseline uint64) (int, error) {
	hcPort := m.EffectiveHealthcheckPort()
	hostPort, ok := meta.PortFor(slot, hcPort)
	if !ok {
		return 0, fmt.Errorf("app %q missing allocated loopback port for healthcheck port %d", m.App, hcPort)
	}
	return e.waitCandidateReady(ctx, sd, candidateReadySpec{
		targetSvc:     quadlet.WebServiceName(m.App, slot),
		port:          hostPort,
		healthPath:    m.Web.Healthcheck,
		allowRedirect: m.Web.HealthcheckAllowsRedirect(),
		timeout:       m.DeployTimeoutDuration(),
		oomBaseline:   oomBaseline,
	})
}

// desiredRoute constructs the canonical Traefik RouteConfig for an app slot.
// Shared across Deploy, Start, Reconcile, and SetMaintenance.
func desiredRoute(m *manifest.Manifest, meta *state.Meta, slot state.Slot, maintenance bool) (traefik.RouteConfig, error) {
	routes := make([]traefik.Route, len(m.Routes))
	for i, r := range m.Routes {
		hostPort, ok := meta.PortFor(slot, r.Port)
		if !ok {
			return traefik.RouteConfig{}, fmt.Errorf("app %q missing allocated loopback port pair for route %d container port %d", m.App, i, r.Port)
		}
		var maxBody int64
		if r.MaxBodySize != "" {
			var err error
			maxBody, err = manifest.ParseByteSize(r.MaxBodySize)
			if err != nil {
				return traefik.RouteConfig{}, err
			}
		}
		routes[i] = traefik.Route{
			Domains:      r.Domains,
			UpstreamPort: hostPort,
			EntryPoints:  traefik.EntryPointsForVisibility(string(r.Visibility)),
			MaxBodyBytes: maxBody,
		}
	}
	return traefik.RouteConfig{
		App:         m.App,
		Slot:        slot,
		Routes:      routes,
		Retry:       m.EffectiveStrategy() == manifest.StrategyRecreate,
		Maintenance: maintenance,
		TLS:         true,
	}, nil
}

type renderOptionsInput struct {
	Manifest      *manifest.Manifest
	Meta          *state.Meta
	Slot          state.Slot
	Image         string
	LocalImage    bool
	DeployedFiles map[string]string
	LogDir        string
	EgressSpec    *egress.AppSidecarSpec
}

func renderMetaForRelease(meta *state.Meta, snap *state.ReleaseSnapshot) *state.Meta {
	renderMeta := meta.Clone()
	renderMeta.ActiveSecrets = maps.Clone(snap.DeployedSecrets)
	if renderMeta.ActiveSecrets == nil {
		renderMeta.ActiveSecrets = map[string]string{}
	}
	return renderMeta
}

func (e *Engine) buildRenderOptions(in renderOptionsInput) (quadlet.RenderOptions, error) {
	hostPorts, err := hostPortsForSlot(in.Manifest, in.Meta, in.Slot)
	if err != nil {
		return quadlet.RenderOptions{}, err
	}
	app := in.Manifest.App
	return quadlet.RenderOptions{
		Manifest:        in.Manifest,
		Meta:            in.Meta,
		Backend:         e.Backend,
		Image:           in.Image,
		LocalImage:      in.LocalImage,
		Slot:            in.Slot,
		HostPorts:       hostPorts,
		VolumeDir:       filepath.Join(e.Store.BaseDir(), "apps", app, "volumes"),
		ConfigDir:       filepath.Join(e.Store.BaseDir(), "apps", app, "configs"),
		DeployedFiles:   in.DeployedFiles,
		LogDir:          in.LogDir,
		EgressSpec:      in.EgressSpec,
		EgressSocketDir: e.EgressSocketDir,
		EgressRootfsDir: e.EgressRootfsDir,
		EgressSubletBin: e.EgressSubletBin,
		O11ySocketDir:   e.O11ySocketDir,
	}, nil
}

func pruneRemovedMetaPorts(meta *state.Meta, keepPorts []int) bool {
	if meta == nil || len(meta.Ports) == 0 {
		return false
	}
	keep := make(map[string]struct{}, len(keepPorts))
	for _, p := range keepPorts {
		keep[strconv.Itoa(p)] = struct{}{}
	}
	changed := false
	for k := range meta.Ports {
		if _, ok := keep[k]; !ok {
			delete(meta.Ports, k)
			changed = true
		}
	}
	return changed
}

// ensureAppNetwork repairs Podman Quadlet `RemainAfterExit=yes` drift where
// `app_<app>_net` vanished from Podman storage while `app_<app>_net-network.service`
// still reports `active (exited)`. It also returns the set of systemd service units
// for app whose running container is still attached to a displaced rootless-netns
// after a Podman network namespace split-brain, so callers can restart them into
// the live rootless-netns.
func (e *Engine) ensureAppNetwork(ctx context.Context, sd backend.SystemdTarget, app string, hasNetwork bool) (map[string]bool, error) {
	if !hasNetwork {
		return nil, nil
	}
	if err := e.Backend.HealNetworkDNS(ctx); err != nil {
		return nil, fmt.Errorf("heal network DNS for %q: %w", app, err)
	}
	exists, err := e.Backend.NetworkExists(ctx, app)
	if err != nil {
		return nil, fmt.Errorf("check app network for %q: %w", app, err)
	}
	if !exists {
		if err := e.resetAndStart(ctx, sd, "restart", quadlet.NetworkServiceName(app)); err != nil {
			return nil, fmt.Errorf("recreate missing app network for %q: %w", app, err)
		}
	}
	displacedSlice, err := e.Backend.DisplacedAppUnits(ctx, app)
	if err != nil {
		return nil, fmt.Errorf("check displaced containers for %q: %w", app, err)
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

// startWorkersAndCron starts or restarts the given workers and enables/starts cron timers.
func (e *Engine) startWorkersAndCron(ctx context.Context, sd backend.SystemdTarget, app string, workers, crons []string, workerAction string) error {
	sortedWorkers := slices.Clone(workers)
	slices.Sort(sortedWorkers)
	for _, name := range sortedWorkers {
		if err := e.resetAndStart(ctx, sd, workerAction, quadlet.WorkerServiceName(app, name)); err != nil {
			return fmt.Errorf("%s worker %q: %w", workerAction, name, err)
		}
	}
	sortedCrons := slices.Clone(crons)
	slices.Sort(sortedCrons)
	for _, name := range sortedCrons {
		if err := e.runSystemctlWithReexecRetry(ctx, defaultCmdTimeout, sd.SystemctlCmd("enable", "--now", quadlet.CronTimerName(app, name))); err != nil {
			return fmt.Errorf("enable cron timer %q: %w", name, err)
		}
	}
	return nil
}

// stopUnitFilesOrdered stops unit files in strict order: timers (`disable --now`),
// then containers (`stop`), then networks (`stop`). It ignores only unit-not-found
// errors (never user-bus or live stop failures) and returns the exact filenames
// whose stop failed so callers never delete a unit file that is still running.
func (e *Engine) stopUnitFilesOrdered(ctx context.Context, sd backend.SystemdTarget, filenames []string, timeout time.Duration) (failed []string, err error) {
	type target struct {
		file string
		unit string
	}
	var timers, containers, networks []target
	for _, name := range filenames {
		unitName, isTimer, ok := quadlet.SystemdUnitFromFile(name)
		if !ok {
			continue
		}
		t := target{file: name, unit: unitName}
		switch {
		case isTimer:
			timers = append(timers, t)
		case strings.HasSuffix(name, ".network"):
			networks = append(networks, t)
		default:
			containers = append(containers, t)
		}
	}

	stopTimeout := cmp.Or(timeout, defaultCmdTimeout)
	var errs []error
	runOne := func(t target, cmd backend.Cmd) {
		if runErr := e.runSystemctlWithReexecRetry(ctx, stopTimeout, cmd); runErr != nil {
			if backend.IsUnitNotFoundError(runErr) {
				return
			}
			failed = append(failed, t.file)
			errs = append(errs, fmt.Errorf("stop %s: %w", t.unit, runErr))
		}
	}
	for _, t := range timers {
		runOne(t, sd.SystemctlCmd("disable", "--now", t.unit))
	}
	for _, t := range containers {
		beforeFailed := len(failed)
		runOne(t, sd.SystemctlCmd("stop", t.unit))
		// Clean up any container left behind after stop (e.g. Exited (-1) after TimeoutStopSec
		// SIGKILLs conmon). ForceRemoveContainerCmd uses `--ignore` so already-absent containers
		// exit 0 while wedged containers or storage errors fail closed.
		if len(failed) == beforeFailed && e.Backend != nil && e.Runner != nil {
			if base, ok := strings.CutSuffix(t.file, ".container"); ok {
				if rmErr := e.runCmd(ctx, stopTimeout, e.Backend.ForceRemoveContainerCmd("systemd-"+base)); rmErr != nil {
					failed = append(failed, t.file)
					errs = append(errs, fmt.Errorf("remove container systemd-%s: %w", base, rmErr))
				}
			}
		}
	}
	for _, t := range networks {
		runOne(t, sd.SystemctlCmd("stop", t.unit))
	}
	return failed, errors.Join(errs...)
}

// teardownRuntime performs disk-only runtime teardown without parsing sublet.toml or egress.toml.
// When deleteUnits is false (Stop), it strips autostart [Install] lines, reloads systemd, and stops
// all on-disk units. When deleteUnits is true (Remove and auto_rollback=false failure), it stops all
// on-disk units first and aborts before deleting unit files or removing the Podman network if any
// live stop fails.
func (e *Engine) teardownRuntime(ctx context.Context, sd backend.SystemdTarget, app string, deleteUnits bool) error {
	if e.Traefik != nil {
		if err := e.Traefik.RemoveApp(app); err != nil {
			return fmt.Errorf("remove traefik route: %w", err)
		}
	}
	if !deleteUnits {
		if _, err := quadlet.DisableAppAutostart(sd.UnitDir, app); err != nil {
			return fmt.Errorf("disable app autostart: %w", err)
		}
		if err := e.daemonReload(ctx, sd); err != nil {
			return fmt.Errorf("systemd daemon-reload: %w", err)
		}
	}

	names, err := quadlet.ListTargetUnits(sd, app)
	if err != nil {
		return err
	}
	if _, err := e.stopUnitFilesOrdered(ctx, sd, names, defaultCmdTimeout); err != nil {
		return err
	}
	var resetUnits []string
	for _, name := range names {
		if unitName, _, ok := quadlet.SystemdUnitFromFile(name); ok {
			resetUnits = append(resetUnits, unitName)
		}
	}
	if len(resetUnits) > 0 {
		_ = e.runCmd(ctx, defaultCmdTimeout, sd.SystemctlCmd(append([]string{"reset-failed"}, resetUnits...)...))
	}
	if !deleteUnits {
		return nil
	}

	if err := e.sweepOrphanAppContainers(ctx, app); err != nil {
		return err
	}

	if _, err := quadlet.SyncTargetUnits(sd, app, map[string]string{}, nil); err != nil {
		return fmt.Errorf("remove quadlet units: %w", err)
	}
	if err := e.daemonReload(ctx, sd); err != nil {
		return fmt.Errorf("systemd daemon-reload: %w", err)
	}
	if err := e.Backend.RemoveNetwork(ctx, app); err != nil {
		return err
	}
	return nil
}

// sweepOrphanAppContainers finds and force-removes any containers belonging to app whose
// Quadlet unit files were already deleted (or stranded one-off release containers).
func (e *Engine) sweepOrphanAppContainers(ctx context.Context, app string) error {
	if e.Backend == nil || e.Runner == nil {
		return nil
	}
	cmdCtx, cancel := context.WithTimeout(ctx, defaultCmdTimeout)
	res, err := e.Runner.Run(cmdCtx, e.Backend.ListAppContainersCmd(app))
	cancel()
	if err != nil {
		return fmt.Errorf("list containers for %q: %w", app, err)
	}
	var errs []error
	for line := range strings.SplitSeq(res.Stdout, "\n") {
		name := strings.TrimSpace(line)
		if name == "" {
			continue
		}
		if !strings.HasPrefix(name, "systemd-app_"+app+"_") && !strings.HasPrefix(name, "app_"+app+"_") {
			continue
		}
		if rmErr := e.runCmd(ctx, defaultCmdTimeout, e.Backend.ForceRemoveContainerCmd(name)); rmErr != nil {
			errs = append(errs, fmt.Errorf("remove orphan container %s: %w", name, rmErr))
		}
	}
	return errors.Join(errs...)
}

// recreatePreHookUnits returns all on-disk web, worker, and cron (.timer and .container)
// filenames that must be stopped before running `deploy.release` in recreate mode.
func recreatePreHookUnits(prevUnits map[string]string) []string {
	var out []string
	for name := range prevUnits {
		u, ok := quadlet.ParseUnitFile(name)
		if !ok {
			continue
		}
		switch u.Role {
		case "web", "worker", "cron":
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

// workerAndCronNamesFromUnits derives sorted worker and cron job names from an on-disk unit map.
func workerAndCronNamesFromUnits(units map[string]string) (workers, crons []string) {
	cronSet := map[string]struct{}{}
	for name := range units {
		u, ok := quadlet.ParseUnitFile(name)
		if !ok {
			continue
		}
		switch u.Role {
		case "worker":
			if u.Name != "" {
				workers = append(workers, u.Name)
			}
		case "cron":
			if u.Name != "" && strings.HasSuffix(name, ".timer") {
				cronSet[u.Name] = struct{}{}
			}
		}
	}
	slices.Sort(workers)
	crons = slices.Sorted(maps.Keys(cronSet))
	return workers, crons
}
