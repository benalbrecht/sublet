package quadlet

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/egress"
	"github.com/benalbrecht/sublet/internal/manifest"
	"github.com/benalbrecht/sublet/internal/state"
)

func assertContainerSecurityDirectives(t *testing.T, unitName, content string, uidOffset int, allowPublishPort bool) {
	t.Helper()
	wantUID := fmt.Sprintf("UIDMap=0:%d:65536", uidOffset)
	wantGID := fmt.Sprintf("GIDMap=0:%d:65536", uidOffset)
	var hasUID, hasGID, hasNoNewPriv bool
	for line := range strings.SplitSeq(content, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case line == wantUID:
			hasUID = true
		case line == wantGID:
			hasGID = true
		case line == "NoNewPrivileges=true":
			hasNoNewPriv = true
		case line == "Network=host" || strings.HasPrefix(line, "Network=host:"):
			t.Errorf("%s: forbidden host networking directive %q", unitName, line)
		case strings.EqualFold(line, "Privileged=true") || line == "SecurityLabelDisable=true":
			t.Errorf("%s: forbidden privileged directive %q", unitName, line)
		case strings.HasPrefix(line, "PublishPort="):
			if !allowPublishPort {
				t.Errorf("%s: non-web unit must not publish ports (%q)", unitName, line)
			} else if !strings.HasPrefix(line, "PublishPort=127.0.0.1:") {
				t.Errorf("%s: PublishPort must bind loopback 127.0.0.1 only, got %q", unitName, line)
			}
		}
	}
	if !hasUID {
		t.Errorf("%s: missing %q:\n%s", unitName, wantUID, content)
	}
	if !hasGID {
		t.Errorf("%s: missing %q:\n%s", unitName, wantGID, content)
	}
	if !hasNoNewPriv {
		t.Errorf("%s: missing NoNewPrivileges=true:\n%s", unitName, content)
	}
}

func TestParseUnitFileAndPrefixDisjointness(t *testing.T) {
	// Prefix-overlapping apps ("api" vs "api-v2") and hyphenated service names never collide.
	if !BelongsToApp("app_api_web-blue.container", "api") {
		t.Fatal("expected app_api_web-blue.container to belong to api")
	}
	if BelongsToApp("app_api-v2_web-blue.container", "api") {
		t.Fatal("api-v2 unit must NEVER match api")
	}
	if BelongsToApp("app_api-v2_net.network", "api") {
		t.Fatal("api-v2 network must NEVER match api")
	}
	// Previously colliding pair: app "a" + worker "b-web-blue" vs app "a-worker-b" + web "blue".
	u1 := WorkerUnitFile("a", "b-web-blue")
	u2 := WebUnitFile("a-worker-b", state.SlotBlue)
	if u1 == u2 {
		t.Fatalf("literal filename collision: %q == %q", u1, u2)
	}
	if BelongsToApp(u1, "a-worker-b") || BelongsToApp(u2, "a") {
		t.Fatalf("cross-app ownership confusion between %q and %q", u1, u2)
	}

	if svc, isTimer, ok := SystemdUnitFromFile(CronTimerName("api", "nightly")); !ok || !isTimer || svc != "app_api_cron-nightly.timer" {
		t.Fatalf("SystemdUnitFromFile timer = (%q, %v, %v)", svc, isTimer, ok)
	}
	if svc, isTimer, ok := SystemdUnitFromFile(NetworkUnitFile("api")); !ok || isTimer || svc != "app_api_net-network.service" {
		t.Fatalf("SystemdUnitFromFile network = (%q, %v, %v)", svc, isTimer, ok)
	}
	for _, bad := range []string{"", "../evil.container", "app-old-web-blue.container", "app_api_web-yellow.container", "app_api_bogus.container"} {
		if _, ok := ParseUnitFile(bad); ok {
			t.Errorf("ParseUnitFile(%q) unexpectedly succeeded", bad)
		}
	}
}

