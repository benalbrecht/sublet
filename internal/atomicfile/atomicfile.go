package atomicfile

import (
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
)

var tmpSeq atomic.Uint64

// Write atomically writes data to relPath inside root with exact permissions mode.
// Temporary files use a dot-prefixed, PID + monotonic-counter name so concurrent
// callers never collide on O_EXCL and directory watchers ignore in-flight writes.
func Write(root *os.Root, relPath string, data []byte, mode os.FileMode) error {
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
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("sync temp %q: %w", tmpPath, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close temp %q: %w", tmpPath, err)
	}
	if err := root.Rename(tmpPath, relPath); err != nil {
		return fmt.Errorf("rename %q -> %q: %w", tmpPath, relPath, err)
	}
	cleanup = false
	return nil
}
