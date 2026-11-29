package deploy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"hegel.dev/go/hegel"

	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/manifest"
	"github.com/benalbrecht/sublet/internal/quadlet"
	"github.com/benalbrecht/sublet/internal/secrets"
	"github.com/benalbrecht/sublet/internal/state"
	"github.com/benalbrecht/sublet/internal/telemetry"
	"github.com/benalbrecht/sublet/internal/traefik"
)

type faultMode int

const (
	faultNone faultMode = iota
	faultHealthcheck
	faultReleaseHook
	faultStartWeb
)

type statefulRunner struct {
	secrets       map[string]string // secret name -> raw value
	failRelease   bool
	failStartWeb  bool
	activeWebUnit string
}

func (r *statefulRunner) Run(_ context.Context, cmd backend.Cmd) (backend.Result, error) {
	if cmd.Name == "podman" && len(cmd.Args) >= 2 && cmd.Args[0] == "secret" {
		switch cmd.Args[1] {
		case "exists":
			if _, ok := r.secrets[cmd.Args[2]]; ok {
				return backend.Result{}, nil
			}
			return backend.Result{}, errors.New("secret not found")
		case "create":
			raw, _ := io.ReadAll(cmd.Stdin)
			r.secrets[cmd.Args[2]] = string(raw)
			return backend.Result{}, nil
		case "ls":
			out := slices.Sorted(maps.Keys(r.secrets))
			return backend.Result{Stdout: strings.Join(out, "\n") + "\n"}, nil
		case "rm":
			delete(r.secrets, cmd.Args[2])
			return backend.Result{}, nil
		}
	}
	if cmd.Name == "podman" && len(cmd.Args) > 0 && cmd.Args[0] == "run" && r.failRelease {
		return backend.Result{}, errors.New("injected release hook failure")
	}
	if cmd.Name == "systemctl" && slices.Contains(cmd.Args, "start") {
		last := cmd.Args[len(cmd.Args)-1]
		if strings.Contains(last, "-web-") && r.failStartWeb {
			return backend.Result{}, errors.New("injected web start failure")
		}
	}
	return backend.Result{}, nil
}

type deployStateMachine struct {
	t          *testing.T
	app        string
	eng        *Engine
	runner     *statefulRunner
	unitDir    string
	traefikDir string

	healthy          bool
	hasDeployed      bool
	maintenance      bool
	deploySeq        int
	successCount     int
	expectedSlot     string
	expectedPort     int
	expectedImage    string
	expectedID       int
	expectedUID      int
	expectedPortA    int
	expectedPortB    int
	secretValues     map[string]string // key -> raw secret value currently active
	allRawSecretVals map[string]struct{}
	secretsClean     bool // true right after a successful deploy that pruned unused secrets
}

func (m *deployStateMachine) RuleSetSecret(tc hegel.TestCase) {
	key := hegel.Draw(tc, hegel.SampledFrom([]string{"API_KEY", "DB_PASS", "WEBHOOK_SECRET"}))
	val := fmt.Sprintf("super-secret-%s-%d", key, hegel.Draw(tc, hegel.Integers(1, 50)))

	meta, _, err := m.eng.Store.EnsureApp(m.app, m.eng.Backend.UIDOffsetForApp)
	if err != nil {
		tc.Errorf("EnsureApp failed: %v", err)
	}
	m.recordImmutableAlloc(tc, meta)

	newName, prevName, err := m.eng.Secrets.Set(m.t.Context(), meta, key, val)
	if err != nil {
		tc.Errorf("Secrets.Set(%q) failed: %v", key, err)
	}
	if strings.Contains(newName, val) {
		tc.Errorf("versioned secret name %q leaked raw secret value %q", newName, val)
	}
	if err := m.eng.Store.SaveMeta(meta); err != nil {
		tc.Errorf("SaveMeta after secret set failed: %v", err)
	}

	m.secretValues[key] = val
	m.allRawSecretVals[val] = struct{}{}
	if prevName != "" && prevName != newName {
		m.secretsClean = false
	}
	tc.Note(fmt.Sprintf("SetSecret %s -> %s (prev=%s)", key, newName, prevName))
}

