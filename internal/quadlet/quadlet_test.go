package quadlet

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/manifest"
	"github.com/benalbrecht/sublet/internal/state"
)

func TestRenderSingleAndMultiContainer(t *testing.T) {
	b := backend.NewRootless(backend.RootlessConfig{RuntimeUID: 1001, HomeDir: "/home/sublet-runtime"})
	meta := &state.Meta{
		App:           "myapp",
		ID:            2,
		UIDOffset:     65537,
		PortA:         18004,
		PortB:         18005,
		ActiveSlot:    state.SlotBlue,
		ActiveSecrets: map[string]string{"DB_PASS": "myapp_DB_PASS_deadbeef"},
	}
	m, err := manifest.Parse([]byte(`
app = "myapp"
domains = ["myapp.example.com"]
[env]
NODE_ENV = "production"
[resources]
memory = "1G"
cpu = "200%"
[web]
port = 3000
volumes = ["uploads:/app/uploads"]
[workers.default]
command = "npm run worker"
[cron.cleanup]
on_calendar = "*-*-* 03:00:00"
command = "npm run cleanup"
[addons.redis]
image = "docker.io/library/redis:7-alpine"
`))
	if err != nil {
		t.Fatal(err)
	}

	units, err := RenderApp(RenderOptions{
		Manifest:   m,
		Meta:       meta,
		Backend:    b,
		Image:      "localhost/sublet-myapp:abc1234",
		LocalImage: true,
		Slot:       state.SlotGreen,
		HostPort:   meta.PortB,
		VolumeDir:  "/srv/sublet/apps/myapp/volumes",
		LogDir:     "/srv/sublet/telemetry/apps/myapp",
	})
	if err != nil {
		t.Fatalf("RenderApp failed: %v", err)
	}

	if gotFiles := LogFiles(m, state.SlotGreen); !slices.Equal(gotFiles, []string{
		"web-green.log", "addon-redis.log", "worker-default.log", "cron-cleanup.log",
	}) {
		t.Fatalf("unexpected LogFiles: %v", gotFiles)
	}

	for _, wantFile := range []string{
		"app-myapp-net.network",
		"app-myapp-web-green.container",
		"app-myapp-addon-redis.container",
		"app-myapp-worker-default.container",
		"app-myapp-cron-cleanup.container",
		"app-myapp-cron-cleanup.timer",
	} {
		if _, ok := units[wantFile]; !ok {
			t.Fatalf("missing expected unit %q", wantFile)
		}
	}

	web := units["app-myapp-web-green.container"]
	for _, needle := range []string{
		"Image=localhost/sublet-myapp:abc1234",
		"Pull=never",
		"UIDMap=0:65537:65536",
		"Network=app-myapp-net.network",
		"PublishPort=127.0.0.1:18005:3000",
		"LogDriver=k8s-file",
		"PodmanArgs=--log-opt=path=/srv/sublet/telemetry/apps/myapp/web-green.log --log-opt=max-size=10mb",
		"UMask=0027",
		"NoNewPrivileges=true",
		"Environment=NODE_ENV=production",
		"Secret=myapp_DB_PASS_deadbeef,type=env,target=DB_PASS",
		"Volume=/srv/sublet/apps/myapp/volumes/uploads:/app/uploads",
		"Wants=app-myapp-addon-redis.service app-myapp-worker-default.service",
		"MemoryMax=1G",
		"CPUQuota=200%",
		"WantedBy=default.target",
	} {
		if !strings.Contains(web, needle) {
			t.Errorf("web unit missing %q:\n%s", needle, web)
		}
	}

	netUnit := units["app-myapp-net.network"]
	if !strings.Contains(netUnit, "Options=isolate=strict") {
		t.Errorf("network unit missing isolate=strict:\n%s", netUnit)
	}

	// Verify SyncUnits preserves draining blue slot while pruning stale worker.
	unitDir := t.TempDir()
	_ = os.WriteFile(filepath.Join(unitDir, "app-myapp-web-blue.container"), []byte("old-blue"), 0o644)
	_ = os.WriteFile(filepath.Join(unitDir, "app-myapp-worker-old.container"), []byte("stale"), 0o644)
	_ = os.WriteFile(filepath.Join(unitDir, "app-other-web-blue.container"), []byte("untouched"), 0o644)

	removed, err := SyncUnits(unitDir, "myapp", units, map[string]struct{}{
		"app-myapp-web-blue.container": {},
	})
	if err != nil {
		t.Fatalf("SyncUnits failed: %v", err)
	}
	if !slices.Equal(removed, []string{"app-myapp-worker-old.container"}) {
		t.Fatalf("unexpected removed units: %v", removed)
	}
	if _, err := os.Stat(filepath.Join(unitDir, "app-myapp-web-blue.container")); err != nil {
		t.Fatal("preserved blue slot unit should still exist")
	}
	if _, err := os.Stat(filepath.Join(unitDir, "app-other-web-blue.container")); err != nil {
		t.Fatal("other app unit should never be touched")
	}
}
