package main

import (
	"context"
	"fmt"

	"github.com/benalbrecht/sublet/internal/diagnose"
)

type diagnoseCmd struct {
	App  string `name:"app" short:"a" help:"App name (inferred from sublet.toml when omitted)."`
	Dir  string `name:"dir" default:"${default_dir}" help:"Sublet state directory."`
	JSON bool   `name:"json" help:"Emit diagnostic report as JSON."`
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

	eng, cleanup, err := c.openEngine(cmd.Dir)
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
		return fmt.Errorf("diagnostics detected unhealthy hop(s) for %q", app)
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
	fmt.Fprintf(c.stdout, "App: %s (id=%d status=%s slot=%s port=%d uid_offset=%d)\n",
		rep.App, rep.State.ID, rep.State.DesiredStatus, rep.State.ActiveSlot, rep.State.ActivePort, rep.State.UIDOffset)
	fmt.Fprintf(c.stdout, "%s %-14s %s\n", tag(rep.State.SubIDOK), "subuid", rep.State.SubIDMessage)
	if !rep.ManifestCheck.OK {
		fmt.Fprintf(c.stdout, "%s %-14s %s\n", tag(rep.ManifestCheck.OK), "manifest", rep.ManifestCheck.Message)
	}
	fmt.Fprintf(c.stdout, "%s %-14s %s\n", tag(rep.QuadletCheck.OK), "quadlet", rep.QuadletCheck.Message)
	for _, u := range rep.Units {
		fmt.Fprintf(c.stdout, "%s %-14s %s (%s/%s, result=%s, exit=%d, restarts=%d)\n",
			unitTag(u), "unit:"+u.Role, u.Unit, u.ActiveState, u.SubState, u.Result, u.ExecMainStatus, u.NRestarts)
	}
	for _, v := range rep.Volumes {
		fmt.Fprintf(c.stdout, "%s %-14s %s -> %s (actual=%s expected=%s)\n",
			tag(v.OK), "volume", v.Name, v.Target, v.ActualOwner, v.ExpectedOwner)
		if v.Hint != "" {
			fmt.Fprintf(c.stdout, "       hint: %s\n", v.Hint)
		}
	}
	fmt.Fprintf(c.stdout, "%s %-14s %s (%s)\n", tag(rep.Loopback.OK), "loopback", rep.Loopback.Message, rep.Loopback.URL)
	fmt.Fprintf(c.stdout, "%s %-14s %s\n", tag(rep.Traefik.OK), "traefik", rep.Traefik.Message)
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
