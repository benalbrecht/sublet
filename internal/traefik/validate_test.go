package traefik

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/benalbrecht/sublet/internal/state"
)

func TestValidateRenderedYAMLValidFixtures(t *testing.T) {
	cases := []struct {
		name string
		cfg  RouteConfig
	}{
		{
			name: "default_entrypoints_tls_false",
			cfg: RouteConfig{
				App:    "demo",
				Routes: []Route{{Domains: []string{"demo.example.com"}, UpstreamPort: 18002}},
				TLS:    false,
			},
		},
		{
			name: "default_entrypoints_tls_true",
			cfg: RouteConfig{
				App:    "demo",
				Routes: []Route{{Domains: []string{"demo.example.com", "www.demo.example.com"}, UpstreamPort: 18002}},
				TLS:    true,
			},
		},
		{
			name: "blue_green_slot_with_retry_and_buffering",
			cfg: RouteConfig{
				App:  "demo",
				Slot: state.SlotBlue,
				Routes: []Route{{
					Domains:      []string{"demo.example.com"},
					UpstreamPort: 18002,
					EntryPoints:  []string{"websecure"},
					MaxBodyBytes: 10485760,
				}},
				Retry: true,
				TLS:   true,
			},
		},
		{
			name: "multi_route_mixed_internal_and_public_with_per_route_body",
			cfg: RouteConfig{
				App:  "minio",
				Slot: state.SlotGreen,
				Routes: []Route{
					{
						Domains:      []string{"s3.example.com"},
						UpstreamPort: 18003,
						EntryPoints:  EntryPointsForVisibility("both"),
					},
					{
						Domains:      []string{"console.example.com"},
						UpstreamPort: 18005,
						EntryPoints:  EntryPointsForVisibility("public"),
						MaxBodyBytes: 10485760,
					},
					{
						Domains:      []string{"internal-s3.example.com"},
						UpstreamPort: 18007,
						EntryPoints:  EntryPointsForVisibility("internal"),
					},
				},
				Retry: true,
				TLS:   true,
			},
		},
		{
			name: "maintenance_without_buffering",
			cfg: RouteConfig{
				App:         "demo",
				Slot:        state.SlotBlue,
				Routes:      []Route{{Domains: []string{"demo.example.com"}}},
				Retry:       true,
				Maintenance: true,
				TLS:         true,
			},
		},
		{
			name: "maintenance_with_buffering",
			cfg: RouteConfig{
				App:  "demo",
				Slot: state.SlotBlue,
				Routes: []Route{{
					Domains:      []string{"demo.example.com"},
					MaxBodyBytes: 4096,
				}},
				Retry:       true,
				Maintenance: true,
				TLS:         true,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := RenderYAML(tc.cfg)
			if err != nil {
				t.Fatalf("RenderYAML: %v", err)
			}
			if err := ValidateRenderedYAML(tc.cfg, raw); err != nil {
				t.Fatalf("ValidateRenderedYAML failed: %v\nYAML:\n%s", err, raw)
			}
		})
	}
}

