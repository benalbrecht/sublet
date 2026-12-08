package doctor

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"io"
	"io/fs"
	"math/big"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/hostsync"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func makeTestCertPEM(t *testing.T, notAfter time.Time) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "*.paas.example.com"},
		NotBefore:    notAfter.Add(-48 * time.Hour),
		NotAfter:     notAfter,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func checkByName(rep Report, name string) (CheckResult, bool) {
	for _, c := range rep.Checks {
		if c.Name == name {
			return c, true
		}
	}
	return CheckResult{}, false
}

func TestDoctorNewHostChecksDriftAppArmorDiskFirewallAndNFTUIDs(t *testing.T) {
	d := healthyDoctor()
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	d.Now = func() time.Time { return now }
	expiredCert := makeTestCertPEM(t, now.Add(-1*time.Hour))

	origRead := d.ReadFile
	d.ReadFile = func(p string) ([]byte, error) {
		switch p {
		case "/etc/os-release":
			return []byte("ID=arch\nPRETTY_NAME=\"Arch Linux\"\n"), nil
		case "/proc/sys/kernel/apparmor_restrict_unprivileged_userns":
			return []byte("1\n"), nil
		case "/var/lib/sublet/apps/.alloc.state":
			return []byte("next_id = 2\nnext_port = 18004\nuid_gen = 1\nsubuid_start = 2000000\nsubgid_start = 2000000\n"), nil
		case "/var/lib/sublet/traefik/certs/wildcard.crt":
			return expiredCert, nil
		}
		return origRead(p)
	}
	origReadDir := d.ReadDir
	d.ReadDir = func(p string) ([]os.DirEntry, error) {
		if p == "/var/lib/sublet/traefik/certs" {
			return []os.DirEntry{fakeDirEntry{name: "wildcard.crt"}}, nil
		}
		return origReadDir(p)
	}
	d.DiskStat = func(string) (DiskUsage, error) {
		return DiskUsage{FreeBytes: 256 << 20, TotalBytes: 20 << 30, FreeInodes: 50000, TotalInodes: 100000}, nil
	}
	d.Runner = &fakeDoctorRunner{
		results: map[string]backend.Result{
			// Stale UIDs (9999 instead of 1001/1002) must fail live nftables verification.
			"nft -n list table inet sublet_egress":       {Stdout: hostsync.RenderNFTablesPolicy(9999, 9998)},
			"systemctl is-active sublet-traefik.service": {Stdout: "active\n"},
			"systemctl is-active firewalld.service":      {Stdout: "active\n"},
		},
		errs: map[string]error{},
	}

	rep := d.Run(t.Context())
	if rep.OK() {
		t.Fatal("expected report to fail")
	}

	if c, _ := checkByName(rep, "os-support"); c.Status != StatusWarn {
		t.Errorf("os-support = %+v, want warn", c)
	}
	if c, _ := checkByName(rep, "apparmor-userns"); c.Status != StatusWarn {
		t.Errorf("apparmor-userns = %+v, want warn", c)
	}
	if c, _ := checkByName(rep, "firewall-conflicts"); c.Status != StatusWarn || !strings.Contains(c.Message, "firewalld.service") {
		t.Errorf("firewall-conflicts = %+v, want warn mentioning firewalld.service", c)
	}
	if c, _ := checkByName(rep, "disk-space"); c.Status != StatusFail {
		t.Errorf("disk-space = %+v, want fail", c)
	}
	if c, _ := checkByName(rep, "nftables-egress"); c.Status != StatusFail || !strings.Contains(c.Message, "skuid") {
		t.Errorf("nftables-egress = %+v, want fail on stale UIDs", c)
	}
	if c, _ := checkByName(rep, "upgrade-drift"); c.Status != StatusFail || !strings.Contains(c.Message, "expired") || !strings.Contains(c.Message, "drifted") {
		t.Errorf("upgrade-drift = %+v, want fail on expired cert + subuid drift", c)
	}
}

