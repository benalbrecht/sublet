package doctor

import (
	"context"
	"errors"
	"io/fs"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/hostsync"
)

type fakeFileInfo struct {
	name string
	mode fs.FileMode
}

func TestAllocSubIDCheckDistinguishesFreshFromIncompleteState(t *testing.T) {
	d := healthyDoctor()
	d.BaseDir = t.TempDir()
	d.ReadFile, d.ReadDir = os.ReadFile, os.ReadDir
	apps := filepath.Join(d.BaseDir, "apps")
	if err := os.Mkdir(apps, 0o700); err != nil {
		t.Fatal(err)
	}
	var fails []string
	d.checkAllocSubIDDrift(&fails)
	if len(fails) != 0 {
		t.Fatalf("fresh store: %v", fails)
	}
	if err := os.Mkdir(filepath.Join(apps, "demo"), 0o700); err != nil {
		t.Fatal(err)
	}
	d.checkAllocSubIDDrift(&fails)
	if len(fails) != 1 {
		t.Fatalf("missing baseline beside app: %v", fails)
	}
	if err := os.WriteFile(filepath.Join(apps, ".alloc.state"), []byte("subuid_start = 123\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	fails = nil
	d.checkAllocSubIDDrift(&fails)
	if len(fails) != 1 || !strings.Contains(fails[0], "subgid_start") {
		t.Fatalf("partial baseline: %v", fails)
	}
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
		"/etc/os-release":                    "ID=debian\nVERSION_ID=\"13\"\nVERSION_CODENAME=trixie\nPRETTY_NAME=\"Debian GNU/Linux 13 (trixie)\"\n",
		"/proc/sys/user/max_user_namespaces": "63149\n",
		"/etc/subuid":                        "debian:100000:65536\nsublet-builder:200000:65536\nsublet-runtime:1000000:65536000\n",
		"/etc/subgid":                        "debian:100000:65536\nsublet-builder:200000:65536\nsublet-runtime:1000000:65536000\n",
		"/etc/sublet/traefik.yml":            "entryPoints:\n  web:\n    address: \":80\"\n  websecure:\n    address: \":443\"\n    http:\n      tls: {}\n  sublet-internal:\n    address: \"127.0.0.1:17443\"\n  sublet-api:\n    address: \"127.0.0.1:18000\"\n",
		"/etc/systemd/system/user@1001.service.d/zz-sublet-delegate.conf":                "[Service]\nDelegate=cpu cpuset io memory pids\n",
		"/etc/systemd/system/user@1002.service.d/zz-sublet-delegate.conf":                "[Service]\nDelegate=cpu cpuset io memory pids\n",
		"/sys/fs/cgroup/user.slice/user-1001.slice/user@1001.service/cgroup.controllers": "cpuset cpu io memory pids\n",
		"/sys/fs/cgroup/user.slice/user-1002.slice/user@1002.service/cgroup.controllers": "cpuset cpu io memory pids\n",
		"/home/sublet-builder/.config/containers/storage.conf":                           "[storage]\ndriver = \"overlay\"\n# mount_program = \"/usr/bin/fuse-overlayfs\"\n",
		"/home/sublet-runtime/.config/containers/storage.conf":                           "[storage]\ndriver = \"overlay\"\n[storage.options.overlay]\nmount_program = \"/usr/bin/fuse-overlayfs\"\n",
		"/etc/nftables.d/sublet-egress.nft":                                              hostsync.RenderNFTablesPolicy(1001, 1002),
	}
	stats := map[string]fs.FileInfo{
		"/var/lib/systemd/linger/sublet-runtime":           fakeFileInfo{name: "sublet-runtime", mode: 0o644},
		"/var/lib/systemd/linger/sublet-builder":           fakeFileInfo{name: "sublet-builder", mode: 0o644},
		"/var/lib/sublet/apps":                             fakeFileInfo{name: "apps", mode: fs.ModeDir | 0o750},
		"/var/lib/sublet/oci-stage":                        fakeFileInfo{name: "oci-stage", mode: fs.ModeDir | fs.ModeSetgid | 0o750},
		"/var/lib/sublet/traefik/apps.d":                   fakeFileInfo{name: "apps.d", mode: fs.ModeDir | fs.ModeSetgid | 0o750},
		"/var/lib/sublet/traefik/apps.d/_internal/api.yml": fakeFileInfo{name: "api.yml", mode: 0o644},
		"/var/lib/sublet/telemetry/apps":                   fakeFileInfo{name: "apps", mode: fs.ModeDir | fs.ModeSetgid | 0o750},
	}
	return &Doctor{
		BaseDir: "/var/lib/sublet",
		Runner: &fakeDoctorRunner{
			results: map[string]backend.Result{
				"nft -n list table inet sublet_egress":       {Stdout: hostsync.RenderNFTablesPolicy(1001, 1002)},
				"systemctl is-active sublet-traefik.service": {Stdout: "active\n"},
				"systemctl is-active firewalld.service":      {Stdout: "inactive\n"},
				"systemctl is-active docker.service":         {Stdout: "inactive\n"},
			},
			errs: map[string]error{},
		},
		LookPath:        func(bin string) (string, error) { return "/usr/bin/" + bin, nil },
		CheckNetworkDNS: func(context.Context, int) error { return nil },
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
		Lstat: func(p string) (fs.FileInfo, error) {
			if fi, ok := stats[p]; ok {
				return fi, nil
			}
			return nil, os.ErrNotExist
		},
		ReadDir: func(p string) ([]os.DirEntry, error) {
			if p == "/etc/systemd/system/user@1001.service.d" || p == "/etc/systemd/system/user@1002.service.d" {
				return []os.DirEntry{fakeDirEntry{name: "zz-sublet-delegate.conf"}}, nil
			}
			return nil, os.ErrNotExist
		},
		HomeDirOf: func(u string) string { return filepath.Join("/home", u) },
		LookupUID: func(u string) (uint32, error) {
			if u == "sublet-runtime" {
				return 1001, nil
			}
			return 1002, nil
		},
		UserGroups: func(string) ([]string, error) { return []string{"sublet-runtime", "sublet-egress"}, nil },
		CurrentUID: func() int { return 0 },
		DiskStat: func(string) (DiskUsage, error) {
			return DiskUsage{FreeBytes: 20 << 30, TotalBytes: 50 << 30, FreeInodes: 500000, TotalInodes: 1000000}, nil
		},
	}
}

func TestDoctorAllHealthyIgnoresCommentedBuilderFuse(t *testing.T) {
	d := healthyDoctor()
	rep := d.Run(t.Context())
	if !rep.OK() {
		t.Fatalf("expected healthy doctor report (commented fuse-overlayfs must be ignored), got: %+v", rep.Checks)
	}
	for _, c := range rep.Checks {
		if c.Status != StatusOK {
			t.Errorf("check %q = %s (%s), want ok", c.Name, c.Status, c.Message)
		}
	}
}

func TestDoctorDetectsCommentedRuntimeFuseAndOverlaps(t *testing.T) {
	d := healthyDoctor()
	origRead := d.ReadFile
	d.ReadFile = func(p string) ([]byte, error) {
		switch p {
		case "/etc/subuid":
			// Builder overlaps another host user (alice).
			return []byte("alice:180000:65536\nsublet-builder:200000:65536\nsublet-runtime:1000000:65536000\n"), nil
		case "/home/sublet-builder/.config/containers/storage.conf":
			return []byte("[storage.options.overlay]\nmount_program = \"/usr/bin/fuse-overlayfs\"\n"), nil
		case "/home/sublet-runtime/.config/containers/storage.conf":
			// Commented-out fuse-overlayfs must FAIL runtime storage check.
			return []byte("[storage.options.overlay]\n# mount_program = \"/usr/bin/fuse-overlayfs\"\n"), nil
		case "/etc/systemd/system/user@1001.service.d/zz-sublet-delegate.conf":
			return []byte("[Service]\n# Delegate=cpu cpuset io memory pids\n"), nil
		case "/etc/nftables.d/sublet-egress.nft":
			return []byte("# ip daddr { 169.254.0.0/16, 192.168.0.0/16 } reject\n"), nil
		}
		return origRead(p)
	}
	rep := d.Run(t.Context())
	if rep.OK() {
		t.Fatal("expected doctor report to fail")
	}
	failed := map[string]bool{}
	for _, c := range rep.Checks {
		if c.Status == StatusFail {
			failed[c.Name] = true
		}
	}
	for _, want := range []string{"subuid", "storage-builder", "storage-runtime", "cgroup-delegation", "nftables-egress"} {
		if !failed[want] {
			t.Errorf("expected check %q to fail, got %+v", want, rep.Checks)
		}
	}
}

func TestDoctorWarnsOnUnprivilegedNFTCheckAndDetectsMissingBinariesAndDirs(t *testing.T) {
	d := healthyDoctor()
	d.Runner = &fakeDoctorRunner{
		results: map[string]backend.Result{
			"systemctl is-active sublet-traefik.service": {Stdout: "active\n"},
		},
		errs: map[string]error{
			"nft -n list table inet sublet_egress": errors.New("nft failed: operation not permitted"),
		},
	}
	rep := d.Run(t.Context())
	if !rep.OK() {
		t.Fatalf("expected unprivileged doctor run to pass without fatal failure, got %+v", rep.Checks)
	}
	statuses := map[string]Status{}
	for _, c := range rep.Checks {
		statuses[c.Name] = c.Status
	}
	if statuses["nftables-egress"] != StatusWarn {
		t.Fatalf("expected nftables-egress=warn when unprivileged, got %s", statuses["nftables-egress"])
	}
	for _, c := range rep.Checks {
		if c.Name == "nftables-egress" {
			if !strings.Contains(c.Hint, "sublet doctor --probe") || !strings.Contains(c.Hint, "sudo sublet doctor") {
				t.Fatalf("nftables-egress hint = %q, want both `sublet doctor --probe` and `sudo sublet doctor`", c.Hint)
			}
		}
	}

	// Stopped sublet-traefik.service must now fail closed (StatusFail).
	d.Runner = &fakeDoctorRunner{
		results: map[string]backend.Result{
			"systemctl is-active sublet-traefik.service": {Stdout: "inactive\n"},
		},
		errs: map[string]error{
			"nft -n list table inet sublet_egress": errors.New("nft failed: operation not permitted"),
		},
	}
	repStopped := d.Run(t.Context())
	if repStopped.OK() {
		t.Fatalf("expected inactive sublet-traefik.service to fail doctor, got %+v", repStopped.Checks)
	}
	for _, c := range repStopped.Checks {
		if c.Name == "traefik" && c.Status != StatusFail {
			t.Fatalf("expected traefik=fail when inactive, got %s", c.Status)
		}
	}

	// Missing binaries & missing SGID / linger.
	d.LookPath = func(bin string) (string, error) {
		if bin == "pasta" || bin == "nft" {
			return "", errors.New("not found")
		}
		return "/usr/bin/" + bin, nil
	}
	origStat := d.Stat
	d.Stat = func(p string) (fs.FileInfo, error) {
		switch p {
		case "/usr/sbin/nft":
			return fakeFileInfo{name: "nft", mode: 0o755}, nil
		case "/var/lib/systemd/linger/sublet-builder":
			return nil, os.ErrNotExist
		case "/var/lib/sublet/oci-stage":
			return fakeFileInfo{name: "oci-stage", mode: fs.ModeDir | 0o750}, nil // missing SGID
		}
		return origStat(p)
	}
	rep2 := d.Run(t.Context())
	if rep2.OK() {
		t.Fatal("expected failures for missing pasta, linger, and SGID")
	}
	failed := map[string]bool{}
	for _, c := range rep2.Checks {
		if c.Status == StatusFail {
			failed[c.Name] = true
		}
	}
	for _, want := range []string{"binaries", "linger", "directories"} {
		if !failed[want] {
			t.Errorf("expected %q to fail", want)
		}
	}
}

func TestDoctorEgressChecks(t *testing.T) {
	baseWithTraefik := func(mode fs.FileMode, uid, gid uint32, body string, active bool, traefikYML string) CheckResult {
		d := healthyDoctor()
		origStat := d.Stat
		d.Stat = func(p string) (fs.FileInfo, error) {
			if p == "/etc/sublet/egress.toml" {
				return fakeFileInfo{name: "egress.toml", mode: mode}, nil
			}
			return origStat(p)
		}
		origRead := d.ReadFile
		d.ReadFile = func(p string) ([]byte, error) {
			switch p {
			case "/etc/sublet/egress.toml":
				return []byte(body), nil
			case "/etc/sublet/traefik.yml":
				return []byte(traefikYML), nil
			}
			return origRead(p)
		}
		d.FileOwner = func(fs.FileInfo) (uint32, uint32, bool) { return uid, gid, true }
		d.LookupGroupGID = func(name string) (uint32, error) {
			if name == "sublet-egress" {
				return 991, nil
			}
			return 0, os.ErrNotExist
		}
		d.LocalAddrs = func() ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("192.168.10.10")}, nil
		}
		if active {
			if fr, ok := d.Runner.(*fakeDoctorRunner); ok {
				fr.results["systemctl is-active sublet-egress.service"] = backend.Result{Stdout: "active\n"}
			}
		}
		d.initDefaults()
		return d.checkEgress(t.Context())
	}
	defaultTraefik := "entryPoints:\n  websecure:\n    address: \":443\"\n  sublet-internal:\n    address: \"127.0.0.1:17443\"\n"
	legacyTraefik := "entryPoints:\n  websecure:\n    address: \":443\"\n"
	base := func(mode fs.FileMode, uid, gid uint32, body string, active bool) CheckResult {
		return baseWithTraefik(mode, uid, gid, body, active, defaultTraefik)
	}

	validLocal := "[services.kc]\ntarget='127.0.0.1:17443'\nsni=['auth.example.com']\nalias='auth.example.com'\nport=443\nallow_apps=['myapp']\n"
	validRemote := "[services.kc]\ntarget='192.168.10.50:443'\nsni=['auth.example.com']\nalias='auth.example.com'\nport=443\nallow_apps=['myapp']\n"
	frontingLocalLoop := "[services.kc]\ntarget='127.0.0.1:443'\nsni=['auth.example.com']\nalias='auth.example.com'\nport=443\nallow_apps=['myapp']\n"
	frontingLocalLAN := "[services.kc]\ntarget='192.168.10.10:443'\nsni=['auth.example.com']\nalias='auth.example.com'\nport=443\nallow_apps=['myapp']\n"
	frontingUnspecified := "[services.kc]\ntarget='0.0.0.0:443'\nsni=['auth.example.com']\nalias='auth.example.com'\nport=443\nallow_apps=['myapp']\n"

	if r := base(0o640, 0, 991, validLocal, true); r.Status != StatusOK {
		t.Errorf("valid 0640 local 17443 = %+v, want ok", r)
	}
	if r := baseWithTraefik(0o640, 0, 991, validLocal, true, legacyTraefik); r.Status != StatusFail || !strings.Contains(r.Message, "sublet-internal") {
		t.Errorf("missing sublet-internal entrypoint in traefik.yml = %+v, want fail", r)
	}

	// Outdated (deleted) binary on sublet-egress.service -> StatusWarn with maintenance-window restart hint.
	{
		d := healthyDoctor()
		origStat := d.Stat
		d.Stat = func(p string) (fs.FileInfo, error) {
			if p == "/etc/sublet/egress.toml" {
				return fakeFileInfo{name: "egress.toml", mode: 0o640}, nil
			}
			return origStat(p)
		}
		origRead := d.ReadFile
		d.ReadFile = func(p string) ([]byte, error) {
			switch p {
			case "/etc/sublet/egress.toml":
				return []byte(validLocal), nil
			case "/etc/sublet/traefik.yml":
				return []byte(defaultTraefik), nil
			}
			return origRead(p)
		}
		d.FileOwner = func(fs.FileInfo) (uint32, uint32, bool) { return 0, 991, true }
		d.LookupGroupGID = func(name string) (uint32, error) {
			if name == "sublet-egress" {
				return 991, nil
			}
			return 0, os.ErrNotExist
		}
		if fr, ok := d.Runner.(*fakeDoctorRunner); ok {
			fr.results["systemctl is-active sublet-egress.service"] = backend.Result{Stdout: "active\n"}
			fr.results["systemctl show --property=MainPID --value sublet-egress.service"] = backend.Result{Stdout: "745\n"}
		}
		d.Readlink = func(p string) (string, error) {
			if p == "/proc/745/exe" {
				return "/usr/bin/sublet (deleted)", nil
			}
			return "", os.ErrNotExist
		}
		d.initDefaults()
		if r := d.checkEgress(t.Context()); r.Status != StatusWarn || !strings.Contains(r.Message, "outdated binary") || !strings.Contains(r.Hint, "systemctl restart sublet-egress.service") {
			t.Errorf("deleted binary check = %+v, want warn with restart hint", r)
		}
	}

	// Stale policy.sha256 -> StatusWarn with reload hint.
	{
		d := healthyDoctor()
		origStat := d.Stat
		d.Stat = func(p string) (fs.FileInfo, error) {
			if p == "/etc/sublet/egress.toml" {
				return fakeFileInfo{name: "egress.toml", mode: 0o640}, nil
			}
			return origStat(p)
		}
		origRead := d.ReadFile
		d.ReadFile = func(p string) ([]byte, error) {
			switch p {
			case "/etc/sublet/egress.toml":
				return []byte(validLocal), nil
			case "/etc/sublet/traefik.yml":
				return []byte(defaultTraefik), nil
			case "/run/sublet-egress/policy.sha256":
				return []byte(strings.Repeat("0", 64) + "\n"), nil
			}
			return origRead(p)
		}
		d.FileOwner = func(fs.FileInfo) (uint32, uint32, bool) { return 0, 991, true }
		d.LookupGroupGID = func(name string) (uint32, error) {
			if name == "sublet-egress" {
				return 991, nil
			}
			return 0, os.ErrNotExist
		}
		if fr, ok := d.Runner.(*fakeDoctorRunner); ok {
			fr.results["systemctl is-active sublet-egress.service"] = backend.Result{Stdout: "active\n"}
		}
		d.initDefaults()
		if r := d.checkEgress(t.Context()); r.Status != StatusWarn || !strings.Contains(r.Message, "out of date") || !strings.Contains(r.Hint, "systemctl reload sublet-egress.service") {
			t.Errorf("stale policy digest check = %+v, want warn with reload hint", r)
		}
	}

	// Stale policy.sha256 with 0 services configured (all services removed without reload) -> StatusWarn.
	{
		d := healthyDoctor()
		origStat := d.Stat
		d.Stat = func(p string) (fs.FileInfo, error) {
			if p == "/etc/sublet/egress.toml" {
				return fakeFileInfo{name: "egress.toml", mode: 0o640}, nil
			}
			return origStat(p)
		}
		origRead := d.ReadFile
		d.ReadFile = func(p string) ([]byte, error) {
			switch p {
			case "/etc/sublet/egress.toml":
				return []byte("# empty\n"), nil
			case "/run/sublet-egress/policy.sha256":
				return []byte(strings.Repeat("0", 64) + "\n"), nil
			}
			return origRead(p)
		}
		d.FileOwner = func(fs.FileInfo) (uint32, uint32, bool) { return 0, 991, true }
		d.LookupGroupGID = func(name string) (uint32, error) {
			if name == "sublet-egress" {
				return 991, nil
			}
			return 0, os.ErrNotExist
		}
		d.initDefaults()
		if r := d.checkEgress(t.Context()); r.Status != StatusWarn || !strings.Contains(r.Message, "out of date") || !strings.Contains(r.Hint, "systemctl reload sublet-egress.service") {
			t.Errorf("empty-config stale policy digest check = %+v, want warn with reload hint", r)
		}
	}
	if r := base(0o640, 0, 991, validRemote, true); r.Status != StatusOK {
		t.Errorf("valid remote LAN target = %+v, want ok", r)
	}
	if r := base(0o644, 0, 991, validLocal, true); r.Status != StatusFail || !strings.Contains(r.Message, "0644") {
		t.Errorf("0644 world-readable = %+v, want fail", r)
	}
	if r := base(0o660, 0, 991, validLocal, true); r.Status != StatusFail {
		t.Errorf("0660 group-writable = %+v, want fail", r)
	}
	if r := base(0o640, 1001, 991, validLocal, true); r.Status != StatusFail || !strings.Contains(r.Message, "owned by root") {
		t.Errorf("non-root owner = %+v, want fail", r)
	}
	if r := base(0o640, 0, 1001, validLocal, true); r.Status != StatusFail || !strings.Contains(r.Message, "group gid") {
		t.Errorf("wrong group = %+v, want fail", r)
	}
	if r := base(0o640, 0, 991, validLocal, false); r.Status != StatusFail || !strings.Contains(r.Message, "not active") {
		t.Errorf("inactive daemon = %+v, want fail", r)
	}
	if r := base(0o640, 0, 991, frontingLocalLoop, true); r.Status != StatusWarn || !strings.Contains(r.Message, "domain-fronting") {
		t.Errorf("local 127.0.0.1:443 = %+v, want warn", r)
	}
	if r := base(0o640, 0, 991, frontingLocalLAN, true); r.Status != StatusWarn || !strings.Contains(r.Message, "domain-fronting") {
		t.Errorf("local LAN IP :443 = %+v, want warn", r)
	}
	if r := base(0o640, 0, 991, frontingUnspecified, true); r.Status != StatusFail || !strings.Contains(r.Message, "unspecified") {
		t.Errorf("local 0.0.0.0:443 = %+v, want fail on unspecified address", r)
	}
}
func TestDoctorTraefikAccessLogHeaderDrift(t *testing.T) {
	base := func(traefikYAML string) CheckResult {
		d := healthyDoctor()
		origRead := d.ReadFile
		d.ReadFile = func(p string) ([]byte, error) {
			if p == "/etc/sublet/traefik.yml" {
				return []byte(traefikYAML), nil
			}
			return origRead(p)
		}
		return d.checkUpgradeDrift()
	}

	// JSON accessLog without fields.headers drops User-Agent & Referer -> MUST warn.
	dropYAML := `
entryPoints:
  sublet-api:
    address: "127.0.0.1:18000"
  sublet-internal:
    address: "127.0.0.1:17443"
accessLog:
  filePath: /var/lib/sublet/telemetry/traefik/access.log
  format: json
`
	if r := base(dropYAML); r.Status != StatusWarn || !strings.Contains(r.Message, "User-Agent") || !strings.Contains(r.Message, "Referer") {
		t.Fatalf("expected warning for dropped User-Agent/Referer, got %+v", r)
	}

	// JSON accessLog keeping User-Agent only -> MUST warn about Referer.
	partialYAML := `
entryPoints:
  sublet-api:
    address: "127.0.0.1:18000"
  sublet-internal:
    address: "127.0.0.1:17443"
accessLog:
  filePath: /var/lib/sublet/telemetry/traefik/access.log
  format: json
  fields:
    headers:
      defaultMode: drop
      names:
        User-Agent: keep
`
	if r := base(partialYAML); r.Status != StatusWarn || !strings.Contains(r.Message, "Referer") {
		t.Fatalf("expected warning for dropped Referer, got %+v", r)
	}

	// JSON accessLog keeping both User-Agent and Referer -> OK.
	okYAML := `
entryPoints:
  sublet-api:
    address: "127.0.0.1:18000"
  sublet-internal:
    address: "127.0.0.1:17443"
accessLog:
  filePath: /var/lib/sublet/telemetry/traefik/access.log
  format: json
  fields:
    headers:
      defaultMode: drop
      names:
        User-Agent: keep
        Referer: keep
`
	if r := base(okYAML); r.Status != StatusOK {
		t.Fatalf("expected StatusOK when User-Agent and Referer are kept, got %+v", r)
	}
}
func TestDoctorRejectsShrunkenFirewallAndPermissiveAppsDir(t *testing.T) {
	// 1. Live nftables missing 100.64.0.0/10 (shrunken firewall) MUST FAIL.
	d := healthyDoctor()
	shrunken := strings.ReplaceAll(hostsync.RenderNFTablesPolicy(1001, 1002), ", 100.64.0.0/10", "")
	if fr, ok := d.Runner.(*fakeDoctorRunner); ok {
		fr.results["nft -n list table inet sublet_egress"] = backend.Result{Stdout: shrunken}
	}
	if r := d.checkNFTables(t.Context()); r.Status != StatusFail || !strings.Contains(r.Message, "100.64.0.0/10") {
		t.Fatalf("expected shrunken live nftables to fail, got %+v", r)
	}

	// 2. Permissive 0755 on /var/lib/sublet/apps MUST FAIL checkDirectories.
	d2 := healthyDoctor()
	origStat := d2.Stat
	d2.Stat = func(p string) (fs.FileInfo, error) {
		if p == "/var/lib/sublet/apps" {
			return fakeFileInfo{name: "apps", mode: fs.ModeDir | 0o755}, nil
		}
		return origStat(p)
	}
	if r := d2.checkDirectories(); r.Status != StatusFail || !strings.Contains(r.Message, "0755") {
		t.Fatalf("expected 0755 apps/ to fail checkDirectories, got %+v", r)
	}

	// 3. Group-writable 2770 on /var/lib/sublet/oci-stage MUST FAIL checkDirectories.
	d3 := healthyDoctor()
	origStat3 := d3.Stat
	d3.Stat = func(p string) (fs.FileInfo, error) {
		if p == "/var/lib/sublet/oci-stage" {
			return fakeFileInfo{name: "oci-stage", mode: fs.ModeDir | fs.ModeSetgid | 0o770}, nil
		}
		return origStat3(p)
	}
	if r := d3.checkDirectories(); r.Status != StatusFail || !strings.Contains(r.Message, "0770") {
		t.Fatalf("expected 2770 oci-stage/ to fail checkDirectories, got %+v", r)
	}
}

