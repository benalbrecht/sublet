package deploy

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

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
	manifestRaw := []byte("app = \"ghost\"\ndomains = [\"ghost.example.com\"]\n[web]\nport = 3000\nhealthcheck = \"/healthz\"\n")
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

	// 4. Restore EgressUIDMapDir -> retry Remove(..., true) cleans residual state, fires OnDomainsChanged,
	//    and returns ErrAppNotFound.
	eng.Store.EgressUIDMapDir = origUIDDir
	err = eng.Remove(t.Context(), "ghost", true)
	if !errors.Is(err, state.ErrAppNotFound) {
		t.Fatalf("expected ErrAppNotFound after successful purge recovery, got %v", err)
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
}
