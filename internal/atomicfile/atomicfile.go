package atomicfile

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// ErrDirSync indicates that the file rename succeeded (so the new file is visible on disk),
// but syncing the parent directory failed (so durability across power loss is uncertain).
var ErrDirSync = errors.New("directory fsync failed after rename")

// WriteStage identifies a deterministic publication boundary inside Write.
type WriteStage string

const (
	StageBeforeWrite    WriteStage = "before_write"
	StageAfterTempWrite WriteStage = "after_temp"
	StageAfterRename    WriteStage = "after_rename"
)

var (
	tmpSeq             atomic.Uint64
	skipSyncForTesting atomic.Bool
	dirSyncHook        atomic.Pointer[func(dir string) error]
	beforeWriteHook    atomic.Pointer[func(relPath string) error]

	rootHooksActive atomic.Bool
	rootHooksMu     sync.RWMutex
	rootBarriers    = map[string]func(stage WriteStage, relPath, tmpPath string){}
	rootDirSyncs    = map[string]func(dir string) error{}
)

func normalizeRootDir(dir string) string {
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		return filepath.Clean(resolved)
	}
	if abs, err := filepath.Abs(dir); err == nil {
		return filepath.Clean(abs)
	}
	return filepath.Clean(dir)
}

func updateRootHooksActiveLocked() {
	rootHooksActive.Store(len(rootBarriers) > 0 || len(rootDirSyncs) > 0)
}

// RegisterBarrierForTesting registers a void publication-boundary observer scoped to rootDir.
// It is a no-op outside `go test` binaries and automatically unregisters via tb.Cleanup.
func RegisterBarrierForTesting(tb testing.TB, rootDir string, fn func(stage WriteStage, relPath, tmpPath string)) {
	tb.Helper()
	if !testing.Testing() {
		return
	}
	key := normalizeRootDir(rootDir)
	rootHooksMu.Lock()
	prev, hadPrev := rootBarriers[key]
	if fn == nil {
		delete(rootBarriers, key)
	} else {
		rootBarriers[key] = fn
	}
	updateRootHooksActiveLocked()
	rootHooksMu.Unlock()

	tb.Cleanup(func() {
		rootHooksMu.Lock()
		if hadPrev {
			rootBarriers[key] = prev
		} else {
			delete(rootBarriers, key)
		}
		updateRootHooksActiveLocked()
		rootHooksMu.Unlock()
	})
}

// RegisterDirSyncHookForTesting registers a SyncDir fault hook scoped to rootDir.
// It is a no-op outside `go test` binaries and automatically unregisters via tb.Cleanup.
func RegisterDirSyncHookForTesting(tb testing.TB, rootDir string, fn func(dir string) error) {
	tb.Helper()
	if !testing.Testing() {
		return
	}
	key := normalizeRootDir(rootDir)
	rootHooksMu.Lock()
	prev, hadPrev := rootDirSyncs[key]
	if fn == nil {
		delete(rootDirSyncs, key)
	} else {
		rootDirSyncs[key] = fn
	}
	updateRootHooksActiveLocked()
	rootHooksMu.Unlock()

	tb.Cleanup(func() {
		rootHooksMu.Lock()
		if hadPrev {
			rootDirSyncs[key] = prev
		} else {
			delete(rootDirSyncs, key)
		}
		updateRootHooksActiveLocked()
		rootHooksMu.Unlock()
	})
}

func fireBarrier(root *os.Root, stage WriteStage, relPath, tmpPath string) {
	if !testing.Testing() || !rootHooksActive.Load() {
		return
	}
	key := normalizeRootDir(root.Name())
	rootHooksMu.RLock()
	fn := rootBarriers[key]
	rootHooksMu.RUnlock()
	if fn != nil {
		fn(stage, relPath, tmpPath)
	}
}

func checkRootDirSyncHook(root *os.Root, syncDir string) error {
	if !testing.Testing() || !rootHooksActive.Load() {
		return nil
	}
	key := normalizeRootDir(root.Name())
	rootHooksMu.RLock()
	fn := rootDirSyncs[key]
	rootHooksMu.RUnlock()
	if fn != nil {
		return fn(syncDir)
	}
	return nil
}

// SetBeforeWriteHookForTesting intercepts atomicfile.Write before creating a temp file so
// tests can deterministically inject pre-rename write failures (e.g. SaveMeta errors).
// It is a no-op outside `go test` binaries and restores the previous hook via tb.Cleanup.
func SetBeforeWriteHookForTesting(tb testing.TB, fn func(relPath string) error) {
	tb.Helper()
	if !testing.Testing() {
		return
	}
	var ptr *func(relPath string) error
	if fn != nil {
		ptr = &fn
	}
	prev := beforeWriteHook.Swap(ptr)
	tb.Cleanup(func() {
		beforeWriteHook.Store(prev)
	})
}

// SetDirSyncHookForTesting intercepts directory fsync calls during tests so callers can
// deterministically inject post-rename or parent-directory sync failures. It is a no-op
// outside `go test` binaries and restores the previous hook via tb.Cleanup.
func SetDirSyncHookForTesting(tb testing.TB, fn func(dir string) error) {
	tb.Helper()
	if !testing.Testing() {
		return
	}
	var ptr *func(dir string) error
	if fn != nil {
		ptr = &fn
	}
	prev := dirSyncHook.Swap(ptr)
	tb.Cleanup(func() {
		dirSyncHook.Store(prev)
	})
}

