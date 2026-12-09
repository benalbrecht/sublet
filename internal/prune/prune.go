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
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/benalbrecht/sublet/internal/atomicfile"
	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/build"
	"github.com/benalbrecht/sublet/internal/manifest"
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
	maxCorruptedImageRepair = 16
)

// corruptedImageIDRe extracts corrupted local-storage image IDs reported by Podman when a
// SIGKILLed build leaves an image entry without its manifest/config big-data files.
var corruptedImageIDRe = regexp.MustCompile(`(?:for image with ID \\?"|Image )([0-9a-f]{12,64})(?:\\?"| exists in local storage but may be corrupted)`)

// Report summarizes resources reclaimed by a builder or runtime prune pass.
type Report struct {
	Role              string   `json:"role"`
	RemovedImages     []string `json:"removed_images"`
	RemovedContainers []string `json:"removed_containers,omitempty"`
	RepairedImages    []string `json:"repaired_images,omitempty"`
	RemovedStages     []string `json:"removed_stages"`
	PrunedSecrets     []string `json:"pruned_secrets"`
	PrunedConfigs     []string `json:"pruned_configs,omitempty"`
	RemovedTempFiles  []string `json:"removed_temp_files,omitempty"`
	DurationMS        int64    `json:"duration_ms"`
}

type localImage struct {
	Ref     string
	App     string
	Created int64
}

type podmanImageJSON struct {
	ID          string   `json:"Id"`
	Names       []string `json:"Names"`
	Digest      string   `json:"Digest"`
	RepoDigests []string `json:"RepoDigests"`
	Created     int64    `json:"Created"`
}

// podmanTimestamp unmarshals both Unix epoch seconds (int64, emitted by
// `podman images --format json` and older Podman releases) and RFC3339/RFC3339Nano
// strings (emitted by `podman ps --format json` in Podman 5.x).
type podmanTimestamp struct {
	Time time.Time
}

func (t *podmanTimestamp) UnmarshalJSON(data []byte) error {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" || trimmed == "null" {
		t.Time = time.Time{}
		return nil
	}
	if strings.HasPrefix(trimmed, `"`) {
		var s string
		if err := json.Unmarshal(data, &s); err != nil {
			return err
		}
		if s == "" {
			t.Time = time.Time{}
			return nil
		}
		parsed, err := time.Parse(time.RFC3339Nano, s)
		if err != nil {
			parsed, err = time.Parse(time.RFC3339, s)
			if err != nil {
				return fmt.Errorf("parse podman timestamp %q: %w", s, err)
			}
		}
		t.Time = parsed
		return nil
	}
	var sec int64
	if err := json.Unmarshal(data, &sec); err != nil {
		return err
	}
	if sec > 0 {
		t.Time = time.Unix(sec, 0).UTC()
	}
	return nil
}

type podmanExternalContainerJSON struct {
	ID      string          `json:"Id"`
	Names   []string        `json:"Names"`
	Command []string        `json:"Command"`
	State   string          `json:"State"`
	Created podmanTimestamp `json:"Created"`
}

// Builder sweeps orphaned `/var/lib/sublet/oci-stage/*` directories older than maxStageAge,
// removes orphaned external Buildah storage containers older than maxStageAge, self-heals
// corrupted image entries left by SIGKILLed builds, keeps the newest built image tag per app
// (so --layers cache stays warm), removes older tags, and runs `podman image prune -f`.
func Builder(ctx context.Context, b backend.Backend, runner backend.Runner, stageRoot string, maxStageAge time.Duration) (*Report, error) {
	return pruneBuilderWithClock(ctx, b, runner, stageRoot, maxStageAge, time.Now)
}

func pruneBuilderAt(ctx context.Context, b backend.Backend, runner backend.Runner, stageRoot string, maxStageAge time.Duration, now time.Time) (*Report, error) {
	return pruneBuilderWithClock(ctx, b, runner, stageRoot, maxStageAge, func() time.Time { return now })
}

