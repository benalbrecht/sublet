package deploy

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/benalbrecht/sublet/internal/atomicfile"
	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/backend/backendtest"
	"github.com/benalbrecht/sublet/internal/quadlet"
	"github.com/benalbrecht/sublet/internal/state"
	"github.com/benalbrecht/sublet/internal/traefik"
)

// UnitObs captures read-only properties of an on-disk Quadlet unit file.
type UnitObs struct {
	HasInstall bool
	Hash       string
}

// CrashObservation is a strictly read-only snapshot of an app's committed, published,
// runtime (non-routing), reserved, and orphan-temp state. It never invokes mutating or
// repairing helpers (SyncAppDomains, ClaimDomains, Reconcile*).
type CrashObservation struct {
	// Committed (apps/<app>/meta.toml)
	Exists          bool
	Status          state.AppStatus
	ActiveReleaseID string
	Releases        []string
	ActiveSecrets   map[string]string
	ActiveSlot      state.Slot
	ActivePort      int
	PortA           int
	PortB           int
	Maintenance     bool
	MetaCorrupt     bool

	// Published (traefik/apps.d/<app>.yml + Quadlet units)
	RouteExists       bool
	RouteCorrupt      bool
	RouteDomains      []string
	RouteUpstreamPort int
	RouteMaintenance  bool
	Units             map[string]UnitObs

	// Runtime (non-routing; live Traefik serving is unknown in Tier 1)
	RunningSlots      []state.Slot
	RunningUnitHashes map[state.Slot]string

	// Reserved (.alloc.state + egress/uidmap.json)
	CommittedDomains map[string]string
	PendingClaims    map[string]state.DomainClaim
	AllocCorrupt     bool
	UIDMapApps       map[string]int
	UIDMapCorrupt    bool

	// OrphanTemps across locked-write directories cleaned by RemoveTempsFor
	OrphanTemps []string
}

type observedTraefikDoc struct {
	HTTP struct {
		Routers map[string]struct {
			Service string `yaml:"service"`
		} `yaml:"routers"`
		Services map[string]struct {
			LoadBalancer struct {
				Servers []struct {
					URL string `yaml:"url"`
				} `yaml:"servers"`
			} `yaml:"loadBalancer"`
		} `yaml:"services"`
	} `yaml:"http"`
}

func parseRouteObservation(raw []byte) (domains []string, port int, maint bool, err error) {
	domains, err = traefik.ParseRouteDomains(raw)
	if err != nil {
		return nil, 0, false, err
	}
	var doc observedTraefikDoc
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return nil, 0, false, err
	}
	for _, svc := range doc.HTTP.Services {
		servers := svc.LoadBalancer.Servers
		if len(servers) == 0 {
			return domains, 0, true, nil
		}
		u, uErr := url.Parse(servers[0].URL)
		if uErr != nil {
			return nil, 0, false, fmt.Errorf("parse route server url %q: %w", servers[0].URL, uErr)
		}
		p, pErr := strconv.Atoi(u.Port())
		if pErr != nil {
			return nil, 0, false, fmt.Errorf("parse route server port %q: %w", u.Port(), pErr)
		}
		return domains, p, false, nil
	}
	return nil, 0, false, errors.New("route yaml has no services")
}

// ObserveApp captures a strictly read-only CrashObservation for app.
func ObserveApp(t *testing.T, store *state.Store, tw *traefik.Writer, sd backend.SystemdTarget, runner *backendtest.Runner, app string) CrashObservation {
	t.Helper()
	obs := CrashObservation{
		Units:             map[string]UnitObs{},
		RunningUnitHashes: map[state.Slot]string{},
		CommittedDomains:  map[string]string{},
		PendingClaims:     map[string]state.DomainClaim{},
		UIDMapApps:        map[string]int{},
	}

	observeMeta(&obs, store, app)
	observeRoute(&obs, tw, app)
	observeUnits(t, &obs, sd, app)
	observeRuntime(&obs, runner, app)
	observeReserved(&obs, store)
	obs.OrphanTemps = collectOrphanTemps(store.BaseDir(), filepath.Join(store.BaseDir(), "traefik", "apps.d"), app)
	return obs
}

