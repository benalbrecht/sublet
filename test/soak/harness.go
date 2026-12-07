//go:build linux && podman && soak

package soak_test

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"maps"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/benalbrecht/sublet/test/soak/soakhist"
)

const (
	maxFailureBundles  = 20
	soakSentinelPrefix = "SOAK_SENTINEL_"
)

type failureRecord struct {
	Time      time.Time
	Batch     int
	Category  string
	Message   string
	BundleDir string
}

// soakDrainRequested reports whether soakctl has signaled a graceful drain
// (e.g. during fleet-roll / vm-soak-stop) via the SOAK_DRAIN_FILE sentinel.
func soakDrainRequested() bool {
	p := strings.TrimSpace(os.Getenv("SOAK_DRAIN_FILE"))
	if p == "" {
		return false
	}
	_, err := os.Stat(p)
	return err == nil
}

type soakMetrics struct {
	Batches                     atomic.Int64
	OpsTotal                    atomic.Int64
	Deploys                     atomic.Int64
	Redeploys                   atomic.Int64
	Rollbacks                   atomic.Int64
	Secrets                     atomic.Int64
	SecretImports               atomic.Int64
	Maintenance                 atomic.Int64
	StopStart                   atomic.Int64
	Prunes                      atomic.Int64
	Removes                     atomic.Int64
	ContentionBursts            atomic.Int64
	CrossAppBursts              atomic.Int64
	BodyAssertions              atomic.Int64
	AddonChecks                 atomic.Int64
	O11yChecks                  atomic.Int64
	WorkerChecks                atomic.Int64
	CronChecks                  atomic.Int64
	ReleasesChecks              atomic.Int64
	NetNSParityChecks           atomic.Int64
	NetNSParityInconclusive     atomic.Int64
	VolWritesAcked              atomic.Int64
	SlowInFlightOK              atomic.Int64
	SwapWSReconnects            atomic.Int64
	FaultBootDelayOK            atomic.Int64
	FaultBootDelayTimeout       atomic.Int64
	FaultExitOnBoot             atomic.Int64
	FaultCrashRevive            atomic.Int64
	FaultOOMKill                atomic.Int64
	FaultIgnoreSIGTERM          atomic.Int64
	BuildMultiStage             atomic.Int64
	BuildMultiLayer             atomic.Int64
	BuildFail                   atomic.Int64
	NemesisKillSrv              atomic.Int64
	NemesisKillCtr              atomic.Int64
	NemesisKillPrune            atomic.Int64
	NemesisKillBuild            atomic.Int64
	NemesisKillRollback         atomic.Int64
	NemesisKillRm               atomic.Int64
	NemesisKillSecret           atomic.Int64
	NemesisKillEgress           atomic.Int64
	NemesisReload               atomic.Int64
	NemesisTraefik              atomic.Int64
	NemesisDriftCheck           atomic.Int64
	NemesisNFTables             atomic.Int64
	NemesisEgress               atomic.Int64
	NemesisRestartStats         atomic.Int64
	NemesisUserMgr              atomic.Int64
	NemesisPauseSameApp         atomic.Int64
	NemesisPauseDomainClaim     atomic.Int64
	NemesisPauseEgress          atomic.Int64
	NemesisAsyncReload          atomic.Int64
	NemesisAsyncEgress          atomic.Int64
	NemesisAsyncNFTables        atomic.Int64
	AsyncOverlaps               atomic.Int64
	HegelNemeses                atomic.Int64
	BuilderRebuilds             atomic.Int64
	BuilderPrunes               atomic.Int64
	IsolationChecks             atomic.Int64
	LinearizabilityChecks       atomic.Int64
	LinearizabilityDomainChecks atomic.Int64
	LinearizabilityMetaChecks   atomic.Int64
	LinearizabilityOps          atomic.Int64
	LinearizabilityNotChecked   atomic.Int64
	LinearizabilityInconclusive atomic.Int64
	SecurityChecks              atomic.Int64
	AdversarialChecks           atomic.Int64
	ZeroLeakSweeps              atomic.Int64
	StatsChecks                 atomic.Int64
	PeakStatsRSSKB              atomic.Int64
}

func (m *soakMetrics) nemesisTotal() int64 {
	return m.NemesisKillSrv.Load() +
		m.NemesisKillCtr.Load() +
		m.NemesisKillPrune.Load() +
		m.NemesisKillBuild.Load() +
		m.NemesisKillRollback.Load() +
		m.NemesisKillRm.Load() +
		m.NemesisKillSecret.Load() +
		m.NemesisKillEgress.Load() +
		m.NemesisReload.Load() +
		m.NemesisTraefik.Load() +
		m.NemesisDriftCheck.Load() +
		m.NemesisNFTables.Load() +
		m.NemesisEgress.Load() +
		m.NemesisRestartStats.Load() +
		m.NemesisUserMgr.Load() +
		m.NemesisPauseSameApp.Load() +
		m.NemesisPauseDomainClaim.Load() +
		m.NemesisPauseEgress.Load() +
		m.NemesisAsyncReload.Load() +
		m.NemesisAsyncEgress.Load() +
		m.NemesisAsyncNFTables.Load()
}