func pruneBuilderWithClock(ctx context.Context, b backend.Backend, runner backend.Runner, stageRoot string, maxStageAge time.Duration, nowFn func() time.Time) (*Report, error) {
	started := time.Now()
	if runner == nil {
		runner = backend.ExecRunner{}
	}
	if nowFn == nil {
		nowFn = time.Now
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

	// Always sweep orphaned oci-stage dirs first via *os.Root so Podman storage issues
	// can never prevent /var/lib/sublet/oci-stage cleanup.
	removedStages, stageErr := sweepStaleStages(ctx, stageRoot, maxStageAge, nowFn())
	if removedStages != nil {
		rep.RemovedStages = removedStages
	}
	var srcStageErr error
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		removedSrc, sErr := SweepStaleSourceStages(filepath.Join(home, "src"), maxStageAge, nowFn())
		if len(removedSrc) > 0 {
			rep.RemovedTempFiles = append(rep.RemovedTempFiles, removedSrc...)
		}
		srcStageErr = sErr
	}

	env := b.Systemd().Env

	storeLock, lockErr := build.AcquireBuilderStoreExclusive(ctx, stageRoot)
	if lockErr != nil && !errors.Is(lockErr, os.ErrNotExist) {
		return nil, errors.Join(stageErr, srcStageErr, fmt.Errorf("acquire builder store lock: %w", lockErr))
	}
	if storeLock != nil {
		defer func() { _ = storeLock.Unlock() }()
	}

	// Reap orphaned external Buildah working containers left by SIGKILLed `podman build`
	// processes before pruning images, respecting maxStageAge so active builds are untouched.
	var ctrSweepErr error
	rep.RemovedContainers, ctrSweepErr = sweepOrphanedBuildContainers(ctx, runner, env, maxStageAge, nowFn())

	images, repaired, err := listSubletImagesWithRepair(ctx, b, runner)
	if len(repaired) > 0 {
		rep.RepairedImages = append(rep.RepairedImages, repaired...)
	}
	if err != nil {
		return nil, errors.Join(stageErr, err)
	}
	byApp := map[string][]localImage{}
	for _, img := range images {
		byApp[img.App] = append(byApp[img.App], img)
	}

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
	// Self-heal any corrupted images or newly orphaned external Buildah containers surfaced by prune.
	pruneRepaired, pruneRemovedCtrs, pruneErr := pruneBuilderImagesWithRepair(ctx, runner, env, maxStageAge, nowFn)
	if len(pruneRepaired) > 0 {
		rep.RepairedImages = append(rep.RepairedImages, pruneRepaired...)
	}
	if len(pruneRemovedCtrs) > 0 {
		rep.RemovedContainers = append(rep.RemovedContainers, pruneRemovedCtrs...)
	}
	slices.Sort(rep.RepairedImages)
	rep.RepairedImages = slices.Compact(rep.RepairedImages)
	slices.Sort(rep.RemovedContainers)
	rep.RemovedContainers = slices.Compact(rep.RemovedContainers)

	rep.DurationMS = time.Since(started).Milliseconds()
	if err := errors.Join(stageErr, srcStageErr, ctrSweepErr, pruneErr); err != nil {
		return nil, err
	}
	return rep, nil
}

func sweepStaleUserProbeContainers(ctx context.Context, runner backend.Runner, env []string, graceWindow time.Duration, now time.Time) []string {
	res, err := runner.Run(ctx, backend.Cmd{
		Name: "podman",
		Args: []string{"ps", "-a", "--filter", "name=^" + build.UserProbeContainerPrefix, "--format", "json"},
		Env:  env,
	})
	if err != nil {
		return nil
	}
	raw := strings.TrimSpace(res.Stdout)
	if raw == "" || raw == "null" {
		return nil
	}
	var entries []podmanExternalContainerJSON
	if err := json.Unmarshal([]byte(raw), &entries); err != nil {
		return nil
	}
	var removed []string
	for _, ent := range entries {
		if ent.ID == "" {
			continue
		}
		matched := false
		for _, n := range ent.Names {
			if strings.HasPrefix(strings.TrimPrefix(n, "/"), build.UserProbeContainerPrefix) {
				matched = true
				break
			}
		}
		if !matched {
			continue
		}
		if graceWindow > 0 && !ent.Created.Time.IsZero() && now.Sub(ent.Created.Time) < graceWindow {
			continue
		}
		if _, err := runner.Run(ctx, backend.Cmd{
			Name: "podman",
			Args: []string{"rm", "-f", "--", ent.ID},
			Env:  env,
		}); err == nil {
			removed = append(removed, ent.ID)
		}
	}
	slices.Sort(removed)
	return removed
}

