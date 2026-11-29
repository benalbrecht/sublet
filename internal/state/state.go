package state

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/benalbrecht/sublet/internal/validate"
)

const (
	BasePort = 18000
	SlotBlue = "blue"
	SlotGreen = "green"
)

// Meta stores immutable per-app allocations plus active slot and secret versions.
type Meta struct {
	App           string            `toml:"app"`
	ID            int               `toml:"id"`
	UIDOffset     int               `toml:"uid_offset"`
	PortA         int               `toml:"port_a"`
	PortB         int               `toml:"port_b"`
	ActiveSlot    string            `toml:"active_slot"`
	ActiveImage   string            `toml:"active_image,omitempty"`
	ActiveSecrets map[string]string `toml:"active_secrets,omitempty"`
	SecretUpdated map[string]string `toml:"secret_updated,omitempty"`
	Maintenance   bool              `toml:"maintenance,omitempty"`
	CreatedAt     time.Time         `toml:"created_at"`
	UpdatedAt     time.Time         `toml:"updated_at"`
}

// ActivePort returns the loopback port assigned to the currently active web slot.
func (m *Meta) ActivePort() int {
	if m.ActiveSlot == SlotGreen {
		return m.PortB
	}
	return m.PortA
}

// InactiveSlot returns the alternate blue/green slot name and its port.
func (m *Meta) InactiveSlot() (string, int) {
	if m.ActiveSlot == SlotGreen {
		return SlotBlue, m.PortA
	}
	return SlotGreen, m.PortB
}

// Store manages all /srv/sublet state strictly through an *os.Root.
type Store struct {
	baseDir string
	root    *os.Root
}

// Open opens (creating if necessary) the Sublet state directory under an *os.Root.
func Open(baseDir string) (*Store, error) {
	if err := os.MkdirAll(filepath.Join(baseDir, "apps"), 0o750); err != nil {
		return nil, fmt.Errorf("create apps dir: %w", err)
	}
	root, err := os.OpenRoot(baseDir)
	if err != nil {
		return nil, fmt.Errorf("open state root %q: %w", baseDir, err)
	}
	// Pre-create apps/.alloc.lock so concurrent callers never race on initial file creation inside os.Root
	// and /srv/sublet itself can stay root-owned (0755) while apps/ is owned by sublet-runtime.
	f, err := root.OpenFile(filepath.Join("apps", ".alloc.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		_ = root.Close()
		return nil, fmt.Errorf("init apps/.alloc.lock: %w", err)
	}
	if err := f.Close(); err != nil {
		_ = root.Close()
		return nil, fmt.Errorf("close .alloc.lock: %w", err)
	}
	return &Store{baseDir: baseDir, root: root}, nil
}

// Close releases the underlying *os.Root handle.
func (s *Store) Close() error {
	if s.root == nil {
		return nil
	}
	return s.root.Close()
}

// BaseDir returns the host path of the store root (used when rendering Quadlet Volume= host paths).
func (s *Store) BaseDir() string {
	return s.baseDir
}

// Lock represents a held flock.
type Lock struct {
	file *os.File
}

// Unlock releases the flock and closes the lock file.
func (l *Lock) Unlock() error {
	if l == nil || l.file == nil {
		return nil
	}
	uErr := syscall.Flock(int(l.file.Fd()), syscall.LOCK_UN)
	cErr := l.file.Close()
	l.file = nil
	return errors.Join(uErr, cErr)
}

func (s *Store) acquireLock(relPath string) (*Lock, error) {
	f, err := s.root.OpenFile(relPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open lock %q: %w", relPath, err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("flock %q: %w", relPath, err)
	}
	return &Lock{file: f}, nil
}

// LockApp acquires the per-app exclusive flock (creating apps/<app> if needed).
func (s *Store) LockApp(app string) (*Lock, error) {
	if err := validate.AppName(app); err != nil {
		return nil, err
	}
	appDir := filepath.Join("apps", app)
	if err := s.root.MkdirAll(appDir, 0o750); err != nil {
		return nil, fmt.Errorf("mkdir %q: %w", appDir, err)
	}
	return s.acquireLock(filepath.Join(appDir, ".lock"))
}

// EnsureApp atomically loads meta.toml or allocates a new deterministic ID,
// UID offset, and port pair under the global .alloc.lock.
func (s *Store) EnsureApp(app string, uidOffsetFn func(id int) int) (*Meta, bool, error) {
	if err := validate.AppName(app); err != nil {
		return nil, false, err
	}
	if meta, err := s.LoadMeta(app); err == nil {
		return meta, false, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, false, err
	}

	lock, err := s.acquireLock(filepath.Join("apps", ".alloc.lock"))
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = lock.Unlock() }()

	// Re-check under the global lock in case a concurrent deploy allocated it first.
	if meta, err := s.LoadMeta(app); err == nil {
		return meta, false, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, false, err
	}

	nextID, err := s.nextFreeIDLocked()
	if err != nil {
		return nil, false, err
	}
	now := time.Now().UTC()
	meta := &Meta{
		App:           app,
		ID:            nextID,
		UIDOffset:     uidOffsetFn(nextID),
		PortA:         BasePort + 2*nextID,
		PortB:         BasePort + 2*nextID + 1,
		ActiveSlot:    SlotBlue,
		ActiveSecrets: map[string]string{},
		SecretUpdated: map[string]string{},
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	if err := s.root.MkdirAll(filepath.Join("apps", app, "volumes"), 0o750); err != nil {
		return nil, false, fmt.Errorf("create app dirs: %w", err)
	}
	if err := s.SaveMeta(meta); err != nil {
		return nil, false, err
	}
	return meta, true, nil
}

func (s *Store) nextFreeIDLocked() (int, error) {
	f, err := s.root.Open("apps")
	if err != nil {
		return 0, fmt.Errorf("open apps dir: %w", err)
	}
	defer f.Close()

	entries, err := f.ReadDir(-1)
	if err != nil {
		return 0, fmt.Errorf("readdir apps: %w", err)
	}
	used := make(map[int]struct{}, len(entries))
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		meta, err := s.LoadMeta(e.Name())
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return 0, fmt.Errorf("read meta for %q: %w", e.Name(), err)
		}
		used[meta.ID] = struct{}{}
	}
	for id := 1; ; id++ {
		if _, exists := used[id]; !exists {
			return id, nil
		}
	}
}

