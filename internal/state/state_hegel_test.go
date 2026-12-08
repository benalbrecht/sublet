package state

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"hegel.dev/go/hegel"

	"github.com/benalbrecht/sublet/internal/atomicfile"
)

type appModel struct {
	id         int
	uidOffset  int
	ports      map[string]PortPair
	slot       Slot
	image      string
	purging    bool
	secrets    map[string]string
	volumes    map[string]bool
	releaseIDs []string
	manifests  map[string]string
}

type pendingClaimModel struct {
	app     string
	domains []string
}

type storeStateMachine struct {
	t             *testing.T
	baseDir       string
	store         *Store
	apps          map[string]*appModel
	domains       map[string]string
	routes        map[string][]string
	pendingClaims map[string]pendingClaimModel
	failSaveMeta  bool
}

func (m *storeStateMachine) domainConflictsOther(app string, cand []string) bool {
	for _, d := range cand {
		if owner, exists := m.domains[d]; exists && owner != app {
			return true
		}
		for _, pc := range m.pendingClaims {
			if pc.app != app && slices.Contains(pc.domains, d) {
				return true
			}
		}
	}
	return false
}

func (m *storeStateMachine) uidOffsetForApp(id int) int {
	return (id-1)*65536 + 1
}

func (m *storeStateMachine) dropAppDomains(app string) {
	for d, owner := range m.domains {
		if owner == app {
			delete(m.domains, d)
		}
	}
}

func (m *storeStateMachine) RuleEnsureApp(tc hegel.TestCase) {
	name := hegel.Draw(tc, hegel.SampledFrom([]string{"alpha", "beta", "gamma", "delta", "web-1", "api-2"}))
	existing, ok := m.apps[name]
	var meta *Meta
	var created bool
	err := m.store.WithEnsuredAppPorts(name, m.uidOffsetForApp, []int{8080}, func(tx *AppTx) error {
		meta = tx.Meta()
		created = tx.Created()
		return nil
	})
	if ok && existing.purging {
		if !errors.Is(err, ErrAppPurging) {
			tc.Errorf("WithEnsuredApp(%q) while purging: got %v, want ErrAppPurging", name, err)
		}
		return
	}
	if err != nil {
		tc.Errorf("WithEnsuredApp(%q) failed: %v", name, err)
		return
	}

	if ok {
		if created {
			tc.Errorf("WithEnsuredApp(%q) reported created=true for already allocated app", name)
		}
		if meta.ID != existing.id || meta.UIDOffset != existing.uidOffset ||
			!maps.Equal(meta.Ports, existing.ports) {
			tc.Errorf("WithEnsuredApp(%q) mutated immutable allocation: got %+v, want id=%d uid=%d ports=%v",
				name, meta, existing.id, existing.uidOffset, existing.ports)
		}
		return
	}

	if !created {
		tc.Errorf("WithEnsuredApp(%q) reported created=false for brand-new app", name)
	}
	m.apps[name] = &appModel{
		id:        meta.ID,
		uidOffset: meta.UIDOffset,
		ports:     maps.Clone(meta.Ports),
		slot:      meta.ActiveSlot,
		image:     meta.ActiveImage,
		secrets:   maps.Clone(meta.ActiveSecrets),
		volumes:   map[string]bool{},
		manifests: map[string]string{},
	}
}

func (m *storeStateMachine) RuleEnsureVolume(tc hegel.TestCase) {
	if len(m.apps) == 0 {
		tc.Assume(false)
	}
	appName := hegel.Draw(tc, hegel.SampledFrom(slices.Sorted(maps.Keys(m.apps))))
	volName := hegel.Draw(tc, hegel.SampledFrom([]string{"data", "uploads", "cache", "pg_data"}))
	model := m.apps[appName]

	var hostPath string
	var created bool
	err := m.store.WithExistingApp(appName, func(tx *AppTx) error {
		var err error
		hostPath, created, err = tx.EnsureVolumeDir(volName)
		return err
	})
	if model.purging {
		if !errors.Is(err, ErrAppPurging) {
			tc.Errorf("EnsureVolumeDir(%q) while purging: got %v, want ErrAppPurging", appName, err)
		}
		return
	}
	if err != nil {
		tc.Errorf("EnsureVolumeDir(%q, %q) failed: %v", appName, volName, err)
		return
	}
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
	model := m.apps[appName]

	var updated *Meta
	err := m.store.WithExistingApp(appName, func(tx *AppTx) error {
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
	})
	if model.purging {
		if !errors.Is(err, ErrAppPurging) {
			tc.Errorf("RuleUpdateMeta(%q) while purging: got %v, want ErrAppPurging", appName, err)
		}
		return
	}
	if err != nil {
		tc.Errorf("RuleUpdateMeta(%q) failed: %v", appName, err)
		return
	}

	model.slot = updated.ActiveSlot
	model.image = updated.ActiveImage
	model.secrets = maps.Clone(updated.ActiveSecrets)
}