func observeMeta(obs *CrashObservation, store *state.Store, app string) {
	meta, err := store.LoadMeta(app)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			obs.Exists = true
			obs.MetaCorrupt = true
		}
		return
	}
	obs.Exists = true
	obs.Status = meta.Status
	obs.ActiveReleaseID = meta.ActiveReleaseID
	obs.Releases = slices.Clone(meta.Releases)
	obs.ActiveSecrets = maps.Clone(meta.ActiveSecrets)
	obs.ActiveSlot = meta.ActiveSlot
	pair := firstPortPair(meta)
	obs.ActivePort = pair.PortFor(meta.ActiveSlot)
	obs.PortA = pair.PortA
	obs.PortB = pair.PortB
	obs.Maintenance = meta.Maintenance
}

func observeRoute(obs *CrashObservation, tw *traefik.Writer, app string) {
	if tw == nil {
		return
	}
	raw, err := tw.ReadRaw(app)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			obs.RouteExists = true
			obs.RouteCorrupt = true
		}
		return
	}
	obs.RouteExists = true
	doms, port, maint, pErr := parseRouteObservation(raw)
	if pErr != nil {
		obs.RouteCorrupt = true
		return
	}
	obs.RouteDomains = doms
	obs.RouteUpstreamPort = port
	obs.RouteMaintenance = maint
}

func observeUnits(t *testing.T, obs *CrashObservation, sd backend.SystemdTarget, app string) {
	t.Helper()
	onDisk, err := quadlet.ReadAllTargetUnits(sd, app)
	if err != nil {
		t.Fatalf("ObserveApp ReadAllTargetUnits(%q): %v", app, err)
	}
	for name, content := range onDisk {
		u := UnitObs{HasInstall: strings.Contains(content, "[Install]")}
		if strings.HasSuffix(name, ".container") {
			u.Hash = quadlet.ExtractUnitHash(content)
		}
		obs.Units[name] = u
	}
}

func observeRuntime(obs *CrashObservation, runner *backendtest.Runner, app string) {
	if runner == nil {
		return
	}
	for _, slot := range []state.Slot{state.SlotBlue, state.SlotGreen} {
		ctrName := "systemd-" + strings.TrimSuffix(quadlet.WebUnitFile(app, slot), ".container")
		if cs, ok := runner.Container(ctrName); ok && cs.Running {
			obs.RunningSlots = append(obs.RunningSlots, slot)
			obs.RunningUnitHashes[slot] = cs.Labels[quadlet.UnitHashLabel]
		}
	}
}

func observeReserved(obs *CrashObservation, store *state.Store) {
	committed, claims, err := store.DomainSnapshot()
	if err != nil {
		obs.AllocCorrupt = true
	} else {
		obs.CommittedDomains = committed
		obs.PendingClaims = claims
	}

	uidMapPath := filepath.Join(store.BaseDir(), state.EgressUIDMapDirName, state.UIDMapFileName)
	if store.EgressUIDMapDir != "" {
		uidMapPath = filepath.Join(store.EgressUIDMapDir, state.UIDMapFileName)
	}
	raw, err := os.ReadFile(uidMapPath)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			obs.UIDMapCorrupt = true
		}
		return
	}
	var file state.UIDMapFile
	if err := json.Unmarshal(raw, &file); err != nil {
		obs.UIDMapCorrupt = true
		return
	}
	if file.Apps != nil {
		obs.UIDMapApps = maps.Clone(file.Apps)
	}
}

func collectOrphanTemps(baseDir, traefikDir, app string) []string {
	dirs := []struct {
		label string
		path  string
	}{
		{"apps", filepath.Join(baseDir, "apps")},
		{"apps/" + app, filepath.Join(baseDir, "apps", app)},
		{"egress", filepath.Join(baseDir, state.EgressUIDMapDirName)},
		{"traefik/apps.d", traefikDir},
	}
	var out []string
	for _, d := range dirs {
		entries, err := os.ReadDir(d.path)
		if err != nil {
			continue
		}
		for _, ent := range entries {
			if !ent.IsDir() && atomicfile.IsTempName(ent.Name()) {
				out = append(out, filepath.ToSlash(filepath.Join(d.label, ent.Name())))
			}
		}
	}
	slices.Sort(out)
	return out
}

