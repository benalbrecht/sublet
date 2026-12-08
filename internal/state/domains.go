package state

import (
	"bytes"
	"crypto/rand"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/BurntSushi/toml"
	"gopkg.in/yaml.v3"

	"github.com/benalbrecht/sublet/internal/atomicfile"
	"github.com/benalbrecht/sublet/internal/validate"
)

// ErrDomainConflict is wrapped by domain claim/commit errors caused by cross-app ownership or pending claims.
var ErrDomainConflict = errors.New("domain conflict")

// DomainClaim records an in-flight deploy/rollback domain lease held outside .alloc.lock.
type DomainClaim struct {
	App       string   `toml:"app"`
	Domains   []string `toml:"domains"`
	PID       int      `toml:"pid"`
	BootID    string   `toml:"boot_id,omitempty"`
	StartTime uint64   `toml:"start_time,omitempty"`
}

// ClaimDomains reserves candidateDomains for app under .alloc.lock without blocking on any
// per-app flock. Collisions against another app's committed domains or live in-flight claims
// are rejected immediately; stale claims from crashed processes (dead PID and unlocked app.lock)
// are reconciled against the app's committed release and on-disk Traefik route before reclaiming.
// Callers must pass the returned claimID to SyncAppDomains on commit or ReleaseDomainClaim on abort.
// Lock ordering: callers must NOT hold any per-app flock (apps/.locks/<app>.lock).
func (s *Store) ClaimDomains(app string, candidateDomains []string) (string, error) {
	if err := validate.AppName(app); err != nil {
		return "", err
	}
	normalized, err := normalizeDomains(candidateDomains)
	if err != nil {
		return "", err
	}

	allocLock, err := s.acquireLock(filepath.Join("apps", ".alloc.lock"))
	if err != nil {
		return "", err
	}
	defer func() { _ = allocLock.unlock() }()

	st, err := s.loadAllocStateLocked()
	if err != nil {
		return "", err
	}
	if err := s.verifySubIDStarts(st.SubUIDStart, st.SubGIDStart); err != nil {
		return "", err
	}

	repaired, conflictErr := s.checkAndReconcileConflictsLocked(&st, app, normalized, true)
	if conflictErr != nil {
		if repaired {
			_ = s.saveAllocStateLocked(st)
		}
		return "", conflictErr
	}

	claimID := rand.Text()
	pid := os.Getpid()
	bootID, startTime, err := s.captureProcessIdentity(pid)
	if err != nil {
		return "", fmt.Errorf("capture process identity for domain claim: %w", err)
	}
	st.PendingClaims[claimID] = DomainClaim{
		App:       app,
		Domains:   normalized,
		PID:       pid,
		BootID:    bootID,
		StartTime: startTime,
	}
	if err := s.saveAllocStateLocked(st); err != nil {
		if errors.Is(err, atomicfile.ErrDirSync) {
			return claimID, err
		}
		return "", err
	}
	return claimID, nil
}

// CommitDomains releases claimID and replaces app's committed domains in .alloc.state
// with finalDomains under .alloc.lock. Prefer SyncAppDomains for deploys, rollbacks, and removals.
// Lock ordering: callers must NOT hold any per-app flock.
func (s *Store) CommitDomains(app, claimID string, finalDomains []string) error {
	if err := validate.AppName(app); err != nil {
		return err
	}
	normalized, err := normalizeDomains(finalDomains)
	if err != nil {
		return err
	}

	allocLock, err := s.acquireLock(filepath.Join("apps", ".alloc.lock"))
	if err != nil {
		return err
	}
	defer func() { _ = allocLock.unlock() }()

	st, err := s.loadAllocStateLocked()
	if err != nil {
		return err
	}

	repaired, conflictErr := s.checkAndReconcileConflictsLocked(&st, app, normalized, false)
	if conflictErr != nil {
		if repaired {
			_ = s.saveAllocStateLocked(st)
		}
		return conflictErr
	}
	if claimID != "" {
		delete(st.PendingClaims, claimID)
	}
	clearAppDomainsFromState(&st, app, false)
	for _, d := range normalized {
		if owner, exists := st.Domains[d]; exists && owner != app {
			return fmt.Errorf("domain %q is already claimed by app %q", d, owner)
		}
		st.Domains[d] = app
	}
	return s.saveAllocStateLocked(st)
}

