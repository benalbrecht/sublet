package atomicfile

import (
	"os"
	"path/filepath"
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