// LoadMeta reads apps/<app>/meta.toml through *os.Root.
func (s *Store) LoadMeta(app string) (*Meta, error) {
	if err := validate.AppName(app); err != nil {
		return nil, err
	}
	data, err := s.root.ReadFile(filepath.Join("apps", app, "meta.toml"))
	if err != nil {
		return nil, err
	}
	var m Meta
	if err := toml.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("decode meta.toml for %q: %w", app, err)
	}
	if m.ActiveSecrets == nil {
		m.ActiveSecrets = map[string]string{}
	}
	if m.SecretUpdated == nil {
		m.SecretUpdated = map[string]string{}
	}
	return &m, nil
}

// SaveMeta atomically writes apps/<app>/meta.toml through *os.Root.
func (s *Store) SaveMeta(m *Meta) error {
	if err := validate.AppName(m.App); err != nil {
		return err
	}
	m.UpdatedAt = time.Now().UTC()
	var buf bytes.Buffer
	if err := toml.NewEncoder(&buf).Encode(m); err != nil {
		return fmt.Errorf("encode meta.toml: %w", err)
	}
	return s.WriteFileAtomic(filepath.Join("apps", m.App, "meta.toml"), buf.Bytes(), 0o600)
}

// SaveManifest atomically saves the last deployed sublet.toml for an app.
func (s *Store) SaveManifest(app string, raw []byte) error {
	if err := validate.AppName(app); err != nil {
		return err
	}
	return s.WriteFileAtomic(filepath.Join("apps", app, "sublet.toml"), raw, 0o600)
}

// EnsureVolumeDir creates apps/<app>/volumes/<name> inside *os.Root and reports
// the host path and whether the directory was newly created.
func (s *Store) EnsureVolumeDir(app, volName string) (hostPath string, created bool, err error) {
	if err := validate.AppName(app); err != nil {
		return "", false, err
	}
	if err := validate.VolumeName(volName); err != nil {
		return "", false, err
	}
	rel := filepath.Join("apps", app, "volumes", volName)
	if _, statErr := s.root.Stat(rel); statErr == nil {
		return filepath.Join(s.baseDir, rel), false, nil
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return "", false, statErr
	}
	if err := s.root.MkdirAll(rel, 0o700); err != nil {
		return "", false, fmt.Errorf("create volume dir %q: %w", rel, err)
	}
	return filepath.Join(s.baseDir, rel), true, nil
}

// VolumeHostPath returns the validated host path for an app's volume.
func (s *Store) VolumeHostPath(app, volName string) (string, error) {
	if err := validate.AppName(app); err != nil {
		return "", err
	}
	if err := validate.VolumeName(volName); err != nil {
		return "", err
	}
	return filepath.Join(s.baseDir, "apps", app, "volumes", volName), nil
}

// ListApps returns all apps with a meta.toml in sorted order.
func (s *Store) ListApps() ([]*Meta, error) {
	f, err := s.root.Open("apps")
	if err != nil {
		return nil, err
	}
	defer f.Close()

	entries, err := f.ReadDir(-1)
	if err != nil {
		return nil, err
	}
	byName := make(map[string]*Meta, len(entries))
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		meta, err := s.LoadMeta(e.Name())
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, err
		}
		byName[meta.App] = meta
	}
	out := make([]*Meta, 0, len(byName))
	for _, name := range slices.Sorted(maps.Keys(byName)) {
		out = append(out, byName[name])
	}
	return out, nil
}

// PurgeApp deletes apps/<app> (including volumes and state) inside *os.Root.
func (s *Store) PurgeApp(app string) error {
	if err := validate.AppName(app); err != nil {
		return err
	}
	if err := s.root.RemoveAll(filepath.Join("apps", app)); err != nil {
		return fmt.Errorf("purge app %q: %w", app, err)
	}
	return nil
}

// WriteFileAtomic writes data to a temp file inside *os.Root, syncs, chmods, and renames it.
func (s *Store) WriteFileAtomic(relPath string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(relPath)
	if dir != "." && dir != "" {
		if err := s.root.MkdirAll(dir, 0o750); err != nil {
			return fmt.Errorf("mkdir %q: %w", dir, err)
		}
	}
	tmpPath := fmt.Sprintf("%s.tmp.%d", relPath, time.Now().UnixNano())
	f, err := s.root.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_EXCL, mode)
	if err != nil {
		return fmt.Errorf("create temp %q: %w", tmpPath, err)
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = s.root.Remove(tmpPath)
		}
	}()
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return fmt.Errorf("write temp %q: %w", tmpPath, err)
	}
	if err := f.Chmod(mode); err != nil {
		_ = f.Close()
		return fmt.Errorf("chmod temp %q: %w", tmpPath, err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("sync temp %q: %w", tmpPath, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close temp %q: %w", tmpPath, err)
	}
	if err := s.root.Rename(tmpPath, relPath); err != nil {
		return fmt.Errorf("rename %q -> %q: %w", tmpPath, relPath, err)
	}
	cleanup = false
	return nil
}
