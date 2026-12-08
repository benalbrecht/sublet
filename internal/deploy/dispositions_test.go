package deploy

import (
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/benalbrecht/sublet/internal/atomicfile"
	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/state"
	"github.com/benalbrecht/sublet/internal/traefik"
)

func TestMetaCloneIsolation(t *testing.T) {
	t.Parallel()
	orig := &state.Meta{
		App:           "demo",
		ActiveSecrets: map[string]string{"A": "v1"},
		SecretUpdated: map[string]string{"A": "2026-01-01"},
		Releases:      []string{"rel-1", "rel-2"},
		VolumeOwners:  map[string]string{"data": "0:0"},
	}
	cp := orig.Clone()
	cp.ActiveSecrets["A"] = "mutated"
	cp.SecretUpdated["A"] = "mutated"
	cp.Releases[0] = "mutated"
	cp.VolumeOwners["data"] = "99:99"

	if orig.ActiveSecrets["A"] != "v1" || orig.SecretUpdated["A"] != "2026-01-01" ||
		orig.Releases[0] != "rel-1" || orig.VolumeOwners["data"] != "0:0" {
		t.Fatalf("Meta.Clone mutation leaked into original: %+v", orig)
	}
	if (*state.Meta)(nil).Clone() != nil {
		t.Fatal("nil Meta.Clone() must return nil")
	}
}

