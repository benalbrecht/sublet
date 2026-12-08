package deploy

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"hegel.dev/go/hegel"

	"github.com/benalbrecht/sublet/internal/atomicfile"
	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/backend/backendtest"
	"github.com/benalbrecht/sublet/internal/manifest"
	"github.com/benalbrecht/sublet/internal/quadlet"
	"github.com/benalbrecht/sublet/internal/secrets"
	"github.com/benalbrecht/sublet/internal/state"
	"github.com/benalbrecht/sublet/internal/state/statetest"
	"github.com/benalbrecht/sublet/internal/telemetry"
	"github.com/benalbrecht/sublet/internal/traefik"
)

type faultMode int

const (
	faultNone faultMode = iota
	faultHealthcheck
	faultReleaseHook
	faultStartWeb
	faultWorkerRestart
	faultDrain
	faultNetworkDrift
	faultSaveMeta
)

type statefulRunner struct {
	*backendtest.Runner
	failRelease      bool
	failStartWeb     bool
	failWorkerRes    bool
	failDrainSlot    state.Slot
	failDrainOnce    bool
	networkMissing   bool
	restartedNetwork bool
}

func (r *statefulRunner) Run(ctx context.Context, cmd backend.Cmd) (backend.Result, error) {
	if cmd.Name == "podman" && len(cmd.Args) >= 2 && cmd.Args[0] == "secret" {
		return r.Runner.Run(ctx, cmd)
	}
	if (cmd.Name == "podman" && len(cmd.Args) > 0 && cmd.Args[0] == "run" ||
		cmd.Name == "systemd-run" && slices.Contains(cmd.Args, "podman") && slices.Contains(cmd.Args, "run")) && r.failRelease {
		return backend.Result{}, errors.New("injected release hook failure")
	}
	if cmd.Name == "podman" && len(cmd.Args) >= 2 && cmd.Args[0] == "network" && cmd.Args[1] == "exists" && r.networkMissing {
		return backend.Result{}, errors.New("exit status 1: network missing")
	}
	if cmd.Name == "systemctl" && slices.Contains(cmd.Args, "stop") && r.failDrainSlot != "" {
		last := cmd.Args[len(cmd.Args)-1]
		if strings.HasSuffix(last, fmt.Sprintf("_web-%s.service", r.failDrainSlot)) {
			if r.failDrainOnce {
				r.failDrainSlot = ""
				r.failDrainOnce = false
			}
			return backend.Result{}, errors.New("injected old-slot drain failure")
		}
	}
	if cmd.Name == "systemctl" && (slices.Contains(cmd.Args, "start") || slices.Contains(cmd.Args, "restart")) {
		last := cmd.Args[len(cmd.Args)-1]
		if strings.HasSuffix(last, "_net-network.service") && slices.Contains(cmd.Args, "restart") {
			r.restartedNetwork = true
		}
		if strings.Contains(last, "_web-") && r.failStartWeb {
			r.failStartWeb = false
			return backend.Result{}, errors.New("injected web start failure")
		}
		if strings.Contains(last, "_worker-") && r.failWorkerRes {
			return backend.Result{}, errors.New("injected worker restart failure")
		}
	}
	return r.Runner.Run(ctx, cmd)
}

type appExpected struct {
	hasDeployed       bool
	stopped           bool // true when stopped explicitly or via recreate auto_rollback=false
	webUnitAbsent     bool // true when recreate auto_rollback=false removed the candidate web unit
	maintenance       bool
	successCount      int
	expectedSlot      state.Slot
	expectedPort      int
	expectedImage     string
	expectedID        int
	expectedUID       int
	expectedPortA     int
	expectedPortB     int
	hasWorker         bool
	hasCron           bool
	strayOldWebSlot   state.Slot // non-empty when a prior blue/green drain failed and preserved old web unit (without [Install])
	strayOldWebActive bool       // true while the stray old web unit is still running in systemd
	workerDrifted     bool       // true when a prior deploy hit faultWorkerRestart and left worker inactive
	secretValues      map[string]string
	secretsClean      bool
	eventCount        int
}

type deployStateMachine struct {
	t                *testing.T
	apps             []string // prefix-overlapping pair: ["api", "api-v2"]
	models           map[string]*appExpected
	eng              *Engine
	runner           *statefulRunner
	unitDir          string
	traefikDir       string
	unhealthyApp     string
	unhealthyImage   string
	failSaveMetaApp  string
	deploySeq        int
	allRawSecretVals map[string]struct{}
}

