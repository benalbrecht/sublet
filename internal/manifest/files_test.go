package manifest

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestParseFilesAndTargetValidation(t *testing.T) {
	t.Parallel()

	t.Run("normalizes leading dot-slash and cleans target", func(t *testing.T) {
		raw := `
app = "cfgapp"
[build]
image = "docker.io/library/caddy:2"
[[routes]]
port = 8080
domains = ["cfg.example.com"]
[web]
files = ["./Caddyfile:/etc/caddy//Caddyfile"]
[workers.w1]
command = ["run"]
files = ["conf/worker.ini:/etc/app/worker.ini"]
[cron.c1]
schedule = "0 * * * *"
command = ["tick"]
files = ["conf/worker.ini:/etc/app/cron.ini"]
[addons.pgb]
image = "docker.io/edoburu/pgbouncer:latest"
files = ["./pgbouncer.ini:/etc/pgbouncer/pgbouncer.ini"]
`
		m, err := Parse([]byte(raw))
		if err != nil {
			t.Fatalf("Parse failed: %v", err)
		}
		if len(m.Web.ParsedFiles) != 1 || m.Web.ParsedFiles[0] != (FileMount{Source: "Caddyfile", Target: "/etc/caddy/Caddyfile"}) {
			t.Fatalf("unexpected web.ParsedFiles: %+v", m.Web.ParsedFiles)
		}
		if len(m.Addons["pgb"].ParsedFiles) != 1 || m.Addons["pgb"].ParsedFiles[0] != (FileMount{Source: "pgbouncer.ini", Target: "/etc/pgbouncer/pgbouncer.ini"}) {
			t.Fatalf("unexpected addon ParsedFiles: %+v", m.Addons["pgb"].ParsedFiles)
		}
		gotUnique := m.AllUniqueFileSources()
		wantUnique := []string{"Caddyfile", "conf/worker.ini", "pgbouncer.ini"}
		if strings.Join(gotUnique, ",") != strings.Join(wantUnique, ",") {
			t.Fatalf("AllUniqueFileSources = %v, want %v", gotUnique, wantUnique)
		}
	})

	t.Run("rejects invalid targets and gives actionable :ro/:rw hints", func(t *testing.T) {
		cases := []struct {
			name    string
			spec    string
			wantSub string
		}{
			{"trailing :ro hint", "a.conf:/etc/a.conf:ro", "files are always read-only; omit :ro"},
			{"trailing :rw hint", "a.conf:/etc/a.conf:rw", "files are always read-only; omit :rw"},
			{"comma in target", "a.conf:/etc/a,b.conf", "must not contain"},
			{"colon in target", "a.conf:/etc/a:b.conf", "must not contain"},
			{"space in target", "a.conf:/etc/a b.conf", "whitespace"},
			{"equals in target", "a.conf:/etc/a=b.conf", "must not contain"},
			{"quote in target", `a.conf:/etc/"a".conf`, "must not contain"},
			{"single quote in target", "a.conf:/etc/'a'.conf", "must not contain"},
			{"trailing slash", "a.conf:/etc/conf/", "trailing '/'"},
			{"root target", "a.conf:/", "trailing '/'"},
			{"relative target", "a.conf:etc/a.conf", "absolute"},
			{"dotdot source", "../a.conf:/etc/a.conf", "source"},
			{"abs source", "/etc/a.conf:/etc/a.conf", "source"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				_, err := ParseFile(tc.spec)
				if err == nil {
					t.Fatalf("expected error for %q, got nil", tc.spec)
				}
				if !strings.Contains(err.Error(), tc.wantSub) {
					t.Fatalf("error %q does not contain %q", err.Error(), tc.wantSub)
				}
			})
		}
	})

	t.Run("rejects exact and path-prefix collisions across file/file, volume/file, file/volume", func(t *testing.T) {
		cases := []struct {
			name    string
			volumes string
			files   string
		}{
			{"duplicate file target", "", `["a.conf:/etc/app/a.conf", "b.conf:/etc/app/a.conf"]`},
			{"file under file", "", `["a.conf:/etc/app", "b.conf:/etc/app/sub.conf"]`},
			{"parent file over child file", "", `["b.conf:/etc/app/sub.conf", "a.conf:/etc/app"]`},
			{"file exact match with volume", `["data:/etc/app"]`, `["a.conf:/etc/app"]`},
			{"file under volume", `["pgdata:/var/lib/postgresql/data"]`, `["pg_hba.conf:/var/lib/postgresql/data/pg_hba.conf"]`},
			{"volume under file", `["sub:/etc/app/sub"]`, `["a.conf:/etc/app"]`},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				volLine := ""
				if tc.volumes != "" {
					volLine = "volumes = " + tc.volumes + "\n"
				}
				raw := fmt.Sprintf(`
app = "colapp"
[[routes]]
port = 8080
domains = ["col.example.com"]
[web]
%sfiles = %s
`, volLine, tc.files)
				if _, err := Parse([]byte(raw)); err == nil {
					t.Fatalf("expected collision error for %s, got nil", tc.name)
				}
			})
		}
	})

	t.Run("allows non-overlapping sibling paths", func(t *testing.T) {
		raw := `
app = "sibapp"
[[routes]]
port = 8080
domains = ["sib.example.com"]
[web]
volumes = ["data:/etc/app"]
files = ["a.conf:/etc/app2/a.conf", "b.conf:/etc/app-extra"]
`
		if _, err := Parse([]byte(raw)); err != nil {
			t.Fatalf("expected sibling paths to succeed, got: %v", err)
		}
	})

	t.Run("volume host bind mount hint mentions files", func(t *testing.T) {
		_, err := ParseVolume("./Caddyfile:/etc/caddy/Caddyfile")
		if err == nil {
			t.Fatal("expected error for host bind mount")
		}
		if !strings.Contains(err.Error(), "files") {
			t.Fatalf("expected error to mention files, got: %v", err)
		}
	})
}