func (o CrashObservation) slotForPort(port int) (state.Slot, bool) {
	switch {
	case port > 0 && port == o.PortA:
		return state.SlotBlue, true
	case port > 0 && port == o.PortB:
		return state.SlotGreen, true
	default:
		return "", false
	}
}

// EqualCrashObservation compares two CrashObservations for exact equality (used for recovery idempotence).
func EqualCrashObservation(a, b CrashObservation) bool {
	if a.Exists != b.Exists || a.Status != b.Status || a.ActiveReleaseID != b.ActiveReleaseID ||
		a.ActiveSlot != b.ActiveSlot || a.ActivePort != b.ActivePort || a.PortA != b.PortA ||
		a.PortB != b.PortB || a.Maintenance != b.Maintenance || a.MetaCorrupt != b.MetaCorrupt ||
		a.RouteExists != b.RouteExists || a.RouteCorrupt != b.RouteCorrupt ||
		a.RouteUpstreamPort != b.RouteUpstreamPort || a.RouteMaintenance != b.RouteMaintenance ||
		a.AllocCorrupt != b.AllocCorrupt || a.UIDMapCorrupt != b.UIDMapCorrupt {
		return false
	}
	if !slices.Equal(a.RouteDomains, b.RouteDomains) ||
		!slices.Equal(a.RunningSlots, b.RunningSlots) ||
		!slices.Equal(a.OrphanTemps, b.OrphanTemps) ||
		!maps.Equal(a.Units, b.Units) ||
		!maps.Equal(a.RunningUnitHashes, b.RunningUnitHashes) ||
		!maps.Equal(a.CommittedDomains, b.CommittedDomains) ||
		!maps.Equal(a.UIDMapApps, b.UIDMapApps) {
		return false
	}
	if len(a.PendingClaims) != len(b.PendingClaims) {
		return false
	}
	for id, ca := range a.PendingClaims {
		cb, ok := b.PendingClaims[id]
		if !ok || ca.App != cb.App || ca.PID != cb.PID || ca.BootID != cb.BootID ||
			ca.StartTime != cb.StartTime || !slices.Equal(ca.Domains, cb.Domains) {
			return false
		}
	}
	return true
}

// checkBlueGreenTransition validates an intermediate CrashObservation during a
// running-to-running, non-maintenance blue-green deploy from before to target.
func checkBlueGreenTransition(before, cur, target CrashObservation) error {
	if cur.MetaCorrupt || cur.RouteCorrupt || cur.AllocCorrupt || cur.UIDMapCorrupt {
		return fmt.Errorf("corrupt state observed: meta=%t route=%t alloc=%t uidmap=%t",
			cur.MetaCorrupt, cur.RouteCorrupt, cur.AllocCorrupt, cur.UIDMapCorrupt)
	}
	if !cur.Exists || cur.Status != state.StatusRunning {
		return fmt.Errorf("blue-green intermediate status=%q exists=%t, want running", cur.Status, cur.Exists)
	}
	if !cur.RouteExists || cur.RouteMaintenance {
		return fmt.Errorf("blue-green route missing or in maintenance: exists=%t maint=%t", cur.RouteExists, cur.RouteMaintenance)
	}
	if cur.ActiveReleaseID != before.ActiveReleaseID && cur.ActiveReleaseID != target.ActiveReleaseID {
		return fmt.Errorf("unexpected committed release %q (want %q or %q)", cur.ActiveReleaseID, before.ActiveReleaseID, target.ActiveReleaseID)
	}
	routeSlot, ok := cur.slotForPort(cur.RouteUpstreamPort)
	if !ok {
		return fmt.Errorf("route upstream port %d does not match app ports (%d/%d)", cur.RouteUpstreamPort, cur.PortA, cur.PortB)
	}
	if !slices.Contains(cur.RunningSlots, routeSlot) {
		return fmt.Errorf("published route targets non-running slot %s (running=%v)", routeSlot, cur.RunningSlots)
	}
	if cur.ActiveReleaseID == target.ActiveReleaseID && routeSlot != target.ActiveSlot {
		return fmt.Errorf("committed target release %q but route still targets %s (want %s)", target.ActiveReleaseID, routeSlot, target.ActiveSlot)
	}
	return nil
}

