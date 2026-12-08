package state

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/benalbrecht/sublet/internal/atomicfile"
)

func TestConcurrentAppAllocation(t *testing.T) {
	store, err := openTestStore(t.TempDir())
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
			err := store.WithEnsuredAppPorts(app, func(id int) int {
				return (id-1)*65536 + 1
			}, []int{8080}, func(tx *AppTx) error {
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
		for _, p := range m.AllAllocatedPorts() {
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
	store, err := openTestStore(baseDir)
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
	if err := store.WithEnsuredAppPorts("valid-app", func(id int) int { return (id-1)*65536 + 1 }, []int{8080}, func(tx *AppTx) error {
		pBlue, okB := tx.Meta().PortFor(SlotBlue, 8080)
		pGreen, okG := tx.Meta().PortFor(SlotGreen, 8080)
		if tx.Meta().ActiveSlot != SlotBlue || !okB || !okG || tx.Meta().ActivePorts()[8080] != pBlue || pBlue == pGreen {
			t.Fatalf("unexpected initial slot/port: %+v", tx.Meta())
		}
		snap, err := tx.StageRelease(ReleaseSnapshot{Image: "localhost/sublet-valid-app:v1"}, []byte("app = \"valid-app\"\n"))
		if err != nil {
			return err
		}
		meta := tx.Meta()
		meta.RecordRelease(snap.ID, DefaultReleaseRetention)
		return tx.SaveMeta(meta)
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
	store, err := openTestStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	if err := store.WithEnsuredApp("../escape", func(_ int) int { return 1 }, func(_ *AppTx) error { return nil }); err == nil {
		t.Fatal("expected traversal app name to be rejected")
	}
	if err := store.WithEnsuredApp("ok", func(_ int) int { return 1 }, func(tx *AppTx) error {
		if _, _, err := tx.EnsureVolumeDir("../escape"); err == nil {
			t.Fatal("expected traversal volume name to be rejected")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestPurgingAdmissionFinalizeAndConcurrentLockSafety(t *testing.T) {
	store, err := openTestStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	uidFn := func(id int) int { return (id-1)*65536 + 1 }

	// 1. Non-purging app cannot be finalized, and StatusPurging rejects non-purge Store mutations.
	if err := store.WithEnsuredApp("keepme", uidFn, func(tx *AppTx) error {
		tx.Meta().ActiveImage = "img:v1"
		return tx.SaveMeta(tx.Meta())
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.CommitDomains("keepme", "", []string{"keepme.example.com"}); err != nil {
		t.Fatal(err)
	}
	if err := store.FinalizePurge("keepme"); !errors.Is(err, ErrNotPurging) {
		t.Fatalf("expected ErrNotPurging from FinalizePurge on non-purging app, got %v", err)
	}

	sentinel := errors.New("stop failed")
	if err := store.WithAppForPurge("keepme", func(tx *AppTx) error {
		if err := tx.Meta().Apply(EventPurgeBegin); err != nil {
			return err
		}
		if err := tx.SaveMeta(tx.Meta()); err != nil {
			return err
		}
		return sentinel
	}); !errors.Is(err, sentinel) {
		t.Fatalf("expected sentinel error, got %v", err)
	}

	// Non-purge mutations must fail fast with ErrAppPurging while StatusPurging is set.
	if err := store.WithExistingApp("keepme", func(_ *AppTx) error {
		t.Fatal("WithExistingApp must not run on StatusPurging app")
		return nil
	}); !errors.Is(err, ErrAppPurging) {
		t.Fatalf("expected ErrAppPurging from WithExistingApp, got %v", err)
	}
	if err := store.WithEnsuredApp("keepme", uidFn, func(_ *AppTx) error {
		t.Fatal("WithEnsuredApp must not run on StatusPurging app")
		return nil
	}); !errors.Is(err, ErrAppPurging) {
		t.Fatalf("expected ErrAppPurging from WithEnsuredApp, got %v", err)
	}

	// Retryable purge via WithAppForPurge + FinalizePurge deletes apps/<app> and clears domains.
	if err := store.WithAppForPurge("keepme", func(tx *AppTx) error {
		return tx.Meta().Apply(EventPurgeBegin)
	}); err != nil {
		t.Fatalf("retry WithAppForPurge failed: %v", err)
	}
	if err := store.FinalizePurge("keepme"); err != nil {
		t.Fatalf("FinalizePurge failed: %v", err)
	}
	if err := store.FinalizePurge("keepme"); err != nil {
		t.Fatalf("idempotent FinalizePurge failed: %v", err)
	}
	if _, err := store.LoadMeta("keepme"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected ErrNotExist after FinalizePurge, got %v", err)
	}
	if domains, err := store.CommittedDomains(); err != nil || len(domains) != 0 {
		t.Fatalf("expected domains cleared after FinalizePurge, got %v err=%v", domains, err)
	}

	// 2. Hammer concurrent WithEnsuredApp, WithExistingApp, and WithAppForPurge + FinalizePurge on the same app name.
	var active atomic.Int32
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for i := range 25 {
				err := store.WithEnsuredApp("race-app", uidFn, func(tx *AppTx) error {
					if active.Add(1) != 1 {
						return fmt.Errorf("concurrent lock overlap detected in WithEnsuredApp")
					}
					defer active.Add(-1)
					m := tx.Meta()
					m.ActiveImage = fmt.Sprintf("img:v%d", i)
					return tx.SaveMeta(m)
				})
				if err != nil && !errors.Is(err, ErrAppPurging) {
					t.Errorf("WithEnsuredApp unexpected error: %v", err)
				}
			}
		})
	}
	for range 2 {
		wg.Go(func() {
			for range 25 {
				err := store.WithExistingApp("race-app", func(tx *AppTx) error {
					if active.Add(1) != 1 {
						return fmt.Errorf("concurrent lock overlap detected in WithExistingApp")
					}
					defer active.Add(-1)
					return tx.SaveMeta(tx.Meta())
				})
				if err != nil && !errors.Is(err, os.ErrNotExist) && !errors.Is(err, ErrAppPurging) {
					t.Errorf("WithExistingApp unexpected error: %v", err)
				}
			}
		})
	}
	for range 2 {
		wg.Go(func() {
			for range 25 {
				err := store.WithAppForPurge("race-app", func(tx *AppTx) error {
					if active.Add(1) != 1 {
						return fmt.Errorf("concurrent lock overlap detected in WithAppForPurge")
					}
					defer active.Add(-1)
					if err := tx.Meta().Apply(EventPurgeBegin); err != nil {
						return err
					}
					return tx.SaveMeta(tx.Meta())
				})
				if err != nil {
					if !errors.Is(err, os.ErrNotExist) {
						t.Errorf("WithAppForPurge unexpected error: %v", err)
					}
					continue
				}
				// If a sibling purge goroutine finalized and WithEnsuredApp recreated "race-app"
				// before we reached FinalizePurge, FinalizePurge must refuse with ErrNotPurging.
				if fErr := store.FinalizePurge("race-app"); fErr != nil && !errors.Is(fErr, os.ErrNotExist) && !errors.Is(fErr, ErrNotPurging) {
					t.Errorf("FinalizePurge unexpected error: %v", fErr)
				}
			}
		})
	}
	wg.Wait()
}

func TestMonotonicIDWraparoundAndDecoupledPortProbe(t *testing.T) {
	baseDir := t.TempDir()
	store, err := openTestStore(baseDir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	// Simulate foreign services occupying 18002 and 18005 (which blocks pair 18004/18005 too).
	blocked := map[int]bool{
		MinAppPort:     true, // 18002
		MinAppPort + 3: true, // 18005
	}
	store.PortAvailable = func(port int) bool { return !blocked[port] }
	uidFn := func(id int) int { return (id-1)*65536 + 1 }

	var first *Meta
	if err := store.WithEnsuredAppPorts("app-one", uidFn, []int{8080}, func(tx *AppTx) error {
		first = tx.Meta()
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if first.ID != 1 {
		t.Fatalf("first.ID = %d, want 1", first.ID)
	}
	firstPair := first.Ports["8080"]
	if firstPair.PortA != MinAppPort+4 || firstPair.PortB != MinAppPort+5 {
		t.Fatalf("first ports = %d/%d, want %d/%d (skipped occupied 18002 and 18005)",
			firstPair.PortA, firstPair.PortB, MinAppPort+4, MinAppPort+5)
	}

	// Purge app-one and allocate app-two: monotonic cursor must advance to ID=2 (no immediate ABA reuse).
	if err := store.PurgeApp("app-one"); err != nil {
		t.Fatal(err)
	}
	var second *Meta
	if err := store.WithEnsuredAppPorts("app-two", uidFn, []int{8080}, func(tx *AppTx) error {
		second = tx.Meta()
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if second.ID != 2 {
		t.Fatalf("second.ID = %d, want 2 (monotonic cursor avoids immediate reuse)", second.ID)
	}

	// Verify wraparound from MaxAppID back to 1 (skipping active ID=2).
	if err := store.saveAllocStateLocked(allocState{NextID: MaxAppID, NextPort: MaxAppPort - 1, UIDGen: 5, SubUIDStart: 1000000, SubGIDStart: 1000000}); err != nil {
		t.Fatal(err)
	}
	var third, fourth *Meta
	if err := store.WithEnsuredAppPorts("app-max", uidFn, []int{8080}, func(tx *AppTx) error {
		third = tx.Meta()
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	thirdPair := third.Ports["8080"]
	if third.ID != MaxAppID || thirdPair.PortA != MaxAppPort-1 || thirdPair.PortB != MaxAppPort {
		t.Fatalf("third = id:%d ports:%d/%d, want id:%d ports:%d/%d",
			third.ID, thirdPair.PortA, thirdPair.PortB, MaxAppID, MaxAppPort-1, MaxAppPort)
	}
	if err := store.WithEnsuredAppPorts("app-wrap", uidFn, []int{8080}, func(tx *AppTx) error {
		fourth = tx.Meta()
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if fourth.ID != 1 {
		t.Fatalf("fourth.ID = %d, want 1 after wraparound", fourth.ID)
	}
	// Wrapped NextPort to MinAppPort (18002 blocked, 18004/18005 blocked -> lands on 18006/18007).
	fourthPair := fourth.Ports["8080"]
	if fourthPair.PortA != MinAppPort+4 || fourthPair.PortB != MinAppPort+5 {
		t.Fatalf("fourth ports = %d/%d, want %d/%d after wraparound",
			fourthPair.PortA, fourthPair.PortB, MinAppPort+4, MinAppPort+5)
	}

	// Verify uidmap.json reflects exact active apps and incremented generation.
	raw, err := os.ReadFile(filepath.Join(baseDir, EgressUIDMapDirName, UIDMapFileName))
	if err != nil {
		t.Fatalf("read uidmap.json: %v", err)
	}
	var um UIDMapFile
	if err := json.Unmarshal(raw, &um); err != nil {
		t.Fatalf("parse uidmap.json: %v", err)
	}
	wantApps := map[string]int{
		"app-two":  uidFn(2),
		"app-max":  uidFn(MaxAppID),
		"app-wrap": uidFn(1),
	}
	if um.Generation < 7 || !maps.Equal(um.Apps, wantApps) {
		t.Fatalf("uidmap = %+v, want gen>=7 apps=%v", um, wantApps)
	}

	// Real loopback bind-probe test: occupy a real loopback port and verify allocator skips it.
	baseDir2 := t.TempDir()
	store2, err := openTestStore(baseDir2)
	if err != nil {
		t.Fatal(err)
	}
	defer store2.Close()

	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", MinAppPort))
	if err == nil {
		defer ln.Close()
		var probed *Meta
		if err := store2.WithEnsuredAppPorts("probe-app", uidFn, []int{8080}, func(tx *AppTx) error {
			probed = tx.Meta()
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		probedPair := probed.Ports["8080"]
		if probedPair.PortA == MinAppPort || probedPair.PortB == MinAppPort {
			t.Fatalf("allocator assigned occupied port %d: %+v", MinAppPort, probed)
		}
	}
}

func TestMaxAppIDPoolExhaustionAndReclaim(t *testing.T) {
	atomicfile.SetSkipSyncForTesting(t, true)
	baseDir := t.TempDir()
	store, err := openTestStore(baseDir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	if _, err := store.loadAllocStateLocked(); err != nil {
		t.Fatal(err)
	}

	// Pre-populate all MaxAppID (1000) app directories with valid meta.toml files directly
	// to test allocator exhaustion without 1000 sequential port-probe syscalls.
	uidFn := func(id int) int { return 1 + (id-1)*65536 }
	for id := 1; id <= MaxAppID; id++ {
		app := fmt.Sprintf("pool-%04d", id)
		pA := BasePort + 2*id
		pB := pA + 1
		raw := fmt.Sprintf("app = %q\nid = %d\nuid_offset = %d\nactive_slot = \"blue\"\nstatus = \"running\"\n[ports.\"8080\"]\nport_a = %d\nport_b = %d\n",
			app, id, uidFn(id), pA, pB)
		appDir := filepath.Join(baseDir, "apps", app)
		if err := os.MkdirAll(appDir, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(appDir, "meta.toml"), []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// The 1001st app must fail cleanly with app ID pool exhaustion.
	if err := store.WithEnsuredApp("pool-overflow", uidFn, func(*AppTx) error { return nil }); err == nil {
		t.Fatal("expected app ID pool exhaustion error on 1001st app")
	} else if !strings.Contains(err.Error(), "app ID pool exhausted") {
		t.Fatalf("unexpected exhaustion error: %v", err)
	}

	// Removing one app frees its ID and port pair for immediate reuse.
	if err := os.RemoveAll(filepath.Join(baseDir, "apps", "pool-0500")); err != nil {
		t.Fatal(err)
	}
	var reclaimed *Meta
	if err := store.WithEnsuredAppPorts("pool-reclaimed", uidFn, []int{8080}, func(tx *AppTx) error {
		reclaimed = tx.Meta()
		return nil
	}); err != nil {
		t.Fatalf("reclaim after freeing 1 slot: %v", err)
	}
	reclaimedPair := reclaimed.Ports["8080"]
	if reclaimed.ID != 500 || reclaimedPair.PortA != BasePort+1000 || reclaimedPair.PortB != BasePort+1001 {
		t.Fatalf("unexpected reclaimed allocation: %+v", reclaimed)
	}
}

func TestSaveMetaSweepsOrphanedTempFiles(t *testing.T) {
	baseDir := t.TempDir()
	store, err := openTestStore(baseDir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	uidFn := func(id int) int { return 1 + (id-1)*65536 }
	if err := store.WithEnsuredApp("sweep-app", uidFn, func(tx *AppTx) error {
		return tx.SaveMeta(tx.Meta())
	}); err != nil {
		t.Fatal(err)
	}

	// Simulate an orphaned temp file left behind by a SIGKILLed atomicfile.Write.
	orphanMeta := filepath.Join(baseDir, "apps", "sweep-app", ".meta.toml.tmp.99999.1")
	if err := os.WriteFile(orphanMeta, []byte("partial"), 0o600); err != nil {
		t.Fatal(err)
	}
	orphanUIDMap := filepath.Join(baseDir, EgressUIDMapDirName, "."+UIDMapFileName+".tmp.99999.1")
	if err := os.WriteFile(orphanUIDMap, []byte("partial"), 0o640); err != nil {
		t.Fatal(err)
	}

	if err := store.WithExistingApp("sweep-app", func(tx *AppTx) error {
		return tx.SaveMeta(tx.Meta())
	}); err != nil {
		t.Fatalf("SaveMeta: %v", err)
	}
	if _, err := os.Stat(orphanMeta); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected SaveMeta to sweep %s, stat err=%v", orphanMeta, err)
	}

	if err := store.SyncEgressUIDMap(); err != nil {
		t.Fatalf("SyncEgressUIDMap: %v", err)
	}
	if _, err := os.Stat(orphanUIDMap); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected SyncEgressUIDMap to sweep %s, stat err=%v", orphanUIDMap, err)
	}
}

func TestUIDMapConsistentUnderConcurrentAllocAndPurge(t *testing.T) {
	baseDir := t.TempDir()
	store, err := openTestStore(baseDir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	store.PortAvailable = func(int) bool { return true }
	uidFn := func(id int) int { return (id-1)*65536 + 1 }

	var wg sync.WaitGroup
	for i := range 6 {
		wg.Go(func() {
			app := fmt.Sprintf("conc-%d", i)
			for range 10 {
				if err := store.WithEnsuredApp(app, uidFn, func(_ *AppTx) error { return nil }); err != nil {
					t.Errorf("ensure %s: %v", app, err)
				}
				if err := store.PurgeApp(app); err != nil {
					t.Errorf("purge %s: %v", app, err)
				}
			}
			if i%2 == 0 {
				if err := store.WithEnsuredApp(app, uidFn, func(_ *AppTx) error { return nil }); err != nil {
					t.Errorf("final ensure %s: %v", app, err)
				}
			}
		})
	}
	wg.Wait()

	listed, err := store.ListApps()
	if err != nil {
		t.Fatal(err)
	}
	want := make(map[string]int, len(listed))
	for _, a := range listed {
		want[a.App] = a.UIDOffset
	}
	raw, err := os.ReadFile(filepath.Join(baseDir, EgressUIDMapDirName, UIDMapFileName))
	if err != nil {
		t.Fatal(err)
	}
	var um UIDMapFile
	if err := json.Unmarshal(raw, &um); err != nil {
		t.Fatal(err)
	}
	if !maps.Equal(um.Apps, want) {
		t.Fatalf("uidmap.json drifted from ListApps: got %v, want %v", um.Apps, want)
	}
	if um.Generation == 0 {
		t.Fatalf("expected non-zero uidmap generation")
	}
}

func TestEnsureAppRepairsMissingUIDMapOnRetry(t *testing.T) {
	baseDir := t.TempDir()
	uidMapDir := filepath.Join(t.TempDir(), "egress")
	store, err := openTestStore(baseDir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	store.PortAvailable = func(int) bool { return true }
	store.EgressUIDMapDir = uidMapDir
	uidFn := func(id int) int { return (id-1)*65536 + 1 }

	var siblingOffset int
	if err := store.WithEnsuredApp("sibling", uidFn, func(tx *AppTx) error {
		siblingOffset = tx.Meta().UIDOffset
		return nil
	}); err != nil {
		t.Fatalf("allocate sibling: %v", err)
	}

	readUIDMap := func() UIDMapFile {
		t.Helper()
		raw, rErr := os.ReadFile(filepath.Join(uidMapDir, UIDMapFileName))
		if rErr != nil {
			t.Fatalf("read uidmap.json: %v", rErr)
		}
		var um UIDMapFile
		if uErr := json.Unmarshal(raw, &um); uErr != nil {
			t.Fatalf("unmarshal uidmap.json: %v", uErr)
		}
		return um
	}
	initialMap := readUIDMap()
	if initialMap.Apps["sibling"] != siblingOffset {
		t.Fatalf("initial uidmap missing sibling: %+v", initialMap)
	}

	// Point EgressUIDMapDir at a regular file so the new app writes meta.toml
	// and then deterministically fails writing uidmap.json (even when running as root).
	blocker := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(blocker, []byte("blocker"), 0o600); err != nil {
		t.Fatal(err)
	}
	store.EgressUIDMapDir = blocker

	if err := store.WithEnsuredApp("retry-app", uidFn, func(_ *AppTx) error { return nil }); err == nil {
		t.Fatal("expected first WithEnsuredApp to fail when EgressUIDMapDir is a regular file")
	}
	if _, err := store.LoadMeta("retry-app"); err != nil {
		t.Fatalf("expected meta.toml to remain on disk after uidmap write failure, got: %v", err)
	}

	// Restore the valid directory and retry allocation; ensureApp must repair uidmap.json
	// while preserving the sibling entry and bumping generation.
	store.EgressUIDMapDir = uidMapDir
	var retryOffset int
	if err := store.WithEnsuredApp("retry-app", uidFn, func(tx *AppTx) error {
		retryOffset = tx.Meta().UIDOffset
		return nil
	}); err != nil {
		t.Fatalf("retry WithEnsuredApp failed: %v", err)
	}

	repaired := readUIDMap()
	if repaired.Apps["retry-app"] != retryOffset {
		t.Fatalf("repaired uidmap[%q] = %d, want %d (full=%+v)", "retry-app", repaired.Apps["retry-app"], retryOffset, repaired)
	}
	if repaired.Apps["sibling"] != siblingOffset {
		t.Fatalf("sibling entry changed after repair: got %d, want %d", repaired.Apps["sibling"], siblingOffset)
	}
	if repaired.Generation <= initialMap.Generation {
		t.Fatalf("expected uidmap generation to increase: initial=%d repaired=%d", initialMap.Generation, repaired.Generation)
	}
}

func TestRecoverPurgeMidRemoveAllAndLiveClaimPreservation(t *testing.T) {
	baseDir := t.TempDir()
	uidMapDir := t.TempDir()
	store, err := openTestStore(baseDir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	store.EgressUIDMapDir = uidMapDir

	uidFn := func(id int) int { return id*65536 + 1 }

	// 1. Allocate an app and commit a domain.
	if err := store.WithEnsuredApp("ghost", uidFn, func(_ *AppTx) error { return nil }); err != nil {
		t.Fatalf("WithEnsuredApp: %v", err)
	}
	claimID, err := store.ClaimDomains("ghost", []string{"ghost.example.com"})
	if err != nil {
		t.Fatalf("ClaimDomains: %v", err)
	}
	if err := store.CommitDomains("ghost", claimID, []string{"ghost.example.com"}); err != nil {
		t.Fatalf("CommitDomains: %v", err)
	}

	// 2. While meta.toml still exists (even in StatusPurging), RecoverPurge must refuse with ErrNotPurging
	//    and leave apps/ghost untouched.
	if err := store.WithAppForPurge("ghost", func(tx *AppTx) error {
		m := tx.Meta()
		if err := m.Apply(EventPurgeBegin); err != nil {
			return err
		}
		return tx.SaveMeta(m)
	}); err != nil {
		t.Fatalf("mark purging: %v", err)
	}
	if cleaned, err := store.RecoverPurge("ghost"); !errors.Is(err, ErrNotPurging) || cleaned {
		t.Fatalf("expected (false, ErrNotPurging) when meta.toml exists, got (%v, %v)", cleaned, err)
	}
	if _, err := store.LoadMeta("ghost"); err != nil {
		t.Fatalf("RecoverPurge must not delete apps/ghost while meta.toml exists: %v", err)
	}

	// 3. Simulate SIGKILL mid-RemoveAll: meta.toml is deleted, but a residual file remains under apps/ghost/,
	//    and a concurrent deploy has reserved a live-PID PendingClaim for "ghost" while a crashed deploy
	//    left a dead-PID PendingClaim.
	if err := os.Remove(filepath.Join(baseDir, "apps", "ghost", "meta.toml")); err != nil {
		t.Fatal(err)
	}
	residual := filepath.Join(baseDir, "apps", "ghost", "volumes", "leftover.txt")
	if err := os.MkdirAll(filepath.Dir(residual), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(residual, []byte("leftover"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Add a live-PID claim (current process) and a dead-PID claim (PID 99999999).
	liveClaimID, err := store.ClaimDomains("ghost", []string{"new-ghost.example.com"})
	if err != nil {
		t.Fatalf("live ClaimDomains: %v", err)
	}
	store.PIDAlive = func(pid int) bool { return pid == os.Getpid() }
	allocLock, err := store.acquireLock(filepath.Join("apps", ".alloc.lock"))
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.loadAllocStateLocked()
	if err != nil {
		_ = allocLock.unlock()
		t.Fatal(err)
	}
	st.PendingClaims["dead-claim"] = DomainClaim{App: "ghost", Domains: []string{"dead.example.com"}, PID: 99999999}
	if err := store.saveAllocStateLocked(st); err != nil {
		_ = allocLock.unlock()
		t.Fatal(err)
	}
	_ = allocLock.unlock()

	// 4. WithAppForPurge must return ErrAppNotFound (and os.ErrNotExist).
	if err := store.WithAppForPurge("ghost", func(_ *AppTx) error { return nil }); !errors.Is(err, ErrAppNotFound) || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected ErrAppNotFound+os.ErrNotExist from WithAppForPurge, got %v", err)
	}

	// 5. RecoverPurge must delete residual apps/ghost, clear committed domains + dead-PID claim,
	//    rewrite uidmap.json without "ghost", and PRESERVE the live-PID PendingClaim.
	cleaned, err := store.RecoverPurge("ghost")
	if err != nil || !cleaned {
		t.Fatalf("RecoverPurge(ghost) = (%v, %v), want (true, nil)", cleaned, err)
	}
	if _, err := os.Stat(filepath.Join(baseDir, "apps", "ghost")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected residual apps/ghost dir to be deleted, stat err=%v", err)
	}
	committed, err := store.CommittedDomains()
	if err != nil {
		t.Fatal(err)
	}
	if _, exists := committed["ghost.example.com"]; exists {
		t.Fatalf("expected committed domain ghost.example.com to be cleared, got %v", committed)
	}
	stAfter, err := store.loadAllocStateLocked()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := stAfter.PendingClaims[liveClaimID]; !ok {
		t.Fatalf("RecoverPurge deleted live-PID PendingClaim %q", liveClaimID)
	}
	if _, ok := stAfter.PendingClaims["dead-claim"]; ok {
		t.Fatalf("RecoverPurge failed to prune dead-PID PendingClaim")
	}
	rawUID, err := os.ReadFile(filepath.Join(uidMapDir, UIDMapFileName))
	if err != nil {
		t.Fatal(err)
	}
	var um UIDMapFile
	if err := json.Unmarshal(rawUID, &um); err != nil {
		t.Fatal(err)
	}
	if _, ok := um.Apps["ghost"]; ok {
		t.Fatalf("expected ghost removed from uidmap.json, got %+v", um.Apps)
	}

	// 6. Calling RecoverPurge again (or on a typo) must be a clean no-op (cleaned=false, err=nil).
	cleaned2, err := store.RecoverPurge("ghost")
	if err != nil || cleaned2 {
		t.Fatalf("second RecoverPurge(ghost) = (%v, %v), want (false, nil)", cleaned2, err)
	}
	cleanedTypo, err := store.RecoverPurge("nonexistent-typo")
	if err != nil || cleanedTypo {
		t.Fatalf("RecoverPurge(nonexistent-typo) = (%v, %v), want (false, nil)", cleanedTypo, err)
	}
}

func TestLoadMetaFailsClosedOnCorruptSlotAndZeroUIDOffset(t *testing.T) {
	base := t.TempDir()
	store, err := openTestStore(base)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	store.PortAvailable = func(int) bool { return true }

	if err := store.WithEnsuredApp("badmeta", func(id int) int { return (id-1)*65536 + 1 }, func(*AppTx) error { return nil }); err != nil {
		t.Fatal(err)
	}
	metaPath := filepath.Join(base, "apps", "badmeta", "meta.toml")

	// 1. Invalid active_slot must fail closed (never silently default to blue).
	if err := os.WriteFile(metaPath, []byte("app = \"badmeta\"\nid = 1\nuid_offset = 1\nport_a = 18002\nport_b = 18003\nactive_slot = \"yellow\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.LoadMeta("badmeta"); err == nil || !strings.Contains(err.Error(), "invalid active_slot") {
		t.Fatalf("expected LoadMeta to fail closed on invalid active_slot, got: %v", err)
	}

	// 2. UIDOffset < 1 must fail closed (never map container root to host 0).
	if err := os.WriteFile(metaPath, []byte("app = \"badmeta\"\nid = 1\nuid_offset = 0\nport_a = 18002\nport_b = 18003\nactive_slot = \"blue\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.LoadMeta("badmeta"); err == nil || !strings.Contains(err.Error(), "invalid uid_offset") {
		t.Fatalf("expected LoadMeta to fail closed on uid_offset=0, got: %v", err)
	}
	for _, field := range []string{"", `status = ""`, `status = "unknown"`} {
		raw := "app = 'badmeta'\nuid_offset = 1\nactive_slot = 'blue'\n" + field
		if err := os.WriteFile(metaPath, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := store.LoadMeta("badmeta"); err == nil || !strings.Contains(err.Error(), "invalid status") {
			t.Errorf("LoadMeta with %q: %v", field, err)
		}
	}
}

func TestPurgeAppRefusesWhileRouteExists(t *testing.T) {
	store, err := openTestStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	store.PortAvailable = func(int) bool { return true }
	routePresent := true
	store.RouteDomains = func(app string) ([]string, bool, error) {
		if app == "routed" && routePresent {
			return []string{"routed.example.com"}, true, nil
		}
		return nil, false, nil
	}

	if err := store.WithEnsuredApp("routed", func(id int) int { return (id-1)*65536 + 1 }, func(*AppTx) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if err := store.PurgeApp("routed"); err == nil || !strings.Contains(err.Error(), "traefik route is still present") {
		t.Fatalf("expected PurgeApp to fail while route exists, got: %v", err)
	}
	routePresent = false
	if err := store.PurgeApp("routed"); err != nil {
		t.Fatalf("expected PurgeApp to succeed once route removed, got: %v", err)
	}

	// Verify PurgeApp acquires app.lock BEFORE checking the route: an in-flight transaction
	// holding app.lock that publishes a route before unlocking must block PurgeApp and cause
	// PurgeApp's post-lock route check to refuse deletion.
	if err := store.WithEnsuredApp("raced", func(id int) int { return (id-1)*65536 + 1 }, func(*AppTx) error { return nil }); err != nil {
		t.Fatal(err)
	}
	var racedRoutePresent atomic.Bool
	store.RouteDomains = func(app string) ([]string, bool, error) {
		if app == "raced" && racedRoutePresent.Load() {
			return []string{"raced.example.com"}, true, nil
		}
		return nil, false, nil
	}
	lockHeld := make(chan struct{})
	releaseLock := make(chan struct{})
	txDone := make(chan error, 1)
	go func() {
		txDone <- store.WithExistingApp("raced", func(*AppTx) error {
			close(lockHeld)
			<-releaseLock
			racedRoutePresent.Store(true)
			return nil
		})
	}()
	<-lockHeld
	purgeDone := make(chan error, 1)
	go func() {
		purgeDone <- store.PurgeApp("raced")
	}()
	time.Sleep(40 * time.Millisecond)
	close(releaseLock)
	if err := <-txDone; err != nil {
		t.Fatalf("WithExistingApp(raced): %v", err)
	}
	if err := <-purgeDone; err == nil || !strings.Contains(err.Error(), "traefik route is still present") {
		t.Fatalf("expected PurgeApp to observe route published before app.lock release, got: %v", err)
	}
}

func TestLockOrderContentionBounded(t *testing.T) {
	// Exercise concurrent allocator-first paths (ClaimDomains, SyncAppDomains, SyncEgressUIDMap,
	// WithEnsuredApp) alongside per-app lock holders (WithExistingApp) under a strict deadline
	// so any inverted lock acquisition or livelock fails CI instead of hanging.
	store, err := openTestStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	uidFn := func(id int) int { return (id-1)*65536 + 1 }
	for _, app := range []string{"lock-a", "lock-b"} {
		if err := store.WithEnsuredApp(app, uidFn, func(tx *AppTx) error {
			m := tx.Meta()
			if err := m.Apply(EventDeployOK); err != nil {
				return err
			}
			m.ActiveImage = "img:v1"
			return tx.SaveMeta(m)
		}); err != nil {
			t.Fatalf("seed %s: %v", app, err)
		}
	}

	done := make(chan error, 4)
	const iters = 15

	// Actor 1: repeated per-app transactions holding app.lock.
	go func() {
		for range iters {
			if err := store.WithExistingApp("lock-a", func(tx *AppTx) error {
				time.Sleep(time.Millisecond)
				return tx.SaveMeta(tx.Meta())
			}); err != nil {
				done <- fmt.Errorf("WithExistingApp(lock-a): %w", err)
				return
			}
		}
		done <- nil
	}()

	// Actor 2: repeated allocator-first domain claims + releases competing for lock-a/lock-b.
	go func() {
		for i := range iters {
			dom := fmt.Sprintf("c-%d.example.com", i)
			cid, err := store.ClaimDomains("lock-b", []string{dom})
			if err != nil {
				done <- fmt.Errorf("ClaimDomains: %w", err)
				return
			}
			if err := store.ReleaseDomainClaim(cid); err != nil {
				done <- fmt.Errorf("ReleaseDomainClaim: %w", err)
				return
			}
		}
		done <- nil
	}()

	// Actor 3: repeated SyncAppDomains (takes .alloc.lock then try-locks app.lock).
	go func() {
		for range iters {
			if _, _, err := store.SyncAppDomains("lock-a", ""); err != nil && !errors.Is(err, ErrAppLockBusy) {
				done <- fmt.Errorf("SyncAppDomains(lock-a): %w", err)
				return
			}
		}
		done <- nil
	}()

	// Actor 4: repeated SyncEgressUIDMap under .alloc.lock.
	go func() {
		for range iters {
			if err := store.SyncEgressUIDMap(); err != nil {
				done <- fmt.Errorf("SyncEgressUIDMap: %w", err)
				return
			}
		}
		done <- nil
	}()

	timer := time.NewTimer(10 * time.Second)
	defer timer.Stop()
	for range 4 {
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-timer.C:
			t.Fatal("lock-order contention test timed out (possible deadlock)")
		}
	}
}

func TestWithEnsuredAppTrackedCountsPurgeRetry(t *testing.T) {
	store, err := openTestStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	store.PortAvailable = func(int) bool { return true }

	var purged atomic.Bool
	store.BeforeAppLock = func(app string) {
		if purged.Swap(true) {
			return
		}
		if err := store.PurgeApp(app); err != nil {
			t.Errorf("PurgeApp(%s): %v", app, err)
		}
	}
	n, err := store.WithEnsuredAppTracked("retryapp", func(id int) int { return (id-1)*65536 + 1 }, func(tx *AppTx) error {
		if !tx.Created() {
			return fmt.Errorf("surviving generation should be the one this call published")
		}
		if tx.Meta().Status != StatusUndeployed {
			return fmt.Errorf("status = %s", tx.Meta().Status)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Fatalf("allocations = %d, want 2", n)
	}
}

func TestMultiPortAllocationEnsurePortsAndSecretBeforeDeploy(t *testing.T) {
	baseDir := t.TempDir()
	store, err := openTestStore(baseDir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	store.PortAvailable = func(int) bool { return true }
	uidFn := func(id int) int { return (id-1)*65536 + 1 }

	// 1. Secret set before first deploy allocates ID/UIDOffset with empty Ports.
	if err := store.WithEnsuredApp("minio", uidFn, func(tx *AppTx) error {
		if len(tx.Meta().Ports) != 0 {
			return fmt.Errorf("expected empty Ports before first deploy, got %+v", tx.Meta().Ports)
		}
		return nil
	}); err != nil {
		t.Fatalf("WithEnsuredApp (pre-deploy secret): %v", err)
	}

	// 2. First deploy allocates ports 9000 and 9001 atomically.
	var p9000, p9001 PortPair
	if err := store.WithEnsuredAppPorts("minio", uidFn, []int{9000, 9001}, func(tx *AppTx) error {
		m := tx.Meta()
		if len(m.Ports) != 2 {
			return fmt.Errorf("expected 2 allocated port pairs, got %+v", m.Ports)
		}
		p9000 = m.Ports["9000"]
		p9001 = m.Ports["9001"]
		return nil
	}); err != nil {
		t.Fatalf("WithEnsuredAppPorts: %v", err)
	}
	if p9000.PortA == p9001.PortA || p9000.PortB == p9001.PortB {
		t.Fatalf("overlapping port pairs: 9000=%+v 9001=%+v", p9000, p9001)
	}

	// 3. EnsurePorts adds port 9002 without mutating existing 9000/9001 allocations.
	if err := store.EnsurePorts("minio", []int{9000, 9002}); err != nil {
		t.Fatalf("EnsurePorts: %v", err)
	}
	loaded, err := store.LoadMeta("minio")
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Ports["9000"] != p9000 || loaded.Ports["9001"] != p9001 {
		t.Fatalf("EnsurePorts mutated existing ports: got %+v", loaded.Ports)
	}
	if _, ok := loaded.Ports["9002"]; !ok {
		t.Fatalf("EnsurePorts did not allocate 9002: %+v", loaded.Ports)
	}

	// 4. Post-stop pruning removes 9001 and frees its ports for another app.
	if err := store.WithExistingApp("minio", func(tx *AppTx) error {
		m := tx.Meta()
		delete(m.Ports, "9001")
		return tx.SaveMeta(m)
	}); err != nil {
		t.Fatalf("prune 9001: %v", err)
	}
	if loaded, err := store.LoadMeta("minio"); err != nil {
		t.Fatal(err)
	} else if _, stillThere := loaded.Ports["9001"]; stillThere {
		t.Fatalf("expected 9001 pruned, still present: %+v", loaded.Ports)
	}
}
