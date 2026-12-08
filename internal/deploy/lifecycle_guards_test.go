package deploy

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/quadlet"
	"github.com/benalbrecht/sublet/internal/state"
)

func TestPhase2RemoveStopFailureAbortsAndClearsDomains(t *testing.T) {
	fr := &fakeRunner{}
	eng, _, _ := newTestEngine(t, fr, func(_ *http.Request) (*http.Response, error) {
		return httpResp(http.StatusOK), nil
	})

	manifestRaw := []byte(`
app = "rmapp"
[[routes]]
port = 3000
domains = ["gone.example.com"]
[web]
healthcheck = "/healthz"
`)
	if _, err := eng.Deploy(t.Context(), Request{ManifestRaw: manifestRaw, Image: "localhost/sublet-rmapp:v1", LocalImage: true}); err != nil {
		t.Fatalf("deploy: %v", err)
	}

	// Non-purge Remove clears domains after unlocking app.lock so another app can claim gone.example.com.
	if err := eng.Remove(t.Context(), "rmapp", false); err != nil {
		t.Fatalf("remove (keep data): %v", err)
	}
	other := []byte(`
app = "other"
[[routes]]
port = 3000
domains = ["gone.example.com"]
[web]
healthcheck = "/healthz"
`)
	if _, err := eng.Deploy(t.Context(), Request{ManifestRaw: other, Image: "localhost/sublet-other:v1", LocalImage: true}); err != nil {
		t.Fatalf("expected domain freed after Remove(purge=false), deploy other failed: %v", err)
	}

	// Now test purgeData=true when systemctl stop fails: MUST abort before deleting units/data and stay StatusPurging!
	fr.failWhen = func(cmd backend.Cmd) error {
		if cmd.Name == "systemctl" && slices.Contains(cmd.Args, "stop") {
			return errors.New("systemd bus busy")
		}
		return nil
	}
	if err := eng.Remove(t.Context(), "other", true); err == nil {
		t.Fatal("expected Remove(purge=true) to abort when stop fails")
	}
	meta, err := eng.Store.LoadMeta("other")
	if err != nil {
		t.Fatalf("expected app to remain in store as StatusPurging after aborted purge: %v", err)
	}
	if meta.Status != state.StatusPurging {
		t.Fatalf("expected StatusPurging, got %s", meta.Status)
	}
	if _, err := quadlet.ReadTargetUnit(eng.Backend.Systemd(), "app_other_web-blue.container"); err != nil {
		t.Fatalf("expected unit file preserved when stop aborted purge: %v", err)
	}

	// Retrying Remove(purge=true) once stop succeeds completes purge cleanly.
	fr.failWhen = nil
	if err := eng.Remove(t.Context(), "other", true); err != nil {
		t.Fatalf("retry Remove(purge=true): %v", err)
	}
	if _, err := eng.Store.LoadMeta("other"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected other purged from store, got err=%v", err)
	}
}

func TestPhase2OnDomainsChangedReentryNoDeadlock(t *testing.T) {
	fr := &fakeRunner{}
	eng, _, _ := newTestEngine(t, fr, func(_ *http.Request) (*http.Response, error) {
		return httpResp(http.StatusOK), nil
	})

	hookCalls := 0
	eng.OnDomainsChanged = func(_ context.Context, app string, _ []string) {
		hookCalls++
		// Re-enter both .alloc.lock (ListApps) and app.lock (WithExistingApp).
		if _, err := eng.Store.ListApps(); err != nil {
			t.Errorf("OnDomainsChanged ListApps: %v", err)
		}
		if err := eng.Store.WithExistingApp(app, func(tx *state.AppTx) error {
			_ = tx.Meta()
			return nil
		}); err != nil {
			t.Errorf("OnDomainsChanged WithExistingApp: %v", err)
		}
	}

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()

	m1 := []byte("app = \"hook\"\n[[routes]]\nport = 3000\ndomains = [\"h1.example.com\"]\n[web]\nhealthcheck = \"/healthz\"\n")
	m2 := []byte("app = \"hook\"\n[[routes]]\nport = 3000\ndomains = [\"h2.example.com\"]\n[web]\nhealthcheck = \"/healthz\"\n")
	if _, err := eng.Deploy(ctx, Request{ManifestRaw: m1, Image: "localhost/sublet-hook:v1", LocalImage: true}); err != nil {
		t.Fatalf("deploy v1: %v", err)
	}
	if _, err := eng.Deploy(ctx, Request{ManifestRaw: m2, Image: "localhost/sublet-hook:v2", LocalImage: true}); err != nil {
		t.Fatalf("deploy v2: %v", err)
	}
	if _, err := eng.Rollback(ctx, "hook", "", RollbackOptions{}); err != nil {
		t.Fatalf("rollback: %v", err)
	}
	if hookCalls != 3 {
		t.Fatalf("expected 3 OnDomainsChanged callbacks, got %d", hookCalls)
	}
}