func (m *storeStateMachine) appDomainsForManifest(app string) []string {
	var doms []string
	for d, owner := range m.domains {
		if owner == app {
			doms = append(doms, d)
		}
	}
	if len(doms) == 0 {
		return []string{app + ".example.com"}
	}
	slices.Sort(doms)
	return doms
}

func formatManifestDomains(doms []string) string {
	quoted := make([]string, len(doms))
	for i, d := range doms {
		quoted[i] = fmt.Sprintf("%q", d)
	}
	return "[" + strings.Join(quoted, ", ") + "]"
}

func (m *storeStateMachine) RuleCommitRelease(tc hegel.TestCase) {
	if len(m.apps) == 0 {
		tc.Assume(false)
	}
	appName := hegel.Draw(tc, hegel.SampledFrom(slices.Sorted(maps.Keys(m.apps))))
	port := hegel.Draw(tc, hegel.Integers(3000, 9000))
	raw := fmt.Sprintf("app = %q\n[[routes]]\nport = %d\ndomains = %s\n", appName, port, formatManifestDomains(m.appDomainsForManifest(appName)))
	model := m.apps[appName]

	var stagedID string
	err := m.store.WithExistingApp(appName, func(tx *AppTx) error {
		snap, err := tx.StageRelease(ReleaseSnapshot{Image: fmt.Sprintf("localhost/sublet-%s:p%d", appName, port)}, []byte(raw))
		if err != nil {
			return err
		}
		stagedID = snap.ID
		meta := tx.Meta()
		meta.RecordRelease(snap.ID, DefaultReleaseRetention)
		meta.Status = StatusRunning
		if err := tx.SaveMeta(meta); err != nil {
			return err
		}
		return tx.PruneReleases()
	})
	if model.purging {
		if !errors.Is(err, ErrAppPurging) {
			tc.Errorf("RuleCommitRelease(%q) while purging: got %v, want ErrAppPurging", appName, err)
		}
		return
	}
	if err != nil {
		tc.Errorf("RuleCommitRelease(%q) failed: %v", appName, err)
		return
	}
	model.manifests[stagedID] = raw
	ring := make([]string, 0, min(len(model.releaseIDs)+1, DefaultReleaseRetention))
	ring = append(ring, stagedID)
	for _, id := range model.releaseIDs {
		if len(ring) < DefaultReleaseRetention {
			ring = append(ring, id)
		}
	}
	model.releaseIDs = ring
}

func (m *storeStateMachine) RuleStageUncommittedRelease(tc hegel.TestCase) {
	if len(m.apps) == 0 {
		tc.Assume(false)
	}
	appName := hegel.Draw(tc, hegel.SampledFrom(slices.Sorted(maps.Keys(m.apps))))
	model := m.apps[appName]
	if model.purging {
		tc.Assume(false)
	}
	port := hegel.Draw(tc, hegel.Integers(3000, 9000))
	orphanRaw := fmt.Sprintf("app = %q\n[[routes]]\nport = %d\ndomains = [\"orphan-%d.example.com\"]\n", appName, port, port)

	// Stage without SaveMeta (simulating crash before commit); committed model must not change.
	if err := m.store.WithExistingApp(appName, func(tx *AppTx) error {
		_, err := tx.StageRelease(ReleaseSnapshot{Image: fmt.Sprintf("localhost/sublet-%s:orphan-%d", appName, port)}, []byte(orphanRaw))
		return err
	}); err != nil {
		tc.Errorf("RuleStageUncommittedRelease(%q) failed: %v", appName, err)
	}
}

