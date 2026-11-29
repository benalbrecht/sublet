package doctor

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func postinstallScriptPath(t *testing.T) string {
	t.Helper()
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	return filepath.Clean(filepath.Join(filepath.Dir(thisFile), "..", "..", "packaging", "scripts", "postinstall.sh"))
}

func runPostinstallSubid(t *testing.T, subuidInit, subgidInit, shBody string) (subuidOut, subgidOut, stderr string) {
	t.Helper()
	dir := t.TempDir()
	subuid := filepath.Join(dir, "subuid")
	subgid := filepath.Join(dir, "subgid")
	if err := os.WriteFile(subuid, []byte(subuidInit), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(subgid, []byte(subgidInit), 0o644); err != nil {
		t.Fatal(err)
	}

	script := postinstallScriptPath(t)
	cmd := exec.CommandContext(t.Context(), "/bin/sh", "-eu", "-c", `. "$1"; `+shBody, "sh", script)
	cmd.Env = append(os.Environ(),
		"SUBLET_POSTINSTALL_LIB=1",
		"SUBUID_FILE="+subuid,
		"SUBGID_FILE="+subgid,
	)
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		t.Fatalf("postinstall ensure_subid_range failed: %v\nstdout: %s\nstderr: %s", err, outBuf.String(), errBuf.String())
	}
	uBytes, err := os.ReadFile(subuid)
	if err != nil {
		t.Fatal(err)
	}
	gBytes, err := os.ReadFile(subgid)
	if err != nil {
		t.Fatal(err)
	}
	return string(uBytes), string(gBytes), errBuf.String()
}

func assertDoctorSubidOK(t *testing.T, subuid, subgid string) {
	t.Helper()
	d := &Doctor{
		RuntimeUser: "sublet-runtime",
		BuilderUser: "sublet-builder",
		ReadFile: func(p string) ([]byte, error) {
			switch p {
			case "/etc/subuid":
				return []byte(subuid), nil
			case "/etc/subgid":
				return []byte(subgid), nil
			default:
				return nil, os.ErrNotExist
			}
		},
	}
	if res := d.checkSubIDFile("/etc/subuid", "subuid"); res.Status != StatusOK {
		t.Fatalf("doctor subuid check failed: %+v\ncontent:\n%s", res, subuid)
	}
	if res := d.checkSubIDFile("/etc/subgid", "subgid"); res.Status != StatusOK {
		t.Fatalf("doctor subgid check failed: %+v\ncontent:\n%s", res, subgid)
	}
}

