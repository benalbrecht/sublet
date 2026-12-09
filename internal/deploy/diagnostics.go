package deploy

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/probe"
	"github.com/benalbrecht/sublet/internal/subid"
)

const (
	candidateLogTailLines   = 25
	unitHealthQueryTimeout  = 3 * time.Second
	crashLoopRestartCeiling = 2
)

// CandidateFailureError separates the secret-safe telemetry summary (written to
// deploys.jsonl / sublet-stats) from verbose CLI diagnostics (volume hints and
// trailing container logs).
type CandidateFailureError struct {
	Summary    string
	Detail     string
	Hint       string
	RecentLogs []string
	Cause      error
}

func (e *CandidateFailureError) Error() string {
	if e == nil {
		return ""
	}
	if e.Detail == "" {
		return e.Summary
	}
	return e.Summary + "\n" + e.Detail
}

func (e *CandidateFailureError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// TelemetrySummary returns the secret-safe failure summary suitable for deploys.jsonl.
func (e *CandidateFailureError) TelemetrySummary() string {
	if e == nil {
		return ""
	}
	return e.Summary
}

type unitHealth struct {
	ActiveState    string
	SubState       string
	Result         string
	ExecMainStatus int
	NRestarts      int
	ControlGroup   string
	OOMKills       uint64
}

func (u unitHealth) fatalReason() (string, bool) {
	switch {
	case u.Result == "oom-kill" || u.OOMKills > 0:
		if u.OOMKills > 0 && u.Result != "oom-kill" {
			return fmt.Sprintf("candidate container was OOM-killed (Result=oom-kill, cgroup oom_kill=%d)", u.OOMKills), true
		}
		return "candidate container was OOM-killed (Result=oom-kill)", true
	case u.Result == "start-limit-hit":
		return "candidate container hit systemd start limit (Result=start-limit-hit)", true
	case u.ActiveState == "failed":
		return fmt.Sprintf("candidate unit failed (Result=%s, exit=%d)", cmp.Or(u.Result, "unknown"), u.ExecMainStatus), true
	case u.NRestarts >= crashLoopRestartCeiling:
		if u.Result == "success" && u.ExecMainStatus == 0 {
			return fmt.Sprintf("candidate container crash-looping (%d restarts)", u.NRestarts), true
		}
		return fmt.Sprintf("candidate container crash-looping (%d restarts, Result=%s, exit=%d)", u.NRestarts, cmp.Or(u.Result, "unknown"), u.ExecMainStatus), true
	default:
		return "", false
	}
}

func (u unitHealth) formatSummary() string {
	if u.ActiveState == "" && u.Result == "" {
		return ""
	}
	if u.NRestarts > 0 && u.Result == "success" && u.ExecMainStatus == 0 {
		return fmt.Sprintf("unit=%s/%s restarts=%d",
			cmp.Or(u.ActiveState, "unknown"),
			cmp.Or(u.SubState, "unknown"),
			u.NRestarts,
		)
	}
	return fmt.Sprintf("unit=%s/%s result=%s exit=%d restarts=%d",
		cmp.Or(u.ActiveState, "unknown"),
		cmp.Or(u.SubState, "unknown"),
		cmp.Or(u.Result, "none"),
		u.ExecMainStatus,
		u.NRestarts,
	)
}

func (e *Engine) captureCgroupOOMBaseline(ctx context.Context, sd backend.SystemdTarget, svc string) uint64 {
	if e.Runner == nil || svc == "" {
		return 0
	}
	qCtx, cancel := context.WithTimeout(ctx, unitHealthQueryTimeout)
	defer cancel()
	res, err := e.Runner.Run(qCtx, sd.SystemctlCmd(
		"show",
		"--property=ControlGroup",
		svc,
	))
	if err != nil || strings.TrimSpace(res.Stdout) == "" {
		return 0
	}
	uh := parseUnitHealth(res.Stdout)
	if uh.ControlGroup == "" {
		return 0
	}
	if kills, ok := e.cgroupOOMKills(uh.ControlGroup); ok {
		return kills
	}
	return 0
}

func (e *Engine) queryUnitHealth(ctx context.Context, sd backend.SystemdTarget, svc string, oomBaseline uint64) (unitHealth, bool) {
	if e.Runner == nil || svc == "" {
		return unitHealth{}, false
	}
	qCtx, cancel := context.WithTimeout(ctx, unitHealthQueryTimeout)
	defer cancel()
	res, err := e.Runner.Run(qCtx, sd.SystemctlCmd(
		"show",
		"--property=ActiveState,SubState,Result,ExecMainStatus,NRestarts,ControlGroup",
		svc,
	))
	if err != nil || strings.TrimSpace(res.Stdout) == "" {
		return unitHealth{}, false
	}
	uh := parseUnitHealth(res.Stdout)
	if uh.ControlGroup != "" && uh.Result != "oom-kill" {
		if kills, ok := e.cgroupOOMKills(uh.ControlGroup); ok && kills > oomBaseline {
			uh.OOMKills = kills - oomBaseline
		}
	}
	return uh, true
}

func (e *Engine) cgroupOOMKills(controlGroup string) (uint64, bool) {
	if e.ReadCgroupOOMKills != nil {
		return e.ReadCgroupOOMKills(controlGroup)
	}
	return defaultReadCgroupOOMKills(controlGroup)
}

func defaultReadCgroupOOMKills(controlGroup string) (uint64, bool) {
	if !strings.HasPrefix(controlGroup, "/") {
		return 0, false
	}
	rel := strings.TrimPrefix(path.Clean(controlGroup), "/")
	if rel == "" || rel == "." || rel == ".." || strings.HasPrefix(rel, "../") {
		return 0, false
	}
	root, err := os.OpenRoot("/sys/fs/cgroup")
	if err != nil {
		return 0, false
	}
	defer root.Close()
	data, err := root.ReadFile(path.Join(rel, "memory.events"))
	if err != nil {
		return 0, false
	}
	return parseMemoryEventsOOMKills(string(data))
}

func parseMemoryEventsOOMKills(content string) (uint64, bool) {
	var total uint64
	var seen bool
	for line := range strings.SplitSeq(content, "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), " ")
		if !ok {
			continue
		}
		if k != "oom_kill" && k != "oom_group_kill" {
			continue
		}
		if n, err := strconv.ParseUint(strings.TrimSpace(v), 10, 64); err == nil {
			total += n
			seen = true
		}
	}
	return total, seen
}

func parseUnitHealth(stdout string) unitHealth {
	var uh unitHealth
	for line := range strings.SplitSeq(stdout, "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		switch k {
		case "ActiveState":
			uh.ActiveState = v
		case "SubState":
			uh.SubState = v
		case "Result":
			uh.Result = v
		case "ControlGroup":
			uh.ControlGroup = v
		case "ExecMainStatus":
			if n, err := strconv.Atoi(v); err == nil {
				uh.ExecMainStatus = n
			}
		case "NRestarts":
			if n, err := strconv.Atoi(v); err == nil {
				uh.NRestarts = n
			}
		}
	}
	return uh
}