func TestValidateRenderedYAMLRejectsInvalidOutputs(t *testing.T) {
	baseCfg := RouteConfig{
		App:  "demo",
		Slot: state.SlotBlue,
		Routes: []Route{{
			Domains:      []string{"demo.example.com", "alt.example.com"},
			UpstreamPort: 18002,
			EntryPoints:  []string{"websecure"},
			MaxBodyBytes: 2048,
		}},
		Retry: true,
		TLS:   true,
	}
	baseRaw, err := RenderYAML(baseCfg)
	if err != nil {
		t.Fatalf("RenderYAML(base): %v", err)
	}

	internalCfg := RouteConfig{
		App:  "demo",
		Slot: state.SlotBlue,
		Routes: []Route{{
			Domains:      []string{"demo.example.com"},
			UpstreamPort: 18002,
			EntryPoints:  EntryPointsForVisibility("both"),
		}},
		TLS: true,
	}
	internalRaw, err := RenderYAML(internalCfg)
	if err != nil {
		t.Fatalf("RenderYAML(internal): %v", err)
	}

	maintCfg := RouteConfig{
		App:  "demo",
		Slot: state.SlotBlue,
		Routes: []Route{{
			Domains:      []string{"demo.example.com"},
			MaxBodyBytes: 2048,
		}},
		Maintenance: true,
		TLS:         true,
	}
	maintRaw, err := RenderYAML(maintCfg)
	if err != nil {
		t.Fatalf("RenderYAML(maint): %v", err)
	}

	cases := []struct {
		name   string
		cfg    RouteConfig
		raw    []byte
		mutate func(string) string
	}{
		{
			name:   "wrong_slot_service_name",
			cfg:    baseCfg,
			raw:    baseRaw,
			mutate: func(s string) string { return strings.ReplaceAll(s, "app-demo_0-blue", "app-demo_0-green") },
		},
		{
			name: "mismatched_router_service_ref",
			cfg:  baseCfg,
			raw:  baseRaw,
			mutate: func(s string) string {
				return strings.Replace(s, "service: app-demo_0-blue", "service: app-demo_0-other", 1)
			},
		},
		{
			name:   "wrong_host_domain",
			cfg:    baseCfg,
			raw:    baseRaw,
			mutate: func(s string) string { return strings.Replace(s, "alt.example.com", "evil.example.com", 1) },
		},
		{
			name: "injected_host_regexp_matcher",
			cfg:  baseCfg,
			raw:  baseRaw,
			mutate: func(s string) string {
				return strings.Replace(s, "Host(`alt.example.com`)", "HostRegexp(`{subdomain:[a-z]+}.example.com`)", 1)
			},
		},
		{
			name:   "wrong_priority",
			cfg:    baseCfg,
			raw:    baseRaw,
			mutate: func(s string) string { return strings.Replace(s, "priority: 1", "priority: 99", 1) },
		},
		{
			name:   "unknown_yaml_key",
			cfg:    baseCfg,
			raw:    baseRaw,
			mutate: func(s string) string { return s + "extraRootKey: true\n" },
		},
		{
			name:   "trailing_second_yaml_document",
			cfg:    baseCfg,
			raw:    baseRaw,
			mutate: func(s string) string { return s + "\n---\nhttp: {}\n" },
		},
		{
			name:   "non_loopback_upstream_url",
			cfg:    baseCfg,
			raw:    baseRaw,
			mutate: func(s string) string { return strings.Replace(s, "http://127.0.0.1:18002", "http://0.0.0.0:18002", 1) },
		},
		{
			name:   "omitted_servers_in_maintenance",
			cfg:    maintCfg,
			raw:    maintRaw,
			mutate: func(s string) string { return strings.Replace(s, "servers: []\n", "", 1) },
		},
		{
			name: "non_empty_servers_in_maintenance",
			cfg:  maintCfg,
			raw:  maintRaw,
			mutate: func(s string) string {
				return strings.Replace(s, "servers: []", "servers:\n                  - url: http://127.0.0.1:18002", 1)
			},
		},
		{
			name: "wrong_entrypoint_on_internal_router",
			cfg:  internalCfg,
			raw:  internalRaw,
			mutate: func(s string) string {
				return strings.Replace(s, "- sublet-internal", "- websecure", 1)
			},
		},
		{
			name: "unexpected_empty_tls_block_on_public_route",
			cfg:  baseCfg,
			raw:  baseRaw,
			mutate: func(s string) string {
				return strings.Replace(s, "service: app-demo_0-blue\n", "service: app-demo_0-blue\n            tls: {}\n", 1)
			},
		},
		{
			name: "unexpected_tls_options_on_public_route",
			cfg:  baseCfg,
			raw:  baseRaw,
			mutate: func(s string) string {
				return strings.Replace(s, "service: app-demo_0-blue\n", "service: app-demo_0-blue\n            tls:\n                options: app-demo\n", 1)
			},
		},
		{
			name:   "missing_sni_tls_options_on_internal_route",
			cfg:    internalCfg,
			raw:    internalRaw,
			mutate: func(s string) string { return strings.Replace(s, "options: app-demo", "", 1) },
		},
		{
			name: "extra_doc_tls_options_entry_on_internal_route",
			cfg:  internalCfg,
			raw:  internalRaw,
			mutate: func(s string) string {
				return s + "        app-other:\n            minVersion: VersionTLS12\n"
			},
		},
		{
			name:   "altered_retry_middleware_attempts",
			cfg:    baseCfg,
			raw:    baseRaw,
			mutate: func(s string) string { return strings.Replace(s, "attempts: 10", "attempts: 3", 1) },
		},
		{
			name: "altered_buffering_middleware_bytes",
			cfg:  baseCfg,
			raw:  baseRaw,
			mutate: func(s string) string {
				return strings.Replace(s, "maxRequestBodyBytes: 2048", "maxRequestBodyBytes: 9999", 1)
			},
		},
		{
			name: "extra_middleware_definition",
			cfg:  baseCfg,
			raw:  baseRaw,
			mutate: func(s string) string {
				return strings.Replace(s, "app-demo_0-body:", "app-demo-extra:\n            retry:\n                attempts: 1\n                initialInterval: 100ms\n        app-demo_0-body:", 1)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mutated := tc.mutate(string(tc.raw))
			if mutated == string(tc.raw) {
				t.Fatalf("test fixture mutation %s had no effect on YAML:\n%s", tc.name, tc.raw)
			}
			if err := ValidateRenderedYAML(tc.cfg, []byte(mutated)); err == nil {
				t.Fatalf("expected validation failure for %s, got nil\nYAML:\n%s", tc.name, mutated)
			}
		})
	}

	t.Run("tls_false_rejects_tls_section", func(t *testing.T) {
		noTLS := internalCfg
		noTLS.TLS = false
		if err := ValidateRenderedYAML(noTLS, internalRaw); err == nil {
			t.Fatal("expected error when TLS=false but YAML contains tls section")
		}
	})

	t.Run("invalid_route_config_inputs", func(t *testing.T) {
		badApp := baseCfg
		badApp.App = "bad_app"
		if err := ValidateRenderedYAML(badApp, baseRaw); err == nil {
			t.Fatal("expected error for invalid app name")
		}
		badPort := baseCfg
		badPort.Routes = []Route{{Domains: []string{"demo.example.com"}, UpstreamPort: 0}}
		if err := ValidateRenderedYAML(badPort, baseRaw); err == nil {
			t.Fatal("expected error for invalid upstream port")
		}
		badSlot := baseCfg
		badSlot.Slot = "purple"
		if err := ValidateRenderedYAML(badSlot, baseRaw); err == nil {
			t.Fatal("expected error for invalid slot")
		}
	})

	t.Run("sanitized_yaml_type_error_omits_scalar_values", func(t *testing.T) {
		const secretScalar = "super-secret-scalar-token-98765"
		bad := strings.Replace(string(baseRaw), "priority: 1", "priority: "+secretScalar, 1)
		err := ValidateRenderedYAML(baseCfg, []byte(bad))
		if err == nil {
			t.Fatal("expected error for invalid priority scalar type")
		}
		if strings.Contains(err.Error(), secretScalar) {
			t.Fatalf("validation error leaked YAML scalar value: %v", err)
		}
	})
}