func isOrphanedBuildContainer(ent podmanExternalContainerJSON) bool {
	if ent.ID == "" || !strings.EqualFold(ent.State, "storage") {
		return false
	}
	if len(ent.Command) > 0 && ent.Command[0] != "buildah" && ent.Command[0] != "storage" {
		return false
	}
	return !ent.Created.Time.IsZero()
}

func sweepOrphanedBuildContainers(ctx context.Context, runner backend.Runner, env []string, maxAge time.Duration, now time.Time) ([]string, error) {
	res, err := runner.Run(ctx, backend.Cmd{
		Name: "podman",
		Args: []string{"ps", "-a", "--external", "--format", "json"},
		Env:  env,
	})
	if err != nil {
		return nil, nil //nolint:nilerr // best-effort pre-sweep; corrupted storage is repaired by listSubletImagesWithRepair
	}
	raw := strings.TrimSpace(res.Stdout)
	if raw == "" || raw == "null" {
		return nil, nil
	}
	var entries []podmanExternalContainerJSON
	if err := json.Unmarshal([]byte(raw), &entries); err != nil {
		return nil, fmt.Errorf("parse external containers json: %w", err)
	}
	var removed []string
	for _, ent := range entries {
		if !isOrphanedBuildContainer(ent) {
			continue
		}
		// Podman may report Created at 1-second resolution; when maxAge < 1s (e.g. --max-stage-age 1ms),
		// any storage container created at or before now.Unix() is eligible.
		eligible := now.Sub(ent.Created.Time) >= maxAge || (maxAge < time.Second && ent.Created.Time.Unix() <= now.Unix())
		if !eligible {
			continue
		}
		if _, err := runner.Run(ctx, backend.Cmd{
			Name: "podman",
			Args: []string{"rm", "-f", "--", ent.ID},
			Env:  env,
		}); err == nil {
			removed = append(removed, ent.ID)
		}
	}
	slices.Sort(removed)
	return removed, nil
}

func extractCorruptedImageIDs(errText string) []string {
	matches := corruptedImageIDRe.FindAllStringSubmatch(errText, -1)
	if len(matches) == 0 {
		return nil
	}
	var ids []string
	for _, m := range matches {
		if len(m) >= 2 && m[1] != "" {
			ids = append(ids, m[1])
		}
	}
	// Prefer full 64-char IDs over 12-char prefixes of the same image.
	slices.SortFunc(ids, func(a, b string) int {
		if c := cmp.Compare(len(b), len(a)); c != 0 {
			return c
		}
		return cmp.Compare(a, b)
	})
	var dedup []string
	for _, id := range ids {
		covered := false
		for _, kept := range dedup {
			if strings.HasPrefix(kept, id) {
				covered = true
				break
			}
		}
		if !covered {
			dedup = append(dedup, id)
		}
	}
	slices.Sort(dedup)
	return dedup
}

func repairCorruptedImages(ctx context.Context, runner backend.Runner, env []string, errText string, attempted map[string]struct{}) []string {
	ids := extractCorruptedImageIDs(errText)
	var repaired []string
	for _, id := range ids {
		if _, seen := attempted[id]; seen {
			continue
		}
		attempted[id] = struct{}{}
		if _, err := runner.Run(ctx, backend.Cmd{
			Name: "podman",
			Args: []string{"rmi", "-f", "--", id},
			Env:  env,
		}); err == nil {
			repaired = append(repaired, id)
		}
	}
	return repaired
}

func listSubletImagesWithRepair(ctx context.Context, b backend.Backend, runner backend.Runner) ([]localImage, []string, error) {
	env := b.Systemd().Env
	attempted := map[string]struct{}{}
	var repaired []string
	for range maxCorruptedImageRepair + 1 {
		images, err := listSubletImages(ctx, b, runner)
		if err == nil {
			return images, repaired, nil
		}
		fixed := repairCorruptedImages(ctx, runner, env, err.Error(), attempted)
		if len(fixed) == 0 {
			return nil, repaired, err
		}
		repaired = append(repaired, fixed...)
	}
	images, err := listSubletImages(ctx, b, runner)
	return images, repaired, err
}