type soakEnv struct {
	t          *testing.T
	runID      string
	host       string
	osName     string
	profile    string
	soakDir    string
	seed       int64
	subletBin  string
	binDir     string
	fixtures   *soakFixtures
	soakApps   []string
	wsApp      string
	hasO11y    bool
	events     *eventLog
	linWriters *unresolvedWriterTracker

	mu                  sync.Mutex
	actions             []string
	hasSentinels        atomic.Bool // true once any SOAK_SENTINEL_* secret has been set
	skipCleanupOnExit   bool        // set by TestSoakRebootPrep so deployed apps survive into reboot
	failures            []failureRecord
	bundleCount         int
	maxBundlesPerBatch  int
	bundlesByBatch      map[int]int
	baselineMount       int
	metrics             soakMetrics
	nftablesMu          sync.Mutex
	lastNFTablesRestart time.Time
}

// tryClaimNFTablesCooldown atomically reserves a distro nftables.service restart slot
// without blocking. Returns false if the previous restart was less than minInterval ago.
func (e *soakEnv) tryClaimNFTablesCooldown(minInterval time.Duration) bool {
	e.nftablesMu.Lock()
	defer e.nftablesMu.Unlock()
	now := time.Now()
	if !e.lastNFTablesRestart.IsZero() && now.Sub(e.lastNFTablesRestart) < minInterval {
		return false
	}
	e.lastNFTablesRestart = now
	return true
}

// waitNFTablesCooldown waits until at least minInterval has elapsed since the last
// distro nftables.service restart (shared with async callers), then claims the next slot.
func (e *soakEnv) waitNFTablesCooldown(ctx context.Context, minInterval time.Duration) error {
	for {
		e.nftablesMu.Lock()
		now := time.Now()
		var wait time.Duration
		if !e.lastNFTablesRestart.IsZero() {
			wait = minInterval - now.Sub(e.lastNFTablesRestart)
		}
		if wait <= 0 {
			e.lastNFTablesRestart = now
			e.nftablesMu.Unlock()
			return nil
		}
		e.nftablesMu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
	}
}

func resolveSoakDir() string {
	if env := strings.TrimSpace(os.Getenv("SOAK_DIR")); env != "" {
		if abs, err := filepath.Abs(env); err == nil {
			return abs
		}
		return env
	}
	if abs, err := filepath.Abs(filepath.Join("..", "..", ".soak")); err == nil {
		return abs
	}
	return filepath.Join("..", "..", ".soak")
}

func resolveGitSHA() string {
	if env := strings.TrimSpace(os.Getenv("SOAK_GIT_SHA")); env != "" {
		return env
	}
	out, err := exec.Command("git", "rev-parse", "--short", "HEAD").Output()
	if err == nil {
		if sha := strings.TrimSpace(string(out)); sha != "" {
			return sha
		}
	}
	return "unknown"
}

func resolveHost() string {
	h := strings.TrimSpace(os.Getenv("SOAK_HOST"))
	if h == "" {
		if hn, err := os.Hostname(); err == nil {
			h = strings.TrimSpace(hn)
		}
	}
	if short, _, ok := strings.Cut(h, "."); ok {
		h = short
	}
	h = strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			return r
		}
		return '-'
	}, h)
	h = strings.Trim(h, "-_")
	if h == "" {
		return "unknown"
	}
	return h
}

func resolveOS() string {
	data, err := os.ReadFile("/etc/os-release")
	if err != nil {
		return "unknown"
	}
	var id, versionID string
	for line := range strings.SplitSeq(string(data), "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		v = strings.Trim(v, `"'`)
		switch k {
		case "ID":
			id = v
		case "VERSION_ID":
			versionID = v
		}
	}
	switch {
	case id != "" && versionID != "":
		return id + "-" + versionID
	case id != "":
		return id
	default:
		return "unknown"
	}
}

func resolveProfile() string {
	return strings.TrimSpace(os.Getenv("SOAK_PROFILE"))
}

func newSoakEnv(t *testing.T, suite string, seed int64, soakApps []string, wsApp string) *soakEnv {
	t.Helper()
	if _, err := exec.LookPath("pgrep"); err != nil {
		t.Fatalf("soak harness requires pgrep: %v", err)
	}
	binDir, err := os.MkdirTemp("", "sublet-soak-bin-*")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(binDir, "sublet")
	cmd := exec.CommandContext(t.Context(), "go", "build", "-o", bin, "../../cmd/sublet")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build sublet binary: %v\n%s", err, out)
	}
	if err := os.Chmod(bin, 0o755); err != nil {
		t.Fatal(err)
	}

	host := resolveHost()
	soakDir := resolveSoakDir()
	runID := fmt.Sprintf("%s-%s-%s", time.Now().UTC().Format("20060102-150405"), host, suite)
	evLog, err := newEventLog(filepath.Join(soakDir, "runs", runID, "events.jsonl"))
	if err != nil {
		t.Fatalf("init event log: %v", err)
	}
	env := &soakEnv{
		t:          t,
		runID:      runID,
		host:       host,
		osName:     resolveOS(),
		profile:    resolveProfile(),
		soakDir:    soakDir,
		seed:       seed,
		subletBin:  bin,
		binDir:     binDir,
		soakApps:   soakApps,
		wsApp:      wsApp,
		events:     evLog,
		linWriters: newUnresolvedWriterTracker(),
	}
	env.hasO11y = env.hasO11ySocket(t.Context())
	t.Cleanup(func() {
		_ = env.events.Close()
		// Keep .soak/runs/<runID>/ clean on passing 24/7 fleet runs so fleet-collect only
		// pulls failure bundles and failed runs (opt out with SOAK_KEEP_EVENTS=1).
		if env.failureCount() == 0 && !t.Failed() && strings.TrimSpace(os.Getenv("SOAK_KEEP_EVENTS")) != "1" {
			if evPath := env.events.Path(); evPath != "" {
				_ = os.Remove(evPath)
				_ = os.Remove(filepath.Dir(evPath)) // removes <runID> only if empty
			}
		}
		if !env.skipCleanupOnExit {
			env.forceCleanupAll()
		}
		if env.fixtures != nil && env.fixtures.srcDir != "" {
			_ = os.RemoveAll(env.fixtures.srcDir)
		}
		_ = os.RemoveAll(binDir)
	})
	return env
}