func (m *deployStateMachine) RuleUnsetSecret(tc hegel.TestCase) {
	if len(m.secretValues) == 0 {
		tc.Assume(false)
	}
	key := hegel.Draw(tc, hegel.SampledFrom(slices.Sorted(maps.Keys(m.secretValues))))
	meta, err := m.eng.Store.LoadMeta(m.app)
	if err != nil {
		tc.Errorf("LoadMeta failed: %v", err)
	}
	prevName, err := m.eng.Secrets.Unset(meta, key)
	if err != nil {
		tc.Errorf("Secrets.Unset(%q) failed: %v", key, err)
	}
	if err := m.eng.Store.SaveMeta(meta); err != nil {
		tc.Errorf("SaveMeta after secret unset failed: %v", err)
	}
	delete(m.secretValues, key)
	if prevName != "" {
		m.secretsClean = false
	}
	tc.Note(fmt.Sprintf("UnsetSecret %s (prev=%s)", key, prevName))
}

func (m *deployStateMachine) RuleDeploy(tc hegel.TestCase) {
	strat := hegel.Draw(tc, hegel.SampledFrom([]manifest.Strategy{
		manifest.StrategyBlueGreen,
		manifest.StrategyRecreate,
	}))
	withAddon := hegel.Draw(tc, hegel.Booleans())
	withWorker := hegel.Draw(tc, hegel.Booleans())
	withCron := hegel.Draw(tc, hegel.Booleans())
	withRelease := hegel.Draw(tc, hegel.Booleans())
	withVolume := hegel.Draw(tc, hegel.Booleans())
	fault := hegel.Draw(tc, hegel.SampledFrom([]faultMode{
		faultNone, faultNone, faultNone, // bias toward healthy deploys so state evolves richly
		faultHealthcheck,
		faultReleaseHook,
		faultStartWeb,
	}))
	if fault == faultReleaseHook && !withRelease {
		fault = faultNone
	}

	m.deploySeq++
	img := fmt.Sprintf("localhost/sublet-%s:v%d", m.app, m.deploySeq)

	var b strings.Builder
	fmt.Fprintf(&b, "app = %q\ndomains = [%q]\n", m.app, m.app+".example.com")
	fmt.Fprintf(&b, "[deploy]\nstrategy = %q\ndeploy_timeout = \"25ms\"\n", strat)
	if withRelease {
		b.WriteString("release = \"npm run migrate\"\n")
	}
	b.WriteString("[web]\nport = 3000\nhealthcheck = \"/healthz\"\n")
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

	m.healthy = fault != faultHealthcheck
	m.runner.failRelease = fault == faultReleaseHook
	m.runner.failStartWeb = fault == faultStartWeb

	tc.Note(fmt.Sprintf("Deploy #%d strat=%s img=%s fault=%d addon=%v worker=%v cron=%v release=%v",
		m.deploySeq, strat, img, fault, withAddon, withWorker, withCron, withRelease))

	res, err := m.eng.Deploy(m.t.Context(), Request{
		ManifestRaw: []byte(b.String()),
		Image:       img,
		LocalImage:  true,
		ImageUID:    1000,
		ImageGID:    1000,
	})

	// Clear injected faults after the call so invariant checks inspect settled state cleanly.
	m.runner.failRelease = false
	m.runner.failStartWeb = false
	m.healthy = true

	if fault != faultNone {
		if err == nil {
			tc.Errorf("Deploy #%d with fault=%d unexpectedly succeeded: %+v", m.deploySeq, fault, res)
		}
		meta, loadErr := m.eng.Store.LoadMeta(m.app)
		if loadErr != nil {
			tc.Errorf("LoadMeta after failed deploy: %v", loadErr)
		}
		m.recordImmutableAlloc(tc, meta)
		return
	}

	if err != nil {
		tc.Errorf("healthy Deploy #%d failed: %v", m.deploySeq, err)
	}
	meta, loadErr := m.eng.Store.LoadMeta(m.app)
	if loadErr != nil {
		tc.Errorf("LoadMeta after deploy: %v", loadErr)
	}
	m.recordImmutableAlloc(tc, meta)

	// Verify blue-green alternates slots on subsequent deploys; recreate stays on active slot.
	if m.hasDeployed {
		switch strat {
		case manifest.StrategyBlueGreen:
			if res.ActiveSlot == m.expectedSlot {
				tc.Errorf("blue-green deploy did not alternate slot: stayed on %q", res.ActiveSlot)
			}
		case manifest.StrategyRecreate:
			if res.ActiveSlot != m.expectedSlot {
				tc.Errorf("recreate deploy unexpectedly changed slot: %q -> %q", m.expectedSlot, res.ActiveSlot)
			}
		}
	}

	m.hasDeployed = true
	m.successCount++
	m.expectedSlot = res.ActiveSlot
	m.expectedPort = res.ActivePort
	m.expectedImage = img
	m.secretsClean = true
}

