package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

type fleetOptions struct {
	ConfPath string
	Host     string
	RollDebs bool
	Force    bool
}

func fleetOptionsFromEnv() fleetOptions {
	conf := cmp.Or(
		strings.TrimSpace(os.Getenv("FLEET_CONF")),
		strings.TrimSpace(os.Getenv("SUBLET_FLEET")),
		defaultFleetConf,
	)
	rollDebs := true
	if raw, ok := os.LookupEnv("ROLL_DEBS"); ok {
		rollDebs = strings.TrimSpace(raw) == "1"
	}
	return fleetOptions{
		ConfPath: conf,
		Host:     strings.TrimSpace(os.Getenv("FLEET_HOST")),
		RollDebs: rollDebs,
		Force:    strings.TrimSpace(os.Getenv("FORCE")) == "1",
	}
}

func fleetStatus(ctx context.Context, baseCfg soakConfig, opts fleetOptions) error {
	hosts, err := loadFleetConf(opts.ConfPath, opts.Host)
	if err != nil {
		return err
	}

	fmt.Printf("%-15s %-13s %-18s %-8s %-8s %-6s %-7s %-6s %s\n",
		"HOST", "OS", "STATE", "PROFILE", "SHA", "SLICE", "P/F", "DISK", "STOP_REASON")

	rows := make([]string, len(hosts))
	var wg sync.WaitGroup
	for i, h := range hosts {
		wg.Go(func() {
			rows[i] = queryHostStatusRow(ctx, h, baseCfg.VMSoakDir, baseCfg.Unit)
		})
	}
	wg.Wait()

	for _, row := range rows {
		fmt.Println(row)
	}
	return nil
}

func queryHostStatusRow(ctx context.Context, h fleetHostEntry, vmSoakDir, unit string) string {
	script := fmt.Sprintf(`set -euo pipefail
soak_dir=%s; soak_dir="${soak_dir/#\~/$HOME}"
unit=%s
active="$(systemctl show -p ActiveState --value "${unit}.service" 2>/dev/null || echo unknown)"
result="$(systemctl show -p Result --value "${unit}.service" 2>/dev/null || echo unknown)"
disk="$(df -P / | awk 'NR==2 {print $5}')"
os_id="$(. /etc/os-release 2>/dev/null && printf '%%s-%%s' "${ID:-?}" "${VERSION_ID:-?}" || echo '?')"
printf 'OS=%%s\nSTATE=%%s/%%s\nDISK=%%s\n' "$os_id" "$active" "$result" "$disk"
if [[ -f "${soak_dir}/.soak/last-run.env" ]]; then
	cat "${soak_dir}/.soak/last-run.env"
fi
`, shellQuote(vmSoakDir), shellQuote(unit))

	out, err := sshRunOutput(ctx, h.Target, "bash", "-c", shellQuote(script))
	if err != nil {
		return fmt.Sprintf("%-15s %-13s %-18s %-8s %-8s %-6s %-7s %-6s %s",
			h.Name, "unreachable", "ssh-error", h.Profile, "-", "-", "-", "-", "-")
	}
	m := parseLastRunEnv([]byte(out))
	prof := cmp.Or(m["PROFILE"], h.Profile)
	sha := cmp.Or(m["GIT_SHA"], "-")
	slice := cmp.Or(m["SLICE_NUM"], "-")
	pf := "-"
	if m["PASS_TOTAL"] != "" || m["FAIL_TOTAL"] != "" {
		pf = fmt.Sprintf("%s/%s", cmp.Or(m["PASS_TOTAL"], "0"), cmp.Or(m["FAIL_TOTAL"], "0"))
	}
	stopReason := cmp.Or(m["STOP_REASON"], "-")
	return fmt.Sprintf("%-15s %-13s %-18s %-8s %-8s %-6s %-7s %-6s %s",
		h.Name, cmp.Or(m["OS"], "?"), cmp.Or(m["STATE"], "unknown"),
		prof, sha, slice, pf, cmp.Or(m["DISK"], "?"), stopReason)
}

