package state_test

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/benalbrecht/sublet/internal/lincheck"
	"github.com/benalbrecht/sublet/internal/state"
)

func openLincheckStore(t *testing.T) *state.Store {
	t.Helper()
	store, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}
	store.SubIDProvider = func() (int, int, bool) { return 1000000, 1000000, true }
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func commitBackedRelease(t *testing.T, store *state.Store, app string, domains []string) {
	t.Helper()
	uidFn := func(id int) int { return (id-1)*65536 + 1 }
	quoted := make([]string, len(domains))
	for i, d := range domains {
		quoted[i] = fmt.Sprintf("%q", d)
	}
	manifestRaw := []byte(fmt.Sprintf("app = %q\n[[routes]]\nport = 3000\ndomains = [%s]\n", app, strings.Join(quoted, ", ")))
	if err := store.WithEnsuredApp(app, uidFn, func(tx *state.AppTx) error {
		snap, err := tx.StageRelease(state.ReleaseSnapshot{Image: "localhost/sublet-" + app + ":v1"}, manifestRaw)
		if err != nil {
			return err
		}
		meta := tx.Meta()
		meta.ActiveImage = snap.Image
		meta.RecordRelease(snap.ID, state.DefaultReleaseRetention)
		if err := meta.Apply(state.EventDeployOK); err != nil {
			return err
		}
		return tx.SaveMeta(meta)
	}); err != nil {
		t.Fatalf("commitBackedRelease(%s): %v", app, err)
	}
}

func snapshotFromStore(t *testing.T, store *state.Store) lincheck.DomainSnapshot {
	t.Helper()
	committed, pending, err := store.DomainSnapshot()
	if err != nil {
		t.Fatalf("DomainSnapshot: %v", err)
	}
	pSnap := make(map[string]lincheck.PendingClaimSnapshot, len(pending))
	for id, c := range pending {
		pSnap[id] = lincheck.PendingClaimSnapshot{
			App:     c.App,
			Domains: c.Domains,
		}
	}
	return lincheck.DomainSnapshot{
		Committed: committed,
		Pending:   pSnap,
	}
}

func TestStoreDomainSnapshot_SingleReadIsolation(t *testing.T) {
	t.Parallel()
	store := openLincheckStore(t)
	commitBackedRelease(t, store, "app-a", []string{"a.example.com"})

	claimID, err := store.ClaimDomains("app-a", []string{"a.example.com"})
	if err != nil {
		t.Fatalf("ClaimDomains: %v", err)
	}
	if err := store.CommitDomains("app-a", claimID, []string{"a.example.com"}); err != nil {
		t.Fatalf("CommitDomains: %v", err)
	}
	pendingID, err := store.ClaimDomains("app-b", []string{"b.example.com"})
	if err != nil {
		t.Fatalf("ClaimDomains(app-b): %v", err)
	}

	committed, pending, err := store.DomainSnapshot()
	if err != nil {
		t.Fatalf("DomainSnapshot: %v", err)
	}
	if committed["a.example.com"] != "app-a" {
		t.Fatalf("committed[a.example.com] = %q, want app-a", committed["a.example.com"])
	}
	if got := pending[pendingID]; got.App != "app-b" || len(got.Domains) != 1 || got.Domains[0] != "b.example.com" {
		t.Fatalf("pending[%s] = %+v, want app-b/[b.example.com]", pendingID, got)
	}

	// Mutating returned maps/slices must not affect subsequent snapshots.
	committed["a.example.com"] = "mutated"
	pending[pendingID].Domains[0] = "mutated.example.com"
	committed2, pending2, err := store.DomainSnapshot()
	if err != nil {
		t.Fatalf("second DomainSnapshot: %v", err)
	}
	if committed2["a.example.com"] != "app-a" || pending2[pendingID].Domains[0] != "b.example.com" {
		t.Fatalf("snapshot mutation leaked: committed=%v pending=%+v", committed2, pending2)
	}
}

