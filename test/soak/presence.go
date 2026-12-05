package soak_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/benalbrecht/sublet/internal/lincheck"
	"github.com/benalbrecht/sublet/internal/state"
)

// Presence distinguishes a readable file from confirmed absence, corrupt decoding,
// and an indeterminate read failure (permission error, sudo failure, timeout, I/O error).
// Zero value is PresenceUnknown (fail-closed).
type Presence uint8

const (
	PresenceUnknown Presence = iota
	PresencePresent
	PresenceAbsent
	PresenceCorrupt
)

func (p Presence) String() string {
	switch p {
	case PresencePresent:
		return "present"
	case PresenceAbsent:
		return "absent"
	case PresenceCorrupt:
		return "corrupt"
	default:
		return "unknown"
	}
}

// runResult captures structured subprocess exit, timeout, and writer-quiescence facts.
type runResult struct {
	Stdout                string
	Stderr                string
	ExitCode              int
	TimedOut              bool
	Canceled              bool
	WriterQuiescenceKnown bool
	Err                   error
}

// allocStateSnapshot holds a single-read snapshot of /var/lib/sublet/apps/.alloc.state.
type allocStateSnapshot struct {
	Committed map[string]string
	Pending   map[string]state.DomainClaim
}

func (s allocStateSnapshot) toLincheckSnapshot() lincheck.DomainSnapshot {
	pending := make(map[string]lincheck.PendingClaimSnapshot, len(s.Pending))
	for id, c := range s.Pending {
		pending[id] = lincheck.PendingClaimSnapshot{
			App:     c.App,
			Domains: slices.Clone(c.Domains),
		}
	}
	return lincheck.CloneDomainSnapshot(lincheck.DomainSnapshot{
		Committed: s.Committed,
		Pending:   pending,
	})
}

type allocStateDoc struct {
	NextID        int                          `toml:"next_id"`
	NextPort      int                          `toml:"next_port"`
	UIDGen        uint64                       `toml:"uid_gen"`
	SubUIDStart   int                          `toml:"subuid_start"`
	SubGIDStart   int                          `toml:"subgid_start"`
	Domains       map[string]string            `toml:"domains"`
	PendingClaims map[string]state.DomainClaim `toml:"pending_claims"`
}

func exitCodeFromErr(err error) int {
	if err == nil {
		return 0
	}
	exitErr, ok := errors.AsType[*exec.ExitError](err)
	if !ok {
		return -1
	}
	if code := exitErr.ExitCode(); code >= 0 {
		return code
	}
	if ws, ok := exitErr.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return 128 + int(ws.Signal())
	}
	return -1
}

const remoteReadAbsentExitCode = 42

// remoteReadFileScript reads $1 via cat and, on failure, exits 42 ONLY when the nearest
// existing searchable ancestor directory confirms genuine ENOENT (not EACCES or a broken symlink).
// Independent of GNU vs Rust uutils coreutils stderr formatting and locale.
const remoteReadFileScript = `
if cat -- "$1"; then exit 0; fi
cur="$1"
while [ "$cur" != "/" ] && [ "$cur" != "." ]; do
	parent=$(dirname -- "$cur")
	if [ -d "$parent" ] && [ -x "$parent" ]; then
		if [ ! -e "$cur" ] && [ ! -L "$cur" ]; then
			exit 42
		fi
		exit 1
	fi
	cur="$parent"
done
exit 1
`

// classifyRemoteRead maps the result of running remoteReadFileScript on path onto Presence.
// Only exit code 42 without timeout/cancellation is classified as PresenceAbsent; EACCES
// (on file or parent dir), broken symlinks, sudo errors, timeouts, and other failures stay PresenceUnknown.
func classifyRemoteRead(path string, res runResult) (string, Presence, error) {
	if res.Err == nil {
		return res.Stdout, PresencePresent, nil
	}
	if !res.TimedOut && !res.Canceled && res.ExitCode == remoteReadAbsentExitCode {
		return "", PresenceAbsent, nil
	}
	detail := strings.TrimSpace(res.Stderr)
	if detail != "" {
		return "", PresenceUnknown, fmt.Errorf("read %s (exit=%d timed_out=%t): %w (%s)", path, res.ExitCode, res.TimedOut, res.Err, detail)
	}
	return "", PresenceUnknown, fmt.Errorf("read %s (exit=%d timed_out=%t): %w", path, res.ExitCode, res.TimedOut, res.Err)
}

