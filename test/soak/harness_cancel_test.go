//go:build linux && podman && soak

package soak_test

import (
	"context"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestSoakHarnessSlice3a_SudoCancelAndPresence verifies Slice 3a harness guarantees
// against the host's real sudo/sublet-runtime configuration:
//  1. Canceling runAsResult terminates the spawned sublet-runtime child/grandchild
//     (even under sudo use_pty) and confirms death BEFORE returning WriterQuiescenceKnown=true.
//  2. readRemoteFile distinguishes PresenceAbsent (ENOENT) from PresenceUnknown (file EACCES
//     and unsearchable parent-dir EACCES) and readAllocState decodes valid .alloc.state as PresencePresent.
func TestSoakHarnessSlice3a_SudoCancelAndPresence(t *testing.T) {
	if _, err := exec.LookPath("pgrep"); err != nil {
		t.Fatalf("soak harness requires pgrep: %v", err)
	}
	env := &soakEnv{t: t}

	t.Run("sudo_cancel_kills_sublet_runtime_grandchild_before_return", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
		defer cancel()

		start := time.Now()
		res := env.runAsResult(ctx, "sublet-runtime", "", "bash", "-c", "sleep 30 & echo $!; wait")
		elapsed := time.Since(start)

		if !res.TimedOut || !res.Canceled || !res.WriterQuiescenceKnown {
			t.Fatalf("expected TimedOut+Canceled+WriterQuiescenceKnown, got %+v", res)
		}
		if elapsed > 3*time.Second {
			t.Fatalf("sudo cancel took too long (%s); grandchild may have held pipe open", elapsed)
		}

		pidStr := strings.TrimSpace(res.Stdout)
		pid, err := strconv.Atoi(pidStr)
		if err != nil || pid <= 0 {
			t.Fatalf("expected grandchild PID on stdout, got %q (stderr=%q)", res.Stdout, res.Stderr)
		}

		// WriterQuiescenceKnown=true must mean the grandchild is ALREADY dead (no retry loop).
		chk := env.runAsResult(t.Context(), "root", "", "kill", "-0", strconv.Itoa(pid))
		if chk.Err == nil {
			t.Fatalf("sublet-runtime grandchild pid %d still alive immediately after WriterQuiescenceKnown=true", pid)
		}
	})

	t.Run("read_remote_file_presence_distinctions", func(t *testing.T) {
		_, pres, err := env.readRemoteFile(t.Context(), "sublet-runtime", "/var/lib/sublet/apps/__definitely_absent_slice3a__/meta.toml")
		if pres != PresenceAbsent || err != nil {
			t.Fatalf("absent path: got (%s, %v), want (absent, nil)", pres, err)
		}

		_, pres, err = env.readRemoteFile(t.Context(), "sublet-runtime", "/etc/shadow")
		if pres != PresenceUnknown || err == nil {
			t.Fatalf("file EACCES path: got (%s, %v), want (unknown, err)", pres, err)
		}

		_, pres, err = env.readRemoteFile(t.Context(), "sublet-runtime", "/root/__definitely_absent_slice3a__")
		if pres != PresenceUnknown || err == nil {
			t.Fatalf("parent-dir EACCES path: got (%s, %v), want (unknown, err)", pres, err)
		}

		snap, allocPres, allocErr := env.readAllocState(t.Context())
		if allocPres != PresencePresent && allocPres != PresenceAbsent {
			t.Fatalf("readAllocState: got (%s, %v), want present or absent", allocPres, allocErr)
		}
		if allocPres == PresencePresent && (snap.Committed == nil || snap.Pending == nil) {
			t.Fatalf("readAllocState present returned nil maps: %+v", snap)
		}
	})
}
