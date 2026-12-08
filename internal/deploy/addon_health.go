package deploy

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/manifest"
	"github.com/benalbrecht/sublet/internal/quadlet"
	"github.com/benalbrecht/sublet/internal/validate"
)

const (
	addonProbeAttemptTimeout = 5 * time.Second
	maxProbeOutputBytes      = 512
)

// waitForAddonHealthchecks polls each addon declaring [addons.<name>].healthcheck
// via Backend.ExecContainerCmd under a single shared deploy_timeout budget.
// It is decoupled from *deployPlan so both deploy/redeploy/rollback staging and
// Engine.Start can reuse it without fabricating a deployPlan.
func (e *Engine) waitForAddonHealthchecks(ctx context.Context, sd backend.SystemdTarget, m *manifest.Manifest, addonStartAt time.Time) error {
	var checked []string
	for _, name := range slices.Sorted(maps.Keys(m.Addons)) {
		if !m.Addons[name].Healthcheck.IsZero() {
			checked = append(checked, name)
		}
	}
	if len(checked) == 0 {
		return nil
	}

	budget := m.DeployTimeoutDuration()
	budgetCtx, cancel := context.WithTimeoutCause(ctx, budget, fmt.Errorf("addon readiness timed out after %s", budget))
	defer cancel()

	interval := e.PollInterval
	if interval <= 0 {
		interval = time.Second
	}

	for _, name := range checked {
		if err := e.waitOneAddonHealthy(ctx, budgetCtx, sd, m.App, name, m.Addons[name].Healthcheck.Args(), addonStartAt, interval, budget); err != nil {
			return err
		}
	}
	return nil
}

func (e *Engine) waitOneAddonHealthy(
	parentCtx, budgetCtx context.Context,
	sd backend.SystemdTarget,
	app, name string,
	args []string,
	addonStartAt time.Time,
	interval, budget time.Duration,
) error {
	svc := quadlet.AddonServiceName(app, name)
	unitBase := quadlet.AddonUnitBase(app, name)
	deadline, _ := budgetCtx.Deadline()
	var lastProbeOut string

	for {
		remaining := time.Until(deadline)
		if remaining <= 0 || budgetCtx.Err() != nil {
			cause := fmt.Errorf("addon %q healthcheck did not become ready within %s", name, budget)
			if parentCtx.Err() != nil {
				cause = fmt.Errorf("addon %q healthcheck canceled: %w", name, parentCtx.Err())
			}
			return e.addonFailureError(parentCtx, sd, app, name, svc, addonStartAt, lastProbeOut, cause)
		}

		if uh, ok := e.queryUnitHealth(budgetCtx, sd, svc, 0); ok && uh.ActiveState == "failed" {
			cause := fmt.Errorf("addon %q unit entered failed state", name)
			return e.addonFailureError(parentCtx, sd, app, name, svc, addonStartAt, lastProbeOut, cause)
		}

		attemptTimeout := min(addonProbeAttemptTimeout, remaining)
		attemptCtx, attemptCancel := context.WithTimeout(budgetCtx, attemptTimeout)
		res, err := e.Runner.Run(attemptCtx, e.Backend.ExecContainerCmd(unitBase, false, args))
		attemptCancel()
		if err == nil {
			return nil
		}

		if rawOut := strings.TrimSpace(res.Stderr); rawOut != "" {
			lastProbeOut = sanitizeProbeOutput(rawOut)
		} else if rawOut := strings.TrimSpace(res.Stdout); rawOut != "" {
			lastProbeOut = sanitizeProbeOutput(rawOut)
		} else {
			lastProbeOut = sanitizeProbeOutput(err.Error())
		}

		timer := time.NewTimer(min(interval, max(time.Millisecond, time.Until(deadline))))
		select {
		case <-budgetCtx.Done():
			timer.Stop()
		case <-timer.C:
		}
	}
}

func (e *Engine) addonFailureError(
	ctx context.Context,
	sd backend.SystemdTarget,
	app, name, svc string,
	addonStartAt time.Time,
	lastProbeOut string,
	cause error,
) error {
	diagCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()

	summary := cause.Error()
	if uh, ok := e.queryUnitHealth(diagCtx, sd, svc, 0); ok {
		if unitSummary := uh.formatSummary(); unitSummary != "" {
			summary = fmt.Sprintf("%s [%s]", summary, unitSummary)
		}
	}

	var details []string
	if lastProbeOut != "" {
		details = append(details, "last healthcheck output: "+lastProbeOut)
	}
	if lines := e.readAddonLogTail(diagCtx, sd, app, name, svc, addonStartAt); len(lines) > 0 {
		details = append(details, fmt.Sprintf("recent logs (%s):\n  %s", svc, strings.Join(lines, "\n  ")))
	}
	return &CandidateFailureError{
		Summary: summary,
		Detail:  strings.Join(details, "\n"),
		Cause:   cause,
	}
}

func (e *Engine) readAddonLogTail(ctx context.Context, sd backend.SystemdTarget, app, name, svc string, since time.Time) []string {
	if e.Telemetry != nil {
		if lines, err := e.Telemetry.ReadAppLogs(app, "addon-"+name, candidateLogTailLines); err == nil {
			if fresh := filterLogsSince(lines, since); len(fresh) > 0 {
				return fresh
			}
		}
	}
	return e.readUnitJournalTail(ctx, sd, svc, since)
}

func sanitizeProbeOutput(raw string) string {
	var b strings.Builder
	b.Grow(min(len(raw), maxProbeOutputBytes))
	for i := range len(raw) {
		ch := raw[i]
		switch {
		case ch == '\n' || ch == '\r' || ch == '\t':
			b.WriteByte(' ')
		case ch < 0x20 || ch == 0x7f:
			// drop ASCII control characters
		default:
			b.WriteByte(ch)
		}
	}
	return strings.TrimSpace(validate.TruncateUTF8(b.String(), maxProbeOutputBytes))
}
