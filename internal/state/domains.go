package state

import (
	"crypto/rand"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"

	"github.com/BurntSushi/toml"
	"gopkg.in/yaml.v3"

	"github.com/benalbrecht/sublet/internal/validate"
)

// DomainClaim records an in-flight deploy/rollback domain lease held outside .alloc.lock.
type DomainClaim struct {
	App     string   `toml:"app"`
	Domains []string `toml:"domains"`
	PID     int      `toml:"pid"`
}

// ClaimDomains reserves candidateDomains for app under .alloc.lock without blocking on any
// per-app flock. Collisions against another app's committed domains or live in-flight claims
// are rejected immediately; stale claims from crashed processes (dead PID and unlocked app.lock)
// are reconciled against the app's committed release and on-disk Traefik route before reclaiming.
// Callers must pass the returned claimID to CommitDomainsForRelease on commit or ReleaseDomainClaim on abort.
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

	repaired, conflictErr := s.checkAndReconcileConflictsLocked(&st, app, normalized, true)
	if conflictErr != nil {
		if repaired {
			_ = s.saveAllocStateLocked(st)
		}
		return "", conflictErr
	}

	claimID := rand.Text()
	st.PendingClaims[claimID] = DomainClaim{
		App:     app,
		Domains: normalized,
		PID:     os.Getpid(),
	}
	if err := s.saveAllocStateLocked(st); err != nil {
		return "", err
	}
	return claimID, nil
}

// CommitDomains releases claimID and replaces app's committed domains in .alloc.state
// with finalDomains under .alloc.lock. Prefer CommitDomainsForRelease for deploys and rollbacks.
// Lock ordering: callers must NOT hold any per-app flock.
func (s *Store) CommitDomains(app, claimID string, finalDomains []string) error {
	return s.commitDomains(app, claimID, "", finalDomains, false)
}

// CommitDomainsForRelease fences domain finalization against concurrent deploys, rollbacks,
// and removals by verifying app's live lifecycle status, on-disk route, and active release ID
// under a non-blocking per-app flock (strict .alloc.lock -> app.lock order).
// Lock ordering: callers must NOT hold any per-app flock.
func (s *Store) CommitDomainsForRelease(app, claimID, releaseID string, finalDomains []string) error {
	return s.commitDomains(app, claimID, releaseID, finalDomains, true)
}

