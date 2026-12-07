package main

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"

	"github.com/benalbrecht/sublet/internal/clientcfg"
	"github.com/benalbrecht/sublet/internal/doctor"
	"github.com/benalbrecht/sublet/internal/sshclient"
)

type doctorCmd struct {
	Dir    string `name:"dir" default:"${default_dir}" help:"Sublet state directory."`
	JSON   bool   `name:"json" help:"Emit preflight report as JSON."`
	Probe  bool   `name:"probe" help:"Run live synthetic probes (linger bus, podman unshare, quadlet dryrun, Traefik API, egress block)."`
	Scope  string `name:"scope" default:"all" help:"Check scope: all, runtime, or builder."`
	Fix    bool   `name:"fix" help:"Run safe idempotent host repairs (requires root)."`
	DryRun bool   `name:"dry-run" help:"Preview --fix actions without modifying the host."`
}

func (cmd *doctorCmd) Execute(ctx context.Context, c *cli) error {
	fail := func(err error) error {
		if cmd.JSON {
			return writeJSONError(c, err)
		}
		return err
	}
	switch cmd.Scope {
	case "", "all", "runtime", "builder":
	default:
		return fail(fmt.Errorf("invalid --scope %q (must be all, runtime, or builder)", cmd.Scope))
	}

	if cmd.Fix {
		if c.remoteTarget.Remote {
			return fail(fmt.Errorf("--fix cannot be combined with --host; run `sudo sublet doctor --fix` directly on the target host"))
		}
		return c.runDoctorFix(ctx, cmd.Dir, cmd.DryRun, cmd.JSON)
	}

	var rep doctor.Report
	if c.remoteTarget.Remote {
		rep = c.runDoctorRemote(ctx, c.remoteTarget, cmd.Dir, c.dirFlagSet, cmd.Probe)
	} else {
		rep = c.doctorRunner(ctx, cmd.Dir, cmd.Probe, cmd.Scope)
	}

	if err := c.printDoctorReport(rep, cmd.JSON); err != nil {
		return err
	}
	if !rep.OK() {
		return fmt.Errorf("host preflight failed")
	}
	return nil
}

func (c *cli) printDoctorReport(rep doctor.Report, asJSON bool) error {
	if asJSON {
		return writeJSONValue(c, rep)
	}
	for _, chk := range rep.Checks {
		tag := "[OK]  "
		switch chk.Status {
		case doctor.StatusOK:
			tag = "[OK]  "
		case doctor.StatusWarn:
			tag = "[WARN]"
		case doctor.StatusFail:
			tag = "[FAIL]"
		}
		fmt.Fprintf(c.stdout, "%s %-22s %s\n", tag, chk.Name, chk.Message)
		if chk.Hint != "" && chk.Status != doctor.StatusOK {
			fmt.Fprintf(c.stdout, "       hint: %s\n", chk.Hint)
		}
	}
	return nil
}

func (c *cli) runDoctorFix(ctx context.Context, baseDir string, dryRun, asJSON bool) error {
	rep, err := c.doctorFixer(ctx, baseDir, dryRun)
	if err != nil {
		if asJSON {
			return writeJSONError(c, err)
		}
		return err
	}
	if asJSON {
		if mErr := writeJSONValue(c, rep); mErr != nil {
			return mErr
		}
	} else {
		for _, act := range rep.Actions {
			fmt.Fprintf(c.stdout, "[%-7s] %-16s %s\n", strings.ToUpper(act.Status), act.Name, act.Detail)
		}
		for _, note := range rep.Notes {
			fmt.Fprintf(c.stdout, "note: %s\n", note)
		}
	}
	if !rep.OK() {
		return fmt.Errorf("one or more doctor --fix actions failed")
	}
	return nil
}

