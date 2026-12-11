package state

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/benalbrecht/sublet/internal/atomicfile"
	"github.com/benalbrecht/sublet/internal/subid"
	"github.com/benalbrecht/sublet/internal/validate"
)

const (
	BasePort = 18000
	// MaxAppID is the upper bound for monotonic app ID allocation (1..1000),
	// matching sublet-runtime's 65,536,000 subordinate UID pool (1,000 x 65,536 slices).
	MaxAppID = 1000
	// MinAppPort is the lowest loopback port allocated to app web slots.
	MinAppPort = BasePort + 2
	// MaxAppPort is the highest loopback port allocated to app web slots (5,000 pairs = 10,000 ports,
	// decoupled from MaxAppID and strictly below Linux's default ephemeral range 32768..60999).
	MaxAppPort = 28001
)

// IsReservedAppPort reports whether port falls inside Sublet's loopback app port pool [MinAppPort..MaxAppPort].
func IsReservedAppPort(port int) bool {
	return port >= MinAppPort && port <= MaxAppPort
}

// PortPair holds the blue (PortA) and green (PortB) loopback host ports for one container port.
type PortPair struct {
	PortA int `toml:"port_a"`
	PortB int `toml:"port_b"`
}

// PortFor returns the loopback host port for slot.
func (p PortPair) PortFor(slot Slot) int {
	if slot == SlotGreen {
		return p.PortB
	}
	return p.PortA
}

// Slot identifies one of an app's two blue/green loopback ports and web Quadlet slots.
type Slot string

const (
	SlotBlue  Slot = "blue"
	SlotGreen Slot = "green"
)

// Valid reports whether s is a legal blue/green slot.
func (s Slot) Valid() bool {
	return s == SlotBlue || s == SlotGreen
}

// Other returns the alternate blue/green slot.
func (s Slot) Other() Slot {
	if s == SlotGreen {
		return SlotBlue
	}
	return SlotGreen
}

func (s Slot) String() string {
	return string(s)
}

// AppStatus captures the explicit operational lifecycle state of an app.
type AppStatus string

const (
	StatusUndeployed  AppStatus = "undeployed"
	StatusRunning     AppStatus = "running"
	StatusMaintenance AppStatus = "maintenance"
	StatusStopped     AppStatus = "stopped"
	StatusFailed      AppStatus = "failed"
	StatusPurging     AppStatus = "purging"
)

// ErrAppNotFound is returned when a state operation targets an app whose metadata does not exist.
var ErrAppNotFound = errors.New("app not found")

// ErrAppPurging is returned when a non-purge mutation targets an app in StatusPurging.
var ErrAppPurging = errors.New("app is currently being purged")

// ErrNotPurging is returned by FinalizePurge when the target app exists but is not in StatusPurging.
var ErrNotPurging = errors.New("app is not in purging state")

func wrapAppNotFound(app string, err error) error {
	if errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("app %q: %w (%w)", app, ErrAppNotFound, err)
	}
	return err
}

// Meta stores per-app allocations plus active slot, status, release ring,
// volume owners, and secret versions.
type Meta struct {
	App             string              `toml:"app"`
	ID              int                 `toml:"id"`
	UIDOffset       int                 `toml:"uid_offset"`
	Ports           map[string]PortPair `toml:"ports,omitempty"`
	ActiveSlot      Slot                `toml:"active_slot"`
	ActiveImage     string              `toml:"active_image,omitempty"`
	ActiveReleaseID string              `toml:"active_release_id,omitempty"`
	Releases        []string            `toml:"releases,omitempty"`
	VolumeOwners    map[string]string   `toml:"volume_owners,omitempty"`
	Status          AppStatus           `toml:"status"`
	ActiveSecrets   map[string]string   `toml:"active_secrets,omitempty"`
	SecretUpdated   map[string]string   `toml:"secret_updated,omitempty"`
	Maintenance     bool                `toml:"maintenance,omitempty"`
	CreatedAt       time.Time           `toml:"created_at"`
	UpdatedAt       time.Time           `toml:"updated_at"`
}

// PortFor returns the loopback host port assigned to containerPort on slot.
func (m *Meta) PortFor(slot Slot, containerPort int) (int, bool) {
	if m == nil {
		return 0, false
	}
	pair, ok := m.Ports[strconv.Itoa(containerPort)]
	if !ok {
		return 0, false
	}
	return pair.PortFor(slot), true
}

// ActivePorts returns a containerPort -> hostPort map for the currently active web slot.
func (m *Meta) ActivePorts() map[int]int {
	if m == nil || len(m.Ports) == 0 {
		return nil
	}
	out := make(map[int]int, len(m.Ports))
	for k, pair := range m.Ports {
		if cp, err := strconv.Atoi(k); err == nil && cp > 0 {
			out[cp] = pair.PortFor(m.ActiveSlot)
		}
	}
	return out
}

// AllAllocatedPorts returns a sorted slice of all loopback host ports (blue and green) allocated to m.
func (m *Meta) AllAllocatedPorts() []int {
	if m == nil || len(m.Ports) == 0 {
		return nil
	}
	out := make([]int, 0, len(m.Ports)*2)
	for _, pair := range m.Ports {
		if pair.PortA > 0 {
			out = append(out, pair.PortA)
		}
		if pair.PortB > 0 {
			out = append(out, pair.PortB)
		}
	}
	slices.Sort(out)
	return out
}

// Clone returns a deep copy of Meta so callers can mutate candidate states safely.
func (m *Meta) Clone() *Meta {
	if m == nil {
		return nil
	}
	cp := *m
	cp.Ports = maps.Clone(m.Ports)
	cp.ActiveSecrets = maps.Clone(m.ActiveSecrets)
	cp.SecretUpdated = maps.Clone(m.SecretUpdated)
	cp.Releases = slices.Clone(m.Releases)
	cp.VolumeOwners = maps.Clone(m.VolumeOwners)
	return &cp
}

