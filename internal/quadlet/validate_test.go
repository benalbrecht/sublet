package quadlet

import (
	"maps"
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

func fullTestRenderOptions(t *testing.T, omitWebAutostart bool) RenderOptions {
	t.Helper()
	rawManifest := `
app = "demo"

[env]
APP_SECRET_ENV = "super-sensitive-env-value-999"
DB_PASS = "${secret:DB_PASS}"
API_KEY = "${secret:API_KEY}"

[resources]
memory = "50%"
cpu = "200%"

[telemetry]
metrics_path = "/metrics"
metrics_interval = "15s"

[[routes]]
port = 8080
domains = ["demo.example.com"]

[web]
entrypoint = ["/bin/app", "--fmt=%s"]
command = ["serve", "a b", "\"q\"", "\\path", "", "--pct=100%"]
volumes = ["data:/data"]

[addons.pg]
image = "postgres:16"
command = ["postgres", "-c", "max_connections=50"]
volumes = ["pgdata:/var/lib/postgresql/data"]

[workers.jobs]
command = ["worker", "--concurrency=4"]
volumes = ["data:/data"]

[cron.nightly]
schedule = "0 3 * * *"
command = ["cleanup", "--dry-run=false"]
`
	m, err := manifest.Parse([]byte(rawManifest))
	if err != nil {
		t.Fatalf("parse manifest: %v", err)
	}
	b := backend.NewRootless(backend.RootlessConfig{RuntimeUID: 1001, HomeDir: "/home/sublet-runtime"})
	meta := &state.Meta{
		App:        "demo",
		ID:         2,
		UIDOffset:  65537,
		Ports:      map[string]state.PortPair{"8080": {PortA: 18002, PortB: 18003}},
		ActiveSlot: state.SlotBlue,
		ActiveSecrets: map[string]string{
			"DB_PASS": "sublet_demo_DB_PASS_v3_deadbeef",
			"API_KEY": "sublet_demo_API_KEY_v1_cafebabe",
		},
	}
	return RenderOptions{
		Manifest:   m,
		Meta:       meta,
		Backend:    b,
		Image:      "localhost/sublet-demo:v1",
		LocalImage: true,
		Slot:       state.SlotBlue,
		HostPorts:  map[int]int{8080: 18002},
		VolumeDir:  "/var/lib/sublet/apps/demo/volumes",
		LogDir:     "/var/lib/sublet/telemetry/apps/demo",
		EgressSpec: &egress.AppSidecarSpec{
			Aliases:    []string{"ext.example.com"},
			SocketDirs: []string{"sni"},
			Routes: []egress.SidecarRoute{
				{Port: 443, SocketRelPath: "sni/sni.sock"},
			},
		},
		OmitWebAutostart: omitWebAutostart,
	}
}

// restampContainer re-stamps Label=sublet.unit_hash=<UnitHash(content)> on a mutated
// .container unit so invalid-output fixtures test the intended semantic invariant rather
// than failing on a stale unit hash.
func restampContainer(content string) string {
	var kept []string
	prefix := "Label=" + UnitHashLabel + "="
	for line := range strings.SplitSeq(content, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), prefix) {
			continue
		}
		kept = append(kept, line)
	}
	stripped := strings.Join(kept, "\n")
	return stampUnitHash(stripped)
}

func appendToSection(content, sectionHeader, line string) string {
	needle := "[" + sectionHeader + "]\n"
	before, after, ok := strings.Cut(content, needle)
	if !ok {
		return content + "\n" + needle + line + "\n"
	}
	return before + needle + line + "\n" + after
}

func removeLinesWithPrefix(content, prefix string) string {
	var out []string
	for line := range strings.SplitSeq(content, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), prefix) {
			continue
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n")
}

