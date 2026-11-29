package deploy

import (
	"context"
	"fmt"
	"time"

	"github.com/benalbrecht/sublet/internal/quadlet"
	"github.com/benalbrecht/sublet/internal/state"
	"github.com/benalbrecht/sublet/internal/telemetry"
	"github.com/benalbrecht/sublet/internal/validate"
)

// Remove stops and removes an app's Quadlet units, Traefik route, and versioned secrets.
// When purgeData is true, /srv/sublet/apps/<app> (including persistent volumes) is also deleted.
func (e *Engine) Remove(ctx context.Context, app string, purgeData bool) error {
	started := time.Now()
	if err := validate.AppName(app); err != nil {
		return err
	}

	ev := telemetry.DeployEvent{
		Timestamp: started.UTC(),
		Event:     telemetry.EventRemove,
		App:       app,
		Result:    "ok",
	}
	fail := func(stage string, err error) error {
		ev.Result = "error"
		ev.ErrorStage = stage
		ev.Error = err.Error()
		return err
	}
	defer func() {
		ev.DurationMS = time.Since(started).Milliseconds()
		if e.Telemetry != nil {
			_ = e.Telemetry.RecordDeploy(ev)
		}
	}()

	err := e.Store.WithExistingApp(app, func(tx *state.AppTx) error {
		meta := tx.Meta()
		ev.SlotFrom = string(meta.ActiveSlot)
		ev.Image = meta.ActiveImage

		if e.Traefik != nil {
			if err := e.Traefik.RemoveApp(app); err != nil {
				return fail("traefik", fmt.Errorf("remove traefik route: %w", err))
			}
		}

		sd := e.Backend.Systemd()
		if err := e.stopExistingAppUnits(ctx, sd.UnitDir, app); err != nil {
			return fail("stop", err)
		}
		if _, err := quadlet.SyncUnits(sd.UnitDir, app, map[string]string{}, nil); err != nil {
			return fail("quadlet", fmt.Errorf("remove quadlet units: %w", err))
		}
		if _, err := e.Runner.Run(ctx, sd.SystemctlCmd("daemon-reload")); err != nil {
			return fail("daemon_reload", fmt.Errorf("systemd daemon-reload: %w", err))
		}

		// Prune all versioned podman secrets belonging to this app.
		meta.ActiveSecrets = map[string]string{}
		meta.SecretUpdated = map[string]string{}
		meta.ActiveImage = ""
		meta.Maintenance = false
		meta.Status = state.StatusUndeployed
		if e.Secrets != nil {
			pruned, err := e.Secrets.PruneUnused(ctx, meta)
			if err != nil {
				return fail("secrets", fmt.Errorf("prune app secrets: %w", err))
			}
			ev.SecretsPruned = len(pruned)
		}

		if err := tx.SaveMeta(meta); err != nil {
			return fail("state", err)
		}
		return nil
	})
	if err != nil {
		if ev.ErrorStage == "" {
			return fail("state", err)
		}
		return err
	}

	if purgeData {
		if err := e.Store.PurgeApp(app); err != nil {
			return fail("state", err)
		}
	}

	if e.OnDomainsChanged != nil {
		e.OnDomainsChanged(ctx, app, nil)
	}
	return nil
}

func (e *Engine) stopExistingAppUnits(ctx context.Context, unitDir, app string) error {
	names, err := quadlet.ListAppUnits(unitDir, app)
	if err != nil {
		return err
	}
	sd := e.Backend.Systemd()
	for _, name := range names {
		unitName, isTimer, ok := quadlet.SystemdUnitFromFile(name)
		if !ok {
			continue
		}
		if isTimer {
			_, _ = e.Runner.Run(ctx, sd.SystemctlCmd("disable", "--now", unitName))
		} else {
			_, _ = e.Runner.Run(ctx, sd.SystemctlCmd("stop", unitName))
		}
	}
	return nil
}
