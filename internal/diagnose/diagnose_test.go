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
[[routes]]
port = 3000
domains = ["shop.example.com"]
[web]
healthcheck = "/healthz"
volumes = ["uploads:/app/uploads"]
[addons.redis]
image = "docker.io/library/redis:7-alpine"
volumes = ["redis-data:/data"]
`)
	if err := store.WithEnsuredAppPorts("shop", b.UIDOffsetForApp, []int{3000}, func(tx *state.AppTx) error {
		meta := tx.Meta()
		meta.ActiveSlot = state.SlotBlue
		meta.ActiveImage = "localhost/sublet-shop:v1"
		snap, err := tx.StageRelease(state.ReleaseSnapshot{Image: meta.ActiveImage, ImageUID: 1000, ImageGID: 1000}, manifestRaw)
		if err != nil {
			return err
		}
		meta.RecordRelease(snap.ID, 5)
		_ = meta.Apply(state.EventDeployOK)
		if err := tx.SaveMeta(meta); err != nil {
			return err
		}
		return tx.PruneReleases()
	}); err != nil {
		t.Fatal(err)
	}

	if err := tw.WriteApp(traefik.RouteConfig{
		App:    "shop",
		Slot:   state.SlotBlue,
		Routes: []traefik.Route{{Domains: []string{"shop.example.com"}, UpstreamPort: 18002}},
		TLS:    true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := quadlet.WriteTargetUnits(b.Systemd(), "shop", map[string]string{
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
			"systemctl --user show --property=Id,LoadState,ActiveState,SubState,Result,ExecMainStatus,NRestarts,NextElapseUSecRealtime,LastTriggerUSec app_shop_addon-redis.service app_shop_egress.service app_shop_web-blue.service": {
				Stdout: "Id=app_shop_web-blue.service\nLoadState=loaded\nActiveState=active\nSubState=running\nResult=success\nExecMainStatus=0\nNRestarts=0\n\nId=app_shop_addon-redis.service\nLoadState=loaded\nActiveState=active\nSubState=running\nResult=success\nExecMainStatus=0\nNRestarts=0\n\nId=app_shop_egress.service\nLoadState=loaded\nActiveState=active\nSubState=running\nResult=success\nExecMainStatus=0\nNRestarts=0\n",
			},
			"systemctl --user show --property=Id,LoadState,ActiveState,SubState,Result,ExecMainStatus,NRestarts,NextElapseUSecRealtime,LastTriggerUSec app_shop_egress.service": {
				Stdout: "Id=app_shop_egress.service\nLoadState=loaded\nActiveState=active\nSubState=running\nResult=success\n",
			},
			"podman image inspect --format {{.Config.User}} -- docker.io/library/redis:7-alpine": {
				Stdout: "999:999\n",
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
						Body:       io.NopCloser(strings.NewReader(`{"service":"app-shop_0-blue","status":"enabled"}`)),
					}, nil
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("ok"))}, nil
			}),
		},
		// App 1 (offset=1): web volume (UID 1000) -> host 1001000, redis addon volume (UID 999) -> host 1000999.
		StatOwner: func(p string) (uint32, uint32, bool) {
			if strings.HasSuffix(p, "redis-data") {
				return 1000999, 1000999, true
			}
			return 1001000, 1001000, true
		},
		StatMode: func(string) (fs.FileMode, error) { return 0o640, nil },
	}

	rep, err := diag.Run(t.Context(), "shop")
	if err != nil {
		t.Fatalf("diagnose Run: %v", err)
	}
	if !rep.OK {
		t.Fatalf("expected healthy diagnose report (including addon-only redis-data volume), got %+v", rep)
	}
	if rep.Egress == nil || rep.Egress.NFTRejectStatus != "unavailable (requires root)" {
		t.Fatalf("expected unprivileged nft counter degrade, got %+v", rep.Egress)
	}
	if len(rep.Volumes) != 2 {
		t.Fatalf("expected 2 volumes (redis-data + uploads), got %+v", rep.Volumes)
	}
	for _, v := range rep.Volumes {
		if v.Name == "redis-data" && (v.ActualOwner != "999:999" || v.ExpectedOwner != "999:999") {
			t.Errorf("redis-data owner = actual:%q expected:%q, want 999:999 / 999:999", v.ActualOwner, v.ExpectedOwner)
		}
		if v.Name == "uploads" && (v.ActualOwner != "1000:1000" || v.ExpectedOwner != "1000:1000") {
			t.Errorf("uploads owner = actual:%q expected:%q, want 1000:1000 / 1000:1000", v.ActualOwner, v.ExpectedOwner)
		}
	}
	if len(rep.Traefik.Routers) != 1 || rep.Traefik.Routers[0].ContainerPort != 3000 || !strings.Contains(rep.Traefik.Message, "app-shop_0@file (shop.example.com -> :3000)") {
		t.Fatalf("expected router context in Traefik hop, got routers=%+v msg=%q", rep.Traefik.Routers, rep.Traefik.Message)
	}

	// Simulate mismatched volume ownership (1000000 instead of 1001000 on uploads) -> must fail with exact :uid=1000,gid=1000 hint.
	diag.StatOwner = func(p string) (uint32, uint32, bool) {
		if strings.HasSuffix(p, "redis-data") {
			return 1000999, 1000999, true
		}
		return 1000000, 1000000, true
	}
	repBad, err := diag.Run(t.Context(), "shop")
	if err != nil {
		t.Fatal(err)
	}
	foundMismatch := false
	for _, v := range repBad.Volumes {
		if v.Name == "uploads" && !v.OK && v.ActualOwner == "0:0" && v.ExpectedOwner == "1000:1000" && strings.Contains(v.Hint, "uploads:/app/uploads:uid=0,gid=0") && strings.Contains(v.Hint, "re-chown to 1000:1000") {
			foundMismatch = true
		}
	}
	if repBad.OK || !foundMismatch {
		t.Fatalf("expected volume ownership mismatch hint on uploads, got %+v", repBad.Volumes)
	}
}
func TestDiagnoseNetworkDriftAndFailedPurgingStates(t *testing.T) {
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

	// 1. Running app with app_netdrift_net.network on disk, active service, but podman network missing!
	runner := &diagFakeRunner{
		results: map[string]backend.Result{
			"systemctl --user show --property=Id,LoadState,ActiveState,SubState,Result,ExecMainStatus,NRestarts,MemoryCurrent app_netdrift_net-network.service app_netdrift_web-blue.service": {
				Stdout: "Id=app_netdrift_net-network.service\nLoadState=loaded\nActiveState=active\nSubState=exited\nResult=success\nExecMainStatus=0\nNRestarts=0\nMemoryCurrent=[not set]\n\nId=app_netdrift_web-blue.service\nLoadState=loaded\nActiveState=active\nSubState=running\nResult=success\nExecMainStatus=0\nNRestarts=0\nMemoryCurrent=1024\n",
			},
		},
		errs: map[string]error{
			"podman network exists app_netdrift_net": errors.New("exit status 1: no such network"),
		},
	}
	b := backend.NewRootless(backend.RootlessConfig{RuntimeUID: 1001, HomeDir: homeDir, Runner: runner})
	if err := store.WithEnsuredApp("netdrift", b.UIDOffsetForApp, func(tx *state.AppTx) error {
		meta := tx.Meta()
		meta.ActiveSlot = state.SlotBlue
		meta.ActiveImage = "localhost/sublet-netdrift:v1"
		_ = meta.Apply(state.EventDeployOK)
		return tx.SaveMeta(meta)
	}); err != nil {
		t.Fatal(err)
	}
	if err := quadlet.WriteTargetUnits(b.Systemd(), "netdrift", map[string]string{
		"app_netdrift_net.network":        "[Network]\nNetworkName=app_netdrift_net\n",
		"app_netdrift_web-blue.container": "[Container]\nImage=localhost/sublet-netdrift:v1\n",
	}); err != nil {
		t.Fatal(err)
	}
	if err := tw.WriteApp(traefik.RouteConfig{
		App: "netdrift", Slot: state.SlotBlue, Routes: []traefik.Route{{Domains: []string{"n.example.com"}, UpstreamPort: 18002}}, TLS: true,
	}); err != nil {
		t.Fatal(err)
	}

	diag := &diagnose.Diagnoser{
		Store: store, Traefik: tw, Telemetry: tel, Backend: b, Runner: runner,
		HTTPClient: &http.Client{Transport: rtFunc(func(_ *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("ok")), Header: make(http.Header)}, nil
		})},
	}
	rep, err := diag.Run(t.Context(), "netdrift")
	if err != nil {
		t.Fatalf("diagnose netdrift: %v", err)
	}
	if rep.OK {
		t.Fatalf("expected diagnose to fail on missing Podman network drift, got %+v", rep)
	}
	foundNetDrift := false
	for _, u := range rep.Units {
		if u.Unit == "app_netdrift_net-network.service" && !u.OK && u.ActiveState == "missing-podman-network" && u.SubState == "drifted" {
			foundNetDrift = true
		}
	}
	if !foundNetDrift {
		t.Fatalf("expected network drift unit failure in diagnose report, got %+v", rep.Units)
	}

	// 2. StatusFailed & StatusPurging skip loopback probe and reject dangling Traefik routes.
	for _, tc := range []struct {
		name  string
		event state.LifecycleEvent
	}{
		{name: "failedapp", event: state.EventRecreateFailNoRollback},
		{name: "purgeapp", event: state.EventPurgeBegin},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := store.WithEnsuredApp(tc.name, b.UIDOffsetForApp, func(tx *state.AppTx) error {
				meta := tx.Meta()
				meta.ActiveSlot = state.SlotBlue
				meta.ActiveImage = "localhost/sublet-" + tc.name + ":v1"
				_ = meta.Apply(state.EventDeployOK)
				_ = meta.Apply(tc.event)
				return tx.SaveMeta(meta)
			}); err != nil {
				t.Fatal(err)
			}
			// Clean (no Traefik route) -> loopback & traefik hops both OK.
			repClean, err := diag.Run(t.Context(), tc.name)
			if err != nil {
				t.Fatal(err)
			}
			if len(repClean.Loopback) == 0 || !repClean.Loopback[0].OK || !repClean.Traefik.OK {
				t.Fatalf("expected clean %s loopback & traefik OK, got loopback=%+v traefik=%+v", tc.name, repClean.Loopback, repClean.Traefik)
			}
			// Dangling Traefik route -> Traefik hop fails!
			if err := tw.WriteApp(traefik.RouteConfig{
				App: tc.name, Slot: state.SlotBlue, Routes: []traefik.Route{{Domains: []string{tc.name + ".example.com"}, UpstreamPort: 18004}}, TLS: true,
			}); err != nil {
				t.Fatal(err)
			}
			repDirty, err := diag.Run(t.Context(), tc.name)
			if err != nil {
				t.Fatal(err)
			}
			if repDirty.Traefik.OK {
				t.Fatalf("expected %s with dangling Traefik route to fail Traefik hop, got %+v", tc.name, repDirty.Traefik)
			}
		})
	}
}

func TestAttributeKernelRejectLine(t *testing.T) {
	// subUIDStart=1000000, uidOffset=1 -> app slice [1000000, 1065536).
	scope, matched := diagnose.AttributeKernelRejectLine(
		"kernel: sublet-egress-drop: IN= OUT=eth0 SRC=10.0.0.2 DST=169.254.1.2 UID=1001000 GID=1001000",
		1000000, 1,
	)
	if scope != "app" || !matched {
		t.Fatalf("in-slice UID got (%q, %v), want (app, true)", scope, matched)
	}

	// Out-of-slice UID belongs to another app/user -> labeled host-wide, never attributed to this app.
	scope, matched = diagnose.AttributeKernelRejectLine(
		"kernel: sublet-egress-drop: IN= OUT=eth0 SRC=10.0.0.2 DST=169.254.1.2 UID=1065536 GID=1065536",
		1000000, 1,
	)
	if scope != "host-wide" || !matched {
		t.Fatalf("out-of-slice UID got (%q, %v), want (host-wide, true)", scope, matched)
	}

	// Missing UID= -> labeled host-wide, never attributed to app.
	scope, matched = diagnose.AttributeKernelRejectLine(
		"kernel: sublet-egress-drop: IN= OUT=eth0 SRC=10.0.0.2 DST=169.254.1.2",
		1000000, 1,
	)
	if scope != "host-wide" || !matched {
		t.Fatalf("missing UID got (%q, %v), want (host-wide, true)", scope, matched)
	}
}

func TestDiagnoseLoopbackRedirectPolicy(t *testing.T) {
	baseDir := t.TempDir()
	store, err := state.Open(baseDir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	store.PortAvailable = func(int) bool { return true }
	store.SubIDProvider = func() (int, int, bool) { return 1000000, 1000000, true }

	for _, tc := range []struct {
		name     string
		app      string
		manifest string
		wantOK   bool
		wantMsg  string
	}{
		{
			name:     "default allows 302",
			app:      "redir-ok",
			manifest: "app = \"redir-ok\"\n[[routes]]\nport = 8080\ndomains = [\"redir-ok.example.com\"]\n",
			wantOK:   true,
			wantMsg:  "HTTP 302",
		},
		{
			name:     "strict rejects 302 with Location hint",
			app:      "redir-strict",
			manifest: "app = \"redir-strict\"\n[[routes]]\nport = 8080\ndomains = [\"redir-strict.example.com\"]\n[web]\nhealthcheck_allow_redirect = false\n",
			wantOK:   false,
			wantMsg:  "GET / returned 302 -> /login; set [web] healthcheck or remove healthcheck_allow_redirect = false",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := backend.NewRootless(backend.RootlessConfig{RuntimeUID: 1001, HomeDir: t.TempDir()})
			if err := store.WithEnsuredAppPorts(tc.app, b.UIDOffsetForApp, []int{8080}, func(tx *state.AppTx) error {
				meta := tx.Meta()
				meta.Status = state.StatusRunning
				meta.ActiveSlot = state.SlotBlue
				meta.ActiveImage = "localhost/sublet-" + tc.app + ":v1"
				snap, err := tx.StageRelease(state.ReleaseSnapshot{Image: meta.ActiveImage}, []byte(tc.manifest))
				if err != nil {
					return err
				}
				meta.RecordRelease(snap.ID, 5)
				return tx.SaveMeta(meta)
			}); err != nil {
				t.Fatal(err)
			}
			d := &diagnose.Diagnoser{
				Store:   store,
				Backend: b,
				Runner:  &diagFakeRunner{},
				HTTPClient: &http.Client{
					Transport: rtFunc(func(_ *http.Request) (*http.Response, error) {
						return &http.Response{
							StatusCode: http.StatusFound,
							Header:     http.Header{"Location": []string{"/login"}},
							Body:       io.NopCloser(strings.NewReader("")),
						}, nil
					}),
				},
			}
			rep, err := d.Run(t.Context(), tc.app)
			if err != nil {
				t.Fatalf("Diagnoser.Run failed: %v", err)
			}
			if len(rep.Loopback) != 1 || rep.Loopback[0].OK != tc.wantOK {
				t.Fatalf("Loopback = %+v, want OK=%v", rep.Loopback, tc.wantOK)
			}
			if rep.Loopback[0].StatusCode != http.StatusFound {
				t.Fatalf("Loopback[0].StatusCode = %d, want 302", rep.Loopback[0].StatusCode)
			}
			if !strings.Contains(rep.Loopback[0].Message, tc.wantMsg) {
				t.Fatalf("Loopback[0].Message = %q, want substring %q", rep.Loopback[0].Message, tc.wantMsg)
			}
		})
	}
}

func TestDiagnoseActivePortsFromActiveRelease(t *testing.T) {
	baseDir := t.TempDir()
	store, err := state.Open(baseDir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	store.PortAvailable = func(int) bool { return true }
	store.SubIDProvider = func() (int, int, bool) { return 1000000, 1000000, true }
	b := backend.NewRootless(backend.RootlessConfig{RuntimeUID: 1001, HomeDir: t.TempDir()})

	makeDiagnoser := func() *diagnose.Diagnoser {
		return &diagnose.Diagnoser{
			Store:   store,
			Backend: b,
			Runner:  &diagFakeRunner{},
			HTTPClient: &http.Client{
				Transport: rtFunc(func(_ *http.Request) (*http.Response, error) {
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("ok"))}, nil
				}),
			},
			TCPProbeFunc: func(_ context.Context, _ int) (int64, error) { return 1, nil },
		}
	}

	t.Run("omits_unreferenced_reservation_keeps_unrouted_healthcheck_port", func(t *testing.T) {
		manifestRaw := []byte("app = \"multi-diag\"\n[[routes]]\nport = 8080\ndomains = [\"multi-diag.example.com\"]\n[web]\nhealthcheck = \"/healthz\"\nhealthcheck_port = 9000\n[telemetry]\nmetrics_path = \"/metrics\"\nmetrics_port = 9000\n")
		if err := store.WithEnsuredAppPorts("multi-diag", b.UIDOffsetForApp, []int{8080, 9000, 9999}, func(tx *state.AppTx) error {
			meta := tx.Meta()
			meta.Status = state.StatusRunning
			meta.ActiveSlot = state.SlotBlue
			meta.ActiveImage = "localhost/sublet-multi-diag:v1"
			snap, err := tx.StageRelease(state.ReleaseSnapshot{Image: meta.ActiveImage}, manifestRaw)
			if err != nil {
				return err
			}
			meta.RecordRelease(snap.ID, 5)
			return tx.SaveMeta(meta)
		}); err != nil {
			t.Fatal(err)
		}
		rep, err := makeDiagnoser().Run(t.Context(), "multi-diag")
		if err != nil {
			t.Fatalf("Diagnoser.Run: %v", err)
		}
		if len(rep.State.ActivePorts) != 2 || rep.State.ActivePorts[8080] == 0 || rep.State.ActivePorts[9000] == 0 {
			t.Fatalf("State.ActivePorts = %+v, want 8080 and 9000 only", rep.State.ActivePorts)
		}
		if _, leaked := rep.State.ActivePorts[9999]; leaked {
			t.Fatalf("State.ActivePorts leaked unreferenced reservation 9999: %+v", rep.State.ActivePorts)
		}
		rolesByPort := map[int][]string{}
		for _, lb := range rep.Loopback {
			rolesByPort[lb.ContainerPort] = lb.Roles
		}
		if strings.Join(rolesByPort[8080], ",") != "route" {
			t.Fatalf("port 8080 roles = %v, want [route]", rolesByPort[8080])
		}
		if strings.Join(rolesByPort[9000], ",") != "healthcheck,metrics" {
			t.Fatalf("port 9000 roles = %v, want [healthcheck metrics]", rolesByPort[9000])
		}
	})

	t.Run("no_active_release_reports_no_active_ports", func(t *testing.T) {
		if err := store.WithEnsuredAppPorts("norel", b.UIDOffsetForApp, []int{8080}, func(tx *state.AppTx) error {
			meta := tx.Meta()
			meta.Status = state.StatusFailed
			meta.ActiveSlot = state.SlotBlue
			return tx.SaveMeta(meta)
		}); err != nil {
			t.Fatal(err)
		}
		rep, err := makeDiagnoser().Run(t.Context(), "norel")
		if err != nil {
			t.Fatalf("Diagnoser.Run: %v", err)
		}
		if len(rep.State.ActivePorts) != 0 {
			t.Fatalf("State.ActivePorts = %+v, want empty when ActiveReleaseID is empty", rep.State.ActivePorts)
		}
	})

	t.Run("invalid_manifest_reports_no_active_ports", func(t *testing.T) {
		manifestRaw := []byte("app = \"badman\"\n[[routes]]\nport = 8080\ndomains = [\"badman.example.com\"]\n")
		var badRelID string
		if err := store.WithEnsuredAppPorts("badman", b.UIDOffsetForApp, []int{8080}, func(tx *state.AppTx) error {
			meta := tx.Meta()
			meta.Status = state.StatusRunning
			meta.ActiveSlot = state.SlotBlue
			meta.ActiveImage = "localhost/sublet-badman:v1"
			snap, err := tx.StageRelease(state.ReleaseSnapshot{Image: meta.ActiveImage}, manifestRaw)
			if err != nil {
				return err
			}
			badRelID = snap.ID
			meta.RecordRelease(snap.ID, 5)
			return tx.SaveMeta(meta)
		}); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(baseDir, "apps", "badman", "releases", badRelID, "sublet.toml"), []byte("invalid [[["), 0o600); err != nil {
			t.Fatal(err)
		}
		rep, err := makeDiagnoser().Run(t.Context(), "badman")
		if err != nil {
			t.Fatalf("Diagnoser.Run: %v", err)
		}
		if rep.ManifestCheck.OK {
			t.Fatal("expected ManifestCheck.OK=false for invalid manifest")
		}
		if len(rep.State.ActivePorts) != 0 {
			t.Fatalf("State.ActivePorts = %+v, want empty on invalid manifest", rep.State.ActivePorts)
		}
	})

	t.Run("missing_required_allocation_preserves_loopback_failure", func(t *testing.T) {
		manifestRaw := []byte("app = \"missport\"\n[[routes]]\nport = 8080\ndomains = [\"missport.example.com\"]\n[web]\nhealthcheck = \"/healthz\"\nhealthcheck_port = 9000\n")
		if err := store.WithEnsuredAppPorts("missport", b.UIDOffsetForApp, []int{8080}, func(tx *state.AppTx) error {
			meta := tx.Meta()
			meta.Status = state.StatusRunning
			meta.ActiveSlot = state.SlotBlue
			meta.ActiveImage = "localhost/sublet-missport:v1"
			snap, err := tx.StageRelease(state.ReleaseSnapshot{Image: meta.ActiveImage}, manifestRaw)
			if err != nil {
				return err
			}
			meta.RecordRelease(snap.ID, 5)
			return tx.SaveMeta(meta)
		}); err != nil {
			t.Fatal(err)
		}
		rep, err := makeDiagnoser().Run(t.Context(), "missport")
		if err != nil {
			t.Fatalf("Diagnoser.Run: %v", err)
		}
		if len(rep.State.ActivePorts) != 0 {
			t.Fatalf("State.ActivePorts = %+v, want empty when required allocation is missing", rep.State.ActivePorts)
		}
		var sawMissing bool
		for _, lb := range rep.Loopback {
			if lb.ContainerPort == 9000 && !lb.OK && strings.Contains(lb.Message, "missing allocated loopback port") {
				sawMissing = true
			}
		}
		if !sawMissing {
			t.Fatalf("expected loopback missing-port failure for 9000, got %+v", rep.Loopback)
		}
	})
}