func (m *deployStateMachine) RuleToggleMaintenance(tc hegel.TestCase) {
	if !m.hasDeployed {
		tc.Assume(false)
	}
	next := hegel.Draw(tc, hegel.Booleans())
	if err := m.eng.SetMaintenance(m.t.Context(), m.app, next); err != nil {
		tc.Errorf("SetMaintenance(%v) failed: %v", next, err)
	}
	m.maintenance = next
	tc.Note(fmt.Sprintf("SetMaintenance(%v)", next))
}

func (m *deployStateMachine) RuleRollback(tc hegel.TestCase) {
	if m.successCount < 2 {
		tc.Assume(false)
	}
	prevSnap, _, err := m.eng.Store.PreviousRelease(m.app)
	if err != nil {
		tc.Assume(false)
	}

	m.deploySeq++
	res, err := m.eng.Rollback(m.t.Context(), m.app, "")
	if err != nil {
		tc.Errorf("Rollback failed: %v", err)
	}
	if res.Event.Event != telemetry.EventRollback {
		tc.Errorf("Rollback event = %q, want %q", res.Event.Event, telemetry.EventRollback)
	}
	m.successCount++
	m.expectedSlot = res.ActiveSlot
	m.expectedPort = res.ActivePort
	m.expectedImage = prevSnap.Image
	m.secretsClean = true
	tc.Note(fmt.Sprintf("Rollback -> slot=%s img=%s", res.ActiveSlot, prevSnap.Image))
}

func (m *deployStateMachine) recordImmutableAlloc(tc hegel.TestCase, meta *state.Meta) {
	if m.expectedID == 0 {
		m.expectedID = meta.ID
		m.expectedUID = meta.UIDOffset
		m.expectedPortA = meta.PortA
		m.expectedPortB = meta.PortB
		return
	}
	if meta.ID != m.expectedID || meta.UIDOffset != m.expectedUID ||
		meta.PortA != m.expectedPortA || meta.PortB != m.expectedPortB {
		tc.Errorf("immutable allocation changed: got (%d,%d,%d,%d), want (%d,%d,%d,%d)",
			meta.ID, meta.UIDOffset, meta.PortA, meta.PortB,
			m.expectedID, m.expectedUID, m.expectedPortA, m.expectedPortB)
	}
}