type candidateReadySpec struct {
	targetSvc     string
	port          int
	healthPath    string
	allowRedirect bool
	timeout       time.Duration
	oomBaseline   uint64
}

// waitCandidateReady polls the candidate HTTP healthcheck while periodically checking
// systemd unit health so crashed, OOM-killed, or crash-looping containers abort
// immediately instead of waiting out the entire deploy_timeout.
func (e *Engine) waitCandidateReady(ctx context.Context, sd backend.SystemdTarget, spec candidateReadySpec) (int, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, spec.timeout, fmt.Errorf("timed out after %s waiting for %s", spec.timeout, spec.healthPath))
	defer cancel()

	client := probe.NewLoopbackClient(spec.port, e.HTTPClient, e.HealthURLFunc == nil)
	poll := cmp.Or(e.PollInterval, 250*time.Millisecond)
	unitCheckStride := 4
	if poll < 100*time.Millisecond {
		unitCheckStride = 2
	}
	urlFn := e.HealthURLFunc
	if urlFn == nil {
		urlFn = probe.LoopbackURL
	}
	targetURL := urlFn(spec.port, spec.healthPath)

	var lastErr error
	attempts := 0
	ticker := time.NewTicker(poll)
	defer ticker.Stop()

	for {
		attempts++
		_, _, ok, probeErr := probe.HTTPOnce(ctx, client, targetURL, spec.allowRedirect)
		if ok {
			return attempts, nil
		}
		if ctx.Err() == nil || lastErr == nil {
			lastErr = probeErr
		}

		if attempts%unitCheckStride == 0 {
			if uh, hasUH := e.queryUnitHealth(ctx, sd, spec.targetSvc, spec.oomBaseline); hasUH {
				if reason, fatal := uh.fatalReason(); fatal {
					return attempts, fmt.Errorf("%s (last probe: %w)", reason, lastErr)
				}
			}
		}

		select {
		case <-ctx.Done():
			return attempts, fmt.Errorf("%w (last probe: %w)", context.Cause(ctx), lastErr)
		case <-ticker.C:
		}
	}
}