func TestDoctorAppArmorTargetedProfiles(t *testing.T) {
	t.Run("ok when podman profile and sublet-podman-signal drop-in exist", func(t *testing.T) {
		d := healthyDoctor()
		origRead := d.ReadFile
		d.ReadFile = func(p string) ([]byte, error) {
			if p == "/proc/sys/kernel/apparmor_restrict_unprivileged_userns" {
				return []byte("1\n"), nil
			}
			return origRead(p)
		}
		origStat := d.Stat
		d.Stat = func(p string) (os.FileInfo, error) {
			switch p {
			case "/etc/apparmor.d/podman",
				"/etc/apparmor.d/usr.bin.pasta",
				"/etc/apparmor.d/abstractions/base.d/sublet-podman-signal":
				return fakeFileInfo{mode: 0o644}, nil
			}
			return origStat(p)
		}
		chk := d.checkAppArmorUserns()
		if chk.Status != StatusOK {
			t.Fatalf("apparmor-userns = %+v, want OK", chk)
		}
	})

	t.Run("warns when pasta profile exists without sublet-podman-signal drop-in", func(t *testing.T) {
		d := healthyDoctor()
		origRead := d.ReadFile
		d.ReadFile = func(p string) ([]byte, error) {
			if p == "/proc/sys/kernel/apparmor_restrict_unprivileged_userns" {
				return []byte("1\n"), nil
			}
			return origRead(p)
		}
		origStat := d.Stat
		d.Stat = func(p string) (os.FileInfo, error) {
			switch p {
			case "/etc/apparmor.d/podman", "/etc/apparmor.d/usr.bin.pasta":
				return fakeFileInfo{mode: 0o644}, nil
			case "/etc/apparmor.d/abstractions/base.d/sublet-podman-signal":
				return nil, os.ErrNotExist
			}
			return origStat(p)
		}
		chk := d.checkAppArmorUserns()
		if chk.Status != StatusWarn || !strings.Contains(chk.Message, "sublet-podman-signal") {
			t.Fatalf("apparmor-userns = %+v, want warn mentioning sublet-podman-signal", chk)
		}
	})
}