func (m *deployStateMachine) InvariantDeploySafety(tc hegel.TestCase) {
	meta, err := m.eng.Store.LoadMeta(m.app)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	if err != nil {
		tc.Errorf("LoadMeta failed: %v", err)
	}

	// 1. Metadata matches last successful deploy.
	if m.hasDeployed {
		if meta.ActiveSlot != m.expectedSlot || meta.ActivePort() != m.expectedPort || meta.ActiveImage != m.expectedImage {
			tc.Errorf("active metadata drifted: got slot=%s port=%d img=%s, want slot=%s port=%d img=%s",
				meta.ActiveSlot, meta.ActivePort(), meta.ActiveImage,
				m.expectedSlot, m.expectedPort, m.expectedImage)
		}
	} else if meta.ActiveImage != "" {
		tc.Errorf("ActiveImage=%q set despite zero successful deploys", meta.ActiveImage)
	}

	// 2. Reboot-safety: at most ONE web slot Quadlet exists on disk, and once deployed it matches ActiveSlot.
	entries, err := os.ReadDir(m.unitDir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		tc.Errorf("ReadDir(%q) failed: %v", m.unitDir, err)
	}
	var webUnits []string
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, "app-"+m.app+"-web-") && strings.HasSuffix(name, ".container") {
			webUnits = append(webUnits, name)
		}
		// Never leak any raw secret value into any rendered Quadlet unit file.
		raw, readErr := os.ReadFile(filepath.Join(m.unitDir, name))
		if readErr == nil {
			content := string(raw)
			for secretVal := range m.allRawSecretVals {
				if strings.Contains(content, secretVal) {
					tc.Errorf("raw secret value %q leaked into Quadlet unit %q", secretVal, name)
				}
			}
		}
	}
	if m.hasDeployed {
		wantUnit := quadlet.WebUnitFile(m.app, m.expectedSlot)
		if !slices.Equal(webUnits, []string{wantUnit}) {
			tc.Errorf("reboot-safety violated: web units on disk = %v, want [%s]", webUnits, wantUnit)
		}
	} else if len(webUnits) > 0 {
		tc.Errorf("stale web units left on disk after failed initial deploy: %v", webUnits)
	}

	// 3. Traefik route invariant: once deployed, route either serves 503 maintenance
	// (servers: []) or points strictly to the active slot's port.
	routePath := filepath.Join(m.traefikDir, m.app+".yml")
	if m.hasDeployed {
		routeRaw, err := os.ReadFile(routePath)
		if err != nil {
			tc.Errorf("missing traefik route after deploy: %v", err)
		}
		if m.maintenance {
			if !strings.Contains(string(routeRaw), "servers: []") {
				tc.Errorf("expected maintenance route (servers: []), got:\n%s", routeRaw)
			}
		} else {
			wantAddr := fmt.Sprintf("127.0.0.1:%d", m.expectedPort)
			if !strings.Contains(string(routeRaw), wantAddr) {
				tc.Errorf("traefik route does not point to active port %s:\n%s", wantAddr, routeRaw)
			}
		}
	} else if _, err := os.Stat(routePath); !os.IsNotExist(err) {
		tc.Errorf("dangling traefik route left on disk after failed initial deploy: %s", routePath)
	}

	// 4. Secret store integrity & hygiene.
	for k, secName := range meta.ActiveSecrets {
		if _, exists := m.runner.secrets[secName]; !exists {
			tc.Errorf("active secret %s (%s) missing from podman secret store", k, secName)
		}
	}
	for _, item := range m.eng.Secrets.List(meta) {
		for secretVal := range m.allRawSecretVals {
			if strings.Contains(item.Key, secretVal) || strings.Contains(item.SecretName, secretVal) {
				tc.Errorf("Secrets.List leaked raw secret value %q in %+v", secretVal, item)
			}
		}
	}
	if m.secretsClean {
		activeSet := make(map[string]struct{}, len(meta.ActiveSecrets))
		for _, secName := range meta.ActiveSecrets {
			activeSet[secName] = struct{}{}
		}
		for secName := range m.runner.secrets {
			if strings.HasPrefix(secName, m.app+"_") {
				if _, keep := activeSet[secName]; !keep {
					tc.Errorf("obsolete secret %q was not pruned after successful deploy", secName)
				}
			}
		}
	}
	// 5. Telemetry wide-event log records every deploy attempt and never leaks raw secret values.
	if m.eng.Telemetry != nil {
		events, err := m.eng.Telemetry.ReadDeploys(m.app, 0)
		if err != nil {
			tc.Errorf("ReadDeploys failed: %v", err)
		}
		if len(events) != m.deploySeq {
			tc.Errorf("deploys.jsonl event count = %d, want %d", len(events), m.deploySeq)
		}
		if raw, err := os.ReadFile(filepath.Join(m.eng.Telemetry.Dir(), telemetry.DeploysFile)); err == nil {
			content := string(raw)
			for secretVal := range m.allRawSecretVals {
				if strings.Contains(content, secretVal) {
					tc.Errorf("raw secret value %q leaked into deploys.jsonl", secretVal)
				}
			}
		}
	}
}

func TestHegelDeployStateMachine(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		runner := &statefulRunner{secrets: map[string]string{}}
		sm := &deployStateMachine{
			t:                t,
			app:              "myapp",
			runner:           runner,
			healthy:          true,
			secretValues:     map[string]string{},
			allRawSecretVals: map[string]struct{}{},
		}

		baseDir := t.TempDir()
		homeDir := t.TempDir()
		traefikDir := filepath.Join(baseDir, "traefik", "apps.d")

		store, err := state.Open(baseDir)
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
		sm.eng = &Engine{
			Store:     store,
			Traefik:   tw,
			Telemetry: tel,
			Backend:   b,
			Runner:    runner,
			Secrets:   secrets.NewManager(b, runner),
			HTTPClient: &http.Client{Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
				if sm.healthy {
					return httpResp(http.StatusOK), nil
				}
				return httpResp(http.StatusServiceUnavailable), nil
			})},
			PollInterval: 2 * time.Millisecond,
			CutoverDelay: -1,
		}
		sm.unitDir = b.Systemd().UnitDir
		sm.traefikDir = traefikDir

		hegel.RunStateful(ht, sm,
			hegel.WithStatefulStepCount(12),
			hegel.WithAlwaysCheckInvariants("InvariantDeploySafety"),
		)
	}, hegel.WithTestCases(40))
}
