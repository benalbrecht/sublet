package main

import (
	"context"
	"encoding/json/v2"
	"io"
	"strings"
	"testing"

	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/diagnose"
	"github.com/benalbrecht/sublet/internal/doctor"
	"github.com/benalbrecht/sublet/internal/state"
)

type doctorFakeSSH struct {
	responses map[string]backend.Result
	errs      map[string]error
}

func (f *doctorFakeSSH) SyncSource(_ context.Context, _, _, _ string) (int64, error) { return 0, nil }
func (f *doctorFakeSSH) SyncSourceWithLinkDest(_ context.Context, _, _, _, _ string) (int64, error) {
	return 0, nil
}
func (f *doctorFakeSSH) Run(_ context.Context, target string, _ io.Reader, args ...string) (backend.Result, error) {
	key := target + " " + strings.Join(args, " ")
	return f.responses[key], f.errs[key]
}

func TestDoctorRemoteHostAndFixCLI(t *testing.T) {
	c, _, _, stdout, _ := newTestCLI(t)
	runtimeReport, err := json.Marshal(doctor.Report{
		Checks: []doctor.CheckResult{
			{Name: "nftables-egress", Status: doctor.StatusWarn, Message: "run as root"},
			{Name: "probe-linger", Status: doctor.StatusOK, Message: "runtime bus ok"},
			{Name: "probe-egress-block", Status: doctor.StatusOK, Message: "rejected"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	builderReport, err := json.Marshal(doctor.Report{
		Checks: []doctor.CheckResult{
			{Name: "storage-builder", Status: doctor.StatusOK, Message: "native overlayfs"},
			{Name: "probe-linger-builder", Status: doctor.StatusOK, Message: "builder bus ok"},
			{Name: "probe-podman-builder", Status: doctor.StatusOK, Message: "builder unshare ok"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	const proto = "env SUBLET_NO_REMOTE=1 SUBLET_CLI_PROTOCOL=2 "
	c.sshFactory = func(_ int) sshRunner {
		return &doctorFakeSSH{
			responses: map[string]backend.Result{
				"sublet-builder@paas.example.com " + proto + "sublet --version":                             {Stdout: "sublet " + version + "\n"},
				"sublet-builder@paas.example.com rsync --version":                                           {Stdout: "rsync 3.4\n"},
				"sublet-runtime@paas.example.com " + proto + "sublet --version":                             {Stdout: "sublet " + version + "\n"},
				"sublet-runtime@paas.example.com rsync --version":                                           {Stdout: "rsync 3.4\n"},
				"sublet-runtime@paas.example.com " + proto + "sublet doctor --scope runtime --json --probe": {Stdout: string(runtimeReport) + "\n"},
				"sublet-builder@paas.example.com " + proto + "sublet doctor --scope builder --json --probe": {Stdout: string(builderReport) + "\n"},
			},
			errs: map[string]error{},
		}
	}

	if err := c.run(t.Context(), []string{"doctor", "--host", "paas.example.com", "--probe", "--json"}); err != nil {
		t.Fatalf("doctor --host --probe failed: %v\nstdout=%s", err, stdout.String())
	}
	var got doctor.Report
	if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal remote doctor json: %v\n%s", err, stdout.String())
	}
	seen := map[string]doctor.Status{}
	for _, chk := range got.Checks {
		seen[chk.Name] = chk.Status
	}
	for _, want := range []string{"ssh-builder", "ssh-runtime", "version-parity", "probe-linger", "probe-egress-block", "storage-builder", "probe-linger-builder", "probe-podman-builder"} {
		if seen[want] != doctor.StatusOK {
			t.Errorf("check %q = %q, want ok (all: %+v)", want, seen[want], got.Checks)
		}
	}

	// Non-probe --host must still run --scope builder (without --probe) so storage-builder is checked once.
	builderStaticReport, err := json.Marshal(doctor.Report{
		Checks: []doctor.CheckResult{
			{Name: "storage-builder", Status: doctor.StatusOK, Message: "native overlayfs"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	c.sshFactory = func(_ int) sshRunner {
		return &doctorFakeSSH{
			responses: map[string]backend.Result{
				"sublet-builder@paas.example.com " + proto + "sublet --version":                     {Stdout: "sublet " + version + "\n"},
				"sublet-builder@paas.example.com rsync --version":                                   {Stdout: "rsync 3.4\n"},
				"sublet-runtime@paas.example.com " + proto + "sublet --version":                     {Stdout: "sublet " + version + "\n"},
				"sublet-runtime@paas.example.com rsync --version":                                   {Stdout: "rsync 3.4\n"},
				"sublet-runtime@paas.example.com " + proto + "sublet doctor --scope runtime --json": {Stdout: string(runtimeReport) + "\n"},
				"sublet-builder@paas.example.com " + proto + "sublet doctor --scope builder --json": {Stdout: string(builderStaticReport) + "\n"},
			},
			errs: map[string]error{},
		}
	}
	stdout.Reset()
	if err := c.run(t.Context(), []string{"doctor", "--host", "paas.example.com", "--json"}); err != nil {
		t.Fatalf("doctor --host (non-probe) failed: %v\nstdout=%s", err, stdout.String())
	}
	var gotStatic doctor.Report
	if err := json.Unmarshal(stdout.Bytes(), &gotStatic); err != nil {
		t.Fatalf("unmarshal non-probe remote doctor json: %v\n%s", err, stdout.String())
	}
	storageBuilderCount := 0
	for _, chk := range gotStatic.Checks {
		if chk.Name == "storage-builder" && chk.Status == doctor.StatusOK {
			storageBuilderCount++
		}
	}
	if storageBuilderCount != 1 {
		t.Fatalf("non-probe doctor --host storage-builder ok count = %d, want 1 (all: %+v)", storageBuilderCount, gotStatic.Checks)
	}

	// --fix + --host must be rejected.
	if err := c.run(t.Context(), []string{"doctor", "--fix", "--host", "paas.example.com"}); err == nil {
		t.Fatal("expected --fix --host to fail")
	}

	// --fix --dry-run succeeds and prints planned actions.
	stdout.Reset()
	if err := c.run(t.Context(), []string{"doctor", "--fix", "--dry-run"}); err != nil {
		t.Fatalf("doctor --fix --dry-run: %v", err)
	}
	if !strings.Contains(stdout.String(), "[PLANNED]") {
		t.Fatalf("unexpected dry-run output: %q", stdout.String())
	}

	// remote diagnose --host forwards via parsed-command SSH passthrough.
	var gotDiag backend.Cmd
	c.passthrough = func(_ context.Context, cmd backend.Cmd) error {
		gotDiag = cmd
		_, _ = stdout.WriteString("App: web (id=1 status=running)\n")
		return nil
	}
	stdout.Reset()
	if err := c.run(t.Context(), []string{"diagnose", "--host", "paas.example.com", "-a", "web"}); err != nil {
		t.Fatalf("diagnose --host failed: %v\nstdout=%s", err, stdout.String())
	}
	if gotDiag.Name != "ssh" || !strings.Contains(strings.Join(gotDiag.Args, " "), "diagnose") || !strings.Contains(strings.Join(gotDiag.Args, " "), "-a") {
		t.Fatalf("unexpected remote diagnose passthrough cmd: %+v", gotDiag)
	}
	if !strings.Contains(stdout.String(), "App: web") {
		t.Fatalf("unexpected diagnose output: %q", stdout.String())
	}
}

func TestPrintDiagnoseReportRolesAndMultiRouter(t *testing.T) {
	c, _, _, stdout, _ := newTestCLI(t)
	rep := &diagnose.Report{
		App: "multi",
		OK:  true,
		State: diagnose.StateHop{
			ID:            1,
			DesiredStatus: state.StatusRunning,
			ActiveSlot:    state.SlotBlue,
			ActivePorts:   map[int]int{8080: 18002, 9000: 18004, 9001: 18006},
			UIDOffset:     1,
			SubIDOK:       true,
			SubIDMessage:  "subuid/subgid starts match",
		},
		ManifestCheck: diagnose.HopStatus{OK: true, Message: "active release manifest valid"},
		QuadletCheck:  diagnose.HopStatus{OK: true, Message: "1 Quadlet unit(s) passed dry-run validation"},
		Loopback: []diagnose.LoopbackHop{
			{ContainerPort: 8080, HostPort: 18002, Roles: []string{"route"}, Kind: "tcp", URL: "tcp://127.0.0.1:18002", OK: true, Message: "TCP ok in 1ms"},
			{ContainerPort: 9000, HostPort: 18004, Roles: []string{"healthcheck", "metrics"}, Kind: "http", URL: "http://127.0.0.1:18004/healthz", OK: true, Message: "HTTP 200 in 2ms"},
		},
		Traefik: diagnose.TraefikHop{
			RoutePresent: true,
			OK:           true,
			Message:      "app-multi_0@file: enabled; app-multi_1@file: enabled",
			Routers: []diagnose.TraefikRouterHop{
				{Router: "app-multi_0@file", Domains: []string{"app.example.com"}, ContainerPort: 8080, OK: true, Message: "enabled (service=app-multi_0-blue)"},
				{Router: "app-multi_1@file", Domains: []string{"admin.example.com"}, ContainerPort: 9001, OK: true, Message: "enabled (service=app-multi_1-blue)"},
			},
		},
	}

	c.printDiagnoseReport(rep)
	out := stdout.String()
	if strings.Contains(out, "loopback:8080 [") {
		t.Fatalf("single routed port should not show role bracket:\n%s", out)
	}
	if !strings.Contains(out, "loopback:9000 [healthcheck,metrics]") {
		t.Fatalf("expected unrouted multi-role label in diagnose output:\n%s", out)
	}
	for _, want := range []string{
		"2 routers",
		"       [OK]   app-multi_0@file (app.example.com -> :8080): enabled (service=app-multi_0-blue)",
		"       [OK]   app-multi_1@file (admin.example.com -> :9001): enabled (service=app-multi_1-blue)",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("expected multi-line Traefik router output %q:\n%s", want, out)
		}
	}
}
