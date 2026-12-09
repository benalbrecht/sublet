package sshclient

import (
	"context"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/benalbrecht/sublet/internal/backend"
)

type recordingRunner struct {
	cmds   []backend.Cmd
	stdins [][]byte
}

func (r *recordingRunner) Run(_ context.Context, cmd backend.Cmd) (backend.Result, error) {
	r.cmds = append(r.cmds, cmd)
	var data []byte
	if cmd.Stdin != nil {
		data, _ = io.ReadAll(cmd.Stdin)
	}
	r.stdins = append(r.stdins, data)
	return backend.Result{Stdout: "ok\n"}, nil
}

func TestTargetAndShellQuote(t *testing.T) {
	got, err := Target("sublet-builder", "192.0.2.10")
	if err != nil || got != "sublet-builder@192.0.2.10" {
		t.Fatalf("Target = (%q, %v)", got, err)
	}
	got, err = Target("sublet-runtime", "debian@192.0.2.10")
	if err != nil || got != "sublet-runtime@192.0.2.10" {
		t.Fatalf("Target override user = (%q, %v)", got, err)
	}
	for _, bad := range []string{"-oProxyCommand=evil", "host;rm -rf /", "", "a b", "a@b@c"} {
		if _, err := Target("sublet-builder", bad); err == nil {
			t.Errorf("expected error for unsafe host %q", bad)
		}
	}
	if err := ValidateTarget("a@b@c"); err == nil {
		t.Error("expected ValidateTarget to reject double @")
	}

	if q := ShellQuote("a'b c"); q != `'a'\''b c'` {
		t.Fatalf("ShellQuote = %q", q)
	}
	if q := ShellQuote(""); q != "''" {
		t.Fatalf("ShellQuote empty = %q", q)
	}
}

