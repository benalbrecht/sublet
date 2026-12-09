package deploy

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/benalbrecht/sublet/internal/atomicfile"
	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/quadlet"
	"github.com/benalbrecht/sublet/internal/state"
	"github.com/benalbrecht/sublet/internal/telemetry"
	"github.com/benalbrecht/sublet/internal/validate"
)

// RemoveResult reports the machine-readable write-site disposition of Engine.RemoveWithResult.
type RemoveResult struct {
	App                 string `json:"app"`
	PurgeData           bool   `json:"purge_data,omitzero"`
	PurgeAdmitted       bool   `json:"purge_admitted,omitzero"`
	RecoveredAbsent     bool   `json:"recovered_absent,omitzero"`
	DomainsCleared      bool   `json:"domains_cleared,omitzero"`
	AppDeleted          bool   `json:"app_deleted,omitzero"`
	DurabilityUncertain bool   `json:"durability_uncertain,omitzero"`
	Error               string `json:"error,omitempty"`
}

// Remove stops and removes an app's Quadlet units, Traefik route, versioned secrets,
// and global domain ownership. When purgeData is true, /var/lib/sublet/apps/<app>
// (including persistent volumes) is also deleted via two-phase StatusPurging + FinalizePurge.
func (e *Engine) Remove(ctx context.Context, app string, purgeData bool) error {
	_, err := e.RemoveWithResult(ctx, app, purgeData)
	return err
}