func (e *soakEnv) failureCount() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.failures)
}

func (e *soakEnv) lastFailure() (failureRecord, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.failures) == 0 {
		return failureRecord{}, false
	}
	return e.failures[len(e.failures)-1], true
}

func (e *soakEnv) logAction(format string, args ...any) {
	line := fmt.Sprintf("%s %s", time.Now().UTC().Format("15:04:05.000"), fmt.Sprintf(format, args...))
	e.mu.Lock()
	defer e.mu.Unlock()
	e.actions = append(e.actions, line)
	if len(e.actions) > 500 {
		e.actions = e.actions[len(e.actions)-500:]
	}
}

func (e *soakEnv) trackSentinel(val string) {
	if strings.HasPrefix(val, soakSentinelPrefix) {
		e.hasSentinels.Store(true)
	}
}

// recordFailure logs an invariant violation without aborting the soak run,
// captures a forensic bundle (capped at maxFailureBundles), and stores it in the ledger.
func (e *soakEnv) recordFailure(batch int, category, format string, args ...any) {
	e.recordFailureWithArtifacts(batch, category, nil, format, args...)
}

// recordFailureWithArtifacts behaves like recordFailure and writes extra sanitized
// forensic artifacts (such as lincheck-history.json) into the captured bundle directory.
func (e *soakEnv) recordFailureWithArtifacts(batch int, category string, artifacts map[string][]byte, format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	e.logAction("FAILURE [batch=%d cat=%s]: %s", batch, category, msg)
	e.events.Record(soakEvent{
		Actor:  "checker",
		Op:     "invariant_fail",
		Batch:  batch,
		Result: "event",
		Error:  msg,
		Detail: category,
	})

	e.mu.Lock()
	shouldBundle := e.bundleCount < maxFailureBundles
	if shouldBundle && e.maxBundlesPerBatch > 0 && e.bundlesByBatch[batch] >= e.maxBundlesPerBatch {
		shouldBundle = false
	}
	bundleIdx := e.bundleCount + 1
	if shouldBundle {
		e.bundleCount++
		if e.bundlesByBatch == nil {
			e.bundlesByBatch = make(map[int]int)
		}
		e.bundlesByBatch[batch]++
	}
	e.mu.Unlock()

	var bundleDir string
	if shouldBundle {
		bundleDir = e.captureBundle(bundleIdx, batch, category, msg)
		if bundleDir != "" {
			for name, data := range artifacts {
				base := filepath.Base(name)
				if base == "" || base == "." || base == ".." {
					continue
				}
				_ = os.WriteFile(filepath.Join(bundleDir, base), data, 0o644)
			}
		}
	}

	e.mu.Lock()
	e.failures = append(e.failures, failureRecord{
		Time:      time.Now().UTC(),
		Batch:     batch,
		Category:  category,
		Message:   msg,
		BundleDir: bundleDir,
	})
	e.mu.Unlock()

	e.t.Logf("[SOAK FAIL batch=%d cat=%s] %s (bundle=%s)", batch, category, msg, bundleDir)
}