func TestPhase2EnvValuesRedactedInFailedReleaseHookAndAuditLog(t *testing.T) {
	secretEnv := "top-secret-env-token-99999"
	fr := &fakeRunner{}
	fr.failWhen = func(cmd backend.Cmd) error {
		if cmd.Name == "systemd-run" && strings.Contains(DescribeCmd(cmd), "app_envapp_release_") {
			return fmt.Errorf("command %s %s failed: exit status 1", cmd.Name, strings.Join(cmd.RedactedArgs(), " "))
		}
		return nil
	}
	eng, _, _ := newTestEngine(t, fr, func(_ *http.Request) (*http.Response, error) {
		return httpResp(http.StatusOK), nil
	})

	manifestRaw := []byte(fmt.Sprintf(`
app = "envapp"
[deploy]
release = "migrate"
[[routes]]
port = 3000
domains = ["envapp.example.com"]
[web]
healthcheck = "/healthz"
[env]
API_TOKEN = %q
`, secretEnv))
	_, err := eng.Deploy(t.Context(), Request{
		ManifestRaw: manifestRaw,
		Image:       "localhost/sublet-envapp:v1",
		LocalImage:  true,
	})
	if err == nil {
		t.Fatal("expected release hook failure")
	}
	if strings.Contains(err.Error(), secretEnv) {
		t.Fatalf("error leaked raw [env] value: %v", err)
	}
	if !strings.Contains(err.Error(), "API_TOKEN=[REDACTED]") {
		t.Fatalf("expected redacted API_TOKEN in error, got: %v", err)
	}
	events, rErr := eng.Telemetry.ReadDeploys("envapp", 5)
	if rErr != nil || len(events) == 0 {
		t.Fatalf("ReadDeploys: %v", rErr)
	}
	if strings.Contains(events[0].Error, secretEnv) {
		t.Fatalf("deploys.jsonl leaked raw [env] value: %+v", events[0])
	}
}

func TestQueryLiveStatusPurgingEmptySlotReportsStrayGreen(t *testing.T) {
	showOut := strings.Join([]string{
		"Id=app_purgeapp_web-blue.service",
		"LoadState=not-found",
		"ActiveState=inactive",
		"SubState=dead",
		"",
		"Id=app_purgeapp_web-green.service",
		"LoadState=loaded",
		"ActiveState=active",
		"SubState=running",
	}, "\n")
	fr := &fakeRunner{
		respondTo: func(cmd backend.Cmd) (backend.Result, bool) {
			if cmd.Name == "systemctl" && slices.Contains(cmd.Args, "show") {
				return backend.Result{Stdout: showOut}, true
			}
			return backend.Result{}, false
		},
	}
	sd := backend.SystemdTarget{UnitDir: t.TempDir()}
	meta := &state.Meta{
		App:    "purgeapp",
		Status: state.StatusPurging,
	}
	got := QueryLiveStatus(t.Context(), sd, fr, []*state.Meta{meta})
	ls, ok := got["purgeapp"]
	if !ok {
		t.Fatal("missing LiveStatus for purgeapp")
	}
	if !ls.Drifted || !strings.Contains(ls.Display, "stray green") {
		t.Fatalf("expected drifted status with 'stray green', got %+v", ls)
	}
}
