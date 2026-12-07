package main

import (
	"context"
	"encoding/json/v2"
	"io"
	"strings"
	"testing"

	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/doctor"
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
	c, baseDir, _, stdout, _ := newTestCLI(t)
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
	c.sshFactory = func(_ int) sshRunner {
		return &doctorFakeSSH{
			responses: map[string]backend.Result{
				"sublet-builder@paas.example.com sublet --version":                                                   {Stdout: "sublet " + version + "\n"},
				"sublet-builder@paas.example.com rsync --version":                                                    {Stdout: "rsync 3.4\n"},
				"sublet-runtime@paas.example.com sublet --version":                                                   {Stdout: "sublet " + version + "\n"},
				"sublet-runtime@paas.example.com rsync --version":                                                    {Stdout: "rsync 3.4\n"},
				"sublet-runtime@paas.example.com sublet doctor --dir " + baseDir + " --scope runtime --json --probe": {Stdout: string(runtimeReport) + "\n"},
				"sublet-builder@paas.example.com sublet doctor --dir " + baseDir + " --scope builder --json --probe": {Stdout: string(builderReport) + "\n"},
			},
			errs: map[string]error{},
		}
	}

	if err := c.run(t.Context(), []string{"doctor", "--dir", baseDir, "--host", "paas.example.com", "--probe", "--json"}); err != nil {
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
				"sublet-builder@paas.example.com sublet --version":                                           {Stdout: "sublet " + version + "\n"},
				"sublet-builder@paas.example.com rsync --version":                                            {Stdout: "rsync 3.4\n"},
				"sublet-runtime@paas.example.com sublet --version":                                           {Stdout: "sublet " + version + "\n"},
				"sublet-runtime@paas.example.com rsync --version":                                            {Stdout: "rsync 3.4\n"},
				"sublet-runtime@paas.example.com sublet doctor --dir " + baseDir + " --scope runtime --json": {Stdout: string(runtimeReport) + "\n"},
				"sublet-builder@paas.example.com sublet doctor --dir " + baseDir + " --scope builder --json": {Stdout: string(builderStaticReport) + "\n"},
			},
			errs: map[string]error{},
		}
	}
	stdout.Reset()
	if err := c.run(t.Context(), []string{"doctor", "--dir", baseDir, "--host", "paas.example.com", "--json"}); err != nil {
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

	// remote diagnose --host --json.
	diagPayload := `{"app":"web","ok":true,"state":{"id":1,"desired_status":"running","active_slot":"blue","active_port":18002,"uid_offset":1,"subid_ok":true,"subid_message":"ok"},"units":[],"quadlet_check":{"ok":true,"message":"ok"},"loopback":{"ok":true,"message":"HTTP 200"},"traefik":{"ok":true,"message":"enabled"}}`
	c.sshFactory = func(_ int) sshRunner {
		return &doctorFakeSSH{
			responses: map[string]backend.Result{
				"sublet-runtime@paas.example.com sublet diagnose --dir " + baseDir + " --json -a web": {Stdout: diagPayload + "\n"},
			},
			errs: map[string]error{},
		}
	}
	stdout.Reset()
	if err := c.run(t.Context(), []string{"diagnose", "--dir", baseDir, "--host", "paas.example.com", "-a", "web"}); err != nil {
		t.Fatalf("diagnose --host failed: %v\nstdout=%s", err, stdout.String())
	}
	if !strings.Contains(stdout.String(), "App: web") {
		t.Fatalf("unexpected diagnose output: %q", stdout.String())
	}
}