// checkRecreateTransition validates an intermediate CrashObservation during a recreate deploy.
// Unlike blue-green, recreate permits an explicit drain window where RunningSlots is empty.
func checkRecreateTransition(before, cur, target CrashObservation) error {
	if cur.MetaCorrupt || cur.RouteCorrupt || cur.AllocCorrupt || cur.UIDMapCorrupt {
		return fmt.Errorf("corrupt state observed: meta=%t route=%t alloc=%t uidmap=%t",
			cur.MetaCorrupt, cur.RouteCorrupt, cur.AllocCorrupt, cur.UIDMapCorrupt)
	}
	if !cur.Exists || cur.Status != state.StatusRunning {
		return fmt.Errorf("recreate intermediate status=%q exists=%t, want running", cur.Status, cur.Exists)
	}
	if cur.ActiveReleaseID != before.ActiveReleaseID && cur.ActiveReleaseID != target.ActiveReleaseID {
		return fmt.Errorf("unexpected committed release %q (want %q or %q)", cur.ActiveReleaseID, before.ActiveReleaseID, target.ActiveReleaseID)
	}
	return nil
}

// checkStoppedDeployTransition validates an intermediate CrashObservation when deploying a
// previously stopped app. Before meta.toml rename, status stays StatusStopped; after it,
// status is StatusRunning with the target release.
func checkStoppedDeployTransition(cur, target CrashObservation) error {
	if cur.MetaCorrupt || cur.RouteCorrupt || cur.AllocCorrupt || cur.UIDMapCorrupt {
		return fmt.Errorf("corrupt state observed: meta=%t route=%t alloc=%t uidmap=%t",
			cur.MetaCorrupt, cur.RouteCorrupt, cur.AllocCorrupt, cur.UIDMapCorrupt)
	}
	if !cur.Exists {
		return errors.New("stopped-app deploy intermediate missing meta.toml")
	}
	switch cur.Status {
	case state.StatusStopped:
		return nil
	case state.StatusRunning:
		if cur.ActiveReleaseID != target.ActiveReleaseID {
			return fmt.Errorf("committed running release=%q, want target %q", cur.ActiveReleaseID, target.ActiveReleaseID)
		}
		if !cur.RouteExists || cur.RouteMaintenance {
			return fmt.Errorf("committed running deploy from stopped missing route: exists=%t maint=%t", cur.RouteExists, cur.RouteMaintenance)
		}
		return nil
	default:
		return fmt.Errorf("unexpected stopped-app deploy status %q", cur.Status)
	}
}

// checkPurgeTransition validates an intermediate CrashObservation during two-phase purge.
func checkPurgeTransition(cur CrashObservation) error {
	if cur.MetaCorrupt || cur.RouteCorrupt || cur.AllocCorrupt || cur.UIDMapCorrupt {
		return fmt.Errorf("corrupt state observed during purge: meta=%t route=%t alloc=%t uidmap=%t",
			cur.MetaCorrupt, cur.RouteCorrupt, cur.AllocCorrupt, cur.UIDMapCorrupt)
	}
	if cur.Exists && cur.Status != state.StatusRunning && cur.Status != state.StatusPurging {
		return fmt.Errorf("unexpected status %q during purge", cur.Status)
	}
	return nil
}