func (m *deployStateMachine) pickApp(tc hegel.TestCase) (string, *appExpected) {
	app := hegel.Draw(tc, hegel.SampledFrom(m.apps))
	return app, m.models[app]
}

func (m *deployStateMachine) RuleSetSecret(tc hegel.TestCase) {
	app, st := m.pickApp(tc)
	key := hegel.Draw(tc, hegel.SampledFrom([]string{"API_KEY", "DB_PASS", "WEBHOOK_SECRET"}))
	val := fmt.Sprintf("super-secret-%s-%s-%d", app, key, hegel.Draw(tc, hegel.Integers(1, 50)))

	var newName, prevName string
	if err := m.eng.Store.WithEnsuredApp(app, m.eng.Backend.UIDOffsetForApp, func(tx *state.AppTx) error {
		meta := tx.Meta()
		m.recordImmutableAlloc(tc, st, meta)
		var err error
		newName, prevName, err = m.eng.Secrets.Set(m.t.Context(), meta, key, secrets.NewSecretValue(val))
		if err != nil {
			return err
		}
		return tx.SaveMeta(meta)
	}); err != nil {
		tc.Errorf("SetSecret(%q, %q) failed: %v", app, key, err)
	}
	if strings.Contains(newName, val) {
		tc.Errorf("versioned secret name %q leaked raw secret value %q", newName, val)
	}
	st.secretValues[key] = val
	m.allRawSecretVals[val] = struct{}{}
	if prevName != "" && prevName != newName {
		st.secretsClean = false
	}
}

func (m *deployStateMachine) RuleUnsetSecret(tc hegel.TestCase) {
	app, st := m.pickApp(tc)
	if len(st.secretValues) == 0 {
		tc.Assume(false)
	}
	key := hegel.Draw(tc, hegel.SampledFrom(slices.Sorted(maps.Keys(st.secretValues))))
	var prevName string
	if err := m.eng.Store.WithExistingApp(app, func(tx *state.AppTx) error {
		meta := tx.Meta()
		var err error
		prevName, err = m.eng.Secrets.Unset(meta, key)
		if err != nil {
			return err
		}
		return tx.SaveMeta(meta)
	}); err != nil {
		tc.Errorf("UnsetSecret(%q, %q) failed: %v", app, key, err)
	}
	delete(st.secretValues, key)
	if prevName != "" {
		st.secretsClean = false
	}
}