type candidateFailureDiag struct {
	cause       error
	unitSummary string
	oomDetected bool
	details     string
	hint        string
	recentLogs  []string
}

func (d candidateFailureDiag) errorWithPrefix(prefix string) error {
	summary := fmt.Sprintf("%s: %v", prefix, d.cause)
	if d.unitSummary != "" {
		summary = fmt.Sprintf("%s [%s]", summary, d.unitSummary)
	}
	if d.oomDetected && !strings.Contains(strings.ToLower(summary), "oom-kill") {
		summary = fmt.Sprintf("%s (OOM-killed; increase [resources] memory)", summary)
	}
	return &CandidateFailureError{
		Summary:    summary,
		Detail:     d.details,
		Hint:       d.hint,
		RecentLogs: d.recentLogs,
		Cause:      d.cause,
	}
}

// captureCandidateFailure captures unit status, volume ownership hints, and trailing
// container logs BEFORE restoreUnitSnapshot removes the failed candidate unit.
func (e *Engine) captureCandidateFailure(ctx context.Context, p *deployPlan, targetSvc string, cause error) candidateFailureDiag {
	diagCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()

	var uh unitHealth
	var unitSummary string
	if queried, ok := e.queryUnitHealth(diagCtx, p.sd, targetSvc, p.candidateOOMBaseline); ok {
		uh = queried
		unitSummary = uh.formatSummary()
	}

	var details []string
	volHint := e.volumeOwnerHint(p)
	if volHint != "" {
		details = append(details, "hint: "+volHint)
	}
	lines, fromJournal := e.readCandidateLogTail(diagCtx, p, targetSvc)
	oomDetected := uh.OOMKills > 0 || logsIndicateOOM(lines)
	if !oomDetected && !fromJournal {
		// Container k8s-file logs never record kernel cgroup OOM kills; when the cgroup
		// has already been torn down during auto-restart and container stdout/stderr exists,
		// also inspect systemd's journal scoped to this deploy attempt.
		oomDetected = logsIndicateOOM(e.readUnitJournalTail(diagCtx, p.sd, targetSvc, p.candidateStartAt))
	}
	if len(lines) > 0 {
		details = append(details, fmt.Sprintf("recent logs (%s):\n  %s", targetSvc, strings.Join(lines, "\n  ")))
	}
	return candidateFailureDiag{
		cause:       cause,
		unitSummary: unitSummary,
		oomDetected: oomDetected,
		details:     strings.Join(details, "\n"),
		hint:        volHint,
		recentLogs:  lines,
	}
}

// wrapCandidateFailure captures unit status, volume ownership hints, and trailing
// container logs BEFORE restoreUnitSnapshot removes the failed candidate unit.
func (e *Engine) wrapCandidateFailure(ctx context.Context, p *deployPlan, targetSvc, prefix string, cause error) error {
	return e.captureCandidateFailure(ctx, p, targetSvc, cause).errorWithPrefix(prefix)
}

func logsIndicateOOM(lines []string) bool {
	for _, line := range lines {
		lower := strings.ToLower(line)
		if strings.Contains(lower, "killed by the oom killer") ||
			strings.Contains(lower, "oom killer killed") ||
			strings.Contains(lower, "oom-kill") {
			return true
		}
	}
	return false
}