func TestDoctorLiveProbesRootAndUnprivileged(t *testing.T) {
	d := healthyDoctor()
	d.Probe = true
	origStat := d.Stat
	d.Stat = func(p string) (fs.FileInfo, error) {
		switch p {
		case "/run/user/1001/bus", "/run/user/1002/bus":
			return fakeFileInfo{name: "bus", mode: os.ModeSocket | 0o600}, nil
		case "/usr/lib/systemd/user-generators/podman-system-generator":
			return fakeFileInfo{name: "podman-system-generator", mode: 0o755}, nil
		}
		return origStat(p)
	}
	d.HTTPClient = &http.Client{
		Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader(""))}, nil
		}),
	}
	d.Runner = &fakeDoctorRunner{
		results: map[string]backend.Result{
			"nft -n list table inet sublet_egress":       {Stdout: hostsync.RenderNFTablesPolicy(1001, 1002)},
			"systemctl is-active sublet-traefik.service": {Stdout: "active\n"},
			"systemctl is-active user@1001.service":      {Stdout: "active\n"},
			"systemctl is-active user@1002.service":      {Stdout: "active\n"},
			"runuser -u sublet-runtime -- env HOME=/home/sublet-runtime XDG_CONFIG_HOME=/home/sublet-runtime/.config XDG_DATA_HOME=/home/sublet-runtime/.local/share XDG_RUNTIME_DIR=/run/user/1001 DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/1001/bus systemctl --user is-system-running":                                     {Stdout: "running\n"},
			"runuser -u sublet-runtime -- env HOME=/home/sublet-runtime XDG_CONFIG_HOME=/home/sublet-runtime/.config XDG_DATA_HOME=/home/sublet-runtime/.local/share XDG_RUNTIME_DIR=/run/user/1001 DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/1001/bus systemctl --user is-active sublet-netns-anchor.service":                 {Stdout: "active\n"},
			"runuser -u sublet-builder -- env HOME=/home/sublet-builder XDG_CONFIG_HOME=/home/sublet-builder/.config XDG_DATA_HOME=/home/sublet-builder/.local/share XDG_RUNTIME_DIR=/run/user/1002 DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/1002/bus systemctl --user is-system-running":                                     {Stdout: "running\n"},
			"runuser -u sublet-builder -- env HOME=/home/sublet-builder XDG_CONFIG_HOME=/home/sublet-builder/.config XDG_DATA_HOME=/home/sublet-builder/.local/share XDG_RUNTIME_DIR=/run/user/1002 DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/1002/bus podman unshare true":                                                    {},
			"runuser -u sublet-runtime -- env HOME=/home/sublet-runtime XDG_CONFIG_HOME=/home/sublet-runtime/.config XDG_DATA_HOME=/home/sublet-runtime/.local/share XDG_RUNTIME_DIR=/run/user/1001 DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/1001/bus podman unshare true":                                                    {},
			"runuser -u sublet-builder -- env HOME=/home/sublet-builder XDG_CONFIG_HOME=/home/sublet-builder/.config XDG_DATA_HOME=/home/sublet-builder/.local/share XDG_RUNTIME_DIR=/run/user/1002 DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/1002/bus podman info --format json":                                              {Stdout: `{"store":{"graphDriverName":"overlay","graphStatus":{"Native Overlay Diff":"true"}}}`},
			"runuser -u sublet-runtime -- env HOME=/home/sublet-runtime XDG_CONFIG_HOME=/home/sublet-runtime/.config XDG_DATA_HOME=/home/sublet-runtime/.local/share XDG_RUNTIME_DIR=/run/user/1001 DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/1001/bus podman info --format json":                                              {Stdout: `{"store":{"graphDriverName":"overlay","graphStatus":{"Supports shifting":"true"}}}`},
			"runuser -u sublet-runtime -- env HOME=/home/sublet-runtime XDG_CONFIG_HOME=/home/sublet-runtime/.config XDG_DATA_HOME=/home/sublet-runtime/.local/share XDG_RUNTIME_DIR=/run/user/1001 DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/1001/bus /usr/lib/systemd/user-generators/podman-system-generator -user -dryrun": {},
			"runuser -u sublet-runtime -- env HOME=/home/sublet-runtime XDG_CONFIG_HOME=/home/sublet-runtime/.config XDG_DATA_HOME=/home/sublet-runtime/.local/share XDG_RUNTIME_DIR=/run/user/1001 DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/1001/bus /usr/bin/sublet _egress-probe":                                          {},
		},
		errs: map[string]error{},
	}

	rep := d.Run(t.Context())
	if !rep.OK() {
		t.Fatalf("expected all live probes to pass as root, got: %+v", rep.Checks)
	}
	for _, name := range []string{"probe-linger", "probe-netns-anchor", "probe-cgroup-delegation", "probe-podman", "probe-quadlet", "probe-traefik-api", "probe-egress-block"} {
		if c, ok := checkByName(rep, name); !ok || c.Status != StatusOK {
			t.Errorf("probe %q = %+v, want ok", name, c)
		}
	}

	// Unprivileged as sublet-runtime (1001): cross-user builder probes degrade cleanly to StatusWarn,
	// while runtime direct DialProbe passes cleanly.
	d.CurrentUID = func() int { return 1001 }
	d.DialProbe = func(_ context.Context, _, _ string) error {
		return errors.New("connect: no route to host")
	}
	d.Runner = &fakeDoctorRunner{
		results: map[string]backend.Result{
			"systemctl is-active sublet-traefik.service":                             {Stdout: "active\n"},
			"systemctl is-active user@1001.service":                                  {Stdout: "active\n"},
			"systemctl is-active user@1002.service":                                  {Stdout: "active\n"},
			"systemctl --user is-system-running":                                     {Stdout: "running\n"},
			"systemctl --user is-active sublet-netns-anchor.service":                 {Stdout: "active\n"},
			"podman unshare true":                                                    {},
			"podman info --format json":                                              {Stdout: `{"store":{"graphDriverName":"overlay","graphStatus":{"Supports shifting":"true"}}}`},
			"/usr/lib/systemd/user-generators/podman-system-generator -user -dryrun": {},
		},
		errs: map[string]error{
			"nft -n list table inet sublet_egress": errors.New("operation not permitted"),
		},
	}
	repUnpriv := d.Run(t.Context())
	if !repUnpriv.OK() {
		t.Fatalf("expected unprivileged runtime probe run to degrade cleanly without fail, got: %+v", repUnpriv.Checks)
	}
	if c, _ := checkByName(repUnpriv, "probe-egress-block"); c.Status != StatusOK {
		t.Errorf("expected runtime direct egress probe OK, got %+v", c)
	}
	if c, _ := checkByName(repUnpriv, "nftables-egress"); c.Status != StatusOK || !strings.Contains(c.Message, "probe-egress-block") {
		t.Errorf("expected nftables-egress upgraded to OK when probe-egress-block succeeds, got %+v", c)
	}
	if c, _ := checkByName(repUnpriv, "probe-podman"); c.Status != StatusWarn {
		t.Errorf("expected cross-user builder podman probe to warn when unprivileged, got %+v", c)
	}

	// Scope=runtime as sublet-runtime (1001): zero cross-user builder warnings!
	d.Scope = "runtime"
	repRT := d.Run(t.Context())
	if c, _ := checkByName(repRT, "probe-linger"); c.Status != StatusOK {
		t.Errorf("scope=runtime probe-linger = %+v, want ok", c)
	}
	if c, _ := checkByName(repRT, "probe-podman"); c.Status != StatusOK {
		t.Errorf("scope=runtime probe-podman = %+v, want ok", c)
	}

	// Scope=builder as sublet-builder (1002): verifies builder storage + linger + podman natively.
	d.Scope = "builder"
	d.CurrentUID = func() int { return 1002 }
	d.Runner = &fakeDoctorRunner{
		results: map[string]backend.Result{
			"systemctl is-active user@1002.service": {Stdout: "active\n"},
			"systemctl --user is-system-running":    {Stdout: "running\n"},
			"podman unshare true":                   {},
			"podman info --format json":             {Stdout: `{"store":{"graphDriverName":"overlay","graphStatus":{"Native Overlay Diff":"true"}}}`},
		},
		errs: map[string]error{},
	}
	repBld := d.Run(t.Context())
	if !repBld.OK() {
		t.Fatalf("scope=builder failed: %+v", repBld.Checks)
	}
	for _, want := range []string{"storage-builder", "probe-linger-builder", "probe-cgroup-delegation-builder", "probe-podman-builder"} {
		if c, ok := checkByName(repBld, want); !ok || c.Status != StatusOK {
			t.Errorf("scope=builder %q = %+v, want ok", want, c)
		}
	}
}

