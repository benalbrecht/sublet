package deploy

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/benalbrecht/sublet/internal/quadlet"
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

	lock, err := e.Store.LockApp(app)
	if err != nil {
		return fail("lock", err)
	}
	unlocked := false
	unlock := func() {
		if !unlocked {
			_ = lock.Unlock()
			unlocked = true
		}
	}
	defer unlock()

	meta, err := e.Store.LoadMeta(app)
	if err != nil {
		return fail("state", err)
	}
	ev.SlotFrom = meta.ActiveSlot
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
	if e.Secrets != nil {
		pruned, err := e.Secrets.PruneUnused(ctx, meta)
		if err != nil {
			return fail("secrets", fmt.Errorf("prune app secrets: %w", err))
		}
		ev.SecretsPruned = len(pruned)
	}

	if purgeData {
		unlock()
		if err := e.Store.PurgeApp(app); err != nil {
			return fail("state", err)
		}
		return nil
	}

	if err := e.Store.SaveMeta(meta); err != nil {
		return fail("state", err)
	}
	return nil
}

func (e *Engine) stopExistingAppUnits(ctx context.Context, unitDir, app string) error {
	root, err := os.OpenRoot(unitDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("open unit dir %q: %w", unitDir, err)
	}
	defer root.Close()

	dirFile, err := root.Open(".")
	if err != nil {
		return err
	}
	defer dirFile.Close()
	entries, err := dirFile.ReadDir(-1)
	if err != nil {
		return err
	}

	sd := e.Backend.Systemd()
	prefix := "app-" + app + "-"
	var names []string
	for _, ent := range entries {
		if strings.HasPrefix(ent.Name(), prefix) {
			names = append(names, ent.Name())
		}
	}
	slices.Sort(names)

	for _, name := range names {
		switch {
		case strings.HasSuffix(name, ".timer"):
			_, _ = e.Runner.Run(ctx, sd.SystemctlCmd("disable", "--now", name))
		case strings.HasSuffix(name, ".container"):
			svc := strings.TrimSuffix(name, ".container") + ".service"
			_, _ = e.Runner.Run(ctx, sd.SystemctlCmd("stop", svc))
		}
	}
	return nil
}
