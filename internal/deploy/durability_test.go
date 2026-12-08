package deploy

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/benalbrecht/sublet/internal/atomicfile"
	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/quadlet"
	"github.com/benalbrecht/sublet/internal/state"
)

func TestStageReleaseParentDirSyncFailureLeavesPreviousAuthoritative(t *testing.T) {
	cr := newCrashMatrixRunner()
	eng, _, _ := newTestEngine(t, cr.base, func(*http.Request) (*http.Response, error) {
		return httpResp(http.StatusOK), nil
	})
	eng.Runner = cr
	b := backend.NewRootless(backend.RootlessConfig{RuntimeUID: 1001, HomeDir: t.TempDir(), Runner: cr})
	cr.base.ensureInner().BindSystemd(b.Systemd())
	eng.Backend = b

	mV1 := []byte("app = \"reldur\"\n[[routes]]\nport = 8080\ndomains = [\"v1.example.com\"]\n[web]\nhealthcheck = \"/health\"\n")
	res1, err := eng.Deploy(t.Context(), Request{ManifestRaw: mV1, Image: "localhost/sublet-reldur:v1", LocalImage: true})
	if err != nil {
		t.Fatalf("deploy v1: %v", err)
	}

	atomicfile.SetDirSyncHookForTesting(t, func(dir string) error {
		if filepath.ToSlash(dir) == "apps/reldur/releases" {
			return errors.New("injected parent releases/ fsync failure")
		}
		return nil
	})

	mV2 := []byte("app = \"reldur\"\n[[routes]]\nport = 8080\ndomains = [\"v2.example.com\"]\n[web]\nhealthcheck = \"/health\"\n")
	if _, err := eng.Deploy(t.Context(), Request{ManifestRaw: mV2, Image: "localhost/sublet-reldur:v2", LocalImage: true}); err == nil {
		t.Fatal("expected deploy v2 to fail when syncing apps/reldur/releases fails")
	}

	meta, err := eng.Store.LoadMeta("reldur")
	if err != nil {
		t.Fatalf("LoadMeta: %v", err)
	}
	if meta.ActiveReleaseID != res1.ReleaseID {
		t.Fatalf("ActiveReleaseID = %q, want previous release %q", meta.ActiveReleaseID, res1.ReleaseID)
	}
	if meta.ActiveImage != "localhost/sublet-reldur:v1" {
		t.Fatalf("ActiveImage = %q, want v1", meta.ActiveImage)
	}
	rawRoute, err := eng.Traefik.ReadRaw("reldur")
	if err != nil || !strings.Contains(string(rawRoute), "v1.example.com") {
		t.Fatalf("expected v1 route preserved, got err=%v raw=%q", err, string(rawRoute))
	}
}