func TestDoctorRuntimeScopeSkipsUnreadableBuilderStorage(t *testing.T) {
	newDoctorWithUnreadableBuilderStorage := func(scope string) *Doctor {
		d := healthyDoctor()
		d.Scope = scope
		origRead := d.ReadFile
		d.ReadFile = func(p string) ([]byte, error) {
			if p == "/home/sublet-builder/.config/containers/storage.conf" {
				return nil, os.ErrPermission
			}
			return origRead(p)
		}
		return d
	}

	// Scope=runtime (invoked as sublet-runtime over SSH) must not inspect sublet-builder's home.
	repRT := newDoctorWithUnreadableBuilderStorage("runtime").Run(t.Context())
	if !repRT.OK() {
		t.Fatalf("scope=runtime should remain OK when builder storage.conf returns EACCES, got: %+v", repRT.Checks)
	}
	if c, ok := checkByName(repRT, "storage-builder"); ok {
		t.Fatalf("scope=runtime should omit storage-builder check, got: %+v", c)
	}

	// Scope=all (default / root) must still fail closed on unreadable builder storage.conf.
	repAll := newDoctorWithUnreadableBuilderStorage("all").Run(t.Context())
	if repAll.OK() {
		t.Fatalf("scope=all should fail when builder storage.conf returns EACCES, got: %+v", repAll.Checks)
	}
	if c, ok := checkByName(repAll, "storage-builder"); !ok || c.Status != StatusFail {
		t.Fatalf("scope=all storage-builder = (%+v, ok=%v), want fail", c, ok)
	}
}