func TestDeployDispositions(t *testing.T) {
	t.Run("first_deploy_synced_and_allocated", func(t *testing.T) {
		fr := &fakeRunner{}
		eng, _, _ := newTestEngine(t, fr, func(*http.Request) (*http.Response, error) {
			return httpResp(http.StatusOK), nil
		})
		raw := []byte("app = \"disp\"\n[[routes]]\nport = 3000\ndomains = [\"disp.example.com\"]\n[web]\nhealthcheck = \"/health\"\n")
		res, err := eng.Deploy(t.Context(), Request{ManifestRaw: raw, Image: "img:v1", LocalImage: true})
		if err != nil {
			t.Fatalf("Deploy: %v", err)
		}
		if res.MetaAllocations != 1 {
			t.Fatalf("expected one initial allocation, got allocations=%d", res.MetaAllocations)
		}
		if res.MetaEffect != MetaEffectNewReleasePublished {
			t.Fatalf("MetaEffect = %q, want %q", res.MetaEffect, MetaEffectNewReleasePublished)
		}
		if res.DomainDisposition != DomainDispositionSynced {
			t.Fatalf("DomainDisposition = %q, want %q", res.DomainDisposition, DomainDispositionSynced)
		}
		if res.ClaimID == "" || res.ReleaseID == "" {
			t.Fatalf("expected non-empty ClaimID and ReleaseID, got %+v", res)
		}
		if !slices.Equal(res.AuthoritativeDomains, []string{"disp.example.com"}) {
			t.Fatalf("AuthoritativeDomains = %v, want [disp.example.com]", res.AuthoritativeDomains)
		}

		// Second deploy of a sibling app requesting the same domain hits DomainDispositionConflict.
		rawSibling := []byte("app = \"sib\"\n[[routes]]\nport = 3000\ndomains = [\"disp.example.com\"]\n[web]\n")
		cRes, cErr := eng.Deploy(t.Context(), Request{ManifestRaw: rawSibling, Image: "img:v1", LocalImage: true})
		if cErr == nil || !errors.Is(cErr, state.ErrDomainConflict) {
			t.Fatalf("expected ErrDomainConflict, got %v", cErr)
		}
		if cRes == nil || cRes.DomainDisposition != DomainDispositionConflict || cRes.MetaEffect != MetaEffectNotAttempted || cRes.MetaAllocations != 0 {
			t.Fatalf("unexpected conflict disposition: %+v", cRes)
		}
	})

	t.Run("purging_rejected_releases_claim", func(t *testing.T) {
		fr := &fakeRunner{}
		eng, _, _ := newTestEngine(t, fr, func(*http.Request) (*http.Response, error) {
			return httpResp(http.StatusOK), nil
		})
		if err := eng.Store.WithEnsuredApp("purg", eng.Backend.UIDOffsetForApp, func(tx *state.AppTx) error {
			m := tx.Meta()
			if err := m.Apply(state.EventPurgeBegin); err != nil {
				return err
			}
			return tx.SaveMeta(m)
		}); err != nil {
			t.Fatalf("seed purging app: %v", err)
		}

		raw := []byte("app = \"purg\"\n[[routes]]\nport = 3000\ndomains = [\"purg.example.com\"]\n[web]\n")
		res, err := eng.Deploy(t.Context(), Request{ManifestRaw: raw, Image: "img:v1", LocalImage: true})
		if !errors.Is(err, state.ErrAppPurging) {
			t.Fatalf("expected ErrAppPurging, got %v", err)
		}
		if res == nil || res.MetaEffect != MetaEffectPurgingRejected || res.DomainDisposition != DomainDispositionReleased || res.ClaimID == "" {
			t.Fatalf("unexpected purging disposition: %+v", res)
		}
	})

	t.Run("recreate_auto_rollback_false_publishes_failed_status", func(t *testing.T) {
		fr := &fakeRunner{}
		healthy := true
		eng, _, _ := newTestEngine(t, fr, func(*http.Request) (*http.Response, error) {
			if healthy {
				return httpResp(http.StatusOK), nil
			}
			return httpResp(http.StatusInternalServerError), nil
		})
		rawV1 := []byte("app = \"rec\"\n[[routes]]\nport = 3000\ndomains = [\"rec.example.com\"]\n[web]\nhealthcheck = \"/health\"\n[deploy]\nstrategy = \"recreate\"\nauto_rollback = false\ndeploy_timeout = \"50ms\"\n")
		if _, err := eng.Deploy(t.Context(), Request{ManifestRaw: rawV1, Image: "img:v1", LocalImage: true}); err != nil {
			t.Fatalf("v1 deploy: %v", err)
		}

		healthy = false
		res, err := eng.Deploy(t.Context(), Request{ManifestRaw: rawV1, Image: "img:v2", LocalImage: true})
		if err == nil {
			t.Fatal("expected v2 recreate deploy failure")
		}
		if res == nil || res.MetaEffect != MetaEffectFailedStatusPublished || res.DomainDisposition != DomainDispositionReleased {
			t.Fatalf("unexpected failed recreate disposition: %+v", res)
		}
	})

	t.Run("save_meta_err_dir_sync_retains_claim_and_reports_uncertain", func(t *testing.T) {
		fr := &fakeRunner{}
		eng, _, _ := newTestEngine(t, fr, func(*http.Request) (*http.Response, error) {
			return httpResp(http.StatusOK), nil
		})
		rawV1 := []byte("app = \"syncerr\"\n[[routes]]\nport = 3000\ndomains = [\"syncerr.example.com\"]\n[web]\nhealthcheck = \"/health\"\n")
		if _, err := eng.Deploy(t.Context(), Request{ManifestRaw: rawV1, Image: "img:v1", LocalImage: true}); err != nil {
			t.Fatalf("v1 deploy: %v", err)
		}

		// Inject ErrDirSync specifically on meta.toml's parent dir sync during v2.
		atomicfile.SetSkipSyncForTesting(t, false)
		atomicfile.SetDirSyncHookForTesting(t, func(dirPath string) error {
			if dirPath == "apps/syncerr" {
				return errors.New("injected meta dir sync failure")
			}
			return nil
		})

		res, err := eng.Deploy(t.Context(), Request{ManifestRaw: rawV1, Image: "img:v2", LocalImage: true})
		if !errors.Is(err, atomicfile.ErrDirSync) {
			t.Fatalf("expected atomicfile.ErrDirSync, got %v", err)
		}
		if res == nil || res.MetaEffect != MetaEffectNewReleasePublished || !res.MetaDurabilityUncertain ||
			res.DomainDisposition != DomainDispositionRetained || res.ClaimID == "" || res.ReleaseID == "" {
			t.Fatalf("unexpected ErrDirSync disposition: %+v", res)
		}
	})
}