// ErrAppLockBusy is returned by non-blocking fenced domain operations when another
// operation currently holds the per-app flock. Callers outside .alloc.lock may retry.
var ErrAppLockBusy = errors.New("app lock is busy")

// SyncAppDomains reconciles app's committed domains in .alloc.state directly from on-disk
// authoritative state (meta.toml + active release manifest + Traefik route) under strict
// .alloc.lock -> non-blocking app.lock ordering, and releases claimID when provided.
// If app.lock is busy, it returns ErrAppLockBusy without mutating PendingClaims so retries
// stay fenced. Returns app's authoritative domains and whether st.Domains changed.
// Lock ordering: callers must NOT hold any per-app flock.
func (s *Store) SyncAppDomains(app, claimID string) (domains []string, changed bool, err error) {
	if err := validate.AppName(app); err != nil {
		return nil, false, err
	}
	allocLock, err := s.acquireLock(filepath.Join("apps", ".alloc.lock"))
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = allocLock.unlock() }()

	appLock, busy, lockErr := s.tryAcquireAppLock(app)
	if lockErr != nil {
		return nil, false, fmt.Errorf("sync domains for %q: %w", app, lockErr)
	}
	if busy {
		// Retain claimID while another operation holds app.lock so domains stay reserved
		// until replacement ownership is persisted or this claim is proven obsolete.
		return nil, false, fmt.Errorf("sync domains for %q: %w; retaining pending claim", app, ErrAppLockBusy)
	}
	defer func() { _ = appLock.unlock() }()

	st, err := s.loadAllocStateLocked()
	if err != nil {
		return nil, false, err
	}

	domains, domChanged, held, syncErr := s.syncAppDomainsFromDiskLocked(&st, app, false, true)
	if syncErr != nil {
		return nil, false, fmt.Errorf("sync domains for %q: %w", app, syncErr)
	}
	if held {
		return nil, false, fmt.Errorf("sync domains for %q: live route disagrees with committed state; retaining pending claim", app)
	}

	stateDirty := domChanged
	if claimID != "" {
		if _, exists := st.PendingClaims[claimID]; exists {
			delete(st.PendingClaims, claimID)
			stateDirty = true
		}
	}
	if !stateDirty {
		return domains, false, nil
	}
	if err := s.saveAllocStateLocked(st); err != nil {
		if errors.Is(err, atomicfile.ErrDirSync) {
			return domains, domChanged, err
		}
		return nil, false, err
	}
	return domains, domChanged, nil
}

// ReleaseDomainClaim removes an uncommitted in-flight claim under .alloc.lock.
// Lock ordering: callers must NOT hold any per-app flock.
func (s *Store) ReleaseDomainClaim(claimID string) error {
	if claimID == "" {
		return nil
	}
	allocLock, err := s.acquireLock(filepath.Join("apps", ".alloc.lock"))
	if err != nil {
		return err
	}
	defer func() { _ = allocLock.unlock() }()

	st, err := s.loadAllocStateLocked()
	if err != nil {
		return err
	}
	if _, exists := st.PendingClaims[claimID]; !exists {
		return nil
	}
	delete(st.PendingClaims, claimID)
	return s.saveAllocStateLocked(st)
}

// ClearAppDomains reconciles app's domains from disk (clearing them when undeployed/purging/absent
// and no route exists) under strict .alloc.lock -> non-blocking app.lock ordering.
// Lock ordering: callers must NOT hold any per-app flock.
func (s *Store) ClearAppDomains(app string) error {
	_, _, err := s.SyncAppDomains(app, "")
	return err
}

// DomainSnapshot returns a single-read copy of both committed domains and in-flight
// pending domain claims from .alloc.state so callers never observe a torn pair.
func (s *Store) DomainSnapshot() (committed map[string]string, pending map[string]DomainClaim, err error) {
	st, err := s.readAllocState()
	if errors.Is(err, os.ErrNotExist) {
		return map[string]string{}, map[string]DomainClaim{}, nil
	}
	if err != nil {
		return nil, nil, err
	}
	committed = maps.Clone(st.Domains)
	if committed == nil {
		committed = map[string]string{}
	}
	pending = make(map[string]DomainClaim, len(st.PendingClaims))
	for id, c := range st.PendingClaims {
		cp := c
		cp.Domains = slices.Clone(c.Domains)
		pending[id] = cp
	}
	return committed, pending, nil
}

