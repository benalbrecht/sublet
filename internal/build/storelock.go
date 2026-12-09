package build

import (
	"cmp"
	"context"
	"fmt"
	"os"

	"github.com/benalbrecht/sublet/internal/flock"
)

const builderStoreLockName = ".builder-store.lock"

// AcquireBuilderStoreShared acquires a shared (reader) flock on <stageRoot>/.builder-store.lock
// (created 0o600 so sublet-runtime cannot open or lock it inside the 2750 oci-stage directory).
func AcquireBuilderStoreShared(ctx context.Context, stageRoot string) (*flock.Handle, error) {
	return acquireBuilderStoreLock(ctx, stageRoot, false)
}

// AcquireBuilderStoreExclusive acquires an exclusive (writer) flock on <stageRoot>/.builder-store.lock
// for builder Podman image GC. If stageRoot does not exist, it returns (nil, os.ErrNotExist).
func AcquireBuilderStoreExclusive(ctx context.Context, stageRoot string) (*flock.Handle, error) {
	return acquireBuilderStoreLock(ctx, stageRoot, true)
}

func acquireBuilderStoreLock(ctx context.Context, stageRoot string, exclusive bool) (*flock.Handle, error) {
	stageRoot = cmp.Or(stageRoot, DefaultStageRoot)
	root, err := os.OpenRoot(stageRoot)
	if err != nil {
		return nil, fmt.Errorf("open oci-stage root %q: %w", stageRoot, err)
	}
	defer func() { _ = root.Close() }()

	if exclusive {
		return flock.AcquireExclusive(ctx, root, builderStoreLockName)
	}
	return flock.AcquireShared(ctx, root, builderStoreLockName)
}
