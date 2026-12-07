package main

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

type clearWhitelist struct {
	Logs []string `json:"logs"`
	Runs []string `json:"runs"`
}

type metricsState struct {
	Profile          string
	Active           int
	LastResult       int
	PassTotal        int
	FailTotal        int
	ConsecutiveFails int
	FinishTimestamp  int64
}

func writePromMetrics(promDir string, st metricsState) {
	if promDir == "" {
		return
	}
	root, err := os.OpenRoot(promDir)
	if err != nil {
		return
	}
	defer func() { _ = root.Close() }()

	var b strings.Builder
	fmt.Fprintf(&b, "# HELP sublet_soak_active Whether the sublet soak runner is currently active (1=running, 0=stopped).\n")
	fmt.Fprintf(&b, "# TYPE sublet_soak_active gauge\n")
	fmt.Fprintf(&b, "sublet_soak_active{profile=%q} %d\n", st.Profile, st.Active)
	fmt.Fprintf(&b, "# HELP sublet_soak_slice_finish_timestamp_seconds Unix timestamp when the most recent soak slice finished.\n")
	fmt.Fprintf(&b, "# TYPE sublet_soak_slice_finish_timestamp_seconds gauge\n")
	fmt.Fprintf(&b, "sublet_soak_slice_finish_timestamp_seconds{profile=%q} %d\n", st.Profile, st.FinishTimestamp)
	fmt.Fprintf(&b, "# HELP sublet_soak_slice_result Result of the most recent soak slice (1=pass, 0=fail).\n")
	fmt.Fprintf(&b, "# TYPE sublet_soak_slice_result gauge\n")
	fmt.Fprintf(&b, "sublet_soak_slice_result{profile=%q} %d\n", st.Profile, st.LastResult)
	fmt.Fprintf(&b, "# HELP sublet_soak_slices_total Total completed soak slices since service start.\n")
	fmt.Fprintf(&b, "# TYPE sublet_soak_slices_total counter\n")
	fmt.Fprintf(&b, "sublet_soak_slices_total{profile=%q,result=\"pass\"} %d\n", st.Profile, st.PassTotal)
	fmt.Fprintf(&b, "sublet_soak_slices_total{profile=%q,result=\"fail\"} %d\n", st.Profile, st.FailTotal)
	fmt.Fprintf(&b, "# HELP sublet_soak_consecutive_failures Consecutive failing soak slices.\n")
	fmt.Fprintf(&b, "# TYPE sublet_soak_consecutive_failures gauge\n")
	fmt.Fprintf(&b, "sublet_soak_consecutive_failures{profile=%q} %d\n", st.Profile, st.ConsecutiveFails)

	tmpName := fmt.Sprintf("sublet_soak.prom.%d", os.Getpid())
	if err := root.WriteFile(tmpName, []byte(b.String()), 0o644); err != nil {
		return
	}
	if err := root.Chmod(tmpName, 0o644); err != nil {
		_ = root.Remove(tmpName)
		return
	}
	if err := root.Rename(tmpName, "sublet_soak.prom"); err != nil {
		_ = root.Remove(tmpName)
	}
}

func diskUsedPct(path string) (int, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return 0, err
	}
	total := st.Blocks
	avail := st.Bavail
	if total == 0 {
		return 0, nil
	}
	used := total - st.Bfree
	denom := used + avail
	if denom == 0 {
		return 0, nil
	}
	pct := int(math.Ceil(float64(used) * 100.0 / float64(denom)))
	return pct, nil
}

type loopExitError struct {
	code int
}

func (e loopExitError) Error() string {
	return fmt.Sprintf("soak slice exited with code %d", e.code)
}

