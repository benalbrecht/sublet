package state

import (
	"cmp"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"time"

	"github.com/benalbrecht/sublet/internal/atomicfile"
	"github.com/benalbrecht/sublet/internal/validate"
)

// DefaultReleaseRetention is the number of release snapshots retained per app
// (aligned with prune.DefaultKeepRollbackTags so every listed release has a local image).
const DefaultReleaseRetention = 3

var releaseIDRe = regexp.MustCompile(`^[0-9]{1,12}$`)

// ReleaseSnapshot captures the immutable inputs of a successful deploy for rollback.
type ReleaseSnapshot struct {
	ID         string    `json:"id"`
	App        string    `json:"app"`
	Image      string    `json:"image"`
	LocalImage bool      `json:"local_image,omitzero"`
	ImageUID   int       `json:"image_uid,omitzero"`
	ImageGID   int       `json:"image_gid,omitzero"`
	GitSHA     string    `json:"git_sha,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
}

// LoadManifest reads apps/<app>/sublet.toml through *os.Root.
func (s *Store) LoadManifest(app string) ([]byte, error) {
	if err := validate.AppName(app); err != nil {
		return nil, err
	}
	return s.root.ReadFile(filepath.Join("apps", app, "sublet.toml"))
}

// SaveRelease records a monotonic release snapshot under apps/<app>/releases/<id>/
// while holding the per-app flock, and prunes old snapshots beyond keepN.
func (tx *AppTx) SaveRelease(snap ReleaseSnapshot, manifestRaw []byte, keepN int) (*ReleaseSnapshot, error) {
	if len(manifestRaw) == 0 {
		return nil, fmt.Errorf("release snapshot for %q requires non-empty manifest", tx.app)
	}
	if keepN <= 0 {
		keepN = DefaultReleaseRetention
	}

	existing, err := tx.store.ListReleases(tx.app)
	if err != nil {
		return nil, err
	}
	nextNum := 1
	if len(existing) > 0 {
		if n, err := strconv.Atoi(existing[0].ID); err == nil {
			nextNum = n + 1
		}
	}

	snap.ID = fmt.Sprintf("%06d", nextNum)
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

	// Prune releases older than keepN.
	updated, err := tx.store.ListReleases(tx.app)
	if err == nil && len(updated) > keepN {
		for _, old := range updated[keepN:] {
			_ = tx.store.root.RemoveAll(filepath.Join("apps", tx.app, "releases", old.ID))
		}
	}
	return &snap, nil
}

// ListReleases returns all release snapshots for the locked app, newest first.
func (tx *AppTx) ListReleases() ([]ReleaseSnapshot, error) {
	return tx.store.ListReleases(tx.app)
}

// LoadRelease loads a specific release snapshot and its manifest bytes under the lock.
func (tx *AppTx) LoadRelease(id string) (*ReleaseSnapshot, []byte, error) {
	return tx.store.LoadRelease(tx.app, id)
}

// PreviousRelease returns the release snapshot immediately preceding the latest release under the lock.
func (tx *AppTx) PreviousRelease() (*ReleaseSnapshot, []byte, error) {
	return tx.store.PreviousRelease(tx.app)
}

// ListReleases returns all release snapshots for app, ordered numerically newest first.
func (s *Store) ListReleases(app string) ([]ReleaseSnapshot, error) {
	if err := validate.AppName(app); err != nil {
		return nil, err
	}
	relRoot := filepath.Join("apps", app, "releases")
	f, err := s.root.Open(relRoot)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("open releases dir: %w", err)
	}
	defer f.Close()

	entries, err := f.ReadDir(-1)
	if err != nil {
		return nil, err
	}
	type numberedID struct {
		num int
		raw string
	}
	var ids []numberedID
	for _, e := range entries {
		if e.IsDir() && releaseIDRe.MatchString(e.Name()) {
			n, err := strconv.Atoi(e.Name())
			if err != nil {
				continue
			}
			ids = append(ids, numberedID{num: n, raw: e.Name()})
		}
	}
	slices.SortFunc(ids, func(a, b numberedID) int {
		if c := cmp.Compare(b.num, a.num); c != 0 {
			return c
		}
		return cmp.Compare(b.raw, a.raw)
	})

	out := make([]ReleaseSnapshot, 0, len(ids))
	for _, id := range ids {
		raw, err := s.root.ReadFile(filepath.Join(relRoot, id.raw, "release.json"))
		if err != nil {
			continue
		}
		var snap ReleaseSnapshot
		if err := json.Unmarshal(raw, &snap); err != nil {
			continue
		}
		out = append(out, snap)
	}
	return out, nil
}

// LoadRelease loads a specific release snapshot and its manifest bytes.
func (s *Store) LoadRelease(app, id string) (*ReleaseSnapshot, []byte, error) {
	if err := validate.AppName(app); err != nil {
		return nil, nil, err
	}
	if !releaseIDRe.MatchString(id) {
		return nil, nil, fmt.Errorf("invalid release id %q", id)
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

// PreviousRelease returns the release snapshot immediately preceding the latest release.
func (s *Store) PreviousRelease(app string) (*ReleaseSnapshot, []byte, error) {
	list, err := s.ListReleases(app)
	if err != nil {
		return nil, nil, err
	}
	if len(list) < 2 {
		return nil, nil, fmt.Errorf("app %q has no previous release to roll back to (found %d releases)", app, len(list))
	}
	return s.LoadRelease(app, list[1].ID)
}
