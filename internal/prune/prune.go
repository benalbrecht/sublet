package prune

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/benalbrecht/sublet/internal/atomicfile"
	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/build"
	"github.com/benalbrecht/sublet/internal/quadlet"
	"github.com/benalbrecht/sublet/internal/secrets"
	"github.com/benalbrecht/sublet/internal/state"
)

const (
	// DefaultKeepRollbackTags matches state.DefaultReleaseRetention so every snapshot in releases/
	// has a retained local OCI image available for rollback.
	DefaultKeepRollbackTags = state.DefaultReleaseRetention
	DefaultMaxStageAge      = time.Hour
	// DefaultImageGraceWindow protects brand-new images pulled by a concurrent in-flight deploy
	// from being removed before the deploy commits meta.toml.
	DefaultImageGraceWindow = 10 * time.Minute
	subletRepoPrefix        = "localhost/sublet-"
)

// Report summarizes resources reclaimed by a builder or runtime prune pass.
type Report struct {
	Role             string   `json:"role"`
	RemovedImages    []string `json:"removed_images"`
	RemovedStages    []string `json:"removed_stages"`
	PrunedSecrets    []string `json:"pruned_secrets"`
	RemovedTempFiles []string `json:"removed_temp_files,omitempty"`
	DurationMS       int64    `json:"duration_ms"`
}

type localImage struct {
	Ref     string
	App     string
	Created int64
}

type podmanImageJSON struct {
	Names   []string `json:"Names"`
	Created int64    `json:"Created"`
}

// PruneBuilder keeps the newest built image tag per app (so --layers cache stays warm),
// removes older tags, runs `podman image prune -f` for dangling build layers, and deletes
// orphaned `/srv/sublet/oci-stage/*` directories older than maxStageAge.
func PruneBuilder(ctx context.Context, b backend.Backend, runner backend.Runner, stageRoot string, maxStageAge time.Duration) (*Report, error) {
	started := time.Now()
	if runner == nil {
		runner = backend.ExecRunner{}
	}
	stageRoot = cmp.Or(stageRoot, build.DefaultStageRoot)
	if maxStageAge <= 0 {
		maxStageAge = DefaultMaxStageAge
	}

	rep := &Report{
		Role:          "builder",
		RemovedImages: []string{},
		RemovedStages: []string{},
		PrunedSecrets: []string{},
	}

	images, err := listSubletImages(ctx, b, runner)
	if err != nil {
		return nil, err
	}
	byApp := map[string][]localImage{}
	for _, img := range images {
		byApp[img.App] = append(byApp[img.App], img)
	}

	env := b.Systemd().Env
	for _, app := range slices.Sorted(maps.Keys(byApp)) {
		imgs := byApp[app]
		slices.SortFunc(imgs, func(a, b localImage) int {
			if c := cmp.Compare(b.Created, a.Created); c != 0 {
				return c // newest first
			}
			return cmp.Compare(b.Ref, a.Ref)
		})
		// Keep imgs[0] (latest tag per app); remove older tags.
		for _, old := range imgs[1:] {
			if _, err := runner.Run(ctx, backend.Cmd{
				Name: "podman",
				Args: []string{"rmi", "--", old.Ref},
				Env:  env,
			}); err == nil {
				rep.RemovedImages = append(rep.RemovedImages, old.Ref)
			}
		}
	}
	slices.Sort(rep.RemovedImages)

	// Prune dangling intermediate build layers while keeping kept tags' layers intact.
	if _, err := runner.Run(ctx, backend.Cmd{
		Name: "podman",
		Args: []string{"image", "prune", "-f"},
		Env:  env,
	}); err != nil {
		return nil, fmt.Errorf("builder image prune: %w", err)
	}

	// Sweep orphaned oci-stage dirs older than maxStageAge via *os.Root.
	removedStages, err := sweepStaleStages(stageRoot, maxStageAge, time.Now())
	if err != nil {
		return nil, err
	}
	rep.RemovedStages = removedStages
	rep.DurationMS = time.Since(started).Milliseconds()
	return rep, nil
}

// PruneRuntime keeps each app's active image plus its last keepRollbackN release tags
// (plus a grace window for images pulled by concurrent in-flight deploys), removes older
// `localhost/sublet-*` tags, prunes dangling images, and removes orphaned per-app secrets.
func PruneRuntime(ctx context.Context, b backend.Backend, runner backend.Runner, store *state.Store, keepRollbackN int) (*Report, error) {
	return pruneRuntimeAt(ctx, b, runner, store, keepRollbackN, time.Now(), DefaultImageGraceWindow)
}

