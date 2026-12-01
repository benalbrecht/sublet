package backend_test

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/benalbrecht/sublet/internal/backend"
)

type fakeFileInfo struct {
	mode fs.FileMode
}

func (f fakeFileInfo) Name() string       { return "bus" }
func (f fakeFileInfo) Size() int64        { return 0 }
func (f fakeFileInfo) Mode() fs.FileMode  { return f.mode }
func (f fakeFileInfo) ModTime() time.Time { return time.Time{} }
func (f fakeFileInfo) IsDir() bool        { return f.mode.IsDir() }
func (f fakeFileInfo) Sys() any           { return nil }

type stubRunner struct {
	lastCmd backend.Cmd
	res     backend.Result
	err     error
}

func (s *stubRunner) Run(_ context.Context, cmd backend.Cmd) (backend.Result, error) {
	s.lastCmd = cmd
	return s.res, s.err
}

func TestClassifyError(t *testing.T) {
	cases := []struct {
		name    string
		cmd     backend.Cmd
		stderr  string
		wantCat string
	}{
		{
			name:    "user-bus",
			cmd:     backend.Cmd{Name: "systemctl", Args: []string{"--user", "daemon-reload"}},
			stderr:  "Failed to connect to bus: No medium found",
			wantCat: "user-bus",
		},
		{
			name:    "apparmor-userns",
			cmd:     backend.Cmd{Name: "podman", Args: []string{"unshare", "true"}},
			stderr:  "Error: AppArmor denied unshare: operation not permitted",
			wantCat: "apparmor-userns",
		},
		{
			name:    "subuid",
			cmd:     backend.Cmd{Name: "podman", Args: []string{"run", "alpine"}},
			stderr:  "newuidmap: write to uid_map failed: Operation not permitted",
			wantCat: "subuid",
		},
		{
			name:    "fuse-overlayfs",
			cmd:     backend.Cmd{Name: "podman", Args: []string{"start", "ctr"}},
			stderr:  "error mounting with fuse-overlayfs: /dev/fuse: no such file",
			wantCat: "fuse-overlayfs",
		},
		{
			name:    "quadlet",
			cmd:     backend.Cmd{Name: "systemctl", Args: []string{"--user", "start", "app_demo_web-blue.service"}},
			stderr:  "Unit app_demo_web-blue.service could not be found.",
			wantCat: "quadlet",
		},
		{
			name:    "volume-eacces",
			cmd:     backend.Cmd{Name: "podman", Args: []string{"unshare", "chown", "1001:1001", "/var/lib/sublet/apps/a/volumes/data"}},
			stderr:  "chown: permission denied",
			wantCat: "volume-eacces",
		},
		{
			name:    "egress-blocked",
			cmd:     backend.Cmd{Name: "podman", Args: []string{"run", "alpine"}},
			stderr:  "dial tcp 192.168.1.1:80: connect: no route to host",
			wantCat: "egress-blocked",
		},
		{
			name:    "probe-nft-no-false-positive",
			cmd:     backend.Cmd{Name: "nft", Args: []string{"list", "table", "inet", "sublet_egress"}},
			stderr:  "Operation not permitted",
			wantCat: "",
		},
		{
			name:    "probe-network-exists-no-false-positive",
			cmd:     backend.Cmd{Name: "podman", Args: []string{"network", "exists", "app_demo_net"}},
			stderr:  "no route to host",
			wantCat: "",
		},
		{
			name:    "system-systemctl-no-user-bus-hint",
			cmd:     backend.Cmd{Name: "systemctl", Args: []string{"is-active", "sublet-traefik.service"}},
			stderr:  "Failed to connect to bus: No medium found",
			wantCat: "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			baseErr := errors.New("exit status 1")
			got := backend.ClassifyError(tc.cmd, backend.Result{Stderr: tc.stderr}, baseErr)
			he, isHint := errors.AsType[*backend.HintError](got)
			if tc.wantCat == "" {
				if isHint {
					t.Fatalf("expected no HintError, got category=%q hint=%q", he.Category, he.Hint)
				}
				return
			}
			if !isHint || he.Category != tc.wantCat {
				t.Fatalf("got HintError=%v (%+v), want category %q", isHint, he, tc.wantCat)
			}
			if !errors.Is(got, baseErr) {
				t.Fatal("HintError must unwrap to original error")
			}
		})
	}
}