// CommittedDomains returns a copy of the current committed domain -> app map from .alloc.state.
func (s *Store) CommittedDomains() (map[string]string, error) {
	committed, _, err := s.DomainSnapshot()
	return committed, err
}

// PendingClaims returns a read-only copy of the current in-flight pending domain claims from .alloc.state.
func (s *Store) PendingClaims() (map[string]DomainClaim, error) {
	_, pending, err := s.DomainSnapshot()
	return pending, err
}

// checkAndReconcileConflictsLocked verifies that none of normalized are owned by another app's
// committed domains or live/ambiguous pending claims, reconciling crashed-process claims and
// dropped domains along the way.
func (s *Store) checkAndReconcileConflictsLocked(st *allocState, selfApp string, normalized []string, inFlightMsg bool) (repaired bool, err error) {
	wantSet := make(map[string]struct{}, len(normalized))
	for _, d := range normalized {
		wantSet[d] = struct{}{}
	}

	// 1. Reconcile any recorded committed owner that has pending claims (e.g. an app that
	// moved from old.example -> new.example and died after SaveMeta) before rejecting old.example.
	rep1, err := s.reconcileCommittedOwnersLocked(st, selfApp, normalized)
	if rep1 {
		repaired = true
	}
	if err != nil {
		return repaired, err
	}
	if err := findCommittedConflict(st, selfApp, normalized); err != nil {
		return repaired, err
	}

	// 2. Check against in-flight claims from other apps, reconciling crashed-process claims
	// against committed releases and on-disk Traefik routes.
	rep2, err := s.reconcileConflictingClaimsLocked(st, selfApp, wantSet, inFlightMsg)
	if rep2 {
		repaired = true
	}
	if err != nil {
		return repaired, err
	}

	// 3. Re-check committed domains and remaining pending claims after reconciliation.
	if err := findCommittedConflict(st, selfApp, normalized); err != nil {
		return repaired, err
	}
	return repaired, findPendingClaimConflict(st, selfApp, wantSet, inFlightMsg)
}

func (s *Store) reconcileCommittedOwnersLocked(st *allocState, selfApp string, normalized []string) (repaired bool, err error) {
	ownersToCheck := map[string]struct{}{}
	for _, d := range normalized {
		if owner, exists := st.Domains[d]; exists && owner != selfApp {
			ownersToCheck[owner] = struct{}{}
		}
	}
	for _, owner := range slices.Sorted(maps.Keys(ownersToCheck)) {
		changed, _, rErr := s.reconcileAppDomainsLocked(st, owner)
		if changed {
			repaired = true
		}
		if rErr != nil {
			return repaired, fmt.Errorf("reconcile domain owner %q: %w", owner, rErr)
		}
	}
	return repaired, nil
}

func (s *Store) reconcileConflictingClaimsLocked(st *allocState, selfApp string, wantSet map[string]struct{}, inFlightMsg bool) (repaired bool, err error) {
	claimApps := map[string]string{} // otherApp -> first conflicting domain
	for _, claim := range st.PendingClaims {
		if claim.App == selfApp {
			continue
		}
		for _, d := range claim.Domains {
			if _, ok := wantSet[d]; ok {
				if _, seen := claimApps[claim.App]; !seen {
					claimApps[claim.App] = d
				}
				break
			}
		}
	}
	for _, otherApp := range slices.Sorted(maps.Keys(claimApps)) {
		changed, held, rErr := s.reconcileAppDomainsLocked(st, otherApp)
		if changed {
			repaired = true
		}
		if rErr != nil {
			return repaired, fmt.Errorf("reconcile pending claim for %q: %w", otherApp, rErr)
		}
		if held {
			return repaired, pendingConflictError(claimApps[otherApp], otherApp, inFlightMsg)
		}
	}
	return repaired, nil
}

func findCommittedConflict(st *allocState, selfApp string, normalized []string) error {
	for _, d := range normalized {
		if owner, exists := st.Domains[d]; exists && owner != selfApp {
			return fmt.Errorf("domain %q is already claimed by app %q: %w", d, owner, ErrDomainConflict)
		}
	}
	return nil
}

func findPendingClaimConflict(st *allocState, selfApp string, wantSet map[string]struct{}, inFlightMsg bool) error {
	for _, claim := range st.PendingClaims {
		if claim.App == selfApp {
			continue
		}
		for _, d := range claim.Domains {
			if _, ok := wantSet[d]; ok {
				return pendingConflictError(d, claim.App, inFlightMsg)
			}
		}
	}
	return nil
}

