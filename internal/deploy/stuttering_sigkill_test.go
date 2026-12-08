package deploy

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/benalbrecht/sublet/internal/atomicfile"
	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/backend/backendtest"
	"github.com/benalbrecht/sublet/internal/egress"
	"github.com/benalbrecht/sublet/internal/quadlet"
	"github.com/benalbrecht/sublet/internal/secrets"
	"github.com/benalbrecht/sublet/internal/state"
	"github.com/benalbrecht/sublet/internal/state/statetest"
	"github.com/benalbrecht/sublet/internal/telemetry"
	"github.com/benalbrecht/sublet/internal/traefik"
)

// BarrierID uniquely identifies an instrumented publish or delete boundary across trace and SIGKILL runs.
type BarrierID struct {
	RootRole   string `json:"role"` // "state", "traefik", "quadlet", "purge", "route_rm"
	RelPath    string `json:"path"`
	Stage      string `json:"stage"`
	Occurrence int    `json:"occ"`
	TmpPath    string `json:"tmp,omitempty"`
}

func (b BarrierID) key() string {
	return fmt.Sprintf("%s|%s|%s|%d", b.RootRole, b.RelPath, b.Stage, b.Occurrence)
}

func (b BarrierID) sameBoundary(other BarrierID) bool {
	return b.RootRole == other.RootRole &&
		b.RelPath == other.RelPath &&
		b.Stage == other.Stage &&
		b.Occurrence == other.Occurrence
}

func normalizeBarrierRelPath(relPath string) string {
	p := filepath.ToSlash(relPath)
	parts := strings.Split(p, "/")
	// Normalize random release IDs: apps/<app>/releases/<id>/<file> -> apps/<app>/releases/<rel>/<file>.
	if len(parts) >= 5 && parts[0] == "apps" && parts[2] == "releases" {
		parts[3] = "<rel>"
		return strings.Join(parts, "/")
	}
	return p
}

// persistingRunner wraps fakeRunner and atomically persists modeled runtime state (including
// container sublet.unit_hash labels) to statePath after every Run call so state survives SIGKILL.
type persistingRunner struct {
	*fakeRunner
	statePath string
}

func (p *persistingRunner) Run(ctx context.Context, cmd backend.Cmd) (backend.Result, error) {
	res, err := p.fakeRunner.Run(ctx, cmd)
	_ = p.fakeRunner.ensureInner().SaveRuntimeSnapshot(p.statePath)
	return res, err
}

type crashFixtureDirs struct {
	root       string
	baseDir    string
	homeDir    string
	traefikDir string
	runnerFile string
}

func fixtureDirs(root string) crashFixtureDirs {
	baseDir := filepath.Join(root, "state")
	return crashFixtureDirs{
		root:       root,
		baseDir:    baseDir,
		homeDir:    filepath.Join(root, "home"),
		traefikDir: filepath.Join(baseDir, "traefik", "apps.d"),
		runnerFile: filepath.Join(root, "runner.json"),
	}
}

func openCrashEngine(t *testing.T, dirs crashFixtureDirs, reboot bool) (*Engine, *backendtest.Runner) {
	t.Helper()
	atomicfile.SetSkipSyncForTesting(t, true)
	telemetry.SetSkipSyncForTesting(t, true)

	store, err := statetest.Open(dirs.baseDir)
	if err != nil {
		t.Fatalf("statetest.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	store.PortAvailable = func(int) bool { return true }

	tw, err := traefik.Open(dirs.traefikDir)
	if err != nil {
		t.Fatalf("traefik.Open: %v", err)
	}
	t.Cleanup(func() { _ = tw.Close() })
	store.RouteDomains = tw.ReadDomains

	tel, err := telemetry.Open(filepath.Join(dirs.baseDir, "telemetry"))
	if err != nil {
		t.Fatalf("telemetry.Open: %v", err)
	}
	t.Cleanup(func() { _ = tel.Close() })

	fr := &fakeRunner{}
	pr := &persistingRunner{fakeRunner: fr, statePath: dirs.runnerFile}
	b := backend.NewRootless(backend.RootlessConfig{RuntimeUID: 1001, HomeDir: dirs.homeDir, Runner: pr})
	inner := fr.ensureInner()
	inner.BindSystemd(b.Systemd())
	if err := inner.LoadRuntimeSnapshot(dirs.runnerFile); err != nil {
		t.Fatalf("LoadRuntimeSnapshot: %v", err)
	}
	if reboot {
		inner.DropAllContainers()
		_ = inner.SaveRuntimeSnapshot(dirs.runnerFile)
	}

	eng := &Engine{
		Store:        store,
		Traefik:      tw,
		Telemetry:    tel,
		Backend:      b,
		Runner:       pr,
		Secrets:      secrets.NewManager(b, pr),
		HTTPClient:   &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) { return httpResp(http.StatusOK), nil })},
		PollInterval: 5 * time.Millisecond,
		CutoverDelay: -1,
	}
	return eng, inner
}

