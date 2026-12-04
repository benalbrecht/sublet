package atomicfile

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
)

func TestWriteAtomicConcurrentAndMode(t *testing.T) {
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })

	var wg sync.WaitGroup
	for range 24 {
		wg.Go(func() {
			if err := Write(root, filepath.Join("sub", "state.toml"), []byte("ok = true\n"), 0o640); err != nil {
				t.Errorf("Write failed: %v", err)
			}
		})
	}
	wg.Wait()

	target := filepath.Join(dir, "sub", "state.toml")
	fi, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o640 {
		t.Fatalf("mode = %o, want 0640", fi.Mode().Perm())
	}
	entries, err := os.ReadDir(filepath.Join(dir, "sub"))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("leftover temp files in dir: %v", entries)
	}
}

func TestSetSkipSyncForTestingRestoresOnCleanup(t *testing.T) {
	if skipSyncForTesting.Load() {
		t.Fatal("expected skipSyncForTesting default false")
	}
	t.Run("scoped", func(t *testing.T) {
		SetSkipSyncForTesting(t, true)
		if !skipSyncForTesting.Load() {
			t.Fatal("expected skipSyncForTesting true inside subtest")
		}
	})
	if skipSyncForTesting.Load() {
		t.Fatal("expected skipSyncForTesting restored to false after subtest cleanup")
	}
}

func TestRootScopedBarrierAndDirSyncHooksIsolated(t *testing.T) {
	dirA := t.TempDir()
	dirB := t.TempDir()
	rootA, err := os.OpenRoot(dirA)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rootA.Close() })
	rootB, err := os.OpenRoot(dirB)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rootB.Close() })

	var stagesA []WriteStage
	var sawTempOnDisk bool
	t.Run("registered", func(t *testing.T) {
		RegisterBarrierForTesting(t, dirA, func(stage WriteStage, relPath, tmpPath string) {
			if relPath != filepath.Join("sub", "item.toml") {
				t.Errorf("unexpected relPath %q", relPath)
			}
			stagesA = append(stagesA, stage)
			if stage == StageAfterTempWrite {
				if _, statErr := os.Stat(filepath.Join(dirA, tmpPath)); statErr == nil {
					sawTempOnDisk = true
				}
			}
		})
		RegisterDirSyncHookForTesting(t, dirA, func(string) error {
			return errors.New("injected dir sync error")
		})

		// Write in rootB must not trigger rootA's hooks.
		if err := Write(rootB, filepath.Join("sub", "item.toml"), []byte("b\n"), 0o600); err != nil {
			t.Fatalf("rootB Write failed: %v", err)
		}
		if len(stagesA) != 0 {
			t.Fatalf("rootB triggered rootA barrier: %v", stagesA)
		}

		// Write in rootA fires all three stages and wraps ErrDirSync from rootA's dir-sync hook.
		err := Write(rootA, filepath.Join("sub", "item.toml"), []byte("a\n"), 0o600)
		if !errors.Is(err, ErrDirSync) {
			t.Fatalf("expected ErrDirSync from rootA, got %v", err)
		}
		want := []WriteStage{StageBeforeWrite, StageAfterTempWrite, StageAfterRename}
		if !slices.Equal(stagesA, want) {
			t.Fatalf("stagesA = %v, want %v", stagesA, want)
		}
		if !sawTempOnDisk {
			t.Fatal("expected temp file to exist on disk at StageAfterTempWrite")
		}
	})

	// After subtest cleanup, hooks for dirA are removed.
	stagesA = nil
	if err := Write(rootA, filepath.Join("sub", "item.toml"), []byte("a2\n"), 0o600); err != nil {
		t.Fatalf("post-cleanup rootA Write failed: %v", err)
	}
	if len(stagesA) != 0 {
		t.Fatalf("expected hooks unregistered after cleanup, got %v", stagesA)
	}
}
