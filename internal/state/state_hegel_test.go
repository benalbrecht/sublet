package state

import (
	"encoding/json/v2"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"hegel.dev/go/hegel"
)

type appModel struct {
	id        int
	uidOffset int
	portA     int
	portB     int
	slot      Slot
	image     string
	secrets   map[string]string
	volumes   map[string]bool
	manifest  string
	releases  int
}

type storeStateMachine struct {
	t       *testing.T
	baseDir string
	store   *Store
	apps    map[string]*appModel
}

func (m *storeStateMachine) uidOffsetForApp(id int) int {
	return (id-1)*65536 + 1
}

func (m *storeStateMachine) RuleEnsureApp(tc hegel.TestCase) {
	name := hegel.Draw(tc, hegel.SampledFrom([]string{"alpha", "beta", "gamma", "delta", "web-1", "api-2"}))
	var meta *Meta
	var created bool
	if err := m.store.WithEnsuredApp(name, m.uidOffsetForApp, func(tx *AppTx) error {
		meta = tx.Meta()
		created = tx.Created()
		return nil
	}); err != nil {
		tc.Errorf("WithEnsuredApp(%q) failed: %v", name, err)
	}

	existing, ok := m.apps[name]
	if ok {
		if created {
			tc.Errorf("WithEnsuredApp(%q) reported created=true for already allocated app", name)
		}
		if meta.ID != existing.id || meta.UIDOffset != existing.uidOffset ||
			meta.PortA != existing.portA || meta.PortB != existing.portB {
			tc.Errorf("WithEnsuredApp(%q) mutated immutable allocation: got %+v, want id=%d uid=%d ports=%d/%d",
				name, meta, existing.id, existing.uidOffset, existing.portA, existing.portB)
		}
		return
	}

	if !created {
		tc.Errorf("WithEnsuredApp(%q) reported created=false for brand-new app", name)
	}
	m.apps[name] = &appModel{
		id:        meta.ID,
		uidOffset: meta.UIDOffset,
		portA:     meta.PortA,
		portB:     meta.PortB,
		slot:      meta.ActiveSlot,
		image:     meta.ActiveImage,
		secrets:   maps.Clone(meta.ActiveSecrets),
		volumes:   map[string]bool{},
	}
}

func (m *storeStateMachine) RuleEnsureVolume(tc hegel.TestCase) {
	if len(m.apps) == 0 {
		tc.Assume(false)
	}
	appName := hegel.Draw(tc, hegel.SampledFrom(slices.Sorted(maps.Keys(m.apps))))
	volName := hegel.Draw(tc, hegel.SampledFrom([]string{"data", "uploads", "cache", "pg_data"}))

	var hostPath string
	var created bool
	if err := m.store.WithExistingApp(appName, func(tx *AppTx) error {
		var err error
		hostPath, created, err = tx.EnsureVolumeDir(volName)
		return err
	}); err != nil {
		tc.Errorf("EnsureVolumeDir(%q, %q) failed: %v", appName, volName, err)
	}
	model := m.apps[appName]
	if model.volumes[volName] && created {
		tc.Errorf("EnsureVolumeDir(%q, %q) reported created=true twice", appName, volName)
	}
	if !model.volumes[volName] && !created {
		tc.Errorf("EnsureVolumeDir(%q, %q) reported created=false on first creation", appName, volName)
	}
	model.volumes[volName] = true

	if !strings.HasPrefix(hostPath, m.baseDir+string(filepath.Separator)) {
		tc.Errorf("volume path %q escaped baseDir %q", hostPath, m.baseDir)
	}
	if fi, err := os.Stat(hostPath); err != nil || !fi.IsDir() {
		tc.Errorf("volume path %q missing or not a dir: err=%v", hostPath, err)
	}
}

func (m *storeStateMachine) RuleUpdateMeta(tc hegel.TestCase) {
	if len(m.apps) == 0 {
		tc.Assume(false)
	}
	appName := hegel.Draw(tc, hegel.SampledFrom(slices.Sorted(maps.Keys(m.apps))))
	slot := hegel.Draw(tc, hegel.SampledFrom([]Slot{SlotBlue, SlotGreen}))
	ver := hegel.Draw(tc, hegel.Integers(1, 20))
	secretKey := hegel.Draw(tc, hegel.SampledFrom([]string{"API_KEY", "DB_URL", "JWT_SECRET"}))
	setSecret := hegel.Draw(tc, hegel.Booleans())

	var updated *Meta
	if err := m.store.WithExistingApp(appName, func(tx *AppTx) error {
		meta := tx.Meta()
		meta.ActiveSlot = slot
		meta.ActiveImage = fmt.Sprintf("localhost/sublet-%s:v%d", appName, ver)
		if setSecret {
			meta.ActiveSecrets[secretKey] = fmt.Sprintf("%s_%s_%08x", appName, secretKey, ver)
		} else {
			delete(meta.ActiveSecrets, secretKey)
		}
		updated = meta
		return tx.SaveMeta(meta)
	}); err != nil {
		tc.Errorf("RuleUpdateMeta(%q) failed: %v", appName, err)
	}

	model := m.apps[appName]
	model.slot = updated.ActiveSlot
	model.image = updated.ActiveImage
	model.secrets = maps.Clone(updated.ActiveSecrets)
}