func registerCrashBarriers(t *testing.T, dirs crashFixtureDirs, eng *Engine, onHit func(BarrierID)) {
	t.Helper()
	var mu sync.Mutex
	counts := map[string]int{}
	emit := func(role, relPath, stage, tmpPath string) {
		norm := normalizeBarrierRelPath(relPath)
		k := role + "|" + norm + "|" + stage
		mu.Lock()
		counts[k]++
		occ := counts[k]
		mu.Unlock()
		onHit(BarrierID{
			RootRole:   role,
			RelPath:    norm,
			Stage:      stage,
			Occurrence: occ,
			TmpPath:    tmpPath,
		})
	}

	for _, reg := range []struct {
		role string
		dir  string
	}{
		{"state", dirs.baseDir},
		{"traefik", dirs.traefikDir},
		{"quadlet", eng.Backend.Systemd().UnitDir},
	} {
		role := reg.role
		atomicfile.RegisterBarrierForTesting(t, reg.dir, func(stage atomicfile.WriteStage, relPath, tmpPath string) {
			if stage == atomicfile.StageBeforeWrite {
				return
			}
			emit(role, relPath, string(stage), tmpPath)
		})
	}
	eng.Store.OnPurgeBarrier = func(stage, app string) {
		emit("purge", app, stage, "")
	}
	eng.Traefik.OnRemoveBarrier = func(stage, app string) {
		emit("route_rm", app+".yml", stage, "")
	}
}

func copyDir(src, dst string) error {
	return filepath.WalkDir(src, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		info, err := d.Info()
		if err != nil {
			return err
		}
		if d.IsDir() {
			return os.MkdirAll(target, info.Mode().Perm())
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, raw, info.Mode().Perm())
	})
}

func fullTmpPath(dirs crashFixtureDirs, eng *Engine, b BarrierID) string {
	switch b.RootRole {
	case "state":
		return filepath.Join(dirs.baseDir, b.TmpPath)
	case "traefik":
		return filepath.Join(dirs.traefikDir, b.TmpPath)
	case "quadlet":
		return filepath.Join(eng.Backend.Systemd().UnitDir, b.TmpPath)
	default:
		return ""
	}
}

func runCrashScenario(ctx context.Context, eng *Engine, scenario string) error {
	switch scenario {
	case "first_alloc":
		return eng.Store.WithEnsuredApp("allocapp", eng.Backend.UIDOffsetForApp, func(*state.AppTx) error {
			return nil
		})
	case "blue_green_move":
		mV2 := []byte("app = \"bg\"\n[deploy]\nstrategy = \"blue-green\"\n[[routes]]\nport = 8080\ndomains = [\"new.example.com\"]\n[web]\nhealthcheck = \"/health\"\n")
		_, err := eng.Deploy(ctx, Request{ManifestRaw: mV2, Image: "localhost/sublet-bg:v2", LocalImage: true})
		return err
	case "recreate":
		mV2 := []byte("app = \"rec\"\n[deploy]\nstrategy = \"recreate\"\n[[routes]]\nport = 8080\ndomains = [\"rec.example.com\"]\n[web]\nhealthcheck = \"/health\"\n")
		_, err := eng.Deploy(ctx, Request{ManifestRaw: mV2, Image: "localhost/sublet-rec:v2", LocalImage: true})
		return err
	case "stopped_deploy":
		mV2 := []byte("app = \"st\"\n[deploy]\nstrategy = \"blue-green\"\n[[routes]]\nport = 8080\ndomains = [\"st.example.com\"]\n[web]\nhealthcheck = \"/health\"\n")
		_, err := eng.Deploy(ctx, Request{ManifestRaw: mV2, Image: "localhost/sublet-st:v2", LocalImage: true})
		return err
	case "purge":
		return eng.Remove(ctx, "pg", true)
	default:
		return fmt.Errorf("unknown crash scenario %q", scenario)
	}
}

