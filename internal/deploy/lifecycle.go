package deploy

import (
	"context"
	"fmt"
	"maps"
	"slices"

	"github.com/benalbrecht/sublet/internal/manifest"
	"github.com/benalbrecht/sublet/internal/quadlet"
	"github.com/benalbrecht/sublet/internal/state"
	"github.com/benalbrecht/sublet/internal/telemetry"
	"github.com/benalbrecht/sublet/internal/traefik"
	"github.com/benalbrecht/sublet/internal/validate"
)

// Rollback restores either a specific release ID or the immediately preceding release snapshot
// atomically under the per-app exclusive flock.
func (e *Engine) Rollback(ctx context.Context, app, releaseID string) (*Result, error) {
	if err := validate.AppName(app); err != nil {
		return nil, err
	}
	var out *Result
	err := e.Store.WithExistingApp(app, func(tx *state.AppTx) error {
		var (
			snap *state.ReleaseSnapshot
			raw  []byte
			err  error
		)
		if releaseID != "" {
			snap, raw, err = tx.LoadRelease(releaseID)
		} else {
			snap, raw, err = tx.PreviousRelease()
		}
		if err != nil {
			return err
		}
		m, err := manifest.Parse(raw)
		if err != nil {
			return err
		}
		out, err = e.deployLocked(ctx, tx, m, Request{
			ManifestRaw: raw,
			Manifest:    m,
			Image:       snap.Image,
			LocalImage:  snap.LocalImage,
			ImageUID:    snap.ImageUID,
			ImageGID:    snap.ImageGID,
			GitSHA:      snap.GitSHA,
			EventName:   telemetry.EventRollback,
		})
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// SetMaintenance toggles 503 maintenance mode in Traefik without stopping running containers.
func (e *Engine) SetMaintenance(_ context.Context, app string, on bool) error {
	return e.Store.WithExistingApp(app, func(tx *state.AppTx) error {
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

		var maxBody int64
		if m.Ingress.MaxBodySize != "" {
			maxBody, err = manifest.ParseByteSize(m.Ingress.MaxBodySize)
			if err != nil {
				return err
			}
		}

		if err := e.Traefik.WriteApp(traefik.RouteConfig{
			App:          m.App,
			Slot:         meta.ActiveSlot,
			Domains:      m.Domains,
			UpstreamPort: meta.ActivePort(),
			EntryPoints:  traefik.EntryPointsForIngress(m.Ingress.InternalEgress),
			Retry:        m.EffectiveStrategy() == manifest.StrategyRecreate,
			MaxBodyBytes: maxBody,
			Maintenance:  on,
			TLS:          true,
		}); err != nil {
			return fmt.Errorf("update traefik route for maintenance=%v: %w", on, err)
		}
		if err := meta.Apply(ev); err != nil {
			return err
		}
		return tx.SaveMeta(meta)
	})
}

// Stop stops an app's running containers/timers, removes its Traefik route, and strips
// `[Install] WantedBy=default.target` from its Quadlet `.container` units so a host reboot
// or `user@<uid>.service` restart cannot resurrect the stopped app, without deleting
// Quadlet units, volumes, or secrets.
func (e *Engine) Stop(ctx context.Context, app string) error {
	return e.Store.WithExistingApp(app, func(tx *state.AppTx) error {
		meta := tx.Meta()
		if err := meta.CanTransition(state.EventStop); err != nil {
			return err
		}
		if e.Traefik != nil {
			if err := e.Traefik.RemoveApp(app); err != nil {
				return fmt.Errorf("remove traefik route: %w", err)
			}
		}
		sd := e.Backend.Systemd()
		changed, err := quadlet.SetAppAutostart(sd.UnitDir, app, false)
		if err != nil {
			return fmt.Errorf("disable app autostart: %w", err)
		}
		if changed {
			if err := e.runCmd(ctx, defaultCmdTimeout, sd.SystemctlCmd("daemon-reload")); err != nil {
				return fmt.Errorf("systemd daemon-reload: %w", err)
			}
		}
		if err := e.stopExistingAppUnits(ctx, sd, app); err != nil {
			return err
		}
		if err := meta.Apply(state.EventStop); err != nil {
			return err
		}
		return tx.SaveMeta(meta)
	})
}

// Start starts a previously stopped app's addons, active web slot, workers, and cron timers,
// waits for the web healthcheck, and restores its Traefik route.
func (e *Engine) Start(ctx context.Context, app string) error {
	return e.Store.WithExistingApp(app, func(tx *state.AppTx) error {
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
		if rawUnit, uErr := quadlet.ReadUnit(sd.UnitDir, quadlet.WebUnitFile(m.App, meta.ActiveSlot)); uErr != nil || len(rawUnit) == 0 {
			return fmt.Errorf("app %q has no active web unit (%s) on disk; redeploy a fix or run `sublet rollback %s`", app, quadlet.WebUnitFile(m.App, meta.ActiveSlot), app)
		}
		if egUnit, egErr := quadlet.ReadUnit(sd.UnitDir, quadlet.EgressUnitFile(m.App)); egErr == nil && len(egUnit) > 0 {
			if err := e.resetAndStart(ctx, sd, "start", quadlet.EgressServiceName(m.App)); err != nil {
				return fmt.Errorf("start egress sidecar: %w", err)
			}
		}
		for _, name := range slices.Sorted(maps.Keys(m.Addons)) {
			if err := e.resetAndStart(ctx, sd, "start", quadlet.AddonServiceName(m.App, name)); err != nil {
				return fmt.Errorf("start addon %q: %w", name, err)
			}
		}

		webSvc := quadlet.WebServiceName(m.App, meta.ActiveSlot)
		if err := e.resetAndStart(ctx, sd, "start", webSvc); err != nil {
			return fmt.Errorf("start %s: %w", webSvc, err)
		}
		if _, err := e.waitCandidateReady(ctx, sd, webSvc, meta.ActivePort(), m.Web.Healthcheck, m.DeployTimeoutDuration()); err != nil {
			return fmt.Errorf("healthcheck failed starting %s: %w", webSvc, err)
		}

		var maxBody int64
		if m.Ingress.MaxBodySize != "" {
			maxBody, err = manifest.ParseByteSize(m.Ingress.MaxBodySize)
			if err != nil {
				return err
			}
		}
		if err := e.Traefik.WriteApp(traefik.RouteConfig{
			App:          m.App,
			Slot:         meta.ActiveSlot,
			Domains:      m.Domains,
			UpstreamPort: meta.ActivePort(),
			EntryPoints:  traefik.EntryPointsForIngress(m.Ingress.InternalEgress),
			Retry:        m.EffectiveStrategy() == manifest.StrategyRecreate,
			MaxBodyBytes: maxBody,
			Maintenance:  meta.Maintenance,
			TLS:          true,
		}); err != nil {
			return fmt.Errorf("restore traefik route: %w", err)
		}

		// Restore `[Install] WantedBy=default.target` once the app is healthy and routed
		// so a subsequent host reboot or `user@<uid>.service` restart brings it back up.
		changed, err := quadlet.SetAppAutostart(sd.UnitDir, m.App, true)
		if err != nil {
			return fmt.Errorf("enable app autostart: %w", err)
		}
		if changed {
			if err := e.runCmd(ctx, defaultCmdTimeout, sd.SystemctlCmd("daemon-reload")); err != nil {
				return fmt.Errorf("systemd daemon-reload: %w", err)
			}
		}

		if err := meta.Apply(state.EventStart); err != nil {
			return err
		}
		if err := tx.SaveMeta(meta); err != nil {
			return err
		}

		for _, name := range slices.Sorted(maps.Keys(m.Workers)) {
			if err := e.resetAndStart(ctx, sd, "restart", quadlet.WorkerServiceName(m.App, name)); err != nil {
				return fmt.Errorf("start worker %q: %w", name, err)
			}
		}
		for _, name := range slices.Sorted(maps.Keys(m.Cron)) {
			if err := e.runCmd(ctx, defaultCmdTimeout, sd.SystemctlCmd("enable", "--now", quadlet.CronTimerName(m.App, name))); err != nil {
				return fmt.Errorf("enable cron timer %q: %w", name, err)
			}
		}
		return nil
	})
}