func TestRenderSingleAndMultiContainer(t *testing.T) {
	b := backend.NewRootless(backend.RootlessConfig{RuntimeUID: 1001, HomeDir: "/home/sublet-runtime"})

	// 1. Single-container app uses pasta:--no-map-gw and renders no .network unit.
	singleManifest, err := manifest.Parse([]byte(`
app = "solo"
domains = ["solo.example.com"]
[env]
GREETING = "hello world 100%"
QUOTED = "a\"b\\c"
[web]
port = 8080
command = "/app/server --port 8080"
`))
	if err != nil {
		t.Fatal(err)
	}
	singleMeta := &state.Meta{App: "solo", ID: 1, UIDOffset: 1, PortA: 18002, PortB: 18003, ActiveSlot: state.SlotBlue}
	singleUnits, err := RenderApp(RenderOptions{
		Manifest: singleManifest,
		Meta:     singleMeta,
		Backend:  b,
		Image:    "localhost/sublet-solo:v1",
		Slot:     state.SlotBlue,
		HostPort: 18002,
	})
	if err != nil {
		t.Fatalf("single RenderApp failed: %v", err)
	}
	if len(singleUnits) != 1 {
		t.Fatalf("expected 1 unit for single-container app, got %v", singleUnits)
	}
	soloWeb := singleUnits[WebUnitFile("solo", state.SlotBlue)]
	for _, needle := range []string{
		"Network=pasta:--no-map-gw",
		`Environment="GREETING=hello world 100%%"`,
		`Environment="QUOTED=a\"b\\c"`,
		"Environment=PORT=8080",
		"Exec=/app/server --port 8080",
	} {
		if !strings.Contains(soloWeb, needle) {
			t.Errorf("single-container web unit missing %q:\n%s", needle, soloWeb)
		}
	}
	if strings.Contains(soloWeb, "Entrypoint=") {
		t.Errorf("command-only web unit must not emit Entrypoint=:\n%s", soloWeb)
	}
	assertContainerSecurityDirectives(t, WebUnitFile("solo", state.SlotBlue), soloWeb, singleMeta.UIDOffset, true)

	// 2. Multi-container app renders network (with explicit NetworkName=), web, addon, worker, cron.
	meta := &state.Meta{
		App:           "api",
		ID:            2,
		UIDOffset:     65537,
		PortA:         18004,
		PortB:         18005,
		ActiveSlot:    state.SlotBlue,
		ActiveSecrets: map[string]string{"DB_PASS": "api_DB_PASS_deadbeef"},
	}
	m, err := manifest.Parse([]byte(`
app = "api"
domains = ["api.example.com"]
[env]
NODE_ENV = "production"
[resources]
memory = "1G"
cpu = "200%"
[web]
port = 3000
volumes = ["uploads:/app/uploads"]
[workers.default]
command = ["/app", "worker", "--concurrency=4"]
[cron.cleanup]
on_calendar = "*-*-* 03:00:00"
command = "npm run cleanup"
[addons.redis]
image = "docker.io/library/redis:7-alpine"
`))
	if err != nil {
		t.Fatal(err)
	}

	opts := RenderOptions{
		Manifest:   m,
		Meta:       meta,
		Backend:    b,
		Image:      "localhost/sublet-api:abc1234",
		LocalImage: true,
		Slot:       state.SlotGreen,
		HostPort:   meta.PortB,
		VolumeDir:  "/var/lib/sublet/apps/api/volumes",
		LogDir:     "/var/lib/sublet/telemetry/apps/api",
	}
	units, err := RenderApp(opts)
	if err != nil {
		t.Fatalf("RenderApp failed: %v", err)
	}

	if gotFiles := LogFiles(m, state.SlotGreen); !slices.Equal(gotFiles, []string{
		"web-green.log", "addon-redis.log", "worker-default.log", "cron-cleanup.log",
	}) {
		t.Fatalf("unexpected LogFiles: %v", gotFiles)
	}

	for _, wantFile := range []string{
		"app_api_net.network",
		"app_api_web-green.container",
		"app_api_addon-redis.container",
		"app_api_worker-default.container",
		"app_api_cron-cleanup.container",
		"app_api_cron-cleanup.timer",
	} {
		if _, ok := units[wantFile]; !ok {
			t.Fatalf("missing expected unit %q", wantFile)
		}
	}

	web := units["app_api_web-green.container"]
	for _, needle := range []string{
		"Image=localhost/sublet-api:abc1234",
		"Pull=never",
		"UIDMap=0:65537:65536",
		"Network=app_api_net.network",
		"PublishPort=127.0.0.1:18005:3000",
		"LogDriver=k8s-file",
		"LogOpt=path=/var/lib/sublet/telemetry/apps/api/web-green.log",
		"LogOpt=max-size=10mb",
		"RestartSec=1s",
		"UMask=0027",
		"NoNewPrivileges=true",
		"Environment=NODE_ENV=production",
		"Secret=api_DB_PASS_deadbeef,type=env,target=DB_PASS",
		"Volume=/var/lib/sublet/apps/api/volumes/uploads:/app/uploads",
		"Requires=sublet-dns-heal.service sublet-reconcile@api.service",
		"Wants=app_api_addon-redis.service",
		"After=network-online.target sublet-dns-heal.service sublet-reconcile@api.service app_api_addon-redis.service",
		"MemoryMax=1G",
		"CPUQuota=200%",
		"WantedBy=default.target",
	} {
		if !strings.Contains(web, needle) {
			t.Errorf("web unit missing %q:\n%s", needle, web)
		}
	}
	if strings.Contains(web, "worker-default") {
		t.Errorf("web unit must not couple to worker via Wants=:\n%s", web)
	}
	wk := units["app_api_worker-default.container"]
	if strings.Contains(wk, "PartOf=") {
		t.Errorf("worker unit must not couple to web via PartOf=:\n%s", wk)
	}
	for _, needle := range []string{
		"Requires=sublet-dns-heal.service sublet-reconcile@api.service",
		"Wants=app_api_addon-redis.service",
		"After=network-online.target sublet-dns-heal.service sublet-reconcile@api.service app_api_addon-redis.service",
		"[Install]",
		"WantedBy=default.target",
	} {
		if !strings.Contains(wk, needle) {
			t.Errorf("worker unit missing %q:\n%s", needle, wk)
		}
	}
	cronSvc := units["app_api_cron-cleanup.container"]
	for _, needle := range []string{
		"Requires=sublet-dns-heal.service sublet-reconcile@api.service",
		"After=network-online.target sublet-dns-heal.service sublet-reconcile@api.service app_api_addon-redis.service",
	} {
		if !strings.Contains(cronSvc, needle) {
			t.Errorf("cron service unit missing %q:\n%s", needle, cronSvc)
		}
	}
	cronTimer := units["app_api_cron-cleanup.timer"]
	if strings.Contains(cronTimer, "sublet-dns-heal.service") || strings.Contains(cronTimer, "sublet-reconcile@") {
		t.Errorf("cron timer unit must not order against user services (avoid timers.target ordering cycle):\n%s", cronTimer)
	}

	netUnit := units["app_api_net.network"]
	if !strings.Contains(netUnit, "NetworkName=app_api_net") || !strings.Contains(netUnit, "Options=isolate=strict") {
		t.Errorf("network unit missing NetworkName or isolate=strict:\n%s", netUnit)
	}
	if !strings.Contains(units["app_api_addon-redis.container"], "MemoryMax=1G") {
		t.Errorf("addon unit missing resource limits:\n%s", units["app_api_addon-redis.container"])
	}
	for name, content := range units {
		if strings.HasSuffix(name, ".container") {
			assertContainerSecurityDirectives(t, name, content, meta.UIDOffset, strings.Contains(name, "_web-"))
		}
	}

	// Verify SyncUnits preserves draining blue slot AND never touches prefix-overlapping "api-v2".
	unitDir := t.TempDir()
	_ = os.WriteFile(filepath.Join(unitDir, "app_api_web-blue.container"), []byte("old-blue"), 0o644)
	_ = os.WriteFile(filepath.Join(unitDir, "app_api_worker-old.container"), []byte("stale"), 0o644)
	_ = os.WriteFile(filepath.Join(unitDir, "app_api-v2_web-blue.container"), []byte("sibling"), 0o644)

	removed, err := syncUnits(unitDir, "api", units, map[string]struct{}{
		"app_api_web-blue.container": {},
	})
	if err != nil {
		t.Fatalf("syncUnits failed: %v", err)
	}
	if !slices.Equal(removed, []string{"app_api_worker-old.container"}) {
		t.Fatalf("unexpected removed units: %v", removed)
	}
	if _, err := os.Stat(filepath.Join(unitDir, "app_api_web-blue.container")); err != nil {
		t.Fatal("preserved blue slot unit should still exist")
	}
	if _, err := os.Stat(filepath.Join(unitDir, "app_api-v2_web-blue.container")); err != nil {
		t.Fatal("prefix-overlapping sibling app api-v2 unit was deleted!")
	}

	// Verify readUnit, listAppUnits, and removeUnit.
	if raw, err := readUnit(unitDir, "app_api_web-blue.container"); err != nil || string(raw) != "old-blue" {
		t.Fatalf("readUnit = (%q, %v)", raw, err)
	}
	if listed, err := listAppUnits(unitDir, "api-v2"); err != nil || !slices.Equal(listed, []string{"app_api-v2_web-blue.container"}) {
		t.Fatalf("listAppUnits(api-v2) = (%v, %v)", listed, err)
	}
	if err := removeUnit(unitDir, "app_api_web-blue.container"); err != nil {
		t.Fatalf("removeUnit failed: %v", err)
	}
	if err := removeUnit(unitDir, "app_api_web-blue.container"); err != nil {
		t.Fatalf("idempotent removeUnit failed: %v", err)
	}
	if err := removeUnit(unitDir, "../escape.container"); err == nil {
		t.Fatal("expected removeUnit to reject invalid filename")
	}

	// Verify SyncTargetUnits / ListTargetUnits split .timer units into SystemdDir and Quadlets into UnitDir.
	qDir := filepath.Join(t.TempDir(), "containers", "systemd")
	sDir := filepath.Join(t.TempDir(), "systemd", "user")
	sdTarget := backend.SystemdTarget{UserMode: true, UnitDir: qDir, SystemdDir: sDir}
	if _, err := SyncTargetUnits(sdTarget, "api", units, nil); err != nil {
		t.Fatalf("SyncTargetUnits failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(sDir, "app_api_cron-cleanup.timer")); err != nil {
		t.Fatalf("expected .timer unit in SystemdDir: %v", err)
	}
	if _, err := os.Stat(filepath.Join(qDir, "app_api_cron-cleanup.timer")); !os.IsNotExist(err) {
		t.Fatalf(".timer unit must NOT be placed in Quadlet UnitDir, stat err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(qDir, "app_api_cron-cleanup.container")); err != nil {
		t.Fatalf("expected .container unit in Quadlet UnitDir: %v", err)
	}
	allListed, err := ListTargetUnits(sdTarget, "api")
	if err != nil || !slices.Contains(allListed, "app_api_cron-cleanup.timer") || !slices.Contains(allListed, "app_api_web-green.container") {
		t.Fatalf("ListTargetUnits = (%v, %v)", allListed, err)
	}
}

func TestSystemdWriterRejectsTrailingBackslash(t *testing.T) {
	b := backend.NewRootless(backend.RootlessConfig{RuntimeUID: 1001, HomeDir: "/home/sublet-runtime"})
	m, err := manifest.Parse([]byte("app = \"ok\"\ndomains = [\"ok.example.com\"]\n[web]\nport = 3000\n[cron.tick]\non_calendar = \"daily \\\\\"\ncommand = \"tick\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = RenderApp(RenderOptions{
		Manifest: m,
		Meta:     &state.Meta{App: "ok", UIDOffset: 1},
		Backend:  b,
		Image:    "localhost/sublet-ok:v1",
		Slot:     state.SlotBlue,
		HostPort: 18002,
	})
	if err == nil || !strings.Contains(err.Error(), "backslash") {
		t.Fatalf("expected trailing backslash rejection, got %v", err)
	}
}

func TestRenderEgressSidecar(t *testing.T) {
	b := backend.NewRootless(backend.RootlessConfig{RuntimeUID: 1001, HomeDir: "/home/sublet-runtime"})
	m, err := manifest.Parse([]byte("app = \"sso-app\"\ndomains = [\"sso.example.com\"]\n[web]\nport = 3000\n"))
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := egress.ParseConfig([]byte(`
[services.keycloak]
target = "127.0.0.1:17443"
sni = ["auth.example.com"]
alias = "auth.example.com"
port = 443
allow_apps = ["sso-app"]

[services.shared-pg]
target = "192.168.10.20:5432"
alias = "shared-pg"
port = 5432
allow_apps = ["sso-app"]
`))
	if err != nil {
		t.Fatal(err)
	}
	spec := cfg.SpecForApp("sso-app")
	units, err := RenderApp(RenderOptions{
		Manifest:   m,
		Meta:       &state.Meta{App: "sso-app", UIDOffset: 65537},
		Backend:    b,
		Image:      "localhost/sublet-sso-app:v1",
		LocalImage: true,
		Slot:       state.SlotBlue,
		HostPort:   18004,
		EgressSpec: spec,
	})
	if err != nil {
		t.Fatalf("RenderApp with egress failed: %v", err)
	}
	if _, ok := units[NetworkUnitFile("sso-app")]; !ok {
		t.Fatal("expected single-container app with egress to get isolated Podman network unit")
	}
	egUnit, ok := units[EgressUnitFile("sso-app")]
	if !ok {
		t.Fatal("expected egress sidecar unit")
	}
	for _, want := range []string{
		"Rootfs=/usr/lib/sublet/egress-rootfs",
		"ReadOnly=true",
		"NoNewPrivileges=true",
		"DropCapability=ALL",
		"AddCapability=NET_BIND_SERVICE",
		"UIDMap=0:65537:65536",
		"Network=app_sso-app_net.network",
		"NetworkAlias=auth.example.com",
		"NetworkAlias=shared-pg",
		"Volume=/usr/bin/sublet:/sublet:ro",
		"Volume=/run/sublet-egress/sni:/run/egress/sni:rw",
		"Volume=/run/sublet-egress/tcp-shared-pg:/run/egress/tcp-shared-pg:rw",
		`Entrypoint=["/sublet","_egress-sidecar","--route","443=/run/egress/sni/sni.sock","--route","5432=/run/egress/tcp-shared-pg/tcp.sock"]`,
		"MemoryMax=128M\n",
		"CPUQuota=50%\n",
	} {
		if !strings.Contains(egUnit, want) {
			t.Errorf("egress unit missing %q:\n%s", want, egUnit)
		}
	}
	webUnit := units[WebUnitFile("sso-app", state.SlotBlue)]
	if !strings.Contains(webUnit, "Requires=sublet-dns-heal.service sublet-reconcile@sso-app.service") ||
		!strings.Contains(webUnit, "After=network-online.target sublet-dns-heal.service sublet-reconcile@sso-app.service app_sso-app_egress.service") ||
		!strings.Contains(webUnit, "Wants=app_sso-app_egress.service") ||
		!strings.Contains(webUnit, "Network=app_sso-app_net.network") ||
		!strings.Contains(webUnit, "ExecStartPre=-/usr/bin/sublet _rejoin-net --phase pre --app sso-app --exclude %n\n") ||
		!strings.Contains(webUnit, "ExecStartPre=-/usr/bin/sublet _heal-dns\n") ||
		!strings.Contains(webUnit, "ExecStartPost=-/usr/bin/sublet _rejoin-net --phase post --app sso-app --exclude %n\n") {
		t.Errorf("web unit did not wire egress dependency/network/dns startup hooks:\n%s", webUnit)
	}
	if !strings.Contains(egUnit, "ExecStartPre=-/usr/bin/sublet _rejoin-net --phase pre --app sso-app --exclude %n\n") ||
		!strings.Contains(egUnit, "ExecStartPre=-/usr/bin/sublet _heal-dns\n") ||
		!strings.Contains(egUnit, "ExecStartPost=-/usr/bin/sublet _rejoin-net --phase post --app sso-app --exclude %n\n") {
		t.Errorf("egress unit missing bridge dns startup hooks:\n%s", egUnit)
	}
	if !BelongsToApp(EgressUnitFile("sso-app"), "sso-app") {
		t.Fatal("expected BelongsToApp true for egress unit")
	}
	if svc, isTimer, ok := SystemdUnitFromFile(EgressUnitFile("sso-app")); !ok || isTimer || svc != EgressServiceName("sso-app") {
		t.Fatalf("SystemdUnitFromFile = (%q, %v, %v)", svc, isTimer, ok)
	}

	// Verify egress alias colliding with an addon name is rejected.
	mConflict, err := manifest.Parse([]byte("app = \"sso-app\"\ndomains = [\"sso.example.com\"]\n[web]\nport = 3000\n[addons.shared-pg]\nimage = \"postgres:16\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := RenderApp(RenderOptions{
		Manifest:   mConflict,
		Meta:       &state.Meta{App: "sso-app", UIDOffset: 65537},
		Backend:    b,
		Image:      "localhost/sublet-sso-app:v1",
		LocalImage: true,
		Slot:       state.SlotBlue,
		HostPort:   18004,
		EgressSpec: spec,
	}); err == nil || !strings.Contains(err.Error(), "conflicts with addon") {
		t.Fatalf("expected addon/egress alias conflict error, got %v", err)
	}
}

func TestOmitWebAutostartAndEnableDisableAppAutostart(t *testing.T) {
	unitDir := t.TempDir()
	b := backend.NewRootless(backend.RootlessConfig{RuntimeUID: 1001, HomeDir: t.TempDir()})
	m, err := manifest.Parse([]byte(`
app = "demo"
domains = ["demo.example.com"]
[web]
port = 3000
[addons.redis]
image = "redis:7"
[workers.bg]
command = "./bg"
[cron.nightly]
schedule = "@daily"
command = "./nightly"
`))
	if err != nil {
		t.Fatal(err)
	}

	// 1. OmitWebAutostart omits [Install] on candidate web unit while keeping it on addon.
	candUnits, err := RenderCandidate(RenderOptions{
		Manifest:         m,
		Meta:             &state.Meta{App: "demo", UIDOffset: 1},
		Backend:          b,
		Image:            "localhost/sublet-demo:v1",
		LocalImage:       true,
		Slot:             state.SlotGreen,
		HostPort:         18003,
		OmitWebAutostart: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(candUnits[WebUnitFile("demo", state.SlotGreen)], "[Install]") {
		t.Fatalf("OmitWebAutostart web unit must not contain [Install]:\n%s", candUnits[WebUnitFile("demo", state.SlotGreen)])
	}
	if !strings.Contains(candUnits[AddonUnitFile("demo", "redis")], "WantedBy=default.target") {
		t.Fatalf("OmitWebAutostart must preserve [Install] on addon:\n%s", candUnits[AddonUnitFile("demo", "redis")])
	}

	// 2. Write active blue slot + orphaned green slot (no [Install]) + addon + worker + cron.
	units, err := RenderApp(RenderOptions{
		Manifest:   m,
		Meta:       &state.Meta{App: "demo", UIDOffset: 1},
		Backend:    b,
		Image:      "localhost/sublet-demo:v1",
		LocalImage: true,
		Slot:       state.SlotBlue,
		HostPort:   18002,
	})
	if err != nil {
		t.Fatal(err)
	}
	quadlets, _ := splitUnits(units)
	quadlets[WebUnitFile("demo", state.SlotGreen)] = candUnits[WebUnitFile("demo", state.SlotGreen)]
	if err := writeUnits(unitDir, "demo", quadlets); err != nil {
		t.Fatal(err)
	}

	changed, err := DisableAppAutostart(unitDir, "demo")
	if err != nil || !changed {
		t.Fatalf("DisableAppAutostart = (%v, %v), want (true, nil)", changed, err)
	}
	// Idempotent second call reports changed=false.
	changed, err = DisableAppAutostart(unitDir, "demo")
	if err != nil || changed {
		t.Fatalf("second DisableAppAutostart = (%v, %v), want (false, nil)", changed, err)
	}
	for _, f := range []string{
		WebUnitFile("demo", state.SlotBlue),
		WebUnitFile("demo", state.SlotGreen),
		AddonUnitFile("demo", "redis"),
		WorkerUnitFile("demo", "bg"),
		CronUnitFile("demo", "nightly"),
	} {
		raw, err := readUnit(unitDir, f)
		if err != nil {
			t.Fatalf("readUnit(%s): %v", f, err)
		}
		if strings.Contains(string(raw), "[Install]") || strings.Contains(string(raw), "WantedBy=") {
			t.Fatalf("%s still contains [Install] after disable:\n%s", f, raw)
		}
	}

	// 3. Re-enabling restores exact original rendered bytes for active web-blue, addon, and worker,
	// while leaving orphaned web-green and cron WITHOUT [Install].
	changed, err = EnableAppAutostart(unitDir, "demo", state.SlotBlue)
	if err != nil || !changed {
		t.Fatalf("EnableAppAutostart = (%v, %v), want (true, nil)", changed, err)
	}
	for _, f := range []string{WebUnitFile("demo", state.SlotBlue), AddonUnitFile("demo", "redis"), WorkerUnitFile("demo", "bg")} {
		raw, err := readUnit(unitDir, f)
		if err != nil {
			t.Fatalf("readUnit(%s): %v", f, err)
		}
		if string(raw) != quadlets[f] {
			t.Fatalf("%s mismatch after re-enable:\ngot:\n%s\nwant:\n%s", f, raw, quadlets[f])
		}
	}
	for _, f := range []string{WebUnitFile("demo", state.SlotGreen), CronUnitFile("demo", "nightly")} {
		raw, err := readUnit(unitDir, f)
		if err != nil {
			t.Fatalf("readUnit(%s): %v", f, err)
		}
		if strings.Contains(string(raw), "[Install]") {
			t.Fatalf("%s must NOT gain [Install] on EnableAppAutostart(blue):\n%s", f, raw)
		}
	}

	// 4. Verify ReadTargetUnit and RemoveTargetUnit route .timer to TimerDir and .container to UnitDir.
	sd := backend.SystemdTarget{
		UserMode:   true,
		UnitDir:    t.TempDir(),
		SystemdDir: t.TempDir(),
	}
	timerFile := CronTimerName("demo", "nightly")
	webFile := WebUnitFile("demo", state.SlotBlue)
	if err := WriteTargetUnits(sd, "demo", map[string]string{
		webFile:   "web-content",
		timerFile: "timer-content",
	}); err != nil {
		t.Fatalf("WriteTargetUnits: %v", err)
	}
	if got, err := ReadTargetUnit(sd, timerFile); err != nil || string(got) != "timer-content" {
		t.Fatalf("ReadTargetUnit(timer) = (%q, %v)", got, err)
	}
	if got, err := ReadTargetUnit(sd, webFile); err != nil || string(got) != "web-content" {
		t.Fatalf("ReadTargetUnit(web) = (%q, %v)", got, err)
	}
	if err := RemoveTargetUnit(sd, timerFile); err != nil {
		t.Fatalf("RemoveTargetUnit(timer): %v", err)
	}
	if _, err := ReadTargetUnit(sd, timerFile); err == nil {
		t.Fatal("expected timer removed from TimerDir")
	}
	if err := RemoveTargetUnit(sd, webFile); err != nil {
		t.Fatalf("RemoveTargetUnit(web): %v", err)
	}
	if _, err := ReadTargetUnit(sd, webFile); err == nil {
		t.Fatal("expected web removed from UnitDir")
	}
}

func TestRenderO11ySidecarAndUnitParsing(t *testing.T) {
	u, ok := ParseUnitFile("app_obs_o11y.container")
	if !ok || u.App != "obs" || u.Role != "o11y" || u.Ext != ".container" {
		t.Fatalf("ParseUnitFile(o11y.container) = (%+v, %v)", u, ok)
	}
	if unitName, isTimer, ok := SystemdUnitFromFile("app_obs_o11y.container"); !ok || isTimer || unitName != "app_obs_o11y.service" {
		t.Fatalf("SystemdUnitFromFile(o11y) = (%q, %v, %v)", unitName, isTimer, ok)
	}

	m, err := manifest.Parse([]byte(`
app = "obs"
domains = ["obs.example.com"]
[env]
OTEL_SERVICE_NAME = "custom-name"
[web]
port = 8080
[telemetry]
otlp = true
metrics_path = "/metrics"
metrics_interval = "20s"
`))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	b := backend.NewRootless(backend.RootlessConfig{RuntimeUID: 1001, HomeDir: t.TempDir()})
	meta := &state.Meta{App: "obs", ID: 1, UIDOffset: 100000, PortA: 18002, PortB: 18003, ActiveSlot: state.SlotBlue}
	units, err := RenderApp(RenderOptions{
		Manifest:      m,
		Meta:          meta,
		Backend:       b,
		Image:         "localhost/sublet-obs:v1",
		LocalImage:    true,
		Slot:          state.SlotBlue,
		HostPort:      18002,
		O11ySocketDir: "/run/sublet-o11y",
	})
	if err != nil {
		t.Fatalf("RenderApp: %v", err)
	}

	o11yUnit := units[O11yUnitFile("obs")]
	if o11yUnit == "" {
		t.Fatalf("missing %s in rendered units", O11yUnitFile("obs"))
	}
	for _, want := range []string{
		"ReadOnly=true",
		"DropCapability=ALL",
		"NetworkAlias=otel",
		"Volume=/run/sublet-o11y:/run/sublet-o11y:rw",
		`"_o11y-sidecar"`,
		`"--scrape-url","http://web:8080/metrics"`,
		`"--scrape-interval","20s"`,
		"MemoryMax=64M",
		"CPUQuota=25%",
	} {
		if !strings.Contains(o11yUnit, want) {
			t.Errorf("o11y unit missing %q:\n%s", want, o11yUnit)
		}
	}
	if strings.Contains(o11yUnit, "AddCapability=") {
		t.Errorf("o11y unit should not add any Linux capabilities:\n%s", o11yUnit)
	}

	webUnit := units[WebUnitFile("obs", state.SlotBlue)]
	for _, want := range []string{
		"Wants=app_obs_o11y.service",
		"NetworkAlias=web",
		"Environment=OTEL_EXPORTER_OTLP_ENDPOINT=http://otel:4318",
		"Environment=OTEL_EXPORTER_OTLP_PROTOCOL=http/protobuf",
		"Environment=OTEL_SERVICE_NAME=custom-name",
	} {
		if !strings.Contains(webUnit, want) {
			t.Errorf("web unit missing %q:\n%s", want, webUnit)
		}
	}

	// Verify egress alias "otel" and "web" conflicts are rejected when telemetry + metrics_path are enabled.
	for _, badAlias := range []string{"otel", "web"} {
		if _, err := RenderApp(RenderOptions{
			Manifest:   m,
			Meta:       meta,
			Backend:    b,
			Image:      "localhost/sublet-obs:v1",
			Slot:       state.SlotBlue,
			HostPort:   18002,
			EgressSpec: &egress.AppSidecarSpec{Aliases: []string{badAlias}, Routes: []egress.SidecarRoute{{Port: 443, SocketRelPath: "sni/sni.sock"}}},
		}); err == nil {
			t.Fatalf("expected egress alias %q conflict with telemetry sidecar", badAlias)
		}
	}
}

func TestRenderAppAdversarialContainerPathAddonAndCron(t *testing.T) {
	b := backend.NewRootless(backend.RootlessConfig{RuntimeUID: 1001, HomeDir: t.TempDir()})
	meta := &state.Meta{App: "adv", ID: 1, UIDOffset: 1, PortA: 18002, PortB: 18003}

	// Trailing backslash in AddonConfig.Command or CronConfig.OnCalendar must be rejected
	// by systemdWriter to prevent INI line-continuation injection.
	badAddon := &manifest.Manifest{
		App:     "adv",
		Domains: []string{"adv.example.com"},
		Web:     manifest.WebConfig{Port: 3000, Healthcheck: "/"},
		Addons: map[string]manifest.AddonConfig{
			"cache": {Image: "redis:7", Command: manifest.Command{Argv: []string{"redis-server", `\`}}},
		},
	}
	// Note: formatQuadletExec quotes `\` as `"\\"` so it cannot inject an INI line continuation;
	// verify backslash-only raw OnCalendar still rejects trailing backslash.
	if _, err := RenderApp(RenderOptions{Manifest: badAddon, Meta: meta, Backend: b, Image: "localhost/sublet-adv:v1", Slot: state.SlotBlue, HostPort: 18002}); err != nil {
		t.Fatalf("expected quoted backslash arg in addon Exec= to render safely, got: %v", err)
	}

	badCron := &manifest.Manifest{
		App:     "adv",
		Domains: []string{"adv.example.com"},
		Web:     manifest.WebConfig{Port: 3000, Healthcheck: "/"},
		Cron: map[string]manifest.CronConfig{
			"job": {OnCalendar: "*-*-* 00:00:00\\", Command: manifest.Command{Argv: []string{"echo", "ok"}}},
		},
	}
	if _, err := RenderApp(RenderOptions{Manifest: badCron, Meta: meta, Backend: b, Image: "localhost/sublet-adv:v1", Slot: state.SlotBlue, HostPort: 18002}); err == nil {
		t.Fatal("expected trailing backslash in cron OnCalendar to be rejected")
	}

	// Percent signs in AddonConfig.Command must be escaped as %% (preventing systemd specifier expansion).
	pctAddon := &manifest.Manifest{
		App:     "adv",
		Domains: []string{"adv.example.com"},
		Web:     manifest.WebConfig{Port: 3000, Healthcheck: "/"},
		Addons: map[string]manifest.AddonConfig{
			"cache": {Image: "redis:7", Command: manifest.Command{Argv: []string{"redis-server", "--appendfilename", "%H.aof"}}},
		},
	}
	units, err := RenderApp(RenderOptions{Manifest: pctAddon, Meta: meta, Backend: b, Image: "localhost/sublet-adv:v1", Slot: state.SlotBlue, HostPort: 18002})
	if err != nil {
		t.Fatalf("RenderApp with %% in addon command: %v", err)
	}
	if !strings.Contains(units[AddonUnitFile("adv", "cache")], "Exec=redis-server --appendfilename %%H.aof") {
		t.Fatalf("expected %% escaped in addon Exec=:\n%s", units[AddonUnitFile("adv", "cache")])
	}

	// Adversarial ContainerPath (volume target) with newline, colon, or trailing backslash must be rejected.
	volDir := t.TempDir()
	for _, badTarget := range []string{"/data\nExec=/bin/sh", "/data:ro", `/data\`} {
		badVol := &manifest.Manifest{
			App:     "adv",
			Domains: []string{"adv.example.com"},
			Web: manifest.WebConfig{
				Port:          3000,
				Healthcheck:   "/",
				ParsedVolumes: []manifest.VolumeMount{{Name: "data", Target: badTarget}},
			},
		}
		if _, err := RenderApp(RenderOptions{Manifest: badVol, Meta: meta, Backend: b, Image: "localhost/sublet-adv:v1", Slot: state.SlotBlue, HostPort: 18002, VolumeDir: volDir}); err == nil {
			t.Fatalf("expected adversarial volume target %q to be rejected", badTarget)
		}
	}
}

func TestRenderRejectsZeroUIDOffset(t *testing.T) {
	b := backend.NewRootless(backend.RootlessConfig{RuntimeUID: 1002, HomeDir: t.TempDir()})
	m := &manifest.Manifest{
		App:     "zero",
		Domains: []string{"zero.example.com"},
		Web:     manifest.WebConfig{Port: 3000, Healthcheck: "/"},
	}
	meta := &state.Meta{App: "zero", ID: 1, UIDOffset: 0, ActiveSlot: state.SlotBlue}
	if _, err := RenderApp(RenderOptions{Manifest: m, Meta: meta, Backend: b, Image: "localhost/sublet-zero:v1", Slot: state.SlotBlue, HostPort: 18002}); err == nil || !strings.Contains(err.Error(), "uid_offset") {
		t.Fatalf("expected RenderApp to reject UIDOffset=0, got: %v", err)
	}
}

func TestQuadletComposeEntrypointPortAndCronHooks(t *testing.T) {
	b := backend.NewRootless(backend.RootlessConfig{RuntimeUID: 1001, HomeDir: t.TempDir()})
	meta := &state.Meta{
		App:           "comp",
		ID:            1,
		UIDOffset:     1,
		PortA:         18002,
		PortB:         18003,
		ActiveSlot:    state.SlotBlue,
		ActiveSecrets: map[string]string{},
	}

	m, err := manifest.Parse([]byte(`
app = "comp"
domains = ["comp.example.com"]
[web]
port = 4000
entrypoint = ""
command = ["/app", "serve"]
[workers.bg]
entrypoint = ["/app", "ep-worker"]
command = "--fast"
[cron.tick]
schedule = "*/5 * * * *"
command = "tick --once"
`))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	units, err := RenderApp(RenderOptions{
		Manifest: m,
		Meta:     meta,
		Backend:  b,
		Image:    "localhost/sublet-comp:v1",
		Slot:     state.SlotBlue,
		HostPort: 18002,
	})
	if err != nil {
		t.Fatalf("RenderApp: %v", err)
	}

	web := units[WebUnitFile("comp", state.SlotBlue)]
	if !strings.Contains(web, "\nEntrypoint=[]\n") || !strings.Contains(web, "\nExec=/app serve\n") {
		t.Fatalf("web unit expected cleared Entrypoint=[] and Exec=:\n%s", web)
	}
	if !strings.Contains(web, "\nEnvironment=PORT=4000\n") {
		t.Fatalf("web unit missing auto-injected PORT=4000:\n%s", web)
	}

	worker := units[WorkerUnitFile("comp", "bg")]
	if !strings.Contains(worker, `Entrypoint=["/app","ep-worker"]`) || !strings.Contains(worker, "\nExec=--fast\n") {
		t.Fatalf("worker unit expected Entrypoint= and Exec=:\n%s", worker)
	}
	if strings.Contains(worker, "Environment=PORT=") {
		t.Fatalf("worker unit must not auto-inject PORT:\n%s", worker)
	}

	cron := units[CronUnitFile("comp", "tick")]
	if strings.Contains(cron, "Entrypoint=") || !strings.Contains(cron, "\nExec=tick --once\n") {
		t.Fatalf("cron unit expected Exec= only (no Entrypoint=):\n%s", cron)
	}
	for _, hook := range []string{
		"ExecStartPre=-/usr/bin/sublet _rejoin-net --phase pre --app comp --exclude %n",
		"ExecStartPre=-/usr/bin/sublet _heal-dns",
		"ExecStartPost=-/usr/bin/sublet _rejoin-net --phase post --app comp --exclude %n",
	} {
		if !strings.Contains(cron, hook) {
			t.Errorf("cron unit missing bridge DNS hook %q:\n%s", hook, cron)
		}
	}

	// Explicit PORT in [env] overrides auto-injection.
	mEnvPort, err := manifest.Parse([]byte("app = \"comp\"\ndomains = [\"comp.example.com\"]\n[env]\nPORT = \"9999\"\n[web]\nport = 4000\n"))
	if err != nil {
		t.Fatal(err)
	}
	envUnits, err := RenderApp(RenderOptions{Manifest: mEnvPort, Meta: meta, Backend: b, Image: "localhost/sublet-comp:v1", Slot: state.SlotBlue, HostPort: 18002})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(envUnits[WebUnitFile("comp", state.SlotBlue)], "Environment=PORT=9999") || strings.Contains(envUnits[WebUnitFile("comp", state.SlotBlue)], "Environment=PORT=4000") {
		t.Fatalf("explicit [env] PORT should suppress auto-injection:\n%s", envUnits[WebUnitFile("comp", state.SlotBlue)])
	}

	// Explicit PORT in ActiveSecrets suppresses Environment=PORT=.
	secMeta := *meta
	secMeta.ActiveSecrets = map[string]string{"PORT": "comp_PORT_1234567890abcdef"}
	mNoEnv, err := manifest.Parse([]byte("app = \"comp\"\ndomains = [\"comp.example.com\"]\n[web]\nport = 4000\n"))
	if err != nil {
		t.Fatal(err)
	}
	secUnits, err := RenderApp(RenderOptions{Manifest: mNoEnv, Meta: &secMeta, Backend: b, Image: "localhost/sublet-comp:v1", Slot: state.SlotBlue, HostPort: 18002})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(secUnits[WebUnitFile("comp", state.SlotBlue)], "Environment=PORT=") {
		t.Fatalf("secret PORT should suppress Environment=PORT= auto-injection:\n%s", secUnits[WebUnitFile("comp", state.SlotBlue)])
	}
}
