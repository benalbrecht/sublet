package state

import (
	"fmt"
	"testing"
)

func TestReleaseSnapshotsAndRetention(t *testing.T) {
	store, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	if err := store.WithEnsuredApp("myapp", func(id int) int { return (id-1)*65536 + 1 }, func(tx *AppTx) error {
		if _, _, err := tx.PreviousRelease(); err == nil {
			t.Fatal("expected PreviousRelease error when no releases exist")
		}
		if _, err := tx.SaveRelease(ReleaseSnapshot{Image: "localhost/sublet-myapp:empty"}, nil, 3); err == nil {
			t.Fatal("expected SaveRelease error for empty manifest")
		}

		for i := 1; i <= 5; i++ {
			raw := []byte(fmt.Sprintf("app = \"myapp\"\ndomains = [\"myapp.example.com\"]\n[env]\nV = \"%d\"\n[web]\nport = 3000\n", i))
			snap, err := tx.SaveRelease(ReleaseSnapshot{
				Image:      fmt.Sprintf("localhost/sublet-myapp:v%d", i),
				LocalImage: true,
				GitSHA:     fmt.Sprintf("sha%d", i),
			}, raw, DefaultReleaseRetention)
			if err != nil {
				t.Fatalf("SaveRelease %d: %v", i, err)
			}
			if snap.ID != fmt.Sprintf("%06d", i) {
				t.Fatalf("snap.ID = %q, want %06d", snap.ID, i)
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
