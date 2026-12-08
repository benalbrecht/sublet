package deploy

import (
	"context"
	"encoding/json/v2"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/state"
)

func TestRemovePurgeRecoveryHandlesMissingMetaAndErrors(t *testing.T) {
	fr := &fakeRunner{}
	eng, _, _ := newTestEngine(t, fr, func(*http.Request) (*http.Response, error) {
		return httpResp(http.StatusOK), nil
	})
	eng.Store.RouteDomains = eng.Traefik.ReadDomains

	hookCalls := 0
	eng.OnDomainsChanged = func(_ context.Context, _ string, _ []string) {
		hookCalls++
	}

	// 1. Typo / completely absent app: returns ErrAppNotFound ("not found") and does not fire OnDomainsChanged.
	err := eng.Remove(t.Context(), "never-existed", true)
	if !errors.Is(err, state.ErrAppNotFound) || !strings.Contains(strings.ToLower(err.Error()), "not found") {
		t.Fatalf("expected ErrAppNotFound for absent app, got %v", err)
	}
	if hookCalls != 0 {
		t.Fatalf("expected 0 OnDomainsChanged calls for absent app, got %d", hookCalls)
	}

	// 2. Deploy an app, then simulate SIGKILL mid-RemoveAll (meta.toml deleted, residual file + committed domain left).
	manifestRaw := []byte("app = \"ghost\"\n[[routes]]\nport = 3000\ndomains = [\"ghost.example.com\"]\n[web]\nhealthcheck = \"/healthz\"\n")
	if _, err := eng.Deploy(t.Context(), Request{
		ManifestRaw: manifestRaw,
		Image:       "localhost/sublet-ghost:v1",
		LocalImage:  true,
	}); err != nil {
		t.Fatalf("deploy ghost: %v", err)
	}
	hookCalls = 0
	if err := os.Remove(filepath.Join(eng.Store.BaseDir(), "apps", "ghost", "meta.toml")); err != nil {
		t.Fatal(err)
	}

	// 3. Inject a RecoverPurge failure (unwritable EgressUIDMapDir) -> Remove must propagate the failure
	//    and MUST NOT fire OnDomainsChanged.
	blocker := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	origUIDDir := eng.Store.EgressUIDMapDir
	eng.Store.EgressUIDMapDir = blocker
	if err := eng.Remove(t.Context(), "ghost", true); err == nil || errors.Is(err, state.ErrAppNotFound) {
		t.Fatalf("expected propagated RecoverPurge error when uidmap write fails, got %v", err)
	}
	if hookCalls != 0 {
		t.Fatalf("OnDomainsChanged must not be called when RecoverPurge fails, got %d", hookCalls)
	}

	// 4. Restore EgressUIDMapDir -> retry Remove(..., true) cleans all residual state
	//    (route, units, app dir, domains, telemetry), fires OnDomainsChanged, and returns nil.
	eng.Store.EgressUIDMapDir = origUIDDir
	if err := eng.Remove(t.Context(), "ghost", true); err != nil {
		t.Fatalf("expected nil after successful purge recovery, got %v", err)
	}
	if hookCalls != 1 {
		t.Fatalf("expected 1 OnDomainsChanged call after successful purge recovery, got %d", hookCalls)
	}
	committed, err := eng.Store.CommittedDomains()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := committed["ghost.example.com"]; ok {
		t.Fatalf("expected ghost.example.com cleared after Remove purge recovery, got %v", committed)
	}
	if _, exists, _ := eng.Traefik.ReadDomains("ghost"); exists {
		t.Fatal("expected ghost Traefik route removed during missing-meta purge recovery")
	}
	if _, err := os.Stat(filepath.Join(eng.Store.BaseDir(), "apps", "ghost")); !os.IsNotExist(err) {
		t.Fatalf("expected ghost app dir removed, stat err=%v", err)
	}
}