func TestUncertainCommitHostnameFencingThroughDeployAndRollback(t *testing.T) {
	markAllClaimsDead := func(t *testing.T, baseDir string, deadPID int) {
		t.Helper()
		allocPath := filepath.Join(baseDir, "apps", ".alloc.state")
		raw, err := os.ReadFile(allocPath)
		if err != nil {
			t.Fatal(err)
		}
		replaced := strings.ReplaceAll(string(raw), "pid = "+strconv.Itoa(os.Getpid()), "pid = "+strconv.Itoa(deadPID))
		if err := os.WriteFile(allocPath, []byte(replaced), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("deploy_uncertain_commit_fences_both_hostnames_and_both_reboot_branches", func(t *testing.T) {
		for _, rebootSurvivesB := range []bool{false, true} {
			name := "reboot_reverts_to_A"
			if rebootSurvivesB {
				name = "durability_establishes_B"
			}
			t.Run(name, func(t *testing.T) {
				cr := newCrashMatrixRunner()
				eng, _, _ := newTestEngine(t, cr.base, func(*http.Request) (*http.Response, error) {
					return httpResp(http.StatusOK), nil
				})
				eng.Runner = cr
				b := backend.NewRootless(backend.RootlessConfig{RuntimeUID: 1001, HomeDir: t.TempDir(), Runner: cr})
				cr.base.ensureInner().BindSystemd(b.Systemd())
				eng.Backend = b

				const deadPID = 99999999
				eng.Store.PIDAlive = func(pid int) bool { return pid != deadPID }
				eng.Store.BootID = func() (string, error) { return "boot-1", nil }
				eng.Store.PIDStartTime = func(pid int) (uint64, error) {
					if pid == deadPID {
						return 0, os.ErrNotExist
					}
					return 500, nil
				}

				mA := []byte("app = \"unc\"\n[[routes]]\nport = 8080\ndomains = [\"old.example.com\"]\n[web]\nhealthcheck = \"/health\"\n")
				resA, err := eng.Deploy(t.Context(), Request{ManifestRaw: mA, Image: "localhost/sublet-unc:v1", LocalImage: true})
				if err != nil {
					t.Fatalf("deploy A: %v", err)
				}
				metaPath := filepath.Join(eng.Store.BaseDir(), "apps", "unc", "meta.toml")
				metaABytes, err := os.ReadFile(metaPath)
				if err != nil {
					t.Fatal(err)
				}

				// Inject dir-sync failure on apps/unc during Deploy B (old.example.com -> new.example.com).
				var failSync atomic.Bool
				failSync.Store(true)
				atomicfile.SetDirSyncHookForTesting(t, func(dir string) error {
					if failSync.Load() && filepath.ToSlash(dir) == "apps/unc" {
						return errors.New("injected app dir fsync failure")
					}
					return nil
				})

				mB := []byte("app = \"unc\"\n[[routes]]\nport = 8080\ndomains = [\"new.example.com\"]\n[web]\nhealthcheck = \"/health\"\n")
				_, depErr := eng.Deploy(t.Context(), Request{ManifestRaw: mB, Image: "localhost/sublet-unc:v2", LocalImage: true})
				if !errors.Is(depErr, atomicfile.ErrDirSync) {
					t.Fatalf("expected atomicfile.ErrDirSync, got %v", depErr)
				}

				// Both A and B releases must still be retained on disk, and old slot must not be drained.
				rels, err := eng.Store.ListReleases("unc")
				if err != nil || len(rels) < 2 {
					t.Fatalf("expected both A and B releases retained, got rels=%d err=%v", len(rels), err)
				}
				if st := cr.base.ensureInner().UnitState(quadlet.WebServiceName("unc", state.SlotBlue)); st.Active != "active" {
					t.Fatalf("expected old blue slot untouched after uncertain commit, got %+v", st)
				}

				// Simulate deploying process having exited (dead PID on pending claim) so sibling
				// claim attempts exercise dead-claim reconciliation.
				markAllClaimsDead(t, eng.Store.BaseDir(), deadPID)

				// Conflict-directed barrier 1: BEFORE durability is established (failSync=true),
				// sibling must NOT be able to claim either old.example.com or new.example.com.
				beforeDone := make(chan struct{})
				go func() {
					defer close(beforeDone)
					if _, err := eng.Store.ClaimDomains("sibling", []string{"old.example.com"}); err == nil {
						t.Errorf("sibling claimed old.example.com while durability gate still fails")
					}
					if _, err := eng.Store.ClaimDomains("sibling", []string{"new.example.com"}); err == nil {
						t.Errorf("sibling claimed new.example.com while durability gate still fails")
					}
				}()
				<-beforeDone

				if !rebootSurvivesB {
					// Simulated power loss reverted meta.toml back to A while dir sync was unconfirmed.
					if err := os.WriteFile(metaPath, metaABytes, 0o600); err != nil {
						t.Fatal(err)
					}
				}
				cr.simulateReboot()

				// Conflict-directed barrier 2: recover durability, run boot reconcile, then verify
				// ONLY the hostname absent from the surviving release becomes available.
				failSync.Store(false)
				if err := eng.ReconcilePrestart(t.Context(), "unc"); err != nil {
					t.Fatalf("ReconcilePrestart: %v", err)
				}
				if err := eng.ReconcileConverge(t.Context()); err != nil {
					t.Fatalf("ReconcileConverge: %v", err)
				}

				metaAfter, err := eng.Store.LoadMeta("unc")
				if err != nil {
					t.Fatal(err)
				}
				afterDone := make(chan struct{})
				go func() {
					defer close(afterDone)
					if rebootSurvivesB {
						if metaAfter.ActiveReleaseID == resA.ReleaseID {
							t.Errorf("expected B to survive after durability gate succeeded, got A (%s)", metaAfter.ActiveReleaseID)
						}
						if _, err := eng.Store.ClaimDomains("sibling", []string{"new.example.com"}); err == nil {
							t.Errorf("sibling claimed surviving hostname new.example.com")
						}
						if _, err := eng.Store.ClaimDomains("sibling", []string{"old.example.com"}); err != nil {
							t.Errorf("expected absent hostname old.example.com to be claimable after B became durable, got: %v", err)
						}
					} else {
						if metaAfter.ActiveReleaseID != resA.ReleaseID {
							t.Errorf("expected A (%s) after simulated revert, got %s", resA.ReleaseID, metaAfter.ActiveReleaseID)
						}
						if _, err := eng.Store.ClaimDomains("sibling", []string{"old.example.com"}); err == nil {
							t.Errorf("sibling claimed surviving hostname old.example.com")
						}
						if _, err := eng.Store.ClaimDomains("sibling", []string{"new.example.com"}); err != nil {
							t.Errorf("expected absent hostname new.example.com to be claimable after revert to A, got: %v", err)
						}
					}
				}()
				<-afterDone
			})
		}
	})

	t.Run("rollback_uncertain_commit_fences_both_hostnames", func(t *testing.T) {
		cr := newCrashMatrixRunner()
		eng, _, _ := newTestEngine(t, cr.base, func(*http.Request) (*http.Response, error) {
			return httpResp(http.StatusOK), nil
		})
		eng.Runner = cr
		b := backend.NewRootless(backend.RootlessConfig{RuntimeUID: 1001, HomeDir: t.TempDir(), Runner: cr})
		cr.base.ensureInner().BindSystemd(b.Systemd())
		eng.Backend = b

		const deadPID = 99999999
		eng.Store.PIDAlive = func(pid int) bool { return pid != deadPID }
		eng.Store.BootID = func() (string, error) { return "boot-1", nil }
		eng.Store.PIDStartTime = func(pid int) (uint64, error) {
			if pid == deadPID {
				return 0, os.ErrNotExist
			}
			return 500, nil
		}

		mA := []byte("app = \"rbu\"\n[[routes]]\nport = 8080\ndomains = [\"old.example.com\"]\n[web]\nhealthcheck = \"/health\"\n")
		mB := []byte("app = \"rbu\"\n[[routes]]\nport = 8080\ndomains = [\"new.example.com\"]\n[web]\nhealthcheck = \"/health\"\n")
		if _, err := eng.Deploy(t.Context(), Request{ManifestRaw: mA, Image: "localhost/sublet-rbu:v1", LocalImage: true}); err != nil {
			t.Fatalf("deploy v1: %v", err)
		}
		if _, err := eng.Deploy(t.Context(), Request{ManifestRaw: mB, Image: "localhost/sublet-rbu:v2", LocalImage: true}); err != nil {
			t.Fatalf("deploy v2: %v", err)
		}

		var failSync atomic.Bool
		failSync.Store(true)
		atomicfile.SetDirSyncHookForTesting(t, func(dir string) error {
			if failSync.Load() && filepath.ToSlash(dir) == "apps/rbu" {
				return errors.New("injected app dir fsync failure on rollback")
			}
			return nil
		})

		_, rbErr := eng.Rollback(t.Context(), "rbu", "", RollbackOptions{})
		if !errors.Is(rbErr, atomicfile.ErrDirSync) {
			t.Fatalf("expected atomicfile.ErrDirSync from Rollback, got %v", rbErr)
		}

		// Verify Rollback's deferred ReleaseDomainClaim did NOT drop the pending claim for old.example.com.
		claims, err := eng.Store.PendingClaims()
		if err != nil {
			t.Fatal(err)
		}
		foundClaim := false
		for _, c := range claims {
			if c.App == "rbu" && slices.Contains(c.Domains, "old.example.com") {
				foundClaim = true
			}
		}
		if !foundClaim {
			t.Fatalf("Rollback accidentally released pending claim for old.example.com on uncertain commit: claims=%v", claims)
		}

		markAllClaimsDead(t, eng.Store.BaseDir(), deadPID)

		// While dir sync still fails, sibling cannot claim either old.example.com or new.example.com.
		if _, err := eng.Store.ClaimDomains("sibling", []string{"old.example.com"}); err == nil {
			t.Fatal("sibling claimed old.example.com while Rollback commit durability still fails")
		}
		if _, err := eng.Store.ClaimDomains("sibling", []string{"new.example.com"}); err == nil {
			t.Fatal("sibling claimed new.example.com while Rollback commit durability still fails")
		}

		// Once durability recovers and boot reconcile runs, old.example.com is owned by rbu and new.example.com is free.
		failSync.Store(false)
		cr.simulateReboot()
		if err := eng.ReconcilePrestart(t.Context(), "rbu"); err != nil {
			t.Fatalf("ReconcilePrestart: %v", err)
		}
		if err := eng.ReconcileConverge(t.Context()); err != nil {
			t.Fatalf("ReconcileConverge: %v", err)
		}
		if _, err := eng.Store.ClaimDomains("sibling", []string{"old.example.com"}); err == nil {
			t.Fatal("sibling claimed surviving rolled-back hostname old.example.com")
		}
		if _, err := eng.Store.ClaimDomains("sibling", []string{"new.example.com"}); err != nil {
			t.Fatalf("expected new.example.com to be claimable after rollback durability established, got: %v", err)
		}
	})
}