func TestRootlessPreflight(t *testing.T) {
	bMissing := backend.NewRootless(backend.RootlessConfig{
		RuntimeUID: 1001,
		HomeDir:    t.TempDir(),
		Stat: func(string) (fs.FileInfo, error) {
			return nil, os.ErrNotExist
		},
	})
	err := bMissing.Preflight(t.Context())
	if he, ok := errors.AsType[*backend.HintError](err); !ok || he.Category != "user-bus" {
		t.Fatalf("expected user-bus HintError, got %v", err)
	}

	bNotSocket := backend.NewRootless(backend.RootlessConfig{
		RuntimeUID: 1001,
		HomeDir:    t.TempDir(),
		Stat: func(string) (fs.FileInfo, error) {
			return fakeFileInfo{mode: 0o600}, nil
		},
	})
	if err := bNotSocket.Preflight(t.Context()); err == nil {
		t.Fatal("expected error when bus path is not a socket")
	}

	bOK := backend.NewRootless(backend.RootlessConfig{
		RuntimeUID: 1001,
		HomeDir:    t.TempDir(),
		Stat: func(string) (fs.FileInfo, error) {
			return fakeFileInfo{mode: os.ModeSocket | 0o600}, nil
		},
	})
	if err := bOK.Preflight(t.Context()); err != nil {
		t.Fatalf("Preflight unexpected error: %v", err)
	}
}

func TestRootlessValidateQuadlets(t *testing.T) {
	units := map[string]string{
		"app_demo_web-blue.container": "[Container]\nImage=localhost/sublet-demo:v1\n",
		"app_demo_net.network":        "[Network]\nNetworkName=app_demo_net\n",
	}
	expected := []string{"app_demo_net-network.service", "app_demo_web-blue.service"}

	// Success path: both services emitted in stdout, isolated QUADLET_UNIT_DIRS set.
	sr := &stubRunner{
		res: backend.Result{
			Stdout: "---app_demo_net-network.service---\n[Unit]\n---app_demo_web-blue.service---\n[Unit]\n",
		},
	}
	b := backend.NewRootless(backend.RootlessConfig{
		RuntimeUID:           1001,
		HomeDir:              t.TempDir(),
		Runner:               sr,
		QuadletGeneratorPath: "/usr/libexec/podman/quadlet",
	})
	if err := b.ValidateQuadlets(t.Context(), units, expected); err != nil {
		t.Fatalf("ValidateQuadlets failed unexpectedly: %v", err)
	}
	if sr.lastCmd.Name != "/usr/libexec/podman/quadlet" {
		t.Fatalf("unexpected generator cmd: %+v", sr.lastCmd)
	}
	hasUnitDir := false
	for _, kv := range sr.lastCmd.Env {
		if strings.HasPrefix(kv, "QUADLET_UNIT_DIRS=") {
			hasUnitDir = true
		}
	}
	if !hasUnitDir {
		t.Fatalf("expected isolated QUADLET_UNIT_DIRS in env, got %v", sr.lastCmd.Env)
	}

	// Exit-0 silent skip: generator omits web service and logs error to stderr.
	sr.res = backend.Result{
		Stdout: "---app_demo_net-network.service---\n[Unit]\n",
		Stderr: "quadlet-generator: converting app_demo_web-blue.container: unsupported key Foo",
	}
	err := b.ValidateQuadlets(t.Context(), units, expected)
	if err == nil || !strings.Contains(err.Error(), "app_demo_web-blue.service") || !strings.Contains(err.Error(), "unsupported key Foo") {
		t.Fatalf("expected skipped unit error with stderr, got %v", err)
	}
}

func TestIsUnitNotFoundAndIsUserBusError(t *testing.T) {
	busErr := errors.New("systemctl [--user stop foo] failed: exit status 1 (stderr: Failed to connect to bus: No medium found)")
	if !backend.IsUserBusError(busErr) {
		t.Fatalf("expected IsUserBusError=true for %v", busErr)
	}
	if backend.IsUnitNotFoundError(busErr) {
		t.Fatalf("user-bus error must NEVER be classified as unit-not-found: %v", busErr)
	}

	busPathErr := errors.New("Failed to connect to user scope bus via local transport: /run/user/1001/bus: No such file or directory")
	if !backend.IsUserBusError(busPathErr) || backend.IsUnitNotFoundError(busPathErr) {
		t.Fatalf("unexpected classification for bus path error: userBus=%v notFound=%v",
			backend.IsUserBusError(busPathErr), backend.IsUnitNotFoundError(busPathErr))
	}

	for _, msg := range []string{
		"Failed to stop app_a_web-blue.service: Unit app_a_web-blue.service not loaded.",
		"Unit app_a_web-blue.service could not be found.",
		"Failed to disable unit: Unit file app_a_cron-nightly.timer does not exist.",
		"Unit app_a_web-blue.service not found.",
	} {
		err := errors.New(msg)
		if !backend.IsUnitNotFoundError(err) {
			t.Errorf("expected IsUnitNotFoundError=true for %q", msg)
		}
		if backend.IsUserBusError(err) {
			t.Errorf("expected IsUserBusError=false for %q", msg)
		}
	}

	liveStopErr := errors.New("systemctl [--user stop app_a_web-blue.service] failed: context deadline exceeded")
	if backend.IsUnitNotFoundError(liveStopErr) || backend.IsUserBusError(liveStopErr) {
		t.Fatalf("timeout stop error must not be classified as unit-not-found or user-bus")
	}
}
