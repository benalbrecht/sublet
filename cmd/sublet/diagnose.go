package main

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/benalbrecht/sublet/internal/deploy"
	"github.com/benalbrecht/sublet/internal/diagnose"
)

type diagnoseCmd struct {
	App  string `name:"app" short:"a" help:"App name (inferred from sublet.toml when omitted)."`
	JSON bool   `name:"json" help:"Emit diagnostic report as JSON."`
}

func (*diagnoseCmd) Help() string {
	return "Checks subuid slice, volume ownership, systemd units/timers, loopback health probes, Traefik routers, egress, and recent logs.\n\nTraefik router names use the pattern app-<name>_<idx> (0-indexed per [[routes]] entry in sublet.toml)."
}

func (cmd *diagnoseCmd) Execute(ctx context.Context, c *cli) error {
	fail := func(err error) error {
		if cmd.JSON {
			return writeJSONError(c, err)
		}
		return err
	}

	app, err := c.resolveApp(cmd.App)
	if err != nil {
		return fail(err)
	}

	eng, cleanup, err := c.openEngine(c.defaultBaseDir())
	if err != nil {
		return fail(err)
	}
	defer cleanup()
	diag := &diagnose.Diagnoser{
		Store:            eng.Store,
		Traefik:          eng.Traefik,
		Telemetry:        eng.Telemetry,
		Backend:          eng.Backend,
		Runner:           eng.Runner,
		HTTPClient:       eng.HTTPClient,
		TraefikAPIURL:    eng.TraefikAPIURL,
		EgressConfigPath: eng.EgressConfigPath,
		HealthURLFunc:    eng.HealthURLFunc,
	}
	rep, err := diag.Run(ctx, app)
	if err != nil {
		return fail(err)
	}

	if cmd.JSON {
		if err := writeJSONValue(c, rep); err != nil {
			return err
		}
	} else {
		c.printDiagnoseReport(rep)
	}
	if !rep.OK {
		diagErr := fmt.Errorf("diagnostics detected unhealthy hop(s) for %q", app)
		if cmd.JSON {
			return markReportedError(diagErr)
		}
		return diagErr
	}
	return nil
}

func (c *cli) printDiagnoseReport(rep *diagnose.Report) {
	tag := func(ok bool) string {
		if ok {
			return "[OK]  "
		}
		return "[FAIL]"
	}
	unitTag := func(u diagnose.UnitHop) string {
		if !u.OK {
			return "[FAIL]"
		}
		if u.NRestarts > 0 {
			return "[WARN]"
		}
		return "[OK]  "
	}
	fmt.Fprintf(c.stdout, "App: %s (id=%d status=%s slot=%s ports=%s uid_offset=%d)\n",
		rep.App, rep.State.ID, rep.State.DesiredStatus, rep.State.ActiveSlot, deploy.FormatPortMap(rep.State.ActivePorts), rep.State.UIDOffset)
	fmt.Fprintf(c.stdout, "%s %-14s %s\n", tag(rep.State.SubIDOK), "subuid", rep.State.SubIDMessage)
	if !rep.ManifestCheck.OK {
		fmt.Fprintf(c.stdout, "%s %-14s %s\n", tag(rep.ManifestCheck.OK), "manifest", rep.ManifestCheck.Message)
	}
	fmt.Fprintf(c.stdout, "%s %-14s %s\n", tag(rep.QuadletCheck.OK), "quadlet", rep.QuadletCheck.Message)
	for _, u := range rep.Units {
		extra := ""
		if u.NextElapse != "" {
			extra += ", next=" + u.NextElapse
		}
		if u.LastTrigger != "" {
			extra += ", last=" + u.LastTrigger
		}
		fmt.Fprintf(c.stdout, "%s %-14s %s (%s/%s, result=%s, exit=%d, restarts=%d%s)\n",
			unitTag(u), "unit:"+u.Role, u.Unit, u.ActiveState, u.SubState, u.Result, u.ExecMainStatus, u.NRestarts, extra)
	}
	for _, v := range rep.Volumes {
		fmt.Fprintf(c.stdout, "%s %-14s %s -> %s (actual=%s expected=%s)\n",
			tag(v.OK), "volume", v.Name, v.Target, v.ActualOwner, v.ExpectedOwner)
		if v.Hint != "" {
			fmt.Fprintf(c.stdout, "       hint: %s\n", v.Hint)
		}
	}
	for _, lb := range rep.Loopback {
		fmt.Fprintf(c.stdout, "%s %-14s %s (%s)\n", tag(lb.OK), formatDiagnoseLoopbackLabel(lb), lb.Message, lb.URL)
	}
	c.printDiagnoseTraefik(tag, rep.Traefik)
	for _, t := range rep.TLS {
		tTag := "[WARN]"
		if t.OK {
			tTag = "[OK]  "
		}
		fmt.Fprintf(c.stdout, "%s %-14s %s: %s\n", tTag, "tls", t.Domain, t.Message)
	}
	if rep.Egress != nil {
		fmt.Fprintf(c.stdout, "%s %-14s %s (nft: %s)\n", tag(rep.Egress.OK), "egress", rep.Egress.Message, rep.Egress.NFTRejectStatus)
		for _, drop := range rep.Egress.KernelDrops {
			fmt.Fprintf(c.stdout, "       drop [%s]: %s\n", drop.Scope, drop.Line)
		}
	}
	if len(rep.RecentLogs) > 0 {
		fmt.Fprintf(c.stdout, "Recent logs (%d lines):\n", len(rep.RecentLogs))
		for _, line := range rep.RecentLogs {
			fmt.Fprintf(c.stdout, "  %s\n", line)
		}
	}
}

func formatDiagnoseLoopbackLabel(lb diagnose.LoopbackHop) string {
	label := "loopback"
	if lb.ContainerPort > 0 {
		label = fmt.Sprintf("loopback:%d", lb.ContainerPort)
	}
	if len(lb.Roles) > 0 && (!slices.Contains(lb.Roles, "route") || len(lb.Roles) > 1) {
		label += " [" + strings.Join(lb.Roles, ",") + "]"
	}
	return label
}

func (c *cli) printDiagnoseTraefik(tag func(bool) string, th diagnose.TraefikHop) {
	if len(th.Routers) <= 1 {
		fmt.Fprintf(c.stdout, "%s %-14s %s\n", tag(th.OK), "traefik", th.Message)
		return
	}
	fmt.Fprintf(c.stdout, "%s %-14s %d routers\n", tag(th.OK), "traefik", len(th.Routers))
	for _, rh := range th.Routers {
		label := rh.Router
		if len(rh.Domains) > 0 || rh.ContainerPort > 0 {
			target := strings.Join(rh.Domains, ", ")
			if rh.ContainerPort > 0 {
				if target != "" {
					target = fmt.Sprintf("%s -> :%d", target, rh.ContainerPort)
				} else {
					target = fmt.Sprintf(":%d", rh.ContainerPort)
				}
			}
			label = fmt.Sprintf("%s (%s)", rh.Router, target)
		}
		fmt.Fprintf(c.stdout, "       %s %s: %s\n", tag(rh.OK), label, rh.Message)
	}
}