func (s *Store) commitDomains(app, claimID, releaseID string, finalDomains []string, fenced bool) error {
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

	if fenced {
		handled, err := s.commitDomainsFencedLocked(&st, app, claimID, releaseID)
		if err != nil || handled {
			return err
		}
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

func (s *Store) commitDomainsFencedLocked(st *allocState, app, claimID, releaseID string) (handled bool, err error) {
	appLock, busy, lockErr := s.tryAcquireAppLock(app)
	if lockErr != nil {
		return false, fmt.Errorf("commit domains for %q: %w", app, lockErr)
	}
	if busy {
		// Retain claimID while another operation holds app.lock so domains stay reserved
		// until replacement ownership is persisted or this claim is proven obsolete.
		return false, fmt.Errorf("commit domains for %q: %w; retaining pending claim", app, ErrAppLockBusy)
	}
	defer func() { _ = appLock.unlock() }()

	meta, metaErr := s.LoadMeta(app)
	if metaErr != nil && !errors.Is(metaErr, os.ErrNotExist) {
		return false, fmt.Errorf("commit domains for %q: read meta: %w", app, metaErr)
	}
	routeDoms, routeExists, routeErr := s.readRouteDomains(app)
	if routeErr != nil {
		return false, fmt.Errorf("commit domains for %q: read route: %w", app, routeErr)
	}

	// Lifecycle status and route absence take precedence over ActiveReleaseID equality
	// (plain rm sets StatusUndeployed and removes the route while preserving ActiveReleaseID).
	if metaErr != nil || meta.EffectiveStatus() == StatusUndeployed || meta.EffectiveStatus() == StatusPurging {
		if routeExists {
			return false, fmt.Errorf("commit domains for %q: app status is %q while route is still present; retaining pending claim", app, statusLabel(meta, metaErr))
		}
		if claimID != "" {
			delete(st.PendingClaims, claimID)
		}
		return true, s.saveAllocStateLocked(*st)
	}

	// If a newer deploy/rollback superseded releaseID, reconcile to the current committed
	// release instead of overwriting st.Domains with stale finalDomains.
	if releaseID != "" && meta.ActiveReleaseID != "" && meta.ActiveReleaseID != releaseID {
		return true, s.commitSupersededReleaseLocked(st, app, claimID, meta, routeDoms, routeExists)
	}
	return false, nil
}

func (s *Store) commitSupersededReleaseLocked(st *allocState, app, claimID string, meta *Meta, routeDoms []string, routeExists bool) error {
	committedDoms, cErr := s.committedReleaseDomains(app, meta)
	if cErr != nil {
		return fmt.Errorf("commit domains for %q: read current release %q: %w", app, meta.ActiveReleaseID, cErr)
	}
	if routeExists && !isDomainSubset(routeDoms, committedDoms) {
		return fmt.Errorf("commit domains for %q: live route disagrees with committed release %q; retaining pending claim", app, meta.ActiveReleaseID)
	}
	repaired, conflictErr := s.checkAndReconcileConflictsLocked(st, app, committedDoms, false)
	if conflictErr != nil {
		if repaired {
			_ = s.saveAllocStateLocked(*st)
		}
		return conflictErr
	}
	replaceAppDomains(st, app, committedDoms)
	if claimID != "" {
		delete(st.PendingClaims, claimID)
	}
	return s.saveAllocStateLocked(*st)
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

// ClearAppDomains removes committed domains (and dead-PID pending claims) owned by app
// under .alloc.lock after verifying app is undeployed/purging/absent and has no live route.
// Used by `sublet rm` (without --purge-data).
// Lock ordering: callers must NOT hold any per-app flock.
func (s *Store) ClearAppDomains(app string) error {
	if err := validate.AppName(app); err != nil {
		return err
	}
	allocLock, err := s.acquireLock(filepath.Join("apps", ".alloc.lock"))
	if err != nil {
		return err
	}
	defer func() { _ = allocLock.unlock() }()

	appLock, busy, lockErr := s.tryAcquireAppLock(app)
	if lockErr != nil {
		return fmt.Errorf("clear domains for %q: %w", app, lockErr)
	}
	if busy {
		return fmt.Errorf("clear domains for %q: app lock is busy", app)
	}
	defer func() { _ = appLock.unlock() }()

	meta, metaErr := s.LoadMeta(app)
	if metaErr != nil && !errors.Is(metaErr, os.ErrNotExist) {
		return fmt.Errorf("clear domains for %q: read meta: %w", app, metaErr)
	}
	_, routeExists, routeErr := s.readRouteDomains(app)
	if routeErr != nil {
		return fmt.Errorf("clear domains for %q: read route: %w", app, routeErr)
	}
	if routeExists {
		return fmt.Errorf("clear domains for %q: traefik route is still present", app)
	}
	// If a redeploy committed before this delayed ClearAppDomains ran, leave its
	// committed domains and pending claims untouched.
	if metaErr == nil && meta.EffectiveStatus() != StatusUndeployed && meta.EffectiveStatus() != StatusPurging {
		return nil
	}

	st, err := s.loadAllocStateLocked()
	if err != nil {
		return err
	}
	changed := clearAppDomainsFromState(&st, app, false)
	// Prune only dead-PID pending claims for app; preserve any live-PID claim from a new redeploy.
	for id, claim := range st.PendingClaims {
		if claim.App != app {
			continue
		}
		if s.isPIDAlive(claim.PID) {
			continue
		}
		delete(st.PendingClaims, id)
		changed = true
	}
	if !changed {
		return nil
	}
	return s.saveAllocStateLocked(st)
}

// CommittedDomains returns a copy of the current committed domain -> app map from .alloc.state.
func (s *Store) CommittedDomains() (map[string]string, error) {
	st, err := s.loadAllocStateLocked()
	if err != nil {
		return nil, err
	}
	return maps.Clone(st.Domains), nil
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
		if owner, exists := st.Domains[d]; exists && owner != selfApp && hasPendingClaimsForApp(st, owner) {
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
			return fmt.Errorf("domain %q is already claimed by app %q", d, owner)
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
		return fmt.Errorf("domain %q is currently being claimed by an in-flight deploy of app %q", domain, app)
	}
	return fmt.Errorf("domain %q is currently being claimed by app %q", domain, app)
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
		if claim.App == targetApp && s.isPIDAlive(claim.PID) {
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

	meta, metaErr := s.LoadMeta(targetApp)
	if metaErr != nil && !errors.Is(metaErr, os.ErrNotExist) {
		return false, true, metaErr
	}
	routeDoms, routeExists, routeErr := s.readRouteDomains(targetApp)
	if routeErr != nil {
		return false, true, routeErr
	}

	// Undeployed, missing, or purging app: fail closed while a route file still exists.
	if metaErr != nil || meta.EffectiveStatus() == StatusUndeployed || meta.EffectiveStatus() == StatusPurging {
		if routeExists {
			return false, true, nil
		}
		changed = clearAppDomainsFromState(st, targetApp, true)
		return changed, false, nil
	}

	// Committed app (running, maintenance, stopped, or failed): read committed release domains.
	committedDoms, cErr := s.committedReleaseDomains(targetApp, meta)
	if cErr != nil {
		return false, true, cErr
	}
	// If the on-disk route serves any domain not in the committed release (crash after
	// publishRoute, before SaveMeta), fail closed until the route is restored or removed.
	if routeExists && !isDomainSubset(routeDoms, committedDoms) {
		return false, true, nil
	}

	// Safe to reconcile: remove dead-PID pending claims and align st.Domains with committedDoms.
	for id, claim := range st.PendingClaims {
		if claim.App == targetApp {
			delete(st.PendingClaims, id)
			changed = true
		}
	}
	if replaceAppDomains(st, targetApp, committedDoms) {
		changed = true
	}
	return changed, false, nil
}

func hasPendingClaimsForApp(st *allocState, app string) bool {
	for _, claim := range st.PendingClaims {
		if claim.App == app {
			return true
		}
	}
	return false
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
	seen := make(map[string]struct{}, len(domains))
	out := make([]string, 0, len(domains))
	for _, raw := range domains {
		d := strings.ToLower(strings.TrimSpace(raw))
		if err := validate.Domain(d); err != nil {
			return nil, err
		}
		if _, dup := seen[d]; dup {
			continue
		}
		seen[d] = struct{}{}
		out = append(out, d)
	}
	slices.Sort(out)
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

func statusLabel(meta *Meta, metaErr error) string {
	if metaErr != nil || meta == nil {
		return "missing"
	}
	return string(meta.EffectiveStatus())
}

func (s *Store) committedReleaseDomains(app string, meta *Meta) ([]string, error) {
	if meta == nil || meta.ActiveReleaseID == "" {
		return nil, nil
	}
	if !releaseIDRe.MatchString(meta.ActiveReleaseID) {
		return nil, fmt.Errorf("invalid active release id %q for %q", meta.ActiveReleaseID, app)
	}
	raw, err := s.root.ReadFile(filepath.Join("apps", app, "releases", meta.ActiveReleaseID, "sublet.toml"))
	if err != nil {
		return nil, fmt.Errorf("read active release manifest for %q: %w", app, err)
	}
	var m struct {
		Domains []string `toml:"domains"`
	}
	if err := toml.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("decode active release manifest for %q: %w", app, err)
	}
	return normalizeDomains(m.Domains)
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
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}