func decodeMetaTOML(app, raw string) (state.Meta, Presence, error) {
	var meta state.Meta
	if err := toml.Unmarshal([]byte(raw), &meta); err != nil {
		return state.Meta{}, PresenceCorrupt, fmt.Errorf("decode meta.toml for %s: %w", app, err)
	}
	if !meta.ActiveSlot.Valid() {
		return state.Meta{}, PresenceCorrupt, fmt.Errorf("corrupt meta.toml for %s: invalid active_slot %q", app, meta.ActiveSlot)
	}
	if meta.UIDOffset < 1 {
		return state.Meta{}, PresenceCorrupt, fmt.Errorf("corrupt meta.toml for %s: invalid uid_offset %d", app, meta.UIDOffset)
	}
	if !slices.Contains(state.AllStatuses(), meta.Status) {
		return state.Meta{}, PresenceCorrupt, fmt.Errorf("corrupt meta.toml for %s: invalid status %q", app, meta.Status)
	}
	if meta.ActiveSecrets == nil {
		meta.ActiveSecrets = map[string]string{}
	}
	if meta.SecretUpdated == nil {
		meta.SecretUpdated = map[string]string{}
	}
	if meta.VolumeOwners == nil {
		meta.VolumeOwners = map[string]string{}
	}
	return meta, PresencePresent, nil
}

// decodeAllocStateTOML decodes a single-read .alloc.state payload with the same structural
// invariants as state.Store.readAllocState. Valid TOML with empty domain/claim maps is
// always PresencePresent; 0-byte or truncated files return PresenceCorrupt.
func decodeAllocStateTOML(raw string) (allocStateSnapshot, Presence, error) {
	var doc allocStateDoc
	if err := toml.Unmarshal([]byte(raw), &doc); err != nil {
		return allocStateSnapshot{}, PresenceCorrupt, fmt.Errorf("decode .alloc.state: %w", err)
	}
	if doc.SubUIDStart <= 0 || doc.SubGIDStart <= 0 {
		return allocStateSnapshot{}, PresenceCorrupt, fmt.Errorf("corrupt .alloc.state: positive subuid_start and subgid_start required")
	}
	if doc.NextID < 1 || doc.NextID > state.MaxAppID || doc.NextPort < state.MinAppPort || doc.NextPort > state.MaxAppPort-1 || doc.NextPort%2 != 0 {
		return allocStateSnapshot{}, PresenceCorrupt, fmt.Errorf("corrupt .alloc.state: invalid cursors next_id=%d next_port=%d", doc.NextID, doc.NextPort)
	}
	committed := doc.Domains
	if committed == nil {
		committed = map[string]string{}
	}
	pending := doc.PendingClaims
	if pending == nil {
		pending = map[string]state.DomainClaim{}
	}
	return allocStateSnapshot{
		Committed: committed,
		Pending:   pending,
	}, PresencePresent, nil
}

const defaultRunWaitDelay = 5 * time.Second

func killProcessGroupAndWait(pid int) (bool, error) {
	err := syscall.Kill(-pid, syscall.SIGKILL)
	if err != nil && !errors.Is(err, syscall.ESRCH) {
		return false, err
	}
	deadline := time.Now().Add(500 * time.Millisecond)
	for {
		if probeErr := syscall.Kill(-pid, 0); errors.Is(probeErr, syscall.ESRCH) {
			return true, nil
		}
		if !time.Now().Before(deadline) {
			return false, fmt.Errorf("process group %d still alive after SIGKILL", pid)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// runCmdWithProcessGroup executes cmd in its own process group (Setpgid=true) with
// bounded WaitDelay and -pgid/tree termination on context cancellation.
func runCmdWithProcessGroup(
	cmdCtx context.Context,
	cmd *exec.Cmd,
	cancelKill func(pid int) (confirmed bool, err error),
	waitDelay time.Duration,
) runResult {
	if waitDelay <= 0 {
		waitDelay = defaultRunWaitDelay
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = waitDelay

	var killAttempted atomic.Bool
	var killConfirmed atomic.Bool
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		killAttempted.Store(true)
		pid := cmd.Process.Pid
		if cancelKill != nil {
			ok, err := cancelKill(pid)
			killConfirmed.Store(ok)
			return err
		}
		ok, err := killProcessGroupAndWait(pid)
		killConfirmed.Store(ok)
		return err
	}

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()

	timedOut := errors.Is(cmdCtx.Err(), context.DeadlineExceeded)
	canceled := cmdCtx.Err() != nil
	quiescent := false
	switch {
	case cmd.Process == nil:
		quiescent = true
	case !killAttempted.Load():
		quiescent = !errors.Is(err, exec.ErrWaitDelay)
	default:
		quiescent = killConfirmed.Load() && !errors.Is(err, exec.ErrWaitDelay)
	}

	return runResult{
		Stdout:                stdout.String(),
		Stderr:                stderr.String(),
		ExitCode:              exitCodeFromErr(err),
		TimedOut:              timedOut,
		Canceled:              canceled,
		WriterQuiescenceKnown: quiescent,
		Err:                   err,
	}
}