// TestCrashChildHelper is the subprocess entry point for real SIGKILL barrier tests.
func TestCrashChildHelper(t *testing.T) {
	if os.Getenv("SUBLET_CRASH_HELPER") != "1" {
		return
	}
	dir := os.Getenv("SUBLET_CRASH_DIR")
	scenario := os.Getenv("SUBLET_CRASH_SCENARIO")
	targetStep, err := strconv.Atoi(os.Getenv("SUBLET_CRASH_AT_STEP"))
	if err != nil || targetStep < 1 {
		t.Fatalf("invalid SUBLET_CRASH_AT_STEP=%q: %v", os.Getenv("SUBLET_CRASH_AT_STEP"), err)
	}

	readyPipe := os.NewFile(3, "ready")
	if readyPipe == nil {
		t.Fatal("missing fd 3 readiness pipe")
	}

	dirs := fixtureDirs(dir)
	eng, _ := openCrashEngine(t, dirs, false)

	step := 0
	registerCrashBarriers(t, dirs, eng, func(b BarrierID) {
		step++
		if step != targetStep {
			return
		}
		line, mErr := json.Marshal(b)
		if mErr != nil {
			t.Fatalf("marshal barrier: %v", mErr)
		}
		line = append(line, '\n')
		_, _ = readyPipe.Write(line)
		_ = readyPipe.Close()
		// Block indefinitely until the parent sends SIGKILL (no Go defers run).
		select {}
	})

	if err := runCrashScenario(t.Context(), eng, scenario); err != nil {
		t.Fatalf("scenario %q exited before step %d (reached %d): %v", scenario, targetStep, step, err)
	}
	t.Fatalf("scenario %q finished at step %d without reaching target step %d", scenario, step, targetStep)
}

func traceScenarioBarriers(t *testing.T, setupDir, scenario string) ([]BarrierID, CrashObservation) {
	t.Helper()
	traceRoot := t.TempDir()
	if err := copyDir(setupDir, traceRoot); err != nil {
		t.Fatalf("copyDir for trace: %v", err)
	}
	dirs := fixtureDirs(traceRoot)
	eng, inner := openCrashEngine(t, dirs, false)

	var trace []BarrierID
	registerCrashBarriers(t, dirs, eng, func(b BarrierID) {
		trace = append(trace, b)
	})
	if err := runCrashScenario(t.Context(), eng, scenario); err != nil {
		t.Fatalf("trace scenario %q failed: %v", scenario, err)
	}
	if len(trace) == 0 {
		t.Fatalf("trace scenario %q recorded 0 barriers", scenario)
	}
	app := scenarioAppName(scenario)
	target := ObserveApp(t, eng.Store, eng.Traefik, eng.Backend.Systemd(), inner, app)
	return trace, target
}

func scenarioAppName(scenario string) string {
	switch scenario {
	case "first_alloc":
		return "allocapp"
	case "blue_green_move":
		return "bg"
	case "recreate":
		return "rec"
	case "stopped_deploy":
		return "st"
	case "purge":
		return "pg"
	default:
		return ""
	}
}

func spawnAndKillAtStep(t *testing.T, stepDir, scenario string, step int, want BarrierID) BarrierID {
	t.Helper()
	rPipe, wPipe, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	defer rPipe.Close()

	cmd := exec.Command(os.Args[0], "-test.run=^TestCrashChildHelper$")
	cmd.Env = append(os.Environ(),
		"SUBLET_CRASH_HELPER=1",
		"SUBLET_CRASH_DIR="+stepDir,
		"SUBLET_CRASH_SCENARIO="+scenario,
		"SUBLET_CRASH_AT_STEP="+strconv.Itoa(step),
	)
	cmd.ExtraFiles = []*os.File{wPipe}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	cmd.Stdout = &stderr

	if err := cmd.Start(); err != nil {
		_ = wPipe.Close()
		t.Fatalf("start child at step %d: %v", step, err)
	}
	_ = wPipe.Close()

	type readResult struct {
		line string
		err  error
	}
	ch := make(chan readResult, 1)
	go func() {
		line, rErr := bufio.NewReader(rPipe).ReadString('\n')
		ch <- readResult{line: line, err: rErr}
	}()

	var gotLine string
	select {
	case res := <-ch:
		if res.err != nil && !errors.Is(res.err, io.EOF) {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			t.Fatalf("read barrier pipe step %d: %v\nchild output:\n%s", step, res.err, stderr.String())
		}
		gotLine = strings.TrimSpace(res.line)
	case <-time.After(10 * time.Second):
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("timeout waiting for child at step %d (%s)\nchild output:\n%s", step, want.key(), stderr.String())
	}

	if gotLine == "" {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("child exited before barrier step %d (%s)\nchild output:\n%s", step, want.key(), stderr.String())
	}

	var got BarrierID
	if err := json.Unmarshal([]byte(gotLine), &got); err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("unmarshal barrier %q: %v", gotLine, err)
	}
	if !got.sameBoundary(want) {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("step %d barrier mismatch: got %s, want %s", step, got.key(), want.key())
	}

	if err := cmd.Process.Kill(); err != nil {
		t.Fatalf("SIGKILL child at step %d: %v", step, err)
	}
	waitErr := cmd.Wait()
	if waitErr == nil {
		t.Fatalf("expected non-zero exit after SIGKILL at step %d", step)
	}
	return got
}

func isDomainConflictErr(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "already claimed") ||
		strings.Contains(msg, "in-flight") ||
		strings.Contains(msg, "pending claim") ||
		strings.Contains(msg, "domain")
}

