package prune

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/build"
	"github.com/benalbrecht/sublet/internal/secrets"
	"github.com/benalbrecht/sublet/internal/state"
)

const (
	DefaultKeepRollbackTags = 3
	DefaultMaxStageAge      = time.Hour
	subletRepoPrefix        = "localhost/sublet-"
)

// Report summarizes resources reclaimed by a builder or runtime prune pass.
type Report struct {
	Role          string   `json:"role"`
	RemovedImages []string `json:"removed_images"`
	RemovedStages []string `json:"removed_stages"`
	PrunedSecrets []string `json:"pruned_secrets"`
	DurationMS    int64    `json:"duration_ms"`
}

type localImage struct {
	Ref     string
	App     string
	Created int64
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
	for _, imgs := range byApp {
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
				Args: []string{"rmi", old.Ref},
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

// PruneRuntime keeps each app's active image plus its last keepRollbackN release tags,
// removes older `localhost/sublet-*` tags, prunes dangling images, and removes orphaned
// per-app versioned podman secrets.
func PruneRuntime(ctx context.Context, b backend.Backend, runner backend.Runner, store *state.Store, keepRollbackN int) (*Report, error) {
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
		if meta.ActiveImage != "" {
			protected[meta.ActiveImage] = struct{}{}
		}
		rels, err := store.ListReleases(meta.App)
		if err == nil {
			for i, r := range rels {
				if i >= keepRollbackN {
					break
				}
				if r.Image != "" {
					protected[r.Image] = struct{}{}
				}
			}
		}

		// Prune orphaned secrets under each app's lock so we never race with an active deploy.
		lock, err := store.LockApp(meta.App)
		if err != nil {
			continue
		}
		latest, loadErr := store.LoadMeta(meta.App)
		if loadErr == nil {
			if latest.ActiveImage != "" {
				protected[latest.ActiveImage] = struct{}{}
			}
			if pruned, pErr := secMgr.PruneUnused(ctx, latest); pErr == nil {
				rep.PrunedSecrets = append(rep.PrunedSecrets, pruned...)
			}
		}
		_ = lock.Unlock()
	}
	slices.Sort(rep.PrunedSecrets)

	images, err := listSubletImages(ctx, b, runner)
	if err != nil {
		return nil, err
	}
	env := b.Systemd().Env
	for _, img := range images {
		if _, keep := protected[img.Ref]; keep {
			continue
		}
		if _, err := runner.Run(ctx, backend.Cmd{
			Name: "podman",
			Args: []string{"rmi", img.Ref},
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

	rep.DurationMS = time.Since(started).Milliseconds()
	return rep, nil
}

func listSubletImages(ctx context.Context, b backend.Backend, runner backend.Runner) ([]localImage, error) {
	res, err := runner.Run(ctx, backend.Cmd{
		Name: "podman",
		Args: []string{"images", "--format", "{{.Repository}}:{{.Tag}}\t{{.Created}}"},
		Env:  b.Systemd().Env,
	})
	if err != nil {
		return nil, fmt.Errorf("list podman images: %w", err)
	}
	var out []localImage
	for line := range strings.SplitSeq(strings.TrimSpace(res.Stdout), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		ref, createdStr, ok := strings.Cut(line, "\t")
		if !ok {
			continue
		}
		if !strings.HasPrefix(ref, subletRepoPrefix) || strings.HasSuffix(ref, ":<none>") {
			continue
		}
		rest := strings.TrimPrefix(ref, subletRepoPrefix)
		app, _, hasTag := strings.Cut(rest, ":")
		if !hasTag || app == "" {
			continue
		}
		created, _ := strconv.ParseInt(strings.TrimSpace(createdStr), 10, 64)
		out = append(out, localImage{Ref: ref, App: app, Created: created})
	}
	return out, nil
}

func sweepStaleStages(stageRoot string, maxAge time.Duration, now time.Time) ([]string, error) {
	root, err := os.OpenRoot(stageRoot)
	if err != nil {
		if os.IsNotExist(err) {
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