func (c *cli) runDoctorRemote(ctx context.Context, target clientcfg.ResolvedTarget, baseDir string, dirExplicit, probe bool) doctor.Report {
	ssh := c.sshFactory(target.Port)
	var checks []doctor.CheckResult

	bldTarget, bldErr := sshclient.Target(defaultBuilderUser, target.Address)
	rtTarget, rtErr := sshclient.Target(defaultRuntimeUser, target.Address)
	if bldErr != nil || rtErr != nil {
		return doctor.Report{Checks: []doctor.CheckResult{{
			Name:    "ssh-host",
			Status:  doctor.StatusFail,
			Message: fmt.Sprintf("invalid host %q: %v", target.Address, errors.Join(bldErr, rtErr)),
		}}}
	}

	bldChk, bldVer := checkRemoteSSHAccount(ctx, ssh, target, "ssh-builder", bldTarget)
	rtChk, rtVer := checkRemoteSSHAccount(ctx, ssh, target, "ssh-runtime", rtTarget)
	checks = append(checks, bldChk, rtChk)
	if bldVer != "" || rtVer != "" {
		checks = append(checks, checkRemoteVersionParity(bldVer, rtVer))
	}

	if rtChk.Status == doctor.StatusOK {
		checks = append(checks, runRemoteScopedDoctor(ctx, ssh, rtTarget, baseDir, dirExplicit, "runtime", probe)...)
	}
	if bldChk.Status == doctor.StatusOK {
		checks = append(checks, runRemoteScopedDoctor(ctx, ssh, bldTarget, baseDir, dirExplicit, "builder", probe)...)
	}
	return doctor.Report{Checks: checks}
}

func runRemoteScopedDoctor(ctx context.Context, ssh sshRunner, target, baseDir string, dirExplicit bool, scope string, probe bool) []doctor.CheckResult {
	remoteArgs := append(sshclient.ProtocolPrefix(cliProtocol), "sublet", "doctor", "--scope", scope, "--json")
	if dirExplicit {
		remoteArgs = append(remoteArgs, "--dir", baseDir)
	}
	if probe {
		remoteArgs = append(remoteArgs, "--probe")
	}
	res, runErr := ssh.Run(ctx, target, nil, remoteArgs...)
	trimmed := strings.TrimSpace(res.Stdout)
	if trimmed != "" {
		var remoteRep doctor.Report
		if err := json.Unmarshal([]byte(trimmed), &remoteRep); err == nil && len(remoteRep.Checks) > 0 {
			return remoteRep.Checks
		}
	}
	detail := "empty or unparseable JSON report (or 0 checks returned)"
	if runErr != nil {
		detail = runErr.Error()
	}
	return []doctor.CheckResult{{
		Name:    "remote-doctor-" + scope,
		Status:  doctor.StatusFail,
		Message: fmt.Sprintf("remote sublet doctor (%s) failed on %s: %s", scope, target, detail),
	}}
}

func checkRemoteSSHAccount(ctx context.Context, ssh sshRunner, resolved clientcfg.ResolvedTarget, name, target string) (doctor.CheckResult, string) {
	verArgs := append(sshclient.ProtocolPrefix(cliProtocol), "sublet", "--version")
	verRes, err := ssh.Run(ctx, target, nil, verArgs...)
	if err != nil {
		err = mapSSHError(err, resolved, target)
		return doctor.CheckResult{
			Name:    name,
			Status:  doctor.StatusFail,
			Message: fmt.Sprintf("passwordless SSH or `sublet` failed for %s: %v", target, err),
			Hint:    "verify SSH authorized_keys and sublet package installation for both sublet-builder and sublet-runtime",
		}, ""
	}
	if _, err := ssh.Run(ctx, target, nil, "rsync", "--version"); err != nil {
		return doctor.CheckResult{
			Name:    name,
			Status:  doctor.StatusFail,
			Message: fmt.Sprintf("rsync unavailable for %s: %v", target, err),
			Hint:    "install rsync on the remote host",
		}, strings.TrimSpace(verRes.Stdout)
	}
	ver := strings.TrimSpace(verRes.Stdout)
	return doctor.CheckResult{
		Name:    name,
		Status:  doctor.StatusOK,
		Message: fmt.Sprintf("%s reachable (%s, rsync ok)", target, ver),
	}, ver
}

func checkRemoteVersionParity(bldVer, rtVer string) doctor.CheckResult {
	localVer := "sublet " + version
	if bldVer != "" && rtVer != "" && bldVer != rtVer {
		return doctor.CheckResult{
			Name:    "version-parity",
			Status:  doctor.StatusWarn,
			Message: fmt.Sprintf("remote builder (%s) and runtime (%s) report different sublet versions", bldVer, rtVer),
		}
	}
	remoteVer := bldVer
	if remoteVer == "" {
		remoteVer = rtVer
	}
	if remoteVer != localVer {
		return doctor.CheckResult{
			Name:    "version-parity",
			Status:  doctor.StatusWarn,
			Message: fmt.Sprintf("local CLI (%s) differs from remote host (%s)", localVer, remoteVer),
			Hint:    "keep local and remote sublet versions aligned",
		}
	}
	return doctor.CheckResult{
		Name:    "version-parity",
		Status:  doctor.StatusOK,
		Message: fmt.Sprintf("local and remote versions match (%s)", localVer),
	}
}