func pendingConflictError(domain, app string, inFlightMsg bool) error {
	if inFlightMsg {
		return fmt.Errorf("domain %q is currently being claimed by an in-flight deploy of app %q: %w", domain, app, ErrDomainConflict)
	}
	return fmt.Errorf("domain %q is currently being claimed by app %q: %w", domain, app, ErrDomainConflict)
}

// reconcileAppDomainsLocked reconciles dead-PID pending claims for targetApp against its
// committed release and on-disk Traefik route under a non-blocking per-app flock.
// Returns held=true when targetApp has a live PID, busy app.lock, or an ambiguous on-disk
// route (e.g. crashed after publishRoute before SaveMeta, or StatusPurging with route present).
func (s *Store) reconcileAppDomainsLocked(st *allocState, targetApp string) (changed, held bool, err error) {
	if validate.AppName(targetApp) != nil {
		for id, claim := range st.PendingClaims {
			if claim.App == targetApp {
				delete(st.PendingClaims, id)
				changed = true
			}
		}
		return changed, false, nil
	}

	for _, claim := range st.PendingClaims {
		if claim.App == targetApp && s.isClaimAlive(claim) {
			return false, true, nil
		}
	}

	appLock, busy, lockErr := s.tryAcquireAppLock(targetApp)
	if lockErr != nil {
		return false, true, lockErr
	}
	if busy {
		return false, true, nil
	}
	defer func() { _ = appLock.unlock() }()

	_, changed, held, err = s.syncAppDomainsFromDiskLocked(st, targetApp, true, false)
	return changed, held, err
}

// syncAppDomainsFromDiskLocked derives targetApp's authoritative committed domains from disk
// (meta.toml + active release manifest + Traefik route) and aligns st.Domains in place.
// Callers must hold both .alloc.lock and app.lock for targetApp.
// When clearAllPending is true (dead-PID reconciliation), all PendingClaims for targetApp are
// cleared; otherwise only dead-PID claims are pruned when the app is undeployed/purging/absent.
// When checkConflicts is true (SyncAppDomains), conflicting owners/claims for committedDoms are
// reconciled before updating st.Domains.
func (s *Store) syncAppDomainsFromDiskLocked(st *allocState, targetApp string, clearAllPending, checkConflicts bool) (domains []string, changed, held bool, err error) {
	meta, metaErr := s.LoadMeta(targetApp)
	if metaErr != nil && !errors.Is(metaErr, os.ErrNotExist) {
		return nil, false, true, metaErr
	}
	routeDoms, routeExists, routeErr := s.readRouteDomains(targetApp)
	if routeErr != nil {
		return nil, false, true, routeErr
	}

	// When the app directory exists on disk, establish durability of its visible meta.toml
	// under our held .alloc.lock -> app.lock before dropping or replacing any hostname
	// reservation. On sync failure, keep both old and new hostnames fenced.
	if metaErr == nil {
		if syncErr := s.SyncAppDir(targetApp); syncErr != nil {
			return nil, false, true, fmt.Errorf("sync app dir %q before domain update: %w", targetApp, syncErr)
		}
	}

	// Undeployed, missing, or purging app: fail closed while a route file still exists.
	if metaErr != nil || meta.Status == StatusUndeployed || meta.Status == StatusPurging {
		if routeExists {
			return nil, false, true, nil
		}
		if clearAllPending {
			changed = clearAppDomainsFromState(st, targetApp, true)
		} else {
			changed = s.pruneAppDomainsAndDeadClaimsLocked(st, targetApp)
		}
		return nil, changed, false, nil
	}

	// Committed app (running, maintenance, stopped, or failed): read committed release domains.
	committedDoms, cErr := s.committedReleaseDomains(targetApp, meta)
	if cErr != nil {
		return nil, false, true, cErr
	}
	// If the on-disk route serves any domain not in the committed release (crash after
	// publishRoute, before SaveMeta), fail closed until the route is restored or removed.
	if routeExists && !isDomainSubset(routeDoms, committedDoms) {
		return nil, false, true, nil
	}

	if checkConflicts {
		repaired, conflictErr := s.checkAndReconcileConflictsLocked(st, targetApp, committedDoms, false)
		if conflictErr != nil {
			if repaired {
				_ = s.saveAllocStateLocked(*st)
			}
			return nil, false, false, conflictErr
		}
	}

	if s.pruneTargetPendingClaimsLocked(st, targetApp, clearAllPending) {
		changed = true
	}
	if replaceAppDomains(st, targetApp, committedDoms) {
		changed = true
	}
	return committedDoms, changed, false, nil
}