func TestStoreDomains_LinearizableConcurrentRace(t *testing.T) {
	t.Parallel()

	for trial := range 5 {
		t.Run(fmt.Sprintf("trial_%d", trial), func(t *testing.T) {
			t.Parallel()
			store := openLincheckStore(t)

			// Back each app's candidate domains on disk so reconcileCommittedOwnersLocked
			// never discards committed rows as unbacked.
			appDomains := map[string][]string{
				"app-a": {"race.example.com", "a.example.com"},
				"app-b": {"race.example.com", "b.example.com"},
				"app-c": {"race.example.com", "c.example.com"},
			}
			for app, doms := range appDomains {
				commitBackedRelease(t, store, app, doms)
			}

			var seq lincheck.Sequencer
			var mu sync.Mutex
			var ops []lincheck.DomainOp
			var nextOpID int64

			record := func(op lincheck.DomainOp) {
				mu.Lock()
				nextOpID++
				op.OpID = nextOpID
				ops = append(ops, op)
				mu.Unlock()
			}

			initial := snapshotFromStore(t, store)

			var wg sync.WaitGroup
			apps := []string{"app-a", "app-b", "app-c"}
			for idx, app := range apps {
				clientID := idx
				doms := appDomains[app]
				wg.Go(func() {
					call := seq.Next()
					claimID, err := store.ClaimDomains(app, doms)
					ret := seq.Next()
					if err != nil {
						if !errors.Is(err, state.ErrDomainConflict) {
							t.Errorf("ClaimDomains(%s) unexpected non-conflict error: %v", app, err)
							return
						}
						record(lincheck.DomainOp{
							ClientID:    clientID,
							App:         app,
							Op:          lincheck.OpDomainClaim,
							Call:        call,
							Return:      ret,
							ExitCode:    1,
							Disposition: lincheck.DomainConflict,
							Domains:     doms,
						})
						return
					}
					record(lincheck.DomainOp{
						ClientID:    clientID,
						App:         app,
						Op:          lincheck.OpDomainClaim,
						Call:        call,
						Return:      ret,
						Disposition: lincheck.DomainSynced,
						ClaimID:     claimID,
						Domains:     doms,
					})

					// Alternate between committing and releasing across trials to exercise both paths.
					if (trial+clientID)%2 == 0 {
						cCall := seq.Next()
						cErr := store.CommitDomains(app, claimID, doms)
						cRet := seq.Next()
						if cErr != nil {
							if !errors.Is(cErr, state.ErrDomainConflict) {
								t.Errorf("CommitDomains(%s) unexpected non-conflict error: %v", app, cErr)
								return
							}
							record(lincheck.DomainOp{
								ClientID:    clientID,
								App:         app,
								Op:          lincheck.OpDomainCommit,
								Call:        cCall,
								Return:      cRet,
								ExitCode:    1,
								Disposition: lincheck.DomainConflict,
								ClaimID:     claimID,
								Domains:     doms,
							})
							return
						}
						record(lincheck.DomainOp{
							ClientID:    clientID,
							App:         app,
							Op:          lincheck.OpDomainCommit,
							Call:        cCall,
							Return:      cRet,
							Disposition: lincheck.DomainSynced,
							ClaimID:     claimID,
							Domains:     doms,
						})
					} else {
						rCall := seq.Next()
						rErr := store.ReleaseDomainClaim(claimID)
						rRet := seq.Next()
						if rErr != nil {
							t.Errorf("ReleaseDomainClaim(%s): %v", claimID, rErr)
							return
						}
						record(lincheck.DomainOp{
							ClientID:    clientID,
							App:         app,
							Op:          lincheck.OpDomainRelease,
							Call:        rCall,
							Return:      rRet,
							Disposition: lincheck.DomainReleased,
							ClaimID:     claimID,
						})
					}
				})
			}

			// Concurrent atomic snapshot observer racing with Claim/Commit/Release.
			wg.Go(func() {
				for range 3 {
					oCall := seq.Next()
					snap := snapshotFromStore(t, store)
					oRet := seq.Next()
					record(lincheck.DomainOp{
						ClientID: 99,
						Op:       lincheck.OpDomainObserve,
						Call:     oCall,
						Return:   oRet,
						Observed: &snap,
					})
				}
			})

			wg.Wait()

			finalSnap := snapshotFromStore(t, store)
			h := lincheck.DomainHistory{
				SchemaVersion:    lincheck.SchemaVersion,
				Model:            lincheck.ModelDomainClaim,
				Eligibility:      lincheck.EligibilityEligible,
				InitialState:     initial,
				Operations:       ops,
				FinalObservation: &finalSnap,
			}
			verdict, err := lincheck.CheckDomainHistory(&h, lincheck.DefaultTimeout)
			if err != nil {
				t.Fatalf("CheckDomainHistory error: %v", err)
			}
			if verdict != lincheck.VerdictLinearizable {
				raw, _ := lincheck.MarshalDomainHistory(h)
				t.Fatalf("trial %d: verdict = %q, want %q\nhistory: %s", trial, verdict, lincheck.VerdictLinearizable, string(raw))
			}
		})
	}
}
