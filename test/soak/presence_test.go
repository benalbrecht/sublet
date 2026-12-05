package soak_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestClassifyRemoteRead(t *testing.T) {
	t.Parallel()
	const target = "/var/lib/sublet/apps/demo/meta.toml"

	t.Run("present", func(t *testing.T) {
		raw, pres, err := classifyRemoteRead(target, runResult{Stdout: "app = \"demo\"\n", ExitCode: 0})
		if err != nil || pres != PresencePresent || raw != "app = \"demo\"\n" {
			t.Fatalf("got (%q, %s, %v), want present", raw, pres, err)
		}
	})

	t.Run("absent_exit_42", func(t *testing.T) {
		raw, pres, err := classifyRemoteRead(target, runResult{
			ExitCode: remoteReadAbsentExitCode,
			Err:      errors.New("exit status 42"),
		})
		if err != nil || pres != PresenceAbsent || raw != "" {
			t.Fatalf("got (%q, %s, %v), want absent", raw, pres, err)
		}
	})

	t.Run("unknown_cases", func(t *testing.T) {
		cases := []struct {
			name string
			res  runResult
		}{
			{
				name: "permission_denied",
				res: runResult{
					Stderr:   "cat: " + target + ": Permission denied\n",
					ExitCode: 1,
					Err:      errors.New("exit status 1"),
				},
			},
			{
				name: "sudo_error",
				res: runResult{
					Stderr:   "sudo: a password is required\n",
					ExitCode: 1,
					Err:      errors.New("exit status 1"),
				},
			},
			{
				name: "timed_out_even_if_exit_42",
				res: runResult{
					ExitCode: remoteReadAbsentExitCode,
					TimedOut: true,
					Canceled: true,
					Err:      context.DeadlineExceeded,
				},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				_, pres, err := classifyRemoteRead(target, tc.res)
				if pres != PresenceUnknown || err == nil {
					t.Fatalf("%s: got (%s, %v), want (unknown, non-nil err)", tc.name, pres, err)
				}
			})
		}
	})

	t.Run("posix_script_real_fs", func(t *testing.T) {
		tmp := t.TempDir()
		runRead := func(p string) (string, Presence, error) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			res := runCmdWithProcessGroup(ctx, exec.CommandContext(ctx, "sh", "-c", remoteReadFileScript, "_", p), nil, time.Second)
			return classifyRemoteRead(p, res)
		}

		// Present file.
		presentFile := filepath.Join(tmp, "meta.toml")
		if err := os.WriteFile(presentFile, []byte("hello\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if raw, pres, err := runRead(presentFile); err != nil || pres != PresencePresent || raw != "hello\n" {
			t.Fatalf("present file: got (%q, %s, %v)", raw, pres, err)
		}

		// Absent file in existing directory.
		if _, pres, err := runRead(filepath.Join(tmp, "missing.toml")); err != nil || pres != PresenceAbsent {
			t.Fatalf("absent file: got (%s, %v), want absent", pres, err)
		}

		// Absent file inside absent (purged) subdirectory.
		if _, pres, err := runRead(filepath.Join(tmp, "purged-app", "meta.toml")); err != nil || pres != PresenceAbsent {
			t.Fatalf("absent subdir file: got (%s, %v), want absent", pres, err)
		}

		// Broken symlink must stay PresenceUnknown (not PresenceAbsent).
		brokenLink := filepath.Join(tmp, "broken-link")
		if err := os.Symlink(filepath.Join(tmp, "no-such-target"), brokenLink); err != nil {
			t.Fatal(err)
		}
		if _, pres, err := runRead(brokenLink); pres != PresenceUnknown || err == nil {
			t.Fatalf("broken symlink: got (%s, %v), want unknown", pres, err)
		}

		// Permission-denied file and unsearchable parent dir (only meaningful when non-root).
		if os.Geteuid() != 0 {
			unreadableFile := filepath.Join(tmp, "secret.toml")
			if err := os.WriteFile(unreadableFile, []byte("x"), 0o000); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(unreadableFile, 0o600) })
			if _, pres, err := runRead(unreadableFile); pres != PresenceUnknown || err == nil {
				t.Fatalf("unreadable file: got (%s, %v), want unknown", pres, err)
			}

			lockedDir := filepath.Join(tmp, "locked")
			if err := os.Mkdir(lockedDir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(lockedDir, 0o000); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(lockedDir, 0o700) })
			if _, pres, err := runRead(filepath.Join(lockedDir, "meta.toml")); pres != PresenceUnknown || err == nil {
				t.Fatalf("unsearchable parent dir: got (%s, %v), want unknown", pres, err)
			}
		}
	})
}

