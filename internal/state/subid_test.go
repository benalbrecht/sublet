package state_test

import (
	"strings"
	"testing"

	"github.com/benalbrecht/sublet/internal/state"
)

func TestSubIDOffsetPersistenceBackfillAndDriftDetection(t *testing.T) {
	baseDir := t.TempDir()
	store, err := state.Open(baseDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	store.PortAvailable = func(int) bool { return true }

	uidOffsetFn := func(id int) int { return (id-1)*65536 + 1 }

	// 1. Simulate pre-existing upgraded host: allocate app before SubIDProvider is enabled.
	if err := store.WithEnsuredApp("legacy", uidOffsetFn, func(_ *state.AppTx) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if _, _, recorded, err := store.AllocSubIDStarts(); err != nil || recorded {
		t.Fatalf("expected unrecorded subid starts before provider enabled, got recorded=%v err=%v", recorded, err)
	}

	// 2. Enable SubIDProvider: existing-app deploy backfills .alloc.state instead of failing on 0 != live.
	liveUID, liveGID := 1000000, 1000000
	store.SubIDProvider = func() (int, int, bool) { return liveUID, liveGID, true }

	if err := store.WithEnsuredApp("legacy", uidOffsetFn, func(_ *state.AppTx) error { return nil }); err != nil {
		t.Fatalf("expected upgraded-host backfill to succeed, got %v", err)
	}
	gotU, gotG, recorded, err := store.AllocSubIDStarts()
	if err != nil || !recorded || gotU != 1000000 || gotG != 1000000 {
		t.Fatalf("AllocSubIDStarts = (%d, %d, %v, %v), want (1000000, 1000000, true, nil)", gotU, gotG, recorded, err)
	}

	// 3. Matching offsets on existing app pass cleanly.
	if err := store.WithEnsuredApp("legacy", uidOffsetFn, func(_ *state.AppTx) error { return nil }); err != nil {
		t.Fatalf("expected matching offsets to succeed, got %v", err)
	}

	// 4. Drifted /etc/subuid fails fast for BOTH existing and new apps.
	liveUID = 2000000
	if err := store.WithEnsuredApp("legacy", uidOffsetFn, func(_ *state.AppTx) error {
		t.Fatal("callback must not run when /etc/subuid drifted")
		return nil
	}); err == nil || !strings.Contains(err.Error(), "drifted") {
		t.Fatalf("expected subuid drift error on existing app, got %v", err)
	}
	if err := store.WithEnsuredApp("brandnew", uidOffsetFn, func(_ *state.AppTx) error {
		t.Fatal("callback must not run when /etc/subuid drifted")
		return nil
	}); err == nil || !strings.Contains(err.Error(), "drifted") {
		t.Fatalf("expected subuid drift error on new app, got %v", err)
	}
}