func TestDoctorFixGuardsRootSymlinkAndGroupNote(t *testing.T) {
	d := healthyDoctor()
	d.CurrentUID = func() int { return 1001 }
	if _, err := d.Fix(t.Context(), false); err == nil {
		t.Fatal("expected Fix without root to fail")
	}
	// Dry-run works without root.
	dryRep, err := d.Fix(t.Context(), true)
	if err != nil || !dryRep.OK() || !dryRep.DryRun {
		t.Fatalf("Fix dryRun: rep=%+v err=%v", dryRep, err)
	}

	// Root apply with symlink egress.toml (must refuse chmod/chown) and missing sublet-egress group (must emit note).
	d.CurrentUID = func() int { return 0 }
	d.UserGroups = func(string) ([]string, error) { return []string{"sublet-runtime"}, nil }
	origStat := d.Stat
	d.Stat = func(p string) (fs.FileInfo, error) {
		if p == "/usr/lib/tmpfiles.d/sublet-host.conf" {
			return fakeFileInfo{name: "sublet-host.conf", mode: 0o644}, nil
		}
		return origStat(p)
	}
	d.Lstat = func(p string) (fs.FileInfo, error) {
		if p == "/etc/sublet/egress.toml" {
			return fakeFileInfo{name: "egress.toml", mode: os.ModeSymlink | 0o777}, nil
		}
		return nil, os.ErrNotExist
	}
	rep, err := d.Fix(t.Context(), false)
	if err != nil || !rep.OK() {
		t.Fatalf("Fix symlink test: rep=%+v err=%v", rep, err)
	}
	foundSymlinkSkip := false
	for _, a := range rep.Actions {
		if a.Name == "egress-perms" && a.Status == "skipped" && strings.Contains(a.Detail, "symlink") {
			foundSymlinkSkip = true
		}
	}
	if !foundSymlinkSkip {
		t.Fatalf("expected symlink egress.toml to be skipped, got %+v", rep.Actions)
	}

	// Regular egress.toml + missing group -> chown/chmod + usermod + restart note.
	d.Lstat = func(p string) (fs.FileInfo, error) {
		if p == "/etc/sublet/egress.toml" {
			return fakeFileInfo{name: "egress.toml", mode: 0o644}, nil
		}
		return nil, os.ErrNotExist
	}
	rep2, err := d.Fix(t.Context(), false)
	if err != nil || !rep2.OK() {
		t.Fatalf("Fix regular egress.toml: rep=%+v err=%v", rep2, err)
	}
	if len(rep2.Notes) == 0 || !strings.Contains(rep2.Notes[0], "supplementary group") {
		t.Fatalf("expected supplementary group restart note, got %+v", rep2.Notes)
	}
}

