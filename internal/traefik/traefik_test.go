package traefik

import (
	"os"
	"path/filepath"
	"slices"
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
		App:  "myapp",
		Slot: state.SlotGreen,
		Routes: []Route{{
			Domains:      []string{"myapp.app.example.com", "alt.app.example.com"},
			UpstreamPort: 18005,
			MaxBodyBytes: 100 * (1 << 20),
		}},
		Retry: true,
		TLS:   true,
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
		"app-myapp_0:",
		"Host(`myapp.app.example.com`) || Host(`alt.app.example.com`)",
		"priority: 1",
		"service: app-myapp_0-green",
		"app-myapp_0-green:",
		"http://127.0.0.1:18005",
		"initialInterval: 200ms",
		"maxRequestBodyBytes: 104857600",
	} {
		if !strings.Contains(s, needle) {
			t.Errorf("traefik yaml missing %q:\n%s", needle, s)
		}
	}
	if strings.Contains(s, "tls:") {
		t.Errorf("public route must omit router-level tls block so it inherits websecure.http.tls:\n%s", s)
	}

	// Flip to maintenance mode: upstream list becomes empty (Traefik 503).
	if err := w.WriteApp(RouteConfig{
		App:         "myapp",
		Routes:      []Route{{Domains: []string{"myapp.app.example.com"}}},
		Maintenance: true,
		TLS:         true,
	}); err != nil {
		t.Fatalf("WriteApp maintenance failed: %v", err)
	}
	maintRaw, _ := os.ReadFile(path)
	if strings.Contains(string(maintRaw), "127.0.0.1") || !strings.Contains(string(maintRaw), "servers: []") || !strings.Contains(string(maintRaw), "service: app-myapp_0-maint") {
		t.Fatalf("unexpected maintenance yaml:\n%s", maintRaw)
	}

	// Seed an orphaned atomicfile temp file for myapp and another app; RemoveApp must remove
	// only myapp's route and temp file while leaving other apps untouched.
	orphanSelf := filepath.Join(dir, ".myapp.yml.tmp.9999.1")
	orphanOther := filepath.Join(dir, ".other.yml.tmp.9999.1")
	if err := os.WriteFile(orphanSelf, []byte("partial"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(orphanOther, []byte("partial"), 0o640); err != nil {
		t.Fatal(err)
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
	if _, err := os.Stat(orphanSelf); !os.IsNotExist(err) {
		t.Fatal("expected orphaned temp file for myapp removed")
	}
	if _, err := os.Stat(orphanOther); err != nil {
		t.Fatal("sibling app temp file should not be removed by RemoveApp(myapp)")
	}

	// Reject invalid RouteConfigs.
	badConfigs := []RouteConfig{
		{App: "../bad", Routes: []Route{{Domains: []string{"a.example.com"}, UpstreamPort: 8080}}},
		{App: "ok", Routes: nil},
		{App: "ok", Routes: []Route{{Domains: nil, UpstreamPort: 8080}}},
		{App: "ok", Routes: []Route{{Domains: []string{"bad"}, UpstreamPort: 8080}}},
		{App: "ok", Routes: []Route{{Domains: []string{"a.example.com"}, UpstreamPort: 0}}},
		{App: "ok", Routes: []Route{{Domains: []string{"a.example.com"}, UpstreamPort: 8080}}, Slot: "yellow"},
		{App: "ok", Routes: []Route{{Domains: []string{"a.example.com"}, UpstreamPort: 8080, EntryPoints: []string{"bad\nline"}}}},
		{App: "ok", Routes: []Route{
			{Domains: []string{"a.example.com"}, UpstreamPort: 8080},
			{Domains: []string{"a.example.com"}, UpstreamPort: 8081},
		}},
	}
	for _, cfg := range badConfigs {
		if _, err := RenderYAML(cfg); err == nil {
			t.Errorf("expected RenderYAML error for %+v", cfg)
		}
	}

	// Verify visibility="both" splits into two routers: public app-keycloak_0 (websecure, no tls)
	// and internal app-keycloak_0-internal (sublet-internal, per-app tls.options), sharing one service.
	bothYAML, err := RenderYAML(RouteConfig{
		App:  "keycloak",
		Slot: state.SlotBlue,
		Routes: []Route{{
			Domains:      []string{"auth.example.com"},
			UpstreamPort: 18002,
			EntryPoints:  EntryPointsForVisibility("both"),
		}},
		TLS: true,
	})
	if err != nil {
		t.Fatalf("RenderYAML visibility=both failed: %v", err)
	}
	for _, want := range []string{
		"app-keycloak_0:",
		"app-keycloak_0-internal:",
		"priority: 1",
		"- websecure",
		"- sublet-internal",
		"options: app-keycloak",
		"minVersion: VersionTLS12",
	} {
		if !strings.Contains(string(bothYAML), want) {
			t.Fatalf("expected %q in visibility=both route:\n%s", want, bothYAML)
		}
	}

	// Verify visibility="internal" attaches ONLY sublet-internal (never websecure) and emits per-app tls.options.
	intOnlyYAML, err := RenderYAML(RouteConfig{
		App:  "intapi",
		Slot: state.SlotBlue,
		Routes: []Route{{
			Domains:      []string{"intapi.example.com"},
			UpstreamPort: 18006,
			EntryPoints:  EntryPointsForVisibility("internal"),
		}},
		TLS: true,
	})
	if err != nil {
		t.Fatalf("RenderYAML visibility=internal failed: %v", err)
	}
	for _, want := range []string{
		"- sublet-internal",
		"options: app-intapi",
		"minVersion: VersionTLS12",
	} {
		if !strings.Contains(string(intOnlyYAML), want) {
			t.Fatalf("expected %q in visibility=internal route:\n%s", want, intOnlyYAML)
		}
	}
	if strings.Contains(string(intOnlyYAML), "websecure") {
		t.Fatalf("visibility=internal route must not bind websecure:\n%s", intOnlyYAML)
	}

	// Verify standard public routes do not emit per-app tls.options (preserving HTTP/2 coalescing on :443).
	pubYAML, err := RenderYAML(RouteConfig{
		App:  "blog",
		Slot: state.SlotBlue,
		Routes: []Route{{
			Domains:      []string{"blog.example.com"},
			UpstreamPort: 18004,
			EntryPoints:  EntryPointsForVisibility("public"),
		}},
		TLS: true,
	})
	if err != nil {
		t.Fatalf("RenderYAML public failed: %v", err)
	}
	if strings.Contains(string(pubYAML), "options: app-blog") {
		t.Fatalf("unexpected per-app tls.options on public-only route:\n%s", pubYAML)
	}
}

func TestWriterReadDomains(t *testing.T) {
	dir := t.TempDir()
	w, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()

	doms, exists, err := w.ReadDomains("missing")
	if err != nil || exists || len(doms) != 0 {
		t.Fatalf("missing app: got doms=%v exists=%v err=%v", doms, exists, err)
	}

	if err := w.WriteApp(RouteConfig{
		App:  "demo",
		Slot: state.SlotBlue,
		Routes: []Route{
			{Domains: []string{"b.example.com"}, UpstreamPort: 18002},
			{Domains: []string{"a.example.com"}, UpstreamPort: 18004},
		},
		TLS: true,
	}); err != nil {
		t.Fatal(err)
	}
	doms, exists, err = w.ReadDomains("demo")
	if err != nil || !exists {
		t.Fatalf("ReadDomains(demo): exists=%v err=%v", exists, err)
	}
	if !slices.Equal(doms, []string{"a.example.com", "b.example.com"}) {
		t.Fatalf("ReadDomains(demo) = %v, want [a.example.com b.example.com]", doms)
	}

	if err := os.WriteFile(filepath.Join(dir, "demo.yml"), []byte(":::not-yaml"), 0o640); err != nil {
		t.Fatal(err)
	}
	if _, exists, err := w.ReadDomains("demo"); err == nil || !exists {
		t.Fatalf("expected corrupt yaml to fail closed with exists=true, got exists=%v err=%v", exists, err)
	}
}