func pruneRuntimeAt(ctx context.Context, b backend.Backend, runner backend.Runner, store *state.Store, keepRollbackN int, now time.Time, graceWindow time.Duration) (*Report, error) {
	started := time.Now()
	if runner == nil {
		runner = backend.ExecRunner{}
	}
	if keepRollbackN <= 0 {
		keepRollbackN = DefaultKeepRollbackTags
	}

	rep := &Report{
		Role:          "runtime",
		RemovedImages: []string{},
		RemovedStages: []string{},
		PrunedSecrets: []string{},
	}

	apps, err := store.ListApps()
	if err != nil {
		return nil, fmt.Errorf("list apps: %w", err)
	}

	protected := map[string]struct{}{}
	secMgr := secrets.NewManager(b, runner)

	for _, meta := range apps {
		// Acquire each app's flock to read consistent active/rollback refs and prune orphaned secrets safely.
		_ = store.WithExistingApp(meta.App, func(tx *state.AppTx) error {
			latest := tx.Meta()
			if latest.ActiveImage != "" {
				protected[latest.ActiveImage] = struct{}{}
			}
			if rels, err := tx.ListReleases(); err == nil {
				for i, r := range rels {
					if i >= keepRollbackN {
						break
					}
					if r.Image != "" {
						protected[r.Image] = struct{}{}
					}
				}
			}
			if unitSecs, uErr := quadlet.ReferencedSecrets(b.Systemd().UnitDir, latest.App); uErr == nil {
				if pruned, pErr := secMgr.PruneUnused(ctx, latest, unitSecs...); pErr == nil {
					rep.PrunedSecrets = append(rep.PrunedSecrets, pruned...)
				}
			}
			return nil
		})
	}
	slices.Sort(rep.PrunedSecrets)

	images, err := listSubletImages(ctx, b, runner)
	if err != nil {
		return nil, err
	}
	graceCutoff := now.Add(-graceWindow).Unix()
	env := b.Systemd().Env
	for _, img := range images {
		if _, keep := protected[img.Ref]; keep {
			continue
		}
		// Never delete an image created within the grace window in case a deploy just pulled it.
		if graceWindow > 0 && img.Created > graceCutoff {
			continue
		}
		if _, err := runner.Run(ctx, backend.Cmd{
			Name: "podman",
			Args: []string{"rmi", "--", img.Ref},
			Env:  env,
		}); err == nil {
			rep.RemovedImages = append(rep.RemovedImages, img.Ref)
		}
	}
	slices.Sort(rep.RemovedImages)

	if _, err := runner.Run(ctx, backend.Cmd{
		Name: "podman",
		Args: []string{"image", "prune", "-f"},
		Env:  env,
	}); err != nil {
		return nil, fmt.Errorf("runtime image prune: %w", err)
	}

	// Sweep stale atomicfile .tmp orphans (e.g. from SIGKILLed deploys) in Traefik apps.d and Quadlet UnitDir.
	for _, dir := range []string{
		filepath.Join(store.BaseDir(), "traefik", "apps.d"),
		b.Systemd().UnitDir,
	} {
		if dir == "" {
			continue
		}
		root, rErr := os.OpenRoot(dir)
		if rErr != nil {
			continue
		}
		swept, _ := atomicfile.SweepStaleTemps(root, ".", DefaultMaxStageAge, now)
		_ = root.Close()
		rep.RemovedTempFiles = append(rep.RemovedTempFiles, swept...)
	}
	slices.Sort(rep.RemovedTempFiles)

	rep.DurationMS = time.Since(started).Milliseconds()
	return rep, nil
}

func listSubletImages(ctx context.Context, b backend.Backend, runner backend.Runner) ([]localImage, error) {
	res, err := runner.Run(ctx, backend.Cmd{
		Name: "podman",
		Args: []string{"images", "--format", "json"},
		Env:  b.Systemd().Env,
	})
	if err != nil {
		return nil, fmt.Errorf("list podman images: %w", err)
	}
	raw := strings.TrimSpace(res.Stdout)
	if raw == "" || raw == "null" {
		return nil, nil
	}
	var entries []podmanImageJSON
	if err := json.Unmarshal([]byte(raw), &entries); err != nil {
		return nil, fmt.Errorf("decode podman images json: %w", err)
	}
	var out []localImage
	for _, ent := range entries {
		for _, ref := range ent.Names {
			if !strings.HasPrefix(ref, subletRepoPrefix) || strings.HasSuffix(ref, ":<none>") {
				continue
			}
			rest := strings.TrimPrefix(ref, subletRepoPrefix)
			app, _, hasTag := strings.Cut(rest, ":")
			if !hasTag || app == "" {
				continue
			}
			out = append(out, localImage{Ref: ref, App: app, Created: ent.Created})
		}
	}
	return out, nil
}

func sweepStaleStages(stageRoot string, maxAge time.Duration, now time.Time) ([]string, error) {
	root, err := os.OpenRoot(stageRoot)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []string{}, nil
		}
		return nil, fmt.Errorf("open oci-stage root %q: %w", stageRoot, err)
	}
	defer root.Close()

	dirFile, err := root.Open(".")
	if err != nil {
		return nil, err
	}
	defer dirFile.Close()
	entries, err := dirFile.ReadDir(-1)
	if err != nil {
		return nil, err
	}

	removed := []string{}
	for _, ent := range entries {
		name := ent.Name()
		if err := build.ValidateStageName(name); err != nil {
			continue
		}
		info, err := ent.Info()
		if err != nil {
			continue
		}
		if now.Sub(info.ModTime()) >= maxAge {
			if err := root.RemoveAll(name); err == nil {
				removed = append(removed, name)
			}
		}
	}
	slices.Sort(removed)
	return removed, nil
}