func (m *deployStateMachine) RuleDeploy(tc hegel.TestCase) {
	app, st := m.pickApp(tc)
	strat := hegel.Draw(tc, hegel.SampledFrom([]manifest.Strategy{
		manifest.StrategyBlueGreen,
		manifest.StrategyRecreate,
	}))
	autoRollback := true
	if strat == manifest.StrategyRecreate {
		autoRollback = hegel.Draw(tc, hegel.Booleans())
	}
	withAddon := hegel.Draw(tc, hegel.Booleans())
	withWorker := hegel.Draw(tc, hegel.Booleans())
	withCron := hegel.Draw(tc, hegel.Booleans())
	withO11y := hegel.Draw(tc, hegel.Booleans())
	withRelease := hegel.Draw(tc, hegel.Booleans())
	withVolume := hegel.Draw(tc, hegel.Booleans())
	fault := hegel.Draw(tc, hegel.SampledFrom([]faultMode{
		faultNone, faultNone, faultNone,
		faultHealthcheck,
		faultReleaseHook,
		faultStartWeb,
		faultWorkerRestart,
		faultDrain,
		faultNetworkDrift,
		faultSaveMeta,
	}))
	if fault == faultReleaseHook && !withRelease {
		fault = faultNone
	}
	if fault == faultWorkerRestart && !withWorker {
		fault = faultNone
	}
	if fault == faultDrain && (!st.hasDeployed || st.webUnitAbsent || (strat == manifest.StrategyRecreate && st.stopped)) {
		fault = faultNone
	}
	if fault == faultSaveMeta && !st.hasDeployed {
		fault = faultNone
	}
	if fault == faultNetworkDrift && (!withAddon && !withWorker && !withCron && !withO11y) {
		fault = faultNone
	}

	m.deploySeq++
	img := fmt.Sprintf("localhost/sublet-%s:v%d", app, m.deploySeq)

	var b strings.Builder
	fmt.Fprintf(&b, "app = %q\n[[routes]]\nport = 3000\ndomains = [%q]\n", app, app+".example.com")
	fmt.Fprintf(&b, "[deploy]\nstrategy = %q\ndeploy_timeout = \"25ms\"\n", strat)
	if strat == manifest.StrategyRecreate && !autoRollback {
		b.WriteString("auto_rollback = false\n")
	}
	if withRelease {
		b.WriteString("release = \"npm run migrate\"\n")
	}
	b.WriteString("[web]\nhealthcheck = \"/healthz\"\n")
	if withVolume {
		b.WriteString("volumes = [\"uploads:/app/uploads\"]\n")
	}
	if withAddon {
		b.WriteString("[addons.redis]\nimage = \"docker.io/library/redis:7-alpine\"\n")
	}
	if withWorker {
		b.WriteString("[workers.default]\ncommand = \"npm run worker\"\n")
	}
	if withCron {
		b.WriteString("[cron.nightly]\non_calendar = \"daily\"\ncommand = \"npm run cleanup\"\n")
	}
	if withO11y {
		b.WriteString("[telemetry]\notlp = true\nmetrics_path = \"/metrics\"\n")
	}

	if fault == faultHealthcheck {
		m.unhealthyApp = app
		m.unhealthyImage = img
	} else {
		m.unhealthyApp = ""
		m.unhealthyImage = ""
	}
	m.runner.failRelease = fault == faultReleaseHook
	m.runner.failStartWeb = fault == faultStartWeb
	m.runner.failWorkerRes = fault == faultWorkerRestart
	m.runner.failDrainSlot = ""
	m.runner.failDrainOnce = false
	if fault == faultDrain {
		m.runner.failDrainSlot = st.expectedSlot
		m.runner.failDrainOnce = strat == manifest.StrategyRecreate
	}
	if fault == faultSaveMeta {
		m.failSaveMetaApp = app
	} else {
		m.failSaveMetaApp = ""
	}
	m.runner.networkMissing = fault == faultNetworkDrift
	m.runner.restartedNetwork = false

	prevDeployed := st.hasDeployed
	prevStopped := st.stopped
	prevSlot := st.expectedSlot

	res, err := m.eng.Deploy(m.t.Context(), Request{
		ManifestRaw: []byte(b.String()),
		Image:       img,
		LocalImage:  true,
		ImageUID:    1000,
		ImageGID:    1000,
	})
	st.eventCount++

	restartedNet := m.runner.restartedNetwork
	m.runner.failRelease = false
	m.runner.failStartWeb = false
	m.runner.failWorkerRes = false
	m.runner.failDrainSlot = ""
	m.runner.failDrainOnce = false
	m.runner.networkMissing = false
	m.unhealthyApp = ""
	m.unhealthyImage = ""
	m.failSaveMetaApp = ""

	meta, loadErr := m.eng.Store.LoadMeta(app)
	if loadErr != nil {
		tc.Errorf("LoadMeta(%q) after deploy: %v", app, loadErr)
	}
	m.recordImmutableAlloc(tc, st, meta)

	if fault == faultWorkerRestart || (fault == faultDrain && strat == manifest.StrategyBlueGreen) {
		// Post-commit convergence failure: returns *PostCommitWarningError while
		// live web + meta.toml reflect the new release AND best-effort convergence finishes.
		if _, ok := errors.AsType[*PostCommitWarningError](err); !ok {
			tc.Errorf("Deploy with post-commit fault=%d expected *PostCommitWarningError, got %v", fault, err)
		}
		if res == nil || res.Warning == "" {
			tc.Errorf("Deploy with post-commit fault=%d expected non-nil Result with Warning, got %+v", fault, res)
		}
		st.hasDeployed = true
		st.stopped = false
		st.webUnitAbsent = false
		st.successCount++
		st.expectedSlot = meta.ActiveSlot
		st.expectedPort = firstPortPair(meta).PortFor(meta.ActiveSlot)
		st.expectedImage = img
		st.hasWorker = withWorker
		st.hasCron = withCron
		if fault == faultDrain {
			st.strayOldWebSlot = prevSlot
			st.strayOldWebActive = !prevStopped
			st.workerDrifted = false
			st.secretsClean = false // surviving old web unit intentionally protects its referenced secrets
		} else {
			st.strayOldWebSlot = ""
			st.strayOldWebActive = false
			st.workerDrifted = true
			st.secretsClean = true
		}
		return
	}

	if fault == faultNetworkDrift {
		if err != nil {
			tc.Errorf("Deploy with faultNetworkDrift failed: %v", err)
		}
		if !restartedNet {
			tc.Errorf("Deploy with faultNetworkDrift did not restart app_%s_net-network.service", app)
		}
		fault = faultNone
	}

	if fault != faultNone {
		if err == nil {
			tc.Errorf("Deploy #%d with fault=%d unexpectedly succeeded: %+v", m.deploySeq, fault, res)
		}
		if strat == manifest.StrategyBlueGreen && prevDeployed && (fault == faultHealthcheck || fault == faultStartWeb || fault == faultSaveMeta) {
			// Blue-green failure explicitly stops the candidate web slot (which is the inactive/stray slot).
			st.strayOldWebActive = false
		}
		if strat == manifest.StrategyRecreate && prevDeployed && (fault == faultHealthcheck || fault == faultStartWeb || fault == faultReleaseHook || fault == faultDrain || fault == faultSaveMeta) {
			// Recreate stops all pre-existing app containers (including any stray inactive slot)
			// before entering the faulted stage; auto-rollback restarts only the active release.
			// On SaveMeta failure for an already-stopped app (priorStopped), rollbackBeforeCommit
			// restores the previous stopped unit snapshot rather than calling handleRecreateFailure.
			st.strayOldWebActive = false
			st.workerDrifted = false
			if (!autoRollback && (fault != faultSaveMeta || !prevStopped)) || st.webUnitAbsent {
				st.stopped = true
				st.webUnitAbsent = true
			}
		}
		return
	}

	if err != nil {
		tc.Errorf("healthy Deploy #%d for %q failed: %v", m.deploySeq, app, err)
	}
	if prevDeployed {
		switch strat {
		case manifest.StrategyBlueGreen:
			if res.ActiveSlot == prevSlot {
				tc.Errorf("blue-green deploy for %q did not alternate slot: stayed on %q", app, res.ActiveSlot)
			}
		case manifest.StrategyRecreate:
			if res.ActiveSlot != prevSlot {
				tc.Errorf("recreate deploy for %q unexpectedly changed slot: %q -> %q", app, prevSlot, res.ActiveSlot)
			}
		}
	}

	st.hasDeployed = true
	st.stopped = false
	st.webUnitAbsent = false
	st.successCount++
	st.expectedSlot = res.ActiveSlot
	st.expectedPort = firstActivePort(res.ActivePorts)
	st.expectedImage = img
	st.hasWorker = withWorker
	st.hasCron = withCron
	st.strayOldWebSlot = ""
	st.strayOldWebActive = false
	st.workerDrifted = false
	st.secretsClean = true
}

