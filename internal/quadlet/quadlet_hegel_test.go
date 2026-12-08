package quadlet

import (
	"fmt"
	"maps"
	"slices"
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
		fmt.Fprintf(&sb, "app = %q\n[[routes]]\nport = 3000\ndomains = [%q]\n[web]\n", app, app+".example.com")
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

		meta := &state.Meta{App: app, ID: 1, UIDOffset: 1, Ports: map[string]state.PortPair{"3000": {PortA: 18002, PortB: 18003}}, ActiveSlot: activeSlot}
		opts := RenderOptions{
			Manifest:         m,
			Meta:             meta,
			Backend:          b,
			Image:            "localhost/sublet-" + app + ":v1",
			LocalImage:       true,
			Slot:             activeSlot,
			HostPorts:        meta.ActivePorts(),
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
		if err := ValidateRenderedUnits(fullOpts, PhaseFinal, fullUnits); err != nil {
			ht.Fatalf("ValidateRenderedUnits(PhaseFinal) failed: %v", err)
		}
		candOpts := opts
		candOpts.OmitWebAutostart = true
		candUnits, err := RenderCandidate(candOpts)
		if err != nil {
			ht.Fatalf("RenderCandidate failed: %v", err)
		}
		if err := ValidateRenderedUnits(candOpts, PhaseCandidate, candUnits); err != nil {
			ht.Fatalf("ValidateRenderedUnits(PhaseCandidate) failed: %v", err)
		}
		quadlets, _ := splitUnits(fullUnits)
		orphanFile := WebUnitFile(app, activeSlot.Other())
		if hasOrphanSlot {
			orphanOpts := opts
			orphanOpts.Slot = activeSlot.Other()
			orphanOpts.OmitWebAutostart = true
			orphanCand, err := RenderCandidate(orphanOpts)
			if err != nil {
				ht.Fatalf("RenderCandidate(orphan) failed: %v", err)
			}
			if err := ValidateRenderedUnits(orphanOpts, PhaseCandidate, orphanCand); err != nil {
				ht.Fatalf("ValidateRenderedUnits(orphan PhaseCandidate) failed: %v", err)
			}
			quadlets[orphanFile] = orphanCand[orphanFile]
		}

		unitDir := t.TempDir()
		if err := writeUnits(unitDir, app, quadlets); err != nil {
			ht.Fatalf("writeUnits: %v", err)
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
			raw, err := readUnit(unitDir, name)
			if err != nil {
				ht.Fatalf("readUnit(%s): %v", name, err)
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
			raw, err := readUnit(unitDir, name)
			if err != nil {
				ht.Fatalf("readUnit(%s): %v", name, err)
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

func TestHegelQuadletValidatorRejectsMutations(t *testing.T) {
	b := backend.NewRootless(backend.RootlessConfig{RuntimeUID: 1001, HomeDir: "/home/sublet-runtime"})

	hegel.Test(t, func(ht *hegel.T) {
		app := hegel.Draw(ht, hegel.SampledFrom([]string{"api", "shop", "app-2"}))
		slot := hegel.Draw(ht, hegel.SampledFrom([]state.Slot{state.SlotBlue, state.SlotGreen}))
		hasAddon := hegel.Draw(ht, hegel.Booleans())
		hasWorker := hegel.Draw(ht, hegel.Booleans())
		hasCron := hegel.Draw(ht, hegel.Booleans())
		hasEgress := hegel.Draw(ht, hegel.Booleans())
		isCandidate := hegel.Draw(ht, hegel.Booleans())
		mutation := hegel.Draw(ht, hegel.SampledFrom([]string{
			"alter_uidmap",
			"duplicate_nonewprivileges",
			"reset_network",
			"inject_privileged",
			"inject_podman_args",
			"inject_mount",
			"inject_service_exec_start",
			"inject_container_sysctl",
			"inject_unit_on_failure",
			"remove_unit_after",
			"add_extra_unit",
			"remove_web_unit",
			"flip_web_install",
		}))

		var sb strings.Builder
		fmt.Fprintf(&sb, "app = %q\n[[routes]]\nport = 3000\ndomains = [%q]\n[web]\n", app, app+".example.com")
		if hasAddon {
			sb.WriteString("[addons.pg]\nimage = \"postgres:16\"\n")
		}
		if hasWorker {
			sb.WriteString("[workers.default]\ncommand = \"./worker\"\n")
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
				Routes:     []egress.SidecarRoute{{Port: 443, SocketRelPath: "sni/sni.sock"}},
			}
		}

		meta := &state.Meta{App: app, ID: 1, UIDOffset: 1, Ports: map[string]state.PortPair{"3000": {PortA: 18002, PortB: 18003}}, ActiveSlot: slot}
		opts := RenderOptions{
			Manifest:         m,
			Meta:             meta,
			Backend:          b,
			Image:            "localhost/sublet-" + app + ":v1",
			LocalImage:       true,
			Slot:             slot,
			HostPorts:        meta.ActivePorts(),
			EgressSpec:       egSpec,
			OmitWebAutostart: isCandidate,
		}

		phase := PhaseFinal
		var units map[string]string
		if isCandidate {
			phase = PhaseCandidate
			units, err = RenderCandidate(opts)
		} else {
			units, err = RenderApp(opts)
		}
		if err != nil {
			ht.Fatalf("render failed: %v", err)
		}
		if err := ValidateRenderedUnits(opts, phase, units); err != nil {
			ht.Fatalf("unmutated units failed validation: %v", err)
		}

		// Pick a deterministic .container target from the rendered set.
		var containers []string
		for _, name := range slices.Sorted(maps.Keys(units)) {
			if strings.HasSuffix(name, ".container") {
				containers = append(containers, name)
			}
		}
		target := hegel.Draw(ht, hegel.SampledFrom(containers))
		webFile := WebUnitFile(app, slot)

		mutated := maps.Clone(units)
		switch mutation {
		case "alter_uidmap":
			mutated[target] = restampContainer(strings.Replace(mutated[target], "UIDMap=0:1:65536", "UIDMap=0:65537:65536", 1))
		case "duplicate_nonewprivileges":
			mutated[target] = restampContainer(appendToSection(mutated[target], "Container", "NoNewPrivileges=true"))
		case "reset_network":
			mutated[target] = restampContainer(appendToSection(mutated[target], "Container", "Network="))
		case "inject_privileged":
			mutated[target] = restampContainer(appendToSection(mutated[target], "Container", "Privileged=true"))
		case "inject_podman_args":
			mutated[target] = restampContainer(appendToSection(mutated[target], "Container", "PodmanArgs=--net=host"))
		case "inject_mount":
			mutated[target] = restampContainer(appendToSection(mutated[target], "Container", "Mount=type=bind,src=/etc,dst=/etc"))
		case "inject_service_exec_start":
			mutated[target] = restampContainer(appendToSection(mutated[target], "Service", "ExecStart=/bin/false"))
		case "inject_container_sysctl":
			mutated[target] = restampContainer(appendToSection(mutated[target], "Container", "Sysctl=net.ipv4.ip_forward=1"))
		case "inject_unit_on_failure":
			mutated[target] = restampContainer(appendToSection(mutated[target], "Unit", "OnFailure=evil.service"))
		case "remove_unit_after":
			mutated[target] = restampContainer(removeLinesWithPrefix(mutated[target], "After="))
		case "add_extra_unit":
			mutated["app_rogue_web-blue.container"] = mutated[webFile]
		case "remove_web_unit":
			delete(mutated, webFile)
		case "flip_web_install":
			if isCandidate {
				mutated[webFile] += "\n[Install]\nWantedBy=default.target\n"
			} else {
				mutated[webFile] = setUnitAutostart(mutated[webFile], false)
			}
		}

		err = ValidateRenderedUnits(opts, phase, mutated)
		if err == nil {
			ht.Fatalf("mutation %q on %s unexpectedly passed validation", mutation, target)
		}
		if strings.Contains(err.Error(), UnitHashLabel) {
			ht.Fatalf("mutation %q on %s was masked by unit_hash error: %v", mutation, target, err)
		}
	}, hegel.WithTestCases(40))
}