// probeSiblingClaimIsolated copies crashedDir into a fresh probe directory so ClaimDomains'
// repair-on-conflict writes can never mutate the directory passed to recovery.
func probeSiblingClaimIsolated(t *testing.T, crashedDir string, domains []string) error {
	t.Helper()
	probeRoot := t.TempDir()
	if err := copyDir(crashedDir, probeRoot); err != nil {
		t.Fatalf("copyDir for sibling probe: %v", err)
	}
	eng, _ := openCrashEngine(t, fixtureDirs(probeRoot), false)
	claimID, err := eng.Store.ClaimDomains("sibling", domains)
	if err == nil && claimID != "" {
		_ = eng.Store.ReleaseDomainClaim(claimID)
	}
	return err
}

func assertTempExistsAtAfterTemp(t *testing.T, dirs crashFixtureDirs, eng *Engine, b BarrierID) string {
	t.Helper()
	if b.Stage != string(atomicfile.StageAfterTempWrite) {
		return ""
	}
	p := fullTmpPath(dirs, eng, b)
	if p == "" {
		t.Fatalf("empty fullTmpPath for %+v", b)
	}
	if _, err := os.Stat(p); err != nil {
		t.Fatalf("expected orphaned temp %q on disk after SIGKILL at %s: %v", p, b.key(), err)
	}
	return p
}

// verifyRemoveTempsAfterParity exercises the next locked write ONLY after recovery parity has
// already been verified, and strictly for basenames with a RemoveTempsFor contract.
func verifyRemoveTempsAfterParity(t *testing.T, eng *Engine, app string, b BarrierID, tmpOnDisk string) {
	t.Helper()
	if tmpOnDisk == "" {
		return
	}
	base := filepath.Base(b.RelPath)
	switch {
	case b.RootRole == "state" && base == "meta.toml":
		err := eng.Store.WithExistingApp(app, func(tx *state.AppTx) error {
			return tx.SaveMeta(tx.Meta())
		})
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, state.ErrAppNotFound) {
			err = eng.Store.WithEnsuredApp(app, eng.Backend.UIDOffsetForApp, func(*state.AppTx) error {
				return nil
			})
		}
		if err != nil {
			t.Fatalf("next locked SaveMeta for temp cleanup: %v", err)
		}
	case b.RootRole == "state" && base == ".alloc.state":
		claimID, err := eng.Store.ClaimDomains("temp-cleaner", []string{"temp-cleaner.example.com"})
		if err != nil {
			t.Fatalf("next locked ClaimDomains for temp cleanup: %v", err)
		}
		if err := eng.Store.ReleaseDomainClaim(claimID); err != nil {
			t.Fatalf("ReleaseDomainClaim for temp cleanup: %v", err)
		}
	case b.RootRole == "state" && base == state.UIDMapFileName:
		if err := eng.Store.SyncEgressUIDMap(); err != nil {
			t.Fatalf("next locked SyncEgressUIDMap for temp cleanup: %v", err)
		}
	case b.RootRole == "traefik" && strings.HasSuffix(base, ".yml"):
		raw, err := eng.Traefik.ReadRaw(app)
		if err == nil {
			if wErr := eng.Traefik.WriteRaw(app, raw); wErr != nil {
				t.Fatalf("next WriteRaw for temp cleanup: %v", wErr)
			}
		} else if errors.Is(err, os.ErrNotExist) {
			if rErr := eng.Traefik.RemoveApp(app); rErr != nil {
				t.Fatalf("next RemoveApp for temp cleanup: %v", rErr)
			}
		}
	default:
		// Release snapshots and Quadlet units do not have a next-write RemoveTempsFor contract.
		return
	}
	if _, err := os.Stat(tmpOnDisk); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected orphaned temp %q removed by next locked write, stat err=%v", tmpOnDisk, err)
	}
}