func (m *deployStateMachine) RuleToggleMaintenance(tc hegel.TestCase) {
	app, st := m.pickApp(tc)
	if !st.hasDeployed || st.stopped {
		tc.Assume(false)
	}
	next := hegel.Draw(tc, hegel.Booleans())
	if err := m.eng.SetMaintenance(m.t.Context(), app, next); err != nil {
		tc.Errorf("SetMaintenance(%q, %v) failed: %v", app, next, err)
	}
	st.maintenance = next
}

func (m *deployStateMachine) RuleStopAndStart(tc hegel.TestCase) {
	app, st := m.pickApp(tc)
	if !st.hasDeployed || st.webUnitAbsent {
		tc.Assume(false)
	}
	if !st.stopped {
		if err := m.eng.Stop(m.t.Context(), app); err != nil {
			tc.Errorf("Stop(%q) failed: %v", app, err)
		}
		st.stopped = true
		st.strayOldWebActive = false
		st.workerDrifted = false
	} else {
		if err := m.eng.Start(m.t.Context(), app); err != nil {
			tc.Errorf("Start(%q) failed: %v", app, err)
		}
		st.stopped = false
		st.workerDrifted = false
	}
}

func (m *deployStateMachine) RuleRollback(tc hegel.TestCase) {
	app, st := m.pickApp(tc)
	if st.successCount < 2 {
		tc.Assume(false)
	}
	prevSnap, prevRaw, err := m.eng.Store.PreviousRelease(app)
	if err != nil {
		tc.Assume(false)
	}
	prevManifest, err := manifest.Parse(prevRaw)
	if err != nil {
		tc.Errorf("parse previous release manifest: %v", err)
	}

	m.deploySeq++
	res, err := m.eng.Rollback(m.t.Context(), app, "", RollbackOptions{})
	st.eventCount++
	if err != nil {
		tc.Errorf("Rollback(%q) failed: %v", app, err)
	}
	if res.Event.Event != telemetry.EventRollback {
		tc.Errorf("Rollback event = %q, want %q", res.Event.Event, telemetry.EventRollback)
	}
	st.hasDeployed = true
	st.stopped = false
	st.webUnitAbsent = false
	st.successCount++
	st.expectedSlot = res.ActiveSlot
	st.expectedPort = firstActivePort(res.ActivePorts)
	st.expectedImage = prevSnap.Image
	st.hasWorker = len(prevManifest.Workers) > 0
	st.hasCron = len(prevManifest.Cron) > 0
	st.strayOldWebSlot = ""
	st.strayOldWebActive = false
	st.workerDrifted = false
	st.secretsClean = true
}