func TestRemovePurgeDisagreementCorruptMetaOrphanContainersAndWedgedRM(t *testing.T) {
	t.Run("corrupt_meta_purges_cleanly_and_preserves_sibling_uidmap", func(t *testing.T) {
		fr := &fakeRunner{}
		eng, _, _ := newTestEngine(t, fr, func(*http.Request) (*http.Response, error) {
			return httpResp(http.StatusOK), nil
		})
		eng.Store.RouteDomains = eng.Traefik.ReadDomains

		mA := []byte("app = \"healthy\"\n[[routes]]\nport = 3000\ndomains = [\"healthy.example.com\"]\n[web]\nhealthcheck = \"/healthz\"\n")
		mB := []byte("app = \"corrupt\"\n[[routes]]\nport = 3000\ndomains = [\"corrupt.example.com\"]\n[web]\nhealthcheck = \"/healthz\"\n")
		if _, err := eng.Deploy(t.Context(), Request{ManifestRaw: mA, Image: "localhost/sublet-healthy:v1", LocalImage: true}); err != nil {
			t.Fatal(err)
		}
		if _, err := eng.Deploy(t.Context(), Request{ManifestRaw: mB, Image: "localhost/sublet-corrupt:v1", LocalImage: true}); err != nil {
			t.Fatal(err)
		}
		if _, err := eng.Telemetry.EnsureAppLogFile("corrupt", "web.log"); err != nil {
			t.Fatal(err)
		}

		corruptMeta, err := eng.Store.LoadMeta("corrupt")
		if err != nil {
			t.Fatal(err)
		}

		// Corrupt sibling meta.toml.
		if err := os.WriteFile(filepath.Join(eng.Store.BaseDir(), "apps", "corrupt", "meta.toml"), []byte("[[[broken toml"), 0o600); err != nil {
			t.Fatal(err)
		}

		// Healthy sibling purge must succeed and preserve corrupt's uidmap entry!
		if err := eng.Remove(t.Context(), "healthy", true); err != nil {
			t.Fatalf("purging healthy sibling failed when corrupt meta.toml existed: %v", err)
		}
		rawUIDMap, err := os.ReadFile(filepath.Join(eng.Store.BaseDir(), state.EgressUIDMapDirName, state.UIDMapFileName))
		if err != nil {
			t.Fatalf("read uidmap.json after sibling purge: %v", err)
		}
		var uidMap state.UIDMapFile
		if err := json.Unmarshal(rawUIDMap, &uidMap); err != nil {
			t.Fatalf("unmarshal uidmap.json: %v", err)
		}
		if uidMap.Apps["corrupt"] != corruptMeta.UIDOffset {
			t.Fatalf("uidmap.json did not preserve corrupt UIDOffset: got %d, want %d (map=%v)", uidMap.Apps["corrupt"], corruptMeta.UIDOffset, uidMap.Apps)
		}
		if _, stillPresent := uidMap.Apps["healthy"]; stillPresent {
			t.Fatalf("uidmap.json still contains purged healthy app: %v", uidMap.Apps)
		}
		// Now purge the corrupt app itself: must clean route, units, telemetry logs, dir, and domains.
		if err := eng.Remove(t.Context(), "corrupt", true); err != nil {
			t.Fatalf("purging corrupt app failed: %v", err)
		}
		if _, err := os.Stat(filepath.Join(eng.Telemetry.Dir(), "apps", "corrupt")); !os.IsNotExist(err) {
			t.Fatalf("expected corrupt telemetry log dir removed, stat err=%v", err)
		}
		if _, exists, _ := eng.Traefik.ReadDomains("corrupt"); exists {
			t.Fatal("expected corrupt Traefik route removed")
		}
	})

	t.Run("orphan_containers_swept_and_wedged_rm_fails_closed", func(t *testing.T) {
		fr := &fakeRunner{}
		eng, _, _ := newTestEngine(t, fr, func(*http.Request) (*http.Response, error) {
			return httpResp(http.StatusOK), nil
		})
		m := []byte("app = \"orp\"\n[[routes]]\nport = 3000\ndomains = [\"orp.example.com\"]\n[web]\nhealthcheck = \"/healthz\"\n")
		if _, err := eng.Deploy(t.Context(), Request{ManifestRaw: m, Image: "localhost/sublet-orp:v1", LocalImage: true}); err != nil {
			t.Fatal(err)
		}

		var removedOrphans []string
		failRM := true
		eng.Runner = runnerFunc(func(ctx context.Context, cmd backend.Cmd) (backend.Result, error) {
			if cmd.Name == "podman" && len(cmd.Args) > 0 && cmd.Args[0] == "ps" {
				return backend.Result{Stdout: "systemd-app_orp_worker-stray\napp_orp_release_deadbeef\n"}, nil
			}
			if cmd.Name == "podman" && len(cmd.Args) > 0 && cmd.Args[0] == "rm" {
				target := cmd.Args[len(cmd.Args)-1]
				if failRM {
					return backend.Result{Stderr: "storage lock timeout"}, errors.New("storage lock timeout")
				}
				removedOrphans = append(removedOrphans, target)
				return backend.Result{}, nil
			}
			return fr.Run(ctx, cmd)
		})

		// Wedged podman rm -f --ignore must fail closed and preserve StatusPurging + meta.toml.
		if err := eng.Remove(t.Context(), "orp", true); err == nil {
			t.Fatal("expected purge to fail closed when podman rm -f --ignore fails")
		}
		meta, err := eng.Store.LoadMeta("orp")
		if err != nil || meta.Status != state.StatusPurging {
			t.Fatalf("expected app preserved in StatusPurging after wedged rm, got meta=%+v err=%v", meta, err)
		}

		// Clear failure -> retry succeeds and sweeps both orphan Quadlet and release containers.
		failRM = false
		if err := eng.Remove(t.Context(), "orp", true); err != nil {
			t.Fatalf("retry purge after wedged rm: %v", err)
		}
		joined := strings.Join(removedOrphans, ",")
		if !strings.Contains(joined, "systemd-app_orp_worker-stray") || !strings.Contains(joined, "app_orp_release_deadbeef") {
			t.Fatalf("expected both orphan containers force-removed, got %v", removedOrphans)
		}
	})

	t.Run("mid_purge_failures_and_probe_errors_fail_closed", func(t *testing.T) {
		fr := &fakeRunner{}
		eng, _, _ := newTestEngine(t, fr, func(*http.Request) (*http.Response, error) {
			return httpResp(http.StatusOK), nil
		})
		m := []byte("app = \"midf\"\n[[routes]]\nport = 3000\ndomains = [\"midf.example.com\"]\n[web]\nhealthcheck = \"/healthz\"\nvolumes = [\"data:/data\"]\n")
		if _, err := eng.Deploy(t.Context(), Request{ManifestRaw: m, Image: "localhost/sublet-midf:v1", LocalImage: true}); err != nil {
			t.Fatal(err)
		}

		// 1. Secrets.PruneUnused failure aborts purge in StatusPurging.
		failStage := "secrets"
		fr.failWhen = func(cmd backend.Cmd) error {
			if failStage == "secrets" && cmd.Name == "podman" && len(cmd.Args) >= 2 && cmd.Args[0] == "secret" && cmd.Args[1] == "ls" {
				return errors.New("secret store unavailable")
			}
			if failStage == "volume" && cmd.Name == "podman" && len(cmd.Args) >= 2 && cmd.Args[0] == "unshare" {
				return errors.New("unshare rm failed")
			}
			if failStage == "ps" && cmd.Name == "podman" && len(cmd.Args) >= 1 && cmd.Args[0] == "ps" {
				return errors.New("podman storage wedged")
			}
			return nil
		}
		if err := eng.Remove(t.Context(), "midf", true); err == nil {
			t.Fatal("expected purge to fail when Secrets.PruneUnused fails")
		}
		if meta, err := eng.Store.LoadMeta("midf"); err != nil || meta.Status != state.StatusPurging {
			t.Fatalf("expected StatusPurging preserved after secret prune failure, got meta=%+v err=%v", meta, err)
		}

		// 2. PurgeVolumeDir failure also aborts purge in StatusPurging.
		failStage = "volume"
		if err := eng.Remove(t.Context(), "midf", true); err == nil {
			t.Fatal("expected purge to fail when PurgeVolumeDir fails")
		}
		if meta, err := eng.Store.LoadMeta("midf"); err != nil || meta.Status != state.StatusPurging {
			t.Fatalf("expected StatusPurging preserved after volume purge failure, got meta=%+v err=%v", meta, err)
		}

		// 3. Clearing faults allows idempotent retry to succeed.
		failStage = ""
		if err := eng.Remove(t.Context(), "midf", true); err != nil {
			t.Fatalf("retry purge after mid-purge failures: %v", err)
		}

		// 4. Missing-meta app where Podman container probe errors must fail closed (not ErrAppNotFound).
		failStage = "ps"
		err := eng.Remove(t.Context(), "midf", true)
		if err == nil || errors.Is(err, state.ErrAppNotFound) {
			t.Fatalf("expected fail-closed podman ps error (not ErrAppNotFound), got: %v", err)
		}
	})
}

