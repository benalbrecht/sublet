package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestProfileDefaultsAndOverrides(t *testing.T) {
	t.Parallel()

	makeEnv := func(kv map[string]string) soakConfig {
		return configFromEnv(
			func(k string) string { return kv[k] },
			func(k string) (string, bool) { v, ok := kv[k]; return v, ok },
		)
	}

	t.Run("chaos defaults", func(t *testing.T) {
		t.Parallel()
		cfg := makeEnv(map[string]string{"SOAK_PROFILE": "chaos"})
		if err := cfg.applyProfileDefaults(); err != nil {
			t.Fatal(err)
		}
		if cfg.Run != "TestSoakChaosDuration" || cfg.Duration != "2h" || cfg.HegelDuration != "" {
			t.Fatalf("unexpected chaos defaults: %+v", cfg)
		}
		goT, hardT, err := cfg.computeTimeouts()
		if err != nil {
			t.Fatal(err)
		}
		if goT != 150*time.Minute || hardT != 155*time.Minute {
			t.Fatalf("unexpected timeouts: go=%v hard=%v", goT, hardT)
		}
	})

	t.Run("hegel with explicit override", func(t *testing.T) {
		t.Parallel()
		cfg := makeEnv(map[string]string{
			"SOAK_PROFILE":        "hegel",
			"SOAK_HEGEL_DURATION": "5m",
		})
		if err := cfg.applyProfileDefaults(); err != nil {
			t.Fatal(err)
		}
		if cfg.Run != "TestSoakHegelLifecycle" || cfg.HegelDuration != "5m" || cfg.Duration != "2m" {
			t.Fatalf("unexpected hegel overrides: %+v", cfg)
		}
		goT, hardT, err := cfg.computeTimeouts()
		if err != nil {
			t.Fatal(err)
		}
		if goT != 45*time.Minute || hardT != 50*time.Minute {
			t.Fatalf("expected 45m/50m floor, got go=%v hard=%v", goT, hardT)
		}
	})

	t.Run("scale defaults", func(t *testing.T) {
		t.Parallel()
		cfg := makeEnv(map[string]string{"SOAK_PROFILE": "scale"})
		if err := cfg.applyProfileDefaults(); err != nil {
			t.Fatal(err)
		}
		if cfg.Run != "TestSoakScale" || cfg.ScaleDuration != "2h" || cfg.HegelDuration != "" || cfg.Duration != "" || cfg.ScaleApps != 25 {
			t.Fatalf("unexpected scale defaults: %+v", cfg)
		}
		goT, _, err := cfg.computeTimeouts()
		if err != nil {
			t.Fatal(err)
		}
		wantGoT := 2*time.Hour + 25*10*time.Second + 30*time.Minute
		if goT != wantGoT {
			t.Fatalf("scale timeout = %v, want %v", goT, wantGoT)
		}
	})

	t.Run("invalid profile rejected", func(t *testing.T) {
		t.Parallel()
		cfg := makeEnv(map[string]string{"SOAK_PROFILE": "bogus"})
		if err := cfg.applyProfileDefaults(); err == nil {
			t.Fatal("expected error for unknown profile")
		}
	})
}

