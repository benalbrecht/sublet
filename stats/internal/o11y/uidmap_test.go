package o11y

import (
	"os"
	"path/filepath"
	"testing"
)

func TestUIDResolverSubUIDOffsetOverlapAndBounds(t *testing.T) {
	dir := t.TempDir()
	subuidPath := filepath.Join(dir, "subuid")
	if err := os.WriteFile(subuidPath, []byte("sublet-builder:165536:65536\nsublet-runtime:231072:65536000\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	uidMapPath := filepath.Join(dir, "uidmap.json")
	if err := os.WriteFile(uidMapPath, []byte(`{"version":1,"generation":1,"apps":{"app-a":1,"app-b":65537}}`), 0o644); err != nil {
		t.Fatal(err)
	}

	res := NewUIDResolver(uidMapPath, subuidPath, DefaultRuntimeUser)

	// 1. Host UID = subuidStart + (off - 1); unshifted raw offset must NOT match.
	if app, ok := res.LookupApp(231072); !ok || app != "app-a" {
		t.Fatalf("LookupApp(231072) = (%q, %v), want (app-a, true)", app, ok)
	}
	if app, ok := res.LookupApp(231072 + 65535); !ok || app != "app-a" {
		t.Fatalf("LookupApp(231072+65535) = (%q, %v), want (app-a, true)", app, ok)
	}
	if app, ok := res.LookupApp(231072 + 65536); !ok || app != "app-b" {
		t.Fatalf("LookupApp(231072+65536) = (%q, %v), want (app-b, true)", app, ok)
	}
	if app, ok := res.LookupApp(1); ok {
		t.Fatalf("LookupApp(1) (unshifted offset) = (%q, true), want false", app)
	}
	if app, ok := res.LookupApp(231072 + 2*65536); ok {
		t.Fatalf("LookupApp(unallocated slice) = (%q, true), want false", app)
	}

	// 2. Atomic rename (new inode) with same mtime/size must still reload and reflect UID reuse.
	fiBefore, err := os.Stat(uidMapPath)
	if err != nil {
		t.Fatal(err)
	}
	tmpPath := filepath.Join(dir, "uidmap.json.tmp")
	if err := os.WriteFile(tmpPath, []byte(`{"version":1,"generation":2,"apps":{"app-z":1,"app-b":65537}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(tmpPath, fiBefore.ModTime(), fiBefore.ModTime())
	if err := os.Rename(tmpPath, uidMapPath); err != nil {
		t.Fatal(err)
	}
	if app, ok := res.LookupApp(231072); !ok || app != "app-z" {
		t.Fatalf("LookupApp(231072) after atomic rename = (%q, %v), want (app-z, true)", app, ok)
	}

	// 3. Overlapping slices fail closed.
	if err := os.WriteFile(uidMapPath, []byte(`{"version":1,"generation":3,"apps":{"app-1":1,"app-2":100}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if app, ok := res.LookupApp(231072); ok {
		t.Fatalf("expected overlapping uidmap to fail closed, got %q", app)
	}

	// 4. Out-of-bounds offset exceeding subuidCount fails closed.
	if err := os.WriteFile(uidMapPath, []byte(`{"version":1,"generation":4,"apps":{"app-oob":65536001}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if app, ok := res.LookupApp(231072 + 65536000); ok {
		t.Fatalf("expected out-of-bounds uidmap to fail closed, got %q", app)
	}

	// 5. Missing /etc/subuid fails closed.
	badRes := NewUIDResolver(uidMapPath, filepath.Join(dir, "missing-subuid"), DefaultRuntimeUser)
	if app, ok := badRes.LookupApp(231072); ok {
		t.Fatalf("expected missing subuid file to fail closed, got %q", app)
	}
}