func TestSyncSourceAndRun(t *testing.T) {
	localDir := t.TempDir()
	_ = os.WriteFile(filepath.Join(localDir, ".gitignore"), []byte("node_modules/\n"), 0o644)
	_ = os.WriteFile(filepath.Join(localDir, ".dockerignore"), []byte(".env\n"), 0o644)

	rr := &recordingRunner{}
	c := &Client{Runner: rr, ControlDir: "/tmp/sublet-test", Port: 2222}

	if _, err := c.SyncSource(t.Context(), "sublet-builder@192.0.2.10", localDir, "src/myapp;rm -rf /"); err == nil {
		t.Fatal("expected SyncSource to reject shell metacharacters in remoteDir")
	}

	if _, err := c.SyncSource(t.Context(), "sublet-builder@192.0.2.10", localDir, "src/myapp"); err != nil {
		t.Fatalf("SyncSource failed: %v", err)
	}
	if len(rr.cmds) != 2 {
		t.Fatalf("expected 2 commands (mkdir + rsync), got %d", len(rr.cmds))
	}
	if rr.cmds[0].Name != "ssh" || !strings.Contains(strings.Join(rr.cmds[0].Args, " "), "ControlMaster=auto") {
		t.Fatalf("unexpected ssh mkdir cmd: %+v", rr.cmds[0])
	}
	if rr.cmds[1].Name != "rsync" {
		t.Fatalf("expected rsync command, got %+v", rr.cmds[1])
	}
	joined := strings.Join(rr.cmds[1].Args, " ")
	for _, needle := range []string{
		"-az",
		"--exclude .git/",
		"--filter=:- .gitignore",
		"--exclude-from " + filepath.Join(localDir, ".dockerignore"),
		"ControlPath=/tmp/sublet-test/sublet-ssh-%C",
		"sublet-builder@192.0.2.10:src/myapp/",
	} {
		if !strings.Contains(joined, needle) {
			t.Errorf("rsync args missing %q:\n%s", needle, joined)
		}
	}

	// .dockerignore containing '!' negation rules must be evaluated locally and passed
	// via `rsync --files-from=- --from0` (never --exclude-from), honoring last-match-wins
	// while still excluding .git/.
	_ = os.MkdirAll(filepath.Join(localDir, ".git"), 0o755)
	_ = os.WriteFile(filepath.Join(localDir, ".git", "config"), []byte("git"), 0o644)
	_ = os.MkdirAll(filepath.Join(localDir, "cmd", "app"), 0o755)
	_ = os.WriteFile(filepath.Join(localDir, "Dockerfile"), []byte("FROM scratch\n"), 0o644)
	_ = os.WriteFile(filepath.Join(localDir, "cmd", "app", "main.go"), []byte("package main\n"), 0o644)
	_ = os.WriteFile(filepath.Join(localDir, "cmd", "app", "secret.txt"), []byte("nope\n"), 0o644)
	_ = os.WriteFile(filepath.Join(localDir, "ignored.bin"), []byte("big\n"), 0o644)
	_ = os.WriteFile(filepath.Join(localDir, ".dockerignore"), []byte("*\n!Dockerfile\n!cmd/\ncmd/app/secret.txt\n"), 0o644)
	rr.cmds = nil
	rr.stdins = nil
	if _, err := c.SyncSource(t.Context(), "sublet-builder@192.0.2.10", localDir, "src/myapp"); err != nil {
		t.Fatalf("SyncSource with negation .dockerignore failed: %v", err)
	}
	rsyncArgs := strings.Join(rr.cmds[1].Args, " ")
	if strings.Contains(rsyncArgs, "--exclude-from") {
		t.Errorf("rsync must skip --exclude-from when .dockerignore has '!' negation rules: %v", rr.cmds[1].Args)
	}
	if !strings.Contains(rsyncArgs, "--files-from=- --from0") {
		t.Errorf("expected --files-from=- --from0 for negated .dockerignore, got: %s", rsyncArgs)
	}
	gotFiles := strings.Split(strings.TrimSuffix(string(rr.stdins[1]), "\x00"), "\x00")
	wantFiles := []string{"Dockerfile", "cmd/app/main.go"}
	if !slices.Equal(gotFiles, wantFiles) {
		t.Fatalf("rsync --files-from list = %v, want %v", gotFiles, wantFiles)
	}
}

func TestDockerignoreLastMatchWinsAndDoubleStar(t *testing.T) {
	m, err := parseDockerignore([]byte(`
# ignore all logs except keep.log, and ignore build/ except build/keep.txt
**/*.log
!keep.log
build/
!build/keep.txt
`))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		path     string
		excluded bool
	}{
		{"a.log", true},
		{"nested/b.log", true},
		{"keep.log", false},
		{"build/out.bin", true},
		{"build/keep.txt", false},
		{"src/main.go", false},
	} {
		if got := m.Matches(tc.path); got != tc.excluded {
			t.Errorf("Matches(%q) = %v, want %v", tc.path, got, tc.excluded)
		}
	}
}

