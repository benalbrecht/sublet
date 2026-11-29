package doctor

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
	name string
	mode fs.FileMode
}

func (f fakeFileInfo) Name() string       { return f.name }
func (f fakeFileInfo) Size() int64        { return 0 }
func (f fakeFileInfo) Mode() fs.FileMode  { return f.mode }
func (f fakeFileInfo) ModTime() time.Time { return time.Time{} }
func (f fakeFileInfo) IsDir() bool        { return f.mode.IsDir() }
func (f fakeFileInfo) Sys() any           { return nil }

type fakeDirEntry struct{ name string }

func (e fakeDirEntry) Name() string               { return e.name }
func (e fakeDirEntry) IsDir() bool                { return false }
func (e fakeDirEntry) Type() fs.FileMode          { return 0 }
func (e fakeDirEntry) Info() (fs.FileInfo, error) { return fakeFileInfo{name: e.name}, nil }

type fakeDoctorRunner struct {
	results map[string]backend.Result
	errs    map[string]error
}

func (r *fakeDoctorRunner) Run(_ context.Context, cmd backend.Cmd) (backend.Result, error) {
	key := cmd.Name + " " + strings.Join(cmd.Args, " ")
	return r.results[key], r.errs[key]
}

func healthyDoctor() *Doctor {
	files := map[string]string{
		"/etc/subuid":                                                   "debian:100000:65536\nsublet-builder:200000:65536\nsublet-runtime:1000000:65536000\n",
		"/etc/subgid":                                                   "debian:100000:65536\nsublet-builder:200000:65536\nsublet-runtime:1000000:65536000\n",
		"/usr/lib/systemd/system/user@.service.d/sublet-delegate.conf":  "[Service]\nDelegate=cpu cpuset io memory pids\n",
		"/home/sublet-builder/.config/containers/storage.conf":          "[storage]\ndriver = \"overlay\"\n",
		"/home/sublet-runtime/.config/containers/storage.conf":          "[storage]\ndriver = \"overlay\"\n[storage.options.overlay]\nmount_program = \"/usr/bin/fuse-overlayfs\"\n",
		"/etc/nftables.d/sublet-egress.nft":                             "ip daddr { 10.0.0.0/8, 169.254.0.0/16, 192.168.0.0/16 } reject\n",
	}
	stats := map[string]fs.FileInfo{
		"/var/lib/systemd/linger/sublet-runtime": fakeFileInfo{name: "sublet-runtime", mode: 0o644},
		"/var/lib/systemd/linger/sublet-builder": fakeFileInfo{name: "sublet-builder", mode: 0o644},
		"/srv/sublet/apps":                       fakeFileInfo{name: "apps", mode: fs.ModeDir | 0o750},
		"/srv/sublet/oci-stage":                  fakeFileInfo{name: "oci-stage", mode: fs.ModeDir | fs.ModeSetgid | 0o750},
		"/srv/sublet/traefik/apps.d":             fakeFileInfo{name: "apps.d", mode: fs.ModeDir | fs.ModeSetgid | 0o750},
		"/srv/sublet/telemetry/apps":             fakeFileInfo{name: "apps", mode: fs.ModeDir | fs.ModeSetgid | 0o750},
	}
	return &Doctor{
		BaseDir: "/srv/sublet",
		Runner: &fakeDoctorRunner{
			results: map[string]backend.Result{
				"nft list table inet sublet_egress":             {Stdout: "table inet sublet_egress {}\n"},
				"systemctl is-active sublet-traefik.service":    {Stdout: "active\n"},
			},
			errs: map[string]error{},
		},
		LookPath: func(bin string) (string, error) { return "/usr/bin/" + bin, nil },
		ReadFile: func(p string) ([]byte, error) {
			if v, ok := files[p]; ok {
				return []byte(v), nil
			}
			return nil, os.ErrNotExist
		},
		Stat: func(p string) (fs.FileInfo, error) {
			if fi, ok := stats[p]; ok {
				return fi, nil
			}
			return nil, os.ErrNotExist
		},
		ReadDir: func(p string) ([]os.DirEntry, error) {
			if p == "/usr/lib/systemd/system/user@.service.d" {
				return []os.DirEntry{fakeDirEntry{name: "sublet-delegate.conf"}}, nil
			}
			return nil, os.ErrNotExist
		},
	}
}

func TestDoctorAllHealthy(t *testing.T) {
	d := healthyDoctor()
	rep := d.Run(t.Context())
	if !rep.OK() {
		t.Fatalf("expected healthy doctor report, got: %+v", rep.Checks)
	}
	for _, c := range rep.Checks {
		if c.Status != StatusOK {
			t.Errorf("check %q = %s (%s), want ok", c.Name, c.Status, c.Message)
		}
	}
}

func TestDoctorDetectsSubUIDOverlapAndBuilderFUSE(t *testing.T) {
	d := healthyDoctor()
	origRead := d.ReadFile
	d.ReadFile = func(p string) ([]byte, error) {
		switch p {
		case "/etc/subuid":
			return []byte("sublet-builder:1000000:65536\nsublet-runtime:1000000:65536000\n"), nil
		case "/home/sublet-builder/.config/containers/storage.conf":
			return []byte("[storage.options.overlay]\nmount_program = \"/usr/bin/fuse-overlayfs\"\n"), nil
		}
		return origRead(p)
	}
	rep := d.Run(t.Context())
	if rep.OK() {
		t.Fatal("expected doctor report to fail on subuid overlap and builder fuse-overlayfs")
	}
	failed := map[string]bool{}
	for _, c := range rep.Checks {
		if c.Status == StatusFail {
			failed[c.Name] = true
		}
	}
	if !failed["subuid"] || !failed["storage-builder"] {
		t.Fatalf("expected subuid and storage-builder failures, got %+v", rep.Checks)
	}
}

func TestDoctorHandlesUnprivilegedNFTCheck(t *testing.T) {
	d := healthyDoctor()
	d.Runner = &fakeDoctorRunner{
		results: map[string]backend.Result{
			"systemctl is-active sublet-traefik.service": {Stdout: "active\n"},
		},
		errs: map[string]error{
			"nft list table inet sublet_egress": errors.New("nft failed: operation not permitted"),
		},
	}
	rep := d.Run(t.Context())
	if !rep.OK() {
		t.Fatalf("expected unprivileged doctor run to pass with config file present, got %+v", rep.Checks)
	}
}
