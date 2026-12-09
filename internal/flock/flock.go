package flock

import (
	"context"
	"errors"
	"fmt"
	"os"
	"syscall"
	"time"
)

const (
	initialRetryDelay = 2 * time.Millisecond
	maxRetryDelay     = 50 * time.Millisecond
)

// Handle represents a held kernel flock on an open file descriptor.
type Handle struct {
	file *os.File
}

// Unlock releases the flock and closes the underlying file descriptor.
// It is safe to call on a nil Handle or multiple times.
func (h *Handle) Unlock() error {
	if h == nil || h.file == nil {
		return nil
	}
	uErr := syscall.Flock(int(h.file.Fd()), syscall.LOCK_UN)
	cErr := h.file.Close()
	h.file = nil
	return errors.Join(uErr, cErr)
}

// AcquireShared acquires a shared (reader) flock on relPath under root, honoring ctx cancellation.
// The lock file is created with mode 0o600 if it does not yet exist.
func AcquireShared(ctx context.Context, root *os.Root, relPath string) (*Handle, error) {
	return acquire(ctx, root, relPath, syscall.LOCK_SH)
}

// AcquireExclusive acquires an exclusive (writer) flock on relPath under root, honoring ctx cancellation.
// The lock file is created with mode 0o600 if it does not yet exist.
func AcquireExclusive(ctx context.Context, root *os.Root, relPath string) (*Handle, error) {
	return acquire(ctx, root, relPath, syscall.LOCK_EX)
}

func acquire(ctx context.Context, root *os.Root, relPath string, mode int) (*Handle, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("acquire flock %q: %w", relPath, err)
	}
	f, err := root.OpenFile(relPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open lock %q: %w", relPath, err)
	}
	delay := initialRetryDelay
	for {
		err := syscall.Flock(int(f.Fd()), mode|syscall.LOCK_NB)
		if err == nil {
			return &Handle{file: f}, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) && !errors.Is(err, syscall.EINTR) {
			_ = f.Close()
			return nil, fmt.Errorf("flock %q: %w", relPath, err)
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			_ = f.Close()
			return nil, fmt.Errorf("acquire flock %q: %w", relPath, ctx.Err())
		case <-timer.C:
		}
		delay = min(delay*2, maxRetryDelay)
	}
}