func TestCheckStoragePOSIXACL(t *testing.T) {
	t.Parallel()

	d := &Doctor{
		RuntimeUser: "sublet-runtime",
		HomeDirOf:   func(string) string { return "/home/sublet-runtime" },
		HasDefaultACL: func(string) (bool, error) {
			return false, nil
		},
	}
	d.initDefaults()
	if got := d.checkStoragePOSIXACL(); got.Status != StatusOK {
		t.Fatalf("expected StatusOK when no default ACL present, got %+v", got)
	}

	d.HasDefaultACL = func(p string) (bool, error) {
		return p == "/home/sublet-runtime", nil
	}
	got := d.checkStoragePOSIXACL()
	if got.Status != StatusFail {
		t.Fatalf("expected StatusFail when default ACL present, got %+v", got)
	}
	if !strings.Contains(got.Hint, "setfacl -b -R /home/sublet-runtime") {
		t.Fatalf("expected setfacl hint, got %q", got.Hint)
	}

	d.HasDefaultACL = func(string) (bool, error) {
		return false, os.ErrPermission
	}
	gotFail := d.checkStoragePOSIXACL()
	if gotFail.Status != StatusFail || !strings.Contains(gotFail.Message, "cannot inspect POSIX default ACLs") {
		t.Fatalf("expected StatusFail on getxattr permission error, got %+v", gotFail)
	}
}

func TestDoctorFirewallConflictsUFWAndNFTables(t *testing.T) {
	t.Parallel()

	t.Run("ufw enabled without nftables.service is OK", func(t *testing.T) {
		d := healthyDoctor()
		origRead := d.ReadFile
		d.ReadFile = func(p string) ([]byte, error) {
			if p == "/etc/ufw/ufw.conf" {
				return []byte("ENABLED=yes\n"), nil
			}
			return origRead(p)
		}
		got := d.checkFirewallConflicts(t.Context())
		if got.Status != StatusOK {
			t.Fatalf("expected StatusOK when ufw enabled and nftables.service disabled, got %+v", got)
		}
	})

	t.Run("ufw disabled in conf with nftables.service enabled is OK", func(t *testing.T) {
		d := healthyDoctor()
		origRead := d.ReadFile
		d.ReadFile = func(p string) ([]byte, error) {
			if p == "/etc/ufw/ufw.conf" {
				return []byte("ENABLED=no\n"), nil
			}
			return origRead(p)
		}
		d.Runner = &fakeDoctorRunner{
			results: map[string]backend.Result{
				"systemctl is-enabled nftables.service": {Stdout: "enabled\n"},
				"systemctl is-active nftables.service":  {Stdout: "active\n"},
			},
			errs: map[string]error{},
		}
		got := d.checkFirewallConflicts(t.Context())
		if got.Status != StatusOK {
			t.Fatalf("expected StatusOK when ufw is disabled in ufw.conf, got %+v", got)
		}
	})

	t.Run("ufw enabled alongside enabled nftables.service warns", func(t *testing.T) {
		d := healthyDoctor()
		origRead := d.ReadFile
		d.ReadFile = func(p string) ([]byte, error) {
			if p == "/etc/ufw/ufw.conf" {
				return []byte("# comment\nENABLED=yes\n"), nil
			}
			return origRead(p)
		}
		d.Runner = &fakeDoctorRunner{
			results: map[string]backend.Result{
				"systemctl is-enabled nftables.service": {Stdout: "enabled\n"},
			},
			errs: map[string]error{},
		}
		got := d.checkFirewallConflicts(t.Context())
		if got.Status != StatusWarn || !strings.Contains(got.Message, "flush ruleset") || !strings.Contains(got.Hint, "disable --now nftables.service") {
			t.Fatalf("expected ufw+nftables.service warning, got %+v", got)
		}
	})
}

