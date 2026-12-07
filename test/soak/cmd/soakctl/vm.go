package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

func sshBatchArgs(target string, remoteArgs ...string) []string {
	args := []string{"-o", "BatchMode=yes", "-o", "ConnectTimeout=5", target}
	return append(args, remoteArgs...)
}

func sshRunOutput(ctx context.Context, target string, remoteArgs ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "ssh", sshBatchArgs(target, remoteArgs...)...) // #nosec G204 -- ssh to configured soak VM
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func sshInteractive(ctx context.Context, target string, remoteArgs ...string) error {
	args := append([]string{target}, remoteArgs...)
	cmd := exec.CommandContext(ctx, "ssh", args...) // #nosec G204 -- ssh to configured soak VM
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

func isUnitActive(ctx context.Context, target, unit string) (bool, error) {
	cmd := exec.CommandContext(ctx, "ssh", sshBatchArgs(target, "systemctl", "is-active", "--quiet", unit+".service")...) // #nosec G204 -- ssh to configured soak VM
	err := cmd.Run()
	if err == nil {
		return true, nil
	}
	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok && exitErr.ExitCode() != 255 {
		return false, nil
	}
	return false, err
}

func resolveRemoteHost(ctx context.Context, cfg soakConfig) string {
	if cfg.Host != "" {
		return cfg.Host
	}
	if out, err := sshRunOutput(ctx, cfg.VM, "hostname", "-s"); err == nil && out != "" {
		return out
	}
	if _, after, ok := strings.Cut(cfg.VM, "@"); ok {
		return after
	}
	return cfg.VM
}

func resolveGitSHA(ctx context.Context) string {
	out, err := exec.CommandContext(ctx, "git", "rev-parse", "--short", "HEAD").Output()
	if err != nil {
		return "unknown"
	}
	return cmp.Or(strings.TrimSpace(string(out)), "unknown")
}

func vmGuard(ctx context.Context, cfg soakConfig) error {
	active, err := isUnitActive(ctx, cfg.VM, cfg.Unit)
	if err != nil {
		return fmt.Errorf("check %s.service on %s: %w", cfg.Unit, cfg.VM, err)
	}
	if active {
		return fmt.Errorf("%s.service is currently active on %s (wait for it to finish, check 'make vm-soak-status', or stop it with 'make vm-soak-stop')", cfg.Unit, cfg.VM)
	}
	return nil
}

func vmStart(ctx context.Context, cfg soakConfig) error {
	if err := cfg.applyProfileDefaults(); err != nil {
		return err
	}
	if err := vmGuard(ctx, cfg); err != nil {
		return err
	}
	goTimeout, hardTimeout, err := cfg.computeTimeouts()
	if err != nil {
		return err
	}
	gitSHA := resolveGitSHA(ctx)

	fmt.Printf("Syncing repository to %s:%s/ ...\n", cfg.VM, cfg.VMSoakDir)
	if err := rsyncRepoToVM(ctx, cfg); err != nil {
		return err
	}

	// Build soakctl on the VM and launch it via systemd-run.
	remoteScript := buildRemoteStartScript(cfg, gitSHA, goTimeout, hardTimeout)
	cmd := exec.CommandContext(ctx, "ssh", cfg.VM, "bash", "-s") // #nosec G204 -- ssh to configured soak VM
	cmd.Stdin = strings.NewReader(remoteScript)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func buildRemoteStartScript(cfg soakConfig, gitSHA string, goTimeout, hardTimeout time.Duration) string {
	var b strings.Builder
	b.WriteString("set -euo pipefail\n")
	fmt.Fprintf(&b, "vm_soak_dir=%s\n", shellQuote(cfg.VMSoakDir))
	fmt.Fprintf(&b, "soak_unit=%s\n", shellQuote(cfg.Unit))
	fmt.Fprintf(&b, "soak_host_override=%s\n", shellQuote(cfg.Host))
	fmt.Fprintf(&b, "soak_profile=%s\n", shellQuote(cfg.Profile))
	fmt.Fprintf(&b, "soak_loop=%s\n", shellQuote(boolToFlag(cfg.Loop)))
	fmt.Fprintf(&b, "soak_on_fail=%s\n", shellQuote(cfg.OnFail))
	fmt.Fprintf(&b, "soak_max_consecutive_fails=%d\n", cfg.MaxConsecutiveFail)
	fmt.Fprintf(&b, "soak_max_disk_pct=%d\n", cfg.MaxDiskPct)
	fmt.Fprintf(&b, "git_sha=%s\n", shellQuote(gitSHA))
	fmt.Fprintf(&b, "soak_duration=%s\n", shellQuote(cfg.Duration))
	fmt.Fprintf(&b, "soak_hegel_duration=%s\n", shellQuote(cfg.HegelDuration))
	fmt.Fprintf(&b, "soak_scale_duration=%s\n", shellQuote(cfg.ScaleDuration))
	fmt.Fprintf(&b, "soak_hegel_cases=%d\n", cfg.HegelCases)
	fmt.Fprintf(&b, "soak_hegel_steps=%d\n", cfg.HegelSteps)
	fmt.Fprintf(&b, "soak_scale_apps=%d\n", cfg.ScaleApps)
	fmt.Fprintf(&b, "soak_seed=%s\n", shellQuote(cfg.Seed))
	fmt.Fprintf(&b, "go_timeout=%s\n", shellQuote(fmt.Sprintf("%ds", int(goTimeout.Seconds()))))
	fmt.Fprintf(&b, "slice_hard_timeout=%d\n", int(hardTimeout.Seconds()))
	fmt.Fprintf(&b, "soak_run=%s\n", shellQuote(cfg.Run))
	fmt.Fprintf(&b, "soak_async_nemesis_interval=%s\n", shellQuote(cfg.AsyncNemesisInterval))
	fmt.Fprintf(&b, "soak_keep_events=%s\n", shellQuote(boolToFlag(cfg.KeepEvents)))

	b.WriteString(`
soak_user="$(id -un)"
host_short="${soak_host_override:-$(hostname -s)}"
soak_dir="${vm_soak_dir/#\~/$HOME}"
soak_dir="$(cd "$soak_dir" && pwd)"
mkdir -p "${soak_dir}/.soak/logs"

export PATH="/usr/local/go/bin:/home/${soak_user}/go/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
soakctl_bin="${soak_dir}/.soak/soakctl"
(cd "$soak_dir" && go build -o "${soakctl_bin}.tmp" ./test/soak/cmd/soakctl && mv -f "${soakctl_bin}.tmp" "$soakctl_bin")

sudo systemctl reset-failed "${soak_unit}.service" 2>/dev/null || true

# Order sublet-soak.service after Sublet services and the runtime user manager so host
# shutdown/reboot stops and drains sublet-soak.service BEFORE tearing down Traefik, stats,
# egress, nftables, or user@<runtime-uid>.service. (After= is ordering-only, so nemesis
# restarts of those units during soak do not stop sublet-soak.service.)
after_units="sublet-traefik.service sublet-stats.service sublet-egress.service sublet-nftables.service"
if runtime_uid="$(id -u sublet-runtime 2>/dev/null)" && [[ -n "$runtime_uid" ]]; then
	after_units="${after_units} user@${runtime_uid}.service"
fi

systemd_args=(
	--unit="$soak_unit"
	--description="Sublet soak (profile=${soak_profile} loop=${soak_loop} sha=${git_sha})"
	--property="User=${soak_user}"
	--property="WorkingDirectory=${soak_dir}"
	--property="After=${after_units}"
	--property="TimeoutStopSec=270s"
	--property="KillMode=mixed"
	--setenv="PATH=${PATH}"
	--setenv="SOAK_UNIT=${soak_unit}"
	--setenv="SOAK_DIR_ABS=${soak_dir}"
	--setenv="SOAK_HOST=${host_short}"
	--setenv="SOAK_PROFILE=${soak_profile}"
	--setenv="SOAK_LOOP=${soak_loop}"
	--setenv="SOAK_ON_FAIL=${soak_on_fail}"
	--setenv="SOAK_MAX_CONSECUTIVE_FAILS=${soak_max_consecutive_fails}"
	--setenv="SOAK_MAX_DISK_PCT=${soak_max_disk_pct}"
	--setenv="SOAK_GIT_SHA=${git_sha}"
	--setenv="SOAK_SEED=${soak_seed}"
	--setenv="SOAK_DURATION=${soak_duration}"
	--setenv="SOAK_HEGEL_DURATION=${soak_hegel_duration}"
	--setenv="SOAK_SCALE_DURATION=${soak_scale_duration}"
	--setenv="SOAK_HEGEL_CASES=${soak_hegel_cases}"
	--setenv="SOAK_HEGEL_STEPS=${soak_hegel_steps}"
	--setenv="SOAK_SCALE_APPS=${soak_scale_apps}"
	--setenv="SOAK_TIMEOUT=${go_timeout}"
	--setenv="SOAK_SLICE_HARD_TIMEOUT=${slice_hard_timeout}"
	--setenv="SOAK_RUN=${soak_run}"
	--setenv="SOAK_ASYNC_NEMESIS_INTERVAL=${soak_async_nemesis_interval}"
	--setenv="SOAK_KEEP_EVENTS=${soak_keep_events}"
)
if [[ "$soak_loop" != "1" ]]; then
	systemd_args+=(--property="RuntimeMaxSec=${slice_hard_timeout}s")
fi

sudo systemd-run "${systemd_args[@]}" "$soakctl_bin" run-loop

echo "Started ${soak_unit}.service on ${host_short}:"
echo "  WorkingDirectory: ${soak_dir}"
echo "  Profile / Loop:   ${soak_profile} (loop=${soak_loop}, on_fail=${soak_on_fail}, max_disk=${soak_max_disk_pct}%)"
echo "  SOAK_DURATION:    ${soak_duration} (hegel=${soak_hegel_duration:-cases:${soak_hegel_cases}x${soak_hegel_steps}}, scale=${soak_scale_duration:-once}x${soak_scale_apps}, run=${soak_run:-all})"
echo "  Slice timeout:    go test=${go_timeout}, hard=${slice_hard_timeout}s"
echo "Next steps: make vm-soak-status | make vm-soak-logs | make vm-soak-stop | make vm-soak-collect"
`)
	return b.String()
}

func vmStatus(ctx context.Context, cfg soakConfig) error {
	script := fmt.Sprintf(`set -euo pipefail
soak_dir=%s
soak_dir="${soak_dir/#\~/$HOME}"
soak_unit=%s
echo "=== systemd unit: ${soak_unit}.service on $(hostname -s) ==="
systemctl show "${soak_unit}.service" \
	-p LoadState -p ActiveState -p SubState -p Result \
	-p ExecMainStatus -p ExecMainStartTimestamp -p ExecMainExitTimestamp || true
echo ""
echo "=== disk headroom ==="
df -h / | awk 'NR==1 || NR==2 {print}'
if [[ -f "${soak_dir}/.soak/last-run.env" ]]; then
	echo ""
	echo "=== last run metadata ==="
	cat "${soak_dir}/.soak/last-run.env"
	log_rel="$(grep '^LOG_REL=' "${soak_dir}/.soak/last-run.env" | cut -d= -f2- || true)"
	if [[ -n "$log_rel" && -f "${soak_dir}/${log_rel}" ]]; then
		echo ""
		echo "=== tail -n 25 ${log_rel} ==="
		tail -n 25 "${soak_dir}/${log_rel}"
	fi
fi
`, shellQuote(cfg.VMSoakDir), shellQuote(cfg.Unit))

	cmd := exec.CommandContext(ctx, "ssh", cfg.VM, "bash", "-s") // #nosec G204 -- ssh to configured soak VM
	cmd.Stdin = strings.NewReader(script)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

func vmLogs(ctx context.Context, cfg soakConfig) error {
	return sshInteractive(ctx, cfg.VM, "journalctl", "-u", cfg.Unit+".service", "-n", "100", "-f")
}

func buildRemoteStopScript(cfg soakConfig, waitTimeout time.Duration) string {
	waitSecs := max(int(waitTimeout.Seconds()), 1)
	return fmt.Sprintf(`set -euo pipefail
soak_dir=%s
soak_dir="${soak_dir/#\~/$HOME}"
soak_unit=%s
wait_secs=%d

state="$(systemctl is-active "${soak_unit}.service" 2>/dev/null || true)"
if [[ "$state" == "inactive" || "$state" == "failed" || "$state" == "unknown" || -z "$state" ]]; then
	exit 0
fi

# When the running soakctl advertises DRAIN_SIGNAL=USR1, trigger graceful drain via
# SIGUSR1 before falling back to systemctl stop. This avoids holding an active systemd
# stop job on sublet-soak.service during the drain window, which would otherwise deadlock
# with After= ordering if the draining slice runs systemctl restart on user@<uid>.service
# or another After= Sublet unit.
if [[ "$state" == "active" ]] && grep -qx 'DRAIN_SIGNAL=USR1' "${soak_dir}/.soak/last-run.env" 2>/dev/null; then
	sudo systemctl kill --kill-who=main --signal=SIGUSR1 "${soak_unit}.service" 2>/dev/null || true
	deadline=$((SECONDS + wait_secs))
	while (( SECONDS < deadline )); do
		cur="$(systemctl is-active "${soak_unit}.service" 2>/dev/null || true)"
		if [[ "$cur" != "active" && "$cur" != "reloading" ]]; then
			break
		fi
		sleep 1
	done
fi

cur="$(systemctl is-active "${soak_unit}.service" 2>/dev/null || true)"
if [[ "$cur" == "active" || "$cur" == "activating" || "$cur" == "reloading" || "$cur" == "deactivating" ]]; then
	sudo systemctl stop "${soak_unit}.service"
fi
`, shellQuote(cfg.VMSoakDir), shellQuote(cfg.Unit), waitSecs)
}

func vmStop(ctx context.Context, cfg soakConfig) error {
	script := buildRemoteStopScript(cfg, defaultDrainTimeout+30*time.Second)
	cmd := exec.CommandContext(ctx, "ssh", cfg.VM, "bash", "-s") // #nosec G204 -- ssh to configured soak VM
	cmd.Stdin = strings.NewReader(script)
	rawOut, err := cmd.CombinedOutput()
	out := strings.TrimSpace(string(rawOut))
	if err != nil {
		if out != "" {
			return fmt.Errorf("stop %s.service on %s: %w (%s)", cfg.Unit, cfg.VM, err, out)
		}
		return fmt.Errorf("stop %s.service on %s: %w", cfg.Unit, cfg.VM, err)
	}
	fmt.Printf("Stopped %s.service on %s. Run 'make vm-soak-collect' to sync logs/results.\n", cfg.Unit, cfg.VM)
	return nil
}

func syncSoakArtifacts(ctx context.Context, cfg soakConfig, clearAfter bool) (string, error) {
	hostShort := resolveRemoteHost(ctx, cfg)
	hostDir := filepath.Join(".soak", "hosts", hostShort)
	if err := os.MkdirAll(hostDir, 0o750); err != nil {
		return hostShort, err
	}

	// Probe remote .soak state in one SSH round-trip so we distinguish missing files from SSH errors.
	probeScript := fmt.Sprintf(`set -euo pipefail
d=%s; d="${d/#\~/$HOME}"
printf 'dir=%%d\nhist=%%d\nenv=%%d\n' "$(test -d "$d/.soak" && echo 1 || echo 0)" "$(test -f "$d/.soak/history.jsonl" && echo 1 || echo 0)" "$(test -f "$d/.soak/last-run.env" && echo 1 || echo 0)"
`, shellQuote(cfg.VMSoakDir))
	probeOut, err := sshRunOutput(ctx, cfg.VM, "bash", "-c", shellQuote(probeScript))
	if err != nil {
		return hostShort, fmt.Errorf("probe %s:%s/.soak: %w (%s)", cfg.VM, cfg.VMSoakDir, err, probeOut)
	}
	probe := parseLastRunEnv([]byte(probeOut))
	if probe["dir"] != "1" {
		return hostShort, nil
	}

	if probe["env"] == "1" {
		if out, err := exec.CommandContext(ctx, "rsync", "-az", // #nosec G204 -- rsync from configured soak VM
			cfg.VM+":"+cfg.VMSoakDir+"/.soak/last-run.env",
			filepath.Join(hostDir, "last-run.env"),
		).CombinedOutput(); err != nil {
			return hostShort, fmt.Errorf("rsync last-run.env from %s: %w (%s)", cfg.VM, err, strings.TrimSpace(string(out)))
		}
	}

	if out, err := exec.CommandContext(ctx, "rsync", "-az", // #nosec G204 -- rsync from configured soak VM
		"--exclude", "history.jsonl",
		"--exclude", "last-run.env",
		"--exclude", "last-run.env.tmp*",
		"--exclude", "drain",
		"--exclude", "drain.tmp*",
		"--exclude", "run-loop.sh",
		"--exclude", "soakctl",
		"--exclude", "soakctl.tmp",
		"--exclude", "hosts/",
		cfg.VM+":"+cfg.VMSoakDir+"/.soak/", ".soak/",
	).CombinedOutput(); err != nil {
		return hostShort, fmt.Errorf("rsync .soak/ from %s: %w (%s)", cfg.VM, err, strings.TrimSpace(string(out)))
	}

	if probe["hist"] == "1" {
		tmpHist := filepath.Join(".soak", fmt.Sprintf(".history.%s.%d.jsonl", hostShort, os.Getpid()))
		defer func() { _ = os.Remove(tmpHist) }()
		if out, err := exec.CommandContext(ctx, "rsync", "-az", // #nosec G204 -- rsync from configured soak VM
			cfg.VM+":"+cfg.VMSoakDir+"/.soak/history.jsonl", tmpHist,
		).CombinedOutput(); err != nil {
			return hostShort, fmt.Errorf("rsync history.jsonl from %s: %w (%s)", cfg.VM, err, strings.TrimSpace(string(out)))
		}
		if err := mergeHistoryFile(filepath.Join(".soak", "history.jsonl"), tmpHist); err != nil {
			return hostShort, fmt.Errorf("merge history.jsonl from %s: %w", cfg.VM, err)
		}
	}

	if clearAfter && !cfg.KeepRemote {
		if err := invokeRemoteClear(ctx, cfg); err != nil {
			return hostShort, fmt.Errorf("clear remote artifacts on %s: %w", cfg.VM, err)
		}
	}
	return hostShort, nil
}

func buildLocalWhitelist() (clearWhitelist, error) {
	var wl clearWhitelist
	if entries, err := os.ReadDir(filepath.Join(".soak", "logs")); err == nil {
		for _, e := range entries {
			if !e.IsDir() && isSafeBasename(e.Name()) {
				wl.Logs = append(wl.Logs, e.Name())
			}
		}
	} else if !os.IsNotExist(err) {
		return wl, err
	}
	if entries, err := os.ReadDir(filepath.Join(".soak", "runs")); err == nil {
		for _, e := range entries {
			if e.IsDir() && isSafeBasename(e.Name()) {
				wl.Runs = append(wl.Runs, e.Name())
			}
		}
	} else if !os.IsNotExist(err) {
		return wl, err
	}
	return wl, nil
}

func invokeRemoteClear(ctx context.Context, cfg soakConfig) error {
	wl, err := buildLocalWhitelist()
	if err != nil {
		return err
	}
	if len(wl.Logs) == 0 && len(wl.Runs) == 0 {
		return nil
	}
	payload, err := json.Marshal(wl)
	if err != nil {
		return err
	}

	remoteCmd := fmt.Sprintf(`set -euo pipefail
d=%s; d="${d/#\~/$HOME}"
if [[ -x "$d/.soak/soakctl" ]]; then
	exec "$d/.soak/soakctl" remote-clear --dir "$d" --unit %s
fi
export PATH="/usr/local/go/bin:$HOME/go/bin:$PATH"
cd "$d"
exec go run ./test/soak/cmd/soakctl remote-clear --dir "$d" --unit %s
`, shellQuote(cfg.VMSoakDir), shellQuote(cfg.Unit), shellQuote(cfg.Unit))

	cmd := exec.CommandContext(ctx, "ssh", sshBatchArgs(cfg.VM, "bash", "-c", shellQuote(remoteCmd))...) // #nosec G204 -- ssh to configured soak VM
	cmd.Stdin = bytes.NewReader(payload)
	out, err := cmd.CombinedOutput()
	if s := strings.TrimSpace(string(out)); s != "" {
		fmt.Println(s)
	}
	return err
}

func rsyncRepoToVM(ctx context.Context, cfg soakConfig) error {
	rsyncCmd := exec.CommandContext(ctx, "rsync", "-az", "--delete", // #nosec G204 -- rsync to configured soak VM
		"--exclude", ".git",
		"--exclude", ".soak/",
		"--exclude", "local/",
		"--exclude", "bin/",
		"--exclude", "dist/",
		"./", cfg.VM+":"+cfg.VMSoakDir+"/",
	)
	rsyncCmd.Stdout = os.Stdout
	rsyncCmd.Stderr = os.Stderr
	if err := rsyncCmd.Run(); err != nil {
		return fmt.Errorf("rsync to %s failed: %w", cfg.VM, err)
	}
	return nil
}

func vmRebootTest(ctx context.Context, cfg soakConfig) error {
	if err := vmGuard(ctx, cfg); err != nil {
		return err
	}
	fmt.Printf("Syncing repository to %s:%s/ ...\n", cfg.VM, cfg.VMSoakDir)
	if err := rsyncRepoToVM(ctx, cfg); err != nil {
		return err
	}

	oldBootID, err := sshRunOutput(ctx, cfg.VM, "cat", "/proc/sys/kernel/random/boot_id")
	if err != nil || oldBootID == "" {
		return fmt.Errorf("read pre-reboot boot_id on %s: %w", cfg.VM, err)
	}

	fmt.Printf("=== [reboot-test] running TestSoakRebootPrep on %s (boot_id=%s) ===\n", cfg.VM, oldBootID)
	if err := runRemoteRebootGoTest(ctx, cfg, "^TestSoakRebootPrep$"); err != nil {
		return fmt.Errorf("TestSoakRebootPrep failed: %w", err)
	}

	fmt.Printf("=== [reboot-test] rebooting %s ===\n", cfg.VM)
	_, _ = sshRunOutput(ctx, cfg.VM, "sudo", "reboot")

	newBootID, err := waitForVMReboot(ctx, cfg.VM, oldBootID, 180*time.Second)
	if err != nil {
		return err
	}
	fmt.Printf("=== [reboot-test] %s back online (new boot_id=%s); running TestSoakRebootVerify ===\n", cfg.VM, newBootID)
	return runRemoteRebootGoTest(ctx, cfg, "^TestSoakRebootVerify$")
}

func runRemoteRebootGoTest(ctx context.Context, cfg soakConfig, runPattern string) error {
	script := fmt.Sprintf(`set -euo pipefail
export PATH="/usr/local/go/bin:$HOME/go/bin:$PATH"
d=%s; d="${d/#\~/$HOME}"
cd "$d"
SOAK_REBOOT_TEST=1 go test -count=1 -v -race -timeout=10m -tags=podman,soak -run %s ./test/soak/...
`, shellQuote(cfg.VMSoakDir), shellQuote(runPattern))
	cmd := exec.CommandContext(ctx, "ssh", cfg.VM, "bash", "-s") // #nosec G204 -- ssh to configured soak VM
	cmd.Stdin = strings.NewReader(script)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

func waitForVMReboot(ctx context.Context, target, oldBootID string, timeout time.Duration) (string, error) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(3 * time.Second):
		}
		bootID, err := sshRunOutput(ctx, target, "cat", "/proc/sys/kernel/random/boot_id")
		if err != nil || bootID == "" || bootID == oldBootID {
			continue
		}
		sysState, _ := sshRunOutput(ctx, target, "systemctl", "is-system-running")
		if sysState == "running" || sysState == "degraded" {
			return bootID, nil
		}
	}
	return "", fmt.Errorf("timed out after %s waiting for %s to reboot (old boot_id=%s)", timeout, target, oldBootID)
}

func vmCollect(ctx context.Context, cfg soakConfig) error {
	hostShort, err := syncSoakArtifacts(ctx, cfg, true)
	if err != nil {
		return err
	}

	propsOut, _ := sshRunOutput(ctx, cfg.VM, "systemctl", "show",
		"-p", "ActiveState", "-p", "Result", "-p", "ExecMainStatus",
		cfg.Unit+".service")
	props := parseLastRunEnv([]byte(propsOut))
	active := cmp.Or(props["ActiveState"], "unknown")
	result := cmp.Or(props["Result"], "unknown")
	status := cmp.Or(props["ExecMainStatus"], "unknown")

	fmt.Printf("Collected %s:%s/.soak/ -> .soak/ (host=%s)\n", cfg.VM, cfg.VMSoakDir, hostShort)
	fmt.Printf("Unit %s.service: ActiveState=%s Result=%s ExecMainStatus=%s\n", cfg.Unit, active, result, status)
	if active == "active" || active == "activating" {
		fmt.Printf("Note: soak is still running on %s (active slice log/bundles preserved on VM).\n", cfg.VM)
	}
	if envMap, err := readLastRunEnvMap(filepath.Join(".soak", "hosts", hostShort, "last-run.env")); err == nil {
		if logRel := envMap["LOG_REL"]; logRel != "" {
			localLog := filepath.Join(".soak", strings.TrimPrefix(logRel, ".soak/"))
			if _, statErr := os.Stat(localLog); statErr == nil {
				fmt.Printf("Latest log: %s\n", logRel)
			}
		}
	}
	histPath := filepath.Join(".soak", "history.jsonl")
	if !cfg.SkipStats {
		if _, statErr := os.Stat(histPath); statErr == nil {
			fmt.Println()
			return printStats(os.Stdout, histPath)
		}
	}
	return nil
}