func TestDoctorCgroupDelegationPerUIDAndProbeAndFix(t *testing.T) {
	t.Run("per-UID present is OK", func(t *testing.T) {
		d := healthyDoctor()
		d.initDefaults()
		if got := d.checkCgroupDelegation(); got.Status != StatusOK {
			t.Fatalf("expected StatusOK, got %+v", got)
		}
	})

	t.Run("missing for one user fails", func(t *testing.T) {
		d := healthyDoctor()
		d.initDefaults()
		d.ReadDir = func(p string) ([]os.DirEntry, error) {
			if p == "/etc/systemd/system/user@1001.service.d" {
				return []os.DirEntry{fakeDirEntry{name: "zz-sublet-delegate.conf"}}, nil
			}
			return nil, os.ErrNotExist
		}
		got := d.checkCgroupDelegation()
		if got.Status != StatusFail || !strings.Contains(got.Message, "sublet-builder") {
			t.Fatalf("expected StatusFail mentioning sublet-builder, got %+v", got)
		}
	})

	t.Run("subset of controllers fails", func(t *testing.T) {
		d := healthyDoctor()
		d.initDefaults()
		origRead := d.ReadFile
		d.ReadFile = func(p string) ([]byte, error) {
			if p == "/etc/systemd/system/user@1001.service.d/zz-sublet-delegate.conf" {
				return []byte("[Service]\nDelegate=cpu memory pids\n"), nil
			}
			return origRead(p)
		}
		got := d.checkCgroupDelegation()
		if got.Status != StatusFail || !strings.Contains(got.Message, "sublet-runtime") {
			t.Fatalf("expected StatusFail for controller subset, got %+v", got)
		}
	})

	t.Run("Delegate=yes is OK", func(t *testing.T) {
		d := healthyDoctor()
		d.initDefaults()
		origRead := d.ReadFile
		d.ReadFile = func(p string) ([]byte, error) {
			if p == "/etc/systemd/system/user@1001.service.d/zz-sublet-delegate.conf" {
				return []byte("[Service]\nDelegate=yes\n"), nil
			}
			return origRead(p)
		}
		if got := d.checkCgroupDelegation(); got.Status != StatusOK {
			t.Fatalf("expected StatusOK for Delegate=yes, got %+v", got)
		}
	})

	t.Run("Delegate=no after Delegate=yes fails", func(t *testing.T) {
		d := healthyDoctor()
		d.initDefaults()
		origRead := d.ReadFile
		d.ReadFile = func(p string) ([]byte, error) {
			if p == "/etc/systemd/system/user@1001.service.d/zz-sublet-delegate.conf" {
				return []byte("[Service]\nDelegate=yes\nDelegate=no\n"), nil
			}
			return origRead(p)
		}
		if got := d.checkCgroupDelegation(); got.Status != StatusFail {
			t.Fatalf("expected StatusFail when Delegate=no overrides Delegate=yes, got %+v", got)
		}
	})

	t.Run("later drop-in overriding Delegate= fails", func(t *testing.T) {
		d := healthyDoctor()
		d.initDefaults()
		origReadDir := d.ReadDir
		origRead := d.ReadFile
		d.ReadDir = func(p string) ([]os.DirEntry, error) {
			if p == "/etc/systemd/system/user@1001.service.d" {
				return []os.DirEntry{
					fakeDirEntry{name: "zz-override.conf"},
					fakeDirEntry{name: "10-sublet.conf"},
				}, nil
			}
			return origReadDir(p)
		}
		d.ReadFile = func(p string) ([]byte, error) {
			switch p {
			case "/etc/systemd/system/user@1001.service.d/10-sublet.conf":
				return []byte("[Service]\nDelegate=cpu cpuset io memory pids\n"), nil
			case "/etc/systemd/system/user@1001.service.d/zz-override.conf":
				return []byte("[Service]\nDelegate=\n"), nil
			}
			return origRead(p)
		}
		if got := d.checkCgroupDelegation(); got.Status != StatusFail {
			t.Fatalf("expected StatusFail when later drop-in clears Delegate=, got %+v", got)
		}
	})

	t.Run("controllers split across drop-ins are combined", func(t *testing.T) {
		d := healthyDoctor()
		d.initDefaults()
		origReadDir := d.ReadDir
		origRead := d.ReadFile
		d.ReadDir = func(p string) ([]os.DirEntry, error) {
			if p == "/etc/systemd/system/user@1001.service.d" {
				return []os.DirEntry{
					fakeDirEntry{name: "20-rest.conf"},
					fakeDirEntry{name: "10-cpu.conf"},
				}, nil
			}
			return origReadDir(p)
		}
		d.ReadFile = func(p string) ([]byte, error) {
			switch p {
			case "/etc/systemd/system/user@1001.service.d/10-cpu.conf":
				return []byte("[Service]\nDelegate=cpu cpuset\n"), nil
			case "/etc/systemd/system/user@1001.service.d/20-rest.conf":
				return []byte("[Service]\nDelegate=io memory pids\n"), nil
			}
			return origRead(p)
		}
		if got := d.checkCgroupDelegation(); got.Status != StatusOK {
			t.Fatalf("expected StatusOK when controllers are split across drop-ins, got %+v", got)
		}
	})

	t.Run("stale global drop-in warns", func(t *testing.T) {
		d := healthyDoctor()
		d.initDefaults()
		origStat := d.Stat
		d.Stat = func(p string) (fs.FileInfo, error) {
			if p == "/usr/lib/systemd/system/user@.service.d/sublet-delegate.conf" {
				return fakeFileInfo{name: "sublet-delegate.conf", mode: 0o644}, nil
			}
			return origStat(p)
		}
		got := d.checkCgroupDelegation()
		if got.Status != StatusWarn || !strings.Contains(got.Message, "stale global drop-in") {
			t.Fatalf("expected StatusWarn for stale global drop-in, got %+v", got)
		}
	})

	t.Run("live probe verifies cgroup.controllers", func(t *testing.T) {
		d := healthyDoctor()
		d.initDefaults()
		if got := d.probeCgroupDelegationFor("probe-cgroup-delegation", []string{d.RuntimeUser, d.BuilderUser}); got.Status != StatusOK {
			t.Fatalf("expected StatusOK when all 5 controllers live, got %+v", got)
		}
		origRead := d.ReadFile
		d.ReadFile = func(p string) ([]byte, error) {
			if p == "/sys/fs/cgroup/user.slice/user-1001.slice/user@1001.service/cgroup.controllers" {
				return []byte("cpu memory pids\n"), nil
			}
			return origRead(p)
		}
		got := d.probeCgroupDelegationFor("probe-cgroup-delegation", []string{d.RuntimeUser, d.BuilderUser})
		if got.Status != StatusFail || !strings.Contains(got.Message, "cpuset io") {
			t.Fatalf("expected StatusFail listing missing live controllers, got %+v", got)
		}
	})

	t.Run("fix writes missing per-UID drop-in and reloads systemd", func(t *testing.T) {
		d := healthyDoctor()
		d.initDefaults()
		if got, note := d.fixCgroupDelegation(t.Context(), false); got.Status != "skipped" || note != "" {
			t.Fatalf("expected skipped with empty note when already configured, got %+v note=%q", got, note)
		}

		d.ReadDir = func(string) ([]os.DirEntry, error) { return nil, os.ErrNotExist }
		if got, note := d.fixCgroupDelegation(t.Context(), true); got.Status != "planned" || !strings.Contains(got.Detail, "zz-sublet-delegate.conf") || note != "" {
			t.Fatalf("expected planned with empty note on dryRun, got %+v note=%q", got, note)
		}

		written := map[string]string{}
		var dirs []string
		d.MkdirAll = func(p string, _ os.FileMode) error {
			dirs = append(dirs, p)
			return nil
		}
		d.WriteFile = func(p string, data []byte, _ os.FileMode) error {
			written[p] = string(data)
			return nil
		}
		got, note := d.fixCgroupDelegation(t.Context(), false)
		if got.Status != "applied" {
			t.Fatalf("expected applied, got %+v", got)
		}
		if !strings.Contains(note, "user@1001.service") || !strings.Contains(note, "user@1002.service") {
			t.Fatalf("expected restart note mentioning both user@<uid>.service units, got %q", note)
		}
		if len(dirs) != 2 {
			t.Fatalf("expected 2 mkdir calls, got %v", dirs)
		}
		for _, wantPath := range []string{
			"/etc/systemd/system/user@1001.service.d/zz-sublet-delegate.conf",
			"/etc/systemd/system/user@1002.service.d/zz-sublet-delegate.conf",
		} {
			if written[wantPath] != perUIDDelegationDropIn {
				t.Errorf("written[%q] = %q, want %q", wantPath, written[wantPath], perUIDDelegationDropIn)
			}
		}
	})
}