func TestWriterValidationPreservesLastGoodAndWriteRawBypasses(t *testing.T) {
	dir := t.TempDir()
	w, err := Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = w.Close() }()

	goodCfg := RouteConfig{
		App:    "demo",
		Slot:   state.SlotBlue,
		Routes: []Route{{Domains: []string{"demo.example.com"}, UpstreamPort: 18002}},
		TLS:    true,
	}
	if err := w.WriteApp(goodCfg); err != nil {
		t.Fatalf("WriteApp(good): %v", err)
	}
	routePath := filepath.Join(dir, "demo.yml")
	before, err := os.ReadFile(routePath)
	if err != nil {
		t.Fatalf("read initial route: %v", err)
	}

	// Inject mutated YAML through writeValidatedApp: must fail and preserve on-disk file byte-for-byte.
	mutated := bytes.ReplaceAll(before, []byte("http://127.0.0.1:18002"), []byte("http://0.0.0.0:18002"))
	if err := w.writeValidatedApp(goodCfg, mutated); err == nil {
		t.Fatal("writeValidatedApp unexpectedly accepted non-loopback upstream URL")
	}
	after, err := os.ReadFile(routePath)
	if err != nil {
		t.Fatalf("read route after failed write: %v", err)
	}
	if !bytes.Equal(after, before) {
		t.Fatalf("failed writeValidatedApp modified on-disk file:\ngot:\n%s\nwant:\n%s", after, before)
	}

	// Deliberate bypass: WriteRaw restores arbitrary snapshotted bytes for rollback recovery.
	savedSnapshot := []byte("# saved rollback snapshot\nhttp: {}\n")
	if err := w.WriteRaw("demo", savedSnapshot); err != nil {
		t.Fatalf("WriteRaw failed: %v", err)
	}
	restored, err := os.ReadFile(routePath)
	if err != nil {
		t.Fatalf("read route after WriteRaw: %v", err)
	}
	if !bytes.Equal(restored, savedSnapshot) {
		t.Fatalf("WriteRaw did not restore raw bytes: got %q, want %q", restored, savedSnapshot)
	}
}