func (m *deployStateMachine) recordImmutableAlloc(tc hegel.TestCase, st *appExpected, meta *state.Meta) {
	pair := firstPortPair(meta)
	if st.expectedID == 0 {
		st.expectedID = meta.ID
		st.expectedUID = meta.UIDOffset
	}
	if st.expectedPortA == 0 && pair.PortA != 0 {
		st.expectedPortA = pair.PortA
		st.expectedPortB = pair.PortB
	}
	if meta.ID != st.expectedID || meta.UIDOffset != st.expectedUID ||
		(st.expectedPortA != 0 && (pair.PortA != st.expectedPortA || pair.PortB != st.expectedPortB)) {
		tc.Errorf("immutable allocation changed for %q: got (%d,%d,%d,%d), want (%d,%d,%d,%d)",
			meta.App, meta.ID, meta.UIDOffset, pair.PortA, pair.PortB,
			st.expectedID, st.expectedUID, st.expectedPortA, st.expectedPortB)
	}
}

func (m *deployStateMachine) InvariantDeploySafety(tc hegel.TestCase) {
	for _, app := range m.apps {
		st := m.models[app]
		meta, err := m.eng.Store.LoadMeta(app)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			tc.Errorf("LoadMeta(%q) failed: %v", app, err)
		}

		// 1. Metadata matches expected state.
		if st.hasDeployed {
			gotPort := firstPortPair(meta).PortFor(meta.ActiveSlot)
			if meta.ActiveSlot != st.expectedSlot || gotPort != st.expectedPort || meta.ActiveImage != st.expectedImage {
				tc.Errorf("%q metadata drifted: got slot=%s port=%d img=%s, want slot=%s port=%d img=%s",
					app, meta.ActiveSlot, gotPort, meta.ActiveImage,
					st.expectedSlot, st.expectedPort, st.expectedImage)
			}
		} else if meta.ActiveImage != "" {
			tc.Errorf("%q ActiveImage=%q set despite zero successful deploys", app, meta.ActiveImage)
		}

		// 2. Reboot-safety & unit content parity (web + worker + cron) strictly isolated per app!
		sd := m.eng.Backend.Systemd()
		units, err := quadlet.ListTargetUnits(sd, app)
		if err != nil {
			tc.Errorf("ListTargetUnits(%q) failed: %v", app, err)
		}
		var webUnits []string
		for _, name := range units {
			u, _ := quadlet.ParseUnitFile(name)
			if u.Role == "web" && u.Ext == ".container" {
				webUnits = append(webUnits, name)
			}
			dir := sd.UnitDir
			if u.Ext == ".timer" {
				dir = sd.TimerDir()
			}
			raw, readErr := os.ReadFile(filepath.Join(dir, name))
			if readErr == nil {
				content := string(raw)
				for secretVal := range m.allRawSecretVals {
					if strings.Contains(content, secretVal) {
						tc.Errorf("raw secret value %q leaked into Quadlet unit %q", secretVal, name)
					}
				}
				// Verify active container units match expectedImage and reboot [Install] invariants!
				strayUnit := ""
				if st.strayOldWebSlot != "" {
					strayUnit = quadlet.WebUnitFile(app, st.strayOldWebSlot)
				}
				if st.hasDeployed && !st.webUnitAbsent && u.Ext == ".container" && (u.Role == "web" || u.Role == "worker" || u.Role == "cron") {
					if name == strayUnit {
						// Failed-drain old web unit MUST have [Install] stripped so reboot cannot resurrect it.
						if strings.Contains(content, "[Install]") || strings.Contains(content, "WantedBy=default.target") {
							tc.Errorf("%q surviving old web unit %q still contains [Install]:\n%s", app, name, content)
						}
					} else {
						wantImgLine := "Image=" + st.expectedImage + "\n"
						if !strings.Contains(content, wantImgLine) {
							tc.Errorf("%q unit %q has wrong image (want %q):\n%s", app, name, st.expectedImage, content)
						}
						if u.Role == "web" && !st.stopped && !strings.Contains(content, "[Install]\nWantedBy=default.target") {
							tc.Errorf("%q active web unit %q missing [Install] while running:\n%s", app, name, content)
						}
					}
				}
			}
		}
		if st.hasDeployed && !st.webUnitAbsent {
			wantUnits := []string{quadlet.WebUnitFile(app, st.expectedSlot)}
			if st.strayOldWebSlot != "" {
				wantUnits = append(wantUnits, quadlet.WebUnitFile(app, st.strayOldWebSlot))
				slices.Sort(wantUnits)
			}
			if !slices.Equal(webUnits, wantUnits) {
				tc.Errorf("%q reboot-safety violated: web units = %v, want %v", app, webUnits, wantUnits)
			}
		} else if len(webUnits) > 0 {
			tc.Errorf("%q stale web units left on disk: %v", app, webUnits)
		}

		// 3. Traefik route invariant.
		routePath := filepath.Join(m.traefikDir, app+".yml")
		if st.hasDeployed && !st.stopped {
			routeRaw, err := os.ReadFile(routePath)
			if err != nil {
				tc.Errorf("%q missing traefik route: %v", app, err)
			}
			if st.maintenance {
				if !strings.Contains(string(routeRaw), "servers: []") {
					tc.Errorf("%q expected maintenance route (servers: []), got:\n%s", app, routeRaw)
				}
			} else {
				wantAddr := fmt.Sprintf("127.0.0.1:%d", st.expectedPort)
				if !strings.Contains(string(routeRaw), wantAddr) {
					tc.Errorf("%q traefik route does not point to active port %s:\n%s", app, wantAddr, routeRaw)
				}
			}
		} else if _, err := os.Stat(routePath); !errors.Is(err, os.ErrNotExist) {
			tc.Errorf("%q dangling traefik route while stopped/undeployed: %s", app, routePath)
		}

		// 4. Secret store integrity & hygiene.
		for k, secName := range meta.ActiveSecrets {
			if !m.runner.HasSecret(secName) {
				tc.Errorf("%q active secret %s (%s) missing from podman secret store", app, k, secName)
			}
		}
		if st.secretsClean {
			activeSet := make(map[string]struct{}, len(meta.ActiveSecrets))
			for _, secName := range meta.ActiveSecrets {
				activeSet[secName] = struct{}{}
			}
			for _, secName := range m.runner.SecretNames() {
				if strings.HasPrefix(secName, app+"_") {
					if _, keep := activeSet[secName]; !keep {
						tc.Errorf("%q obsolete secret %q was not pruned after successful deploy", app, secName)
					}
				}
			}
		}

		// 5. Telemetry wide-event count & secret hygiene.
		if m.eng.Telemetry != nil {
			events, err := m.eng.Telemetry.ReadDeploys(app, 0)
			if err != nil {
				tc.Errorf("ReadDeploys(%q) failed: %v", app, err)
			}
			if len(events) != st.eventCount {
				tc.Errorf("%q deploys.jsonl event count = %d, want %d", app, len(events), st.eventCount)
			}
		}
	}

	if m.eng.Telemetry != nil {
		if raw, err := os.ReadFile(filepath.Join(m.eng.Telemetry.Dir(), telemetry.DeploysFile)); err == nil {
			content := string(raw)
			for secretVal := range m.allRawSecretVals {
				if strings.Contains(content, secretVal) {
					tc.Errorf("raw secret value %q leaked into deploys.jsonl", secretVal)
				}
			}
		}
	}

	m.checkLiveStatusInvariant(tc)
}