func (e *Engine) readCandidateLogTail(ctx context.Context, p *deployPlan, targetSvc string) ([]string, bool) {
	if e.Telemetry != nil {
		logName := "web-" + string(p.targetSlot)
		if lines, err := e.Telemetry.ReadAppLogs(p.m.App, logName, candidateLogTailLines); err == nil {
			if fresh := filterLogsSince(lines, p.candidateStartAt); len(fresh) > 0 {
				return fresh, false
			}
		}
	}
	return e.readUnitJournalTail(ctx, p.sd, targetSvc, p.candidateStartAt), true
}

// filterLogsSince drops k8s-file log lines whose leading RFC3339Nano timestamp
// precedes since so stale output from an earlier deploy on the same slot never
// masks a silent failure (such as an OOM kill) on the current deploy.
func filterLogsSince(lines []string, since time.Time) []string {
	if since.IsZero() || len(lines) == 0 {
		return lines
	}
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		tsStr, _, _ := strings.Cut(line, " ")
		if ts, err := time.Parse(time.RFC3339Nano, tsStr); err == nil && ts.Before(since) {
			continue
		}
		out = append(out, line)
	}
	return out
}

func (e *Engine) readUnitJournalTail(ctx context.Context, sd backend.SystemdTarget, targetSvc string, since time.Time) []string {
	if e.Runner == nil {
		return nil
	}
	args := []string{"-u", targetSvc, "-n", strconv.Itoa(candidateLogTailLines), "--no-pager", "--output=cat"}
	if !since.IsZero() {
		args = append(args, "--since", since.UTC().Format("2006-01-02 15:04:05.000000 UTC"))
	}
	res, err := e.Runner.Run(ctx, sd.JournalctlCmd(args...))
	if err != nil || strings.TrimSpace(res.Stdout) == "" {
		return nil
	}
	var out []string
	for line := range strings.SplitSeq(strings.TrimSpace(res.Stdout), "\n") {
		if line != "" {
			out = append(out, line)
		}
	}
	return out
}

func (e *Engine) statVolumeOwner(volDir, volName string) (uint32, uint32, bool) {
	if e.StatOwner != nil {
		return e.StatOwner(filepath.Join(volDir, volName))
	}
	volRoot, err := os.OpenRoot(volDir)
	if err != nil {
		return 0, 0, false
	}
	defer func() { _ = volRoot.Close() }()
	return statRootOwner(volRoot, volName)
}

func (e *Engine) volumeOwnerHint(p *deployPlan) string {
	if len(p.m.Web.ParsedVolumes) == 0 || e.Store == nil {
		return ""
	}
	subUIDStart, subGIDStart, err := e.Store.AllocSubIDStarts()
	if err != nil {
		return ""
	}
	wantUID, uok := subid.HostID(subUIDStart, p.meta.UIDOffset, p.req.ImageUID)
	wantGID, gok := subid.HostID(subGIDStart, p.meta.UIDOffset, p.req.ImageGID)
	if !uok || !gok {
		return ""
	}

	var hints []string
	for _, vm := range p.m.Web.ParsedVolumes {
		if vm.UID != nil || vm.GID != nil {
			continue
		}
		gotUID, gotGID, ok := e.statVolumeOwner(p.volDir, vm.Name)
		if !ok {
			continue
		}
		if gotUID != wantUID || gotGID != wantGID {
			hints = append(hints, fmt.Sprintf(
				"volume %q is owned by host %d:%d but image Config.User=%d:%d expects host %d:%d; add `%s:%s:uid=%d,gid=%d` in sublet.toml to re-chown",
				vm.Name, gotUID, gotGID, p.req.ImageUID, p.req.ImageGID, wantUID, wantGID,
				vm.Name, vm.Target, p.req.ImageUID, p.req.ImageGID,
			))
		}
	}
	return strings.Join(hints, "; ")
}

func statRootOwner(root *os.Root, name string) (uid, gid uint32, ok bool) {
	fi, err := root.Stat(name)
	if err != nil {
		return 0, 0, false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, false
	}
	return st.Uid, st.Gid, true
}