func TestDecodeMetaAndAllocStateTOML(t *testing.T) {
	t.Parallel()

	meta, pres, err := decodeMetaTOML("demo", "app = \"demo\"\nid = 1\nuid_offset = 1\nport_a = 18002\nport_b = 18003\nactive_slot = \"blue\"\nstatus = \"running\"\n")
	if err != nil || pres != PresencePresent || meta.App != "demo" || meta.ActiveSecrets == nil {
		t.Fatalf("decodeMetaTOML valid: got (%+v, %s, %v)", meta, pres, err)
	}
	for name, bad := range map[string]string{
		"syntax_err":      "not = [valid",
		"empty_truncated": "",
		"bad_slot":        "app = \"demo\"\nuid_offset = 1\nactive_slot = \"red\"\nstatus = \"running\"\n",
		"zero_uid_offset": "app = \"demo\"\nuid_offset = 0\nactive_slot = \"blue\"\nstatus = \"running\"\n",
		"bad_status":      "app = \"demo\"\nuid_offset = 1\nactive_slot = \"blue\"\nstatus = \"bogus\"\n",
	} {
		if _, pres, err := decodeMetaTOML("demo", bad); pres != PresenceCorrupt || err == nil {
			t.Fatalf("decodeMetaTOML(%s): got (%s, %v), want corrupt", name, pres, err)
		}
	}

	// Empty maps in a valid .alloc.state TOML must be PresencePresent, never PresenceUnknown.
	snap, pres, err := decodeAllocStateTOML("next_id = 1\nnext_port = 18002\nuid_gen = 1\nsubuid_start = 100000\nsubgid_start = 100000\n")
	if err != nil || pres != PresencePresent {
		t.Fatalf("decodeAllocStateTOML empty maps: got (%s, %v), want present", pres, err)
	}
	if snap.Committed == nil || snap.Pending == nil || len(snap.Committed) != 0 || len(snap.Pending) != 0 {
		t.Fatalf("expected non-nil empty maps, got %+v", snap)
	}

	snap2, pres, err := decodeAllocStateTOML(`
next_id = 2
next_port = 18004
subuid_start = 100000
subgid_start = 100000
[domains]
"a.example.com" = "app-a"
[pending_claims.c1]
app = "app-b"
domains = ["b.example.com"]
pid = 1234
`)
	if err != nil || pres != PresencePresent {
		t.Fatalf("decodeAllocStateTOML populated: got (%s, %v)", pres, err)
	}
	lin := snap2.toLincheckSnapshot()
	if lin.Committed["a.example.com"] != "app-a" || lin.Pending["c1"].App != "app-b" {
		t.Fatalf("unexpected lincheck snapshot: %+v", lin)
	}
	for name, bad := range map[string]string{
		"syntax_err":      "[domains\nbroken",
		"empty_truncated": "",
		"missing_subid":   "next_id = 1\nnext_port = 18002\n",
		"odd_port":        "next_id = 1\nnext_port = 18003\nsubuid_start = 100000\nsubgid_start = 100000\n",
	} {
		if _, pres, err := decodeAllocStateTOML(bad); pres != PresenceCorrupt || err == nil {
			t.Fatalf("decodeAllocStateTOML(%s): got (%s, %v), want corrupt", name, pres, err)
		}
	}
}

func TestRunCmdWithProcessGroupCancelKillsSubtree(t *testing.T) {
	t.Parallel()

	t.Run("clean_exit_codes", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		res := runCmdWithProcessGroup(ctx, exec.CommandContext(ctx, "sh", "-c", "echo ok"), nil, time.Second)
		if res.Err != nil || res.ExitCode != 0 || res.TimedOut || !res.WriterQuiescenceKnown || strings.TrimSpace(res.Stdout) != "ok" {
			t.Fatalf("clean exit 0: %+v", res)
		}

		res7 := runCmdWithProcessGroup(ctx, exec.CommandContext(ctx, "sh", "-c", "exit 7"), nil, time.Second)
		if res7.Err == nil || res7.ExitCode != 7 || res7.TimedOut || !res7.WriterQuiescenceKnown {
			t.Fatalf("clean exit 7: %+v", res7)
		}
	})

	t.Run("precanceled_context_is_quiescent", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		res := runCmdWithProcessGroup(ctx, exec.CommandContext(ctx, "sh", "-c", "sleep 30"), nil, time.Second)
		if !res.Canceled || !res.WriterQuiescenceKnown {
			t.Fatalf("precanceled context: expected Canceled+WriterQuiescenceKnown, got %+v", res)
		}
	})

	t.Run("timeout_kills_process_group_including_grandchild_before_return", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
		defer cancel()
		// Spawn a background sleep child, print its PID, and wait; without -pgid kill,
		// the grandchild sleep would survive and hold stdout open past WaitDelay.
		cmd := exec.CommandContext(ctx, "sh", "-c", "sleep 30 & echo $!; wait")
		start := time.Now()
		res := runCmdWithProcessGroup(ctx, cmd, nil, 2*time.Second)
		elapsed := time.Since(start)
		if !res.TimedOut || !res.Canceled || !res.WriterQuiescenceKnown {
			t.Fatalf("expected TimedOut+Canceled+WriterQuiescenceKnown, got %+v", res)
		}
		if elapsed > 1500*time.Millisecond {
			t.Fatalf("pgid cancel took too long (%s); grandchild may have held pipe open", elapsed)
		}
		pidStr := strings.TrimSpace(res.Stdout)
		pid, err := strconv.Atoi(pidStr)
		if err != nil || pid <= 0 {
			t.Fatalf("expected grandchild pid on stdout, got %q", res.Stdout)
		}
		// Grandchild must ALREADY be dead immediately when WriterQuiescenceKnown is true.
		if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
			t.Fatalf("grandchild pid %d still alive immediately after confirmed cancel: err=%v", pid, err)
		}
	})

	t.Run("unconfirmed_kill_marks_quiescence_unknown", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		cmd := exec.CommandContext(ctx, "sh", "-c", "sleep 30")
		res := runCmdWithProcessGroup(ctx, cmd, func(pid int) (bool, error) {
			_, _ = killProcessGroupAndWait(pid)
			return false, errors.New("simulated unconfirmed kill")
		}, time.Second)
		if !res.TimedOut || res.WriterQuiescenceKnown {
			t.Fatalf("unconfirmed kill: expected TimedOut=true WriterQuiescenceKnown=false, got %+v", res)
		}
	})
}