func fleetStart(ctx context.Context, baseCfg soakConfig, opts fleetOptions) error {
	hosts, err := loadFleetConf(opts.ConfPath, opts.Host)
	if err != nil {
		return err
	}
	_, hasLoop := os.LookupEnv("SOAK_LOOP")

	for _, h := range hosts {
		active, err := isUnitActive(ctx, h.Target, baseCfg.Unit)
		if err != nil {
			return fmt.Errorf("[%s] check active state: %w", h.Name, err)
		}
		if active {
			if opts.Force {
				fmt.Printf("=== [%s] stopping active soak (FORCE=1) ===\n", h.Name)
				stopCfg := baseCfg
				stopCfg.VM = h.Target
				if err := vmStop(ctx, stopCfg); err != nil {
					return err
				}
			} else {
				fmt.Printf("=== [%s] already active (skipping; pass FORCE=1 or use fleet-roll) ===\n", h.Name)
				continue
			}
		}

		fmt.Printf("=== [%s] starting loop (target=%s profile=%s) ===\n", h.Name, h.Target, h.Profile)
		hostCfg := baseCfg
		hostCfg.VM = h.Target
		hostCfg.Host = h.Name
		hostCfg.Profile = h.Profile
		if !hasLoop {
			hostCfg.Loop = true
		}
		if err := vmStart(ctx, hostCfg); err != nil {
			return fmt.Errorf("[%s] start failed: %w", h.Name, err)
		}
	}
	return nil
}

func fleetStop(ctx context.Context, baseCfg soakConfig, opts fleetOptions) error {
	hosts, err := loadFleetConf(opts.ConfPath, opts.Host)
	if err != nil {
		return err
	}

	errs := make([]error, len(hosts))
	var wg sync.WaitGroup
	for i, h := range hosts {
		fmt.Printf("=== [%s] stopping %s.service on %s ===\n", h.Name, baseCfg.Unit, h.Target)
		wg.Go(func() {
			cfg := baseCfg
			cfg.VM = h.Target
			errs[i] = vmStop(ctx, cfg)
		})
	}
	wg.Wait()
	return errors.Join(errs...)
}

func fleetRoll(ctx context.Context, baseCfg soakConfig, opts fleetOptions) error {
	hosts, err := loadFleetConf(opts.ConfPath, opts.Host)
	if err != nil {
		return err
	}
	_, hasLoop := os.LookupEnv("SOAK_LOOP")

	for _, h := range hosts {
		fmt.Println()
		fmt.Println("============================================================")
		fmt.Printf("Rolling [%s] (%s, profile=%s, debs=%s)\n", h.Name, h.Target, h.Profile, boolToFlag(opts.RollDebs))
		fmt.Println("============================================================")

		hostCfg := baseCfg
		hostCfg.VM = h.Target
		hostCfg.Host = h.Name
		hostCfg.Profile = h.Profile
		hostCfg.SkipStats = true
		if !hasLoop {
			hostCfg.Loop = true
		}

		active, err := isUnitActive(ctx, h.Target, hostCfg.Unit)
		if err != nil {
			return fmt.Errorf("[%s] check active state: %w", h.Name, err)
		}
		if active {
			if err := vmStop(ctx, hostCfg); err != nil {
				return err
			}
		}

		if err := vmCollect(ctx, hostCfg); err != nil {
			fmt.Fprintf(os.Stderr, "warning: [%s] pre-roll collect failed: %v\n", h.Name, err)
		}

		if opts.RollDebs {
			cmd := exec.CommandContext(ctx, "make", "--no-print-directory", "vm-install-all-debs", "SUBLET_VM="+h.Target) // #nosec G204 -- invokes repo Makefile target
			cmd.Stdout = os.Stdout
			cmd.Stderr = os.Stderr
			if err := cmd.Run(); err != nil {
				return fmt.Errorf("[%s] vm-install-all-debs failed: %w", h.Name, err)
			}
			// Package upgrades intentionally run reload-or-restart on sublet-egress.service
			// to avoid dropping in-flight connections; during a soak fleet roll (soak stopped),
			// restart it so the daemon picks up the newly installed /usr/bin/sublet binary.
			fmt.Printf("Restarting sublet-egress.service on %s...\n", h.Name)
			if err := sshInteractive(ctx, h.Target, "sudo systemctl restart sublet-egress.service"); err != nil {
				return fmt.Errorf("[%s] restart sublet-egress.service failed: %w", h.Name, err)
			}
		}

		fmt.Printf("Checking host health on %s...\n", h.Name)
		if err := sshInteractive(ctx, h.Target, "cd /tmp && sudo sublet doctor --probe"); err != nil {
			return fmt.Errorf("[%s] sublet doctor --probe failed: %w", h.Name, err)
		}

		if err := vmStart(ctx, hostCfg); err != nil {
			return fmt.Errorf("[%s] start failed: %w", h.Name, err)
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(3 * time.Second):
		}

		active, err = isUnitActive(ctx, h.Target, hostCfg.Unit)
		if err != nil || !active {
			fmt.Fprintf(os.Stderr, "error: %s.service failed to stay active on %s after roll; aborting fleet rollout!\n", hostCfg.Unit, h.Name)
			_ = vmStatus(ctx, hostCfg)
			return fmt.Errorf("[%s] %s.service did not stay active after roll", h.Name, hostCfg.Unit)
		}
		fmt.Printf("Roll OK on %s (%s.service active).\n", h.Name, hostCfg.Unit)
	}
	reportNewFailures(filepath.Join(".soak", "history.jsonl"), filepath.Join(".soak", ".seen_failures"))
	fmt.Println()
	return fleetStatus(ctx, baseCfg, opts)
}

