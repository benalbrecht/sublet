package main

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"strings"

	"github.com/benalbrecht/sublet/internal/diagnose"
	"github.com/benalbrecht/sublet/internal/sshclient"
	"github.com/benalbrecht/sublet/internal/validate"
)

type diagnoseCmd struct {
	Dir  string `name:"dir" default:"${default_dir}" help:"Sublet state directory."`
	JSON bool   `name:"json" help:"Emit diagnostic report as JSON."`
	Host string `name:"host" help:"Run remote diagnose against <host> via SSH."`
	Port int    `name:"port" default:"0" help:"Optional SSH port when using --host."`
	App  string `arg:"" name:"app" help:"App name."`
}

func (cmd *diagnoseCmd) Execute(ctx context.Context, c *cli) error {
	if err := validate.AppName(cmd.App); err != nil {
		return err
	}

	var rep *diagnose.Report
	if cmd.Host != "" {
		var err error
		rep, err = c.runDiagnoseRemote(ctx, cmd.Host, cmd.Port, cmd.Dir, cmd.App)
		if err != nil {
			return err
		}
	} else {
		eng, cleanup, err := c.openEngine(cmd.Dir)
		if err != nil {
			return err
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
		rep, err = diag.Run(ctx, cmd.App)
		if err != nil {
			return err
		}
	}

	if cmd.JSON {
		out, err := json.Marshal(rep)
		if err != nil {
			return err
		}
		fmt.Fprintln(c.stdout, string(out))
	} else {
		c.printDiagnoseReport(rep)
	}
	if !rep.OK {
		return fmt.Errorf("diagnostics detected unhealthy hop(s) for %q", cmd.App)
	}
	return nil
}

func (c *cli) runDiagnoseRemote(ctx context.Context, host string, port int, baseDir, app string) (*diagnose.Report, error) {
	target, err := sshclient.Target("sublet-runtime", host)
	if err != nil {
		return nil, err
	}
	ssh := c.sshFactory(port)
	res, runErr := ssh.Run(ctx, target, nil, "sublet", "diagnose", "--dir", baseDir, "--json", app)
	if strings.TrimSpace(res.Stdout) != "" {
		var rep diagnose.Report
		if json.Unmarshal([]byte(res.Stdout), &rep) == nil {
			return &rep, nil
		}
	}
	if runErr != nil {
		return nil, fmt.Errorf("remote diagnose %q on %s: %w", app, target, runErr)
	}
	return nil, fmt.Errorf("remote diagnose %q returned empty output", app)
}

func (c *cli) printDiagnoseReport(rep *diagnose.Report) {
	tag := func(ok bool) string {
		if ok {
			return "[OK]  "
		}
		return "[FAIL]"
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
			tag(u.OK), "unit:"+u.Role, u.Unit, u.ActiveState, u.SubState, u.Result, u.ExecMainStatus, u.NRestarts)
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