// Store manages all /var/lib/sublet state strictly through an *os.Root.
// Mutating operations are exposed only on *AppTx via WithExistingApp / WithEnsuredApp
// so callers cannot modify app state without holding the per-app exclusive flock.
type Store struct {
	baseDir string
	root    *os.Root
	// EgressUIDMapDir optionally overrides where uidmap.json is written.
	// When empty, Store writes egress/uidmap.json inside its *os.Root (<baseDir>/egress/uidmap.json).
	EgressUIDMapDir string
	// PortAvailable optionally overrides the 127.0.0.1 TCP bind-probe used when allocating
	// PortA/PortB under .alloc.lock. When nil, a live loopback listen probe is performed.
	PortAvailable func(port int) bool
	// SubIDProvider returns the host's live subordinate ID starts for sublet-runtime.
	SubIDProvider func() (uidStart, gidStart int, ok bool)
	// PIDAlive optionally overrides the live-PID probe used to garbage-collect stale
	// domain claims from crashed processes. When nil, syscall.Kill(pid, 0) == nil is used.
	PIDAlive func(pid int) bool
	// BootID optionally overrides reading the host boot identity (Linux /proc/sys/kernel/random/boot_id).
	BootID func() (string, error)
	// PIDStartTime optionally overrides reading a PID's start time (Linux /proc/<pid>/stat field 22).
	// Return os.ErrNotExist when the process is confirmed gone; any other error is treated fail-closed.
	PIDStartTime func(pid int) (uint64, error)
	// RouteDomains optionally returns the Host(...) domains currently present in
	// Traefik's apps.d/<app>.yml (exists=false only when the route file is absent).
	// When nil, Store reads traefik/apps.d/<app>.yml directly through its *os.Root.
	RouteDomains func(app string) (domains []string, exists bool, err error)
	// OnPurgeBarrier is a test-only void callback invoked at named boundaries inside
	// finalizePurgingAppLocked when testing.Testing() is true.
	OnPurgeBarrier func(stage string, app string)
	// BeforeAppLock is a test-only callback invoked after a successful ensureApp
	// and before the per-app lock acquisition. Tests use it to delete the just
	// published app so WithEnsuredAppTracked's retry allocates again.
	BeforeAppLock func(app string)
}

// AppTx is a lock-capability handle representing a held per-app exclusive flock.
type AppTx struct {
	store   *Store
	app     string
	meta    *Meta
	created bool
}

// Meta returns the current in-memory metadata loaded under the per-app lock.
func (tx *AppTx) Meta() *Meta { return tx.meta }

// Created reports whether WithEnsuredApp allocated this app for the first time.
func (tx *AppTx) Created() bool { return tx.created }

// SyncAppDir fsyncs the locked app's directory inside the app-lock critical section so any
// previously renamed meta.toml is guaranteed durable before destructive cleanup proceeds.
func (tx *AppTx) SyncAppDir() error {
	return tx.store.SyncAppDir(tx.app)
}

// SyncAppDir fsyncs apps/<app> so any previously renamed meta.toml in that directory
// is guaranteed durable across power loss before domain reassignment or cleanup proceeds.
func (s *Store) SyncAppDir(app string) error {
	if err := validate.AppName(app); err != nil {
		return err
	}
	return atomicfile.SyncDir(s.root, filepath.Join("apps", app))
}

