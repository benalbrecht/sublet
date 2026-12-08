package build

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/benalbrecht/sublet/internal/backend"
)

func makeTarFile(t *testing.T, name, content string) string {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	if err := tw.WriteHeader(&tar.Header{
		Name: name,
		Mode: 0o644,
		Size: int64(len(content)),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte(content)); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.String()
}

type userProbeRunner struct {
	configUser string
	passwdTar  string
	groupTar   string
	passwdErr  error
	cmds       []backend.Cmd
}

func (r *userProbeRunner) Run(_ context.Context, cmd backend.Cmd) (backend.Result, error) {
	r.cmds = append(r.cmds, cmd)
	if cmd.Name == "podman" && len(cmd.Args) >= 2 {
		switch cmd.Args[0] {
		case "image":
			if cmd.Args[1] == "inspect" {
				return backend.Result{Stdout: r.configUser + "\n"}, nil
			}
		case "create":
			return backend.Result{Stdout: "cid123\n"}, nil
		case "cp":
			src := cmd.Args[len(cmd.Args)-2]
			if strings.HasSuffix(src, ":/etc/passwd") {
				if r.passwdErr != nil {
					return backend.Result{}, r.passwdErr
				}
				return backend.Result{Stdout: r.passwdTar}, nil
			}
			if strings.HasSuffix(src, ":/etc/group") {
				return backend.Result{Stdout: r.groupTar}, nil
			}
		case "rm":
			return backend.Result{}, nil
		}
	}
	return backend.Result{}, nil
}

func TestInspectImageUserResolvesPasswdAndGroup(t *testing.T) {
	b := backend.NewRootless(backend.RootlessConfig{RuntimeUID: 1001, HomeDir: t.TempDir()})
	passwd := makeTarFile(t, "passwd", "root:x:0:0:root:/root:/bin/sh\nappuser:x:10001:10001::/home/appuser:/bin/sh\nnumuser:x:1000:100::/home/numuser:/bin/sh\n")
	group := makeTarFile(t, "group", "root:x:0:\nstaff:x:50:appuser\n")

	t.Run("named user resolves uid and primary gid from passwd", func(t *testing.T) {
		r := &userProbeRunner{configUser: "appuser", passwdTar: passwd, groupTar: group}
		uid, gid, err := InspectImageUser(t.Context(), b, r, "localhost/sublet-app:v1")
		if err != nil {
			t.Fatalf("InspectImageUser: %v", err)
		}
		if uid != 10001 || gid != 10001 {
			t.Fatalf("got (%d,%d), want (10001,10001)", uid, gid)
		}
		var sawCreate, sawRM bool
		for _, c := range r.cmds {
			joined := strings.Join(c.Args, " ")
			if strings.HasPrefix(joined, "create ") {
				sawCreate = true
				if !strings.Contains(joined, "--pull=never") || !strings.Contains(joined, "--network=none") || !strings.Contains(joined, UserProbeContainerPrefix) {
					t.Fatalf("create missing hardening flags: %s", joined)
				}
			}
			if strings.HasPrefix(joined, "rm -f -- "+UserProbeContainerPrefix) {
				sawRM = true
			}
		}
		if !sawCreate || !sawRM {
			t.Fatalf("expected create and rm -f cleanup; cmds=%v", r.cmds)
		}
	})

	t.Run("named user:group resolves both", func(t *testing.T) {
		r := &userProbeRunner{configUser: "appuser:staff", passwdTar: passwd, groupTar: group}
		uid, gid, err := InspectImageUser(t.Context(), b, r, "localhost/sublet-app:v1")
		if err != nil || uid != 10001 || gid != 50 {
			t.Fatalf("got (%d,%d,%v), want (10001,50,nil)", uid, gid, err)
		}
	})

	t.Run("numeric uid resolves primary gid from passwd", func(t *testing.T) {
		r := &userProbeRunner{configUser: "1000", passwdTar: passwd}
		uid, gid, err := InspectImageUser(t.Context(), b, r, "localhost/sublet-app:v1")
		if err != nil || uid != 1000 || gid != 100 {
			t.Fatalf("got (%d,%d,%v), want (1000,100,nil)", uid, gid, err)
		}
	})

	t.Run("numeric uid on scratch image defaults gid to 0", func(t *testing.T) {
		r := &userProbeRunner{configUser: "1000", passwdErr: errors.New("no such file")}
		uid, gid, err := InspectImageUser(t.Context(), b, r, "localhost/sublet-app:v1")
		if err != nil || uid != 1000 || gid != 0 {
			t.Fatalf("got (%d,%d,%v), want (1000,0,nil)", uid, gid, err)
		}
	})

	t.Run("out-of-slice uid returns error", func(t *testing.T) {
		r := &userProbeRunner{configUser: "70000:70000"}
		if _, _, err := InspectImageUser(t.Context(), b, r, "localhost/sublet-app:v1"); err == nil {
			t.Fatal("expected error for out-of-slice uid")
		}
	})

	t.Run("unresolvable named user returns actionable error", func(t *testing.T) {
		r := &userProbeRunner{configUser: "ghost", passwdTar: passwd}
		_, _, err := InspectImageUser(t.Context(), b, r, "localhost/sublet-app:v1")
		if err == nil || !strings.Contains(err.Error(), ":uid=U,gid=G") {
			t.Fatalf("expected actionable error, got %v", err)
		}
	})
}
