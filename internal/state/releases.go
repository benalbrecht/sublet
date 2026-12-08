package state

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"time"

	"github.com/benalbrecht/sublet/internal/atomicfile"
	"github.com/benalbrecht/sublet/internal/validate"
)

// DefaultReleaseRetention is the number of release snapshots retained per app
// (aligned with prune.DefaultKeepRollbackTags so every listed release has a local image).
const DefaultReleaseRetention = 3

// ReleaseSnapshot captures the immutable inputs of a successful deploy for rollback and boot reconciliation.
type ReleaseSnapshot struct {
	ID              string            `json:"id"`
	App             string            `json:"app"`
	Image           string            `json:"image"`
	LocalImage      bool              `json:"local_image,omitzero"`
	ImageUID        int               `json:"image_uid,omitzero"`
	ImageGID        int               `json:"image_gid,omitzero"`
	GitSHA          string            `json:"git_sha,omitempty"`
	DeployedSecrets map[string]string `json:"deployed_secrets,omitempty"`
	DeployedFiles   map[string]string `json:"deployed_files,omitempty"`
	CreatedAt       time.Time         `json:"created_at"`
}

// LoadManifest reads the committed active release's sublet.toml through *os.Root.
func (s *Store) LoadManifest(app string) ([]byte, error) {
	meta, err := s.LoadMeta(app)
	if err != nil {
		return nil, err
	}
	if meta.ActiveReleaseID == "" {
		return nil, fmt.Errorf("app %q has no active release manifest: %w", app, os.ErrNotExist)
	}
	if err := validate.ReleaseID(meta.ActiveReleaseID); err != nil {
		return nil, fmt.Errorf("invalid active release id %q for %q", meta.ActiveReleaseID, app)
	}
	return s.root.ReadFile(filepath.Join("apps", app, "releases", meta.ActiveReleaseID, "sublet.toml"))
}

// RecordRelease updates ActiveReleaseID and prepends id to the bounded Releases ring (newest first).
func (m *Meta) RecordRelease(id string, keepN int) {
	if keepN <= 0 {
		keepN = DefaultReleaseRetention
	}
	m.ActiveReleaseID = id
	ring := make([]string, 0, min(len(m.Releases)+1, keepN))
	ring = append(ring, id)
	for _, existing := range m.Releases {
		if existing == id || len(ring) >= keepN {
			continue
		}
		ring = append(ring, existing)
	}
	m.Releases = ring
}

// StageRelease writes an immutable release snapshot under apps/<app>/releases/<id>/
// using a strictly monotonic ID above both on-disk directories and meta.Releases.
// The staged release stays invisible to LoadManifest, ListReleases, and PreviousRelease
// until the caller updates meta (RecordRelease) and commits it with SaveMeta.
func (tx *AppTx) StageRelease(snap ReleaseSnapshot, manifestRaw []byte) (*ReleaseSnapshot, error) {
	if len(manifestRaw) == 0 {
		return nil, fmt.Errorf("release snapshot for %q requires non-empty manifest", tx.app)
	}

	maxNum, err := tx.maxReleaseNumber()
	if err != nil {
		return nil, err
	}
	snap.ID = fmt.Sprintf("%06d", maxNum+1)
	snap.App = tx.app
	if snap.CreatedAt.IsZero() {
		snap.CreatedAt = time.Now().UTC()
	} else {
		snap.CreatedAt = snap.CreatedAt.UTC()
	}

	relDir := filepath.Join("apps", tx.app, "releases", snap.ID)
	if err := tx.store.root.MkdirAll(relDir, 0o700); err != nil {
		return nil, fmt.Errorf("mkdir release dir %q: %w", relDir, err)
	}
	metaJSON, err := json.Marshal(snap)
	if err != nil {
		return nil, fmt.Errorf("marshal release snapshot: %w", err)
	}
	if err := atomicfile.Write(tx.store.root, filepath.Join(relDir, "sublet.toml"), manifestRaw, 0o600); err != nil {
		return nil, err
	}
	if err := atomicfile.Write(tx.store.root, filepath.Join(relDir, "release.json"), metaJSON, 0o600); err != nil {
		return nil, err
	}
	// Ensure the parent releases/ directory entry naming snap.ID is durable before
	// SaveMeta can point ActiveReleaseID at it.
	if err := atomicfile.SyncDir(tx.store.root, filepath.Join("apps", tx.app, "releases")); err != nil {
		return nil, fmt.Errorf("sync releases dir for %q: %w", tx.app, err)
	}
	return &snap, nil
}

// PruneReleases deletes any directory under apps/<app>/releases/ that is not referenced
// by meta.Releases (or meta.ActiveReleaseID), cleaning up both aged-out releases and
// uncommitted crash orphans.
func (tx *AppTx) PruneReleases() error {
	relRoot := filepath.Join("apps", tx.app, "releases")
	f, err := tx.store.root.Open(relRoot)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("open releases dir: %w", err)
	}
	defer f.Close()

	entries, err := f.ReadDir(-1)
	if err != nil {
		return err
	}
	keep := make(map[string]struct{}, len(tx.meta.Releases)+1)
	for _, id := range tx.meta.Releases {
		keep[id] = struct{}{}
	}
	if tx.meta.ActiveReleaseID != "" {
		keep[tx.meta.ActiveReleaseID] = struct{}{}
	}

	var pruneErrs []error
	for _, e := range entries {
		if _, ok := keep[e.Name()]; ok {
			continue
		}
		if err := tx.store.root.RemoveAll(filepath.Join(relRoot, e.Name())); err != nil {
			pruneErrs = append(pruneErrs, fmt.Errorf("remove release %q: %w", e.Name(), err))
		}
	}
	return errors.Join(pruneErrs...)
}