func (m *deployStateMachine) unitHasImage(app, img string) bool {
	want := "Image=" + img + "\n"
	for _, slot := range []state.Slot{state.SlotBlue, state.SlotGreen} {
		raw, err := quadlet.ReadTargetUnit(m.eng.Backend.Systemd(), quadlet.WebUnitFile(app, slot))
		if err == nil && strings.Contains(string(raw), want) {
			return true
		}
	}
	return false
}

func (m *deployStateMachine) checkLiveStatusInvariant(tc hegel.TestCase) {
	apps, err := m.eng.Store.ListApps()
	if err != nil {
		tc.Errorf("ListApps() failed: %v", err)
		return
	}
	if len(apps) == 0 {
		return
	}
	live := QueryLiveStatus(m.t.Context(), m.eng.Backend.Systemd(), m.runner, apps)
	for _, meta := range apps {
		st := m.models[meta.App]
		if !st.hasDeployed {
			continue
		}
		ls, ok := live[meta.App]
		if !ok {
			tc.Errorf("QueryLiveStatus missing app %q", meta.App)
			continue
		}
		if st.stopped {
			if ls.Active == "active" {
				tc.Errorf("%q live status active while stopped: %+v", meta.App, ls)
			}
			if ls.Drifted {
				tc.Errorf("%q live status drifted while stopped: %+v", meta.App, ls)
			}
			continue
		}
		if ls.Active != "active" {
			tc.Errorf("%q live status = %q while running, want active: %+v", meta.App, ls.Active, ls)
		}
		if st.strayOldWebActive {
			if !ls.Drifted || !strings.Contains(ls.Display, "stray "+string(st.strayOldWebSlot)) {
				tc.Errorf("%q expected stray %s drift in live status, got %+v", meta.App, st.strayOldWebSlot, ls)
			}
		} else if !st.workerDrifted && ls.Drifted {
			tc.Errorf("%q unexpected live status drift while healthy: %+v", meta.App, ls)
		}
	}
}

