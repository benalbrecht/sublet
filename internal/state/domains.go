package state

import (
	"crypto/rand"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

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
// are garbage-collected automatically. Callers must pass the returned claimID to CommitDomains
// on commit or ReleaseDomainClaim on abort.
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

	// 1. Check against committed domains owned by other apps.
	for _, d := range normalized {
		if owner, exists := st.Domains[d]; exists && owner != app {
			return "", fmt.Errorf("domain %q is already claimed by app %q", d, owner)
		}
	}

	// 2. Check against in-flight claims from other apps, reclaiming crashed-process claims.
	wantSet := make(map[string]struct{}, len(normalized))
	for _, d := range normalized {
		wantSet[d] = struct{}{}
	}
	var staleIDs []string
	for claimID, claim := range st.PendingClaims {
		if claim.App == app {
			continue
		}
		var conflict string
		for _, d := range claim.Domains {
			if _, ok := wantSet[d]; ok {
				conflict = d
				break
			}
		}
		if conflict == "" {
			continue
		}
		if s.isClaimStaleLocked(claim) {
			staleIDs = append(staleIDs, claimID)
			continue
		}
		return "", fmt.Errorf("domain %q is currently being claimed by an in-flight deploy of app %q", conflict, claim.App)
	}
	for _, id := range staleIDs {
		delete(st.PendingClaims, id)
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
// with finalDomains under .alloc.lock.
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
	if claimID != "" {
		delete(st.PendingClaims, claimID)
	}
	// Verify no live pending claim from another app covers any domain we are committing,
	// pruning stale claims from crashed processes along the way.
	wantSet := make(map[string]struct{}, len(normalized))
	for _, d := range normalized {
		wantSet[d] = struct{}{}
	}
	for id, claim := range st.PendingClaims {
		if claim.App == app {
			continue
		}
		var conflict string
		for _, cd := range claim.Domains {
			if _, ok := wantSet[cd]; ok {
				conflict = cd
				break
			}
		}
		if conflict == "" {
			continue
		}
		if s.isClaimStaleLocked(claim) {
			delete(st.PendingClaims, id)
			continue
		}
		return fmt.Errorf("domain %q is currently being claimed by app %q", conflict, claim.App)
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

// ClearAppDomains removes all committed domains (and any pending claims) owned by app
// under .alloc.lock. Used by `sublet rm` (without --purge-data).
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

	st, err := s.loadAllocStateLocked()
	if err != nil {
		return err
	}
	if !clearAppDomainsFromState(&st, app, true) {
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

func (s *Store) isClaimStaleLocked(claim DomainClaim) bool {
	aliveFn := s.PIDAlive
	if aliveFn == nil {
		aliveFn = defaultPIDAlive
	}
	if claim.PID > 0 && aliveFn(claim.PID) {
		return false
	}
	if validate.AppName(claim.App) != nil {
		return true
	}
	unlocked, err := s.isAppLockFreeNonBlocking(claim.App)
	return err == nil && unlocked
}

func (s *Store) isAppLockFreeNonBlocking(app string) (bool, error) {
	f, err := s.root.OpenFile(appLockRelPath(app), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return false, err
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return false, nil
		}
		return false, err
	}
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return true, nil
}

func defaultPIDAlive(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}