func TestStopAndStartPostCommitWarnings(t *testing.T) {
	fr := &fakeRunner{}
	healthy := true
	eng, _, _ := newTestEngine(t, fr, func(*http.Request) (*http.Response, error) {
		if healthy {
			return httpResp(http.StatusOK), nil
		}
		return httpResp(http.StatusInternalServerError), nil
	})
	raw := []byte("app = \"life\"\n[[routes]]\nport = 3000\ndomains = [\"life.example.com\"]\n[web]\nhealthcheck = \"/health\"\n[deploy]\ndeploy_timeout = \"50ms\"\n[workers.bg]\ncommand = [\"sleep\", \"10\"]\n")
	if _, err := eng.Deploy(t.Context(), Request{ManifestRaw: raw, Image: "img:v1", LocalImage: true}); err != nil {
		t.Fatalf("deploy: %v", err)
	}

	// Stop post-commit teardown failure wraps in PostCommitWarningError.
	fr.failWhen = func(cmd backend.Cmd) error {
		if strings.Contains(DescribeCmd(cmd), "stop") {
			return errors.New("injected stop teardown failure")
		}
		return nil
	}
	stopErr := eng.Stop(t.Context(), "life")
	wErr, ok := errors.AsType[*PostCommitWarningError](stopErr)
	if !ok || wErr.Op != "stop" || wErr.Stage != "teardown" {
		t.Fatalf("expected PostCommitWarningError(stop/teardown), got %T: %v", stopErr, stopErr)
	}

	// Start healthcheck failure stays a normal pre-commit rejection (NOT PostCommitWarningError).
	fr.failWhen = nil
	healthy = false
	startFail := eng.Start(t.Context(), "life")
	if startFail == nil {
		t.Fatal("expected Start healthcheck failure")
	}
	if _, isWarn := errors.AsType[*PostCommitWarningError](startFail); isWarn {
		t.Fatalf("Start healthcheck failure must not be PostCommitWarningError: %v", startFail)
	}

	// Start post-commit worker failure wraps in PostCommitWarningError.
	healthy = true
	fr.failWhen = func(cmd backend.Cmd) error {
		if strings.Contains(DescribeCmd(cmd), "worker-bg") {
			return errors.New("injected worker start failure")
		}
		return nil
	}
	startWarn := eng.Start(t.Context(), "life")
	swErr, ok := errors.AsType[*PostCommitWarningError](startWarn)
	if !ok || swErr.Op != "start" || swErr.Stage != "workers" {
		t.Fatalf("expected PostCommitWarningError(start/workers), got %T: %v", startWarn, startWarn)
	}
}

func TestRemoveWithResultPurgeDispositions(t *testing.T) {
	fr := &fakeRunner{}
	eng, _, _ := newTestEngine(t, fr, func(*http.Request) (*http.Response, error) {
		return httpResp(http.StatusOK), nil
	})
	raw := []byte("app = \"rmdisp\"\n[[routes]]\nport = 3000\ndomains = [\"rmdisp.example.com\"]\n[web]\nhealthcheck = \"/health\"\n")
	if _, err := eng.Deploy(t.Context(), Request{ManifestRaw: raw, Image: "img:v1", LocalImage: true}); err != nil {
		t.Fatalf("deploy: %v", err)
	}

	res, err := eng.RemoveWithResult(t.Context(), "rmdisp", true)
	if err != nil {
		t.Fatalf("RemoveWithResult: %v", err)
	}
	if !res.PurgeData || !res.PurgeAdmitted || !res.DomainsCleared || !res.AppDeleted || res.RecoveredAbsent {
		t.Fatalf("unexpected purge RemoveResult: %+v", res)
	}

	// Second purge on absent app returns ErrAppNotFound with RecoveredAbsent=true and AppDeleted=false.
	res2, err2 := eng.RemoveWithResult(t.Context(), "rmdisp", true)
	if !errors.Is(err2, state.ErrAppNotFound) {
		t.Fatalf("expected ErrAppNotFound, got %v", err2)
	}
	if !res2.RecoveredAbsent || res2.AppDeleted || res2.PurgeAdmitted {
		t.Fatalf("unexpected absent purge RemoveResult: %+v", res2)
	}
}

