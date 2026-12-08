package deploy

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/benalbrecht/sublet/internal/atomicfile"
)

func markPendingClaimsDead(t *testing.T, baseDir string, deadPID int) {
	t.Helper()
	allocPath := filepath.Join(baseDir, "apps", ".alloc.state")
	raw, err := os.ReadFile(allocPath)
	if err != nil {
		t.Fatalf("read .alloc.state: %v", err)
	}
	replaced := strings.ReplaceAll(string(raw), "pid = "+strconv.Itoa(os.Getpid()), "pid = "+strconv.Itoa(deadPID))
	if err := os.WriteFile(allocPath, []byte(replaced), 0o600); err != nil {
		t.Fatalf("write .alloc.state: %v", err)
	}
}

func TestStutteringPostRenameDirSyncDurabilityMatrix(t *testing.T) {
	cases := []struct {
		name         string
		app          string
		strategy     string
		v1Domain     string
		v2Domain     string
		fencedBefore []string
	}{
		{
			name:         "blue_green_domain_move",
			app:          "bgdur",
			strategy:     "blue-green",
			v1Domain:     "old-dur.example.com",
			v2Domain:     "new-dur.example.com",
			fencedBefore: []string{"old-dur.example.com", "new-dur.example.com"},
		},
		{
			name:         "recreate",
			app:          "recdur",
			strategy:     "recreate",
			v1Domain:     "rec-dur.example.com",
			v2Domain:     "rec-dur.example.com",
			fencedBefore: []string{"rec-dur.example.com"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rootDir := t.TempDir()
			dirs := fixtureDirs(rootDir)
			eng, _ := openCrashEngine(t, dirs, false)

			mV1 := []byte("app = \"" + tc.app + "\"\n[deploy]\nstrategy = \"" + tc.strategy + "\"\n[[routes]]\nport = 8080\ndomains = [\"" + tc.v1Domain + "\"]\n[web]\nhealthcheck = \"/health\"\n")
			res1, err := eng.Deploy(t.Context(), Request{ManifestRaw: mV1, Image: "localhost/sublet-" + tc.app + ":v1", LocalImage: true})
			if err != nil {
				t.Fatalf("deploy v1: %v", err)
			}

			// Inject root-scoped post-rename SyncDir failure on apps/<app> while keeping other dirs healthy.
			failSync := true
			atomicfile.RegisterDirSyncHookForTesting(t, dirs.baseDir, func(dir string) error {
				if failSync && filepath.ToSlash(dir) == "apps/"+tc.app {
					return errors.New("injected post-rename app dir fsync failure")
				}
				return nil
			})

			mV2 := []byte("app = \"" + tc.app + "\"\n[deploy]\nstrategy = \"" + tc.strategy + "\"\n[[routes]]\nport = 8080\ndomains = [\"" + tc.v2Domain + "\"]\n[web]\nhealthcheck = \"/health\"\n")
			_, depErr := eng.Deploy(t.Context(), Request{ManifestRaw: mV2, Image: "localhost/sublet-" + tc.app + ":v2", LocalImage: true})
			if !errors.Is(depErr, atomicfile.ErrDirSync) {
				t.Fatalf("expected atomicfile.ErrDirSync from Deploy, got %v", depErr)
			}

			// Phase A (writer still alive, sync still failing):
			// Reopen fresh engine, verify visible meta.toml and route match v2, both release snapshots
			// exist on disk by ID, and all involved hostnames remain fenced on isolated probe copies.
			freshA, innerA := openCrashEngine(t, dirs, false)
			obsA := ObserveApp(t, freshA.Store, freshA.Traefik, freshA.Backend.Systemd(), innerA, tc.app)
			if !obsA.Exists || obsA.MetaCorrupt || obsA.ActiveReleaseID == "" || obsA.ActiveReleaseID == res1.ReleaseID {
				t.Fatalf("expected visible meta.toml pointing to new release, got %+v (v1=%q)", obsA, res1.ReleaseID)
			}
			v2ReleaseID := obsA.ActiveReleaseID
			if !obsA.RouteExists || obsA.RouteCorrupt || obsA.RouteUpstreamPort != obsA.ActivePort {
				t.Fatalf("expected visible route matching visible meta.toml port %d, got %+v", obsA.ActivePort, obsA)
			}
			if _, _, err := freshA.Store.LoadRelease(tc.app, res1.ReleaseID); err != nil {
				t.Fatalf("expected old release %q retained on ErrDirSync: %v", res1.ReleaseID, err)
			}
			if _, _, err := freshA.Store.LoadRelease(tc.app, v2ReleaseID); err != nil {
				t.Fatalf("expected new release %q retained on ErrDirSync: %v", v2ReleaseID, err)
			}
			if len(obsA.PendingClaims) == 0 {
				t.Fatal("expected live pending claim retained while durability is uncertain")
			}
			for _, dom := range tc.fencedBefore {
				if err := probeSiblingClaimIsolated(t, rootDir, []string{dom}); !isDomainConflictErr(err) {
					t.Fatalf("expected %q fenced while durability is uncertain, got err=%v", dom, err)
				}
			}

			// Phase B (claimant exits, sync recovers):
			// Model claimant death explicitly so dead-claim cleanup is genuinely exercised.
			failSync = false
			const deadPID = 99999999
			markPendingClaimsDead(t, dirs.baseDir, deadPID)

			freshB, innerB := openCrashEngine(t, dirs, false)
			freshB.Store.PIDAlive = func(pid int) bool { return pid != deadPID }
			freshB.Store.BootID = func() (string, error) { return "boot-1", nil }
			freshB.Store.PIDStartTime = func(pid int) (uint64, error) {
				if pid == deadPID {
					return 0, os.ErrNotExist
				}
				return 500, nil
			}

			after := recoverAndAssertIdempotent(t, freshB, innerB, tc.app)
			assertRunningParity(t, freshB, after, tc.app, true)
			if after.ActiveReleaseID != v2ReleaseID {
				t.Fatalf("recovered release = %q, want %q", after.ActiveReleaseID, v2ReleaseID)
			}
			if len(after.PendingClaims) != 0 {
				t.Fatalf("expected dead pending claim removed after recovery, got %+v", after.PendingClaims)
			}
			if tc.v1Domain != tc.v2Domain {
				if owner, exists := after.CommittedDomains[tc.v1Domain]; exists {
					t.Fatalf("expected old domain %q released after recovery, still owned by %q", tc.v1Domain, owner)
				}
			}
		})
	}
}