func (m *storeStateMachine) RuleClaimAndCommitDomains(tc hegel.TestCase) {
	if len(m.apps) == 0 {
		tc.Assume(false)
	}
	appName := hegel.Draw(tc, hegel.SampledFrom(slices.Sorted(maps.Keys(m.apps))))
	model := m.apps[appName]
	if model.purging {
		tc.Assume(false)
	}
	pool := []string{"a.example.com", "b.example.com", "c.example.com", "d.example.com", "e.example.com"}
	count := hegel.Draw(tc, hegel.Integers(1, 3))
	cand := make([]string, 0, count)
	for range count {
		cand = append(cand, hegel.Draw(tc, hegel.SampledFrom(pool)))
	}

	wantConflict := m.domainConflictsOther(appName, cand)

	claimID, err := m.store.ClaimDomains(appName, cand)
	if wantConflict {
		if err == nil {
			tc.Errorf("ClaimDomains(%q, %v) succeeded despite committed conflict in %v", appName, cand, m.domains)
			_ = m.store.ReleaseDomainClaim(claimID)
		}
		return
	}
	if err != nil {
		tc.Errorf("ClaimDomains(%q, %v) unexpectedly failed: %v", appName, cand, err)
		return
	}
	// Persist a committed release matching cand so on-disk authoritative state agrees with .alloc.state.
	raw := fmt.Sprintf("app = %q\n[[routes]]\nport = 3000\ndomains = %s\n", appName, formatManifestDomains(cand))
	var stagedID string
	if err := m.store.WithExistingApp(appName, func(tx *AppTx) error {
		snap, sErr := tx.StageRelease(ReleaseSnapshot{Image: fmt.Sprintf("localhost/sublet-%s:dom", appName)}, []byte(raw))
		if sErr != nil {
			return sErr
		}
		stagedID = snap.ID
		meta := tx.Meta()
		meta.RecordRelease(snap.ID, DefaultReleaseRetention)
		meta.Status = StatusRunning
		if sErr := tx.SaveMeta(meta); sErr != nil {
			return sErr
		}
		return tx.PruneReleases()
	}); err != nil {
		_ = m.store.ReleaseDomainClaim(claimID)
		tc.Errorf("stage release for domain commit %q: %v", appName, err)
		return
	}
	m.routes[appName] = slices.Clone(cand)
	if _, _, err := m.store.SyncAppDomains(appName, claimID); err != nil {
		tc.Errorf("SyncAppDomains(%q, %v) failed: %v", appName, cand, err)
		return
	}
	model.manifests[stagedID] = raw
	ring := make([]string, 0, min(len(model.releaseIDs)+1, DefaultReleaseRetention))
	ring = append(ring, stagedID)
	for _, id := range model.releaseIDs {
		if len(ring) < DefaultReleaseRetention {
			ring = append(ring, id)
		}
	}
	model.releaseIDs = ring
	m.dropAppDomains(appName)
	for _, d := range cand {
		m.domains[d] = appName
	}
}

func (m *storeStateMachine) RuleClaimAndAbortDomains(tc hegel.TestCase) {
	appName := hegel.Draw(tc, hegel.SampledFrom([]string{"alpha", "beta", "gamma", "delta"}))
	otherApp := "api-2"
	d := hegel.Draw(tc, hegel.SampledFrom([]string{"a.example.com", "b.example.com", "c.example.com", "d.example.com", "e.example.com"}))

	if m.domainConflictsOther(appName, []string{d}) {
		if claimID, err := m.store.ClaimDomains(appName, []string{d}); err == nil {
			tc.Errorf("ClaimDomains(%q, %q) succeeded despite conflict", appName, d)
			_ = m.store.ReleaseDomainClaim(claimID)
		}
		return
	}
	claimID, err := m.store.ClaimDomains(appName, []string{d})
	if err != nil {
		tc.Errorf("ClaimDomains(%q, %q) failed: %v", appName, d, err)
		return
	}
	// While claimID is live, another app must be rejected.
	if otherClaim, otherErr := m.store.ClaimDomains(otherApp, []string{d}); otherErr == nil {
		tc.Errorf("concurrent ClaimDomains(%q, %q) succeeded while %q held live claim", otherApp, d, appName)
		_ = m.store.ReleaseDomainClaim(otherClaim)
	}
	if err := m.store.ReleaseDomainClaim(claimID); err != nil {
		tc.Errorf("ReleaseDomainClaim(%q) failed: %v", claimID, err)
	}
}

