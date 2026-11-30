package deploy

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/benalbrecht/sublet/internal/backend"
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
	Summary string
	Detail  string
	Cause   error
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
}

func (u unitHealth) fatalReason() (string, bool) {
	switch {
	case u.Result == "oom-kill":
		return "candidate container was OOM-killed (Result=oom-kill)", true
	case u.Result == "start-limit-hit":
		return "candidate container hit systemd start limit (Result=start-limit-hit)", true
	case u.ActiveState == "failed":
		return fmt.Sprintf("candidate unit failed (Result=%s, exit=%d)", cmp.Or(u.Result, "unknown"), u.ExecMainStatus), true
	case u.NRestarts >= crashLoopRestartCeiling:
		return fmt.Sprintf("candidate container crash-looping (%d restarts, Result=%s, exit=%d)", u.NRestarts, cmp.Or(u.Result, "unknown"), u.ExecMainStatus), true
	default:
		return "", false
	}
}

func (u unitHealth) formatSummary() string {
	if u.ActiveState == "" && u.Result == "" {
		return ""
	}
	return fmt.Sprintf("unit=%s/%s result=%s exit=%d restarts=%d",
		cmp.Or(u.ActiveState, "unknown"),
		cmp.Or(u.SubState, "unknown"),
		cmp.Or(u.Result, "none"),
		u.ExecMainStatus,
		u.NRestarts,
	)
}

func (e *Engine) queryUnitHealth(ctx context.Context, sd backend.SystemdTarget, svc string) (unitHealth, bool) {
	if e.Runner == nil || svc == "" {
		return unitHealth{}, false
	}
	qCtx, cancel := context.WithTimeout(ctx, unitHealthQueryTimeout)
	defer cancel()
	res, err := e.Runner.Run(qCtx, sd.SystemctlCmd(
		"show",
		"--property=ActiveState,SubState,Result,ExecMainStatus,NRestarts",
		svc,
	))
	if err != nil || strings.TrimSpace(res.Stdout) == "" {
		return unitHealth{}, false
	}
	return parseUnitHealth(res.Stdout), true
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

// waitCandidateReady polls the candidate HTTP healthcheck while periodically checking
// systemd unit health so crashed, OOM-killed, or crash-looping containers abort
// immediately instead of waiting out the entire deploy_timeout.
func (e *Engine) waitCandidateReady(ctx context.Context, sd backend.SystemdTarget, targetSvc string, port int, healthPath string, timeout time.Duration) (int, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, timeout, fmt.Errorf("timed out after %s waiting for %s", timeout, healthPath))
	defer cancel()

	client := e.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 2 * time.Second}
	}
	poll := cmp.Or(e.PollInterval, 250*time.Millisecond)
	unitCheckStride := 4
	if poll < 100*time.Millisecond {
		unitCheckStride = 2
	}
	urlFn := e.HealthURLFunc
	if urlFn == nil {
		urlFn = func(p int, path string) string {
			return fmt.Sprintf("http://127.0.0.1:%d%s", p, path)
		}
	}
	targetURL := urlFn(port, healthPath)

	var lastErr error
	attempts := 0
	ticker := time.NewTicker(poll)
	defer ticker.Stop()

	for {
		attempts++
		ok, probeErr := probeHTTPOnce(ctx, client, targetURL)
		if ok {
			return attempts, nil
		}
		lastErr = probeErr

		if attempts%unitCheckStride == 0 {
			if uh, hasUH := e.queryUnitHealth(ctx, sd, targetSvc); hasUH {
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

func probeHTTPOnce(ctx context.Context, client *http.Client, targetURL string) (bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return false, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return false, err
	}
	_ = resp.Body.Close()
	if resp.StatusCode >= 200 && resp.StatusCode < 400 {
		return true, nil
	}
	return false, fmt.Errorf("HTTP %d from %s", resp.StatusCode, targetURL)
}

// wrapCandidateFailure captures unit status, volume ownership hints, and trailing
// container logs BEFORE restoreUnitSnapshot removes the failed candidate unit.
func (e *Engine) wrapCandidateFailure(ctx context.Context, p *deployPlan, targetSvc, prefix string, cause error) error {
	diagCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()

	summary := fmt.Sprintf("%s: %v", prefix, cause)
	if uh, ok := e.queryUnitHealth(diagCtx, p.sd, targetSvc); ok {
		if s := uh.formatSummary(); s != "" {
			summary = fmt.Sprintf("%s [%s]", summary, s)
		}
	}

	var details []string
	if volHint := e.volumeOwnerHint(p); volHint != "" {
		details = append(details, "hint: "+volHint)
	}
	if lines := e.readCandidateLogTail(diagCtx, p, targetSvc); len(lines) > 0 {
		details = append(details, fmt.Sprintf("recent logs (%s):\n  %s", targetSvc, strings.Join(lines, "\n  ")))
	}
	return &CandidateFailureError{
		Summary: summary,
		Detail:  strings.Join(details, "\n"),
		Cause:   cause,
	}
}

func (e *Engine) readCandidateLogTail(ctx context.Context, p *deployPlan, targetSvc string) []string {
	if e.Telemetry != nil {
		logName := "web-" + string(p.targetSlot)
		if lines, err := e.Telemetry.ReadAppLogs(p.m.App, logName, candidateLogTailLines); err == nil && len(lines) > 0 {
			return lines
		}
	}
	if e.Runner == nil {
		return nil
	}
	res, err := e.Runner.Run(ctx, p.sd.JournalctlCmd("-u", targetSvc, "-n", strconv.Itoa(candidateLogTailLines), "--no-pager", "--output=cat"))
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

func (e *Engine) volumeOwnerHint(p *deployPlan) string {
	if len(p.m.Web.ParsedVolumes) == 0 || e.Store == nil {
		return ""
	}
	subUIDStart, subGIDStart, ok := e.lookupRuntimeSubIDStarts()
	if !ok {
		return ""
	}
	wantUID, uok := subid.HostID(subUIDStart, p.meta.UIDOffset, p.req.ImageUID)
	wantGID, gok := subid.HostID(subGIDStart, p.meta.UIDOffset, p.req.ImageGID)
	if !uok || !gok {
		return ""
	}
	statOwner := e.StatOwner
	if statOwner == nil {
		statOwner = defaultStatOwner
	}

	var hints []string
	for _, vm := range p.m.Web.ParsedVolumes {
		if vm.UID != nil || vm.GID != nil {
			continue
		}
		hostPath := filepath.Join(p.volDir, vm.Name)
		gotUID, gotGID, ok := statOwner(hostPath)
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

func (e *Engine) lookupRuntimeSubIDStarts() (uidStart, gidStart int, ok bool) {
	if e.Store != nil {
		if u, g, recorded, err := e.Store.AllocSubIDStarts(); err == nil && recorded {
			return u, g, true
		}
		if e.Store.SubIDProvider != nil {
			return e.Store.SubIDProvider()
		}
	}
	return 0, 0, false
}

func defaultStatOwner(path string) (uid, gid uint32, ok bool) {
	fi, err := os.Stat(path)
	if err != nil {
		return 0, 0, false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, false
	}
	return st.Uid, st.Gid, true
}
