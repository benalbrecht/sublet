package backend

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
)

type recordingRunner struct {
	cmds []Cmd
	err  error
}

func (r *recordingRunner) Run(_ context.Context, cmd Cmd) (Result, error) {
	r.cmds = append(r.cmds, cmd)
	return Result{}, r.err
}

func TestRootlessBackend(t *testing.T) {
	rec := &recordingRunner{}
	b := NewRootless(RootlessConfig{
		RuntimeUID: 1002,
		HomeDir:    "/home/sublet-runtime",
		Runner:     rec,
	})

	if b.Mode() != "rootless" {
		t.Fatalf("Mode = %q, want rootless", b.Mode())
	}

	sd := b.Systemd()
	if !sd.UserMode {
		t.Fatal("expected UserMode=true")
	}
	if sd.UnitDir != "/home/sublet-runtime/.config/containers/systemd" {
		t.Fatalf("unexpected UnitDir: %q", sd.UnitDir)
	}
	if sd.TimerDir() != "/home/sublet-runtime/.config/systemd/user" {
		t.Fatalf("unexpected TimerDir: %q", sd.TimerDir())
	}
	for _, want := range []string{
		"XDG_RUNTIME_DIR=/run/user/1002",
		"HOME=/home/sublet-runtime",
		"XDG_CONFIG_HOME=/home/sublet-runtime/.config",
		"XDG_DATA_HOME=/home/sublet-runtime/.local/share",
	} {
		if !slices.Contains(sd.Env, want) {
			t.Fatalf("missing %s in %v", want, sd.Env)
		}
	}
	if !slices.Contains(sd.Env, "DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/1002/bus") {
		t.Fatalf("missing DBUS_SESSION_BUS_ADDRESS in %v", sd.Env)
	}

	// Verify SystemctlCmd and JournalctlCmd for UserMode=true and UserMode=false.
	if c := sd.SystemctlCmd("daemon-reload"); c.Name != "systemctl" || !slices.Equal(c.Args, []string{"--user", "daemon-reload"}) {
		t.Fatalf("unexpected user SystemctlCmd: %+v", c)
	}
	if c := sd.JournalctlCmd("-u", "foo"); c.Name != "journalctl" || !slices.Equal(c.Args, []string{"--user", "-u", "foo"}) {
		t.Fatalf("unexpected user JournalctlCmd: %+v", c)
	}
	sysTarget := SystemdTarget{UserMode: false}
	if c := sysTarget.SystemctlCmd("daemon-reload"); !slices.Equal(c.Args, []string{"daemon-reload"}) {
		t.Fatalf("unexpected system SystemctlCmd: %+v", c)
	}
	if c := sysTarget.JournalctlCmd("-u", "foo"); !slices.Equal(c.Args, []string{"-u", "foo"}) {
		t.Fatalf("unexpected system JournalctlCmd: %+v", c)
	}

	if got := b.UIDOffsetForApp(0); got != 0 {
		t.Fatalf("app 0 offset = %d, want 0", got)
	}
	if got := b.UIDOffsetForApp(-3); got != 0 {
		t.Fatalf("app -3 offset = %d, want 0", got)
	}
	if got := b.UIDOffsetForApp(1); got != 1 {
		t.Fatalf("app 1 offset = %d, want 1", got)
	}
	if got := b.UIDOffsetForApp(2); got != 65537 {
		t.Fatalf("app 2 offset = %d, want 65537", got)
	}

	if got := b.NetworkDirectives("hello", false); !slices.Equal(got, []string{"Network=pasta:--no-map-gw"}) {
		t.Fatalf("single-container network = %v", got)
	}
	if got := b.NetworkDirectives("myapp", true); !slices.Equal(got, []string{"Network=app_myapp_net.network"}) {
		t.Fatalf("multi-container network = %v", got)
	}
	if got := b.PodmanNetworkArg("hello", false); got != "pasta:--no-map-gw" {
		t.Fatalf("single-container PodmanNetworkArg = %q", got)
	}
	if got := b.PodmanNetworkArg("myapp", true); got != "app_myapp_net" {
		t.Fatalf("multi-container PodmanNetworkArg = %q", got)
	}

	if err := b.ChownVolume(t.Context(), "/var/lib/sublet/apps/hello/volumes/data", 1000, 1000, 1); err != nil {
		t.Fatalf("ChownVolume failed: %v", err)
	}
	if len(rec.cmds) != 2 {
		t.Fatalf("expected 2 podman unshare commands, got %d", len(rec.cmds))
	}
	if !slices.Equal(rec.cmds[0].Args, []string{"unshare", "chown", "1001:1001", "--", "/var/lib/sublet/apps/hello/volumes/data"}) {
		t.Fatalf("unexpected chown args: %v", rec.cmds[0].Args)
	}
	if !slices.Equal(rec.cmds[1].Args, []string{"unshare", "chmod", "0700", "--", "/var/lib/sublet/apps/hello/volumes/data"}) {
		t.Fatalf("unexpected chmod args: %v", rec.cmds[1].Args)
	}

	// ChownVolume rejects invalid inputs and propagates runner errors.
	if err := b.ChownVolume(t.Context(), "", 0, 0, 1); err == nil {
		t.Fatal("expected error for empty hostPath")
	}
	if err := b.ChownVolume(t.Context(), "/tmp/x", 0, 0, 0); err == nil {
		t.Fatal("expected error for uidOffset < 1")
	}
	if err := b.ChownVolume(t.Context(), "/tmp/x", -1, 0, 1); err == nil {
		t.Fatal("expected error for negative uid")
	}
	if err := b.ChownVolume(t.Context(), "/tmp/x", 0, UIDSliceSize, 1); err == nil {
		t.Fatal("expected error for out-of-range gid")
	}
	rec.err = errors.New("boom")
	if err := b.ChownVolume(t.Context(), "/tmp/x", 0, 0, 1); err == nil {
		t.Fatal("expected runner error propagation")
	}

	buildArgs := b.BuildScopeArgs("", "")
	if !slices.Contains(buildArgs, "MemoryMax=2G") || !slices.Contains(buildArgs, "--layers") {
		t.Fatalf("unexpected build args: %v", buildArgs)
	}
	if slices.Contains(buildArgs, "--uidmap") {
		t.Fatalf("native kernel overlayfs builds must not pass --uidmap: %v", buildArgs)
	}
}