func (s *Store) pruneTargetPendingClaimsLocked(st *allocState, targetApp string, clearAll bool) bool {
	changed := false
	for id, claim := range st.PendingClaims {
		if claim.App != targetApp {
			continue
		}
		if clearAll || !s.isClaimAlive(claim) {
			delete(st.PendingClaims, id)
			changed = true
		}
	}
	return changed
}

func replaceAppDomains(st *allocState, app string, domains []string) bool {
	want := make(map[string]struct{}, len(domains))
	for _, d := range domains {
		want[d] = struct{}{}
	}
	changed := false
	for d, owner := range st.Domains {
		if owner == app {
			if _, keep := want[d]; !keep {
				delete(st.Domains, d)
				changed = true
			}
		}
	}
	for _, d := range domains {
		if owner, exists := st.Domains[d]; !exists {
			st.Domains[d] = app
			changed = true
		} else if owner != app {
			continue
		}
	}
	return changed
}

func clearAppDomainsFromState(st *allocState, app string, clearPending bool) bool {
	changed := false
	for d, owner := range st.Domains {
		if owner == app {
			delete(st.Domains, d)
			changed = true
		}
	}
	if clearPending {
		for id, claim := range st.PendingClaims {
			if claim.App == app {
				delete(st.PendingClaims, id)
				changed = true
			}
		}
	}
	return changed
}

func normalizeDomains(domains []string) ([]string, error) {
	for _, raw := range domains {
		if err := validate.Domain(strings.ToLower(strings.TrimSpace(raw))); err != nil {
			return nil, err
		}
	}
	out := validate.NormalizeDomains(domains)
	if out == nil {
		return []string{}, nil
	}
	return out, nil
}

func isDomainSubset(sub, super []string) bool {
	if len(sub) == 0 {
		return true
	}
	superSet := make(map[string]struct{}, len(super))
	for _, d := range super {
		superSet[d] = struct{}{}
	}
	for _, d := range sub {
		if _, ok := superSet[d]; !ok {
			return false
		}
	}
	return true
}

func (s *Store) committedReleaseDomains(app string, meta *Meta) ([]string, error) {
	if meta == nil || meta.ActiveReleaseID == "" {
		return nil, nil
	}
	if err := validate.ReleaseID(meta.ActiveReleaseID); err != nil {
		return nil, fmt.Errorf("invalid active release id %q for %q", meta.ActiveReleaseID, app)
	}
	raw, err := s.root.ReadFile(filepath.Join("apps", app, "releases", meta.ActiveReleaseID, "sublet.toml"))
	if err != nil {
		return nil, fmt.Errorf("read active release manifest for %q: %w", app, err)
	}
	var m struct {
		Routes []struct {
			Domains []string `toml:"domains"`
		} `toml:"routes"`
	}
	if err := toml.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("decode active release manifest for %q: %w", app, err)
	}
	var all []string
	for _, r := range m.Routes {
		all = append(all, r.Domains...)
	}
	return normalizeDomains(all)
}

var traefikHostRuleRe = regexp.MustCompile("Host\\(`([^`]+)`\\)")