// RemoveWithResult behaves like Remove and returns the exact write-site disposition,
// including when a trailing write (such as uidmap.json) fails after deletion.
func (e *Engine) RemoveWithResult(ctx context.Context, app string, purgeData bool) (RemoveResult, error) {
	res := RemoveResult{App: app, PurgeData: purgeData}
	started := time.Now()
	if err := validate.AppName(app); err != nil {
		return res, err
	}

	ev := telemetry.DeployEvent{
		Timestamp: started.UTC(),
		Event:     telemetry.EventRemove,
		App:       app,
		Result:    "ok",
		PurgeData: purgeData,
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

	sd := e.Backend.Systemd()
	if purgeData {
		return e.removePurge(ctx, sd, app, &ev, fail)
	}

	var (
		authDomains []string
		domChanged  bool
	)
	err := e.Store.WithExistingApp(app, func(tx *state.AppTx) error {
		return e.removePlainLocked(ctx, sd, app, tx, &ev, fail)
	})
	if err == nil {
		authDomains, domChanged, err = syncAppDomainsWithRetry(ctx, e.Store, app, "")
		if err == nil || errors.Is(err, atomicfile.ErrDirSync) {
			res.DomainsCleared = len(authDomains) == 0
			res.DurabilityUncertain = errors.Is(err, atomicfile.ErrDirSync)
		}
	}
	if err != nil {
		if ev.ErrorStage == "" {
			return res, fail("state", err)
		}
		return res, err
	}

	// Suppress OnDomainsChanged if a concurrent redeploy superseded this plain rm
	// (authDomains non-empty and unchanged by our sync).
	if e.OnDomainsChanged != nil && (domChanged || len(authDomains) == 0) {
		e.OnDomainsChanged(ctx, app, authDomains)
	}
	return res, nil
}

// removePurge runs a unified, lock-safe purge flow across healthy, missing-meta, and
// corrupt-meta apps:
//  1. Under app.lock ONLY (never acquiring .alloc.lock), probe local/runtime state and run
//     disk-only teardownRuntime, secret pruning, volume unshare removal, and telemetry cleanup.
//  2. Outside app.lock, run FinalizeOrRecoverPurgeDetailed (.alloc.lock -> app.lock) to delete
//     apps/<app>, clear .alloc.state domains, and refresh uidmap.json.
func (e *Engine) removePurge(ctx context.Context, sd backend.SystemdTarget, app string, ev *telemetry.DeployEvent, fail func(string, error) error) (RemoveResult, error) {
	res := RemoveResult{App: app, PurgeData: true}
	hasLocalState := false
	lockErr := e.Store.WithAppLock(app, func(tx *state.AppTx, metaErr error) error {
		return e.removePurgeLocked(ctx, sd, app, tx, metaErr, &res, ev, &hasLocalState, fail)
	})
	if lockErr != nil {
		if ev.ErrorStage == "" {
			return res, fail("state", lockErr)
		}
		return res, lockErr
	}

	fin, err := e.Store.FinalizeOrRecoverPurgeDetailed(app)
	res.RecoveredAbsent = fin.RecoveredAbsent
	res.DomainsCleared = fin.DomainsCleared
	res.AppDeleted = fin.AppDeleted
	if errors.Is(err, atomicfile.ErrDirSync) {
		res.DurabilityUncertain = true
	}
	if err != nil {
		return res, fail("state", err)
	}
	if !hasLocalState && !fin.Cleaned {
		return res, fail("state", fmt.Errorf("app %q: %w", app, state.ErrAppNotFound))
	}
	if e.OnDomainsChanged != nil {
		e.OnDomainsChanged(ctx, app, nil)
	}
	return res, nil
}

func (e *Engine) removePlainLocked(ctx context.Context, sd backend.SystemdTarget, app string, tx *state.AppTx, ev *telemetry.DeployEvent, fail func(string, error) error) error {
	meta := tx.Meta()
	ev.SlotFrom = string(meta.ActiveSlot)
	ev.Image = meta.ActiveImage

	if err := e.teardownRuntime(ctx, sd, app, true); err != nil {
		return fail("stop", err)
	}

	// Commit removal to meta.toml BEFORE deleting Podman secrets so a crash or
	// SaveMeta error can never leave meta.toml referencing already-pruned secrets.
	meta.ActiveSecrets = map[string]string{}
	meta.SecretUpdated = map[string]string{}
	meta.ActiveImage = ""
	if err := meta.Apply(state.EventRemove); err != nil {
		return fail("state", err)
	}
	if err := tx.SaveMeta(meta); err != nil {
		return fail("state", err)
	}
	if e.Secrets != nil {
		pruned, err := e.Secrets.PruneUnused(ctx, meta)
		if err != nil {
			return fail("secrets", fmt.Errorf("prune app secrets: %w", err))
		}
		ev.SecretsPruned = len(pruned)
	}
	return nil
}

func (e *Engine) removePurgeLocked(ctx context.Context, sd backend.SystemdTarget, app string, tx *state.AppTx, metaErr error, res *RemoveResult, ev *telemetry.DeployEvent, hasLocalState *bool, fail func(string, error) error) error {
	hasLocal, probeErr := e.hasLocalAppStateLocked(ctx, sd, app, tx, metaErr)
	if probeErr != nil {
		return fail("state", probeErr)
	}
	*hasLocalState = hasLocal
	if !hasLocal {
		return nil
	}
	if tx != nil {
		meta := tx.Meta()
		ev.SlotFrom = string(meta.ActiveSlot)
		ev.Image = meta.ActiveImage
		if err := meta.Apply(state.EventPurgeBegin); err != nil {
			return fail("state", err)
		}
		if err := tx.SaveMeta(meta); err != nil {
			if errors.Is(err, atomicfile.ErrDirSync) {
				res.PurgeAdmitted = true
				res.DurabilityUncertain = true
			}
			return fail("state", err)
		}
		res.PurgeAdmitted = true
	}
	if err := e.teardownRuntime(ctx, sd, app, true); err != nil {
		return fail("stop", err)
	}
	if e.Secrets != nil {
		pruned, err := e.Secrets.PruneUnused(ctx, &state.Meta{App: app})
		if err != nil {
			return fail("secrets", fmt.Errorf("prune app secrets: %w", err))
		}
		ev.SecretsPruned = len(pruned)
	}
	volDir := filepath.Join(e.Store.BaseDir(), "apps", app, "volumes")
	if err := e.Backend.PurgeVolumeDir(ctx, volDir); err != nil {
		return fail("state", err)
	}
	if e.Telemetry != nil {
		if err := e.Telemetry.RemoveApp(app); err != nil {
			return fail("state", err)
		}
	}
	return nil
}

// hasLocalAppStateLocked checks only local/runtime state (never .alloc.state) while
// holding app.lock, preserving strict .alloc.lock -> app.lock ordering.
func (e *Engine) hasLocalAppStateLocked(ctx context.Context, sd backend.SystemdTarget, app string, tx *state.AppTx, metaErr error) (bool, error) {
	if tx != nil || (metaErr != nil && !errors.Is(metaErr, os.ErrNotExist)) {
		return true, nil
	}
	if exists, err := e.Store.AppDirExists(app); err != nil || exists {
		return exists, err
	}
	if units, err := quadlet.ListTargetUnits(sd, app); err != nil || len(units) > 0 {
		return len(units) > 0, err
	}
	if e.Traefik != nil {
		if _, exists, err := e.Traefik.ReadDomains(app); err != nil || exists {
			return exists, err
		}
	}
	if e.Telemetry != nil {
		if exists, err := e.Telemetry.AppLogDirExists(app); err != nil || exists {
			return exists, err
		}
	}
	if e.Secrets != nil {
		if exists, err := e.Secrets.HasAppSecrets(ctx, app); err != nil || exists {
			return exists, err
		}
	}
	if e.Backend != nil && e.Runner != nil {
		cmdCtx, cancel := context.WithTimeout(ctx, defaultCmdTimeout)
		res, err := e.Runner.Run(cmdCtx, e.Backend.ListAppContainersCmd(app))
		cancel()
		if err != nil {
			return false, fmt.Errorf("list containers for %q: %w", app, err)
		}
		if strings.TrimSpace(res.Stdout) != "" {
			return true, nil
		}
	}
	return false, nil
}
