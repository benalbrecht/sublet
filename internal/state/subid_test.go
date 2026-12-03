package state

import (
	"bytes"
	"errors"
	"os"
	"strings"
	"testing"
)

func openTestStore(dir string) (*Store, error) {
	s, err := Open(dir)
	if err == nil {
		s.SubIDProvider = func() (int, int, bool) { return 1000000, 1000000, true }
	}
	return s, err
}

func TestSubIDBaselineFirstWriterAndDrift(t *testing.T) {
	for _, first := range []string{"claim", "ensure", "sync"} {
		t.Run(first, func(t *testing.T) {
			s, err := openTestStore(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = s.Close() })
			s.PortAvailable = func(int) bool { return true }
			u, g := 123456, 234567
			s.SubIDProvider = func() (int, int, bool) { return u, g, true }
			if _, _, err := s.AllocSubIDStarts(); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("fresh baseline: %v", err)
			}
			offset := func(id int) int { return (id-1)*65536 + 1 }
			ensure := func(app string) error {
				return s.WithEnsuredApp(app, offset, func(*AppTx) error { return nil })
			}
			switch first {
			case "claim":
				_, err = s.ClaimDomains("demo", []string{"demo.example.com"})
			case "ensure":
				err = ensure("demo")
			case "sync":
				err = s.SyncEgressUIDMap()
			}
			if err != nil {
				t.Fatal(err)
			}
			if ru, rg, err := s.AllocSubIDStarts(); err != nil || ru != u || rg != g {
				t.Fatalf("baseline = %d:%d, %v", ru, rg, err)
			}
			if err := ensure("demo"); err != nil {
				t.Fatal(err)
			}
			for _, starts := range [][2]int{{u + 1, g}, {u, g + 1}} {
				u, g = starts[0], starts[1]
				for _, app := range []string{"demo", "new"} {
					err := s.WithEnsuredApp(app, offset, func(*AppTx) error {
						t.Fatal("callback ran after drift")
						return nil
					})
					if err == nil || !strings.Contains(err.Error(), "drifted") {
						t.Fatalf("ensure %s: %v", app, err)
					}
				}
			}
		})
	}
}

func TestSubIDBaselineIsNeverReconstructed(t *testing.T) {
	for _, raw := range []string{"", "next_id = 1", "subuid_start = 123", "subgid_start = 456"} {
		t.Run("existing-app/"+raw, func(t *testing.T) {
			s, err := openTestStore(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = s.Close() })
			if err := s.root.MkdirAll("apps/existing/volumes", 0o700); err != nil {
				t.Fatal(err)
			}
			if raw != "" {
				if err := s.root.WriteFile(allocStateFile, []byte(raw), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := s.ClaimDomains("new", nil); err == nil {
				t.Fatal("accepted missing/incomplete allocator baseline")
			}
			got, err := s.root.ReadFile(allocStateFile)
			if raw == "" && !errors.Is(err, os.ErrNotExist) || raw != "" && (err != nil || !bytes.Equal(got, []byte(raw))) {
				t.Fatalf("allocator file changed: %q, %v", got, err)
			}
		})
	}
}

func TestSubIDUnavailableOnFirstWrite(t *testing.T) {
	s, err := openTestStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	s.SubIDProvider = func() (int, int, bool) { return 0, 0, false }
	if _, err := s.ClaimDomains("demo", nil); err == nil {
		t.Fatal("unexpected success without live sub-ID starts")
	}
	if _, err := s.root.Stat(allocStateFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("first write left a baseline: %v", err)
	}
}