func TestValidateRenderedUnitsValidFixtures(t *testing.T) {
	t.Run("final_full_topology_with_percent_and_escapes", func(t *testing.T) {
		opts := fullTestRenderOptions(t, false)
		units, err := RenderApp(opts)
		if err != nil {
			t.Fatalf("RenderApp: %v", err)
		}
		if err := ValidateRenderedUnits(opts, PhaseFinal, units); err != nil {
			t.Fatalf("ValidateRenderedUnits(PhaseFinal) failed: %v", err)
		}
	})

	t.Run("candidate_topology", func(t *testing.T) {
		opts := fullTestRenderOptions(t, true)
		units, err := RenderCandidate(opts)
		if err != nil {
			t.Fatalf("RenderCandidate: %v", err)
		}
		if err := ValidateRenderedUnits(opts, PhaseCandidate, units); err != nil {
			t.Fatalf("ValidateRenderedUnits(PhaseCandidate) failed: %v", err)
		}
	})

	t.Run("single_container_cleared_entrypoint_no_volumes_no_secrets", func(t *testing.T) {
		m, err := manifest.Parse([]byte("app = \"solo\"\n[[routes]]\nport = 3000\ndomains = [\"solo.example.com\"]\n[web]\nentrypoint = \"\"\n"))
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		b := backend.NewRootless(backend.RootlessConfig{RuntimeUID: 1001, HomeDir: "/home/sublet-runtime"})
		opts := RenderOptions{
			Manifest:  m,
			Meta:      &state.Meta{App: "solo", ID: 1, UIDOffset: 1, Ports: map[string]state.PortPair{"3000": {PortA: 18002, PortB: 18003}}, ActiveSlot: state.SlotGreen},
			Backend:   b,
			Image:     "ghcr.io/example/solo:v1",
			Slot:      state.SlotGreen,
			HostPorts: map[int]int{3000: 18003},
		}
		units, err := RenderApp(opts)
		if err != nil {
			t.Fatalf("RenderApp: %v", err)
		}
		if err := ValidateRenderedUnits(opts, PhaseFinal, units); err != nil {
			t.Fatalf("ValidateRenderedUnits(solo) failed: %v", err)
		}
	})

	t.Run("repeated_section_headers_comments_and_line_continuations", func(t *testing.T) {
		opts := fullTestRenderOptions(t, false)
		units, err := RenderApp(opts)
		if err != nil {
			t.Fatalf("RenderApp: %v", err)
		}
		webFile := WebUnitFile("demo", state.SlotBlue)
		// Split [Container] across two headers, add #/; comments, and split Exec= with a line continuation.
		web := units[webFile]
		web = "# top comment\n; semicolon comment\n" + web
		web = strings.Replace(web, "Exec=serve ", "Exec=serve \\\n  ", 1)
		web = strings.Replace(web, "\nNoNewPrivileges=true\n", "\n[Container]\n# merged container section\nNoNewPrivileges=true\n", 1)
		units[webFile] = restampContainer(web)
		if err := ValidateRenderedUnits(opts, PhaseFinal, units); err != nil {
			t.Fatalf("expected valid unit with repeated sections/comments/continuation, got: %v", err)
		}
	})
}

