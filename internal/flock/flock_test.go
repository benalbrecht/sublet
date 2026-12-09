package flock_test

import (
	"context"
	"errors"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/benalbrecht/sublet/internal/flock"
)

func TestSharedLocksAreConcurrent(t *testing.T) {
	t.Parallel()
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatalf("OpenRoot: %v", err)
	}
	defer func() { _ = root.Close() }()

	h1, err := flock.AcquireShared(t.Context(), root, ".test.lock")
	if err != nil {
		t.Fatalf("first AcquireShared: %v", err)
	}
	defer func() { _ = h1.Unlock() }()

	h2, err := flock.AcquireShared(t.Context(), root, ".test.lock")
	if err != nil {
		t.Fatalf("second AcquireShared blocked: %v", err)
	}
	defer func() { _ = h2.Unlock() }()

	info, err := root.Stat(".test.lock")
	if err != nil {
		t.Fatalf("Stat lock file: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("lock file mode = %#o, want 0600", perm)
	}
}

func TestExclusiveWaitsForSharedAndBlocksNewShared(t *testing.T) {
	t.Parallel()
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatalf("OpenRoot: %v", err)
	}
	defer func() { _ = root.Close() }()

	sh, err := flock.AcquireShared(t.Context(), root, ".test.lock")
	if err != nil {
		t.Fatalf("AcquireShared: %v", err)
	}

	var exAcquired atomic.Bool
	exCh := make(chan *flock.Handle, 1)
	errCh := make(chan error, 1)
	go func() {
		h, aErr := flock.AcquireExclusive(t.Context(), root, ".test.lock")
		if aErr != nil {
			errCh <- aErr
			return
		}
		exAcquired.Store(true)
		exCh <- h
	}()

	time.Sleep(30 * time.Millisecond)
	if exAcquired.Load() {
		t.Fatal("AcquireExclusive succeeded while LOCK_SH was held")
	}

	if err := sh.Unlock(); err != nil {
		t.Fatalf("Unlock shared: %v", err)
	}

	var ex *flock.Handle
	select {
	case err := <-errCh:
		t.Fatalf("AcquireExclusive: %v", err)
	case ex = <-exCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for AcquireExclusive after shared release")
	}
	defer func() { _ = ex.Unlock() }()

	// While LOCK_EX is held, a new LOCK_SH must block until ctx cancels.
	shCtx, cancel := context.WithTimeout(t.Context(), 40*time.Millisecond)
	defer cancel()
	if h, err := flock.AcquireShared(shCtx, root, ".test.lock"); err == nil {
		_ = h.Unlock()
		t.Fatal("AcquireShared succeeded while LOCK_EX was held")
	} else if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("AcquireShared error = %v, want context.DeadlineExceeded", err)
	}
}

func TestAcquireExclusiveRespectsContextCancel(t *testing.T) {
	t.Parallel()
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatalf("OpenRoot: %v", err)
	}
	defer func() { _ = root.Close() }()

	sh, err := flock.AcquireShared(t.Context(), root, ".test.lock")
	if err != nil {
		t.Fatalf("AcquireShared: %v", err)
	}
	defer func() { _ = sh.Unlock() }()

	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Millisecond)
	defer cancel()
	if h, err := flock.AcquireExclusive(ctx, root, ".test.lock"); err == nil {
		_ = h.Unlock()
		t.Fatal("expected AcquireExclusive to fail on context deadline")
	} else if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("AcquireExclusive error = %v, want context.DeadlineExceeded", err)
	}
}

func TestUnlockIsIdempotent(t *testing.T) {
	t.Parallel()
	var nilHandle *flock.Handle
	if err := nilHandle.Unlock(); err != nil {
		t.Fatalf("nil Unlock: %v", err)
	}
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatalf("OpenRoot: %v", err)
	}
	defer func() { _ = root.Close() }()

	h, err := flock.AcquireExclusive(t.Context(), root, ".test.lock")
	if err != nil {
		t.Fatalf("AcquireExclusive: %v", err)
	}
	if err := h.Unlock(); err != nil {
		t.Fatalf("first Unlock: %v", err)
	}
	if err := h.Unlock(); err != nil {
		t.Fatalf("second Unlock: %v", err)
	}
}