func TestResolveControlDirVerifiesOwnershipModeAndRejectsSymlinks(t *testing.T) {
	t.Run("safe default dir", func(t *testing.T) {
		base := t.TempDir()
		got := resolveControlDir(base, "", nil)
		want := filepath.Join(base, "sublet-ssh-"+strings.TrimPrefix(filepath.Base(got), "sublet-ssh-"))
		if got != want || !isSafeControlDir(got) {
			t.Fatalf("resolveControlDir = %q, expected safe dir", got)
		}
	})

	t.Run("rejects symlink and falls back to private temp dir", func(t *testing.T) {
		base := t.TempDir()
		target := t.TempDir()
		planted := filepath.Join(base, filepath.Base(resolveControlDir(t.TempDir(), "", nil)))
		if err := os.Symlink(target, planted); err != nil {
			t.Fatal(err)
		}
		got := resolveControlDir(base, "", nil)
		if got == planted || got == target || got == os.TempDir() {
			t.Fatalf("resolveControlDir accepted symlink or raw TempDir: %q", got)
		}
		if !isSafeControlDir(got) {
			t.Fatalf("fallback control dir %q is not a safe 0700 dir", got)
		}
		if !strings.HasPrefix(filepath.Base(got), "sublet-ssh-") {
			t.Fatalf("unexpected fallback dir name: %q", got)
		}
	})

	t.Run("rejects world-readable dir and unsafe XDG", func(t *testing.T) {
		base := t.TempDir()
		badXDG := filepath.Join(base, "xdg")
		if err := os.Mkdir(badXDG, 0o755); err != nil {
			t.Fatal(err)
		}
		_ = os.Chmod(badXDG, 0o755)
		badShort := filepath.Join(base, filepath.Base(resolveControlDir(t.TempDir(), "", nil)))
		if err := os.Mkdir(badShort, 0o755); err != nil {
			t.Fatal(err)
		}
		_ = os.Chmod(badShort, 0o755)

		got := resolveControlDir(base, badXDG, nil)
		if got == badXDG || got == badShort || got == os.TempDir() {
			t.Fatalf("resolveControlDir accepted unsafe dir: %q", got)
		}
		if !isSafeControlDir(got) {
			t.Fatalf("fallback control dir %q is not safe 0700", got)
		}
	})
}

func TestPruneStaleControlSockets(t *testing.T) {
	// Use a short /tmp directory so Unix domain socket paths stay well under macOS's 104-byte sun_path limit.
	dir, err := os.MkdirTemp("/tmp", "sublet-cs-") //nolint:usetesting // t.TempDir() on macOS exceeds 104-byte Unix sun_path limit
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	// 1. Live listening socket (>5s old) must be preserved.
	livePath := filepath.Join(dir, "sublet-ssh-live")
	liveLn, err := net.Listen("unix", livePath)
	if err != nil {
		t.Skipf("unix listen unavailable in environment: %v", err)
	}
	t.Cleanup(func() { _ = liveLn.Close() })
	oldTime := time.Now().Add(-10 * time.Second)
	_ = os.Chtimes(livePath, oldTime, oldTime)

	// 2. Stale dead socket (>5s old) must be pruned.
	stalePath := filepath.Join(dir, "sublet-ssh-stale")
	staleLn, err := net.Listen("unix", stalePath)
	if err != nil {
		t.Fatal(err)
	}
	// Detach file descriptor without unlinking by using raw FileListener? On Unix, Close unlinks;
	// verify via symlink/non-socket + fresh socket, and create a real dead socket using net.UnixListener.SetUnlinkOnClose(false).
	if ul, ok := staleLn.(*net.UnixListener); ok {
		ul.SetUnlinkOnClose(false)
	}
	_ = staleLn.Close()
	_ = os.Chtimes(stalePath, oldTime, oldTime)

	// 3. Fresh dead socket (<5s old) must be preserved (avoids racing with an in-flight bind).
	freshPath := filepath.Join(dir, "sublet-ssh-fresh")
	freshLn, err := net.Listen("unix", freshPath)
	if err != nil {
		t.Fatal(err)
	}
	if ul, ok := freshLn.(*net.UnixListener); ok {
		ul.SetUnlinkOnClose(false)
	}
	_ = freshLn.Close()

	// 4. Non-socket file must be preserved.
	otherPath := filepath.Join(dir, "sublet-ssh-other")
	if err := os.WriteFile(otherPath, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(otherPath, oldTime, oldTime)

	pruneStaleControlSockets(t.Context(), dir)

	if _, err := os.Lstat(stalePath); !os.IsNotExist(err) {
		t.Fatalf("expected stale socket %q to be pruned, stat err=%v", stalePath, err)
	}
	for _, keep := range []string{livePath, freshPath, otherPath} {
		if _, err := os.Lstat(keep); err != nil {
			t.Fatalf("expected %q to be preserved, stat err=%v", keep, err)
		}
	}
}