// SyncDir fsyncs dir inside root so directory entries (creates or renames) in dir are
// durable across power loss.
func SyncDir(root *os.Root, dir string) error {
	syncDir := dir
	if syncDir == "" {
		syncDir = "."
	}
	if testing.Testing() {
		if err := checkRootDirSyncHook(root, syncDir); err != nil {
			return err
		}
		if hook := dirSyncHook.Load(); hook != nil {
			if err := (*hook)(syncDir); err != nil {
				return err
			}
		}
	}
	if testing.Testing() && skipSyncForTesting.Load() {
		return nil
	}
	d, err := root.Open(syncDir)
	if err != nil {
		return fmt.Errorf("open dir %q for sync: %w", syncDir, err)
	}
	syncErr := d.Sync()
	closeErr := d.Close()
	if syncErr != nil {
		return fmt.Errorf("sync dir %q: %w", syncDir, syncErr)
	}
	if closeErr != nil {
		return fmt.Errorf("close dir %q: %w", syncDir, closeErr)
	}
	return nil
}

// SetSkipSyncForTesting toggles fsync skipping inside Write during high-iteration
// tests (such as Hegel stateful suites). It is a no-op outside `go test` binaries
// (guarded by testing.Testing()) and restores the previous value via tb.Cleanup.
func SetSkipSyncForTesting(tb testing.TB, skip bool) {
	tb.Helper()
	if !testing.Testing() {
		return
	}
	prev := skipSyncForTesting.Swap(skip)
	tb.Cleanup(func() {
		skipSyncForTesting.Store(prev)
	})
}

// Write atomically writes data to relPath inside root with exact permissions mode.
// Temporary files use a dot-prefixed, PID + monotonic-counter name so concurrent
// callers never collide on O_EXCL and directory watchers ignore in-flight writes.
func Write(root *os.Root, relPath string, data []byte, mode os.FileMode) error {
	fireBarrier(root, StageBeforeWrite, relPath, "")
	if testing.Testing() {
		if hook := beforeWriteHook.Load(); hook != nil {
			if err := (*hook)(relPath); err != nil {
				return err
			}
		}
	}
	dir := filepath.Dir(relPath)
	base := filepath.Base(relPath)
	if dir != "." && dir != "" {
		if err := root.MkdirAll(dir, 0o750); err != nil {
			return fmt.Errorf("mkdir %q: %w", dir, err)
		}
	}

	tmpBase := fmt.Sprintf(".%s.tmp.%d.%d", base, os.Getpid(), tmpSeq.Add(1))
	tmpPath := tmpBase
	if dir != "." && dir != "" {
		tmpPath = filepath.Join(dir, tmpBase)
	}

	f, err := root.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_EXCL, mode)
	if err != nil {
		return fmt.Errorf("create temp %q: %w", tmpPath, err)
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = root.Remove(tmpPath)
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
	if !testing.Testing() || !skipSyncForTesting.Load() {
		if err := f.Sync(); err != nil {
			_ = f.Close()
			return fmt.Errorf("sync temp %q: %w", tmpPath, err)
		}
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close temp %q: %w", tmpPath, err)
	}
	fireBarrier(root, StageAfterTempWrite, relPath, tmpPath)
	if err := root.Rename(tmpPath, relPath); err != nil {
		return fmt.Errorf("rename %q -> %q: %w", tmpPath, relPath, err)
	}
	cleanup = false
	fireBarrier(root, StageAfterRename, relPath, tmpPath)
	if err := SyncDir(root, dir); err != nil {
		return fmt.Errorf("%w: %w", ErrDirSync, err)
	}
	return nil
}

// IsTempName reports whether name matches the dot-prefixed temp file naming convention
// produced by Write (".<base>.tmp.<pid>.<seq>").
func IsTempName(name string) bool {
	return strings.HasPrefix(name, ".") && strings.Contains(name, ".tmp.")
}

// SweepStaleTemps removes orphaned atomicfile temp files inside root/dir whose mtime
// is at least maxAge older than now.
func SweepStaleTemps(root *os.Root, dir string, maxAge time.Duration, now time.Time) ([]string, error) {
	if dir == "" {
		dir = "."
	}
	f, err := root.Open(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	defer f.Close()

	entries, err := f.ReadDir(-1)
	if err != nil {
		return nil, err
	}
	var removed []string
	for _, ent := range entries {
		name := ent.Name()
		if ent.IsDir() || !IsTempName(name) {
			continue
		}
		info, err := ent.Info()
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		if now.Sub(info.ModTime()) < maxAge {
			continue
		}
		rel := name
		if dir != "." {
			rel = filepath.Join(dir, name)
		}
		if err := root.Remove(rel); err == nil {
			removed = append(removed, name)
		}
	}
	slices.Sort(removed)
	return removed, nil
}

// RemoveTempsFor removes any orphaned atomicfile temp files for base inside root/dir.
// Callers must hold the relevant per-resource lock so no live Write for base is concurrent.
func RemoveTempsFor(root *os.Root, dir, base string) error {
	if dir == "" {
		dir = "."
	}
	prefix := "." + base + ".tmp."
	f, err := root.Open(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	defer f.Close()

	entries, err := f.ReadDir(-1)
	if err != nil {
		return err
	}
	for _, ent := range entries {
		name := ent.Name()
		if ent.IsDir() || !strings.HasPrefix(name, prefix) {
			continue
		}
		rel := name
		if dir != "." {
			rel = filepath.Join(dir, name)
		}
		if err := root.Remove(rel); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}