func TestLoadFleetConf(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	confPath := filepath.Join(dir, "fleet.conf")
	content := strings.Join([]string{
		"# comment",
		"",
		"sublet-soak-1 debian@192.168.100.61 chaos",
		"sublet-soak-2 debian@192.168.100.62 hegel",
		"sublet-soak-3 ubuntu@192.168.100.63",
	}, "\n")
	if err := os.WriteFile(confPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	all, err := loadFleetConf(confPath, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 3 {
		t.Fatalf("got %d hosts, want 3", len(all))
	}
	if all[2].Profile != "default" {
		t.Fatalf("expected default profile for 3rd host, got %q", all[2].Profile)
	}

	one, err := loadFleetConf(confPath, "sublet-soak-2")
	if err != nil {
		t.Fatal(err)
	}
	if len(one) != 1 || one[0].Target != "debian@192.168.100.62" || one[0].Profile != "hegel" {
		t.Fatalf("unexpected filtered host: %+v", one)
	}

	if _, err := loadFleetConf(confPath, "missing"); err == nil {
		t.Fatal("expected error for missing host")
	}
}

func TestMergeHistoryAndDetectNewFailures(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	localHist := filepath.Join(dir, "history.jsonl")
	remoteHist := filepath.Join(dir, "remote.jsonl")
	seenPath := filepath.Join(dir, ".seen_failures")

	r1 := `{"ts":"2026-12-01T10:00:00Z","run_id":"r1","host":"s1","os":"debian-13","profile":"chaos","git_sha":"aaa111","suite":"chaos","seed":1,"result":"pass","duration_s":120}`
	r2 := `{"ts":"2026-12-01T11:00:00Z","run_id":"r2","host":"s2","os":"ubuntu-26.04","profile":"hegel","git_sha":"aaa111","suite":"hegel","seed":2,"result":"fail","duration_s":60,"failures":1}`
	r2Updated := `{"ts":"2026-12-01T11:00:01Z","run_id":"r2","host":"s2","os":"ubuntu-26.04","profile":"hegel","git_sha":"aaa111","suite":"hegel","seed":2,"result":"fail","duration_s":61,"failures":2}`
	r3 := `{"ts":"2026-12-01T12:00:00Z","run_id":"r3","host":"s3","os":"ubuntu-26.04","profile":"scale","git_sha":"bbb222","suite":"chaos","seed":3,"result":"pass","duration_s":180,"drained":true}`

	if err := os.WriteFile(localHist, []byte(r1+"\n"+r2+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(remoteHist, []byte(r2Updated+"\n"+r3+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := mergeHistoryFile(localHist, remoteHist); err != nil {
		t.Fatal(err)
	}
	rows, err := readHistoryRecords(localHist)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 3 {
		t.Fatalf("got %d merged rows, want 3", len(rows))
	}
	if rows[1].Failures != 2 {
		t.Fatalf("expected deduplicated r2 to keep latest record (failures=2), got %d", rows[1].Failures)
	}

	newFails, err := detectNewFailures(localHist, seenPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(newFails) != 1 || newFails[0].RunID != "r2" {
		t.Fatalf("unexpected new failures: %+v", newFails)
	}

	// Second call must report 0 new failures.
	again, err := detectNewFailures(localHist, seenPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(again) != 0 {
		t.Fatalf("expected 0 new failures on second check, got %d", len(again))
	}

	var buf bytes.Buffer
	if err := printStats(&buf, localHist); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	for _, want := range []string{"Soak runs:        3 (2 pass, 1 fail)", "By host:", "s1", "s2", "s3", "By git SHA", "aaa111", "bbb222", "[drained]"} {
		if !strings.Contains(out, want) {
			t.Errorf("stats output missing %q:\n%s", want, out)
		}
	}
}

func TestRemoteClearWhitelistAndFailClosed(t *testing.T) {
	t.Parallel()

	ctx := t.Context()

	t.Run("active unit preserves active log, new slice log, and in-flight run bundle", func(t *testing.T) {
		t.Parallel()
		soakDir := t.TempDir()
		logsDir := filepath.Join(soakDir, ".soak", "logs")
		runsDir := filepath.Join(soakDir, ".soak", "runs")
		if err := os.MkdirAll(logsDir, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(runsDir, 0o750); err != nil {
			t.Fatal(err)
		}

		sliceStart := time.Now().Add(-10 * time.Minute).Truncate(time.Second)
		oldTime := sliceStart.Add(-5 * time.Minute)
		newTime := sliceStart.Add(2 * time.Minute)

		oldLog := filepath.Join(logsDir, "old.log")
		activeLog := filepath.Join(logsDir, "active.log")
		uncollectedNewLog := filepath.Join(logsDir, "slice-next.log")
		for _, p := range []string{oldLog, activeLog, uncollectedNewLog} {
			if err := os.WriteFile(p, []byte("log"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		_ = os.Chtimes(oldLog, oldTime, oldTime)
		_ = os.Chtimes(activeLog, newTime, newTime)
		_ = os.Chtimes(uncollectedNewLog, newTime, newTime)

		oldRun := filepath.Join(runsDir, "run-old")
		inFlightRun := filepath.Join(runsDir, "run-inflight")
		uncollectedRun := filepath.Join(runsDir, "run-uncollected")
		for _, d := range []string{oldRun, inFlightRun, uncollectedRun} {
			if err := os.MkdirAll(d, 0o750); err != nil {
				t.Fatal(err)
			}
		}
		_ = os.Chtimes(oldRun, oldTime, oldTime)
		_ = os.Chtimes(inFlightRun, newTime, newTime)
		_ = os.Chtimes(uncollectedRun, oldTime, oldTime)

		env := lastRunEnv{
			LogRel:            ".soak/logs/active.log",
			SliceStartedEpoch: sliceStart.Unix(),
		}
		if err := writeLastRunEnv(filepath.Join(soakDir, ".soak", "last-run.env"), env); err != nil {
			t.Fatal(err)
		}

		wl := clearWhitelist{
			Logs: []string{"old.log", "active.log", "../escape.log"},
			Runs: []string{"run-old", "run-inflight"},
		}
		remLogs, remRuns, err := remoteClear(ctx, soakDir, "sublet-soak", wl, func(context.Context, string) (string, error) {
			return "active", nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if remLogs != 1 || remRuns != 1 {
			t.Fatalf("got removed (%d logs, %d runs), want (1, 1)", remLogs, remRuns)
		}

		// Old whitelisted artifacts must be gone.
		if _, err := os.Stat(oldLog); !os.IsNotExist(err) {
			t.Error("expected old.log to be removed")
		}
		if _, err := os.Stat(oldRun); !os.IsNotExist(err) {
			t.Error("expected run-old to be removed")
		}
		// Active, in-flight, and uncollected artifacts must remain untouched.
		for _, keep := range []string{activeLog, uncollectedNewLog, inFlightRun, uncollectedRun} {
			if _, err := os.Stat(keep); err != nil {
				t.Errorf("expected %s to be preserved, got err=%v", keep, err)
			}
		}
	})

	t.Run("inactive unit removes all whitelisted artifacts but spares unwhitelisted ones", func(t *testing.T) {
		t.Parallel()
		soakDir := t.TempDir()
		logsDir := filepath.Join(soakDir, ".soak", "logs")
		if err := os.MkdirAll(logsDir, 0o750); err != nil {
			t.Fatal(err)
		}
		collected := filepath.Join(logsDir, "collected.log")
		uncollected := filepath.Join(logsDir, "uncollected.log")
		_ = os.WriteFile(collected, []byte("a"), 0o600)
		_ = os.WriteFile(uncollected, []byte("b"), 0o600)

		remLogs, remRuns, err := remoteClear(ctx, soakDir, "sublet-soak", clearWhitelist{
			Logs: []string{"collected.log"},
		}, func(context.Context, string) (string, error) {
			return "inactive", nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if remLogs != 1 || remRuns != 0 {
			t.Fatalf("got (%d, %d), want (1, 0)", remLogs, remRuns)
		}
		if _, err := os.Stat(uncollected); err != nil {
			t.Errorf("unwhitelisted log was deleted: %v", err)
		}
	})

	t.Run("unknown or errored unit state fails closed without deleting anything", func(t *testing.T) {
		t.Parallel()
		soakDir := t.TempDir()
		logsDir := filepath.Join(soakDir, ".soak", "logs")
		if err := os.MkdirAll(logsDir, 0o750); err != nil {
			t.Fatal(err)
		}
		keep := filepath.Join(logsDir, "keep.log")
		_ = os.WriteFile(keep, []byte("a"), 0o600)

		_, _, err := remoteClear(ctx, soakDir, "sublet-soak", clearWhitelist{Logs: []string{"keep.log"}}, func(context.Context, string) (string, error) {
			return "", errors.New("systemctl failed")
		})
		if err == nil {
			t.Fatal("expected error when systemctl fails")
		}
		_, _, err = remoteClear(ctx, soakDir, "sublet-soak", clearWhitelist{Logs: []string{"keep.log"}}, func(context.Context, string) (string, error) {
			return "unknown", nil
		})
		if err == nil {
			t.Fatal("expected error on unrecognized ActiveState")
		}
		if _, err := os.Stat(keep); err != nil {
			t.Errorf("expected keep.log to survive fail-closed errors: %v", err)
		}
	})
}

func TestWritePromMetrics(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	writePromMetrics(dir, metricsState{
		Profile:          "chaos",
		Active:           1,
		LastResult:       1,
		PassTotal:        4,
		FailTotal:        1,
		ConsecutiveFails: 0,
		FinishTimestamp:  1700000000,
	})
	data, err := os.ReadFile(filepath.Join(dir, "sublet_soak.prom"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	for _, want := range []string{
		`sublet_soak_active{profile="chaos"} 1`,
		`sublet_soak_slice_finish_timestamp_seconds{profile="chaos"} 1700000000`,
		`sublet_soak_slices_total{profile="chaos",result="pass"} 4`,
		`sublet_soak_slices_total{profile="chaos",result="fail"} 1`,
		`sublet_soak_consecutive_failures{profile="chaos"} 0`,
	} {
		if !strings.Contains(text, want) {
			t.Errorf("prom metrics missing %q:\n%s", want, text)
		}
	}
}

func TestBuildRemoteStartScriptMixedKillModeAndScaleDuration(t *testing.T) {
	t.Parallel()

	cfg := soakConfig{
		VMSoakDir:     "~/sublet-soak",
		Unit:          "sublet-soak",
		Profile:       "scale",
		Loop:          true,
		OnFail:        "continue",
		ScaleDuration: "2h",
		ScaleApps:     25,
		Run:           "TestSoakScale",
	}
	script := buildRemoteStartScript(cfg, "abc1234", 155*time.Minute, 160*time.Minute)
	for _, want := range []string{
		`--property="After=${after_units}"`,
		`after_units="sublet-traefik.service sublet-stats.service sublet-egress.service sublet-nftables.service"`,
		`user@${runtime_uid}.service`,
		`--property="KillMode=mixed"`,
		`--property="TimeoutStopSec=270s"`,
		`--setenv="SOAK_SCALE_DURATION=${soak_scale_duration}"`,
		`soak_scale_duration='2h'`,
	} {
		if !strings.Contains(script, want) {
			t.Errorf("remote start script missing %q", want)
		}
	}
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestRunSliceCommandGracefulDrainAndEscalation(t *testing.T) {
	t.Parallel()

	t.Run("drains cleanly when child observes SOAK_DRAIN_FILE", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		drainFile := filepath.Join(dir, "drain")

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		// Child polls until drainFile appears, then exits 0 cleanly.
		cmd := exec.CommandContext(context.Background(), "sh", "-c",
			`while [ ! -f "$SOAK_DRAIN_FILE" ]; do sleep 0.05; done; echo drained_ok; exit 0`) // #nosec G204 -- controlled test shell script
		cmd.Env = append(os.Environ(), "SOAK_DRAIN_FILE="+drainFile)
		var out syncBuffer
		cmd.Stdout = &out
		cmd.Stderr = &out

		go func() {
			time.Sleep(150 * time.Millisecond)
			cancel()
		}()

		rc, stopped, escalated := runSliceCommand(ctx, cmd, &out, drainFile, 3*time.Second)
		if !stopped || escalated || rc != 0 {
			t.Fatalf("got (rc=%d, stopped=%v, escalated=%v), want (0, true, false); out:\n%s", rc, stopped, escalated, out.String())
		}
		if !strings.Contains(out.String(), "drained_ok") {
			t.Fatalf("expected child to finish draining cleanly, got:\n%s", out.String())
		}
	})

	t.Run("escalates to SIGTERM if child ignores SOAK_DRAIN_FILE past drainTimeout", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		drainFile := filepath.Join(dir, "drain")

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		cmd := exec.CommandContext(context.Background(), "sh", "-c", `sleep 30`) // #nosec G204 -- controlled test shell script
		var out syncBuffer
		cmd.Stdout = &out
		cmd.Stderr = &out

		go func() {
			time.Sleep(100 * time.Millisecond)
			cancel()
		}()

		rc, stopped, escalated := runSliceCommand(ctx, cmd, &out, drainFile, 250*time.Millisecond)
		if !stopped || !escalated || rc == 0 {
			t.Fatalf("got (rc=%d, stopped=%v, escalated=%v), want (nonzero, true, true); out:\n%s", rc, stopped, escalated, out.String())
		}
		if !strings.Contains(out.String(), "drain timeout") {
			t.Fatalf("expected drain timeout message, got:\n%s", out.String())
		}
	})
}

func TestBuildRemoteStopScriptSIGUSR1DrainAndFallback(t *testing.T) {
	t.Parallel()

	cfg := soakConfig{
		VMSoakDir: "~/sublet-soak",
		Unit:      "sublet-soak",
	}
	script := buildRemoteStopScript(cfg, 270*time.Second)
	for _, want := range []string{
		`grep -qx 'DRAIN_SIGNAL=USR1' "${soak_dir}/.soak/last-run.env"`,
		`sudo systemctl kill --kill-who=main --signal=SIGUSR1 "${soak_unit}.service"`,
		`wait_secs=270`,
		`sudo systemctl stop "${soak_unit}.service"`,
	} {
		if !strings.Contains(script, want) {
			t.Errorf("remote stop script missing %q", want)
		}
	}

	envText := lastRunEnv{SoakUnit: "sublet-soak", DrainSignal: "USR1"}.format()
	if !strings.Contains(envText, "DRAIN_SIGNAL=USR1\n") {
		t.Errorf("lastRunEnv.format() missing DRAIN_SIGNAL=USR1:\n%s", envText)
	}
}
