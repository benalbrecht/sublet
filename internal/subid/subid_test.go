package subid_test

import (
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/benalbrecht/sublet/internal/subid"
)

func TestHostIDMapping(t *testing.T) {
	// Rootless Podman maps intermediate UID 1 to subuidStart + 0.
	got, ok := subid.HostID(1000000, 1, 0)
	if !ok || got != 1000000 {
		t.Fatalf("HostID(1000000, 1, 0) = (%d, %v), want (1000000, true)", got, ok)
	}
	got, ok = subid.HostID(1000000, 1, 1000)
	if !ok || got != 1001000 {
		t.Fatalf("HostID(1000000, 1, 1000) = (%d, %v), want (1001000, true)", got, ok)
	}
	// App 2 has offset 65537 -> container UID 0 maps to 1065536.
	got, ok = subid.HostID(1000000, 65537, 1000)
	if !ok || got != 1066536 {
		t.Fatalf("HostID(1000000, 65537, 1000) = (%d, %v), want (1066536, true)", got, ok)
	}
	if _, ok := subid.HostID(1000000, 0, 0); ok {
		t.Fatal("expected uidOffset=0 to fail")
	}
	if _, ok := subid.HostID(1000000, 1, -1); ok {
		t.Fatal("expected negative containerID to fail")
	}
	if _, ok := subid.HostID(math.MaxInt32, math.MaxInt32, math.MaxInt32); ok {
		t.Fatal("expected uint32 overflow to fail")
	}
}

func TestLookupUserStartsFrom(t *testing.T) {
	dir := t.TempDir()
	uidFile := filepath.Join(dir, "subuid")
	gidFile := filepath.Join(dir, "subgid")
	if err := os.WriteFile(uidFile, []byte("sublet-builder:200000:65536\nsublet-runtime:1000000:65536000\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(gidFile, []byte("sublet-builder:200000:65536\nsublet-runtime:2000000:65536000\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	u, g, ok := subid.LookupUserStartsFrom(uidFile, gidFile, "sublet-runtime")
	if !ok || u != 1000000 || g != 2000000 {
		t.Fatalf("LookupUserStartsFrom = (%d, %d, %v), want (1000000, 2000000, true)", u, g, ok)
	}
	if _, _, ok := subid.LookupUserStartsFrom(uidFile, gidFile, "missing"); ok {
		t.Fatal("expected missing user to return ok=false")
	}
}