func (e *soakEnv) captureBundle(idx, batch int, category, msg string) string {
	safeCat := strings.NewReplacer("/", "_", " ", "_", ":", "_").Replace(category)
	dir := filepath.Join(e.soakDir, "runs", e.runID, fmt.Sprintf("bundle-%02d-%s", idx, safeCat))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	e.mu.Lock()
	actionsCopy := slices.Clone(e.actions)
	e.mu.Unlock()

	_ = os.WriteFile(filepath.Join(dir, "summary.txt"),
		[]byte(fmt.Sprintf("run_id=%s\nhost=%s\nos=%s\nprofile=%s\nseed=%d\nbatch=%d\ncategory=%s\ntime=%s\nmessage=%s\n",
			e.runID, e.host, e.osName, e.profile, e.seed, batch, category, time.Now().UTC().Format(time.RFC3339), msg)), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "actions.log"), []byte(strings.Join(actionsCopy, "\n")+"\n"), 0o644)
	_ = e.events.Snapshot(filepath.Join(dir, "events.jsonl"))

	dumpCmd := func(filename, user string, args ...string) {
		stdout, stderr, err := e.runAs(ctx, user, "", args...)
		content := stdout
		if stderr != "" {
			content += "\n--- stderr ---\n" + stderr
		}
		if err != nil {
			content += fmt.Sprintf("\n--- err: %v ---\n", err)
		}
		_ = os.WriteFile(filepath.Join(dir, filename), []byte(content), 0o644)
	}

	dumpCmd("podman-ps.txt", "sublet-runtime", "bash", "-c", `export XDG_RUNTIME_DIR=/run/user/$(id -u); podman ps -a`)
	dumpCmd("podman-secrets.txt", "sublet-runtime", "bash", "-c", `export XDG_RUNTIME_DIR=/run/user/$(id -u); podman secret ls`)
	dumpCmd("podman-networks.txt", "sublet-runtime", "bash", "-c", `export XDG_RUNTIME_DIR=/run/user/$(id -u); podman network ls`)
	dumpCmd("systemd-units.txt", "sublet-runtime", "bash", "-c", `export XDG_RUNTIME_DIR=/run/user/$(id -u) DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/$(id -u)/bus; systemctl --user list-units --all "app_soak*"`)
	dumpCmd("quadlet-files.txt", "sublet-runtime", "bash", "-c", `ls -la /var/lib/sublet/runtime/.config/containers/systemd/ 2>&1`)
	dumpCmd("traefik-apps.txt", "sublet-runtime", "bash", "-c", `ls -la /var/lib/sublet/traefik/apps.d/ && head -n 100 /var/lib/sublet/traefik/apps.d/soak-*.yml 2>&1`)
	dumpCmd("meta-files.txt", "sublet-runtime", "bash", "-c", `head -n 100 /var/lib/sublet/apps/soak-*/meta.toml 2>&1`)
	dumpCmd("deploys-tail.jsonl", "sublet-runtime", "bash", "-c", `tail -n 50 /var/lib/sublet/telemetry/deploys.jsonl 2>&1`)
	dumpCmd("mounts.txt", "root", "bash", "-c", `grep fuse-overlayfs /proc/mounts || true`)
	return dir
}

func (e *soakEnv) appendHistory(suite string, elapsed time.Duration, batches, cases int64, prober *liveProber, extraFailures int) {
	totalFailures := e.failureCount() + extraFailures
	result := "pass"
	if totalFailures > 0 || e.t.Failed() {
		result = "fail"
	}
	var httpReqs, http5xx, httpBodyErrs, wsDrops int64
	if prober != nil {
		httpReqs = prober.httpTotal.Load()
		http5xx = prober.httpUnexpected5xx.Load()
		httpBodyErrs = prober.httpBodyMismatches.Load()
		wsDrops = prober.wsUnexpectedDrops.Load()
	}
	rec := soakhist.Record{
		TS:                          time.Now().UTC().Format(time.RFC3339),
		RunID:                       e.runID,
		Host:                        e.host,
		OS:                          e.osName,
		Profile:                     e.profile,
		GitSHA:                      resolveGitSHA(),
		Suite:                       suite,
		Seed:                        e.seed,
		DurationS:                   math.Round(elapsed.Seconds()*100) / 100,
		Batches:                     batches,
		Cases:                       cases,
		OpsTotal:                    e.metrics.OpsTotal.Load(),
		Deploys:                     e.metrics.Deploys.Load(),
		Redeploys:                   e.metrics.Redeploys.Load(),
		Rollbacks:                   e.metrics.Rollbacks.Load(),
		SecretImports:               e.metrics.SecretImports.Load(),
		CrossAppBursts:              e.metrics.CrossAppBursts.Load(),
		BodyAssertions:              e.metrics.BodyAssertions.Load(),
		AddonChecks:                 e.metrics.AddonChecks.Load(),
		O11yChecks:                  e.metrics.O11yChecks.Load(),
		WorkerChecks:                e.metrics.WorkerChecks.Load(),
		CronChecks:                  e.metrics.CronChecks.Load(),
		ReleasesChecks:              e.metrics.ReleasesChecks.Load(),
		NetNSParityChecks:           e.metrics.NetNSParityChecks.Load(),
		NetNSParityInconclusive:     e.metrics.NetNSParityInconclusive.Load(),
		VolWritesAcked:              e.metrics.VolWritesAcked.Load(),
		SlowInFlightOK:              e.metrics.SlowInFlightOK.Load(),
		SwapWSReconnects:            e.metrics.SwapWSReconnects.Load(),
		FaultBootDelayOK:            e.metrics.FaultBootDelayOK.Load(),
		FaultBootDelayTimeout:       e.metrics.FaultBootDelayTimeout.Load(),
		FaultExitOnBoot:             e.metrics.FaultExitOnBoot.Load(),
		FaultCrashRevive:            e.metrics.FaultCrashRevive.Load(),
		FaultOOMKill:                e.metrics.FaultOOMKill.Load(),
		FaultIgnoreSIGTERM:          e.metrics.FaultIgnoreSIGTERM.Load(),
		BuildMultiStage:             e.metrics.BuildMultiStage.Load(),
		BuildMultiLayer:             e.metrics.BuildMultiLayer.Load(),
		BuildFail:                   e.metrics.BuildFail.Load(),
		NemesisTotal:                e.metrics.nemesisTotal(),
		PauseSameApp:                e.metrics.NemesisPauseSameApp.Load(),
		PauseDomainClaim:            e.metrics.NemesisPauseDomainClaim.Load(),
		PauseEgress:                 e.metrics.NemesisPauseEgress.Load(),
		AsyncOverlaps:               e.metrics.AsyncOverlaps.Load(),
		IsolationChecks:             e.metrics.IsolationChecks.Load(),
		LinearizabilityChecks:       e.metrics.LinearizabilityChecks.Load(),
		LinearizabilityDomainChecks: e.metrics.LinearizabilityDomainChecks.Load(),
		LinearizabilityMetaChecks:   e.metrics.LinearizabilityMetaChecks.Load(),
		LinearizabilityOps:          e.metrics.LinearizabilityOps.Load(),
		LinearizabilityNotChecked:   e.metrics.LinearizabilityNotChecked.Load(),
		LinearizabilityInconclusive: e.metrics.LinearizabilityInconclusive.Load(),
		HTTPReqs:                    httpReqs,
		HTTP5xx:                     http5xx,
		HTTPBodyErrs:                httpBodyErrs,
		WSDrops:                     wsDrops,
		PeakStatsRSSKB:              e.metrics.PeakStatsRSSKB.Load(),
		Failures:                    totalFailures,
		Result:                      result,
		Drained:                     soakDrainRequested(),
	}
	if err := os.MkdirAll(e.soakDir, 0o755); err != nil {
		e.t.Logf("warning: mkdir soak ledger dir %s: %v", e.soakDir, err)
		return
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		e.t.Logf("warning: marshal soak history record: %v", err)
		return
	}
	histPath := filepath.Join(e.soakDir, "history.jsonl")
	f, err := os.OpenFile(histPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		e.t.Logf("warning: open soak history %s: %v", histPath, err)
		return
	}
	defer func() { _ = f.Close() }()
	if _, err := f.Write(append(raw, '\n')); err != nil {
		e.t.Logf("warning: append soak history %s: %v", histPath, err)
		return
	}
	e.t.Logf("Appended soak history record to %s (suite=%s result=%s run_id=%s)", histPath, suite, result, e.runID)
}