func assertRunningParity(t *testing.T, eng *Engine, obs CrashObservation, app string, checkContainerHash bool) {
	t.Helper()
	if !obs.Exists || obs.MetaCorrupt || obs.Status != state.StatusRunning {
		t.Fatalf("expected healthy StatusRunning, got %+v", obs)
	}
	if !obs.RouteExists || obs.RouteCorrupt || obs.RouteMaintenance {
		t.Fatalf("expected active non-maintenance route, got %+v", obs)
	}
	if obs.RouteUpstreamPort != obs.ActivePort {
		t.Fatalf("route port %d != active port %d", obs.RouteUpstreamPort, obs.ActivePort)
	}
	activeWeb := quadlet.WebUnitFile(app, obs.ActiveSlot)
	inactiveWeb := quadlet.WebUnitFile(app, obs.ActiveSlot.Other())
	u, ok := obs.Units[activeWeb]
	if !ok || !u.HasInstall {
		t.Fatalf("active web unit %s missing or lacks [Install]: %+v", activeWeb, obs.Units)
	}
	if _, stray := obs.Units[inactiveWeb]; stray {
		t.Fatalf("inactive web unit %s still present after recovery", inactiveWeb)
	}
	if checkContainerHash {
		gotHash := obs.RunningUnitHashes[obs.ActiveSlot]
		if gotHash == "" || gotHash != u.Hash {
			t.Fatalf("running container unit_hash %q != committed unit hash %q (slot=%s)", gotHash, u.Hash, obs.ActiveSlot)
		}
	}
	if _, mapped := obs.UIDMapApps[app]; !mapped {
		t.Fatalf("app %q missing from uidmap.json: %v", app, obs.UIDMapApps)
	}
	if len(obs.PendingClaims) != 0 {
		t.Fatalf("expected dead pending claims pruned after recovery, got %+v", obs.PendingClaims)
	}
	for _, d := range obs.RouteDomains {
		if obs.CommittedDomains[d] != app {
			t.Fatalf("committed domain %q owned by %q, want %q", d, obs.CommittedDomains[d], app)
		}
	}
	if eng != nil {
		// Verify no stray committed domains remain for app beyond route domains.
		for d, owner := range obs.CommittedDomains {
			if owner == app && !slices.Contains(obs.RouteDomains, d) {
				t.Fatalf("stale committed domain %q still owned by %q (route=%v)", d, app, obs.RouteDomains)
			}
		}
	}
}

func recoverAndAssertIdempotent(t *testing.T, eng *Engine, inner *backendtest.Runner, app string) CrashObservation {
	t.Helper()
	if err := eng.ReconcilePrestart(t.Context(), app); err != nil {
		t.Fatalf("ReconcilePrestart(%q): %v", app, err)
	}
	if err := eng.ReconcileConverge(t.Context()); err != nil {
		t.Fatalf("ReconcileConverge: %v", err)
	}
	after1 := ObserveApp(t, eng.Store, eng.Traefik, eng.Backend.Systemd(), inner, app)

	if err := eng.ReconcilePrestart(t.Context(), app); err != nil {
		t.Fatalf("second ReconcilePrestart(%q): %v", app, err)
	}
	if err := eng.ReconcileConverge(t.Context()); err != nil {
		t.Fatalf("second ReconcileConverge: %v", err)
	}
	after2 := ObserveApp(t, eng.Store, eng.Traefik, eng.Backend.Systemd(), inner, app)
	if !EqualCrashObservation(after1, after2) {
		t.Fatalf("second reconcile changed observation:\nafter1=%+v\nafter2=%+v", after1, after2)
	}
	return after1
}

