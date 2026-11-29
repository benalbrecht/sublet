package state

import (
	"fmt"
	"sync"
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
			meta, created, err := store.EnsureApp(app, func(id int) int {
				return (id-1)*65536 + 1
			})
			if err != nil {
				errs[i] = err
				return
			}
			if !created {
				errs[i] = fmt.Errorf("expected created=true for %s", app)
				return
			}
			results[i] = meta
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

	// Re-calling EnsureApp returns existing metadata with created=false.
	again, created, err := store.EnsureApp("app-00", func(id int) int { return (id-1)*65536 + 1 })
	if err != nil || created || again.ID != results[0].ID {
		t.Fatalf("EnsureApp idempotency failed: meta=%+v created=%v err=%v", again, created, err)
	}
}

func TestTraversalRejected(t *testing.T) {
	store, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	if _, _, err := store.EnsureApp("../escape", func(id int) int { return 1 }); err == nil {
		t.Fatal("expected traversal app name to be rejected")
	}
	if _, _, err := store.EnsureVolumeDir("ok", "../escape"); err == nil {
		t.Fatal("expected traversal volume name to be rejected")
	}
}