// killSudoProcessTree freezes and SIGKILLs pid and all of its descendants (including
// children placed in a separate PTY session by sudo's use_pty) as root, then polls
// /proc/<pid>/stat until every collected PID is gone or in Z/X state. Returns
// confirmed=true only when termination of the full tree is verified.
func killSudoProcessTree(pid int) (bool, error) {
	if pid <= 0 {
		return true, nil
	}
	killCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	const script = `
set -u
pids=()
collect_and_stop() {
	local p="$1"
	kill -STOP "$p" 2>/dev/null || true
	pids+=("$p")
	local kids
	kids=$(pgrep -P "$p" 2>/dev/null || true)
	for k in $kids; do
		collect_and_stop "$k"
	done
}
collect_and_stop "$1"
for (( i=${#pids[@]}-1; i>=0; i-- )); do
	p="${pids[$i]}"
	kill -KILL -- "-$p" 2>/dev/null || true
	kill -KILL "$p" 2>/dev/null || true
done
for _ in $(seq 1 40); do
	alive=0
	for p in "${pids[@]}"; do
		if [ -r "/proc/$p/stat" ]; then
			st=$(awk '{sub(/^.*\) /, ""); print $1}' "/proc/$p/stat" 2>/dev/null || true)
			if [ -n "$st" ] && [ "$st" != "Z" ] && [ "$st" != "X" ]; then
				alive=1
				break
			fi
		fi
	done
	if [ "$alive" -eq 0 ]; then
		exit 0
	fi
	sleep 0.05
done
exit 1
`
	err := exec.CommandContext(killCtx, "sudo", "-n", "--", "bash", "-c", script, "_", strconv.Itoa(pid)).Run()
	if err == nil {
		return true, nil
	}
	_ = syscall.Kill(-pid, syscall.SIGKILL)
	return false, err
}

func (e *soakEnv) runAsResult(ctx context.Context, user, stdin string, args ...string) runResult {
	// Bound every subprocess so a hung command can never wedge an 8-hour soak run.
	cmdCtx := ctx
	var cancel context.CancelFunc
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		cmdCtx, cancel = context.WithTimeout(ctx, 60*time.Second)
		defer cancel()
	}
	var full []string
	if user == "root" || user == "" {
		full = append([]string{"-n", "--"}, args...)
	} else {
		full = append([]string{"-n", "-H", "-u", user, "--"}, args...)
	}
	cmd := exec.CommandContext(cmdCtx, "sudo", full...)
	cmd.Dir = "/tmp"
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	res := runCmdWithProcessGroup(cmdCtx, cmd, killSudoProcessTree, defaultRunWaitDelay)

	// Check every CLI output immediately for accidental secret plaintext leakage (O(1) fixed-prefix check).
	if e.hasSentinels.Load() && (strings.Contains(res.Stdout, soakSentinelPrefix) || strings.Contains(res.Stderr, soakSentinelPrefix)) {
		e.recordFailure(int(e.metrics.Batches.Load()), "secret_leak_cli",
			"sentinel secret leaked in output of `sudo -u %s %v`", user, args)
	}
	return res
}

func (e *soakEnv) runAs(ctx context.Context, user, stdin string, args ...string) (string, string, error) {
	res := e.runAsResult(ctx, user, stdin, args...)
	return res.Stdout, res.Stderr, res.Err
}

