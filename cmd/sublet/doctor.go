package main

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"

	"github.com/benalbrecht/sublet/internal/doctor"
	"github.com/benalbrecht/sublet/internal/sshclient"
)

func (c *cli) runDoctor(ctx context.Context, args []string) error {
	fs := c.newFlagSet("doctor")
	baseDir := fs.String("dir", c.defaultBaseDir(), "sublet state directory")
	asJSON := fs.Bool("json", false, "emit preflight report as JSON")
	probe := fs.Bool("probe", false, "run live synthetic probes (linger bus, podman unshare, quadlet dryrun, Traefik API, egress block)")
	scope := fs.String("scope", "all", "check scope: all, runtime, or builder")
	fix := fs.Bool("fix", false, "run safe idempotent host repairs (requires root)")
	dryRun := fs.Bool("dry-run", false, "preview --fix actions without modifying the host")
	host := fs.String("host", "", "run client-side SSH/rsync + remote host doctor preflight against <host>")
	port := fs.Int("port", 0, "optional SSH port when using --host")
	if err := fs.Parse(args); err != nil {
		return err
	}
	switch *scope {
	case "", "all", "runtime", "builder":
	default:
		return fmt.Errorf("invalid --scope %q (must be all, runtime, or builder)", *scope)
	}

	if *fix {
		if *host != "" {
			return fmt.Errorf("--fix cannot be combined with --host; run `sudo sublet doctor --fix` directly on the target host")
		}
		return c.runDoctorFix(ctx, *baseDir, *dryRun, *asJSON)
	}

	var rep doctor.Report
	if *host != "" {
		rep = c.runDoctorRemote(ctx, *host, *port, *baseDir, *probe)
	} else {
		rep = c.doctorRunner(ctx, *baseDir, *probe, *scope)
	}

	if err := c.printDoctorReport(rep, *asJSON); err != nil {
		return err
	}
	if !rep.OK() {
		return fmt.Errorf("host preflight failed")
	}
	return nil
}

func (c *cli) printDoctorReport(rep doctor.Report, asJSON bool) error {
	if asJSON {
		out, err := json.Marshal(rep)
		if err != nil {
			return err
		}
		fmt.Fprintln(c.stdout, string(out))
		return nil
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
		return err
	}
	if asJSON {
		out, mErr := json.Marshal(rep)
		if mErr != nil {
			return mErr
		}
		fmt.Fprintln(c.stdout, string(out))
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

func (c *cli) runDoctorRemote(ctx context.Context, host string, port int, baseDir string, probe bool) doctor.Report {
	ssh := c.sshFactory(port)
	var checks []doctor.CheckResult

	bldTarget, bldErr := sshclient.Target("sublet-builder", host)
	rtTarget, rtErr := sshclient.Target("sublet-runtime", host)
	if bldErr != nil || rtErr != nil {
		return doctor.Report{Checks: []doctor.CheckResult{{
			Name:    "ssh-host",
			Status:  doctor.StatusFail,
			Message: fmt.Sprintf("invalid host %q: %v", host, errors.Join(bldErr, rtErr)),
		}}}
	}

	bldChk, bldVer := checkRemoteSSHAccount(ctx, ssh, "ssh-builder", bldTarget)
	rtChk, rtVer := checkRemoteSSHAccount(ctx, ssh, "ssh-runtime", rtTarget)
	checks = append(checks, bldChk, rtChk)
	if bldVer != "" || rtVer != "" {
		checks = append(checks, checkRemoteVersionParity(bldVer, rtVer))
	}

	if rtChk.Status == doctor.StatusOK {
		checks = append(checks, runRemoteScopedDoctor(ctx, ssh, rtTarget, baseDir, "runtime", probe)...)
	}
	if probe && bldChk.Status == doctor.StatusOK {
		checks = append(checks, runRemoteScopedDoctor(ctx, ssh, bldTarget, baseDir, "builder", true)...)
	}
	return doctor.Report{Checks: checks}
}

func runRemoteScopedDoctor(ctx context.Context, ssh sshRunner, target, baseDir, scope string, probe bool) []doctor.CheckResult {
	remoteArgs := []string{"sublet", "doctor", "--dir", baseDir, "--scope", scope, "--json"}
	if probe {
		remoteArgs = append(remoteArgs, "--probe")
	}
	res, runErr := ssh.Run(ctx, target, nil, remoteArgs...)
	var remoteRep doctor.Report
	if strings.TrimSpace(res.Stdout) != "" && json.Unmarshal([]byte(res.Stdout), &remoteRep) == nil {
		return remoteRep.Checks
	}
	if runErr != nil {
		return []doctor.CheckResult{{
			Name:    "remote-doctor-" + scope,
			Status:  doctor.StatusFail,
			Message: fmt.Sprintf("remote sublet doctor (%s) failed on %s: %v", scope, target, runErr),
		}}
	}
	return nil
}

func checkRemoteSSHAccount(ctx context.Context, ssh sshRunner, name, target string) (doctor.CheckResult, string) {
	verRes, err := ssh.Run(ctx, target, nil, "sublet", "version")
	if err != nil {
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

// runInternalEgressProbe delegates to doctor.ProbeEgressBlocked so root `doctor --probe`
// (via runuser) and direct unprivileged `doctor --probe` share one single implementation.
func (c *cli) runInternalEgressProbe(ctx context.Context, args []string) error {
	fs := c.newFlagSet("_egress-probe")
	target := fs.String("target", doctor.DefaultEgressProbeTarget, "blocked link-local UDP address to probe")
	if err := fs.Parse(args); err != nil {
		return err
	}
	return doctor.ProbeEgressBlocked(ctx, *target)
}
