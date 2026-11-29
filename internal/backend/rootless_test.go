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
	if !slices.Contains(sd.Env, "XDG_RUNTIME_DIR=/run/user/1002") {
		t.Fatalf("missing XDG_RUNTIME_DIR in %v", sd.Env)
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

	if err := b.ChownVolume(t.Context(), "/srv/sublet/apps/hello/volumes/data", 1000, 1000, 1); err != nil {
		t.Fatalf("ChownVolume failed: %v", err)
	}
	if len(rec.cmds) != 2 {
		t.Fatalf("expected 2 podman unshare commands, got %d", len(rec.cmds))
	}
	if !slices.Equal(rec.cmds[0].Args, []string{"unshare", "chown", "1001:1001", "--", "/srv/sublet/apps/hello/volumes/data"}) {
		t.Fatalf("unexpected chown args: %v", rec.cmds[0].Args)
	}
	if !slices.Equal(rec.cmds[1].Args, []string{"unshare", "chmod", "0700", "--", "/srv/sublet/apps/hello/volumes/data"}) {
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
