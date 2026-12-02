package backendtest

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/benalbrecht/sublet/internal/backend"
)

func TestRunnerSystemdContainerAndNetworkModel(t *testing.T) {
	unitDir := t.TempDir()
	timerDir := t.TempDir()
	sd := backend.SystemdTarget{
		UserMode:   true,
		UnitDir:    unitDir,
		SystemdDir: timerDir,
	}

	r := NewRunner()
	r.BindSystemd(sd)

	if err := os.WriteFile(filepath.Join(unitDir, "app_demo_web-blue.container"), []byte(
		"[Container]\nImage=demo:v1\nLabel=sublet.unit_hash=hash-v1\n",
	), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(unitDir, "app_demo_net.network"), []byte("[Network]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(timerDir, "app_demo_cron-nightly.timer"), []byte("[Timer]\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Reload picks up .container, .network, and .timer units.
	if _, err := r.Run(t.Context(), sd.SystemctlCmd("daemon-reload")); err != nil {
		t.Fatalf("daemon-reload: %v", err)
	}

	// Absent container returns "no such container".
	if _, err := r.Run(t.Context(), backend.Cmd{
		Name: "podman",
		Args: []string{"inspect", "--format", `{{.State.Running}} {{index .Config.Labels "sublet.unit_hash"}}`, "systemd-app_demo_web-blue"},
	}); err == nil || !strings.Contains(err.Error(), "no such container") {
		t.Fatalf("expected no such container before start, got %v", err)
	}

	// Start web, network, and enable timer.
	if _, err := r.Run(t.Context(), sd.SystemctlCmd("start", "app_demo_net-network.service")); err != nil {
		t.Fatalf("start network: %v", err)
	}
	if _, err := r.Run(t.Context(), backend.Cmd{Name: "podman", Args: []string{"network", "exists", "app_demo_net"}}); err != nil {
		t.Fatalf("network exists after start: %v", err)
	}
	if _, err := r.Run(t.Context(), sd.SystemctlCmd("start", "app_demo_web-blue.service")); err != nil {
		t.Fatalf("start web: %v", err)
	}
	if _, err := r.Run(t.Context(), sd.SystemctlCmd("enable", "--now", "app_demo_cron-nightly.timer")); err != nil {
		t.Fatalf("enable timer: %v", err)
	}

	res, err := r.Run(t.Context(), backend.Cmd{
		Name: "podman",
		Args: []string{"inspect", "--format", `{{.State.Running}} {{index .Config.Labels "sublet.unit_hash"}}`, "systemd-app_demo_web-blue"},
	})
	if err != nil {
		t.Fatalf("inspect after start: %v", err)
	}
	if strings.TrimSpace(res.Stdout) != "true hash-v1" {
		t.Fatalf("inspect stdout = %q, want %q", res.Stdout, "true hash-v1")
	}

	// Updating unit file + daemon-reload does not change running container on `start`,
	// only on `restart`.
	if err := os.WriteFile(filepath.Join(unitDir, "app_demo_web-blue.container"), []byte(
		"[Container]\nImage=demo:v2\nLabel=sublet.unit_hash=hash-v2\n",
	), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Run(t.Context(), sd.SystemctlCmd("daemon-reload")); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Run(t.Context(), sd.SystemctlCmd("start", "app_demo_web-blue.service")); err != nil {
		t.Fatal(err)
	}
	cs, ok := r.Container("systemd-app_demo_web-blue")
	if !ok || cs.Labels["sublet.unit_hash"] != "hash-v1" {
		t.Fatalf("start on active unit should keep hash-v1, got %+v (ok=%v)", cs, ok)
	}
	if _, err := r.Run(t.Context(), sd.SystemctlCmd("restart", "app_demo_web-blue.service")); err != nil {
		t.Fatal(err)
	}
	cs, ok = r.Container("systemd-app_demo_web-blue")
	if !ok || cs.Labels["sublet.unit_hash"] != "hash-v2" {
		t.Fatalf("restart should pick up hash-v2, got %+v (ok=%v)", cs, ok)
	}

	// systemctl show reflects loaded/active state for services and timers.
	showRes, err := r.Run(t.Context(), sd.SystemctlCmd(
		"show", "--property=Id,LoadState,ActiveState,SubState",
		"app_demo_web-blue.service", "app_demo_cron-nightly.timer", "app_demo_web-green.service",
	))
	if err != nil {
		t.Fatalf("systemctl show: %v", err)
	}
	for _, want := range []string{
		"Id=app_demo_web-blue.service\nLoadState=loaded\nActiveState=active\nSubState=running\n",
		"Id=app_demo_cron-nightly.timer\nLoadState=loaded\nActiveState=active\nSubState=waiting\n",
		"Id=app_demo_web-green.service\nLoadState=not-found\nActiveState=inactive\nSubState=dead\n",
	} {
		if !strings.Contains(showRes.Stdout, want) {
			t.Fatalf("systemctl show missing %q in:\n%s", want, showRes.Stdout)
		}
	}

	// DropNetwork causes `podman network exists` to fail.
	r.DropNetwork("app_demo_net")
	if _, err := r.Run(t.Context(), backend.Cmd{Name: "podman", Args: []string{"network", "exists", "app_demo_net"}}); err == nil {
		t.Fatal("expected network exists to fail after DropNetwork")
	}

	// Stop removes the running container and marks unit inactive.
	if _, err := r.Run(t.Context(), sd.SystemctlCmd("stop", "app_demo_web-blue.service")); err != nil {
		t.Fatal(err)
	}
	if _, ok := r.Container("systemd-app_demo_web-blue"); ok {
		t.Fatal("expected container removed after stop")
	}
	if st := r.UnitState("app_demo_web-blue.service"); st.Active != "inactive" {
		t.Fatalf("expected inactive unit after stop, got %+v", st)
	}
}