func TestValidateRenderedUnitsRejectsContainerMutations(t *testing.T) {
	baseOpts := fullTestRenderOptions(t, false)
	baseUnits, err := RenderApp(baseOpts)
	if err != nil {
		t.Fatalf("RenderApp: %v", err)
	}

	webFile := WebUnitFile("demo", state.SlotBlue)
	workerFile := WorkerUnitFile("demo", "jobs")
	addonFile := AddonUnitFile("demo", "pg")
	cronFile := CronUnitFile("demo", "nightly")
	egressFile := EgressUnitFile("demo")
	o11yFile := O11yUnitFile("demo")

	cases := []struct {
		name   string
		target string
		mutate func(string) string
	}{
		{
			name:   "wrong_uidmap",
			target: webFile,
			mutate: func(s string) string { return strings.Replace(s, "UIDMap=0:65537:65536", "UIDMap=0:1:65536", 1) },
		},
		{
			name:   "wrong_gidmap",
			target: webFile,
			mutate: func(s string) string { return strings.Replace(s, "GIDMap=0:65537:65536", "GIDMap=0:1:65536", 1) },
		},
		{
			name:   "duplicate_nonewprivileges",
			target: webFile,
			mutate: func(s string) string { return appendToSection(s, "Container", "NoNewPrivileges=false") },
		},
		{
			name:   "empty_reset_uidmap",
			target: webFile,
			mutate: func(s string) string { return appendToSection(s, "Container", "UIDMap=") },
		},
		{
			name:   "duplicate_identical_volume",
			target: webFile,
			mutate: func(s string) string {
				return appendToSection(s, "Container", "Volume=/var/lib/sublet/apps/demo/volumes/data:/data")
			},
		},
		{
			name:   "duplicate_identical_secret",
			target: webFile,
			mutate: func(s string) string {
				return appendToSection(s, "Container", "Secret=sublet_demo_DB_PASS_v3_deadbeef,type=env,target=DB_PASS")
			},
		},
		{
			name:   "duplicate_identical_add_capability_egress",
			target: egressFile,
			mutate: func(s string) string { return appendToSection(s, "Container", "AddCapability=NET_BIND_SERVICE") },
		},
		{
			name:   "privileged_true",
			target: webFile,
			mutate: func(s string) string { return appendToSection(s, "Container", "Privileged=true") },
		},
		{
			name:   "security_label_disable_yes",
			target: webFile,
			mutate: func(s string) string { return appendToSection(s, "Container", "SecurityLabelDisable=yes") },
		},
		{
			name:   "userns_host",
			target: webFile,
			mutate: func(s string) string { return appendToSection(s, "Container", "UserNS=host") },
		},
		{
			name:   "userns_auto",
			target: webFile,
			mutate: func(s string) string { return appendToSection(s, "Container", "UserNS=auto") },
		},
		{
			name:   "add_capability_on_app",
			target: webFile,
			mutate: func(s string) string { return appendToSection(s, "Container", "AddCapability=NET_BIND_SERVICE") },
		},
		{
			name:   "extra_add_capability_on_egress",
			target: egressFile,
			mutate: func(s string) string { return appendToSection(s, "Container", "AddCapability=SYS_ADMIN") },
		},
		{
			name:   "add_capability_on_o11y",
			target: o11yFile,
			mutate: func(s string) string { return appendToSection(s, "Container", "AddCapability=NET_BIND_SERVICE") },
		},
		{
			name:   "missing_readonly_on_egress",
			target: egressFile,
			mutate: func(s string) string { return removeLinesWithPrefix(s, "ReadOnly=") },
		},
		{
			name:   "missing_drop_capability_on_o11y",
			target: o11yFile,
			mutate: func(s string) string { return removeLinesWithPrefix(s, "DropCapability=") },
		},
		{
			name:   "image_on_sidecar",
			target: egressFile,
			mutate: func(s string) string { return appendToSection(s, "Container", "Image=alpine:latest") },
		},
		{
			name:   "rootfs_on_app",
			target: webFile,
			mutate: func(s string) string { return appendToSection(s, "Container", "Rootfs=/var/lib/sublet/egress/rootfs") },
		},
		{
			name:   "missing_pull_never_when_local_image",
			target: webFile,
			mutate: func(s string) string { return removeLinesWithPrefix(s, "Pull=") },
		},
		{
			name:   "unexpected_pull_on_addon",
			target: addonFile,
			mutate: func(s string) string { return appendToSection(s, "Container", "Pull=never") },
		},
		{
			name:   "mismatched_secret_multiset",
			target: webFile,
			mutate: func(s string) string {
				return strings.Replace(s, "sublet_demo_DB_PASS_v3_deadbeef", "sublet_demo_DB_PASS_v2_wrong", 1)
			},
		},
		{
			name:   "secret_on_addon",
			target: addonFile,
			mutate: func(s string) string {
				return appendToSection(s, "Container", "Secret=sublet_demo_DB_PASS_v3_deadbeef,type=env,target=DB_PASS")
			},
		},
		{
			name:   "missing_network",
			target: webFile,
			mutate: func(s string) string { return removeLinesWithPrefix(s, "Network=") },
		},
		{
			name:   "network_host",
			target: webFile,
			mutate: func(s string) string { return strings.Replace(s, "Network=app_demo_net.network", "Network=host", 1) },
		},
		{
			name:   "podman_args",
			target: webFile,
			mutate: func(s string) string { return appendToSection(s, "Container", "PodmanArgs=--privileged") },
		},
		{
			name:   "global_args",
			target: webFile,
			mutate: func(s string) string { return appendToSection(s, "Container", "GlobalArgs=--root=/tmp") },
		},
		{
			name:   "mount_directive",
			target: webFile,
			mutate: func(s string) string {
				return appendToSection(s, "Container", "Mount=type=bind,src=/etc,dst=/host-etc")
			},
		},
		{
			name:   "volume_outside_volume_dir",
			target: webFile,
			mutate: func(s string) string {
				return strings.Replace(s, "/var/lib/sublet/apps/demo/volumes/data:/data", "/etc/passwd:/data", 1)
			},
		},
		{
			name:   "unexpected_sidecar_mount_host",
			target: egressFile,
			mutate: func(s string) string { return appendToSection(s, "Container", "Volume=/etc:/etc:ro") },
		},
		{
			name:   "unexpected_sidecar_mount_container_side",
			target: o11yFile,
			mutate: func(s string) string { return strings.Replace(s, ":/sublet:ro", ":/sublet:rw", 1) },
		},
		{
			name:   "egress_entrypoint_mismatch",
			target: egressFile,
			mutate: func(s string) string { return strings.Replace(s, "_egress-sidecar", "_other-cmd", 1) },
		},
		{
			name:   "o11y_entrypoint_mismatch",
			target: o11yFile,
			mutate: func(s string) string { return strings.Replace(s, "/metrics", "/wrong", 1) },
		},
		{
			name:   "non_loopback_publish_port",
			target: webFile,
			mutate: func(s string) string { return strings.Replace(s, "127.0.0.1:18002:8080", "0.0.0.0:18002:8080", 1) },
		},
		{
			name:   "publish_port_on_worker",
			target: workerFile,
			mutate: func(s string) string { return appendToSection(s, "Container", "PublishPort=127.0.0.1:19999:8080") },
		},
		{
			name:   "publish_port_on_addon",
			target: addonFile,
			mutate: func(s string) string { return appendToSection(s, "Container", "PublishPort=127.0.0.1:15432:5432") },
		},
		{
			name:   "publish_port_on_sidecar",
			target: egressFile,
			mutate: func(s string) string { return appendToSection(s, "Container", "PublishPort=127.0.0.1:19443:443") },
		},
		{
			name:   "blank_entrypoint",
			target: webFile,
			mutate: func(s string) string {
				return appendToSection(removeLinesWithPrefix(s, "Entrypoint="), "Container", "Entrypoint=")
			},
		},
		{
			name:   "unexpected_entrypoint_when_unset",
			target: workerFile,
			mutate: func(s string) string { return appendToSection(s, "Container", `Entrypoint=["/bin/sh"]`) },
		},
		{
			name:   "unescaped_percent_in_exec",
			target: webFile,
			mutate: func(s string) string { return strings.Replace(s, "--pct=100%%", "--pct=100%n", 1) },
		},
		{
			name:   "web_command_mismatch",
			target: webFile,
			mutate: func(s string) string { return strings.Replace(s, "Exec=serve ", "Exec=hack ", 1) },
		},
		{
			name:   "addon_command_mismatch",
			target: addonFile,
			mutate: func(s string) string { return strings.Replace(s, "max_connections=50", "max_connections=99", 1) },
		},
		{
			name:   "cron_missing_oneshot",
			target: cronFile,
			mutate: func(s string) string { return strings.Replace(s, "Type=oneshot", "Type=simple", 1) },
		},
		{
			name:   "injected_service_exec_start",
			target: webFile,
			mutate: func(s string) string { return appendToSection(s, "Service", "ExecStart=/bin/false") },
		},
		{
			name:   "injected_service_exec_start_pre",
			target: webFile,
			mutate: func(s string) string { return appendToSection(s, "Service", "ExecStartPre=/bin/evil") },
		},
		{
			name:   "injected_container_environment",
			target: webFile,
			mutate: func(s string) string { return appendToSection(s, "Container", "Environment=INJECTED=value") },
		},
		{
			name:   "injected_container_network_alias",
			target: webFile,
			mutate: func(s string) string { return appendToSection(s, "Container", "NetworkAlias=evil") },
		},
		{
			name:   "injected_container_tmpfs",
			target: webFile,
			mutate: func(s string) string { return appendToSection(s, "Container", "Tmpfs=/mnt:rw,exec") },
		},
		{
			name:   "injected_container_sysctl",
			target: webFile,
			mutate: func(s string) string { return appendToSection(s, "Container", "Sysctl=net.ipv4.ip_forward=1") },
		},
		{
			name:   "injected_container_label",
			target: webFile,
			mutate: func(s string) string { return appendToSection(s, "Container", "Label=extra=1") },
		},
		{
			name:   "injected_unit_requires",
			target: webFile,
			mutate: func(s string) string { return appendToSection(s, "Unit", "Requires=evil.service") },
		},
		{
			name:   "injected_unit_on_failure",
			target: webFile,
			mutate: func(s string) string { return appendToSection(s, "Unit", "OnFailure=evil.service") },
		},
		{
			name:   "injected_unknown_section",
			target: webFile,
			mutate: func(s string) string { return s + "\n[X-Evil]\nFoo=bar\n" },
		},
		{
			name:   "removed_tmpfs_tmp",
			target: webFile,
			mutate: func(s string) string { return removeLinesWithPrefix(s, "Tmpfs=/tmp:") },
		},
		{
			name:   "removed_tmpfs_run",
			target: webFile,
			mutate: func(s string) string { return removeLinesWithPrefix(s, "Tmpfs=/run:") },
		},
		{
			name:   "removed_web_network_alias",
			target: webFile,
			mutate: func(s string) string { return removeLinesWithPrefix(s, "NetworkAlias=web") },
		},
		{
			name:   "removed_o11y_network_alias",
			target: o11yFile,
			mutate: func(s string) string { return removeLinesWithPrefix(s, "NetworkAlias=otel") },
		},
		{
			name:   "removed_addon_network_alias",
			target: addonFile,
			mutate: func(s string) string { return removeLinesWithPrefix(s, "NetworkAlias=pg") },
		},
		{
			name:   "removed_otel_service_name_env",
			target: webFile,
			mutate: func(s string) string { return removeLinesWithPrefix(s, "Environment=OTEL_SERVICE_NAME=") },
		},
		{
			name:   "removed_log_opt_path",
			target: webFile,
			mutate: func(s string) string { return removeLinesWithPrefix(s, "LogOpt=path=") },
		},
		{
			name:   "removed_unit_wants",
			target: webFile,
			mutate: func(s string) string { return removeLinesWithPrefix(s, "Wants=") },
		},
		{
			name:   "removed_unit_after",
			target: webFile,
			mutate: func(s string) string { return removeLinesWithPrefix(s, "After=") },
		},
		{
			name:   "removed_service_umask",
			target: webFile,
			mutate: func(s string) string { return removeLinesWithPrefix(s, "UMask=") },
		},
		{
			name:   "injected_sidecar_exec_start",
			target: egressFile,
			mutate: func(s string) string { return appendToSection(s, "Service", "ExecStart=/bin/sh") },
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			units := maps.Clone(baseUnits)
			units[tc.target] = restampContainer(tc.mutate(units[tc.target]))
			err := ValidateRenderedUnits(baseOpts, PhaseFinal, units)
			if err == nil {
				t.Fatalf("expected validation failure for %s, got nil", tc.name)
			}
			if strings.Contains(err.Error(), UnitHashLabel) {
				t.Fatalf("mutation %s was masked by unit_hash error: %v", tc.name, err)
			}
		})
	}
}