func TestProbeLingerWaitsForStarting(t *testing.T) {
	newStartingDoctor := func(waitRes backend.Result, waitErr error) *Doctor {
		d := healthyDoctor()
		d.initDefaults()
		d.CurrentUID = func() int { return 1001 }
		d.StartingWaitTimeout = 50 * time.Millisecond
		origStat := d.Stat
		d.Stat = func(p string) (fs.FileInfo, error) {
			if p == "/run/user/1001/bus" {
				return fakeFileInfo{name: "bus", mode: os.ModeSocket | 0o600}, nil
			}
			return origStat(p)
		}
		d.Runner = &fakeDoctorRunner{
			results: map[string]backend.Result{
				"systemctl is-active user@1001.service":             {Stdout: "active\n"},
				"systemctl --user is-system-running":                {Stdout: "starting\n"},
				"systemctl --user is-system-running --wait":         waitRes,
				"systemctl --user list-jobs --no-pager --no-legend": {Stdout: "67 sublet-boot-converge.service start running\n"},
			},
			errs: map[string]error{
				"systemctl --user is-system-running":        errors.New("exit status 1"),
				"systemctl --user is-system-running --wait": waitErr,
			},
		}
		return d
	}

	t.Run("starting transitions to running via --wait", func(t *testing.T) {
		d := newStartingDoctor(backend.Result{Stdout: "running\n"}, nil)
		got := d.probeLingeredSystemdFor(t.Context(), "probe-linger", []string{d.RuntimeUser})
		if got.Status != StatusOK {
			t.Fatalf("expected StatusOK after --wait settles to running, got %+v", got)
		}
	})

	t.Run("starting transitions to degraded via --wait", func(t *testing.T) {
		d := newStartingDoctor(backend.Result{Stdout: "degraded\n"}, errors.New("exit status 1"))
		got := d.probeLingeredSystemdFor(t.Context(), "probe-linger", []string{d.RuntimeUser})
		if got.Status != StatusOK {
			t.Fatalf("expected StatusOK after --wait settles to degraded, got %+v", got)
		}
	})

	t.Run("starting timeout fails with stuck jobs diagnostic", func(t *testing.T) {
		d := newStartingDoctor(backend.Result{}, context.DeadlineExceeded)
		got := d.probeLingeredSystemdFor(t.Context(), "probe-linger", []string{d.RuntimeUser})
		if got.Status != StatusFail || !strings.Contains(got.Message, `state="starting"`) || !strings.Contains(got.Message, "sublet-boot-converge.service") {
			t.Fatalf("expected StatusFail with starting state and jobs list, got %+v", got)
		}
	})
}

func TestDoctorProbeRuntimeNetNSAnchor(t *testing.T) {
	t.Run("active returns OK", func(t *testing.T) {
		d := healthyDoctor()
		d.initDefaults()
		d.CurrentUID = func() int { return 1001 }
		d.Runner = &fakeDoctorRunner{
			results: map[string]backend.Result{
				"systemctl --user is-active sublet-netns-anchor.service": {Stdout: "active\n"},
			},
			errs: map[string]error{},
		}
		got := d.probeRuntimeNetNSAnchor(t.Context())
		if got.Status != StatusOK {
			t.Fatalf("expected StatusOK, got %+v", got)
		}
	})

	t.Run("inactive returns Fail", func(t *testing.T) {
		d := healthyDoctor()
		d.initDefaults()
		d.CurrentUID = func() int { return 1001 }
		d.Runner = &fakeDoctorRunner{
			results: map[string]backend.Result{
				"systemctl --user is-active sublet-netns-anchor.service": {Stdout: "inactive\n"},
			},
			errs: map[string]error{
				"systemctl --user is-active sublet-netns-anchor.service": errors.New("exit status 3"),
			},
		}
		got := d.probeRuntimeNetNSAnchor(t.Context())
		if got.Status != StatusFail || !strings.Contains(got.Message, `state="inactive"`) {
			t.Fatalf("expected StatusFail with inactive state, got %+v", got)
		}
	})

	t.Run("cross-user unprivileged warns", func(t *testing.T) {
		d := healthyDoctor()
		d.initDefaults()
		d.CurrentUID = func() int { return 1002 }
		got := d.probeRuntimeNetNSAnchor(t.Context())
		if got.Status != StatusWarn {
			t.Fatalf("expected StatusWarn for cross-user unprivileged check, got %+v", got)
		}
	})
}
