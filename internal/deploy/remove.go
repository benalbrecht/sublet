package deploy

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/quadlet"
	"github.com/benalbrecht/sublet/internal/state"
	"github.com/benalbrecht/sublet/internal/telemetry"
	"github.com/benalbrecht/sublet/internal/validate"
)

// Remove stops and removes an app's Quadlet units, Traefik route, and versioned secrets.
// When purgeData is true, /var/lib/sublet/apps/<app> (including persistent volumes) is also deleted.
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

	teardown := func(tx *state.AppTx) error {
		meta := tx.Meta()
		ev.SlotFrom = string(meta.ActiveSlot)
		ev.Image = meta.ActiveImage

		if purgeData {
			if err := meta.Apply(state.EventPurgeBegin); err != nil {
				return fail("state", err)
			}
			if err := tx.SaveMeta(meta); err != nil {
				return fail("state", err)
			}
		}

		if e.Traefik != nil {
			if err := e.Traefik.RemoveApp(app); err != nil {
				return fail("traefik", fmt.Errorf("remove traefik route: %w", err))
			}
		}

		sd := e.Backend.Systemd()
		if err := e.stopExistingAppUnits(ctx, sd, app); err != nil {
			return fail("stop", err)
		}
		if _, err := quadlet.SyncTargetUnits(sd, app, map[string]string{}, nil); err != nil {
			return fail("quadlet", fmt.Errorf("remove quadlet units: %w", err))
		}
		if err := e.runCmd(ctx, defaultCmdTimeout, sd.SystemctlCmd("daemon-reload")); err != nil {
			return fail("daemon_reload", fmt.Errorf("systemd daemon-reload: %w", err))
		}
		// Delete app_<app>_net Podman network on remove (kept on `stop`, removed on `rm`).
		if err := e.Backend.RemoveNetwork(ctx, app); err != nil {
			return fail("network", err)
		}

		// Prune all versioned podman secrets belonging to this app.
		meta.ActiveSecrets = map[string]string{}
		meta.SecretUpdated = map[string]string{}
		meta.ActiveImage = ""
		if !purgeData {
			if err := meta.Apply(state.EventRemove); err != nil {
				return fail("state", err)
			}
		}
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
		if purgeData {
			volDir := filepath.Join(e.Store.BaseDir(), "apps", app, "volumes")
			if err := e.Backend.PurgeVolumeDir(ctx, volDir); err != nil {
				return fail("state", err)
			}
		}
		return nil
	}

	var err error
	if purgeData {
		err = e.Store.WithAppForPurge(app, teardown)
		if err == nil {
			err = e.Store.FinalizePurge(app)
		}
	} else {
		err = e.Store.WithExistingApp(app, teardown)
	}
	if err != nil {
		if ev.ErrorStage == "" {
			return fail("state", err)
		}
		return err
	}

	if e.OnDomainsChanged != nil {
		e.OnDomainsChanged(ctx, app, nil)
	}
	return nil
}

func (e *Engine) stopExistingAppUnits(ctx context.Context, sd backend.SystemdTarget, app string) error {
	names, err := quadlet.ListTargetUnits(sd, app)
	if err != nil {
		return err
	}
	e.stopUnitFilesOrdered(ctx, sd, names)
	return nil
}

// stopUnitFilesOrdered stops timers first, then containers, then networks last so
// containers are cleanly down before any network service is stopped.
func (e *Engine) stopUnitFilesOrdered(ctx context.Context, sd backend.SystemdTarget, filenames []string) {
	var timers, containers, networks []string
	for _, name := range filenames {
		unitName, isTimer, ok := quadlet.SystemdUnitFromFile(name)
		if !ok {
			continue
		}
		switch {
		case isTimer:
			timers = append(timers, unitName)
		case strings.HasSuffix(name, ".network"):
			networks = append(networks, unitName)
		default:
			containers = append(containers, unitName)
		}
	}
	for _, u := range timers {
		_ = e.runCmd(ctx, defaultCmdTimeout, sd.SystemctlCmd("disable", "--now", u))
	}
	for _, u := range containers {
		_ = e.runCmd(ctx, defaultCmdTimeout, sd.SystemctlCmd("stop", u))
	}
	for _, u := range networks {
		_ = e.runCmd(ctx, defaultCmdTimeout, sd.SystemctlCmd("stop", u))
	}
}
