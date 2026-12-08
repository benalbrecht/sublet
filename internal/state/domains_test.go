package state

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func TestDomainClaimsConcurrentNonBlockingAndStaleGC(t *testing.T) {
	store, err := openTestStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	store.PortAvailable = func(int) bool { return true }
	uidFn := func(id int) int { return (id-1)*65536 + 1 }

	// 1. Concurrent ClaimDomains across two apps for the same domain: exactly one wins.
	var winners atomic.Int32
	var winningApp string
	var winningClaim string
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, app := range []string{"alpha", "beta"} {
		wg.Go(func() {
			claimID, err := store.ClaimDomains(app, []string{"Shared.Example.COM"})
			if err == nil {
				winners.Add(1)
				mu.Lock()
				winningApp = app
				winningClaim = claimID
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	if winners.Load() != 1 {
		t.Fatalf("expected exactly 1 winning ClaimDomains, got %d", winners.Load())
	}

	// Commit winner's release and domain; loser must still be rejected.
	_ = commitSyntheticRelease(t, store, winningApp, []string{"shared.example.com"})
	if err := store.CommitDomains(winningApp, winningClaim, []string{"shared.example.com"}); err != nil {
		t.Fatalf("CommitDomains failed: %v", err)
	}
	otherApp := "alpha"
	if winningApp == "alpha" {
		otherApp = "beta"
	}
	if _, err := store.ClaimDomains(otherApp, []string{"shared.example.com"}); err == nil || !strings.Contains(err.Error(), "already claimed") {
		t.Fatalf("expected committed collision error, got %v", err)
	}

	// 2. Non-blocking guarantee: while app-a holds app.lock, app-b can ClaimDomains & CommitDomains immediately.
	entered := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- store.WithEnsuredApp("app-a", uidFn, func(_ *AppTx) error {
			close(entered)
			<-release
			return nil
		})
	}()
	<-entered
	claimB, err := store.ClaimDomains("app-b", []string{"b.example.com"})
	if err != nil {
		t.Fatalf("ClaimDomains blocked or failed while app-a held app.lock: %v", err)
	}
	if err := store.CommitDomains("app-b", claimB, []string{"b.example.com"}); err != nil {
		t.Fatalf("CommitDomains blocked or failed while app-a held app.lock: %v", err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("WithEnsuredApp(app-a) failed: %v", err)
	}

	// 3. Aborted deploy ReleaseDomainClaim frees in-flight claim without disturbing committed domains.
	abortClaim, err := store.ClaimDomains("app-b", []string{"b.example.com", "temp.example.com"})
	if err != nil {
		t.Fatalf("ClaimDomains failed: %v", err)
	}
	if _, err := store.ClaimDomains("app-a", []string{"temp.example.com"}); err == nil {
		t.Fatal("expected in-flight collision for temp.example.com")
	}
	if err := store.ReleaseDomainClaim(abortClaim); err != nil {
		t.Fatalf("ReleaseDomainClaim failed: %v", err)
	}
	committed, err := store.CommittedDomains()
	if err != nil {
		t.Fatal(err)
	}
	if committed["b.example.com"] != "app-b" {
		t.Fatalf("ReleaseDomainClaim disturbed committed domain: %v", committed)
	}
	if _, exists := committed["temp.example.com"]; exists {
		t.Fatalf("aborted domain leaked into committed map: %v", committed)
	}

	// 4. Stale claim from a crashed process (dead PID + unlocked app.lock) is reclaimed automatically.
	deadPID := 99999999
	store.PIDAlive = func(pid int) bool { return pid != deadPID }
	st, err := store.loadAllocStateLocked()
	if err != nil {
		t.Fatal(err)
	}
	st.PendingClaims["crashed-claim"] = DomainClaim{
		App:     "crashed-app",
		Domains: []string{"reclaim.example.com"},
		PID:     deadPID,
	}
	if err := store.saveAllocStateLocked(st); err != nil {
		t.Fatal(err)
	}
	reclaimID, err := store.ClaimDomains("app-a", []string{"reclaim.example.com"})
	if err != nil {
		t.Fatalf("expected stale claim to be garbage-collected, got %v", err)
	}
	if err := store.CommitDomains("app-a", reclaimID, []string{"reclaim.example.com"}); err != nil {
		t.Fatal(err)
	}

	// 5. Replacing domains in CommitDomains frees dropped domains; ClearAppDomains clears all.
	if err := store.CommitDomains("app-a", "", []string{"a-new.example.com"}); err != nil {
		t.Fatal(err)
	}
	committed, err = store.CommittedDomains()
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"shared.example.com": winningApp,
		"b.example.com":      "app-b",
		"a-new.example.com":  "app-a",
	}
	if !maps.Equal(committed, want) {
		t.Fatalf("CommittedDomains = %v, want %v", committed, want)
	}
	if err := store.ClearAppDomains("app-a"); err != nil {
		t.Fatal(err)
	}
	committed, err = store.CommittedDomains()
	if err != nil {
		t.Fatal(err)
	}
	delete(want, "a-new.example.com")
	if !maps.Equal(committed, want) {
		t.Fatalf("after ClearAppDomains: got %v, want %v", committed, want)
	}

	// 6. CommitDomains must reject domains covered by another app's live pending claim.
	liveClaimID, err := store.ClaimDomains("app-c", []string{"pending-only.example.com"})
	if err != nil {
		t.Fatalf("ClaimDomains app-c: %v", err)
	}
	if err := store.CommitDomains("app-a", "", []string{"pending-only.example.com"}); err == nil {
		t.Fatal("expected CommitDomains to reject domain held by app-c's live pending claim")
	}
	if err := store.ReleaseDomainClaim(liveClaimID); err != nil {
		t.Fatal(err)
	}

	// 7. PurgeApp on an already-removed app directory still clears stale committed domains.
	if err := store.CommitDomains("ghost-app", "", []string{"ghost.example.com"}); err != nil {
		t.Fatal(err)
	}
	if err := store.PurgeApp("ghost-app"); err != nil {
		t.Fatalf("PurgeApp ghost-app: %v", err)
	}
	committed, err = store.CommittedDomains()
	if err != nil {
		t.Fatal(err)
	}
	if _, exists := committed["ghost.example.com"]; exists {
		t.Fatalf("expected PurgeApp to clear ghost.example.com even when apps/ghost-app was missing, got %v", committed)
	}
}

func TestClaimDomainsDeadPIDWithHeldAppLockNotReclaimed(t *testing.T) {
	t.Parallel()
	store, err := openTestStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	deadPID := 99999998
	store.PIDAlive = func(pid int) bool { return pid != deadPID }

	// Hold locked-app's per-app flock while recording a pending claim with a dead PID.
	appLock, err := store.acquireLock(appLockRelPath("locked-app"))
	if err != nil {
		t.Fatalf("acquireLock: %v", err)
	}
	locked := true
	t.Cleanup(func() {
		if locked {
			_ = appLock.unlock()
		}
	})

	st, err := store.loadAllocStateLocked()
	if err != nil {
		t.Fatal(err)
	}
	st.PendingClaims["dead-pid-held-lock"] = DomainClaim{
		App:     "locked-app",
		Domains: []string{"held-lock.example.com"},
		PID:     deadPID,
	}
	if err := store.saveAllocStateLocked(st); err != nil {
		t.Fatal(err)
	}

	// Because the per-app flock is still held, isClaimStaleLocked must treat the claim as live.
	if _, err := store.ClaimDomains("other-app", []string{"held-lock.example.com"}); err == nil {
		t.Fatal("expected ClaimDomains to reject pending claim while per-app flock is still held")
	} else if !strings.Contains(err.Error(), "currently being claimed by an in-flight deploy") {
		t.Fatalf("expected in-flight claim error, got: %v", err)
	}

	// Once the per-app flock is released, the dead-PID claim is reclaimed cleanly.
	if err := appLock.unlock(); err != nil {
		t.Fatalf("unlock: %v", err)
	}
	locked = false
	if _, err := store.ClaimDomains("other-app", []string{"held-lock.example.com"}); err != nil {
		t.Fatalf("expected ClaimDomains to reclaim stale claim after flock release, got: %v", err)
	}
}

func commitSyntheticRelease(t *testing.T, store *Store, app string, domains []string) string {
	t.Helper()
	uidFn := func(id int) int { return (id-1)*65536 + 1 }
	var relID string
	quoted := make([]string, len(domains))
	for i, d := range domains {
		quoted[i] = fmt.Sprintf("%q", d)
	}
	manifestRaw := []byte(fmt.Sprintf("app = %q\n[[routes]]\nport = 3000\ndomains = [%s]\n", app, strings.Join(quoted, ", ")))
	if err := store.WithEnsuredApp(app, uidFn, func(tx *AppTx) error {
		snap, err := tx.StageRelease(ReleaseSnapshot{Image: "localhost/sublet-" + app + ":v1"}, manifestRaw)
		if err != nil {
			return err
		}
		meta := tx.Meta()
		meta.ActiveImage = snap.Image
		meta.RecordRelease(snap.ID, DefaultReleaseRetention)
		if err := meta.Apply(EventDeployOK); err != nil {
			return err
		}
		relID = snap.ID
		return tx.SaveMeta(meta)
	}); err != nil {
		t.Fatalf("commitSyntheticRelease(%s): %v", app, err)
	}
	return relID
}

func TestDomainCrashRecoveryAndFencing(t *testing.T) {
	t.Parallel()
	uidFn := func(id int) int { return (id-1)*65536 + 1 }
	deadPID := 99999997

	t.Run("crash_before_publishRoute_reclaims_candidate_only_domain", func(t *testing.T) {
		store, err := openTestStore(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = store.Close() })
		store.PortAvailable = func(int) bool { return true }
		store.PIDAlive = func(pid int) bool { return pid != deadPID }
		routes := map[string][]string{"app-a": {"old.example.com"}}
		store.RouteDomains = func(app string) ([]string, bool, error) {
			d, ok := routes[app]
			return d, ok, nil
		}

		_ = commitSyntheticRelease(t, store, "app-a", []string{"old.example.com"})
		c1, err := store.ClaimDomains("app-a", []string{"old.example.com"})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := store.SyncAppDomains("app-a", c1); err != nil {
			t.Fatal(err)
		}

		// Dead pending claim for cand.example.com, but route still only serves old.example.com.
		st, err := store.loadAllocStateLocked()
		if err != nil {
			t.Fatal(err)
		}
		st.PendingClaims["dead-pre-route"] = DomainClaim{App: "app-a", Domains: []string{"cand.example.com"}, PID: deadPID}
		if err := store.saveAllocStateLocked(st); err != nil {
			t.Fatal(err)
		}

		if _, err := store.ClaimDomains("app-b", []string{"cand.example.com"}); err != nil {
			t.Fatalf("expected candidate-only domain to be reclaimed when route does not use it, got: %v", err)
		}
	})

	t.Run("crash_after_publishRoute_before_SaveMeta_fails_closed", func(t *testing.T) {
		store, err := openTestStore(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = store.Close() })
		store.PortAvailable = func(int) bool { return true }
		store.PIDAlive = func(pid int) bool { return pid != deadPID }
		routes := map[string][]string{"app-a": {"old.example.com"}}
		store.RouteDomains = func(app string) ([]string, bool, error) {
			d, ok := routes[app]
			return d, ok, nil
		}

		_ = commitSyntheticRelease(t, store, "app-a", []string{"old.example.com"})
		c1, err := store.ClaimDomains("app-a", []string{"old.example.com"})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := store.SyncAppDomains("app-a", c1); err != nil {
			t.Fatal(err)
		}
		// Route already switched to live-cand.example.com, while committed release still has old.example.com.
		routes["app-a"] = []string{"live-cand.example.com"}

		st, err := store.loadAllocStateLocked()
		if err != nil {
			t.Fatal(err)
		}
		st.PendingClaims["dead-post-route"] = DomainClaim{App: "app-a", Domains: []string{"live-cand.example.com"}, PID: deadPID}
		if err := store.saveAllocStateLocked(st); err != nil {
			t.Fatal(err)
		}

		if _, err := store.ClaimDomains("app-b", []string{"live-cand.example.com"}); err == nil {
			t.Fatal("expected ClaimDomains to fail closed while live Traefik route serves live-cand.example.com")
		}
	})

	t.Run("crash_after_SaveMeta_before_CommitDomains_repairs_and_rejects", func(t *testing.T) {
		store, err := openTestStore(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = store.Close() })
		store.PortAvailable = func(int) bool { return true }
		store.PIDAlive = func(pid int) bool { return pid != deadPID }
		routes := map[string][]string{"app-a": {"new.example.com"}}
		store.RouteDomains = func(app string) ([]string, bool, error) {
			d, ok := routes[app]
			return d, ok, nil
		}

		// app-a committed new.example.com in meta.toml, but died before CommitDomains.
		_ = commitSyntheticRelease(t, store, "app-a", []string{"new.example.com"})
		st, err := store.loadAllocStateLocked()
		if err != nil {
			t.Fatal(err)
		}
		st.PendingClaims["dead-post-save"] = DomainClaim{App: "app-a", Domains: []string{"new.example.com"}, PID: deadPID}
		if err := store.saveAllocStateLocked(st); err != nil {
			t.Fatal(err)
		}

		if _, err := store.ClaimDomains("app-b", []string{"new.example.com"}); err == nil || !strings.Contains(err.Error(), "already claimed") {
			t.Fatalf("expected committed collision after repairing app-a, got: %v", err)
		}
		committed, err := store.CommittedDomains()
		if err != nil {
			t.Fatal(err)
		}
		if committed["new.example.com"] != "app-a" {
			t.Fatalf("expected repaired committed domain for app-a, got %v", committed)
		}
	})

	t.Run("dropped_domain_repaired_when_caller_requests_only_old_name", func(t *testing.T) {
		store, err := openTestStore(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = store.Close() })
		store.PortAvailable = func(int) bool { return true }
		store.PIDAlive = func(pid int) bool { return pid != deadPID }
		routes := map[string][]string{"app-a": {"old.example.com"}}
		store.RouteDomains = func(app string) ([]string, bool, error) {
			d, ok := routes[app]
			return d, ok, nil
		}

		_ = commitSyntheticRelease(t, store, "app-a", []string{"old.example.com"})
		c1, err := store.ClaimDomains("app-a", []string{"old.example.com"})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := store.SyncAppDomains("app-a", c1); err != nil {
			t.Fatal(err)
		}

		// app-a moves from old.example.com -> new.example.com, commits SaveMeta + route,
		// and dies before CommitDomains (so st.Domains still lists old.example.com and
		// st.PendingClaims only lists new.example.com).
		_ = commitSyntheticRelease(t, store, "app-a", []string{"new.example.com"})
		routes["app-a"] = []string{"new.example.com"}
		st, err := store.loadAllocStateLocked()
		if err != nil {
			t.Fatal(err)
		}
		st.PendingClaims["dead-move"] = DomainClaim{App: "app-a", Domains: []string{"new.example.com"}, PID: deadPID}
		if err := store.saveAllocStateLocked(st); err != nil {
			t.Fatal(err)
		}

		// app-b requests ONLY old.example.com without anyone first requesting new.example.com.
		claimB, err := store.ClaimDomains("app-b", []string{"old.example.com"})
		if err != nil {
			t.Fatalf("expected old.example.com to become available after repairing app-a, got: %v", err)
		}
		if err := store.ReleaseDomainClaim(claimB); err != nil {
			t.Fatal(err)
		}
		committed, err := store.CommittedDomains()
		if err != nil {
			t.Fatal(err)
		}
		if committed["new.example.com"] != "app-a" || committed["old.example.com"] != "" {
			t.Fatalf("expected app-a repaired to new.example.com only, got %v", committed)
		}
	})

	t.Run("status_purging_fails_closed_until_route_removed", func(t *testing.T) {
		store, err := openTestStore(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = store.Close() })
		store.PortAvailable = func(int) bool { return true }
		store.PIDAlive = func(pid int) bool { return pid != deadPID }
		routes := map[string][]string{"app-a": {"purge.example.com"}}
		store.RouteDomains = func(app string) ([]string, bool, error) {
			d, ok := routes[app]
			return d, ok, nil
		}

		_ = commitSyntheticRelease(t, store, "app-a", []string{"purge.example.com"})
		c1, err := store.ClaimDomains("app-a", []string{"purge.example.com"})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := store.SyncAppDomains("app-a", c1); err != nil {
			t.Fatal(err)
		}

		// Transition app-a to StatusPurging while route file is still on disk.
		if err := store.WithAppForPurge("app-a", func(tx *AppTx) error {
			if err := tx.Meta().Apply(EventPurgeBegin); err != nil {
				return err
			}
			return tx.SaveMeta(tx.Meta())
		}); err != nil {
			t.Fatal(err)
		}
		st, err := store.loadAllocStateLocked()
		if err != nil {
			t.Fatal(err)
		}
		st.PendingClaims["dead-purge"] = DomainClaim{App: "app-a", Domains: []string{"purge.example.com"}, PID: deadPID}
		if err := store.saveAllocStateLocked(st); err != nil {
			t.Fatal(err)
		}

		if _, err := store.ClaimDomains("app-b", []string{"purge.example.com"}); err == nil {
			t.Fatal("expected ClaimDomains to fail closed for StatusPurging while route is still present")
		}

		// Once teardown removes the route file, the domain becomes reclaimable.
		delete(routes, "app-a")
		if _, err := store.ClaimDomains("app-b", []string{"purge.example.com"}); err != nil {
			t.Fatalf("expected ClaimDomains to succeed once route is removed, got: %v", err)
		}
	})

	t.Run("same_app_AB_commit_ordering_and_busy_lock_retains_claim", func(t *testing.T) {
		store, err := openTestStore(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = store.Close() })
		store.PortAvailable = func(int) bool { return true }
		routes := map[string][]string{}
		store.RouteDomains = func(app string) ([]string, bool, error) {
			d, ok := routes[app]
			return d, ok, nil
		}

		// Deploy A claims a.example.com, commits release 1, and pauses before SyncAppDomains.
		claimA, err := store.ClaimDomains("app-a", []string{"a.example.com"})
		if err != nil {
			t.Fatal(err)
		}
		_ = commitSyntheticRelease(t, store, "app-a", []string{"a.example.com"})
		routes["app-a"] = []string{"a.example.com"}

		// While app.lock is held by another operation, SyncAppDomains must fail and RETAIN claimA.
		appLock, err := store.acquireLock(appLockRelPath("app-a"))
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := store.SyncAppDomains("app-a", claimA); err == nil {
			_ = appLock.unlock()
			t.Fatal("expected SyncAppDomains to fail while app.lock is busy")
		}
		st, err := store.loadAllocStateLocked()
		if err != nil {
			_ = appLock.unlock()
			t.Fatal(err)
		}
		if _, retained := st.PendingClaims[claimA]; !retained {
			_ = appLock.unlock()
			t.Fatal("expected claimA to be retained when app.lock was busy")
		}
		if err := appLock.unlock(); err != nil {
			t.Fatal(err)
		}

		// Deploy B claims b.example.com, commits release 2, and finalizes SyncAppDomains.
		claimB, err := store.ClaimDomains("app-a", []string{"b.example.com"})
		if err != nil {
			t.Fatal(err)
		}
		_ = commitSyntheticRelease(t, store, "app-a", []string{"b.example.com"})
		routes["app-a"] = []string{"b.example.com"}
		if _, _, err := store.SyncAppDomains("app-a", claimB); err != nil {
			t.Fatalf("deploy B SyncAppDomains: %v", err)
		}

		// Now deploy A's delayed SyncAppDomains runs: must NOT overwrite b.example.com with a.example.com.
		authDoms, changed, err := store.SyncAppDomains("app-a", claimA)
		if err != nil {
			t.Fatalf("delayed deploy A SyncAppDomains: %v", err)
		}
		if changed || !slices.Equal(authDoms, []string{"b.example.com"}) {
			t.Fatalf("delayed deploy A SyncAppDomains = (%v, %v), want ([b.example.com], false)", authDoms, changed)
		}
		committed, err := store.CommittedDomains()
		if err != nil {
			t.Fatal(err)
		}
		if committed["b.example.com"] != "app-a" || committed["a.example.com"] != "" {
			t.Fatalf("delayed deploy A clobbered deploy B domains: got %v", committed)
		}
	})

	t.Run("delayed_ClearAppDomains_after_redeploy_preserves_new_domains", func(t *testing.T) {
		store, err := openTestStore(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = store.Close() })
		store.PortAvailable = func(int) bool { return true }
		routes := map[string][]string{"app-a": {"redeployed.example.com"}}
		store.RouteDomains = func(app string) ([]string, bool, error) {
			d, ok := routes[app]
			return d, ok, nil
		}

		// Simulate: rm released app.lock, then a redeploy completed and committed redeployed.example.com.
		_ = commitSyntheticRelease(t, store, "app-a", []string{"redeployed.example.com"})
		claim, err := store.ClaimDomains("app-a", []string{"redeployed.example.com"})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := store.SyncAppDomains("app-a", claim); err != nil {
			t.Fatal(err)
		}

		// Delayed ClearAppDomains from the earlier rm must preserve redeployed domains.
		if err := store.ClearAppDomains("app-a"); err != nil {
			t.Fatalf("ClearAppDomains on StatusRunning with matching route: %v", err)
		}
		delete(routes, "app-a")
		if err := store.ClearAppDomains("app-a"); err != nil {
			t.Fatalf("ClearAppDomains on StatusRunning without route should no-op cleanly, got: %v", err)
		}
		committed, err := store.CommittedDomains()
		if err != nil {
			t.Fatal(err)
		}
		if committed["redeployed.example.com"] != "app-a" {
			t.Fatalf("delayed ClearAppDomains erased redeployed app domains: %v", committed)
		}
	})

	t.Run("delayed_CommitDomains_after_plain_rm_does_not_resurrect_domains", func(t *testing.T) {
		store, err := openTestStore(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = store.Close() })
		store.PortAvailable = func(int) bool { return true }
		routes := map[string][]string{"app-a": {"gone.example.com"}}
		store.RouteDomains = func(app string) ([]string, bool, error) {
			d, ok := routes[app]
			return d, ok, nil
		}

		// Deploy A claims gone.example.com, commits release 1, and pauses before SyncAppDomains.
		claimA, err := store.ClaimDomains("app-a", []string{"gone.example.com"})
		if err != nil {
			t.Fatal(err)
		}
		_ = commitSyntheticRelease(t, store, "app-a", []string{"gone.example.com"})

		// Plain rm completes: clears ActiveImage, sets StatusUndeployed (while preserving ActiveReleaseID!),
		// removes route, and runs ClearAppDomains.
		if err := store.WithEnsuredApp("app-a", uidFn, func(tx *AppTx) error {
			meta := tx.Meta()
			meta.ActiveImage = ""
			if err := meta.Apply(EventRemove); err != nil {
				return err
			}
			return tx.SaveMeta(meta)
		}); err != nil {
			t.Fatal(err)
		}
		delete(routes, "app-a")
		if err := store.ClearAppDomains("app-a"); err != nil {
			t.Fatalf("ClearAppDomains: %v", err)
		}

		// Deploy A resumes and calls SyncAppDomains: must NOT resurrect removed domains.
		authDoms, _, err := store.SyncAppDomains("app-a", claimA)
		if err != nil {
			t.Fatalf("delayed SyncAppDomains after rm: %v", err)
		}
		if len(authDoms) != 0 {
			t.Fatalf("expected empty authoritative domains after rm, got %v", authDoms)
		}
		committed, err := store.CommittedDomains()
		if err != nil {
			t.Fatal(err)
		}
		if _, resurrected := committed["gone.example.com"]; resurrected {
			t.Fatalf("delayed SyncAppDomains resurrected removed app domain: %v", committed)
		}
		// Another app must be able to claim app-a's old hostname immediately.
		if _, err := store.ClaimDomains("app-b", []string{"gone.example.com"}); err != nil {
			t.Fatalf("expected app-b to claim gone.example.com after rm + delayed commit, got: %v", err)
		}
	})

	t.Run("deploy_purge_redeploy_incarnation_reset_preserves_new_domains", func(t *testing.T) {
		store, err := openTestStore(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = store.Close() })
		store.PortAvailable = func(int) bool { return true }
		routes := map[string][]string{}
		store.RouteDomains = func(app string) ([]string, bool, error) {
			d, ok := routes[app]
			return d, ok, nil
		}

		// Incarnation 1: Deploy A commits release "000001" for d1.example.com, pauses before SyncAppDomains.
		claimA, err := store.ClaimDomains("app-a", []string{"d1.example.com"})
		if err != nil {
			t.Fatal(err)
		}
		relA := commitSyntheticRelease(t, store, "app-a", []string{"d1.example.com"})
		routes["app-a"] = []string{"d1.example.com"}

		// rm --purge-data deletes apps/app-a (including releases/), resetting release numbering.
		if err := store.WithAppForPurge("app-a", func(tx *AppTx) error {
			if err := tx.Meta().Apply(EventPurgeBegin); err != nil {
				return err
			}
			return tx.SaveMeta(tx.Meta())
		}); err != nil {
			t.Fatal(err)
		}
		delete(routes, "app-a")
		if err := store.FinalizePurge("app-a"); err != nil {
			t.Fatal(err)
		}

		// Incarnation 2: Deploy B re-creates app-a with release "000001" again, for d2.example.com.
		claimB, err := store.ClaimDomains("app-a", []string{"d2.example.com"})
		if err != nil {
			t.Fatal(err)
		}
		relB := commitSyntheticRelease(t, store, "app-a", []string{"d2.example.com"})
		if relA != relB {
			t.Fatalf("expected release IDs to collide across purge/recreate (%q vs %q)", relA, relB)
		}
		routes["app-a"] = []string{"d2.example.com"}
		if _, _, err := store.SyncAppDomains("app-a", claimB); err != nil {
			t.Fatalf("deploy B SyncAppDomains: %v", err)
		}

		// Delayed Deploy A calls SyncAppDomains: must preserve d2.example.com and NOT overwrite with d1.
		authDoms, changed, err := store.SyncAppDomains("app-a", claimA)
		if err != nil {
			t.Fatalf("delayed deploy A SyncAppDomains: %v", err)
		}
		if changed || !slices.Equal(authDoms, []string{"d2.example.com"}) {
			t.Fatalf("delayed deploy A = (%v, %v), want ([d2.example.com], false)", authDoms, changed)
		}
		committed, err := store.CommittedDomains()
		if err != nil {
			t.Fatal(err)
		}
		if committed["d2.example.com"] != "app-a" || committed["d1.example.com"] != "" {
			t.Fatalf("incarnation 1 clobbered incarnation 2 domains: got %v", committed)
		}
		if _, err := store.ClaimDomains("app-b", []string{"d1.example.com"}); err != nil {
			t.Fatalf("expected d1.example.com to be claimable by app-b, got: %v", err)
		}
	})

	t.Run("orphaned_undeployed_owner_without_pending_claims_reclaimed_on_conflict", func(t *testing.T) {
		store, err := openTestStore(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = store.Close() })
		store.PortAvailable = func(int) bool { return true }
		routes := map[string][]string{"app-a": {"orphan.example.com"}}
		store.RouteDomains = func(app string) ([]string, bool, error) {
			d, ok := routes[app]
			return d, ok, nil
		}

		_ = commitSyntheticRelease(t, store, "app-a", []string{"orphan.example.com"})
		c1, err := store.ClaimDomains("app-a", []string{"orphan.example.com"})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := store.SyncAppDomains("app-a", c1); err != nil {
			t.Fatal(err)
		}

		// Simulate plain rm marking StatusUndeployed + removing route, then failing before SyncAppDomains,
		// leaving zero PendingClaims and a stale st.Domains entry.
		if err := store.WithExistingApp("app-a", func(tx *AppTx) error {
			meta := tx.Meta()
			meta.ActiveImage = ""
			if err := meta.Apply(EventRemove); err != nil {
				return err
			}
			return tx.SaveMeta(meta)
		}); err != nil {
			t.Fatal(err)
		}
		delete(routes, "app-a")

		if _, err := store.ClaimDomains("app-b", []string{"orphan.example.com"}); err != nil {
			t.Fatalf("expected app-b to reclaim orphaned StatusUndeployed domain, got: %v", err)
		}
	})

	t.Run("orphaned_missing_meta_owner_without_pending_claims_reclaimed_on_conflict", func(t *testing.T) {
		store, err := openTestStore(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = store.Close() })
		store.PortAvailable = func(int) bool { return true }
		routes := map[string][]string{"app-a": {"gone-dir.example.com"}}
		store.RouteDomains = func(app string) ([]string, bool, error) {
			d, ok := routes[app]
			return d, ok, nil
		}

		_ = commitSyntheticRelease(t, store, "app-a", []string{"gone-dir.example.com"})
		c1, err := store.ClaimDomains("app-a", []string{"gone-dir.example.com"})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := store.SyncAppDomains("app-a", c1); err != nil {
			t.Fatal(err)
		}

		// Simulate crashed purge where apps/app-a and route are gone, zero PendingClaims remain,
		// and .alloc.state still holds gone-dir.example.com -> app-a.
		if err := store.root.RemoveAll("apps/app-a"); err != nil {
			t.Fatal(err)
		}
		delete(routes, "app-a")

		if _, err := store.ClaimDomains("app-b", []string{"gone-dir.example.com"}); err != nil {
			t.Fatalf("expected app-b to reclaim domain of deleted app-a, got: %v", err)
		}
	})
}