func (m *storeStateMachine) RuleOpenPendingClaim(tc hegel.TestCase) {
	appName := hegel.Draw(tc, hegel.SampledFrom([]string{"alpha", "beta", "gamma", "delta", "web-1", "api-2"}))
	d := hegel.Draw(tc, hegel.SampledFrom([]string{"a.example.com", "b.example.com", "c.example.com", "d.example.com", "e.example.com"}))
	wantConflict := m.domainConflictsOther(appName, []string{d})
	claimID, err := m.store.ClaimDomains(appName, []string{d})
	if wantConflict {
		if err == nil {
			tc.Errorf("RuleOpenPendingClaim(%q, %q) succeeded despite conflict", appName, d)
			_ = m.store.ReleaseDomainClaim(claimID)
		}
		return
	}
	if err != nil {
		tc.Errorf("RuleOpenPendingClaim(%q, %q) failed: %v", appName, d, err)
		return
	}
	m.pendingClaims[claimID] = pendingClaimModel{app: appName, domains: []string{d}}
}

func (m *storeStateMachine) RuleReleasePendingClaim(tc hegel.TestCase) {
	if len(m.pendingClaims) == 0 {
		tc.Assume(false)
	}
	claimID := hegel.Draw(tc, hegel.SampledFrom(slices.Sorted(maps.Keys(m.pendingClaims))))
	if err := m.store.ReleaseDomainClaim(claimID); err != nil {
		tc.Errorf("RuleReleasePendingClaim(%q) failed: %v", claimID, err)
		return
	}
	delete(m.pendingClaims, claimID)
}

func (m *storeStateMachine) RuleSaveMetaFault(tc hegel.TestCase) {
	if len(m.apps) == 0 {
		tc.Assume(false)
	}
	appName := hegel.Draw(tc, hegel.SampledFrom(slices.Sorted(maps.Keys(m.apps))))
	model := m.apps[appName]
	if model.purging {
		tc.Assume(false)
	}
	m.failSaveMeta = true
	err := m.store.WithExistingApp(appName, func(tx *AppTx) error {
		meta := tx.Meta()
		meta.ActiveImage = "localhost/sublet-" + appName + ":should-not-persist"
		return tx.SaveMeta(meta)
	})
	m.failSaveMeta = false
	if err == nil {
		tc.Errorf("RuleSaveMetaFault(%q): expected SaveMeta to fail", appName)
	}
}

func (m *storeStateMachine) RuleClearDomains(tc hegel.TestCase) {
	appName := hegel.Draw(tc, hegel.SampledFrom([]string{"alpha", "beta", "gamma", "delta", "web-1", "api-2"}))
	if model, exists := m.apps[appName]; exists && !model.purging {
		_ = m.store.WithExistingApp(appName, func(tx *AppTx) error {
			meta := tx.Meta()
			meta.Status = StatusUndeployed
			return tx.SaveMeta(meta)
		})
	}
	delete(m.routes, appName)
	if err := m.store.ClearAppDomains(appName); err != nil {
		tc.Errorf("ClearAppDomains(%q) failed: %v", appName, err)
		return
	}
	m.dropAppDomains(appName)
}

func (m *storeStateMachine) RuleBeginPurge(tc hegel.TestCase) {
	if len(m.apps) == 0 {
		tc.Assume(false)
	}
	appName := hegel.Draw(tc, hegel.SampledFrom(slices.Sorted(maps.Keys(m.apps))))
	if err := m.store.WithAppForPurge(appName, func(tx *AppTx) error {
		if err := tx.Meta().Apply(EventPurgeBegin); err != nil {
			return err
		}
		return tx.SaveMeta(tx.Meta())
	}); err != nil {
		tc.Errorf("RuleBeginPurge(%q) failed: %v", appName, err)
		return
	}
	m.apps[appName].purging = true
}