func TestHegelDeployStateMachine(t *testing.T) {
	atomicfile.SetSkipSyncForTesting(t, true)
	telemetry.SetSkipSyncForTesting(t, true)
	hegel.Test(t, func(ht *hegel.T) {
		runner := &statefulRunner{Runner: backendtest.NewRunner()}
		apps := []string{"api", "api-v2"}
		sm := &deployStateMachine{
			t:    t,
			apps: apps,
			models: map[string]*appExpected{
				"api":    {secretValues: map[string]string{}},
				"api-v2": {secretValues: map[string]string{}},
			},
			runner:           runner,
			allRawSecretVals: map[string]struct{}{},
		}

		baseDir := t.TempDir()
		homeDir := t.TempDir()
		traefikDir := filepath.Join(baseDir, "traefik", "apps.d")

		store, err := statetest.Open(baseDir)
		if err != nil {
			ht.Fatalf("state.Open: %v", err)
		}
		defer func() { _ = store.Close() }()

		tw, err := traefik.Open(traefikDir)
		if err != nil {
			ht.Fatalf("traefik.Open: %v", err)
		}
		defer func() { _ = tw.Close() }()

		tel, err := telemetry.Open(filepath.Join(baseDir, "telemetry"))
		if err != nil {
			ht.Fatalf("telemetry.Open: %v", err)
		}
		defer func() { _ = tel.Close() }()

		b := backend.NewRootless(backend.RootlessConfig{RuntimeUID: 1001, HomeDir: homeDir, Runner: runner})
		runner.BindSystemd(b.Systemd())
		sm.eng = &Engine{
			Store:     store,
			Traefik:   tw,
			Telemetry: tel,
			Backend:   b,
			Runner:    runner,
			Secrets:   secrets.NewManager(b, runner),
			HTTPClient: &http.Client{Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
				if sm.unhealthyImage != "" && sm.unitHasImage(sm.unhealthyApp, sm.unhealthyImage) {
					return httpResp(http.StatusServiceUnavailable), nil
				}
				return httpResp(http.StatusOK), nil
			})},
			PollInterval: 2 * time.Millisecond,
			CutoverDelay: -1,
		}
		sm.unitDir = b.Systemd().UnitDir
		sm.traefikDir = traefikDir

		atomicfile.SetBeforeWriteHookForTesting(t, func(relPath string) error {
			if sm.failSaveMetaApp != "" && relPath == filepath.Join("apps", sm.failSaveMetaApp, "meta.toml") {
				sm.failSaveMetaApp = ""
				return errors.New("injected SaveMeta failure")
			}
			return nil
		})

		hegel.RunStateful(ht, sm,
			hegel.WithStatefulStepCount(14),
			hegel.WithAlwaysCheckInvariants("InvariantDeploySafety"),
		)
	}, hegel.WithTestCases(40))
}
