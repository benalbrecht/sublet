package state

import (
	"maps"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func TestDomainClaimsConcurrentNonBlockingAndStaleGC(t *testing.T) {
	store, err := Open(t.TempDir())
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

	// Commit winner's domain; loser must still be rejected.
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
	store, err := Open(t.TempDir())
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