func (m *storeStateMachine) RuleFinalizePurge(tc hegel.TestCase) {
	if len(m.apps) == 0 {
		tc.Assume(false)
	}
	appName := hegel.Draw(tc, hegel.SampledFrom(slices.Sorted(maps.Keys(m.apps))))
	model := m.apps[appName]
	if model.purging {
		delete(m.routes, appName)
	}
	err := m.store.FinalizePurge(appName)
	if !model.purging {
		if err == nil {
			tc.Errorf("FinalizePurge(%q) succeeded on non-purging app", appName)
		}
		return
	}
	if err != nil {
		tc.Errorf("FinalizePurge(%q) failed: %v", appName, err)
		return
	}
	delete(m.apps, appName)
	m.dropAppDomains(appName)
}

func (m *storeStateMachine) RulePurgeApp(tc hegel.TestCase) {
	if len(m.apps) == 0 {
		tc.Assume(false)
	}
	appName := hegel.Draw(tc, hegel.SampledFrom(slices.Sorted(maps.Keys(m.apps))))
	if len(m.routes[appName]) > 0 {
		if err := m.store.PurgeApp(appName); err == nil {
			tc.Errorf("PurgeApp(%q) succeeded while Traefik route still exists", appName)
			return
		}
		delete(m.routes, appName)
	}
	if err := m.store.PurgeApp(appName); err != nil {
		tc.Errorf("PurgeApp(%q) failed: %v", appName, err)
		return
	}
	delete(m.apps, appName)
	m.dropAppDomains(appName)
}

func (m *storeStateMachine) InvariantAllocationsDisjointAndConsistent(tc hegel.TestCase) {
	listed, err := m.store.ListApps()
	if err != nil {
		tc.Errorf("ListApps failed: %v", err)
		return
	}
	if len(listed) != len(m.apps) {
		tc.Errorf("ListApps count = %d, want %d", len(listed), len(m.apps))
		return
	}

	m.checkAppInvariants(tc, listed)
	m.checkUIDMapInvariant(tc)
	m.checkDomainInvariants(tc)
}