func runLoop(ctx context.Context) error {
	ctx, stop := signal.NotifyContext(ctx, syscall.SIGTERM, syscall.SIGINT, syscall.SIGUSR1)
	defer stop()

	soakDir := os.Getenv("SOAK_DIR_ABS")
	if soakDir == "" {
		wd, err := os.Getwd()
		if err != nil {
			return err
		}
		soakDir = wd
	}
	cfg := configFromEnv(os.Getenv, os.LookupEnv)
	gitSHA := cmp.Or(strings.TrimSpace(os.Getenv("SOAK_GIT_SHA")), "unknown")
	host := cmp.Or(cfg.Host, shortHostname())
	promDir := cmp.Or(strings.TrimSpace(os.Getenv("SOAK_PROM_DIR")), defaultPromTextfileDir)
	hardTimeoutSecs := parseEnvInt(os.Getenv("SOAK_SLICE_HARD_TIMEOUT"), 3000)
	hardTimeout := time.Duration(hardTimeoutSecs) * time.Second
	drainTimeout := defaultDrainTimeout
	if raw := strings.TrimSpace(os.Getenv("SOAK_DRAIN_TIMEOUT")); raw != "" {
		if d, err := parseOptionalDuration(raw); err == nil && d > 0 {
			drainTimeout = d
		}
	}
	drainFile := filepath.Join(soakDir, ".soak", "drain")
	_ = os.Remove(drainFile)                    // #nosec G703 -- clear any stale drain sentinel from prior run
	defer func() { _ = os.Remove(drainFile) }() // #nosec G703 -- clean up drain sentinel on loop exit

	now := time.Now().UTC()
	meta := lastRunEnv{
		SoakUnit:          cfg.Unit,
		Host:              host,
		Profile:           cfg.Profile,
		GitSHA:            gitSHA,
		SoakLoop:          boolToFlag(cfg.Loop),
		SliceStartedAt:    now.Format(time.RFC3339),
		SliceStartedEpoch: now.Unix(),
		SoakDuration:      cfg.Duration,
		SoakHegelDuration: cfg.HegelDuration,
		SoakScaleDuration: cfg.ScaleDuration,
		SoakHegelCases:    cfg.HegelCases,
		SoakHegelSteps:    cfg.HegelSteps,
		SoakScaleApps:     cfg.ScaleApps,
		SoakSeed:          cfg.Seed,
		SoakTimeout:       cfg.Timeout,
		SoakRun:           cfg.Run,
		StartedAt:         now.Format(time.RFC3339),
		DrainSignal:       "USR1",
	}
	envPath := filepath.Join(soakDir, ".soak", "last-run.env")
	lastRes := 1

	emitMetrics := func(active int) {
		writePromMetrics(promDir, metricsState{
			Profile:          cfg.Profile,
			Active:           active,
			LastResult:       lastRes,
			PassTotal:        meta.PassTotal,
			FailTotal:        meta.FailTotal,
			ConsecutiveFails: meta.ConsecutiveFails,
			FinishTimestamp:  time.Now().UTC().Unix(),
		})
	}

	// Publish active=1 immediately on startup so stale failure alerts clear after a roll.
	emitMetrics(1)

	for {
		if ctx.Err() != nil {
			meta.StopReason = "stopped"
			_ = writeLastRunEnv(envPath, meta)
			emitMetrics(0)
			return nil
		}

		if pct, err := diskUsedPct("/"); err == nil && pct >= cfg.MaxDiskPct {
			fmt.Fprintf(os.Stderr, "[soak-loop] stopping cleanly: root disk %d%% >= %d%% (uncollected artifacts preserved; run fleet-collect / vm-soak-collect)\n", pct, cfg.MaxDiskPct)
			meta.StopReason = "disk_headroom"
			_ = writeLastRunEnv(envPath, meta)
			lastRes = 0
			emitMetrics(0)
			return nil
		}

		meta.SliceNum++
		sliceNow := time.Now().UTC()
		meta.SliceStartedAt = sliceNow.Format(time.RFC3339)
		meta.SliceStartedEpoch = sliceNow.Unix()
		meta.StopReason = ""
		meta.LogRel = fmt.Sprintf(".soak/logs/%s-%s-%s.log", sliceNow.Format("20060102T150405Z"), host, gitSHA)
		logAbs := filepath.Join(soakDir, meta.LogRel)

		if err := os.MkdirAll(filepath.Dir(logAbs), 0o750); err != nil { // #nosec G703 -- log dir inside soakDir
			return err
		}
		if err := writeLastRunEnv(envPath, meta); err != nil {
			return err
		}

		rc, stopped, escalated := runSoakSlice(ctx, soakDir, logAbs, drainFile, meta, hardTimeout, drainTimeout)
		if stopped {
			if !escalated {
				recordSliceCounters(&meta, &lastRes, rc)
			}
			meta.StopReason = "stopped"
			_ = writeLastRunEnv(envPath, meta)
			emitMetrics(0)
			return nil
		}

		done, err := handleSliceOutcome(cfg, &meta, rc, envPath, &lastRes, emitMetrics)
		if done || err != nil {
			return err
		}

		select {
		case <-ctx.Done():
			meta.StopReason = "stopped"
			_ = writeLastRunEnv(envPath, meta)
			emitMetrics(0)
			return nil
		case <-time.After(15 * time.Second):
		}
	}
}