func TestValidateRenderedUnitsRejectsPhaseTopologyTimerNetworkHashAndParserErrors(t *testing.T) {
	finalOpts := fullTestRenderOptions(t, false)
	finalUnits, err := RenderApp(finalOpts)
	if err != nil {
		t.Fatalf("RenderApp: %v", err)
	}
	candOpts := fullTestRenderOptions(t, true)
	candUnits, err := RenderCandidate(candOpts)
	if err != nil {
		t.Fatalf("RenderCandidate: %v", err)
	}

	t.Run("phase_omit_web_autostart_mismatch", func(t *testing.T) {
		if err := ValidateRenderedUnits(finalOpts, PhaseCandidate, candUnits); err == nil {
			t.Fatal("expected error when PhaseCandidate has OmitWebAutostart=false")
		}
		if err := ValidateRenderedUnits(candOpts, PhaseFinal, finalUnits); err == nil {
			t.Fatal("expected error when PhaseFinal has OmitWebAutostart=true")
		}
		if err := ValidateRenderedUnits(finalOpts, RenderPhase(0), finalUnits); err == nil {
			t.Fatal("expected error for invalid RenderPhase(0)")
		}
	})

	t.Run("invalid_host_port_and_relative_volume_dir", func(t *testing.T) {
		badPort := finalOpts
		badPort.HostPorts = map[int]int{8080: 0}
		if err := ValidateRenderedUnits(badPort, PhaseFinal, finalUnits); err == nil {
			t.Fatal("expected error for HostPorts[8080]=0")
		}
		badVol := finalOpts
		badVol.VolumeDir = "relative/volumes"
		if err := ValidateRenderedUnits(badVol, PhaseFinal, finalUnits); err == nil {
			t.Fatal("expected error for relative VolumeDir")
		}
	})

	t.Run("worker_present_in_candidate_phase", func(t *testing.T) {
		units := maps.Clone(candUnits)
		wk := WorkerUnitFile("demo", "jobs")
		units[wk] = finalUnits[wk]
		if err := ValidateRenderedUnits(candOpts, PhaseCandidate, units); err == nil {
			t.Fatal("expected error for worker unit in candidate phase")
		}
	})

	t.Run("unexpected_extra_and_missing_unit", func(t *testing.T) {
		extra := maps.Clone(finalUnits)
		extra["app_other_web-blue.container"] = finalUnits[WebUnitFile("demo", state.SlotBlue)]
		if err := ValidateRenderedUnits(finalOpts, PhaseFinal, extra); err == nil {
			t.Fatal("expected error for unexpected cross-app unit")
		}
		missing := maps.Clone(finalUnits)
		delete(missing, AddonUnitFile("demo", "pg"))
		if err := ValidateRenderedUnits(finalOpts, PhaseFinal, missing); err == nil {
			t.Fatal("expected error for missing addon unit")
		}
	})

	t.Run("install_section_phase_and_role_rules", func(t *testing.T) {
		webFile := WebUnitFile("demo", state.SlotBlue)
		// Candidate web with [Install]
		cUnits := maps.Clone(candUnits)
		cUnits[webFile] += "\n[Install]\nWantedBy=default.target\n"
		if err := ValidateRenderedUnits(candOpts, PhaseCandidate, cUnits); err == nil {
			t.Fatal("expected error for candidate web with [Install]")
		}
		// Final web missing [Install]
		fUnits := maps.Clone(finalUnits)
		fUnits[webFile] = setUnitAutostart(fUnits[webFile], false)
		if err := ValidateRenderedUnits(finalOpts, PhaseFinal, fUnits); err == nil {
			t.Fatal("expected error for final web missing [Install]")
		}
		// Cron container with [Install]
		cronUnits := maps.Clone(finalUnits)
		cronFile := CronUnitFile("demo", "nightly")
		cronUnits[cronFile] += "\n[Install]\nWantedBy=default.target\n"
		if err := ValidateRenderedUnits(finalOpts, PhaseFinal, cronUnits); err == nil {
			t.Fatal("expected error for cron container with [Install]")
		}
	})

	t.Run("network_unit_invariants", func(t *testing.T) {
		netFile := NetworkUnitFile("demo")
		u := maps.Clone(finalUnits)
		u[netFile] = removeLinesWithPrefix(u[netFile], "Options=")
		if err := ValidateRenderedUnits(finalOpts, PhaseFinal, u); err == nil {
			t.Fatal("expected error for .network missing isolate=strict")
		}
	})

	t.Run("cron_timer_invariants", func(t *testing.T) {
		timerFile := CronTimerName("demo", "nightly")
		u1 := maps.Clone(finalUnits)
		u1[timerFile] = strings.Replace(u1[timerFile], "app_demo_cron-nightly.service", "app_demo_cron-other.service", 1)
		if err := ValidateRenderedUnits(finalOpts, PhaseFinal, u1); err == nil {
			t.Fatal("expected error for cron timer targeting wrong service")
		}
		u2 := maps.Clone(finalUnits)
		u2[timerFile] = removeLinesWithPrefix(u2[timerFile], "Persistent=")
		if err := ValidateRenderedUnits(finalOpts, PhaseFinal, u2); err == nil {
			t.Fatal("expected error for cron timer missing Persistent=true")
		}
		u3 := maps.Clone(finalUnits)
		u3[timerFile] = appendToSection(u3[timerFile], "Timer", "OnBootSec=1min")
		if err := ValidateRenderedUnits(finalOpts, PhaseFinal, u3); err == nil {
			t.Fatal("expected error for cron timer with injected OnBootSec=1min")
		}
	})

	t.Run("unit_hash_mismatch_duplicate_wrong_section_and_reset", func(t *testing.T) {
		webFile := WebUnitFile("demo", state.SlotBlue)
		// Stale hash
		u1 := maps.Clone(finalUnits)
		u1[webFile] = strings.Replace(u1[webFile], "Label=sublet.unit_hash=", "Label=sublet.unit_hash=0000", 1)
		if err := ValidateRenderedUnits(finalOpts, PhaseFinal, u1); err == nil {
			t.Fatal("expected error for stale unit_hash")
		}
		// Duplicate hash
		u2 := maps.Clone(finalUnits)
		u2[webFile] = appendToSection(u2[webFile], "Container", "Label=sublet.unit_hash="+UnitHash(u2[webFile]))
		if err := ValidateRenderedUnits(finalOpts, PhaseFinal, u2); err == nil {
			t.Fatal("expected error for duplicate unit_hash")
		}
		// Wrong section ([Service])
		u3 := maps.Clone(finalUnits)
		stripped := removeLinesWithPrefix(u3[webFile], "Label=sublet.unit_hash=")
		u3[webFile] = appendToSection(stripped, "Service", "Label=sublet.unit_hash="+UnitHash(stripped))
		if err := ValidateRenderedUnits(finalOpts, PhaseFinal, u3); err == nil {
			t.Fatal("expected error for unit_hash in [Service]")
		}
		// Empty Label= reset
		u4 := maps.Clone(finalUnits)
		u4[webFile] = restampContainer(appendToSection(u4[webFile], "Container", "Label="))
		if err := ValidateRenderedUnits(finalOpts, PhaseFinal, u4); err == nil {
			t.Fatal("expected error for empty Label= reset")
		}
	})

	t.Run("ini_parser_malformed_inputs", func(t *testing.T) {
		webFile := WebUnitFile("demo", state.SlotBlue)
		badUnits := []string{
			"KeyBeforeSection=1\n" + finalUnits[webFile],
			"[Unclosed\nKey=val\n",
			"[Unit]\nMissingEqualsLine\n",
			finalUnits[webFile] + "TrailingContinuation=abc\\",
			strings.ReplaceAll(finalUnits[webFile], "\n", "\r\n"),
		}
		for i, bad := range badUnits {
			u := maps.Clone(finalUnits)
			u[webFile] = bad
			if err := ValidateRenderedUnits(finalOpts, PhaseFinal, u); err == nil {
				t.Fatalf("malformed INI case %d unexpectedly passed", i)
			}
		}
	})

	t.Run("secret_hygiene_never_leaks_secret_or_env_values", func(t *testing.T) {
		webFile := WebUnitFile("demo", state.SlotBlue)
		u := maps.Clone(finalUnits)
		u[webFile] = restampContainer(removeLinesWithPrefix(u[webFile], "Secret="))
		err := ValidateRenderedUnits(finalOpts, PhaseFinal, u)
		if err == nil {
			t.Fatal("expected error for missing Secret= lines")
		}
		msg := err.Error()
		for _, sensitive := range []string{
			"sublet_demo_DB_PASS_v3_deadbeef",
			"sublet_demo_API_KEY_v1_cafebabe",
			"DB_PASS",
			"API_KEY",
			"super-sensitive-env-value-999",
		} {
			if strings.Contains(msg, sensitive) {
				t.Fatalf("validation error leaked sensitive string %q: %s", sensitive, msg)
			}
		}

		// Also verify Environment= mismatch never leaks env values.
		uEnv := maps.Clone(finalUnits)
		uEnv[webFile] = restampContainer(strings.Replace(uEnv[webFile], "super-sensitive-env-value-999", "mutated-secret-env-value-000", 1))
		envErr := ValidateRenderedUnits(finalOpts, PhaseFinal, uEnv)
		if envErr == nil {
			t.Fatal("expected error for altered Environment= value")
		}
		for _, sensitive := range []string{"super-sensitive-env-value-999", "mutated-secret-env-value-000", "APP_SECRET_ENV"} {
			if strings.Contains(envErr.Error(), sensitive) {
				t.Fatalf("Environment= validation error leaked sensitive string %q: %v", sensitive, envErr)
			}
		}
	})
}

