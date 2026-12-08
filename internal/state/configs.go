package state

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/benalbrecht/sublet/internal/atomicfile"
	"github.com/benalbrecht/sublet/internal/validate"
)

// ConfigDir returns the validated host path for an app's content-addressed config files directory.
func (s *Store) ConfigDir(app string) (string, error) {
	if err := validate.AppName(app); err != nil {
		return "", err
	}
	return filepath.Join(s.baseDir, "apps", app, "configs"), nil
}

// ConfigFileHostPath returns the validated host path for a single content-addressed config file.
func (s *Store) ConfigFileHostPath(app, hash string) (string, error) {
	if err := validate.AppName(app); err != nil {
		return "", err
	}
	if !validate.IsSHA256Hex(hash) {
		return "", fmt.Errorf("invalid config file hash %q", hash)
	}
	return filepath.Join(s.baseDir, "apps", app, "configs", hash), nil
}

// WriteConfigFiles stores raw config file payloads content-addressed under
// apps/<app>/configs/<64-hex-sha256> with file mode 0444 inside a 0750 directory via *os.Root.
// Returns normalized rel_source_path -> 64-hex-sha256.
func (tx *AppTx) WriteConfigFiles(files map[string][]byte) (map[string]string, error) {
	if len(files) == 0 {
		return nil, nil
	}
	rel := filepath.Join("apps", tx.app, "configs")
	if err := tx.store.root.MkdirAll(rel, 0o750); err != nil {
		return nil, fmt.Errorf("create configs dir %q: %w", rel, err)
	}
	configsRoot, err := tx.store.root.OpenRoot(rel)
	if err != nil {
		return nil, fmt.Errorf("open configs dir %q: %w", rel, err)
	}
	defer func() { _ = configsRoot.Close() }()

	if dirF, dErr := configsRoot.Open("."); dErr == nil {
		_ = dirF.Chmod(0o750)
		_ = dirF.Close()
	}

	deployed := make(map[string]string, len(files))
	for _, src := range slices.Sorted(maps.Keys(files)) {
		if err := validate.RelativePath(src); err != nil {
			return nil, fmt.Errorf("config file %q: %w", src, err)
		}
		data := files[src]
		sum := sha256.Sum256(data)
		hash := hex.EncodeToString(sum[:])
		if err := atomicfile.Write(configsRoot, hash, data, 0o444); err != nil {
			return nil, fmt.Errorf("write config file %q (%s): %w", src, hash, err)
		}
		deployed[src] = hash
	}
	return deployed, nil
}

// HasConfigsDir reports whether apps/<app>/configs exists on disk.
func (tx *AppTx) HasConfigsDir() bool {
	_, err := tx.store.root.Stat(filepath.Join("apps", tx.app, "configs"))
	return err == nil
}

// VerifyConfigFiles checks via *os.Root that every hash in deployedFiles exists as a regular
// file under apps/<app>/configs/. Used as a preflight before stopping live units on rollback/redeploy.
func (tx *AppTx) VerifyConfigFiles(deployedFiles map[string]string) error {
	if len(deployedFiles) == 0 {
		return nil
	}
	rel := filepath.Join("apps", tx.app, "configs")
	configsRoot, err := tx.store.root.OpenRoot(rel)
	if err != nil {
		return fmt.Errorf("open configs dir for app %q: %w", tx.app, err)
	}
	defer func() { _ = configsRoot.Close() }()

	for _, src := range slices.Sorted(maps.Keys(deployedFiles)) {
		hash := deployedFiles[src]
		if !validate.IsSHA256Hex(hash) {
			return fmt.Errorf("config file %q has invalid sha256 hash %q", src, hash)
		}
		fi, err := configsRoot.Stat(hash)
		if err != nil {
			return fmt.Errorf("missing config file %q (%s) on disk: %w", src, hash, err)
		}
		if !fi.Mode().IsRegular() {
			return fmt.Errorf("config file %q (%s) is not a regular file", src, hash)
		}
	}
	return nil
}

// PruneUnusedConfigs removes 64-hex SHA-256 files under apps/<app>/configs/ that are not in
// keepHashes. Non-hash entries (such as atomicfile .tmp. files) are skipped so they can be
// safely reaped by SweepStaleConfigTemps after the grace window.
func (tx *AppTx) PruneUnusedConfigs(keepHashes map[string]struct{}) ([]string, error) {
	rel := filepath.Join("apps", tx.app, "configs")
	configsRoot, err := tx.store.root.OpenRoot(rel)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("open configs dir for app %q: %w", tx.app, err)
	}
	defer func() { _ = configsRoot.Close() }()

	dirF, err := configsRoot.Open(".")
	if err != nil {
		return nil, err
	}
	defer func() { _ = dirF.Close() }()

	entries, err := dirF.ReadDir(-1)
	if err != nil {
		return nil, err
	}
	var removed []string
	for _, e := range entries {
		name := e.Name()
		if !validate.IsSHA256Hex(name) {
			continue
		}
		if _, keep := keepHashes[name]; keep {
			continue
		}
		if err := configsRoot.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
			return removed, fmt.Errorf("remove unused config file %q: %w", name, err)
		}
		removed = append(removed, name)
	}
	slices.Sort(removed)
	return removed, nil
}

// SweepStaleConfigTemps reaps stale atomicfile .tmp. orphans under apps/<app>/configs/.
func (tx *AppTx) SweepStaleConfigTemps(maxAge time.Duration, now time.Time) ([]string, error) {
	rel := filepath.Join("apps", tx.app, "configs")
	configsRoot, err := tx.store.root.OpenRoot(rel)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("open configs dir for app %q: %w", tx.app, err)
	}
	defer func() { _ = configsRoot.Close() }()
	return atomicfile.SweepStaleTemps(configsRoot, ".", maxAge, now)
}
