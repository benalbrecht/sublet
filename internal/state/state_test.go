package state

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
)

func TestConcurrentAppAllocation(t *testing.T) {
	store, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer store.Close()

	const n = 12
	var wg sync.WaitGroup
	results := make([]*Meta, n)
	errs := make([]error, n)

	for i := range n {
		wg.Go(func() {
			app := fmt.Sprintf("app-%02d", i)
			err := store.WithEnsuredApp(app, func(id int) int {
				return (id-1)*65536 + 1
			}, func(tx *AppTx) error {
				if !tx.Created() {
					return fmt.Errorf("expected created=true for %s", app)
				}
				results[i] = tx.Meta()
				return nil
			})
			errs[i] = err
		})
	}
	wg.Wait()

	seenIDs := make(map[int]struct{}, n)
	seenPorts := make(map[int]struct{}, 2*n)
	seenOffsets := make(map[int]struct{}, n)
	for i := range n {
		if errs[i] != nil {
			t.Fatalf("worker %d failed: %v", i, errs[i])
		}
		m := results[i]
		if _, dup := seenIDs[m.ID]; dup {
			t.Fatalf("duplicate app ID %d", m.ID)
		}
		seenIDs[m.ID] = struct{}{}
		if _, dup := seenOffsets[m.UIDOffset]; dup {
			t.Fatalf("duplicate UIDOffset %d", m.UIDOffset)
		}
		seenOffsets[m.UIDOffset] = struct{}{}
		for _, p := range []int{m.PortA, m.PortB} {
			if _, dup := seenPorts[p]; dup {
				t.Fatalf("duplicate port %d", p)
			}
			seenPorts[p] = struct{}{}
		}
	}

	// Concurrent WithEnsuredApp on the SAME brand-new app name reports created=true exactly once.
	var createdCount atomic.Int32
	for range 8 {
		wg.Go(func() {
			if err := store.WithEnsuredApp("shared-app", func(id int) int { return (id-1)*65536 + 1 }, func(tx *AppTx) error {
				if tx.Created() {
					createdCount.Add(1)
				}
				return nil
			}); err != nil {
				t.Errorf("concurrent same-app WithEnsuredApp failed: %v", err)
			}
		})
	}
	wg.Wait()
	if createdCount.Load() != 1 {
		t.Fatalf("expected created=true once for concurrent same-app allocation, got %d", createdCount.Load())
	}
}

func TestWithExistingAppDoesNotCreateOrphanDirAndStrayDirsIgnored(t *testing.T) {
	baseDir := t.TempDir()
	store, err := Open(baseDir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	// Typo on nonexistent app must fail with ErrNotExist and NOT create apps/ghost/.
	err = store.WithExistingApp("ghost", func(_ *AppTx) error { return nil })
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected ErrNotExist, got %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(baseDir, "apps", "ghost")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("WithExistingApp created orphan directory for nonexistent app")
	}

	// Stray non-app directories inside apps/ must not break ListApps or allocation.
	if err := os.Mkdir(filepath.Join(baseDir, "apps", "NOT_AN_APP"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := store.WithEnsuredApp("valid-app", func(id int) int { return (id-1)*65536 + 1 }, func(tx *AppTx) error {
		if tx.Meta().ActiveSlot != SlotBlue || tx.Meta().ActivePort() != tx.Meta().PortA {
			t.Fatalf("unexpected initial slot/port: %+v", tx.Meta())
		}
		otherSlot, otherPort := tx.Meta().InactiveSlot()
		if otherSlot != SlotGreen || otherPort != tx.Meta().PortB {
			t.Fatalf("unexpected InactiveSlot: %s/%d", otherSlot, otherPort)
		}
		return tx.SaveManifest([]byte("app = \"valid-app\"\n"))
	}); err != nil {
		t.Fatalf("WithEnsuredApp with stray dir failed: %v", err)
	}

	apps, err := store.ListApps()
	if err != nil || len(apps) != 1 || apps[0].App != "valid-app" {
		t.Fatalf("ListApps = (%+v, %v), want [valid-app]", apps, err)
	}
	if raw, err := store.LoadManifest("valid-app"); err != nil || string(raw) != "app = \"valid-app\"\n" {
		t.Fatalf("LoadManifest = (%q, %v)", raw, err)
	}
	if vp, err := store.VolumeHostPath("valid-app", "data"); err != nil || vp != filepath.Join(store.BaseDir(), "apps", "valid-app", "volumes", "data") {
		t.Fatalf("VolumeHostPath = (%q, %v)", vp, err)
	}

	// PurgeApp removes app cleanly and is idempotent.
	if err := store.PurgeApp("valid-app"); err != nil {
		t.Fatalf("PurgeApp failed: %v", err)
	}
	if err := store.PurgeApp("valid-app"); err != nil {
		t.Fatalf("idempotent PurgeApp failed: %v", err)
	}
	if apps, err := store.ListApps(); err != nil || len(apps) != 0 {
		t.Fatalf("expected 0 apps after PurgeApp, got %+v (err=%v)", apps, err)
	}
}

func TestTraversalRejected(t *testing.T) {
	store, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	if err := store.WithEnsuredApp("../escape", func(id int) int { return 1 }, func(_ *AppTx) error { return nil }); err == nil {
		t.Fatal("expected traversal app name to be rejected")
	}
	if err := store.WithEnsuredApp("ok", func(id int) int { return 1 }, func(tx *AppTx) error {
		if _, _, err := tx.EnsureVolumeDir("../escape"); err == nil {
			t.Fatal("expected traversal volume name to be rejected")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