func pruneBuilderImagesWithRepair(ctx context.Context, runner backend.Runner, env []string, maxAge time.Duration, nowFn func() time.Time) (repaired, removedCtrs []string, err error) {
	attempted := map[string]struct{}{}
	retriedContainers := false
	for range maxCorruptedImageRepair + 1 {
		_, err = runner.Run(ctx, backend.Cmd{
			Name: "podman",
			Args: []string{"image", "prune", "-f"},
			Env:  env,
		})
		if err == nil {
			return repaired, removedCtrs, nil
		}
		errText := err.Error()
		if fixed := repairCorruptedImages(ctx, runner, env, errText, attempted); len(fixed) > 0 {
			repaired = append(repaired, fixed...)
			continue
		}
		if !retriedContainers && (strings.Contains(errText, "external container") || strings.Contains(errText, "in use by a container")) {
			retriedContainers = true
			ctrs, sweepErr := sweepOrphanedBuildContainers(ctx, runner, env, maxAge, nowFn())
			if sweepErr != nil {
				return repaired, removedCtrs, fmt.Errorf("builder image prune: %w", errors.Join(err, sweepErr))
			}
			if len(ctrs) > 0 {
				removedCtrs = append(removedCtrs, ctrs...)
				continue
			}
		}
		return repaired, removedCtrs, fmt.Errorf("builder image prune: %w", err)
	}
	return repaired, removedCtrs, fmt.Errorf("builder image prune: %w", err)
}