func TestExecRunner(t *testing.T) {
	var r ExecRunner
	res, err := r.Run(t.Context(), Cmd{
		Name:  "sh",
		Args:  []string{"-c", "cat; echo err >&2"},
		Env:   []string{"SUBLET_TEST_VAR=1"},
		Dir:   t.TempDir(),
		Stdin: strings.NewReader("hello"),
	})
	if err != nil {
		t.Fatalf("ExecRunner.Run failed: %v", err)
	}
	if res.Stdout != "hello" || strings.TrimSpace(res.Stderr) != "err" {
		t.Fatalf("unexpected result: %+v", res)
	}

	if _, err := r.Run(t.Context(), Cmd{Name: "sh", Args: []string{"-c", "echo fail >&2; exit 2"}}); err == nil || !strings.Contains(err.Error(), "fail") {
		t.Fatalf("expected stderr in error, got %v", err)
	}
}

func TestPurgeVolumeDir(t *testing.T) {
	rec := &recordingRunner{}
	b := NewRootless(RootlessConfig{RuntimeUID: 1002, HomeDir: "/home/sublet-runtime", Runner: rec})

	for _, bad := range []string{"", "/", "relative/path"} {
		if err := b.PurgeVolumeDir(t.Context(), bad); err == nil {
			t.Fatalf("expected error for invalid path %q", bad)
		}
	}
	if err := b.PurgeVolumeDir(t.Context(), "/var/lib/sublet/apps/myapp/volumes"); err != nil {
		t.Fatalf("PurgeVolumeDir failed: %v", err)
	}
	if len(rec.cmds) != 1 || rec.cmds[0].Name != "podman" || !slices.Equal(rec.cmds[0].Args, []string{"unshare", "rm", "-rf", "--", "/var/lib/sublet/apps/myapp/volumes"}) {
		t.Fatalf("unexpected PurgeVolumeDir cmd: %+v", rec.cmds)
	}
}

func TestRemoveNetwork(t *testing.T) {
	rec := &recordingRunner{}
	b := NewRootless(RootlessConfig{RuntimeUID: 1002, HomeDir: "/home/sublet-runtime", Runner: rec})

	if err := b.RemoveNetwork(t.Context(), "../bad"); err == nil {
		t.Fatal("expected error for invalid app name")
	}

	// When network exists, RemoveNetwork runs `podman network rm -f -- app_myapp_net`.
	if err := b.RemoveNetwork(t.Context(), "myapp"); err != nil {
		t.Fatalf("RemoveNetwork failed: %v", err)
	}
	if len(rec.cmds) != 2 ||
		!slices.Equal(rec.cmds[0].Args, []string{"network", "exists", "app_myapp_net"}) ||
		!slices.Equal(rec.cmds[1].Args, []string{"network", "rm", "-f", "--", "app_myapp_net"}) {
		t.Fatalf("unexpected RemoveNetwork cmds: %+v", rec.cmds)
	}

	// When `podman network exists` returns non-zero (network absent), RemoveNetwork is a clean no-op.
	rec.cmds = nil
	rec.err = errors.New("not found")
	if err := b.RemoveNetwork(t.Context(), "myapp"); err != nil {
		t.Fatalf("expected no-op when network absent, got: %v", err)
	}
	if len(rec.cmds) != 1 {
		t.Fatalf("expected only exists check when network absent, got %+v", rec.cmds)
	}
}

func TestReleaseRunCmd(t *testing.T) {
	b := NewRootless(RootlessConfig{RuntimeUID: 1002, HomeDir: "/home/sublet-runtime"})

	// Single-container app omits Requires=/After= on a .network service.
	single := b.ReleaseRunCmd("solo", "app_solo_release_abcd", false, "", "", []string{"run", "--rm", "img"})
	if single.Name != "systemd-run" {
		t.Fatalf("single Name = %q, want systemd-run", single.Name)
	}
	joinedSingle := strings.Join(single.Args, " ")
	if strings.Contains(joinedSingle, "-network.service") || !strings.Contains(joinedSingle, "--user --quiet --wait --collect --pipe --unit app_solo_release_abcd -- podman run --rm img") {
		t.Fatalf("unexpected single ReleaseRunCmd args: %v", single.Args)
	}

	// Multi-container app binds Requires=/After= to app_<app>_net-network.service + resource caps.
	multi := b.ReleaseRunCmd("api", "app_api_release_1234", true, "512M", "100%", []string{"run", "--rm", "img"})
	joinedMulti := strings.Join(multi.Args, " ")
	for _, want := range []string{
		"--unit app_api_release_1234",
		"Requires=app_api_net-network.service",
		"After=app_api_net-network.service",
		"MemoryMax=512M",
		"CPUQuota=100%",
		"-- podman run --rm img",
	} {
		if !strings.Contains(joinedMulti, want) {
			t.Errorf("multi ReleaseRunCmd missing %q: %v", want, multi.Args)
		}
	}
}
