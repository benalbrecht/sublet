package state

import (
	"context"
	"path/filepath"

	"github.com/benalbrecht/sublet/internal/flock"
)

const runtimeStoreLockRelPath = "apps/.runtime-store.lock"

// AcquireRuntimeStoreShared acquires a shared (reader) flock on apps/.runtime-store.lock.
// Concurrent deploys, rollbacks, redeploys, starts, and boot converges share this lock without
// contending with one another while serializing against exclusive runtime image GC.
// Callers MUST acquire this lock BEFORE .alloc.lock or apps/.locks/<app>.lock.
func (s *Store) AcquireRuntimeStoreShared(ctx context.Context) (*flock.Handle, error) {
	return flock.AcquireShared(ctx, s.root, filepath.FromSlash(runtimeStoreLockRelPath))
}

// AcquireRuntimeStoreExclusive acquires an exclusive (writer) flock on apps/.runtime-store.lock
// for runtime Podman image GC. Callers MUST acquire this lock BEFORE apps/.locks/<app>.lock.
func (s *Store) AcquireRuntimeStoreExclusive(ctx context.Context) (*flock.Handle, error) {
	return flock.AcquireExclusive(ctx, s.root, filepath.FromSlash(runtimeStoreLockRelPath))
}