func recordSliceCounters(meta *lastRunEnv, lastRes *int, rc int) {
	if rc == 0 {
		meta.PassTotal++
		meta.ConsecutiveFails = 0
		*lastRes = 1
		return
	}
	meta.FailTotal++
	meta.ConsecutiveFails++
	*lastRes = 0
}

func handleSliceOutcome(
	cfg soakConfig,
	meta *lastRunEnv,
	rc int,
	envPath string,
	lastRes *int,
	emitMetrics func(int),
) (done bool, err error) {
	recordSliceCounters(meta, lastRes, rc)

	if !cfg.Loop {
		if rc != 0 {
			meta.StopReason = "failure"
		}
		_ = writeLastRunEnv(envPath, *meta)
		emitMetrics(0)
		if rc != 0 {
			return true, loopExitError{code: rc}
		}
		return true, nil
	}

	if rc != 0 {
		if cfg.OnFail == "stop" {
			fmt.Fprintf(os.Stderr, "[soak-loop] slice #%d failed (rc=%d) and SOAK_ON_FAIL=stop; stopping cleanly.\n", meta.SliceNum, rc)
			meta.StopReason = "failure"
			_ = writeLastRunEnv(envPath, *meta)
			emitMetrics(0)
			return true, loopExitError{code: rc}
		}
		if meta.ConsecutiveFails >= cfg.MaxConsecutiveFail {
			fmt.Fprintf(os.Stderr, "[soak-loop] %d consecutive slices failed; stopping cleanly to preserve disk and findings.\n", meta.ConsecutiveFails)
			meta.StopReason = "consecutive_failures"
			_ = writeLastRunEnv(envPath, *meta)
			emitMetrics(0)
			return true, loopExitError{code: rc}
		}
	}

	_ = writeLastRunEnv(envPath, *meta)
	emitMetrics(1)
	return false, nil
}

func runSoakSlice(
	ctx context.Context,
	soakDir, logAbs, drainFile string,
	meta lastRunEnv,
	hardTimeout, drainTimeout time.Duration,
) (rc int, stopped, escalated bool) {
	logFile, err := os.OpenFile(logAbs, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644) // #nosec G302,G304,G703 -- soak slice log path inside soakDir
	if err != nil {
		fmt.Fprintf(os.Stderr, "[soak-loop] open log %s: %v\n", logAbs, err)
		return 1, false, false
	}
	defer func() { _ = logFile.Close() }()

	mw := io.MultiWriter(os.Stdout, logFile)
	_, _ = fmt.Fprintf(mw, "=== [soak slice #%d] host=%s profile=%s sha=%s started=%s ===\n",
		meta.SliceNum, meta.Host, meta.Profile, meta.GitSHA, meta.SliceStartedAt)

	sliceCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), hardTimeout)
	defer cancel()

	args := []string{
		"test-soak",
		"SOAK_DURATION=" + meta.SoakDuration,
		"SOAK_HEGEL_DURATION=" + meta.SoakHegelDuration,
		"SOAK_SCALE_DURATION=" + meta.SoakScaleDuration,
		fmt.Sprintf("SOAK_HEGEL_CASES=%d", meta.SoakHegelCases),
		fmt.Sprintf("SOAK_HEGEL_STEPS=%d", meta.SoakHegelSteps),
		fmt.Sprintf("SOAK_SCALE_APPS=%d", meta.SoakScaleApps),
		"SOAK_TIMEOUT=" + meta.SoakTimeout,
		"SOAK_RUN=" + meta.SoakRun,
	}
	cmd := exec.CommandContext(sliceCtx, "make", args...) // #nosec G204,G702 -- invokes repo Makefile test-soak target with validated soak params
	cmd.Dir = soakDir
	cmd.Env = append(os.Environ(), "SOAK_DRAIN_FILE="+drainFile)
	cmd.Stdout = mw
	cmd.Stderr = mw
	return runSliceCommand(ctx, cmd, mw, drainFile, drainTimeout)
}