func (tx *AppTx) maxReleaseNumber() (int, error) {
	maxNum := 0
	for _, id := range tx.meta.Releases {
		if n, err := strconv.Atoi(id); err == nil && n > maxNum {
			maxNum = n
		}
	}
	if tx.meta.ActiveReleaseID != "" {
		if n, err := strconv.Atoi(tx.meta.ActiveReleaseID); err == nil && n > maxNum {
			maxNum = n
		}
	}

	relRoot := filepath.Join("apps", tx.app, "releases")
	f, err := tx.store.root.Open(relRoot)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return maxNum, nil
		}
		return 0, fmt.Errorf("open releases dir: %w", err)
	}
	defer f.Close()

	entries, err := f.ReadDir(-1)
	if err != nil {
		return 0, err
	}
	for _, e := range entries {
		if !e.IsDir() || validate.ReleaseID(e.Name()) != nil {
			continue
		}
		if n, err := strconv.Atoi(e.Name()); err == nil && n > maxNum {
			maxNum = n
		}
	}
	return maxNum, nil
}

// ListReleases returns all committed release snapshots for the locked app, newest first.
func (tx *AppTx) ListReleases() ([]ReleaseSnapshot, error) {
	return tx.store.ListReleases(tx.app)
}

// LoadRelease loads a specific release snapshot and its manifest bytes under the lock.
func (tx *AppTx) LoadRelease(id string) (*ReleaseSnapshot, []byte, error) {
	return tx.store.LoadRelease(tx.app, id)
}

// PreviousRelease returns the release snapshot immediately preceding the active release under the lock.
func (tx *AppTx) PreviousRelease() (*ReleaseSnapshot, []byte, error) {
	return tx.store.PreviousRelease(tx.app)
}

// ListReleases returns all committed release snapshots for app in meta.Releases order (newest first).
func (s *Store) ListReleases(app string) ([]ReleaseSnapshot, error) {
	_, rels, err := s.ListReleasesWithMeta(app)
	return rels, err
}

// ListReleasesWithMeta loads app metadata once and returns it alongside all committed
// release snapshots in meta.Releases order (newest first) so callers observe a consistent
// ActiveReleaseID and release list.
func (s *Store) ListReleasesWithMeta(app string) (*Meta, []ReleaseSnapshot, error) {
	meta, err := s.LoadMeta(app)
	if err != nil {
		return nil, nil, err
	}
	if len(meta.Releases) == 0 {
		return meta, nil, nil
	}
	relRoot := filepath.Join("apps", app, "releases")
	out := make([]ReleaseSnapshot, 0, len(meta.Releases))
	for _, id := range meta.Releases {
		if err := validate.ReleaseID(id); err != nil {
			return nil, nil, fmt.Errorf("invalid release id %q in meta for %q", id, app)
		}
		raw, err := s.root.ReadFile(filepath.Join(relRoot, id, "release.json"))
		if err != nil {
			return nil, nil, fmt.Errorf("read release %q for %q: %w", id, app, err)
		}
		var snap ReleaseSnapshot
		if err := json.Unmarshal(raw, &snap); err != nil {
			return nil, nil, fmt.Errorf("decode release %q for %q: %w", id, app, err)
		}
		out = append(out, snap)
	}
	return meta, slices.Clip(out), nil
}

// LoadRelease loads a specific release snapshot and its manifest bytes.
func (s *Store) LoadRelease(app, id string) (*ReleaseSnapshot, []byte, error) {
	if err := validate.AppName(app); err != nil {
		return nil, nil, err
	}
	if err := validate.ReleaseID(id); err != nil {
		return nil, nil, err
	}
	relDir := filepath.Join("apps", app, "releases", id)
	rawMeta, err := s.root.ReadFile(filepath.Join(relDir, "release.json"))
	if err != nil {
		return nil, nil, fmt.Errorf("read release %q for %q: %w", id, app, err)
	}
	var snap ReleaseSnapshot
	if err := json.Unmarshal(rawMeta, &snap); err != nil {
		return nil, nil, fmt.Errorf("decode release %q: %w", id, err)
	}
	manifestRaw, err := s.root.ReadFile(filepath.Join(relDir, "sublet.toml"))
	if err != nil {
		return nil, nil, fmt.Errorf("read manifest for release %q: %w", id, err)
	}
	return &snap, manifestRaw, nil
}

// PreviousRelease returns the committed release snapshot immediately preceding the active release.
func (s *Store) PreviousRelease(app string) (*ReleaseSnapshot, []byte, error) {
	meta, err := s.LoadMeta(app)
	if err != nil {
		return nil, nil, err
	}
	if len(meta.Releases) < 2 {
		return nil, nil, fmt.Errorf("app %q has no previous release to roll back to (found %d releases)", app, len(meta.Releases))
	}
	return s.LoadRelease(app, meta.Releases[1])
}