func TestDomainClaimReclaimAcrossRebootAndPIDReuse(t *testing.T) {
	t.Run("reclaims_stale_claim_from_previous_boot_even_if_pid_is_alive", func(t *testing.T) {
		store, err := openTestStore(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = store.Close() })
		store.PortAvailable = func(int) bool { return true }
		store.RouteDomains = func(string) ([]string, bool, error) { return nil, false, nil }
		store.PIDAlive = func(int) bool { return true }
		store.BootID = func() (string, error) { return "boot-2", nil }

		st, err := store.loadAllocStateLocked()
		if err != nil {
			t.Fatal(err)
		}
		st.PendingClaims["old-boot"] = DomainClaim{
			App:       "app-a",
			Domains:   []string{"reboot.example.com"},
			PID:       4242,
			BootID:    "boot-1",
			StartTime: 100,
		}
		if err := store.saveAllocStateLocked(st); err != nil {
			t.Fatal(err)
		}

		if _, err := store.ClaimDomains("app-b", []string{"reboot.example.com"}); err != nil {
			t.Fatalf("expected app-b to reclaim domain from previous boot, got: %v", err)
		}
	})

	t.Run("reclaims_stale_claim_on_pid_reuse_same_boot", func(t *testing.T) {
		store, err := openTestStore(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = store.Close() })
		store.PortAvailable = func(int) bool { return true }
		store.RouteDomains = func(string) ([]string, bool, error) { return nil, false, nil }
		store.PIDAlive = func(int) bool { return true }
		store.BootID = func() (string, error) { return "boot-1", nil }
		store.PIDStartTime = func(pid int) (uint64, error) {
			if pid == 4242 {
				return 999, nil // recycled PID with newer start time
			}
			return 500, nil
		}

		st, err := store.loadAllocStateLocked()
		if err != nil {
			t.Fatal(err)
		}
		st.PendingClaims["reused-pid"] = DomainClaim{
			App:       "app-a",
			Domains:   []string{"reused.example.com"},
			PID:       4242,
			BootID:    "boot-1",
			StartTime: 100,
		}
		if err := store.saveAllocStateLocked(st); err != nil {
			t.Fatal(err)
		}

		if _, err := store.ClaimDomains("app-b", []string{"reused.example.com"}); err != nil {
			t.Fatalf("expected app-b to reclaim domain after PID reuse, got: %v", err)
		}
	})

	t.Run("parseProcStatStartTime_handles_spaces_and_parens_in_comm", func(t *testing.T) {
		// Field 1: pid, Field 2: (comm with ) parens), Field 3..21: 19 placeholders, Field 22: 123456789
		line := []byte("4242 (sublet (v2) worker) S 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18 123456789 999 888\n")
		got, ok := parseProcStatStartTime(line)
		if !ok || got != 123456789 {
			t.Fatalf("parseProcStatStartTime = (%d, %v), want (123456789, true)", got, ok)
		}
	})

	t.Run("claim_fails_closed_when_identity_unreadable", func(t *testing.T) {
		store, err := openTestStore(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = store.Close() })
		store.BootID = func() (string, error) { return "", errors.New("proc unavailable") }
		if _, err := store.ClaimDomains("app-a", []string{"idfail.example.com"}); err == nil {
			t.Fatal("expected ClaimDomains to fail when boot_id is unreadable")
		}

		store.BootID = func() (string, error) { return "boot-1", nil }
		store.PIDStartTime = func(int) (uint64, error) { return 0, os.ErrPermission }
		if _, err := store.ClaimDomains("app-a", []string{"idfail.example.com"}); err == nil {
			t.Fatal("expected ClaimDomains to fail when start_time is unreadable")
		}
	})

	t.Run("unreadable_claimant_identity_stays_fenced_fail_closed", func(t *testing.T) {
		store, err := openTestStore(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = store.Close() })
		store.PortAvailable = func(int) bool { return true }
		store.RouteDomains = func(string) ([]string, bool, error) { return nil, false, nil }
		store.PIDAlive = func(int) bool { return true }
		store.BootID = func() (string, error) { return "boot-1", nil }

		st, err := store.loadAllocStateLocked()
		if err != nil {
			t.Fatal(err)
		}
		st.PendingClaims["live-claim"] = DomainClaim{
			App:       "app-a",
			Domains:   []string{"fenced.example.com"},
			PID:       4242,
			BootID:    "boot-1",
			StartTime: 100,
		}
		if err := store.saveAllocStateLocked(st); err != nil {
			t.Fatal(err)
		}

		// Transient EACCES / I/O error reading claimant /proc/<pid>/stat: unknown is not absent -> stays fenced.
		store.PIDStartTime = func(pid int) (uint64, error) {
			if pid == 4242 {
				return 0, os.ErrPermission
			}
			return 500, nil
		}
		if _, err := store.ClaimDomains("app-b", []string{"fenced.example.com"}); err == nil {
			t.Fatal("expected ClaimDomains to fail closed on transient EACCES reading claimant start_time")
		}

		// Confirmed gone (os.ErrNotExist) allows reclaiming the stale claim.
		store.PIDStartTime = func(pid int) (uint64, error) {
			if pid == 4242 {
				return 0, os.ErrNotExist
			}
			return 500, nil
		}
		if _, err := store.ClaimDomains("app-b", []string{"fenced.example.com"}); err != nil {
			t.Fatalf("expected ClaimDomains to reclaim confirmed-gone claimant, got: %v", err)
		}
	})
}