func TestStutteringSIGKILLFirstAllocation(t *testing.T) {
	setupDir := t.TempDir()
	trace, _ := traceScenarioBarriers(t, setupDir, "first_alloc")

	for idx, want := range trace {
		step := idx + 1
		t.Run(fmt.Sprintf("step_%02d_%s", step, want.key()), func(t *testing.T) {
			t.Parallel()
			stepDir := t.TempDir()
			if err := copyDir(setupDir, stepDir); err != nil {
				t.Fatal(err)
			}
			got := spawnAndKillAtStep(t, stepDir, "first_alloc", step, want)
			dirs := fixtureDirs(stepDir)
			eng, inner := openCrashEngine(t, dirs, true)
			tmpOnDisk := assertTempExistsAtAfterTemp(t, dirs, eng, got)

			pre := ObserveApp(t, eng.Store, eng.Traefik, eng.Backend.Systemd(), inner, "allocapp")
			resolver := egress.NewUIDResolver(100000, 65536*100, filepath.Join(dirs.baseDir, state.EgressUIDMapDirName))
			hostUID := uint32(100000 + eng.Backend.UIDOffsetForApp(1) - 1)
			_, mappedBefore := resolver.Lookup(hostUID)

			after := recoverAndAssertIdempotent(t, eng, inner, "allocapp")
			_, mappedAfter := resolver.Lookup(hostUID)

			switch {
			case !pre.Exists:
				// Before meta.toml rename: no committed identity; must remain unmapped.
				if mappedBefore || mappedAfter {
					t.Fatalf("pre-meta crash must stay unmapped: before=%t after=%t", mappedBefore, mappedAfter)
				}
				if _, ok := after.UIDMapApps["allocapp"]; ok {
					t.Fatalf("pre-meta crash unexpectedly appeared in uidmap.json: %v", after.UIDMapApps)
				}
			case !mappedBefore:
				// Between meta.toml rename and uidmap.json rename: repaired by ReconcileConverge.
				if !mappedAfter || after.UIDMapApps["allocapp"] < 1 {
					t.Fatalf("expected uidmap repaired after recovery: mappedAfter=%t uidmap=%v", mappedAfter, after.UIDMapApps)
				}
				// Second app allocation must not collide on ID or ports even if .alloc.state was unbumped.
				if err := eng.Store.WithEnsuredAppPorts("allocapp2", eng.Backend.UIDOffsetForApp, []int{8080}, func(tx *state.AppTx) error {
					m2 := tx.Meta()
					p2 := firstPortPair(m2)
					if m2.ID == 1 || p2.PortA == after.PortA || p2.PortB == after.PortB {
						return fmt.Errorf("second app collided with recovered first app: m2=%+v first=%+v", m2, after)
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			default:
				// After uidmap.json rename: already mapped and preserved.
				if !mappedAfter || after.UIDMapApps["allocapp"] < 1 {
					t.Fatalf("expected uidmap preserved after recovery: mappedAfter=%t uidmap=%v", mappedAfter, after.UIDMapApps)
				}
			}
			verifyRemoveTempsAfterParity(t, eng, "allocapp", got, tmpOnDisk)
		})
	}
}

func TestStutteringSIGKILLBlueGreenDomainMove(t *testing.T) {
	setupDir := t.TempDir()
	setupDirs := fixtureDirs(setupDir)
	setupEng, setupInner := openCrashEngine(t, setupDirs, false)
	mV1 := []byte("app = \"bg\"\n[deploy]\nstrategy = \"blue-green\"\n[[routes]]\nport = 8080\ndomains = [\"old.example.com\"]\n[web]\nhealthcheck = \"/health\"\n")
	if _, err := setupEng.Deploy(t.Context(), Request{ManifestRaw: mV1, Image: "localhost/sublet-bg:v1", LocalImage: true}); err != nil {
		t.Fatalf("setup deploy v1: %v", err)
	}
	before := ObserveApp(t, setupEng.Store, setupEng.Traefik, setupEng.Backend.Systemd(), setupInner, "bg")
	trace, target := traceScenarioBarriers(t, setupDir, "blue_green_move")

	for idx, want := range trace {
		step := idx + 1
		t.Run(fmt.Sprintf("step_%02d_%s", step, want.key()), func(t *testing.T) {
			t.Parallel()
			stepDir := t.TempDir()
			if err := copyDir(setupDir, stepDir); err != nil {
				t.Fatal(err)
			}
			got := spawnAndKillAtStep(t, stepDir, "blue_green_move", step, want)
			dirs := fixtureDirs(stepDir)

			// Isolated sibling probe before recovery: active committed domain must remain fenced.
			probeDomain := "old.example.com"
			probeEng, _ := openCrashEngine(t, dirs, false)
			preProbe := ObserveApp(t, probeEng.Store, probeEng.Traefik, probeEng.Backend.Systemd(), nil, "bg")
			if preProbe.ActiveReleaseID == target.ActiveReleaseID {
				probeDomain = "new.example.com"
			}
			if err := probeSiblingClaimIsolated(t, stepDir, []string{probeDomain}); !isDomainConflictErr(err) {
				t.Fatalf("expected sibling claim on %q fenced at step %d (%s), got err=%v", probeDomain, step, got.key(), err)
			}

			// Reopen untouched crash dir in CLI-crash mode (containers still running).
			eng, inner := openCrashEngine(t, dirs, false)
			tmpOnDisk := assertTempExistsAtAfterTemp(t, dirs, eng, got)

			pre := ObserveApp(t, eng.Store, eng.Traefik, eng.Backend.Systemd(), inner, "bg")
			if err := checkBlueGreenTransition(before, pre, target); err != nil {
				t.Fatalf("step %d (%s) violated blue-green invariant: %v", step, got.key(), err)
			}

			after := recoverAndAssertIdempotent(t, eng, inner, "bg")
			assertRunningParity(t, eng, after, "bg", true)
			if pre.ActiveReleaseID == before.ActiveReleaseID && after.ActiveReleaseID != before.ActiveReleaseID {
				t.Fatalf("pre-SaveMeta crash recovered %q instead of %q", after.ActiveReleaseID, before.ActiveReleaseID)
			}
			if pre.ActiveReleaseID == target.ActiveReleaseID && after.ActiveReleaseID != target.ActiveReleaseID {
				t.Fatalf("post-SaveMeta crash recovered %q instead of %q", after.ActiveReleaseID, target.ActiveReleaseID)
			}
			verifyRemoveTempsAfterParity(t, eng, "bg", got, tmpOnDisk)
		})
	}
}

func TestStutteringSIGKILLRecreate(t *testing.T) {
	setupDir := t.TempDir()
	setupDirs := fixtureDirs(setupDir)
	setupEng, setupInner := openCrashEngine(t, setupDirs, false)
	mV1 := []byte("app = \"rec\"\n[deploy]\nstrategy = \"recreate\"\n[[routes]]\nport = 8080\ndomains = [\"rec.example.com\"]\n[web]\nhealthcheck = \"/health\"\n")
	if _, err := setupEng.Deploy(t.Context(), Request{ManifestRaw: mV1, Image: "localhost/sublet-rec:v1", LocalImage: true}); err != nil {
		t.Fatalf("setup deploy v1: %v", err)
	}
	before := ObserveApp(t, setupEng.Store, setupEng.Traefik, setupEng.Backend.Systemd(), setupInner, "rec")
	trace, target := traceScenarioBarriers(t, setupDir, "recreate")

	webUnit := quadlet.WebUnitFile("rec", before.ActiveSlot)
	if before.Units[webUnit].Hash == target.Units[webUnit].Hash {
		t.Fatal("expected distinct v1/v2 unit hashes for recreate test")
	}

	for idx, want := range trace {
		step := idx + 1
		t.Run(fmt.Sprintf("step_%02d_%s", step, want.key()), func(t *testing.T) {
			t.Parallel()
			stepDir := t.TempDir()
			if err := copyDir(setupDir, stepDir); err != nil {
				t.Fatal(err)
			}
			got := spawnAndKillAtStep(t, stepDir, "recreate", step, want)
			dirs := fixtureDirs(stepDir)

			// CLI-crash mode (reboot=false) so stale candidate containers remain running if not restarted by recovery.
			eng, inner := openCrashEngine(t, dirs, false)
			tmpOnDisk := assertTempExistsAtAfterTemp(t, dirs, eng, got)

			pre := ObserveApp(t, eng.Store, eng.Traefik, eng.Backend.Systemd(), inner, "rec")
			if err := checkRecreateTransition(before, pre, target); err != nil {
				t.Fatalf("step %d (%s) violated recreate invariant: %v", step, got.key(), err)
			}

			after := recoverAndAssertIdempotent(t, eng, inner, "rec")
			assertRunningParity(t, eng, after, "rec", true)
			verifyRemoveTempsAfterParity(t, eng, "rec", got, tmpOnDisk)
		})
	}
}

func TestStutteringSIGKILLStoppedDeploy(t *testing.T) {
	setupDir := t.TempDir()
	setupDirs := fixtureDirs(setupDir)
	setupEng, _ := openCrashEngine(t, setupDirs, false)
	mV1 := []byte("app = \"st\"\n[deploy]\nstrategy = \"blue-green\"\n[[routes]]\nport = 8080\ndomains = [\"st.example.com\"]\n[web]\nhealthcheck = \"/health\"\n")
	if _, err := setupEng.Deploy(t.Context(), Request{ManifestRaw: mV1, Image: "localhost/sublet-st:v1", LocalImage: true}); err != nil {
		t.Fatalf("setup deploy v1: %v", err)
	}
	if err := setupEng.Stop(t.Context(), "st"); err != nil {
		t.Fatalf("setup stop: %v", err)
	}
	trace, target := traceScenarioBarriers(t, setupDir, "stopped_deploy")

	for idx, want := range trace {
		step := idx + 1
		t.Run(fmt.Sprintf("step_%02d_%s", step, want.key()), func(t *testing.T) {
			t.Parallel()
			stepDir := t.TempDir()
			if err := copyDir(setupDir, stepDir); err != nil {
				t.Fatal(err)
			}
			got := spawnAndKillAtStep(t, stepDir, "stopped_deploy", step, want)
			dirs := fixtureDirs(stepDir)
			eng, inner := openCrashEngine(t, dirs, true)
			tmpOnDisk := assertTempExistsAtAfterTemp(t, dirs, eng, got)

			pre := ObserveApp(t, eng.Store, eng.Traefik, eng.Backend.Systemd(), inner, "st")
			if err := checkStoppedDeployTransition(pre, target); err != nil {
				t.Fatalf("step %d (%s) violated stopped-deploy invariant: %v", step, got.key(), err)
			}

			after := recoverAndAssertIdempotent(t, eng, inner, "st")
			if pre.Status == state.StatusStopped {
				if after.Status != state.StatusStopped || after.RouteExists {
					t.Fatalf("pre-SaveMeta stopped crash must stay stopped without route, got %+v", after)
				}
				inactiveWeb := quadlet.WebUnitFile("st", after.ActiveSlot.Other())
				if _, stray := after.Units[inactiveWeb]; stray {
					t.Fatalf("uncommitted candidate unit %s survived recovery", inactiveWeb)
				}
				for name, u := range after.Units {
					if strings.HasSuffix(name, ".container") && u.HasInstall {
						t.Fatalf("stopped app unit %s still has [Install]", name)
					}
				}
			} else {
				assertRunningParity(t, eng, after, "st", true)
			}
			verifyRemoveTempsAfterParity(t, eng, "st", got, tmpOnDisk)
		})
	}
}

func TestStutteringSIGKILLPurge(t *testing.T) {
	setupDir := t.TempDir()
	setupDirs := fixtureDirs(setupDir)
	setupEng, _ := openCrashEngine(t, setupDirs, false)
	mV1 := []byte("app = \"pg\"\n[[routes]]\nport = 8080\ndomains = [\"pg.example.com\"]\n[web]\nhealthcheck = \"/health\"\n")
	if _, err := setupEng.Deploy(t.Context(), Request{ManifestRaw: mV1, Image: "localhost/sublet-pg:v1", LocalImage: true}); err != nil {
		t.Fatalf("setup deploy v1: %v", err)
	}
	// Seed an unrelated live pending claim owned by the parent test process (alive throughout child SIGKILL).
	liveClaimID, err := setupEng.Store.ClaimDomains("other", []string{"other.example.com"})
	if err != nil {
		t.Fatalf("ClaimDomains(other): %v", err)
	}
	trace, _ := traceScenarioBarriers(t, setupDir, "purge")

	for idx, want := range trace {
		step := idx + 1
		t.Run(fmt.Sprintf("step_%02d_%s", step, want.key()), func(t *testing.T) {
			t.Parallel()
			stepDir := t.TempDir()
			if err := copyDir(setupDir, stepDir); err != nil {
				t.Fatal(err)
			}
			got := spawnAndKillAtStep(t, stepDir, "purge", step, want)
			dirs := fixtureDirs(stepDir)

			// Inspect untouched pre-recovery state first.
			eng, inner := openCrashEngine(t, dirs, false)
			tmpOnDisk := assertTempExistsAtAfterTemp(t, dirs, eng, got)
			pre := ObserveApp(t, eng.Store, eng.Traefik, eng.Backend.Systemd(), inner, "pg")
			if err := checkPurgeTransition(pre); err != nil {
				t.Fatalf("step %d (%s) violated purge invariant: %v", step, got.key(), err)
			}

			// Isolated sibling probe: fenced while route exists, reclaimable after route removal.
			probeErr := probeSiblingClaimIsolated(t, stepDir, []string{"pg.example.com"})
			if pre.RouteExists {
				if !isDomainConflictErr(probeErr) {
					t.Fatalf("expected domain fenced while route exists at step %d (%s), got err=%v", step, got.key(), probeErr)
				}
			} else if probeErr != nil {
				t.Fatalf("expected domain reclaimable after route removal at step %d (%s), got err=%v", step, got.key(), probeErr)
			}

			// Branch retry expectations on whether residual state exists pre-retry.
			appDirExists, _ := eng.Store.AppDirExists("pg")
			_, hasUIDMap := pre.UIDMapApps["pg"]
			hasDomain := pre.CommittedDomains["pg.example.com"] == "pg"
			hasResidual := pre.Exists || appDirExists || pre.RouteExists || len(pre.Units) > 0 || hasUIDMap || hasDomain

			err1 := eng.Remove(t.Context(), "pg", true)
			if hasResidual {
				if err1 != nil {
					t.Fatalf("first purge retry failed with residual state at step %d (%s): %v", step, got.key(), err1)
				}
			} else if !errors.Is(err1, state.ErrAppNotFound) {
				t.Fatalf("already-complete purge first retry = %v, want ErrAppNotFound", err1)
			}
			after1 := ObserveApp(t, eng.Store, eng.Traefik, eng.Backend.Systemd(), inner, "pg")
			if after1.Exists || after1.RouteExists || len(after1.Units) != 0 || after1.UIDMapApps["pg"] != 0 || after1.CommittedDomains["pg.example.com"] == "pg" {
				t.Fatalf("incomplete purge cleanup after retry: %+v", after1)
			}
			if _, ok := after1.PendingClaims[liveClaimID]; !ok {
				t.Fatalf("unrelated live pending claim %q was lost during purge retry: %+v", liveClaimID, after1.PendingClaims)
			}

			// Second retry must always be an idempotent no-op.
			if err2 := eng.Remove(t.Context(), "pg", true); !errors.Is(err2, state.ErrAppNotFound) {
				t.Fatalf("second purge retry = %v, want ErrAppNotFound", err2)
			}
			if cleaned, fErr := eng.Store.FinalizeOrRecoverPurge("pg"); fErr != nil || cleaned {
				t.Fatalf("FinalizeOrRecoverPurge second retry = (%t, %v), want (false, nil)", cleaned, fErr)
			}
			after2 := ObserveApp(t, eng.Store, eng.Traefik, eng.Backend.Systemd(), inner, "pg")
			if !EqualCrashObservation(after1, after2) {
				t.Fatalf("second purge retry changed observation:\nafter1=%+v\nafter2=%+v", after1, after2)
			}
			verifyRemoveTempsAfterParity(t, eng, "pg", got, tmpOnDisk)
		})
	}
}
