package traefik

import (
	"fmt"
	"strings"
	"testing"

	"hegel.dev/go/hegel"

	"github.com/benalbrecht/sublet/internal/state"
)

func TestHegelTraefikUniformPriorityAndValidYAML(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		app := hegel.Draw(ht, hegel.SampledFrom([]string{"a", "api", "my-app-1"}))
		slot := hegel.Draw(ht, hegel.SampledFrom([]state.Slot{"", state.SlotBlue, state.SlotGreen}))
		nDomains := hegel.Draw(ht, hegel.Integers(1, 5))
		domains := make([]string, nDomains)
		for i := range nDomains {
			domains[i] = fmt.Sprintf("h%d.%s.example.com", i, app)
		}
		port := hegel.Draw(ht, hegel.Integers(18002, 20001))
		internal := hegel.Draw(ht, hegel.Booleans())
		maint := hegel.Draw(ht, hegel.Booleans())
		retry := hegel.Draw(ht, hegel.Booleans())
		maxBody := int64(hegel.Draw(ht, hegel.SampledFrom([]int{0, 1024, 10485760})))

		cfg := RouteConfig{
			App:          app,
			Slot:         slot,
			Domains:      domains,
			UpstreamPort: port,
			EntryPoints:  EntryPointsForIngress(internal),
			Retry:        retry,
			MaxBodyBytes: maxBody,
			Maintenance:  maint,
			TLS:          true,
		}
		raw, err := RenderYAML(cfg)
		if err != nil {
			ht.Fatalf("RenderYAML failed: %v", err)
		}
		if err := ValidateRenderedYAML(cfg, raw); err != nil {
			ht.Fatalf("ValidateRenderedYAML failed: %v\nYAML:\n%s", err, raw)
		}
		s := string(raw)
		if !strings.Contains(s, fmt.Sprintf("priority: %d\n", DefaultRouterPriority)) {
			ht.Fatalf("rendered router missing uniform priority: %d:\n%s", DefaultRouterPriority, s)
		}
		if maint && strings.Contains(s, "127.0.0.1") {
			ht.Fatalf("maintenance route leaked upstream URL:\n%s", s)
		}
		if internal && !strings.Contains(s, "options: app-"+app) {
			ht.Fatalf("internal_egress route missing per-app tls.options:\n%s", s)
		}
		if !internal && strings.Contains(s, "options: app-"+app) {
			ht.Fatalf("public route unexpectedly emitted per-app tls.options:\n%s", s)
		}
	}, hegel.WithTestCases(40))
}