func TestLoadFilesSecurityAndLimits(t *testing.T) {
	t.Parallel()

	t.Run("rejects direct and intermediate in-root symlinks", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(dir, "real"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "real", "a.conf"), []byte("ok\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("real", filepath.Join(dir, "linkdir")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("real/a.conf", filepath.Join(dir, "linkfile.conf")); err != nil {
			t.Fatal(err)
		}
		root, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()

		mDirect, err := Parse([]byte("app = \"a\"\n[[routes]]\nport = 8080\ndomains = [\"a.example.com\"]\n[web]\nfiles = [\"linkfile.conf:/etc/a.conf\"]\n"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := LoadFiles(root, mDirect); err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("expected direct symlink rejection, got: %v", err)
		}

		mInter, err := Parse([]byte("app = \"a\"\n[[routes]]\nport = 8080\ndomains = [\"a.example.com\"]\n[web]\nfiles = [\"linkdir/a.conf:/etc/a.conf\"]\n"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := LoadFiles(root, mInter); err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("expected intermediate symlink rejection, got: %v", err)
		}
	})

	t.Run("rejects non-regular files (directory and FIFO)", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.Mkdir(filepath.Join(dir, "adir"), 0o755); err != nil {
			t.Fatal(err)
		}
		fifoPath := filepath.Join(dir, "afifo")
		if err := syscall.Mkfifo(fifoPath, 0o644); err != nil {
			t.Skipf("mkfifo not supported: %v", err)
		}
		root, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()

		mDir, err := Parse([]byte("app = \"a\"\n[[routes]]\nport = 8080\ndomains = [\"a.example.com\"]\n[web]\nfiles = [\"adir:/etc/adir\"]\n"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := LoadFiles(root, mDir); err == nil || !strings.Contains(err.Error(), "regular file") {
			t.Fatalf("expected directory rejection, got: %v", err)
		}

		// Note: opening a FIFO for read blocks on POSIX unless O_NONBLOCK; Lstat before Open catches it if we check regular?
		// Wait: verify that our LoadFiles rejects FIFO without hanging!
		mFifo, err := Parse([]byte("app = \"a\"\n[[routes]]\nport = 8080\ndomains = [\"a.example.com\"]\n[web]\nfiles = [\"afifo:/etc/afifo\"]\n"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := LoadFiles(root, mFifo); err == nil || !strings.Contains(err.Error(), "regular file") {
			t.Fatalf("expected FIFO rejection, got: %v", err)
		}
	})

	t.Run("preserves 0-byte and trailing-newline files byte-exact", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "empty.conf"), []byte{}, 0o644); err != nil {
			t.Fatal(err)
		}
		wantNL := []byte("line1\nline2\n\n")
		if err := os.WriteFile(filepath.Join(dir, "nl.conf"), wantNL, 0o644); err != nil {
			t.Fatal(err)
		}
		root, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()

		m, err := Parse([]byte("app = \"a\"\n[[routes]]\nport = 8080\ndomains = [\"a.example.com\"]\n[web]\nfiles = [\"empty.conf:/etc/empty.conf\", \"nl.conf:/etc/nl.conf\"]\n"))
		if err != nil {
			t.Fatal(err)
		}
		got, err := LoadFiles(root, m)
		if err != nil {
			t.Fatalf("LoadFiles failed: %v", err)
		}
		if len(got["empty.conf"]) != 0 {
			t.Fatalf("expected 0-byte file, got %d bytes", len(got["empty.conf"]))
		}
		if !bytes.Equal(got["nl.conf"], wantNL) {
			t.Fatalf("nl.conf = %q, want %q", got["nl.conf"], wantNL)
		}
	})

	t.Run("enforces 16 distinct file cap, shared deduplication, 64 KiB file cap, and 256 KiB total cap", func(t *testing.T) {
		// 17 distinct files rejected at Parse time
		var many []string
		for i := range MaxFilesPerRelease + 1 {
			many = append(many, fmt.Sprintf(`"f%d.conf:/etc/f%d.conf"`, i, i))
		}
		raw17 := fmt.Sprintf("app = \"a\"\n[[routes]]\nport = 8080\ndomains = [\"a.example.com\"]\n[web]\nfiles = [%s]\n", strings.Join(many, ", "))
		if _, err := Parse([]byte(raw17)); err == nil || !strings.Contains(err.Error(), "at most 16") {
			t.Fatalf("expected 16-file cap error, got: %v", err)
		}

		// Shared file across web + addon counts once toward both count (16) and total byte cap (256 KiB)
		dir := t.TempDir()
		chunk := bytes.Repeat([]byte("a"), MaxFileSizeBytes) // exact 64 KiB
		for i := range 4 {
			if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("f%d.conf", i)), chunk, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		root, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()

		// 4 distinct 64 KiB files = 256 KiB, shared across web and addon -> should succeed!
		mShared, err := Parse([]byte(`
app = "a"
[[routes]]
port = 8080
domains = ["a.example.com"]
[web]
files = ["f0.conf:/etc/f0", "f1.conf:/etc/f1", "f2.conf:/etc/f2", "f3.conf:/etc/f3"]
[addons.db]
image = "docker.io/library/alpine:3.21"
files = ["f0.conf:/etc/f0", "f1.conf:/etc/f1"]
`))
		if err != nil {
			t.Fatalf("Parse shared failed: %v", err)
		}
		if _, err := LoadFiles(root, mShared); err != nil {
			t.Fatalf("LoadFiles shared (exact 256 KiB) failed: %v", err)
		}

		// Adding 1 more byte in a 5th file exceeds 256 KiB total
		if err := os.WriteFile(filepath.Join(dir, "f4.conf"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		mOverTotal, err := Parse([]byte(`
app = "a"
[[routes]]
port = 8080
domains = ["a.example.com"]
[web]
files = ["f0.conf:/etc/f0", "f1.conf:/etc/f1", "f2.conf:/etc/f2", "f3.conf:/etc/f3", "f4.conf:/etc/f4"]
`))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := LoadFiles(root, mOverTotal); err == nil || !strings.Contains(err.Error(), "256 KiB") {
			t.Fatalf("expected 256 KiB total cap error, got: %v", err)
		}

		// Single file 64 KiB + 1 byte exceeds per-file cap
		if err := os.WriteFile(filepath.Join(dir, "big.conf"), bytes.Repeat([]byte("b"), MaxFileSizeBytes+1), 0o644); err != nil {
			t.Fatal(err)
		}
		mBig, err := Parse([]byte(`
app = "a"
[[routes]]
port = 8080
domains = ["a.example.com"]
[web]
files = ["big.conf:/etc/big"]
`))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := LoadFiles(root, mBig); err == nil || !strings.Contains(err.Error(), "64 KiB") {
			t.Fatalf("expected 64 KiB per-file cap error, got: %v", err)
		}
	})
}