// Open opens (creating if necessary) the Sublet state directory under an *os.Root.
func Open(baseDir string) (*Store, error) {
	if err := os.MkdirAll(filepath.Join(baseDir, "apps", ".locks"), 0o750); err != nil {
		return nil, fmt.Errorf("create apps dir: %w", err)
	}
	root, err := os.OpenRoot(baseDir)
	if err != nil {
		return nil, fmt.Errorf("open state root %q: %w", baseDir, err)
	}
	// Pre-create apps/.alloc.lock so concurrent callers never race on initial file creation inside os.Root
	// and /var/lib/sublet itself can stay root-owned (0755) while apps/ is owned by sublet-runtime.
	f, err := root.OpenFile(filepath.Join("apps", ".alloc.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		_ = root.Close()
		return nil, fmt.Errorf("init apps/.alloc.lock: %w", err)
	}
	if err := f.Close(); err != nil {
		_ = root.Close()
		return nil, fmt.Errorf("close .alloc.lock: %w", err)
	}
	return &Store{baseDir: baseDir, root: root, SubIDProvider: func() (int, int, bool) {
		return subid.LookupUserStarts("sublet-runtime")
	}}, nil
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

type flockHandle struct {
	file *os.File
}

func (l *flockHandle) unlock() error {
	if l == nil || l.file == nil {
		return nil
	}
	uErr := syscall.Flock(int(l.file.Fd()), syscall.LOCK_UN)
	cErr := l.file.Close()
	l.file = nil
	return errors.Join(uErr, cErr)
}

func (s *Store) acquireLock(relPath string) (*flockHandle, error) {
	f, err := s.root.OpenFile(relPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open lock %q: %w", relPath, err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("flock %q: %w", relPath, err)
	}
	return &flockHandle{file: f}, nil
}

// appLockRelPath stores per-app lock files outside apps/<app>/ so RemoveAll("apps/<app>")
// never unlinks an in-use lock inode and concurrent lockers never re-create files inside a
// directory being purged (eliminating both the POSIX flock+unlink inode race and ENOTEMPTY).
func appLockRelPath(app string) string {
	return filepath.Join("apps", ".locks", app+".lock")
}

// WithAppLock acquires the per-app exclusive flock (apps/.locks/<app>.lock) before
// inspecting meta.toml, then invokes fn with either a live *AppTx (including StatusPurging)
// or a nil tx and the LoadMeta error (e.g. os.ErrNotExist or TOML decode error).
// Callers MUST NOT acquire .alloc.lock inside fn.
func (s *Store) WithAppLock(app string, fn func(tx *AppTx, metaErr error) error) error {
	if err := validate.AppName(app); err != nil {
		return err
	}
	lock, err := s.acquireLock(appLockRelPath(app))
	if err != nil {
		return err
	}
	defer func() { _ = lock.unlock() }()

	meta, err := s.LoadMeta(app)
	if err != nil {
		return fn(nil, err)
	}
	return fn(&AppTx{store: s, app: app, meta: meta}, nil)
}

// TryWithAppLock is the non-blocking counterpart to WithAppLock. When another operation
// currently holds apps/.locks/<app>.lock, it returns (true, nil) without invoking fn.
// Callers MUST NOT acquire .alloc.lock inside fn.
func (s *Store) TryWithAppLock(app string, fn func(tx *AppTx, metaErr error) error) (bool, error) {
	if err := validate.AppName(app); err != nil {
		return false, err
	}
	lock, busy, err := s.tryAcquireAppLock(app)
	if err != nil {
		return false, err
	}
	if busy {
		return true, nil
	}
	defer func() { _ = lock.unlock() }()

	meta, loadErr := s.LoadMeta(app)
	if loadErr != nil {
		return false, fn(nil, loadErr)
	}
	return false, fn(&AppTx{store: s, app: app, meta: meta}, nil)
}

// WithExistingApp acquires the per-app exclusive flock for an already allocated app
// (never creating apps/<app> for typos or nonexistent apps), rejects apps in StatusPurging
// with ErrAppPurging, and runs fn with *AppTx.
func (s *Store) WithExistingApp(app string, fn func(tx *AppTx) error) error {
	if err := validate.AppName(app); err != nil {
		return err
	}
	metaPath := filepath.Join("apps", app, "meta.toml")
	if _, err := s.root.Stat(metaPath); err != nil {
		return wrapAppNotFound(app, err)
	}
	lock, err := s.acquireLock(appLockRelPath(app))
	if err != nil {
		return err
	}
	defer func() { _ = lock.unlock() }()

	meta, err := s.LoadMeta(app)
	if err != nil {
		return wrapAppNotFound(app, err)
	}
	if meta.Status == StatusPurging {
		return fmt.Errorf("app %q: %w", app, ErrAppPurging)
	}
	return fn(&AppTx{store: s, app: app, meta: meta})
}

// WithAppForPurge acquires ONLY the per-app exclusive flock (never .alloc.lock) for an
// existing app and allows entry even when meta.Status == StatusPurging so failed purges
// can be retried cleanly without stalling other apps across slow systemd stops.
func (s *Store) WithAppForPurge(app string, fn func(tx *AppTx) error) error {
	if err := validate.AppName(app); err != nil {
		return err
	}
	metaPath := filepath.Join("apps", app, "meta.toml")
	if _, err := s.root.Stat(metaPath); err != nil {
		return wrapAppNotFound(app, err)
	}
	lock, err := s.acquireLock(appLockRelPath(app))
	if err != nil {
		return err
	}
	defer func() { _ = lock.unlock() }()

	meta, err := s.LoadMeta(app)
	if err != nil {
		return wrapAppNotFound(app, err)
	}
	return fn(&AppTx{store: s, app: app, meta: meta})
}

// WithEnsuredApp atomically allocates app (if missing) under .alloc.lock, acquires the
// per-app exclusive flock, reloads the latest Meta, rejects apps in StatusPurging with
// ErrAppPurging, and runs fn with *AppTx.
func (s *Store) WithEnsuredApp(app string, uidOffsetFn func(id int) int, fn func(tx *AppTx) error) error {
	_, err := s.WithEnsuredAppPortsTracked(app, uidOffsetFn, nil, fn)
	return err
}

// WithEnsuredAppTracked behaves like WithEnsuredApp and reports how many times
// ensureApp published an initial meta.toml during this call.
func (s *Store) WithEnsuredAppTracked(app string, uidOffsetFn func(id int) int, fn func(tx *AppTx) error) (allocations int, err error) {
	return s.WithEnsuredAppPortsTracked(app, uidOffsetFn, nil, fn)
}

// WithEnsuredAppPorts behaves like WithEnsuredApp while ensuring loopback port pairs
// exist in Meta.Ports for every container port in containerPorts.
func (s *Store) WithEnsuredAppPorts(app string, uidOffsetFn func(id int) int, containerPorts []int, fn func(tx *AppTx) error) error {
	_, err := s.WithEnsuredAppPortsTracked(app, uidOffsetFn, containerPorts, fn)
	return err
}

// WithEnsuredAppPortsTracked behaves like WithEnsuredAppPorts and reports how many times
// ensureApp published an initial meta.toml during this call. The count stays
// accurate when a later write fails, when the app is StatusPurging, and when a
// concurrent purge deletes the app before the per-app lock is acquired: the
// retry publishes another file and increments the count again.
func (s *Store) WithEnsuredAppPortsTracked(app string, uidOffsetFn func(id int) int, containerPorts []int, fn func(tx *AppTx) error) (allocations int, err error) {
	if err := validate.AppName(app); err != nil {
		return 0, err
	}
	normPorts, err := normalizeContainerPorts(containerPorts)
	if err != nil {
		return 0, err
	}
	for {
		_, created, err := s.ensureApp(app, uidOffsetFn, normPorts)
		if created {
			allocations++
		}
		if err != nil {
			return allocations, err
		}
		if testing.Testing() && s.BeforeAppLock != nil {
			s.BeforeAppLock(app)
		}
		lock, err := s.acquireLock(appLockRelPath(app))
		if err != nil {
			return allocations, err
		}
		meta, err := s.LoadMeta(app)
		if err != nil {
			_ = lock.unlock()
			if errors.Is(err, os.ErrNotExist) {
				// A concurrent PurgeApp/FinalizePurge deleted apps/<app> before we acquired
				// the per-app lock; loop and re-allocate cleanly.
				continue
			}
			return allocations, err
		}
		if meta.Status == StatusPurging {
			_ = lock.unlock()
			return allocations, fmt.Errorf("app %q: %w", app, ErrAppPurging)
		}
		defer func() { _ = lock.unlock() }()
		return allocations, fn(&AppTx{store: s, app: app, meta: meta, created: created})
	}
}

// EnsurePorts ensures loopback port pairs exist in Meta.Ports for every container port
// in containerPorts for an existing app, acquiring .alloc.lock then app.lock in strict order.
func (s *Store) EnsurePorts(app string, containerPorts []int) error {
	if err := validate.AppName(app); err != nil {
		return err
	}
	normPorts, err := normalizeContainerPorts(containerPorts)
	if err != nil {
		return err
	}
	if len(normPorts) == 0 {
		return nil
	}
	if meta, err := s.LoadMeta(app); err == nil {
		if meta.Status == StatusPurging {
			return fmt.Errorf("app %q: %w", app, ErrAppPurging)
		}
		if metaHasAllPorts(meta, normPorts) {
			return nil
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	} else {
		return wrapAppNotFound(app, err)
	}

	allocLock, err := s.acquireLock(filepath.Join("apps", ".alloc.lock"))
	if err != nil {
		return err
	}
	defer func() { _ = allocLock.unlock() }()

	appLock, err := s.acquireLock(appLockRelPath(app))
	if err != nil {
		return err
	}
	defer func() { _ = appLock.unlock() }()

	meta, err := s.LoadMeta(app)
	if err != nil {
		return wrapAppNotFound(app, err)
	}
	if meta.Status == StatusPurging {
		return fmt.Errorf("app %q: %w", app, ErrAppPurging)
	}
	if metaHasAllPorts(meta, normPorts) {
		return nil
	}
	allocSt, err := s.loadAllocStateLocked()
	if err != nil {
		return err
	}
	return s.allocateMissingPortsLocked(allocSt, meta, normPorts)
}

func normalizeContainerPorts(ports []int) ([]int, error) {
	if len(ports) == 0 {
		return nil, nil
	}
	out := make([]int, 0, len(ports))
	for _, p := range ports {
		if p < 1 || p > 65535 {
			return nil, fmt.Errorf("invalid container port %d: must be 1..65535", p)
		}
		out = append(out, p)
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

func metaHasAllPorts(meta *Meta, containerPorts []int) bool {
	if meta == nil {
		return false
	}
	for _, cp := range containerPorts {
		if _, ok := meta.Ports[strconv.Itoa(cp)]; !ok {
			return false
		}
	}
	return true
}

func (s *Store) ensureApp(app string, uidOffsetFn func(id int) int, containerPorts []int) (*Meta, bool, error) {
	if meta, err := s.LoadMeta(app); err == nil {
		if s.uidMapHasApp(app, meta.UIDOffset) && metaHasAllPorts(meta, containerPorts) {
			return meta, false, s.VerifySubIDStarts()
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, false, err
	}

	lock, err := s.acquireLock(filepath.Join("apps", ".alloc.lock"))
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = lock.unlock() }()

	allocSt, err := s.loadAllocStateLocked()
	if err != nil {
		return nil, false, err
	}
	if err := s.verifySubIDStarts(allocSt.SubUIDStart, allocSt.SubGIDStart); err != nil {
		return nil, false, err
	}
	// Re-check under the global lock in case a concurrent deploy allocated it first,
	// or a prior allocation wrote meta.toml before failing to write uidmap.json.
	if meta, err := s.LoadMeta(app); err == nil {
		existing, purged, err := s.ensureExistingAppLocked(app, allocSt, meta, containerPorts)
		if err != nil {
			return nil, false, err
		}
		if !purged {
			return existing, false, nil
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, false, err
	}

	nextID, portMap, nextAllocSt, err := s.allocateIDAndPortsLocked(allocSt, containerPorts)
	if err != nil {
		return nil, false, err
	}
	now := time.Now().UTC()
	meta := &Meta{
		App:           app,
		ID:            nextID,
		UIDOffset:     uidOffsetFn(nextID),
		Ports:         portMap,
		ActiveSlot:    SlotBlue,
		Status:        StatusUndeployed,
		VolumeOwners:  map[string]string{},
		ActiveSecrets: map[string]string{},
		SecretUpdated: map[string]string{},
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	// Acquire the per-app lock (preserving .alloc.lock -> app.lock order) before
	// publishing meta.toml so concurrent WithExistingApp/WithAppForPurge callers
	// cannot race their SaveMeta temp files against saveMetaUnlocked's temp sweep.
	appLock, err := s.acquireLock(appLockRelPath(app))
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = appLock.unlock() }()

	if err := s.root.MkdirAll(filepath.Join("apps", app, "volumes"), 0o750); err != nil {
		return nil, false, fmt.Errorf("create app dirs: %w", err)
	}
	if err := s.saveMetaUnlocked(meta); err != nil {
		if errors.Is(err, atomicfile.ErrDirSync) {
			return nil, true, err
		}
		return nil, false, err
	}
	nextAllocSt.UIDGen++
	if err := s.saveAllocStateLocked(nextAllocSt); err != nil {
		return nil, true, err
	}
	if err := s.writeUIDMapLocked(nextAllocSt.UIDGen); err != nil {
		return nil, true, err
	}
	return meta, true, nil
}

func (s *Store) ensureExistingAppLocked(app string, allocSt allocState, meta *Meta, containerPorts []int) (res *Meta, purged bool, err error) {
	if !s.uidMapHasApp(app, meta.UIDOffset) {
		if err := s.bumpAndWriteUIDMapLocked(); err != nil {
			return nil, false, err
		}
	}
	if metaHasAllPorts(meta, containerPorts) {
		return meta, false, nil
	}
	appLock, err := s.acquireLock(appLockRelPath(app))
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = appLock.unlock() }()

	reloaded, err := s.LoadMeta(app)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, true, nil
		}
		return nil, false, err
	}
	if reloaded.Status == StatusPurging {
		return nil, false, fmt.Errorf("app %q: %w", app, ErrAppPurging)
	}
	if !metaHasAllPorts(reloaded, containerPorts) {
		if err := s.allocateMissingPortsLocked(allocSt, reloaded, containerPorts); err != nil {
			return nil, false, err
		}
	}
	return reloaded, false, nil
}

func defaultPortAvailable(port int) bool {
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return false
	}
	_ = ln.Close()
	return true
}

func (s *Store) allocateIDAndPortsLocked(st allocState, containerPorts []int) (id int, ports map[string]PortPair, updated allocState, err error) {
	usedIDs, usedPorts, err := s.collectUsedIDsAndPortsLocked()
	if err != nil {
		return 0, nil, allocState{}, err
	}

	chosenID, err := pickNextAppID(st.NextID, usedIDs)
	if err != nil {
		return 0, nil, allocState{}, err
	}

	updated = st
	updated.NextID = (chosenID % MaxAppID) + 1
	ports = make(map[string]PortPair, len(containerPorts))
	if len(containerPorts) > 0 {
		nextPort, err := s.allocatePortSetLocked(st.NextPort, usedPorts, ports, containerPorts)
		if err != nil {
			return 0, nil, allocState{}, err
		}
		updated.NextPort = nextPort
	}
	return chosenID, ports, updated, nil
}

func (s *Store) allocateMissingPortsLocked(st allocState, meta *Meta, containerPorts []int) error {
	_, usedPorts, err := s.collectUsedIDsAndPortsLocked()
	if err != nil {
		return err
	}
	if meta.Ports == nil {
		meta.Ports = map[string]PortPair{}
	}
	var missing []int
	for _, cp := range containerPorts {
		if _, ok := meta.Ports[strconv.Itoa(cp)]; !ok {
			missing = append(missing, cp)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	nextPort, err := s.allocatePortSetLocked(st.NextPort, usedPorts, meta.Ports, missing)
	if err != nil {
		return err
	}
	if err := s.saveMetaUnlocked(meta); err != nil {
		return err
	}
	st.NextPort = nextPort
	return s.saveAllocStateLocked(st)
}

func (s *Store) allocatePortSetLocked(startPort int, usedPorts map[int]struct{}, dst map[string]PortPair, containerPorts []int) (int, error) {
	portAvail := s.PortAvailable
	if portAvail == nil {
		portAvail = defaultPortAvailable
	}
	cursor := startPort
	for _, cp := range containerPorts {
		chosenPortA, err := pickNextPortPair(cursor, usedPorts, portAvail)
		if err != nil {
			return 0, err
		}
		pair := PortPair{PortA: chosenPortA, PortB: chosenPortA + 1}
		dst[strconv.Itoa(cp)] = pair
		usedPorts[pair.PortA] = struct{}{}
		usedPorts[pair.PortB] = struct{}{}
		cursor = chosenPortA + 2
		if cursor > MaxAppPort-1 {
			cursor = MinAppPort
		}
	}
	return cursor, nil
}

func (s *Store) collectUsedIDsAndPortsLocked() (usedIDs, usedPorts map[int]struct{}, err error) {
	f, err := s.root.Open("apps")
	if err != nil {
		return nil, nil, fmt.Errorf("open apps dir: %w", err)
	}
	defer f.Close()

	entries, err := f.ReadDir(-1)
	if err != nil {
		return nil, nil, fmt.Errorf("readdir apps: %w", err)
	}
	usedIDs = make(map[int]struct{}, len(entries))
	usedPorts = make(map[int]struct{}, len(entries)*2)
	for _, e := range entries {
		if !e.IsDir() || validate.AppName(e.Name()) != nil {
			continue
		}
		meta, err := s.LoadMeta(e.Name())
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, nil, fmt.Errorf("read meta for %q: %w", e.Name(), err)
		}
		usedIDs[meta.ID] = struct{}{}
		for _, pair := range meta.Ports {
			if pair.PortA > 0 {
				usedPorts[pair.PortA] = struct{}{}
			}
			if pair.PortB > 0 {
				usedPorts[pair.PortB] = struct{}{}
			}
		}
	}
	return usedIDs, usedPorts, nil
}

// pickNextAppID performs monotonic ID allocation with wraparound across [1, MaxAppID].
func pickNextAppID(startID int, usedIDs map[int]struct{}) (int, error) {
	if startID < 1 || startID > MaxAppID {
		startID = 1
	}
	for i := range MaxAppID {
		cand := ((startID - 1 + i) % MaxAppID) + 1
		if _, exists := usedIDs[cand]; !exists {
			return cand, nil
		}
	}
	return 0, fmt.Errorf("app ID pool exhausted (max %d concurrent apps)", MaxAppID)
}

// pickNextPortPair performs decoupled even/odd port pair allocation across [MinAppPort, MaxAppPort]
// with live loopback bind-probing so ports occupied by foreign host services are skipped.
func pickNextPortPair(nextPort int, usedPorts map[int]struct{}, portAvail func(int) bool) (int, error) {
	numPairs := (MaxAppPort - MinAppPort + 1) / 2
	startPairIdx := 0
	if nextPort >= MinAppPort && nextPort <= MaxAppPort-1 && nextPort%2 == 0 {
		startPairIdx = (nextPort - MinAppPort) / 2
	}
	for i := range numPairs {
		pairIdx := (startPairIdx + i) % numPairs
		pA := MinAppPort + 2*pairIdx
		pB := pA + 1
		if _, usedA := usedPorts[pA]; usedA {
			continue
		}
		if _, usedB := usedPorts[pB]; usedB {
			continue
		}
		if !portAvail(pA) || !portAvail(pB) {
			continue
		}
		return pA, nil
	}
	return 0, fmt.Errorf("no free loopback port pair available in %d..%d", MinAppPort, MaxAppPort)
}

// StatMeta stats apps/<app>/meta.toml through *os.Root.
// Callers that poll the active slot can skip LoadMeta when the file identity is unchanged.
func (s *Store) StatMeta(app string) (os.FileInfo, error) {
	if err := validate.AppName(app); err != nil {
		return nil, err
	}
	fi, err := s.root.Stat(filepath.Join("apps", app, "meta.toml"))
	if err != nil {
		return nil, fmt.Errorf("stat meta.toml for %q: %w", app, err)
	}
	return fi, nil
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
	if !m.ActiveSlot.Valid() {
		return nil, fmt.Errorf("corrupt meta.toml for %q: invalid active_slot %q", app, m.ActiveSlot)
	}
	if m.UIDOffset < 1 {
		return nil, fmt.Errorf("corrupt meta.toml for %q: invalid uid_offset %d (must be >= 1)", app, m.UIDOffset)
	}
	if !slices.Contains(AllStatuses(), m.Status) {
		return nil, fmt.Errorf("corrupt meta.toml for %q: invalid status %q", app, m.Status)
	}
	if m.Ports == nil {
		m.Ports = map[string]PortPair{}
	}
	for k, pair := range m.Ports {
		cp, err := strconv.Atoi(k)
		if err != nil || cp < 1 || cp > 65535 || strconv.Itoa(cp) != k {
			return nil, fmt.Errorf("corrupt meta.toml for %q: invalid container port key %q", app, k)
		}
		if !IsReservedAppPort(pair.PortA) || !IsReservedAppPort(pair.PortB) || pair.PortA == pair.PortB {
			return nil, fmt.Errorf("corrupt meta.toml for %q: invalid port pair for container port %s (%d/%d)", app, k, pair.PortA, pair.PortB)
		}
	}
	if m.VolumeOwners == nil {
		m.VolumeOwners = map[string]string{}
	}
	if m.ActiveSecrets == nil {
		m.ActiveSecrets = map[string]string{}
	}
	if m.SecretUpdated == nil {
		m.SecretUpdated = map[string]string{}
	}
	return &m, nil
}

func (s *Store) saveMetaUnlocked(m *Meta) error {
	if err := validate.AppName(m.App); err != nil {
		return err
	}
	if !slices.Contains(AllStatuses(), m.Status) {
		return fmt.Errorf("cannot save meta.toml for %q: invalid status %q", m.App, m.Status)
	}
	m.UpdatedAt = time.Now().UTC()
	var buf bytes.Buffer
	if err := toml.NewEncoder(&buf).Encode(m); err != nil {
		return fmt.Errorf("encode meta.toml: %w", err)
	}
	if err := atomicfile.Write(s.root, filepath.Join("apps", m.App, "meta.toml"), buf.Bytes(), 0o600); err != nil {
		return err
	}
	// Best-effort sweep of any orphaned .meta.toml.tmp.* left by a prior SIGKILLed writer.
	_ = atomicfile.RemoveTempsFor(s.root, filepath.Join("apps", m.App), "meta.toml")
	return nil
}

// SaveMeta atomically writes apps/<app>/meta.toml while holding the per-app flock.
func (tx *AppTx) SaveMeta(m *Meta) error {
	if m.App != tx.app {
		return fmt.Errorf("meta app %q does not match locked app %q", m.App, tx.app)
	}
	if err := tx.store.saveMetaUnlocked(m); err != nil {
		return err
	}
	tx.meta = m
	return nil
}

// LoadManifest reads the committed active release manifest through *os.Root while holding the lock.
func (tx *AppTx) LoadManifest() ([]byte, error) {
	return tx.store.LoadManifest(tx.app)
}

// EnsureVolumeDir creates apps/<app>/volumes/<name> inside *os.Root under the per-app flock
// and reports the host path and whether the directory was newly created.
func (tx *AppTx) EnsureVolumeDir(volName string) (hostPath string, created bool, err error) {
	if err := validate.VolumeName(volName); err != nil {
		return "", false, err
	}
	rel := filepath.Join("apps", tx.app, "volumes", volName)
	if _, statErr := tx.store.root.Stat(rel); statErr == nil {
		return filepath.Join(tx.store.baseDir, rel), false, nil
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return "", false, statErr
	}
	if err := tx.store.root.MkdirAll(rel, 0o700); err != nil {
		return "", false, fmt.Errorf("create volume dir %q: %w", rel, err)
	}
	return filepath.Join(tx.store.baseDir, rel), true, nil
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

// ListAppNames returns all valid app directory names under apps/ in sorted order
// without parsing meta.toml, so one corrupt meta.toml never prevents callers
// (such as boot convergence) from enumerating healthy sibling apps.
func (s *Store) ListAppNames() ([]string, error) {
	f, err := s.root.Open("apps")
	if err != nil {
		return nil, err
	}
	defer f.Close()

	entries, err := f.ReadDir(-1)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir() || validate.AppName(e.Name()) != nil {
			continue
		}
		out = append(out, e.Name())
	}
	slices.Sort(out)
	return out, nil
}

// ListApps returns all apps with a meta.toml in sorted order, skipping non-app directories.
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
		if !e.IsDir() || validate.AppName(e.Name()) != nil {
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

// AppDirExists reports whether apps/<app> exists on disk, strictly inside *os.Root.
func (s *Store) AppDirExists(app string) (bool, error) {
	if err := validate.AppName(app); err != nil {
		return false, err
	}
	if _, err := s.root.Stat(filepath.Join("apps", app)); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// FinalizePurge completes a two-phase purge after slow unit/volume teardown has finished
// outside .alloc.lock. It acquires .alloc.lock then app.lock (strict lock order), verifies
// no Traefik route remains and the app is in StatusPurging, clears .alloc.state domains
// BEFORE deleting apps/<app> (so a crash mid-RemoveAll can never leave wedged domains),
// and bumps/writes uidmap.json.
func (s *Store) FinalizePurge(app string) error {
	if err := validate.AppName(app); err != nil {
		return err
	}
	allocLock, err := s.acquireLock(filepath.Join("apps", ".alloc.lock"))
	if err != nil {
		return err
	}
	defer func() { _ = allocLock.unlock() }()

	appLock, err := s.acquireLock(appLockRelPath(app))
	if err != nil {
		return err
	}
	defer func() { _ = appLock.unlock() }()

	meta, err := s.LoadMeta(app)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			_, recErr := s.recoverMissingAppPurgeLocked(app)
			return recErr
		}
		return err
	}
	if meta.Status != StatusPurging {
		return fmt.Errorf("%w: cannot finalize purge for %q: status is %q", ErrNotPurging, app, meta.Status)
	}
	return s.finalizePurgingAppLocked(app)
}

// PurgeFinalizeResult reports the exact write-site effects of FinalizeOrRecoverPurgeDetailed,
// including when a trailing write (such as uidmap.json) fails after deletion.
type PurgeFinalizeResult struct {
	Cleaned         bool `json:"cleaned,omitzero"`
	RecoveredAbsent bool `json:"recovered_absent,omitzero"`
	DomainsCleared  bool `json:"domains_cleared,omitzero"`
	AppDeleted      bool `json:"app_deleted,omitzero"`
}

func (s *Store) finalizePurgingAppLocked(app string) error {
	_, err := s.finalizePurgingAppDetailedLocked(app)
	return err
}

func (s *Store) finalizePurgingAppDetailedLocked(app string) (PurgeFinalizeResult, error) {
	var res PurgeFinalizeResult
	_, routeExists, routeErr := s.readRouteDomains(app)
	if routeErr != nil {
		return res, fmt.Errorf("read route before finalizing purge for %q: %w", app, routeErr)
	}
	if routeExists {
		return res, fmt.Errorf("cannot finalize purge for %q: traefik route is still present", app)
	}
	if testing.Testing() && s.OnPurgeBarrier != nil {
		s.OnPurgeBarrier("before_clear_domains", app)
	}
	// Clear .alloc.state domains BEFORE RemoveAll("apps/<app>") so a SIGKILL mid-RemoveAll
	// can never leave meta.toml deleted with domains still wedged in .alloc.state.
	gen, err := s.clearDomainsLocked(app)
	if err != nil {
		if errors.Is(err, atomicfile.ErrDirSync) {
			res.DomainsCleared = true
		}
		return res, fmt.Errorf("clear domains before purging %q: %w", app, err)
	}
	res.DomainsCleared = true
	if testing.Testing() && s.OnPurgeBarrier != nil {
		s.OnPurgeBarrier("after_clear_domains", app)
		_ = s.root.Remove(filepath.Join("apps", app, "meta.toml"))
		s.OnPurgeBarrier("mid_remove_app_after_meta", app)
	}
	if err := s.root.RemoveAll(filepath.Join("apps", app)); err != nil {
		return res, fmt.Errorf("purge app %q: %w", app, err)
	}
	res.AppDeleted = true
	if testing.Testing() && s.OnPurgeBarrier != nil {
		s.OnPurgeBarrier("after_remove_app", app)
	}
	if err := s.writeUIDMapLocked(gen); err != nil {
		return res, fmt.Errorf("update uidmap after purging %q: %w", app, err)
	}
	res.Cleaned = true
	return res, nil
}

// RecoverPurge cleans up residual state left behind if a prior FinalizePurge was
// interrupted (e.g. SIGKILL mid-RemoveAll after meta.toml was deleted, or after RemoveAll
// before domains/uidmap were updated). It acts ONLY when meta.toml is absent; if meta.toml
// exists for any status (including StatusPurging, where teardown may not have run), it
// refuses with ErrNotPurging without modifying apps/<app>.
func (s *Store) RecoverPurge(app string) (bool, error) {
	if err := validate.AppName(app); err != nil {
		return false, err
	}
	allocLock, err := s.acquireLock(filepath.Join("apps", ".alloc.lock"))
	if err != nil {
		return false, err
	}
	defer func() { _ = allocLock.unlock() }()

	appLock, err := s.acquireLock(appLockRelPath(app))
	if err != nil {
		return false, err
	}
	defer func() { _ = appLock.unlock() }()

	if _, err := s.LoadMeta(app); err == nil {
		return false, fmt.Errorf("%w: cannot recover purge for %q: metadata exists", ErrNotPurging, app)
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	return s.recoverMissingAppPurgeLocked(app)
}

// FinalizeOrRecoverPurge completes a purge under strict .alloc.lock -> app.lock ordering
// across all metadata states: normal StatusPurging, missing meta.toml, or corrupt meta.toml.
// It fails closed if a healthy non-purging meta.toml exists (ErrNotPurging) or if a Traefik
// route file still exists on disk. Returns cleaned=true when any directory, domain, or uidmap
// state was actually removed.
func (s *Store) FinalizeOrRecoverPurge(app string) (bool, error) {
	res, err := s.FinalizeOrRecoverPurgeDetailed(app)
	return res.Cleaned, err
}

// FinalizeOrRecoverPurgeDetailed runs FinalizeOrRecoverPurge and returns the exact
// write-site effects even when a post-deletion step (such as uidmap.json) fails.
func (s *Store) FinalizeOrRecoverPurgeDetailed(app string) (PurgeFinalizeResult, error) {
	if err := validate.AppName(app); err != nil {
		return PurgeFinalizeResult{}, err
	}
	allocLock, err := s.acquireLock(filepath.Join("apps", ".alloc.lock"))
	if err != nil {
		return PurgeFinalizeResult{}, err
	}
	defer func() { _ = allocLock.unlock() }()

	appLock, err := s.acquireLock(appLockRelPath(app))
	if err != nil {
		return PurgeFinalizeResult{}, err
	}
	defer func() { _ = appLock.unlock() }()

	meta, err := s.LoadMeta(app)
	if err == nil {
		if meta.Status != StatusPurging {
			return PurgeFinalizeResult{}, fmt.Errorf("%w: cannot finalize purge for %q: status is %q", ErrNotPurging, app, meta.Status)
		}
		return s.finalizePurgingAppDetailedLocked(app)
	}
	// Missing or corrupt meta.toml: recover residual app dir, domains, and uidmap (verifying
	// no live Traefik route remains before releasing domains).
	return s.recoverMissingAppPurgeDetailedLocked(app, errors.Is(err, os.ErrNotExist))
}

func (s *Store) recoverMissingAppPurgeLocked(app string) (bool, error) {
	res, err := s.recoverMissingAppPurgeDetailedLocked(app, true)
	return res.Cleaned, err
}

func (s *Store) recoverMissingAppPurgeDetailedLocked(app string, metaAbsent bool) (PurgeFinalizeResult, error) {
	var res PurgeFinalizeResult
	_, routeExists, routeErr := s.readRouteDomains(app)
	if routeErr != nil {
		return res, fmt.Errorf("read route before recovering purge for %q: %w", app, routeErr)
	}
	if routeExists {
		return res, fmt.Errorf("cannot recover purge for %q: traefik route is still present", app)
	}
	res.RecoveredAbsent = metaAbsent

	dirRemoved := false
	appDir := filepath.Join("apps", app)
	if _, err := s.root.Stat(appDir); err == nil {
		if err := s.root.RemoveAll(appDir); err != nil {
			return res, fmt.Errorf("purge residual app dir %q: %w", app, err)
		}
		dirRemoved = true
		res.AppDeleted = true
	} else if !errors.Is(err, os.ErrNotExist) {
		return res, fmt.Errorf("stat residual app dir %q: %w", app, err)
	}

	st, err := s.loadAllocStateLocked()
	if err != nil {
		return res, err
	}
	domainsChanged := s.pruneAppDomainsAndDeadClaimsLocked(&st, app)
	uidMapDirty := s.uidMapNeedsCleanupForApp(app)
	if !dirRemoved && !domainsChanged && !uidMapDirty {
		return res, nil
	}
	st.UIDGen++
	if err := s.saveAllocStateLocked(st); err != nil {
		if errors.Is(err, atomicfile.ErrDirSync) {
			res.DomainsCleared = domainsChanged
		}
		return res, fmt.Errorf("update state after recovering purge for %q: %w", app, err)
	}
	res.DomainsCleared = domainsChanged
	if err := s.writeUIDMapLocked(st.UIDGen); err != nil {
		return res, fmt.Errorf("write uidmap after recovering purge for %q: %w", app, err)
	}
	res.Cleaned = true
	return res, nil
}

// PurgeApp deletes apps/<app> (including volumes and state) inside *os.Root under .alloc.lock
// so purging can never race with a concurrent EnsureApp allocation.
func (s *Store) PurgeApp(app string) error {
	if err := validate.AppName(app); err != nil {
		return err
	}
	allocLock, err := s.acquireLock(filepath.Join("apps", ".alloc.lock"))
	if err != nil {
		return err
	}
	defer func() { _ = allocLock.unlock() }()

	// Hold both .alloc.lock and app.lock BEFORE checking the Traefik route so an in-flight
	// deploy cannot publish a route between the check and deletion (matching FinalizePurge).
	appLock, err := s.acquireLock(appLockRelPath(app))
	if err != nil {
		return err
	}
	defer func() { _ = appLock.unlock() }()

	_, routeExists, routeErr := s.readRouteDomains(app)
	if routeErr != nil {
		return fmt.Errorf("read route before purging %q: %w", app, routeErr)
	}
	if routeExists {
		return fmt.Errorf("cannot purge %q: traefik route is still present", app)
	}
	if _, err := s.root.Stat(filepath.Join("apps", app)); errors.Is(err, os.ErrNotExist) {
		if err := s.clearDomainsAndWriteUIDMapLocked(app); err != nil {
			return fmt.Errorf("update state after purging %q: %w", app, err)
		}
		return nil
	}
	if err := s.root.RemoveAll(filepath.Join("apps", app)); err != nil {
		return fmt.Errorf("purge app %q: %w", app, err)
	}
	if err := s.clearDomainsAndWriteUIDMapLocked(app); err != nil {
		return fmt.Errorf("update state after purging %q: %w", app, err)
	}
	return nil
}

// WriteFileAtomic writes data atomically inside *os.Root via internal/atomicfile.
func (s *Store) WriteFileAtomic(relPath string, data []byte, mode os.FileMode) error {
	return atomicfile.Write(s.root, relPath, data, mode)
}