func (e *soakEnv) allManagedApps() []string {
	apps := make([]string, 0, len(e.soakApps)+1)
	apps = append(apps, e.soakApps...)
	if e.wsApp != "" {
		apps = append(apps, e.wsApp)
	}
	return apps
}

func (e *soakEnv) cleanupApps(apps []string) {
	timeout := max(45*time.Second, time.Duration(len(apps))*5*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	for _, app := range apps {
		_, _, _ = e.runAs(ctx, "sublet-runtime", "", e.subletBin, "rm", "--purge-data", "--yes", app)
		// Best-effort cleanup of any leftover units/routes/dirs after a Nemesis SIGKILL.
		_, _, _ = e.runAs(ctx, "sublet-runtime", "", "bash", "-c", fmt.Sprintf(
			`export XDG_RUNTIME_DIR=/run/user/$(id -u) DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/$(id -u)/bus
			for u in $(ls /var/lib/sublet/runtime/.config/containers/systemd/app_%s_* 2>/dev/null || true); do
				base="$(basename "$u")"
				svc="${base%%.*}.service"
				systemctl --user stop "$svc" 2>/dev/null || true
				rm -f "$u"
			done
			systemctl --user daemon-reload 2>/dev/null || true
			systemctl --user reset-failed 2>/dev/null || true
			rm -f /var/lib/sublet/traefik/apps.d/%s.yml
			podman unshare rm -rf -- /var/lib/sublet/apps/%s/volumes 2>/dev/null || true
			rm -rf /var/lib/sublet/apps/%s
			for sec in $(podman secret ls --format '{{.Name}}' 2>/dev/null | grep '^%s_' || true); do
				podman secret rm "$sec" 2>/dev/null || true
			done
			podman network rm -f app_%s_net 2>/dev/null || true`,
			app, app, app, app, app, app,
		))
		_, _, _ = e.runAs(ctx, "root", "", "rm", "-rf", filepath.Join("/var/lib/sublet/telemetry/apps", app))
	}
	// Clean any orphaned soak-* stages in /var/lib/sublet/oci-stage.
	_, _, _ = e.runAs(ctx, "sublet-builder", "", "bash", "-c", `rm -rf /var/lib/sublet/oci-stage/soak-* 2>/dev/null || true`)
}

// discoverStaleSoakApps returns any leftover soak-* app names present under
// /var/lib/sublet/apps or as Quadlet unit files so forceCleanupAll never deletes
// sublet-soak-* images out from under apps orphaned by a SIGTERMed prior suite.
func (e *soakEnv) discoverStaleSoakApps(ctx context.Context) []string {
	out, _, err := e.runAs(ctx, "sublet-runtime", "", "bash", "-c",
		`for d in /var/lib/sublet/apps/soak-*; do
			[ -d "$d" ] && basename "$d"
		done
		for u in /var/lib/sublet/runtime/.config/containers/systemd/app_soak-*; do
			[ -e "$u" ] || continue
			base="$(basename "$u")"
			rest="${base#app_}"
			echo "${rest%%_*}"
		done`)
	if err != nil {
		return nil
	}
	seen := make(map[string]struct{})
	for line := range strings.SplitSeq(out, "\n") {
		name := strings.TrimSpace(line)
		if !strings.HasPrefix(name, "soak-") || strings.ContainsAny(name, "/ \t'\"\\") {
			continue
		}
		seen[name] = struct{}{}
	}
	return slices.Sorted(maps.Keys(seen))
}

func (e *soakEnv) allSoakAppsForCleanup(ctx context.Context) []string {
	seen := make(map[string]struct{})
	for _, app := range e.allManagedApps() {
		seen[app] = struct{}{}
	}
	for _, app := range e.discoverStaleSoakApps(ctx) {
		seen[app] = struct{}{}
	}
	return slices.Sorted(maps.Keys(seen))
}

func (e *soakEnv) forceCleanupAll() {
	discCtx, discCancel := context.WithTimeout(context.Background(), 10*time.Second)
	apps := e.allSoakAppsForCleanup(discCtx)
	discCancel()

	e.cleanupApps(apps)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for _, u := range []string{"sublet-runtime", "sublet-builder"} {
		_, _, _ = e.runAs(ctx, u, "", "bash", "-c", `export XDG_RUNTIME_DIR=/run/user/$(id -u)
			for img in $(podman images --format '{{.Repository}}:{{.Tag}}' 2>/dev/null | grep 'sublet-soak-' || true); do
				podman rmi -f "$img" 2>/dev/null || true
			done`)
	}
}

func (e *soakEnv) countFuseMounts(ctx context.Context) int {
	out, _, err := e.runAs(ctx, "root", "", "bash", "-c", `grep -c 'fuse-overlayfs' /proc/mounts || true`)
	if err != nil {
		return -1
	}
	n, _ := strconv.Atoi(strings.TrimSpace(out))
	return n
}

func (e *soakEnv) hasO11ySocket(ctx context.Context) bool {
	out, _, _ := e.runAs(ctx, "root", "", "bash", "-c", `test -S /run/sublet-o11y/otlp.sock && echo yes || true`)
	return strings.TrimSpace(out) == "yes"
}

func (e *soakEnv) hostHasSwap() bool {
	data, err := os.ReadFile("/proc/swaps")
	if err != nil {
		return false
	}
	lines := 0
	for line := range strings.SplitSeq(strings.TrimSpace(string(data)), "\n") {
		if strings.TrimSpace(line) != "" {
			lines++
		}
	}
	return lines > 1
}

func (e *soakEnv) checkCoverageGates(t *testing.T, gates map[string]int64) {
	t.Helper()
	var missing []string
	for _, name := range slices.Sorted(maps.Keys(gates)) {
		if gates[name] <= 0 {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		e.recordFailure(int(e.metrics.Batches.Load()), "coverage_zero_hit",
			"enabled soak feature(s) recorded 0 executions: %s", strings.Join(missing, ", "))
	}
}

// verifyAvailabilityAndOverlaps runs the offline availability-window checker over
// <runDir>/events.jsonl and returns the count of async_* nemesis events that
// genuinely overlapped a client operation.
func (e *soakEnv) verifyAvailabilityAndOverlaps(batch int) int64 {
	if e.events == nil || e.events.Path() == "" {
		return 0
	}
	events, err := readEventsFile(e.events.Path())
	if err != nil {
		e.recordFailure(batch, "events_read_err", "read events.jsonl for offline availability check failed: %v", err)
		return 0
	}
	violations := checkAvailabilityWindows(events, restartGraceMS)
	for i, v := range violations {
		if i >= 10 {
			break
		}
		e.recordFailure(batch, "availability_window_violation",
			"offline check: unexcused %s on app=%q at t=[%d..%d]ms (seq=%d, status=%d, err=%q): %s",
			v.Event.Op, v.Event.App, v.Event.TStartMS, v.Event.TEndMS, v.Event.Seq, v.Event.HTTPStatus, v.Event.Error, v.Reason)
	}
	overlaps := countAsyncClientOverlaps(events)
	e.metrics.AsyncOverlaps.Store(overlaps)
	return overlaps
}

func (e *soakEnv) printSummary(elapsed time.Duration, prober *liveProber) {
	e.mu.Lock()
	failures := slices.Clone(e.failures)
	e.mu.Unlock()

	byCat := map[string]int{}
	for _, f := range failures {
		byCat[f.Category]++
	}

	var b strings.Builder
	fmt.Fprintf(&b, "\n================ SUBLET SOAK SUMMARY ================\n")
	fmt.Fprintf(&b, "Run ID:            %s\n", e.runID)
	fmt.Fprintf(&b, "Seed:              %d\n", e.seed)
	fmt.Fprintf(&b, "Elapsed:           %s\n", elapsed.Round(time.Millisecond))
	fmt.Fprintf(&b, "Batches:           %d\n", e.metrics.Batches.Load())
	fmt.Fprintf(&b, "Operations:        %d (deploy=%d redeploy=%d rollback=%d secret=%d secret_import=%d maint=%d stop/start=%d prune=%d rm=%d)\n",
		e.metrics.OpsTotal.Load(), e.metrics.Deploys.Load(), e.metrics.Redeploys.Load(), e.metrics.Rollbacks.Load(),
		e.metrics.Secrets.Load(), e.metrics.SecretImports.Load(), e.metrics.Maintenance.Load(), e.metrics.StopStart.Load(),
		e.metrics.Prunes.Load(), e.metrics.Removes.Load())
	fmt.Fprintf(&b, "Contention bursts: %d (cross_app=%d) | Builds: rebuild=%d multi_stage=%d multi_layer=%d fail=%d prune=%d\n",
		e.metrics.ContentionBursts.Load(), e.metrics.CrossAppBursts.Load(),
		e.metrics.BuilderRebuilds.Load(), e.metrics.BuildMultiStage.Load(), e.metrics.BuildMultiLayer.Load(), e.metrics.BuildFail.Load(),
		e.metrics.BuilderPrunes.Load())
	fmt.Fprintf(&b, "Linearizability:   checks=%d (domain=%d meta=%d ops=%d not_checked=%d inconclusive=%d)\n",
		e.metrics.LinearizabilityChecks.Load(),
		e.metrics.LinearizabilityDomainChecks.Load(),
		e.metrics.LinearizabilityMetaChecks.Load(),
		e.metrics.LinearizabilityOps.Load(),
		e.metrics.LinearizabilityNotChecked.Load(),
		e.metrics.LinearizabilityInconclusive.Load())
	fmt.Fprintf(&b, "Fixture faults:    boot_delay_ok=%d boot_delay_timeout=%d exit_on_boot=%d crash_revive=%d oom_kill=%d ignore_sigterm=%d\n",
		e.metrics.FaultBootDelayOK.Load(), e.metrics.FaultBootDelayTimeout.Load(), e.metrics.FaultExitOnBoot.Load(),
		e.metrics.FaultCrashRevive.Load(), e.metrics.FaultOOMKill.Load(), e.metrics.FaultIgnoreSIGTERM.Load())
	fmt.Fprintf(&b, "Nemesis faults:    kill_server=%d kill_ctr=%d kill_prune=%d kill_build=%d kill_rollback=%d kill_rm=%d kill_secret=%d kill_egress=%d daemon_reload=%d traefik_restart=%d stats_restart=%d drift_check=%d nftables=%d egress_reload=%d user_mgr=%d\n",
		e.metrics.NemesisKillSrv.Load(), e.metrics.NemesisKillCtr.Load(),
		e.metrics.NemesisKillPrune.Load(), e.metrics.NemesisKillBuild.Load(),
		e.metrics.NemesisKillRollback.Load(), e.metrics.NemesisKillRm.Load(),
		e.metrics.NemesisKillSecret.Load(), e.metrics.NemesisKillEgress.Load(),
		e.metrics.NemesisReload.Load(), e.metrics.NemesisTraefik.Load(),
		e.metrics.NemesisRestartStats.Load(), e.metrics.NemesisDriftCheck.Load(),
		e.metrics.NemesisNFTables.Load(), e.metrics.NemesisEgress.Load(),
		e.metrics.NemesisUserMgr.Load())
	fmt.Fprintf(&b, "Checks:            isolation=%d security=%d adversarial=%d zero_leak=%d stats=%d addon=%d o11y=%d worker=%d cron=%d releases=%d netns=%d(inconclusive=%d) vol_writes=%d (peak_stats_rss=%d KB)\n",
		e.metrics.IsolationChecks.Load(), e.metrics.SecurityChecks.Load(), e.metrics.AdversarialChecks.Load(),
		e.metrics.ZeroLeakSweeps.Load(), e.metrics.StatsChecks.Load(), e.metrics.AddonChecks.Load(),
		e.metrics.O11yChecks.Load(), e.metrics.WorkerChecks.Load(), e.metrics.CronChecks.Load(),
		e.metrics.ReleasesChecks.Load(),
		e.metrics.NetNSParityChecks.Load(), e.metrics.NetNSParityInconclusive.Load(),
		e.metrics.VolWritesAcked.Load(), e.metrics.PeakStatsRSSKB.Load())
	if prober != nil {
		fmt.Fprintf(&b, "Live Prober:       http_req=%d http_5xx=%d body_assert=%d body_err=%d slow_ok=%d ws_frames=%d ws_drops=%d swap_ws_reconnect=%d\n",
			prober.httpTotal.Load(), prober.httpUnexpected5xx.Load(),
			e.metrics.BodyAssertions.Load(), prober.httpBodyMismatches.Load(),
			e.metrics.SlowInFlightOK.Load(),
			prober.wsFrames.Load(), prober.wsUnexpectedDrops.Load(),
			e.metrics.SwapWSReconnects.Load())
	}
	fmt.Fprintf(&b, "Total Failures:    %d\n", len(failures))
	for _, cat := range slices.Sorted(maps.Keys(byCat)) {
		fmt.Fprintf(&b, "  - %-28s %d\n", cat, byCat[cat])
	}
	if len(failures) > 0 {
		fmt.Fprintf(&b, "Sample failure bundles:\n")
		shown := 0
		for _, f := range failures {
			if f.BundleDir != "" {
				fmt.Fprintf(&b, "  [%s] batch=%d: %s -> %s\n", f.Category, f.Batch, f.Message, f.BundleDir)
				shown++
				if shown >= 10 {
					break
				}
			}
		}
	}
	fmt.Fprintf(&b, "=====================================================\n")
	e.t.Log(b.String())

	if len(failures) > 0 {
		e.t.Errorf("soak finished %s with %d total failure(s) across %d categories (see summary above)",
			elapsed.Round(time.Second), len(failures), len(byCat))
	}
}

// lastDeployRejoinedDisplacedWeb inspects the tail of /var/lib/sublet/telemetry/deploys.jsonl
// to report whether the just-failed blue-green deploy for (app, gitSHA) restarted a displaced
// live web slot during rollback (REL-013/REL-007 double-fault auto-heal).
func (e *soakEnv) lastDeployRejoinedDisplacedWeb(ctx context.Context, app, gitSHA string) bool {
	out, _, err := e.runAs(ctx, "root", "", "tail", "-n", "20", "/var/lib/sublet/telemetry/deploys.jsonl")
	if err != nil {
		return false
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if line == "" {
			continue
		}
		var ev struct {
			App                  string `json:"app"`
			GitSHA               string `json:"git_sha"`
			Strategy             string `json:"strategy"`
			Result               string `json:"result"`
			RejoinedDisplacedWeb bool   `json:"rejoined_displaced_web"`
		}
		if json.Unmarshal([]byte(line), &ev) != nil {
			continue
		}
		if ev.App == app && ev.GitSHA == gitSHA {
			return ev.Strategy == "blue-green" && ev.Result == "error" && ev.RejoinedDisplacedWeb
		}
	}
	return false
}

// finishBlueGreenDeployGate closes deploySpan and resolves any deferred live prober
// anomalies for app. Anomalies are excused strictly when a failed blue-green deploy
// recorded rejoined_displaced_web=true in deploys.jsonl; in all other cases they are
// flushed immediately as failures.
func finishBlueGreenDeployGate(ctx context.Context, env *soakEnv, prober *liveProber, span *opSpan, app, gitSHA string, deployErr error, gateTok uint64) {
	rejoined := gateTok != 0 && deployErr != nil && env.lastDeployRejoinedDisplacedWeb(ctx, app, gitSHA)
	if span != nil {
		if deployErr != nil {
			span.End("error", deployErr.Error(), func(ev *soakEvent) {
				if rejoined {
					ev.Impact = "app"
				}
			})
		} else {
			span.End("ok", "")
		}
	}
	if prober != nil && gateTok != 0 {
		prober.ResolveBlueGreenDeploy(app, gateTok, rejoined)
	}
}
