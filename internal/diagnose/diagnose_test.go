package diagnose_test

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/diagnose"
	"github.com/benalbrecht/sublet/internal/quadlet"
	"github.com/benalbrecht/sublet/internal/state"
	"github.com/benalbrecht/sublet/internal/telemetry"
	"github.com/benalbrecht/sublet/internal/traefik"
)

type rtFunc func(*http.Request) (*http.Response, error)

func (f rtFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type diagFakeRunner struct {
	results map[string]backend.Result
	errs    map[string]error
}

func (r *diagFakeRunner) Run(_ context.Context, cmd backend.Cmd) (backend.Result, error) {
	key := cmd.Name + " " + strings.Join(cmd.Args, " ")
	return r.results[key], r.errs[key]
}

func TestDiagnoseHealthyAndDegradedHops(t *testing.T) {
	baseDir := t.TempDir()
	homeDir := t.TempDir()
	store, err := state.Open(baseDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	store.PortAvailable = func(int) bool { return true }
	store.SubIDProvider = func() (int, int, bool) { return 1000000, 1000000, true }

	tw, err := traefik.Open(filepath.Join(baseDir, "traefik", "apps.d"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tw.Close() })

	tel, err := telemetry.Open(filepath.Join(baseDir, "telemetry"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tel.Close() })

	b := backend.NewRootless(backend.RootlessConfig{RuntimeUID: 1001, HomeDir: homeDir})

	manifestRaw := []byte(`
app = "shop"
domains = ["shop.example.com"]
[web]
port = 3000
healthcheck = "/healthz"
volumes = ["uploads:/app/uploads"]
`)
	if err := store.WithEnsuredApp("shop", b.UIDOffsetForApp, func(tx *state.AppTx) error {
		meta := tx.Meta()
		meta.ActiveSlot = state.SlotBlue
		meta.ActiveImage = "localhost/sublet-shop:v1"
		_ = meta.Apply(state.EventDeployOK)
		if err := tx.SaveMeta(meta); err != nil {
			return err
		}
		if err := tx.SaveManifest(manifestRaw); err != nil {
			return err
		}
		_, err := tx.SaveRelease(state.ReleaseSnapshot{Image: meta.ActiveImage, ImageUID: 1000, ImageGID: 1000}, manifestRaw, 5)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	if err := tw.WriteApp(traefik.RouteConfig{
		App:          "shop",
		Slot:         state.SlotBlue,
		Domains:      []string{"shop.example.com"},
		UpstreamPort: 18002,
		TLS:          true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := quadlet.WriteUnits(b.Systemd().UnitDir, "shop", map[string]string{
		"app_shop_web-blue.container": "[Container]\nImage=localhost/sublet-shop:v1\n",
		"app_shop_egress.container":   "[Container]\nImage=scratch\n",
	}); err != nil {
		t.Fatal(err)
	}

	logPath, err := tel.EnsureAppLogFile("shop", "web-blue.log")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(logPath, []byte("listening on :3000\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	egressCfg := filepath.Join(t.TempDir(), "egress.toml")
	if err := os.WriteFile(egressCfg, []byte(`
[services.auth]
target = "127.0.0.1:17443"
sni = ["auth.example.com"]
alias = "auth.example.com"
port = 443
allow_apps = ["shop"]
`), 0o600); err != nil {
		t.Fatal(err)
	}

	runner := &diagFakeRunner{
		results: map[string]backend.Result{
			"systemctl --user show --property=Id,LoadState,ActiveState,SubState,Result,ExecMainStatus,NRestarts app_shop_egress.service app_shop_web-blue.service": {
				Stdout: "Id=app_shop_web-blue.service\nLoadState=loaded\nActiveState=active\nSubState=running\nResult=success\nExecMainStatus=0\nNRestarts=0\n\nId=app_shop_egress.service\nLoadState=loaded\nActiveState=active\nSubState=running\nResult=success\nExecMainStatus=0\nNRestarts=0\n",
			},
			"systemctl --user show --property=Id,LoadState,ActiveState,SubState,Result,ExecMainStatus,NRestarts app_shop_egress.service": {
				Stdout: "Id=app_shop_egress.service\nLoadState=loaded\nActiveState=active\nSubState=running\nResult=success\n",
			},
			"systemctl is-active sublet-egress.service": {Stdout: "active\n"},
		},
		errs: map[string]error{
			"nft list table inet sublet_egress": errors.New("operation not permitted"),
		},
	}

	diag := &diagnose.Diagnoser{
		Store:            store,
		Traefik:          tw,
		Telemetry:        tel,
		Backend:          b,
		Runner:           runner,
		EgressConfigPath: egressCfg,
		TraefikAPIURL:    "http://127.0.0.1:18000",
		HTTPClient: &http.Client{
			Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Host == "127.0.0.1:18000" {
					return &http.Response{
						StatusCode: http.StatusOK,
						Body:       io.NopCloser(strings.NewReader(`{"service":"app-shop-blue","status":"enabled"}`)),
					}, nil
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("ok"))}, nil
			}),
		},
		// App 1 (offset=1), image UID 1000 -> host UID = 1000000 + (1-1) + 1000 = 1001000.
		StatOwner: func(string) (uint32, uint32, bool) { return 1001000, 1001000, true },
		StatMode:  func(string) (fs.FileMode, error) { return 0o640, nil },
	}

	rep, err := diag.Run(t.Context(), "shop")
	if err != nil {
		t.Fatalf("diagnose Run: %v", err)
	}
	if !rep.OK {
		t.Fatalf("expected healthy diagnose report, got %+v", rep)
	}
	if rep.Egress == nil || rep.Egress.NFTRejectStatus != "unavailable (requires root)" {
		t.Fatalf("expected unprivileged nft counter degrade, got %+v", rep.Egress)
	}
	if len(rep.Volumes) != 1 || rep.Volumes[0].ExpectedOwner != "1001000:1001000" {
		t.Fatalf("unexpected volume check: %+v", rep.Volumes)
	}

	// Simulate mismatched volume ownership (1000000 instead of 1001000) -> must fail with exact :uid=1000,gid=1000 hint.
	diag.StatOwner = func(string) (uint32, uint32, bool) { return 1000000, 1000000, true }
	repBad, err := diag.Run(t.Context(), "shop")
	if err != nil {
		t.Fatal(err)
	}
	if repBad.OK || repBad.Volumes[0].OK || !strings.Contains(repBad.Volumes[0].Hint, "uploads:/app/uploads:uid=1000,gid=1000") {
		t.Fatalf("expected volume ownership mismatch hint, got %+v", repBad.Volumes)
	}
}