func (m *storeStateMachine) RuleSaveManifestAndRelease(tc hegel.TestCase) {
	if len(m.apps) == 0 {
		tc.Assume(false)
	}
	appName := hegel.Draw(tc, hegel.SampledFrom(slices.Sorted(maps.Keys(m.apps))))
	port := hegel.Draw(tc, hegel.Integers(3000, 9000))
	raw := fmt.Sprintf("app = %q\ndomains = [%q]\n[web]\nport = %d\n", appName, appName+".example.com", port)

	if err := m.store.WithExistingApp(appName, func(tx *AppTx) error {
		snap, err := tx.StageRelease(ReleaseSnapshot{Image: fmt.Sprintf("localhost/sublet-%s:p%d", appName, port)}, []byte(raw))
		if err != nil {
			return err
		}
		meta := tx.Meta()
		meta.RecordRelease(snap.ID, DefaultReleaseRetention)
		if err := tx.SaveMeta(meta); err != nil {
			return err
		}
		return tx.PruneReleases()
	}); err != nil {
		tc.Errorf("SaveManifestAndRelease(%q) failed: %v", appName, err)
	}
	m.apps[appName].manifest = raw
	m.apps[appName].releases = min(m.apps[appName].releases+1, DefaultReleaseRetention)
}

func (m *storeStateMachine) RulePurgeApp(tc hegel.TestCase) {
	if len(m.apps) == 0 {
		tc.Assume(false)
	}
	appName := hegel.Draw(tc, hegel.SampledFrom(slices.Sorted(maps.Keys(m.apps))))
	if err := m.store.PurgeApp(appName); err != nil {
		tc.Errorf("PurgeApp(%q) failed: %v", appName, err)
	}
	delete(m.apps, appName)
}

func (m *storeStateMachine) InvariantAllocationsDisjointAndConsistent(tc hegel.TestCase) {
	listed, err := m.store.ListApps()
	if err != nil {
		tc.Errorf("ListApps failed: %v", err)
	}
	if len(listed) != len(m.apps) {
		tc.Errorf("ListApps count = %d, want %d", len(listed), len(m.apps))
	}

	seenIDs := make(map[int]string, len(listed))
	seenPorts := make(map[int]string, len(listed)*2)
	type uidRange struct {
		app   string
		start int
		end   int
	}
	var ranges []uidRange

	wantOrder := slices.Sorted(maps.Keys(m.apps))
	for i, meta := range listed {
		if meta.App != wantOrder[i] {
			tc.Errorf("ListApps[%d] = %q, want %q", i, meta.App, wantOrder[i])
		}
		model := m.apps[meta.App]
		if meta.ID != model.id || meta.UIDOffset != model.uidOffset ||
			meta.PortA != model.portA || meta.PortB != model.portB ||
			meta.ActiveSlot != model.slot || meta.ActiveImage != model.image {
			tc.Errorf("meta mismatch for %q: got %+v, want %+v", meta.App, meta, model)
		}
		if !maps.Equal(meta.ActiveSecrets, model.secrets) {
			tc.Errorf("secrets mismatch for %q: got %v, want %v", meta.App, meta.ActiveSecrets, model.secrets)
		}
		if meta.PortA < BasePort+2 || meta.PortA%2 != 0 || meta.PortB != meta.PortA+1 {
			tc.Errorf("invalid port pair for %q: PortA=%d PortB=%d", meta.App, meta.PortA, meta.PortB)
		}
		rels, err := m.store.ListReleases(meta.App)
		if err != nil || len(rels) != model.releases {
			tc.Errorf("releases for %q = (%d, %v), want %d", meta.App, len(rels), err, model.releases)
		}

		if prev, dup := seenIDs[meta.ID]; dup {
			tc.Errorf("duplicate ID %d shared by %q and %q", meta.ID, prev, meta.App)
		}
		seenIDs[meta.ID] = meta.App

		for _, p := range []int{meta.PortA, meta.PortB} {
			if prev, dup := seenPorts[p]; dup {
				tc.Errorf("duplicate port %d shared by %q and %q", p, prev, meta.App)
			}
			seenPorts[p] = meta.App
		}

		cur := uidRange{app: meta.App, start: meta.UIDOffset, end: meta.UIDOffset + 65536}
		for _, prev := range ranges {
			if cur.start < prev.end && prev.start < cur.end {
				tc.Errorf("UID slice overlap between %q [%d,%d) and %q [%d,%d)",
					prev.app, prev.start, prev.end, cur.app, cur.start, cur.end)
			}
		}
		ranges = append(ranges, cur)
	}

	// Verify transactional uidmap.json matches the exact set of active apps and UIDOffsets.
	umPath := filepath.Join(m.baseDir, EgressUIDMapDirName, UIDMapFileName)
	if raw, err := os.ReadFile(umPath); err == nil {
		var um UIDMapFile
		if uErr := json.Unmarshal(raw, &um); uErr != nil {
			tc.Errorf("uidmap.json invalid JSON: %v", uErr)
		} else {
			wantUM := make(map[string]int, len(m.apps))
			for name, model := range m.apps {
				wantUM[name] = model.uidOffset
			}
			if !maps.Equal(um.Apps, wantUM) {
				tc.Errorf("uidmap.json mismatch: got %v, want %v", um.Apps, wantUM)
			}
		}
	} else if len(m.apps) > 0 {
		tc.Errorf("uidmap.json missing with %d active apps: %v", len(m.apps), err)
	}
}

func TestHegelStoreStateMachine(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		baseDir := t.TempDir()
		store, err := Open(baseDir)
		if err != nil {
			ht.Fatalf("Open(%q) failed: %v", baseDir, err)
		}
		store.PortAvailable = func(int) bool { return true }
		defer func() { _ = store.Close() }()

		sm := &storeStateMachine{
			t:       t,
			baseDir: baseDir,
			store:   store,
			apps:    map[string]*appModel{},
		}
		hegel.RunStateful(ht, sm,
			hegel.WithStatefulStepCount(20),
			hegel.WithAlwaysCheckInvariants("InvariantAllocationsDisjointAndConsistent"),
		)
	}, hegel.WithTestCases(40))
}