func reportNewFailures(histPath, seenPath string) {
	if _, err := os.Stat(histPath); err != nil {
		return
	}
	newFails, err := detectNewFailures(histPath, seenPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: check new failures: %v\n", err)
		return
	}
	if len(newFails) == 0 {
		return
	}
	fmt.Println("\n!!! NEW SOAK FAILURES DETECTED SINCE LAST COLLECT !!!")
	for _, r := range newFails {
		fmt.Printf("  run_id=%s host=%s os=%s profile=%s sha=%s seed=%d failures=%d -> .soak/runs/%s/\n",
			r.RunID, cmp.Or(r.Host, "-"), cmp.Or(r.OS, "-"), cmp.Or(r.Profile, "-"),
			r.GitSHA, r.Seed, r.Failures, r.RunID)
	}
}

func fleetCollect(ctx context.Context, baseCfg soakConfig, opts fleetOptions) error {
	hosts, err := loadFleetConf(opts.ConfPath, opts.Host)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(".soak", 0o750); err != nil {
		return err
	}

	var failedHosts []string
	var collectErrs []error
	for _, h := range hosts {
		fmt.Printf("=== [%s] collecting from %s ===\n", h.Name, h.Target)
		hostCfg := baseCfg
		hostCfg.VM = h.Target
		hostCfg.Host = h.Name
		hostCfg.SkipStats = true
		if err := vmCollect(ctx, hostCfg); err != nil {
			fmt.Fprintf(os.Stderr, "error: [%s] collect failed: %v\n", h.Name, err)
			failedHosts = append(failedHosts, h.Name)
			collectErrs = append(collectErrs, fmt.Errorf("[%s]: %w", h.Name, err))
		}
	}

	histPath := filepath.Join(".soak", "history.jsonl")
	if _, err := os.Stat(histPath); err == nil {
		newFails, err := detectNewFailures(histPath, filepath.Join(".soak", ".seen_failures"))
		if err != nil {
			return err
		}
		if len(newFails) > 0 {
			fmt.Println("\n!!! NEW SOAK FAILURES DETECTED SINCE LAST COLLECT !!!")
			for _, r := range newFails {
				fmt.Printf("  run_id=%s host=%s os=%s profile=%s sha=%s seed=%d failures=%d -> .soak/runs/%s/\n",
					r.RunID, cmp.Or(r.Host, "-"), cmp.Or(r.OS, "-"), cmp.Or(r.Profile, "-"),
					r.GitSHA, r.Seed, r.Failures, r.RunID)
			}
		}
		fmt.Println()
		if err := printStats(os.Stdout, histPath); err != nil {
			return err
		}
	}

	if len(failedHosts) > 0 {
		return fmt.Errorf("collect failed on %d host(s) (%s): %w", len(failedHosts), strings.Join(failedHosts, ", "), errors.Join(collectErrs...))
	}
	return nil
}

func fleetDoctor(ctx context.Context, opts fleetOptions) error {
	hosts, err := loadFleetConf(opts.ConfPath, opts.Host)
	if err != nil {
		return err
	}

	type result struct {
		out string
		rc  int
	}
	results := make([]result, len(hosts))
	var wg sync.WaitGroup
	for i, h := range hosts {
		wg.Go(func() {
			out, err := sshRunOutput(ctx, h.Target, "cd /tmp && sudo sublet doctor --probe")
			rc := 0
			if err != nil {
				rc = 1
				if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
					rc = exitErr.ExitCode()
				}
			}
			results[i] = result{out: out, rc: rc}
		})
	}
	wg.Wait()

	var failed []string
	for i, h := range hosts {
		fmt.Printf("=== [%s] sublet doctor --probe (rc=%d) ===\n", h.Name, results[i].rc)
		if results[i].out != "" {
			fmt.Println(results[i].out)
		}
		if results[i].rc != 0 {
			failed = append(failed, h.Name)
		}
	}
	if len(failed) > 0 {
		return fmt.Errorf("sublet doctor --probe failed on: %s", strings.Join(failed, ", "))
	}
	return nil
}
