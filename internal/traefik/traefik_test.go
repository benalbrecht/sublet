package traefik

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/benalbrecht/sublet/internal/state"
)

func TestWriteAppAndMaintenance(t *testing.T) {
	dir := t.TempDir()
	w, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()

	err = w.WriteApp(RouteConfig{
		App:          "myapp",
		Slot:         state.SlotGreen,
		Domains:      []string{"myapp.app.example.com", "alt.app.example.com"},
		UpstreamPort: 18005,
		Retry:        true,
		MaxBodyBytes: 100 * (1 << 20),
		TLS:          true,
	})
	if err != nil {
		t.Fatalf("WriteApp failed: %v", err)
	}

	path := filepath.Join(dir, "myapp.yml")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o640 {
		t.Fatalf("expected 0640 mode for sublet-ingress group read, got %o", info.Mode().Perm())
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	s := string(raw)
	for _, needle := range []string{
		"Host(`myapp.app.example.com`) || Host(`alt.app.example.com`)",
		"service: app-myapp-green",
		"app-myapp-green:",
		"tls: {}",
		"http://127.0.0.1:18005",
		"initialInterval: 200ms",
		"maxRequestBodyBytes: 104857600",
	} {
		if !strings.Contains(s, needle) {
			t.Errorf("traefik yaml missing %q:\n%s", needle, s)
		}
	}

	// Flip to maintenance mode: upstream list becomes empty (Traefik 503).
	if err := w.WriteApp(RouteConfig{
		App:         "myapp",
		Domains:     []string{"myapp.app.example.com"},
		Maintenance: true,
		TLS:         true,
	}); err != nil {
		t.Fatalf("WriteApp maintenance failed: %v", err)
	}
	maintRaw, _ := os.ReadFile(path)
	if strings.Contains(string(maintRaw), "127.0.0.1") || !strings.Contains(string(maintRaw), "servers: []") {
		t.Fatalf("unexpected maintenance yaml:\n%s", maintRaw)
	}

	if err := w.RemoveApp("myapp"); err != nil {
		t.Fatalf("RemoveApp failed: %v", err)
	}
	if err := w.RemoveApp("myapp"); err != nil {
		t.Fatalf("idempotent RemoveApp failed: %v", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("expected route file removed")
	}

	// Reject invalid RouteConfigs.
	badConfigs := []RouteConfig{
		{App: "../bad", Domains: []string{"a.example.com"}, UpstreamPort: 8080},
		{App: "ok", Domains: nil, UpstreamPort: 8080},
		{App: "ok", Domains: []string{"bad"}, UpstreamPort: 8080},
		{App: "ok", Domains: []string{"a.example.com"}, UpstreamPort: 0},
		{App: "ok", Domains: []string{"a.example.com"}, UpstreamPort: 8080, Slot: "yellow"},
		{App: "ok", Domains: []string{"a.example.com"}, UpstreamPort: 8080, EntryPoints: []string{"bad\nline"}},
	}
	for _, cfg := range badConfigs {
		if _, err := RenderYAML(cfg); err == nil {
			t.Errorf("expected RenderYAML error for %+v", cfg)
		}
	}
}
