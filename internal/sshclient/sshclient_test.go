package sshclient

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/benalbrecht/sublet/internal/backend"
)

type recordingRunner struct {
	cmds []backend.Cmd
}

func (r *recordingRunner) Run(_ context.Context, cmd backend.Cmd) (backend.Result, error) {
	r.cmds = append(r.cmds, cmd)
	return backend.Result{Stdout: "ok\n"}, nil
}

func TestTargetAndShellQuote(t *testing.T) {
	got, err := Target("sublet-builder", "192.168.0.102")
	if err != nil || got != "sublet-builder@192.168.0.102" {
		t.Fatalf("Target = (%q, %v)", got, err)
	}
	got, err = Target("sublet-runtime", "debian@192.168.0.102")
	if err != nil || got != "sublet-runtime@192.168.0.102" {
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

	if _, err := c.SyncSource(t.Context(), "sublet-builder@192.168.0.102", localDir, "src/myapp;rm -rf /"); err == nil {
		t.Fatal("expected SyncSource to reject shell metacharacters in remoteDir")
	}

	if _, err := c.SyncSource(t.Context(), "sublet-builder@192.168.0.102", localDir, "src/myapp"); err != nil {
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
		"sublet-builder@192.168.0.102:src/myapp/",
	} {
		if !strings.Contains(joined, needle) {
			t.Errorf("rsync args missing %q:\n%s", needle, joined)
		}
	}

	// .dockerignore containing '!' negation rules must NOT be passed to rsync --exclude-from
	// (otherwise "*\n!Dockerfile" excludes everything before podman build sees it).
	_ = os.WriteFile(filepath.Join(localDir, ".dockerignore"), []byte("*\n!Dockerfile\n!cmd/\n"), 0o644)
	rr.cmds = nil
	if _, err := c.SyncSource(t.Context(), "sublet-builder@192.168.0.102", localDir, "src/myapp"); err != nil {
		t.Fatalf("SyncSource with negation .dockerignore failed: %v", err)
	}
	if strings.Contains(strings.Join(rr.cmds[1].Args, " "), "--exclude-from") {
		t.Errorf("rsync must skip --exclude-from when .dockerignore has '!' negation rules: %v", rr.cmds[1].Args)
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