func TestAddonSecretEnvRenderingAndValidation(t *testing.T) {
	opts := fullTestRenderOptions(t, false)
	pg := opts.Manifest.Addons["pg"]
	pg.SecretRefs = map[string]string{"POSTGRES_PASSWORD": "DB_PASS"}
	pg.ReadOnly = true
	pg.CapDrop = []string{"ALL"}
	opts.Manifest.Addons["pg"] = pg

	units, err := RenderApp(opts)
	if err != nil {
		t.Fatalf("RenderApp with addon secret refs: %v", err)
	}
	pgFile := AddonUnitFile("demo", "pg")
	pgUnit := units[pgFile]
	wantSecretLine := "Secret=sublet_demo_DB_PASS_v3_deadbeef,type=env,target=POSTGRES_PASSWORD"
	if !strings.Contains(pgUnit, wantSecretLine) {
		t.Fatalf("addon unit missing %q:\n%s", wantSecretLine, pgUnit)
	}
	if !strings.Contains(pgUnit, "ReadOnly=true") || !strings.Contains(pgUnit, "DropCapability=ALL") {
		t.Fatalf("addon unit missing ReadOnly=true / DropCapability=ALL:\n%s", pgUnit)
	}
	if strings.Contains(pgUnit, "API_KEY") {
		t.Fatalf("addon unit unexpectedly received unreferenced app secret API_KEY:\n%s", pgUnit)
	}
	if err := ValidateRenderedUnits(opts, PhaseFinal, units); err != nil {
		t.Fatalf("ValidateRenderedUnits failed for valid addon secret refs + hardening: %v", err)
	}

	// Injecting an unreferenced app secret into the addon unit must fail validation.
	withExtra := maps.Clone(units)
	withExtra[pgFile] = restampContainer(appendToSection(pgUnit, "Container", "Secret=sublet_demo_API_KEY_v1_cafebabe,type=env,target=API_KEY"))
	if err := ValidateRenderedUnits(opts, PhaseFinal, withExtra); err == nil {
		t.Fatal("expected validation failure when addon unit contains unreferenced app secret")
	}

	// Removing the declared secret ref from the addon unit must fail validation.
	withMissing := maps.Clone(units)
	withMissing[pgFile] = restampContainer(removeLinesWithPrefix(pgUnit, "Secret="))
	if err := ValidateRenderedUnits(opts, PhaseFinal, withMissing); err == nil {
		t.Fatal("expected validation failure when addon unit omits declared secret")
	}

	// Removing ReadOnly=true or DropCapability=ALL must fail validation.
	noRO := maps.Clone(units)
	noRO[pgFile] = restampContainer(removeLinesWithPrefix(pgUnit, "ReadOnly="))
	if err := ValidateRenderedUnits(opts, PhaseFinal, noRO); err == nil {
		t.Fatal("expected validation failure when addon unit omits ReadOnly=true")
	}
	noCap := maps.Clone(units)
	noCap[pgFile] = restampContainer(removeLinesWithPrefix(pgUnit, "DropCapability="))
	if err := ValidateRenderedUnits(opts, PhaseFinal, noCap); err == nil {
		t.Fatal("expected validation failure when addon unit omits DropCapability=ALL")
	}

	// Fail closed in RenderApp when a referenced secret is missing from ActiveSecrets.
	missingOpts := opts
	missingMeta := *opts.Meta
	missingMeta.ActiveSecrets = map[string]string{"API_KEY": "sublet_demo_API_KEY_v1_cafebabe"}
	missingOpts.Meta = &missingMeta
	if _, err := RenderApp(missingOpts); err == nil || !strings.Contains(err.Error(), "DB_PASS") {
		t.Fatalf("RenderApp with missing addon secret = %v, want actionable error naming DB_PASS", err)
	}
	if err := ValidateRenderedUnits(missingOpts, PhaseFinal, units); err == nil || !strings.Contains(err.Error(), "DB_PASS") {
		t.Fatalf("ValidateRenderedUnits with missing addon secret = %v, want fail-closed error", err)
	}
}