func (m *storeStateMachine) checkAppInvariants(tc hegel.TestCase, listed []*Meta) {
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
			continue
		}
		model := m.apps[meta.App]
		if meta.ID != model.id || meta.UIDOffset != model.uidOffset ||
			!maps.Equal(meta.Ports, model.ports) ||
			meta.ActiveSlot != model.slot || meta.ActiveImage != model.image ||
			(meta.Status == StatusPurging) != model.purging {
			tc.Errorf("meta mismatch for %q: got %+v, want %+v", meta.App, meta, model)
		}
		if !maps.Equal(meta.ActiveSecrets, model.secrets) {
			tc.Errorf("secrets mismatch for %q: got %v, want %v", meta.App, meta.ActiveSecrets, model.secrets)
		}
		for k, pair := range meta.Ports {
			if pair.PortA < MinAppPort || pair.PortA%2 != 0 || pair.PortB != pair.PortA+1 || pair.PortB > MaxAppPort {
				tc.Errorf("invalid port pair for %q[%s]: PortA=%d PortB=%d", meta.App, k, pair.PortA, pair.PortB)
			}
		}
		m.checkReleaseInvariants(tc, meta.App, model)

		if prev, dup := seenIDs[meta.ID]; dup {
			tc.Errorf("duplicate ID %d shared by %q and %q", meta.ID, prev, meta.App)
		}
		seenIDs[meta.ID] = meta.App

		for _, p := range meta.AllAllocatedPorts() {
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

func (m *storeStateMachine) checkReleaseInvariants(tc hegel.TestCase, app string, model *appModel) {
	rels, err := m.store.ListReleases(app)
	if err != nil {
		tc.Errorf("ListReleases(%q) failed: %v", app, err)
		return
	}
	gotIDs := make([]string, len(rels))
	for i, r := range rels {
		gotIDs[i] = r.ID
	}
	if !slices.Equal(gotIDs, model.releaseIDs) {
		tc.Errorf("ListReleases(%q) IDs = %v, want %v", app, gotIDs, model.releaseIDs)
	}
	if len(model.releaseIDs) == 0 {
		if _, err := m.store.LoadManifest(app); !errors.Is(err, os.ErrNotExist) {
			tc.Errorf("LoadManifest(%q) with 0 releases = %v, want ErrNotExist", app, err)
		}
		return
	}
	gotManifest, err := m.store.LoadManifest(app)
	if err != nil || string(gotManifest) != model.manifests[model.releaseIDs[0]] {
		tc.Errorf("LoadManifest(%q) = (%q, %v), want %q", app, gotManifest, err, model.manifests[model.releaseIDs[0]])
	}
	if len(model.releaseIDs) >= 2 {
		prev, prevRaw, err := m.store.PreviousRelease(app)
		if err != nil || prev.ID != model.releaseIDs[1] || string(prevRaw) != model.manifests[model.releaseIDs[1]] {
			tc.Errorf("PreviousRelease(%q) = (%+v, %q, %v), want id=%q", app, prev, prevRaw, err, model.releaseIDs[1])
		}
	}
}

func (m *storeStateMachine) checkUIDMapInvariant(tc hegel.TestCase) {
	umPath := filepath.Join(m.baseDir, EgressUIDMapDirName, UIDMapFileName)
	raw, err := os.ReadFile(umPath)
	if err != nil {
		if len(m.apps) > 0 {
			tc.Errorf("uidmap.json missing with %d active apps: %v", len(m.apps), err)
		}
		return
	}
	var um UIDMapFile
	if uErr := json.Unmarshal(raw, &um); uErr != nil {
		tc.Errorf("uidmap.json invalid JSON: %v", uErr)
		return
	}
	wantUM := make(map[string]int, len(m.apps))
	for name, model := range m.apps {
		wantUM[name] = model.uidOffset
	}
	if !maps.Equal(um.Apps, wantUM) {
		tc.Errorf("uidmap.json mismatch: got %v, want %v", um.Apps, wantUM)
	}
}

func (m *storeStateMachine) checkDomainInvariants(tc hegel.TestCase) {
	committed, err := m.store.CommittedDomains()
	if err != nil {
		tc.Errorf("CommittedDomains failed: %v", err)
		return
	}
	if !maps.Equal(committed, m.domains) {
		tc.Errorf("CommittedDomains = %v, want %v", committed, m.domains)
	}
	st, err := m.store.loadAllocStateLocked()
	if err != nil {
		tc.Errorf("loadAllocStateLocked failed: %v", err)
		return
	}
	if len(st.PendingClaims) != len(m.pendingClaims) {
		tc.Errorf("PendingClaims count = %d (%+v), want %d (%+v)", len(st.PendingClaims), st.PendingClaims, len(m.pendingClaims), m.pendingClaims)
		return
	}
	for id, want := range m.pendingClaims {
		got, ok := st.PendingClaims[id]
		if !ok || got.App != want.app || !slices.Equal(got.Domains, want.domains) {
			tc.Errorf("PendingClaims[%q] = %+v, want %+v", id, got, want)
		}
	}
}

func TestHegelStoreStateMachine(t *testing.T) {
	atomicfile.SetSkipSyncForTesting(t, true)
	hegel.Test(t, func(ht *hegel.T) {
		baseDir := t.TempDir()
		store, err := openTestStore(baseDir)
		if err != nil {
			ht.Fatalf("openTestStore(%q) failed: %v", baseDir, err)
		}
		store.PortAvailable = func(int) bool { return true }
		defer func() { _ = store.Close() }()

		sm := &storeStateMachine{
			t:             t,
			baseDir:       baseDir,
			store:         store,
			apps:          map[string]*appModel{},
			domains:       map[string]string{},
			routes:        map[string][]string{},
			pendingClaims: map[string]pendingClaimModel{},
		}
		atomicfile.SetBeforeWriteHookForTesting(t, func(relPath string) error {
			if sm.failSaveMeta && strings.HasSuffix(relPath, "/meta.toml") {
				return errors.New("injected SaveMeta failure")
			}
			return nil
		})
		store.RouteDomains = func(app string) ([]string, bool, error) {
			d, ok := sm.routes[app]
			return d, ok, nil
		}
		hegel.RunStateful(ht, sm,
			hegel.WithStatefulStepCount(20),
			hegel.WithAlwaysCheckInvariants("InvariantAllocationsDisjointAndConsistent"),
		)
	}, hegel.WithTestCases(40))
}