func (s *Store) readRouteDomains(app string) ([]string, bool, error) {
	if s.RouteDomains != nil {
		return s.RouteDomains(app)
	}
	raw, err := s.root.ReadFile(filepath.Join("traefik", "apps.d", app+".yml"))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, err
	}
	var doc struct {
		HTTP struct {
			Routers map[string]struct {
				Rule string `yaml:"rule"`
			} `yaml:"routers"`
		} `yaml:"http"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return nil, true, fmt.Errorf("parse traefik route for %q: %w", app, err)
	}
	seen := map[string]struct{}{}
	var out []string
	for _, r := range doc.HTTP.Routers {
		for _, m := range traefikHostRuleRe.FindAllStringSubmatch(r.Rule, -1) {
			if len(m) < 2 {
				continue
			}
			d := strings.ToLower(strings.TrimSpace(m[1]))
			if d == "" {
				continue
			}
			if _, dup := seen[d]; dup {
				continue
			}
			seen[d] = struct{}{}
			out = append(out, d)
		}
	}
	slices.Sort(out)
	return out, true, nil
}

func (s *Store) captureProcessIdentity(pid int) (bootID string, startTime uint64, err error) {
	if s.BootID != nil || runtime.GOOS == "linux" {
		bootID, err = s.currentBootID()
		if err != nil {
			return "", 0, fmt.Errorf("read boot_id: %w", err)
		}
		if bootID == "" {
			return "", 0, errors.New("read boot_id: empty boot_id")
		}
	}
	if s.PIDStartTime != nil || runtime.GOOS == "linux" {
		startTime, err = s.pidStartTime(pid)
		if err != nil {
			return "", 0, fmt.Errorf("read start_time for pid %d: %w", pid, err)
		}
		if startTime == 0 {
			return "", 0, fmt.Errorf("read start_time for pid %d: zero start_time", pid)
		}
	}
	return bootID, startTime, nil
}

func (s *Store) isClaimAlive(claim DomainClaim) bool {
	if claim.PID <= 0 {
		return false
	}
	if claim.BootID != "" && (s.BootID != nil || runtime.GOOS == "linux") {
		curBoot, err := s.currentBootID()
		if err != nil || curBoot == "" {
			// Unknown is not absent: fail closed when host boot identity cannot be read.
			return true
		}
		if claim.BootID != curBoot {
			return false
		}
	}
	if claim.StartTime != 0 && (s.PIDStartTime != nil || runtime.GOOS == "linux") {
		curStart, err := s.pidStartTime(claim.PID)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return false
			}
			// Unknown is not absent: EACCES or transient /proc read error keeps claim fenced.
			return true
		}
		if curStart != claim.StartTime {
			return false
		}
	}
	return s.isPIDAlive(claim.PID)
}

func (s *Store) currentBootID() (string, error) {
	if s.BootID != nil {
		id, err := s.BootID()
		return strings.TrimSpace(id), err
	}
	return defaultBootID()
}

func (s *Store) pidStartTime(pid int) (uint64, error) {
	if pid <= 0 {
		return 0, os.ErrNotExist
	}
	if s.PIDStartTime != nil {
		return s.PIDStartTime(pid)
	}
	return defaultPIDStartTime(pid)
}

func readProcFile(relPath string) ([]byte, error) {
	procRoot, err := os.OpenRoot("/proc")
	if err != nil {
		return nil, err
	}
	defer func() { _ = procRoot.Close() }()
	return procRoot.ReadFile(relPath)
}

func defaultBootID() (string, error) {
	raw, err := readProcFile("sys/kernel/random/boot_id")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(raw)), nil
}

func defaultPIDStartTime(pid int) (uint64, error) {
	raw, err := readProcFile(filepath.Join(strconv.Itoa(pid), "stat"))
	if err != nil {
		return 0, err
	}
	v, ok := parseProcStatStartTime(raw)
	if !ok {
		return 0, fmt.Errorf("parse /proc/%d/stat start_time", pid)
	}
	return v, nil
}

// parseProcStatStartTime extracts field 22 (starttime in clock ticks) from Linux /proc/<pid>/stat.
func parseProcStatStartTime(raw []byte) (uint64, bool) {
	_, after, ok := bytes.CutLast(raw, []byte(")"))
	if !ok {
		return 0, false
	}
	fields := strings.Fields(string(after))
	// Field 3 (state) is fields[0], so field 22 (starttime) is fields[19].
	if len(fields) <= 19 {
		return 0, false
	}
	v, err := strconv.ParseUint(fields[19], 10, 64)
	if err != nil || v == 0 {
		return 0, false
	}
	return v, true
}

func (s *Store) isPIDAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	aliveFn := s.PIDAlive
	if aliveFn == nil {
		aliveFn = defaultPIDAlive
	}
	return aliveFn(pid)
}

func (s *Store) tryAcquireAppLock(app string) (handle *flockHandle, busy bool, err error) {
	f, err := s.root.OpenFile(appLockRelPath(app), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, false, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, true, nil
		}
		return nil, false, err
	}
	return &flockHandle{file: f}, false, nil
}

func defaultPIDAlive(pid int) bool {
	// Only err == nil proves the PID is alive and owned by the same runtime UID;
	// EPERM means the PID belongs to another user (e.g. recycled after reboot/crash).
	return syscall.Kill(pid, 0) == nil
}