func TestCrashObserverReadOnlyAndPredicates(t *testing.T) {
	fr := &fakeRunner{}
	eng, _, _ := newTestEngine(t, fr, func(*http.Request) (*http.Response, error) {
		return httpResp(http.StatusOK), nil
	})
	baseDir := eng.Store.BaseDir()
	mV1 := []byte("app = \"obs\"\n[[routes]]\nport = 8080\ndomains = [\"v1.example.com\"]\n[web]\nhealthcheck = \"/health\"\n")
	if _, err := eng.Deploy(t.Context(), Request{ManifestRaw: mV1, Image: "localhost/sublet-obs:v1", LocalImage: true}); err != nil {
		t.Fatalf("deploy v1: %v", err)
	}

	sd := eng.Backend.Systemd()
	before := ObserveApp(t, eng.Store, eng.Traefik, sd, fr.ensureInner(), "obs")
	if !before.Exists || before.Status != state.StatusRunning || !before.RouteExists || before.RouteMaintenance {
		t.Fatalf("unexpected v1 observation: %+v", before)
	}
	if !slices.Equal(before.RunningSlots, []state.Slot{state.SlotBlue}) {
		t.Fatalf("RunningSlots = %v, want [blue]", before.RunningSlots)
	}
	webUnit := quadlet.WebUnitFile("obs", state.SlotBlue)
	if before.RunningUnitHashes[state.SlotBlue] == "" || before.RunningUnitHashes[state.SlotBlue] != before.Units[webUnit].Hash {
		t.Fatalf("running hash %q != unit hash %q", before.RunningUnitHashes[state.SlotBlue], before.Units[webUnit].Hash)
	}
	if !EqualCrashObservation(before, ObserveApp(t, eng.Store, eng.Traefik, sd, fr.ensureInner(), "obs")) {
		t.Fatal("ObserveApp is not deterministic/read-only")
	}

	// Verify blue-green predicate rejects a missing route (never passes via "whenever RouteExists").
	noRoute := before
	noRoute.RouteExists = false
	if err := checkBlueGreenTransition(before, noRoute, before); err == nil {
		t.Fatal("expected checkBlueGreenTransition to reject missing route")
	}

	// Verify blue-green predicate rejects a route pointing to a non-running slot.
	deadSlot := before
	deadSlot.RouteUpstreamPort = before.PortB
	if err := checkBlueGreenTransition(before, deadSlot, before); err == nil {
		t.Fatal("expected checkBlueGreenTransition to reject route targeting non-running slot")
	}

	// Verify recreate predicate permits empty RunningSlots (drain window).
	drained := before
	drained.RunningSlots = nil
	if err := checkRecreateTransition(before, drained, before); err != nil {
		t.Fatalf("expected checkRecreateTransition to permit drain window, got: %v", err)
	}

	// Verify stopped-deploy predicate splits at StatusStopped vs StatusRunning.
	stopped := before
	stopped.Status = state.StatusStopped
	stopped.RouteExists = false
	if err := checkStoppedDeployTransition(stopped, before); err != nil {
		t.Fatalf("expected checkStoppedDeployTransition to accept StatusStopped, got: %v", err)
	}
	if err := checkStoppedDeployTransition(before, before); err != nil {
		t.Fatalf("expected checkStoppedDeployTransition to accept committed StatusRunning, got: %v", err)
	}
	if err := checkStoppedDeployTransition(noRoute, before); err == nil {
		t.Fatal("expected checkStoppedDeployTransition to reject committed StatusRunning without route")
	}

	// Verify purge predicate accepts purging/absent and rejects unexpected status.
	purging := before
	purging.Status = state.StatusPurging
	if err := checkPurgeTransition(purging); err != nil {
		t.Fatalf("expected checkPurgeTransition to accept StatusPurging, got: %v", err)
	}
	if err := checkPurgeTransition(stopped); err == nil {
		t.Fatal("expected checkPurgeTransition to reject StatusStopped")
	}

	// Verify unknown-is-not-absent: corrupt meta.toml sets MetaCorrupt=true.
	if err := os.WriteFile(filepath.Join(baseDir, "apps", "obs", "meta.toml"), []byte("bad = [toml"), 0o600); err != nil {
		t.Fatal(err)
	}
	corrupt := ObserveApp(t, eng.Store, eng.Traefik, sd, fr.ensureInner(), "obs")
	if !corrupt.Exists || !corrupt.MetaCorrupt {
		t.Fatalf("expected Exists=true, MetaCorrupt=true on corrupt meta.toml, got %+v", corrupt)
	}
}