func TestDoctorTraefikWebsecureTLSAndACME(t *testing.T) {
	t.Run("missing websecure http.tls fails upgrade-drift", func(t *testing.T) {
		d := healthyDoctor()
		origRead := d.ReadFile
		d.ReadFile = func(p string) ([]byte, error) {
			if p == "/etc/sublet/traefik.yml" {
				return []byte("entryPoints:\n  websecure:\n    address: \":443\"\n  sublet-internal:\n    address: \"127.0.0.1:17443\"\n  sublet-api:\n    address: \"127.0.0.1:18000\"\n"), nil
			}
			return origRead(p)
		}
		d.initDefaults()
		res := d.checkUpgradeDrift()
		if res.Status != StatusFail || !strings.Contains(res.Message, "entryPoints.websecure missing http.tls") {
			t.Fatalf("expected fail for missing websecure.http.tls, got %+v", res)
		}
	})

	acmeTraefik := `entryPoints:
  websecure:
    address: ":443"
    http:
      tls:
        certResolver: letsencrypt
  sublet-internal:
    address: "127.0.0.1:17443"
  sublet-api:
    address: "127.0.0.1:18000"
certificatesResolvers:
  letsencrypt:
    acme:
      storage: /var/lib/sublet/traefik/certs/acme.json
      dnsChallenge:
        provider: cloudflare
`

	t.Run("acme storage mode and traefik.env checked as root", func(t *testing.T) {
		d := healthyDoctor()
		d.CurrentUID = func() int { return 0 }
		d.LookupUID = func(u string) (uint32, error) {
			if u == "sublet-ingress" {
				return 995, nil
			}
			return 1001, nil
		}
		d.FileOwner = func(fi fs.FileInfo) (uint32, uint32, bool) {
			if fi.Name() == "acme.json" {
				return 995, 995, true
			}
			return 0, 0, true
		}
		origRead := d.ReadFile
		d.ReadFile = func(p string) ([]byte, error) {
			switch p {
			case "/etc/sublet/traefik.yml":
				return []byte(acmeTraefik), nil
			case "/var/lib/sublet/traefik/certs/acme.json":
				return []byte("{}"), nil
			default:
				return origRead(p)
			}
		}
		origStat := d.Stat
		d.Stat = func(p string) (fs.FileInfo, error) {
			switch p {
			case "/var/lib/sublet/traefik/certs/acme.json":
				return fakeFileInfo{name: "acme.json", mode: 0o600}, nil
			case "/etc/sublet/traefik.env":
				return fakeFileInfo{name: "traefik.env", mode: 0o600}, nil
			default:
				return origStat(p)
			}
		}
		d.initDefaults()
		if res := d.checkUpgradeDrift(); res.Status != StatusOK {
			t.Fatalf("expected OK for valid 0600 acme.json + 0600 traefik.env, got %+v", res)
		}

		// Bad permissions on acme.json and traefik.env fail closed as root.
		d.Stat = func(p string) (fs.FileInfo, error) {
			switch p {
			case "/var/lib/sublet/traefik/certs/acme.json":
				return fakeFileInfo{name: "acme.json", mode: 0o644}, nil
			case "/etc/sublet/traefik.env":
				return fakeFileInfo{name: "traefik.env", mode: 0o644}, nil
			default:
				return origStat(p)
			}
		}
		res := d.checkUpgradeDrift()
		if res.Status != StatusFail || !strings.Contains(res.Message, "0644") || !strings.Contains(res.Message, "traefik.env") {
			t.Fatalf("expected fail for bad acme.json/traefik.env modes, got %+v", res)
		}
	})

	t.Run("unprivileged doctor degrades gracefully on EACCES for 0600 acme.json and traefik.env", func(t *testing.T) {
		d := healthyDoctor()
		d.CurrentUID = func() int { return 1001 }
		origRead := d.ReadFile
		d.ReadFile = func(p string) ([]byte, error) {
			if p == "/etc/sublet/traefik.yml" {
				return []byte(acmeTraefik), nil
			}
			return origRead(p)
		}
		origStat := d.Stat
		d.Stat = func(p string) (fs.FileInfo, error) {
			if p == "/var/lib/sublet/traefik/certs/acme.json" || p == "/etc/sublet/traefik.env" {
				return nil, os.ErrPermission
			}
			return origStat(p)
		}
		d.initDefaults()
		if res := d.checkUpgradeDrift(); res.Status != StatusOK {
			t.Fatalf("expected OK when unprivileged doctor hits EACCES on 0600 files, got %+v", res)
		}
	})
}
