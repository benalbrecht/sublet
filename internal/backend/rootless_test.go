package backend

import (
	"context"
	"slices"
	"testing"
)

type recordingRunner struct {
	cmds []Cmd
}

func (r *recordingRunner) Run(_ context.Context, cmd Cmd) (Result, error) {
	r.cmds = append(r.cmds, cmd)
	return Result{}, nil
}

func TestRootlessBackend(t *testing.T) {
	rec := &recordingRunner{}
	b := NewRootless(RootlessConfig{
		RuntimeUID: 1002,
		HomeDir:    "/home/sublet-runtime",
		Runner:     rec,
	})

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

	if got := b.UIDOffsetForApp(1); got != 1 {
		t.Fatalf("app 1 offset = %d, want 1", got)
	}
	if got := b.UIDOffsetForApp(2); got != 65537 {
		t.Fatalf("app 2 offset = %d, want 65537", got)
	}

	if got := b.NetworkDirectives("hello", false); !slices.Equal(got, []string{"Network=pasta:--no-map-gw"}) {
		t.Fatalf("single-container network = %v", got)
	}
	if got := b.NetworkDirectives("myapp", true); !slices.Equal(got, []string{"Network=app-myapp-net.network"}) {
		t.Fatalf("multi-container network = %v", got)
	}

	if err := b.ChownVolume(t.Context(), "/srv/sublet/apps/hello/volumes/data", 1000, 1000, 1); err != nil {
		t.Fatalf("ChownVolume failed: %v", err)
	}
	if len(rec.cmds) != 2 {
		t.Fatalf("expected 2 podman unshare commands, got %d", len(rec.cmds))
	}
	if !slices.Equal(rec.cmds[0].Args, []string{"unshare", "chown", "1001:1001", "/srv/sublet/apps/hello/volumes/data"}) {
		t.Fatalf("unexpected chown args: %v", rec.cmds[0].Args)
	}
	if !slices.Equal(rec.cmds[1].Args, []string{"unshare", "chmod", "0700", "/srv/sublet/apps/hello/volumes/data"}) {
		t.Fatalf("unexpected chmod args: %v", rec.cmds[1].Args)
	}

	buildArgs := b.BuildScopeArgs("", "")
	if !slices.Contains(buildArgs, "MemoryMax=2G") || !slices.Contains(buildArgs, "--layers") {
		t.Fatalf("unexpected build args: %v", buildArgs)
	}
	if slices.Contains(buildArgs, "--uidmap") {
		t.Fatalf("native kernel overlayfs builds must not pass --uidmap: %v", buildArgs)
	}
}