// Runtime keeps each app's active image plus its last keepRollbackN release tags
// (plus a grace window for images pulled by concurrent in-flight deploys), removes older
// `localhost/sublet-*` tags, prunes dangling images, and removes orphaned per-app secrets.
func Runtime(ctx context.Context, b backend.Backend, runner backend.Runner, store *state.Store, keepRollbackN int) (*Report, error) {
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

	apps, err := pruneRuntimeImagesLocked(ctx, b, runner, store, keepRollbackN, now, graceWindow, rep)
	if err != nil {
		rep.DurationMS = time.Since(started).Milliseconds()
		return rep, err
	}

	secMgr := secrets.NewManager(b, runner)
	for _, meta := range apps {
		pruned, prunedConfigs, sweptTemps := pruneAppArtifacts(ctx, b, store, secMgr, meta, keepRollbackN, now)
		rep.PrunedSecrets = append(rep.PrunedSecrets, pruned...)
		rep.PrunedConfigs = append(rep.PrunedConfigs, prunedConfigs...)
		rep.RemovedTempFiles = append(rep.RemovedTempFiles, sweptTemps...)
	}
	slices.Sort(rep.PrunedSecrets)
	slices.Sort(rep.PrunedConfigs)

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

// pruneRuntimeImagesLocked holds LOCK_EX on apps/.runtime-store.lock strictly around
// listing apps, building the fail-closed image keep-set, sweeping stale probe containers,
// removing unreferenced sublet/remote image refs, and running `podman image prune -f`.
func pruneRuntimeImagesLocked(
	ctx context.Context,
	b backend.Backend,
	runner backend.Runner,
	store *state.Store,
	keepRollbackN int,
	now time.Time,
	graceWindow time.Duration,
	rep *Report,
) ([]*state.Meta, error) {
	storeLock, err := store.AcquireRuntimeStoreExclusive(ctx)
	if err != nil {
		return nil, fmt.Errorf("acquire runtime store lock: %w", err)
	}
	defer func() { _ = storeLock.Unlock() }()

	apps, err := store.ListApps()
	if err != nil {
		return nil, fmt.Errorf("list apps: %w", err)
	}

	keepSet := newImageKeepSet()
	var keepSetErrs []error
	for _, meta := range apps {
		if kErr := collectAppProtectedImages(store, meta, keepRollbackN, keepSet); kErr != nil {
			keepSetErrs = append(keepSetErrs, kErr)
		}
	}
	if len(keepSetErrs) > 0 {
		return nil, errors.Join(keepSetErrs...)
	}

	env := b.Systemd().Env
	// Sweep stale throwaway user-probe containers (e.g. from SIGKILLed InspectImageUser)
	// before listing/removing images so a leaked probe container never pins an evicted tag.
	rep.RemovedContainers = sweepStaleUserProbeContainers(ctx, runner, env, graceWindow, now)

	images, err := listRuntimePruneImages(ctx, b, runner)
	if err != nil {
		return nil, err
	}
	graceCutoff := now.Add(-graceWindow).Unix()
	for _, img := range images {
		if keepSet.Matches(img) {
			continue
		}
		// Retain the grace window as a secondary fallback for sublet-built tags
		// (e.g. manually pre-loaded `sublet deploy --local` images).
		if img.Class == runtimeImageSublet && graceWindow > 0 && img.Created > graceCutoff {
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
	return apps, nil
}

func collectAppProtectedImages(store *state.Store, meta *state.Meta, keepRollbackN int, keepSet *imageKeepSet) error {
	if meta.Status == state.StatusPurging && meta.ActiveImage != "" {
		keepSet.Add(meta.ActiveImage)
	}
	err := store.WithAppLock(meta.App, func(tx *state.AppTx, metaErr error) error {
		if metaErr != nil {
			if errors.Is(metaErr, state.ErrAppNotFound) || errors.Is(metaErr, os.ErrNotExist) {
				return nil
			}
			return metaErr
		}
		latest := tx.Meta()
		if latest.Status != state.StatusPurging {
			if sErr := tx.SyncAppDir(); sErr != nil {
				return fmt.Errorf("sync app dir for %q before prune: %w", meta.App, sErr)
			}
		}
		if latest.ActiveImage != "" {
			keepSet.Add(latest.ActiveImage)
		}
		rels, rErr := tx.ListReleases()
		if rErr != nil {
			return fmt.Errorf("list releases for %q: %w", meta.App, rErr)
		}
		for i, r := range rels {
			if i >= keepRollbackN && r.ID != latest.ActiveReleaseID {
				continue
			}
			if r.Image != "" {
				keepSet.Add(r.Image)
			}
			_, raw, lErr := tx.LoadRelease(r.ID)
			if lErr != nil {
				return fmt.Errorf("load release %q manifest for %q: %w", r.ID, meta.App, lErr)
			}
			m, pErr := manifest.Parse(raw)
			if pErr != nil {
				return fmt.Errorf("parse release %q manifest for %q: %w", r.ID, meta.App, pErr)
			}
			for _, addon := range m.Addons {
				if addon.Image != "" {
					keepSet.Add(addon.Image)
				}
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("app %q keep-set: %w", meta.App, err)
	}
	return nil
}

func pruneAppArtifacts(
	ctx context.Context,
	b backend.Backend,
	store *state.Store,
	secMgr *secrets.Manager,
	meta *state.Meta,
	keepRollbackN int,
	now time.Time,
) (prunedSecrets, prunedConfigs, sweptTemps []string) {
	if err := store.WithExistingApp(meta.App, func(tx *state.AppTx) error {
		latest := tx.Meta()
		rels, rErr := tx.ListReleases()
		if rErr != nil {
			return rErr
		}
		activeDeployedSecrets, keepConfigs := collectReleaseArtifactRefs(rels, latest.ActiveReleaseID, keepRollbackN)
		if unitSecs, uErr := quadlet.ReferencedSecrets(b.Systemd().UnitDir, latest.App); uErr == nil {
			keepSecs := slices.Concat(unitSecs, activeDeployedSecrets)
			if pruned, pErr := secMgr.PruneUnused(ctx, latest, keepSecs...); pErr == nil {
				prunedSecrets = append(prunedSecrets, pruned...)
			}
		}
		if configDir, cErr := store.ConfigDir(latest.App); cErr == nil {
			if unitConfigs, uErr := quadlet.ReferencedConfigs(b.Systemd().UnitDir, latest.App, configDir); uErr == nil {
				for _, hash := range unitConfigs {
					keepConfigs[hash] = struct{}{}
				}
				if pruned, pErr := tx.PruneUnusedConfigs(keepConfigs); pErr == nil {
					prunedConfigs = append(prunedConfigs, pruned...)
				}
			}
		}
		if swept, sErr := tx.SweepStaleConfigTemps(DefaultMaxStageAge, now); sErr == nil {
			sweptTemps = append(sweptTemps, swept...)
		}
		return nil
	}); err != nil {
		// Best-effort post-image-GC artifact sweep: concurrent removal or purging is harmless.
		return prunedSecrets, prunedConfigs, sweptTemps
	}
	return prunedSecrets, prunedConfigs, sweptTemps
}

func collectReleaseArtifactRefs(rels []state.ReleaseSnapshot, activeReleaseID string, keepRollbackN int) ([]string, map[string]struct{}) {
	var activeDeployedSecrets []string
	keepConfigs := make(map[string]struct{})
	for i, r := range rels {
		if r.ID == activeReleaseID {
			for _, secName := range r.DeployedSecrets {
				if secName != "" {
					activeDeployedSecrets = append(activeDeployedSecrets, secName)
				}
			}
			for _, hash := range r.DeployedFiles {
				if hash != "" {
					keepConfigs[hash] = struct{}{}
				}
			}
		}
		if i < keepRollbackN {
			for _, hash := range r.DeployedFiles {
				if hash != "" {
					keepConfigs[hash] = struct{}{}
				}
			}
		}
	}
	return activeDeployedSecrets, keepConfigs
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

const (
	stageRemoveMaxAttempts = 5
	stageRemoveRetryDelay  = 50 * time.Millisecond
)

// SweepStaleSourceStages removes unpinned `.stage-*` source staging directories under
// srcRoot older than maxAge, preserving any directory currently referenced by a `<app>`
// symlink so `--link-dest=../<app>` never encounters a dangling symlink.
func SweepStaleSourceStages(srcRoot string, maxAge time.Duration, now time.Time) ([]string, error) {
	root, err := os.OpenRoot(srcRoot)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("open src root %q: %w", srcRoot, err)
	}
	defer root.Close()

	pinned, err := build.ActiveSourceStageTargets(srcRoot)
	if err != nil {
		return nil, fmt.Errorf("inspect active source stage pins: %w", err)
	}
	f, err := root.Open(".")
	if err != nil {
		return nil, err
	}
	entries, err := f.ReadDir(-1)
	_ = f.Close()
	if err != nil {
		return nil, err
	}

	var removed []string
	for _, e := range entries {
		name := e.Name()
		if build.ValidateSourceStageName(name) != nil {
			continue
		}
		if _, isPinned := pinned[name]; isPinned {
			continue
		}
		info, err := e.Info()
		if err != nil || now.Sub(info.ModTime()) < maxAge {
			continue
		}
		if err := root.RemoveAll(name); err == nil {
			removed = append(removed, name)
		}
	}
	slices.Sort(removed)
	return removed, nil
}

func sweepStaleStages(ctx context.Context, stageRoot string, maxAge time.Duration, now time.Time) ([]string, error) {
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
	var errs []error
	for _, ent := range entries {
		name := ent.Name()
		if err := build.ValidateStageName(name); err != nil {
			continue
		}
		alive, mErr := build.StageMarkerAlive(root, name)
		if mErr != nil {
			errs = append(errs, fmt.Errorf("inspect in-use marker for %q: %w", name, mErr))
			continue
		}
		if alive {
			continue
		}
		info, err := ent.Info()
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				errs = append(errs, fmt.Errorf("stat oci-stage %q: %w", name, err))
			}
			continue
		}
		if now.Sub(info.ModTime()) >= maxAge {
			_ = root.Remove(build.StageInUseMarker(name))
			if err := removeStageWithRetry(ctx, root, name); err != nil {
				errs = append(errs, fmt.Errorf("remove stale oci-stage %q: %w", name, err))
			} else {
				removed = append(removed, name)
			}
		}
	}
	slices.Sort(removed)
	return removed, errors.Join(errs...)
}

// removeStageWithRetry retries RemoveAll briefly to tolerate a racing writer
// (e.g. a podman push exiting asynchronously after Pdeathsig) returning ENOTEMPTY/EBUSY.
func removeStageWithRetry(ctx context.Context, root *os.Root, name string) error {
	var lastErr error
	for attempt := range stageRemoveMaxAttempts {
		lastErr = root.RemoveAll(name)
		if lastErr == nil || errors.Is(lastErr, os.ErrNotExist) {
			return nil
		}
		if attempt+1 == stageRemoveMaxAttempts {
			break
		}
		select {
		case <-ctx.Done():
			return lastErr
		case <-time.After(stageRemoveRetryDelay):
		}
	}
	return lastErr
}