func TestConfigFilesRenderingValidationAndReferencedConfigs(t *testing.T) {
	opts := fullTestRenderOptions(t, false)
	hashA := strings.Repeat("a", 64)
	hashB := strings.Repeat("b", 64)
	opts.ConfigDir = "/var/lib/sublet/apps/demo/configs"
	opts.DeployedFiles = map[string]string{
		"Caddyfile":     hashA,
		"pgbouncer.ini": hashB,
	}
	opts.Manifest.Web.ParsedFiles = []manifest.FileMount{
		{Source: "pgbouncer.ini", Target: "/etc/z/pgbouncer.ini"},
		{Source: "Caddyfile", Target: "/etc/a/Caddyfile"},
	}
	pg := opts.Manifest.Addons["pg"]
	pg.ParsedFiles = []manifest.FileMount{{Source: "pgbouncer.ini", Target: "/etc/pgbouncer/pgbouncer.ini"}}
	opts.Manifest.Addons["pg"] = pg

	units, err := RenderApp(opts)
	if err != nil {
		t.Fatalf("RenderApp with files: %v", err)
	}
	webFile := WebUnitFile("demo", state.SlotBlue)
	webUnit := units[webFile]
	wantA := "Volume=/var/lib/sublet/apps/demo/configs/" + hashA + ":/etc/a/Caddyfile:ro"
	wantB := "Volume=/var/lib/sublet/apps/demo/configs/" + hashB + ":/etc/z/pgbouncer.ini:ro"
	idxA := strings.Index(webUnit, wantA)
	idxB := strings.Index(webUnit, wantB)
	if idxA < 0 || idxB < 0 || idxA >= idxB {
		t.Fatalf("expected sorted config Volume= lines %q before %q in web unit:\n%s", wantA, wantB, webUnit)
	}
	if err := ValidateRenderedUnits(opts, PhaseFinal, units); err != nil {
		t.Fatalf("ValidateRenderedUnits failed for valid config files: %v", err)
	}

	// Reject cross-app config reference.
	crossApp := maps.Clone(units)
	crossApp[webFile] = restampContainer(strings.Replace(webUnit, "/apps/demo/configs/"+hashA, "/apps/other/configs/"+hashA, 1))
	if err := ValidateRenderedUnits(opts, PhaseFinal, crossApp); err == nil {
		t.Fatal("expected validation failure for cross-app config path")
	}

	// Reject disallowed mount options (:rw, :z, :Z, :U) and missing :ro.
	for _, badOpt := range []string{":rw", ":z", ":Z", ":U", ""} {
		tampered := maps.Clone(units)
		tampered[webFile] = restampContainer(strings.Replace(webUnit, ":/etc/a/Caddyfile:ro", ":/etc/a/Caddyfile"+badOpt, 1))
		if err := ValidateRenderedUnits(opts, PhaseFinal, tampered); err == nil {
			t.Fatalf("expected validation failure for mount option %q", badOpt)
		}
	}

	// Reject extra undeclared config mount.
	extra := maps.Clone(units)
	extra[webFile] = restampContainer(appendToSection(webUnit, "Container", "Volume=/var/lib/sublet/apps/demo/configs/"+strings.Repeat("c", 64)+":/etc/extra.conf:ro"))
	if err := ValidateRenderedUnits(opts, PhaseFinal, extra); err == nil {
		t.Fatal("expected validation failure for extra undeclared config mount")
	}

	// Fail closed when DeployedFiles is missing a hash.
	missingOpts := opts
	missingOpts.DeployedFiles = map[string]string{"Caddyfile": hashA}
	if _, err := RenderApp(missingOpts); err == nil {
		t.Fatal("expected RenderApp to fail closed on missing DeployedFiles hash")
	}
	if err := ValidateRenderedUnits(missingOpts, PhaseFinal, units); err == nil {
		t.Fatal("expected ValidateRenderedUnits to fail closed on missing DeployedFiles hash")
	}

	// ReferencedConfigs scans on-disk units and matches only exact configDir prefix + 64-hex + :ro.
	unitDir := t.TempDir()
	for name, content := range units {
		if strings.HasSuffix(name, ".container") {
			if err := os.WriteFile(filepath.Join(unitDir, name), []byte(content), 0o640); err != nil {
				t.Fatal(err)
			}
		}
	}
	gotRefs, err := ReferencedConfigs(unitDir, "demo", opts.ConfigDir)
	if err != nil {
		t.Fatalf("ReferencedConfigs: %v", err)
	}
	if !slices.Equal(gotRefs, []string{hashA, hashB}) {
		t.Fatalf("ReferencedConfigs = %v, want [%s %s]", gotRefs, hashA, hashB)
	}
	// Wrong configDir prefix must return empty (exact prefix match).
	otherRefs, err := ReferencedConfigs(unitDir, "demo", "/var/lib/sublet/apps/other/configs")
	if err != nil {
		t.Fatalf("ReferencedConfigs other dir: %v", err)
	}
	if len(otherRefs) != 0 {
		t.Fatalf("expected 0 refs for other configDir, got %v", otherRefs)
	}
}

func TestAddonHealthcheckAndDeployTimeoutLeaveAddonQuadletByteIdentical(t *testing.T) {
	optsBase := fullTestRenderOptions(t, false)
	unitsBase, err := RenderApp(optsBase)
	if err != nil {
		t.Fatalf("RenderApp base: %v", err)
	}

	optsWithHC := fullTestRenderOptions(t, false)
	pg := optsWithHC.Manifest.Addons["pg"]
	pg.Healthcheck = manifest.Command{Argv: []string{"pg_isready", "-h", "127.0.0.1", "-U", "postgres"}}
	optsWithHC.Manifest.Addons["pg"] = pg
	optsWithHC.Manifest.Deploy.DeployTimeout = "120s"

	unitsWithHC, err := RenderApp(optsWithHC)
	if err != nil {
		t.Fatalf("RenderApp with healthcheck: %v", err)
	}

	pgFile := AddonUnitFile("demo", "pg")
	if unitsBase[pgFile] != unitsWithHC[pgFile] {
		t.Fatalf("addon Quadlet changed when healthcheck/deploy_timeout changed:\n--- base ---\n%s\n--- with healthcheck ---\n%s", unitsBase[pgFile], unitsWithHC[pgFile])
	}
}
