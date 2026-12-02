package deploy

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"github.com/benalbrecht/sublet/internal/state"
	"github.com/benalbrecht/sublet/internal/telemetry"
	"github.com/benalbrecht/sublet/internal/validate"
)

// Remove stops and removes an app's Quadlet units, Traefik route, versioned secrets,
// and global domain ownership. When purgeData is true, /var/lib/sublet/apps/<app>
// (including persistent volumes) is also deleted via two-phase StatusPurging + FinalizePurge.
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

		sd := e.Backend.Systemd()
		if err := e.teardownRuntime(ctx, sd, app, true); err != nil {
			return fail("stop", err)
		}

		// Prune all versioned secrets belonging to this app.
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

	var (
		err         error
		authDomains []string
	)
	if purgeData {
		err = e.Store.WithAppForPurge(app, teardown)
		if err == nil {
			err = e.Store.FinalizePurge(app)
		} else if errors.Is(err, state.ErrAppNotFound) {
			cleaned, recErr := e.Store.RecoverPurge(app)
			if recErr != nil && !errors.Is(recErr, state.ErrNotPurging) {
				return fail("state", recErr)
			}
			if recErr == nil && cleaned && e.OnDomainsChanged != nil {
				e.OnDomainsChanged(ctx, app, nil)
			}
			return fail("state", err)
		}
	} else {
		err = e.Store.WithExistingApp(app, teardown)
		if err == nil {
			authDomains, err = syncAppDomainsWithRetry(ctx, e.Store, app, "")
		}
	}
	if err != nil {
		if ev.ErrorStage == "" {
			return fail("state", err)
		}
		return err
	}

	if e.OnDomainsChanged != nil {
		e.OnDomainsChanged(ctx, app, authDomains)
	}
	return nil
}