// runSliceCommand starts cmd in its own process group and, when ctx is canceled
// (SIGUSR1 from vmStop/fleet-roll or SIGTERM from systemctl stop / host shutdown),
// writes drainFile so the running soak test can finish its current step/round,
// flush logs, and append history.jsonl before exiting.
// Only if cmd outlives drainTimeout does it escalate to SIGTERM on the process group.
func runSliceCommand(
	ctx context.Context,
	cmd *exec.Cmd,
	logOut io.Writer,
	drainFile string,
	drainTimeout time.Duration,
) (rc int, stopped, escalated bool) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = 20 * time.Second
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
	}

	if err := cmd.Start(); err != nil {
		return 1, ctx.Err() != nil, false
	}

	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	var err error
	select {
	case err = <-done:
		return exitCodeFromErr(err), ctx.Err() != nil, false
	case <-ctx.Done():
		stopped = true
		if drainFile != "" {
			if wErr := atomicWriteFile(drainFile, []byte("drain\n")); wErr != nil {
				_, _ = fmt.Fprintf(logOut, "[soak-loop] warning: write drain file %s: %v\n", drainFile, wErr)
			}
		}
		_, _ = fmt.Fprintf(logOut, "[soak-loop] stop requested; draining active slice (timeout=%s)...\n", drainTimeout)
		timer := time.NewTimer(drainTimeout)
		defer timer.Stop()
		select {
		case err = <-done:
			_, _ = fmt.Fprintf(logOut, "[soak-loop] active slice drained cleanly (rc=%d).\n", exitCodeFromErr(err))
			return exitCodeFromErr(err), true, false
		case <-timer.C:
			escalated = true
			_, _ = fmt.Fprintf(logOut, "[soak-loop] drain timeout (%s) exceeded; sending SIGTERM to slice process group...\n", drainTimeout)
			if cmd.Process != nil {
				_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
			}
			killTimer := time.NewTimer(20 * time.Second)
			defer killTimer.Stop()
			select {
			case err = <-done:
				return exitCodeFromErr(err), true, true
			case <-killTimer.C:
				if cmd.Process != nil {
					_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
				}
				err = <-done
				return exitCodeFromErr(err), true, true
			}
		}
	}
}

func exitCodeFromErr(err error) int {
	if err == nil {
		return 0
	}
	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
		return exitErr.ExitCode()
	}
	return 1
}

func shortHostname() string {
	h, err := os.Hostname()
	if err != nil {
		return "unknown"
	}
	short, _, _ := strings.Cut(strings.TrimSpace(h), ".")
	return cmp.Or(short, "unknown")
}

func cmdRemoteClear(ctx context.Context, args []string) error {
	var soakDir, unit string
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--dir":
			if i+1 < len(args) {
				i++
				soakDir = args[i]
			}
		case "--unit":
			if i+1 < len(args) {
				i++
				unit = args[i]
			}
		}
	}
	if soakDir == "" {
		wd, err := os.Getwd()
		if err != nil {
			return err
		}
		soakDir = wd
	}
	unit = cmp.Or(unit, defaultSoakUnit)

	var wl clearWhitelist
	if err := json.UnmarshalRead(os.Stdin, &wl); err != nil {
		return fmt.Errorf("decode clear whitelist: %w", err)
	}

	removedLogs, removedRuns, err := remoteClear(ctx, soakDir, unit, wl, queryLocalUnitState)
	if err != nil {
		return err
	}
	fmt.Printf("Cleared remote artifacts: %d log(s), %d run bundle dir(s)\n", removedLogs, removedRuns)
	return nil
}

