package state

import (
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
	slot      string
	image     string
	secrets   map[string]string
	volumes   map[string]bool
	manifest  string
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
	meta, created, err := m.store.EnsureApp(name, m.uidOffsetForApp)
	if err != nil {
		tc.Errorf("EnsureApp(%q) failed: %v", name, err)
	}

	existing, ok := m.apps[name]
	if ok {
		if created {
			tc.Errorf("EnsureApp(%q) reported created=true for already allocated app", name)
		}
		if meta.ID != existing.id || meta.UIDOffset != existing.uidOffset ||
			meta.PortA != existing.portA || meta.PortB != existing.portB {
			tc.Errorf("EnsureApp(%q) mutated immutable allocation: got %+v, want id=%d uid=%d ports=%d/%d",
				name, meta, existing.id, existing.uidOffset, existing.portA, existing.portB)
		}
		return
	}

	if !created {
		tc.Errorf("EnsureApp(%q) reported created=false for brand-new app", name)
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

	hostPath, created, err := m.store.EnsureVolumeDir(appName, volName)
	if err != nil {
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
	slot := hegel.Draw(tc, hegel.SampledFrom([]string{SlotBlue, SlotGreen}))
	ver := hegel.Draw(tc, hegel.Integers(1, 20))
	secretKey := hegel.Draw(tc, hegel.SampledFrom([]string{"API_KEY", "DB_URL", "JWT_SECRET"}))
	setSecret := hegel.Draw(tc, hegel.Booleans())

	lock, err := m.store.LockApp(appName)
	if err != nil {
		tc.Errorf("LockApp(%q) failed: %v", appName, err)
	}
	defer func() { _ = lock.Unlock() }()

	meta, err := m.store.LoadMeta(appName)
	if err != nil {
		tc.Errorf("LoadMeta(%q) failed: %v", appName, err)
	}
	meta.ActiveSlot = slot
	meta.ActiveImage = fmt.Sprintf("localhost/sublet-%s:v%d", appName, ver)
	if setSecret {
		meta.ActiveSecrets[secretKey] = fmt.Sprintf("%s_%s_%08x", appName, secretKey, ver)
	} else {
		delete(meta.ActiveSecrets, secretKey)
	}
	if err := m.store.SaveMeta(meta); err != nil {
		tc.Errorf("SaveMeta(%q) failed: %v", appName, err)
	}

	model := m.apps[appName]
	model.slot = meta.ActiveSlot
	model.image = meta.ActiveImage
	model.secrets = maps.Clone(meta.ActiveSecrets)
}

func (m *storeStateMachine) RuleSaveManifest(tc hegel.TestCase) {
	if len(m.apps) == 0 {
		tc.Assume(false)
	}
	appName := hegel.Draw(tc, hegel.SampledFrom(slices.Sorted(maps.Keys(m.apps))))
	port := hegel.Draw(tc, hegel.Integers(3000, 9000))
	raw := fmt.Sprintf("app = %q\ndomains = [%q]\n[web]\nport = %d\n", appName, appName+".example.com", port)

	if err := m.store.SaveManifest(appName, []byte(raw)); err != nil {
		tc.Errorf("SaveManifest(%q) failed: %v", appName, err)
	}
	m.apps[appName].manifest = raw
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
}

func TestHegelStoreStateMachine(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		baseDir := t.TempDir()
		store, err := Open(baseDir)
		if err != nil {
			ht.Fatalf("Open(%q) failed: %v", baseDir, err)
		}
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
