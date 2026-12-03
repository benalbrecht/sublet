package state

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestReleaseSnapshotsAndRetention(t *testing.T) {
	store, err := openTestStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	if err := store.WithEnsuredApp("myapp", func(id int) int { return (id-1)*65536 + 1 }, func(tx *AppTx) error {
		if _, _, err := tx.PreviousRelease(); err == nil {
			t.Fatal("expected PreviousRelease error when no releases exist")
		}
		if _, err := tx.LoadManifest(); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected ErrNotExist for LoadManifest before first release, got %v", err)
		}
		if _, err := tx.StageRelease(ReleaseSnapshot{Image: "localhost/sublet-myapp:empty"}, nil); err == nil {
			t.Fatal("expected StageRelease error for empty manifest")
		}

		for i := 1; i <= 5; i++ {
			raw := []byte(fmt.Sprintf("app = \"myapp\"\ndomains = [\"myapp.example.com\"]\n[env]\nV = \"%d\"\n[web]\nport = 3000\n", i))
			snap, err := tx.StageRelease(ReleaseSnapshot{
				Image:      fmt.Sprintf("localhost/sublet-myapp:v%d", i),
				LocalImage: true,
				GitSHA:     fmt.Sprintf("sha%d", i),
			}, raw)
			if err != nil {
				t.Fatalf("StageRelease %d: %v", i, err)
			}
			if snap.ID != fmt.Sprintf("%06d", i) {
				t.Fatalf("snap.ID = %q, want %06d", snap.ID, i)
			}
			meta := tx.Meta()
			meta.RecordRelease(snap.ID, DefaultReleaseRetention)
			if err := tx.SaveMeta(meta); err != nil {
				t.Fatalf("SaveMeta %d: %v", i, err)
			}
			if err := tx.PruneReleases(); err != nil {
				t.Fatalf("PruneReleases %d: %v", i, err)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	list, err := store.ListReleases("myapp")
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != DefaultReleaseRetention {
		t.Fatalf("len(list) = %d, want %d (retention cap)", len(list), DefaultReleaseRetention)
	}
	if list[0].Image != "localhost/sublet-myapp:v5" || list[2].Image != "localhost/sublet-myapp:v3" {
		t.Fatalf("unexpected release order/retention: %+v", list)
	}

	activeManifest, err := store.LoadManifest("myapp")
	if err != nil || string(activeManifest) != "app = \"myapp\"\ndomains = [\"myapp.example.com\"]\n[env]\nV = \"5\"\n[web]\nport = 3000\n" {
		t.Fatalf("unexpected LoadManifest: %q err=%v", activeManifest, err)
	}

	prev, raw, err := store.PreviousRelease("myapp")
	if err != nil {
		t.Fatal(err)
	}
	if prev.ID != "000004" || prev.Image != "localhost/sublet-myapp:v4" || len(raw) == 0 {
		t.Fatalf("unexpected PreviousRelease: %+v raw=%q", prev, raw)
	}

	if _, _, err := store.LoadRelease("myapp", "../000004"); err == nil {
		t.Fatal("expected traversal release id rejected")
	}
}

func TestStageReleaseCrashOrphanInvisibleAndPruned(t *testing.T) {
	baseDir := t.TempDir()
	store, err := openTestStore(baseDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	rawV1 := []byte("app = \"myapp\"\ndomains = [\"v1.example.com\"]\n[web]\nport = 3000\n")
	rawV2 := []byte("app = \"myapp\"\ndomains = [\"v2.example.com\"]\n[web]\nport = 3000\n")
	rawOrphan := []byte("app = \"myapp\"\ndomains = [\"orphan.example.com\"]\n[web]\nport = 3000\n")
	rawV3 := []byte("app = \"myapp\"\ndomains = [\"v3.example.com\"]\n[web]\nport = 3000\n")

	// Commit v1 and v2, then stage an uncommitted orphan (simulating crash before SaveMeta).
	var orphanID string
	if err := store.WithEnsuredApp("myapp", func(id int) int { return (id-1)*65536 + 1 }, func(tx *AppTx) error {
		for _, tc := range []struct {
			img string
			raw []byte
		}{
			{"localhost/sublet-myapp:v1", rawV1},
			{"localhost/sublet-myapp:v2", rawV2},
		} {
			snap, err := tx.StageRelease(ReleaseSnapshot{Image: tc.img}, tc.raw)
			if err != nil {
				return err
			}
			meta := tx.Meta()
			meta.RecordRelease(snap.ID, DefaultReleaseRetention)
			if err := tx.SaveMeta(meta); err != nil {
				return err
			}
		}
		orphan, err := tx.StageRelease(ReleaseSnapshot{Image: "localhost/sublet-myapp:orphan"}, rawOrphan)
		if err != nil {
			return err
		}
		orphanID = orphan.ID
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Uncommitted orphan must be invisible to LoadManifest, ListReleases, and PreviousRelease.
	gotManifest, err := store.LoadManifest("myapp")
	if err != nil || string(gotManifest) != string(rawV2) {
		t.Fatalf("LoadManifest saw orphan or wrong release: got %q err=%v", gotManifest, err)
	}
	rels, err := store.ListReleases("myapp")
	if err != nil || len(rels) != 2 || rels[0].ID != "000002" || rels[1].ID != "000001" {
		t.Fatalf("ListReleases exposed uncommitted orphan: %+v err=%v", rels, err)
	}
	prev, _, err := store.PreviousRelease("myapp")
	if err != nil || prev.ID != "000001" {
		t.Fatalf("PreviousRelease = (%+v, %v), want 000001", prev, err)
	}
	if _, err := os.Stat(filepath.Join(baseDir, "apps", "myapp", "releases", orphanID)); err != nil {
		t.Fatalf("expected orphan dir on disk before prune: %v", err)
	}

	// Next StageRelease must allocate monotonic ID > orphanID (000004), and PruneReleases deletes orphanID (000003).
	if err := store.WithExistingApp("myapp", func(tx *AppTx) error {
		snap, err := tx.StageRelease(ReleaseSnapshot{Image: "localhost/sublet-myapp:v3"}, rawV3)
		if err != nil {
			return err
		}
		if snap.ID != "000004" {
			t.Fatalf("expected monotonic ID 000004 past orphan %s, got %s", orphanID, snap.ID)
		}
		meta := tx.Meta()
		meta.RecordRelease(snap.ID, DefaultReleaseRetention)
		if err := tx.SaveMeta(meta); err != nil {
			return err
		}
		return tx.PruneReleases()
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(filepath.Join(baseDir, "apps", "myapp", "releases", orphanID)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected PruneReleases to remove orphan dir %s, stat err=%v", orphanID, err)
	}
	rels, err = store.ListReleases("myapp")
	if err != nil || len(rels) != 3 || rels[0].ID != "000004" || rels[1].ID != "000002" || rels[2].ID != "000001" {
		t.Fatalf("unexpected ListReleases after prune: %+v err=%v", rels, err)
	}
}