func TestPlainRemoveAndStopCommitMetaBeforeSideEffects(t *testing.T) {
	t.Run("plain_remove_commits_meta_before_pruning_secrets", func(t *testing.T) {
		fr := &fakeRunner{secrets: map[string]struct{}{}}
		eng, _, _ := newTestEngine(t, fr, func(*http.Request) (*http.Response, error) {
			return httpResp(http.StatusOK), nil
		})
		m := []byte("app = \"rmord\"\n[[routes]]\nport = 3000\ndomains = [\"rmord.example.com\"]\n[web]\nhealthcheck = \"/healthz\"\n")
		if _, err := eng.Deploy(t.Context(), Request{ManifestRaw: m, Image: "localhost/sublet-rmord:v1", LocalImage: true}); err != nil {
			t.Fatal(err)
		}
		if err := eng.Store.WithExistingApp("rmord", func(tx *state.AppTx) error {
			meta := tx.Meta()
			meta.ActiveSecrets["API_KEY"] = "rmord_API_KEY_v1"
			return tx.SaveMeta(meta)
		}); err != nil {
			t.Fatal(err)
		}
		fr.secrets["rmord_API_KEY_v1"] = struct{}{}

		// Fail podman secret rm during plain rm: meta.toml must ALREADY be persisted as undeployed
		// with empty ActiveSecrets so a crash/reboot never references pruned secrets.
		fr.failWhen = func(cmd backend.Cmd) error {
			if cmd.Name == "podman" && len(cmd.Args) >= 2 && cmd.Args[0] == "secret" && cmd.Args[1] == "rm" {
				return errors.New("simulated secret rm failure")
			}
			return nil
		}
		if err := eng.Remove(t.Context(), "rmord", false); err == nil {
			t.Fatal("expected plain Remove to return secret prune error")
		}
		meta, err := eng.Store.LoadMeta("rmord")
		if err != nil {
			t.Fatal(err)
		}
		if meta.Status != state.StatusUndeployed || len(meta.ActiveSecrets) != 0 {
			t.Fatalf("expected meta committed as undeployed with empty ActiveSecrets before secret rm, got %+v", meta)
		}
	})

	t.Run("stop_commits_meta_before_teardown", func(t *testing.T) {
		fr := &fakeRunner{}
		eng, _, _ := newTestEngine(t, fr, func(*http.Request) (*http.Response, error) {
			return httpResp(http.StatusOK), nil
		})
		m := []byte("app = \"stopord\"\n[[routes]]\nport = 3000\ndomains = [\"stopord.example.com\"]\n[web]\nhealthcheck = \"/healthz\"\n")
		if _, err := eng.Deploy(t.Context(), Request{ManifestRaw: m, Image: "localhost/sublet-stopord:v1", LocalImage: true}); err != nil {
			t.Fatal(err)
		}

		// Fail systemctl stop during Stop: EventStop must ALREADY be committed in meta.toml
		// so boot reconciliation converges to stopped instead of resurrecting the app.
		fr.failWhen = func(cmd backend.Cmd) error {
			if cmd.Name == "systemctl" && strings.Contains(DescribeCmd(cmd), " stop ") {
				return errors.New("simulated stop failure")
			}
			return nil
		}
		if err := eng.Stop(t.Context(), "stopord"); err == nil {
			t.Fatal("expected Stop to return teardown error")
		}
		meta, err := eng.Store.LoadMeta("stopord")
		if err != nil {
			t.Fatal(err)
		}
		if meta.Status != state.StatusStopped {
			t.Fatalf("expected meta committed as stopped before teardown failure, got %q", meta.Status)
		}
	})
}