func TestPostinstallSubidScenarios(t *testing.T) {
	const bothCalls = `
ensure_subid_range sublet-builder 1001 200000 65536 65536 0
ensure_subid_range sublet-runtime 1002 1000000 65536000 6553600 0
`

	t.Run("fresh install and idempotent upgrade", func(t *testing.T) {
		init := "debian:100000:65536\n"
		u1, g1, stderr := runPostinstallSubid(t, init, init, bothCalls)
		if stderr != "" {
			t.Fatalf("unexpected stderr: %q", stderr)
		}
		assertDoctorSubidOK(t, u1, g1)
		if !strings.Contains(u1, "sublet-builder:200000:65536\n") || !strings.Contains(u1, "sublet-runtime:1000000:65536000\n") {
			t.Fatalf("unexpected fresh subuid:\n%s", u1)
		}

		// Re-run as live upgrade: must be byte-identical.
		u2, g2, stderr2 := runPostinstallSubid(t, u1, g1, `
ensure_subid_range sublet-builder 1001 200000 65536 65536 1
ensure_subid_range sublet-runtime 1002 1000000 65536000 6553600 1
`)
		if stderr2 != "" {
			t.Fatalf("unexpected upgrade stderr: %q", stderr2)
		}
		if u2 != u1 || g2 != g1 {
			t.Fatalf("upgrade mutated valid ranges:\nbefore:\n%s\nafter:\n%s", u1, u2)
		}
	})

	t.Run("preserves custom 100-app runtime range matching doctor", func(t *testing.T) {
		init := "debian:100000:65536\nsublet-builder:200000:65536\nsublet-runtime:1000000:6553600\nother:8000000:65536\n"
		u, g, stderr := runPostinstallSubid(t, init, init, `
ensure_subid_range sublet-builder 1001 200000 65536 65536 1
ensure_subid_range sublet-runtime 1002 1000000 65536000 6553600 1
`)
		if stderr != "" {
			t.Fatalf("unexpected stderr: %q", stderr)
		}
		if u != init || g != init {
			t.Fatalf("custom 100-app range was unexpectedly rewritten:\n%s", u)
		}
		assertDoctorSubidOK(t, u, g)
	})

	t.Run("high existing ranges do not overflow uint32", func(t *testing.T) {
		init := "debian:100000:65536\nlxd:2147483648:65536000\nhomed:4200000000:65536\n"
		u, g, stderr := runPostinstallSubid(t, init, init, bothCalls)
		if stderr != "" {
			t.Fatalf("unexpected stderr: %q", stderr)
		}
		if !strings.Contains(u, "sublet-builder:200000:65536\n") || !strings.Contains(u, "sublet-runtime:1000000:65536000\n") {
			t.Fatalf("expected first-fit gap placement below high ranges, got:\n%s", u)
		}
		assertDoctorSubidOK(t, u, g)
	})

	t.Run("mid-range collision advances to first disjoint aligned gap", func(t *testing.T) {
		init := "debian:100000:65536\ndocker:5000000:65536\nlxd:2147483648:65536000\n"
		u, g, stderr := runPostinstallSubid(t, init, init, bothCalls)
		if stderr != "" {
			t.Fatalf("unexpected stderr: %q", stderr)
		}
		if !strings.Contains(u, "sublet-runtime:5111808:65536000\n") {
			t.Fatalf("expected aligned gap past docker (5111808), got:\n%s", u)
		}
		assertDoctorSubidOK(t, u, g)
	})

	t.Run("asymmetric missing subgid mirrors valid subuid without shifting", func(t *testing.T) {
		initU := "debian:100000:65536\nsublet-builder:200000:65536\nsublet-runtime:3000000:65536000\n"
		initG := "debian:100000:65536\nsublet-builder:200000:65536\n"
		u, g, stderr := runPostinstallSubid(t, initU, initG, `
ensure_subid_range sublet-builder 1001 200000 65536 65536 1
ensure_subid_range sublet-runtime 1002 1000000 65536000 6553600 1
`)
		if stderr != "" {
			t.Fatalf("unexpected stderr: %q", stderr)
		}
		if u != initU || !strings.Contains(g, "sublet-runtime:3000000:65536000\n") {
			t.Fatalf("expected subgid mirror of 3000000:65536000:\nsubuid:\n%s\nsubgid:\n%s", u, g)
		}
		assertDoctorSubidOK(t, u, g)
	})

	t.Run("undersized range with live state is not silently rewritten", func(t *testing.T) {
		init := "debian:100000:65536\nsublet-builder:200000:65536\nsublet-runtime:231072:65536\n"
		u, g, stderr := runPostinstallSubid(t, init, init, `
ensure_subid_range sublet-builder 1001 200000 65536 65536 1
ensure_subid_range sublet-runtime 1002 1000000 65536000 6553600 1
`)
		if u != init || g != init {
			t.Fatalf("refused-rewrite guard failed; file changed:\n%s", u)
		}
		if !strings.Contains(stderr, "refusing to rewrite automatically") {
			t.Fatalf("expected warning on stderr, got: %q", stderr)
		}
	})

	t.Run("replaces stale numeric UID entry when no live state", func(t *testing.T) {
		init := "debian:100000:65536\n1002:231072:65536\n"
		u, g, stderr := runPostinstallSubid(t, init, init, bothCalls)
		if stderr != "" {
			t.Fatalf("unexpected stderr: %q", stderr)
		}
		if strings.Contains(u, "1002:") || !strings.Contains(u, "sublet-runtime:1000000:65536000\n") {
			t.Fatalf("stale numeric entry not replaced cleanly:\n%s", u)
		}
		assertDoctorSubidOK(t, u, g)
	})
}