func TestLifecycleSaveMetaErrDirSync(t *testing.T) {
	web := func(app string) []byte {
		return []byte("app = \"" + app + "\"\n[[routes]]\nport = 3000\ndomains = [\"" + app + ".example.com\"]\n[web]\nhealthcheck = \"/health\"\n")
	}
	deployed := func(t *testing.T, app string) *Engine {
		t.Helper()
		fr := &fakeRunner{}
		eng, _, _ := newTestEngine(t, fr, func(*http.Request) (*http.Response, error) {
			return httpResp(http.StatusOK), nil
		})
		if _, err := eng.Deploy(t.Context(), Request{ManifestRaw: web(app), Image: "img:v1", LocalImage: true}); err != nil {
			t.Fatalf("deploy %s: %v", app, err)
		}
		return eng
	}

	t.Run("stop_reports_visible_status", func(t *testing.T) {
		eng := deployed(t, "stopdir")
		atomicfile.SetDirSyncHookForTesting(t, func(dir string) error {
			if dir == "apps/stopdir" {
				return errors.New("injected meta dir sync failure")
			}
			return nil
		})
		err := eng.Stop(t.Context(), "stopdir")
		wErr, ok := errors.AsType[*PostCommitWarningError](err)
		if !ok || wErr.Op != "stop" || wErr.Stage != "state" || wErr.Result == nil || !wErr.Result.MetaDurabilityUncertain {
			t.Fatalf("expected committed stop warning, got %T: %v", err, err)
		}
		if !errors.Is(err, atomicfile.ErrDirSync) {
			t.Fatalf("expected ErrDirSync, got %v", err)
		}
		meta, loadErr := eng.Store.LoadMeta("stopdir")
		if loadErr != nil {
			t.Fatal(loadErr)
		}
		if meta.Status != state.StatusStopped {
			t.Fatalf("status = %s, want stopped", meta.Status)
		}
	})

	t.Run("start_reports_visible_status", func(t *testing.T) {
		eng := deployed(t, "sterr")
		if err := eng.Stop(t.Context(), "sterr"); err != nil {
			t.Fatalf("stop: %v", err)
		}
		atomicfile.SetDirSyncHookForTesting(t, func(dir string) error {
			if dir == "apps/sterr" {
				return errors.New("injected meta dir sync failure")
			}
			return nil
		})
		err := eng.Start(t.Context(), "sterr")
		wErr, ok := errors.AsType[*PostCommitWarningError](err)
		if !ok || wErr.Op != "start" || wErr.Stage != "state" || wErr.Result == nil || !wErr.Result.MetaDurabilityUncertain {
			t.Fatalf("expected committed start warning, got %T: %v", err, err)
		}
		if !errors.Is(err, atomicfile.ErrDirSync) {
			t.Fatalf("expected ErrDirSync, got %v", err)
		}
		meta, loadErr := eng.Store.LoadMeta("sterr")
		if loadErr != nil {
			t.Fatal(loadErr)
		}
		if meta.Status != state.StatusRunning {
			t.Fatalf("status = %s, want running", meta.Status)
		}
	})

	t.Run("maintenance_keeps_matching_route", func(t *testing.T) {
		eng := deployed(t, "mdir")
		atomicfile.SetDirSyncHookForTesting(t, func(dir string) error {
			if dir == "apps/mdir" {
				return errors.New("injected meta dir sync failure")
			}
			return nil
		})
		err := eng.SetMaintenance(t.Context(), "mdir", true)
		wErr, ok := errors.AsType[*PostCommitWarningError](err)
		if !ok || wErr.Op != "maintenance" || wErr.Stage != "state" || wErr.Result == nil || !wErr.Result.MetaDurabilityUncertain {
			t.Fatalf("expected committed maintenance warning, got %T: %v", err, err)
		}
		meta, loadErr := eng.Store.LoadMeta("mdir")
		if loadErr != nil {
			t.Fatal(loadErr)
		}
		if meta.Status != state.StatusMaintenance || !meta.Maintenance {
			t.Fatalf("meta = status %s maintenance %t", meta.Status, meta.Maintenance)
		}
		raw, readErr := eng.Traefik.ReadRaw("mdir")
		if readErr != nil {
			t.Fatal(readErr)
		}
		if !strings.Contains(string(raw), traefik.ServiceName("mdir", 0, state.SlotBlue, true)) {
			t.Fatalf("route does not match visible maintenance meta: %s", raw)
		}
	})

	t.Run("maintenance_route_dir_sync_leaves_meta_unchanged", func(t *testing.T) {
		eng, _, traefikDir := newTestEngine(t, &fakeRunner{}, func(*http.Request) (*http.Response, error) {
			return httpResp(http.StatusOK), nil
		})
		if _, err := eng.Deploy(t.Context(), Request{ManifestRaw: web("rdir"), Image: "img:v1", LocalImage: true}); err != nil {
			t.Fatalf("deploy: %v", err)
		}
		atomicfile.RegisterDirSyncHookForTesting(t, traefikDir, func(string) error {
			return errors.New("injected route dir sync failure")
		})
		err := eng.SetMaintenance(t.Context(), "rdir", true)
		if _, ok := errors.AsType[*PostCommitWarningError](err); ok {
			t.Fatalf("route ErrDirSync must stay a pre-commit rejection, got %v", err)
		}
		if !errors.Is(err, atomicfile.ErrDirSync) {
			t.Fatalf("expected ErrDirSync, got %v", err)
		}
		meta, loadErr := eng.Store.LoadMeta("rdir")
		if loadErr != nil {
			t.Fatal(loadErr)
		}
		if meta.Status != state.StatusRunning || meta.Maintenance {
			t.Fatalf("meta changed on route failure: status %s maintenance %t", meta.Status, meta.Maintenance)
		}
		raw, readErr := eng.Traefik.ReadRaw("rdir")
		if readErr != nil {
			t.Fatal(readErr)
		}
		body := string(raw)
		if strings.Contains(body, traefik.ServiceName("rdir", 0, state.SlotBlue, true)) || !strings.Contains(body, traefik.ServiceName("rdir", 0, state.SlotBlue, false)) {
			t.Fatalf("route = %s", body)
		}
	})
}