func queryLocalUnitState(ctx context.Context, unit string) (string, error) {
	out, err := exec.CommandContext(ctx, "systemctl", "show", "-p", "ActiveState", "--value", unit+".service").Output() // #nosec G204,G702 -- unit name is controlled
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// remoteClear removes only whitelisted logs and run directories that are not part
// of an active slice, failing closed if the systemd unit state cannot be determined.
func remoteClear(
	ctx context.Context,
	soakDir, unit string,
	wl clearWhitelist,
	getState func(context.Context, string) (string, error),
) (removedLogs, removedRuns int, err error) {
	state, err := getState(ctx, unit)
	if err != nil {
		return 0, 0, fmt.Errorf("cannot verify %s.service state before clearing: %w", unit, err)
	}

	var isActive bool
	switch state {
	case "active", "activating", "reloading", "deactivating":
		isActive = true
	case "inactive", "failed":
		isActive = false
	default:
		return 0, 0, fmt.Errorf("refusing to clear remote artifacts: unrecognized %s.service ActiveState=%q", unit, state)
	}

	activeLogName, sliceEpoch := readActiveSliceGuard(soakDir)
	removedLogs = clearWhitelistedLogs(filepath.Join(soakDir, ".soak", "logs"), activeLogName, wl.Logs, isActive, sliceEpoch)
	removedRuns = clearWhitelistedRuns(filepath.Join(soakDir, ".soak", "runs"), wl.Runs, isActive, sliceEpoch)
	return removedLogs, removedRuns, nil
}

func readActiveSliceGuard(soakDir string) (activeLogName string, sliceEpoch int64) {
	envMap, err := readLastRunEnvMap(filepath.Join(soakDir, ".soak", "last-run.env"))
	if err != nil {
		return "", 0
	}
	if rel := envMap["LOG_REL"]; rel != "" {
		activeLogName = filepath.Base(rel)
	}
	if raw := envMap["SLICE_STARTED_EPOCH"]; raw != "" {
		if v, pErr := strconv.ParseInt(raw, 10, 64); pErr == nil {
			sliceEpoch = v
		}
	}
	return activeLogName, sliceEpoch
}

func clearWhitelistedLogs(logsDir, activeLogName string, names []string, isActive bool, sliceEpoch int64) int {
	root, err := os.OpenRoot(logsDir)
	if err != nil {
		return 0
	}
	defer func() { _ = root.Close() }()

	removed := 0
	for _, name := range names {
		if !isSafeBasename(name) {
			continue
		}
		info, statErr := root.Stat(name)
		if statErr != nil || !info.Mode().IsRegular() {
			continue
		}
		if isActive && (name == activeLogName || sliceEpoch == 0 || info.ModTime().Unix() >= sliceEpoch) {
			continue
		}
		if err := root.Remove(name); err == nil {
			removed++
		}
	}
	return removed
}

func clearWhitelistedRuns(runsDir string, names []string, isActive bool, sliceEpoch int64) int {
	root, err := os.OpenRoot(runsDir)
	if err != nil {
		return 0
	}
	defer func() { _ = root.Close() }()

	removed := 0
	for _, name := range names {
		if !isSafeBasename(name) {
			continue
		}
		info, statErr := root.Stat(name)
		if statErr != nil || !info.IsDir() {
			continue
		}
		if isActive && (sliceEpoch == 0 || info.ModTime().Unix() >= sliceEpoch) {
			continue
		}
		if err := root.RemoveAll(name); err == nil {
			removed++
		}
	}
	return removed
}

func isSafeBasename(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.ContainsAny(name, `/\`)
}
