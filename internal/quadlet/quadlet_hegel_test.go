package quadlet

import (
	"fmt"
	"strings"
	"testing"

	"hegel.dev/go/hegel"

	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/egress"
	"github.com/benalbrecht/sublet/internal/manifest"
	"github.com/benalbrecht/sublet/internal/state"
)

func TestHegelQuadletTopologyAndAutostartInvariants(t *testing.T) {
	b := backend.NewRootless(backend.RootlessConfig{RuntimeUID: 1001, HomeDir: "/home/sublet-runtime"})

	hegel.Test(t, func(ht *hegel.T) {
		app := hegel.Draw(ht, hegel.SampledFrom([]string{"api", "web-1", "shop"}))
		activeSlot := hegel.Draw(ht, hegel.SampledFrom([]state.Slot{state.SlotBlue, state.SlotGreen}))
		hasPG := hegel.Draw(ht, hegel.Booleans())
		hasRedis := hegel.Draw(ht, hegel.Booleans())
		hasWorker1 := hegel.Draw(ht, hegel.Booleans())
		hasWorker2 := hegel.Draw(ht, hegel.Booleans())
		hasCron := hegel.Draw(ht, hegel.Booleans())
		hasEgress := hegel.Draw(ht, hegel.Booleans())
		omitWebAutostart := hegel.Draw(ht, hegel.Booleans())
		hasOrphanSlot := hegel.Draw(ht, hegel.Booleans())

		var sb strings.Builder
		fmt.Fprintf(&sb, "app = %q\ndomains = [%q]\n[web]\nport = 3000\n", app, app+".example.com")
		if hasPG {
			sb.WriteString("[addons.pg]\nimage = \"postgres:16\"\n")
		}
		if hasRedis {
			sb.WriteString("[addons.redis]\nimage = \"redis:7\"\n")
		}
		if hasWorker1 {
			sb.WriteString("[workers.default]\ncommand = \"./worker\"\n")
		}
		if hasWorker2 {
			sb.WriteString("[workers.mailer]\ncommand = \"./mailer\"\n")
		}
		if hasCron {
			sb.WriteString("[cron.nightly]\nschedule = \"@daily\"\ncommand = \"./nightly\"\n")
		}
		m, err := manifest.Parse([]byte(sb.String()))
		if err != nil {
			ht.Fatalf("parse manifest: %v", err)
		}

		var egSpec *egress.AppSidecarSpec
		if hasEgress {
			egSpec = &egress.AppSidecarSpec{
				Aliases:    []string{"ext.example.com"},
				SocketDirs: []string{"sni"},
				Routes: []egress.SidecarRoute{
					{Port: 443, SocketRelPath: "sni/sni.sock"},
				},
			}
		}

		meta := &state.Meta{App: app, ID: 1, UIDOffset: 1, PortA: 18002, PortB: 18003, ActiveSlot: activeSlot}
		opts := RenderOptions{
			Manifest:         m,
			Meta:             meta,
			Backend:          b,
			Image:            "localhost/sublet-" + app + ":v1",
			LocalImage:       true,
			Slot:             activeSlot,
			HostPort:         meta.ActivePort(),
			EgressSpec:       egSpec,
			OmitWebAutostart: omitWebAutostart,
		}

		units, err := RenderApp(opts)
		if err != nil {
			ht.Fatalf("RenderApp failed: %v", err)
		}

		// 1. Web unit never couples to workers and respects OmitWebAutostart.
		webFile := WebUnitFile(app, activeSlot)
		webUnit := units[webFile]
		if strings.Contains(webUnit, "_worker-") {
			ht.Fatalf("web unit coupled to worker:\n%s", webUnit)
		}
		hasInstall := strings.Contains(webUnit, "[Install]") && strings.Contains(webUnit, "WantedBy=default.target")
		if omitWebAutostart && hasInstall {
			ht.Fatalf("OmitWebAutostart=true still emitted [Install] on web:\n%s", webUnit)
		}
		if !omitWebAutostart && !hasInstall {
			ht.Fatalf("OmitWebAutostart=false missing [Install] on web:\n%s", webUnit)
		}

		// 2. Workers are decoupled from web (no PartOf=) and always have their own [Install].
		for wkName := range m.Workers {
			wkUnit := units[WorkerUnitFile(app, wkName)]
			if strings.Contains(wkUnit, "PartOf=") {
				ht.Fatalf("worker %q must not have PartOf=:\n%s", wkName, wkUnit)
			}
			if !strings.Contains(wkUnit, "[Install]\nWantedBy=default.target") {
				ht.Fatalf("worker %q missing [Install]:\n%s", wkName, wkUnit)
			}
		}

		// 3. DisableAppAutostart + EnableAppAutostart(activeSlot) never enables orphaned inactive web slot or cron.
		fullOpts := opts
		fullOpts.OmitWebAutostart = false
		fullUnits, err := RenderApp(fullOpts)
		if err != nil {
			ht.Fatalf("RenderApp(full) failed: %v", err)
		}
		quadlets, _ := SplitUnits(fullUnits)
		orphanFile := WebUnitFile(app, activeSlot.Other())
		if hasOrphanSlot {
			orphanOpts := opts
			orphanOpts.Slot = activeSlot.Other()
			orphanOpts.OmitWebAutostart = true
			orphanCand, err := RenderCandidate(orphanOpts)
			if err != nil {
				ht.Fatalf("RenderCandidate(orphan) failed: %v", err)
			}
			quadlets[orphanFile] = orphanCand[orphanFile]
		}

		unitDir := t.TempDir()
		if err := WriteUnits(unitDir, app, quadlets); err != nil {
			ht.Fatalf("WriteUnits: %v", err)
		}
		if _, err := DisableAppAutostart(unitDir, app); err != nil {
			ht.Fatalf("DisableAppAutostart: %v", err)
		}
		if changed, err := DisableAppAutostart(unitDir, app); err != nil || changed {
			ht.Fatalf("second DisableAppAutostart = (%v, %v), want (false, nil)", changed, err)
		}
		for name := range quadlets {
			if !strings.HasSuffix(name, ".container") {
				continue
			}
			raw, err := ReadUnit(unitDir, name)
			if err != nil {
				ht.Fatalf("ReadUnit(%s): %v", name, err)
			}
			if strings.Contains(string(raw), "[Install]") {
				ht.Fatalf("%s still has [Install] after DisableAppAutostart", name)
			}
		}

		if _, err := EnableAppAutostart(unitDir, app, activeSlot); err != nil {
			ht.Fatalf("EnableAppAutostart: %v", err)
		}
		for name, wantContent := range quadlets {
			if !strings.HasSuffix(name, ".container") {
				continue
			}
			raw, err := ReadUnit(unitDir, name)
			if err != nil {
				ht.Fatalf("ReadUnit(%s): %v", name, err)
			}
			u, _ := ParseUnitFile(name)
			if name == orphanFile || u.Role == "cron" {
				if strings.Contains(string(raw), "[Install]") {
					ht.Fatalf("%s must never gain [Install] after EnableAppAutostart(%s)", name, activeSlot)
				}
				continue
			}
			if string(raw) != wantContent {
				ht.Fatalf("%s mismatch after EnableAppAutostart:\ngot:\n%s\nwant:\n%s", name, raw, wantContent)
			}
		}
	}, hegel.WithTestCases(40))
}
