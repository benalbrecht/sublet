package doctor

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/hostsync"
	"github.com/benalbrecht/sublet/internal/subid"
)

// Status indicates the outcome of a single host preflight check.
type Status string

const (
	StatusOK   Status = "ok"
	StatusWarn Status = "warn"
	StatusFail Status = "fail"
)

// CheckResult reports one host prerequisite check.
type CheckResult struct {
	Name    string `json:"name"`
	Status  Status `json:"status"`
	Message string `json:"message"`
	Hint    string `json:"hint,omitempty"`
}

// Report aggregates all preflight checks run by `sublet doctor`.
type Report struct {
	Checks []CheckResult `json:"checks"`
}

// OK returns true when no check failed.
func (r Report) OK() bool {
	for _, c := range r.Checks {
		if c.Status == StatusFail {
			return false
		}
	}
	return true
}

// SubIDRange represents one line in /etc/subuid or /etc/subgid.
type SubIDRange = subid.Range

// Doctor validates Linux host prerequisites for Sublet's 5-user rootless runtime.
type Doctor struct {
	BaseDir             string
	RuntimeUser         string
	BuilderUser         string
	EgressConfigPath    string
	EgressSocketDir     string
	O11ySocketPath      string
	TraefikConfigPath   string
	TraefikAPIURL       string
	EgressGroup         string
	SubletBin           string
	Scope               string // "", "all" (default), "runtime", or "builder"
	Probe               bool
	Runner              backend.Runner
	HTTPClient          *http.Client
	LookPath            func(file string) (string, error)
	ReadFile            func(name string) ([]byte, error)
	Stat                func(name string) (fs.FileInfo, error)
	Lstat               func(name string) (fs.FileInfo, error)
	Readlink            func(name string) (string, error)
	ReadDir             func(name string) ([]os.DirEntry, error)
	MkdirAll            func(path string, perm os.FileMode) error
	WriteFile           func(name string, data []byte, perm os.FileMode) error
	HomeDirOf           func(username string) string
	FileOwner           func(fi fs.FileInfo) (uid, gid uint32, ok bool)
	LookupGroupGID      func(name string) (uint32, error)
	LookupUID           func(username string) (uint32, error)
	UserGroups          func(username string) ([]string, error)
	CurrentUID          func() int
	DiskStat            func(path string) (DiskUsage, error)
	HasDefaultACL       func(path string) (bool, error)
	DialProbe           func(ctx context.Context, network, addr string) error
	LocalAddrs          func() ([]netip.Addr, error)
	CheckNetworkDNS     func(ctx context.Context, runtimeUID int) error
	Now                 func() time.Time
	StartingWaitTimeout time.Duration // max wait when user systemd is in "starting" state (default 60s)
}

func (d *Doctor) initDefaults() {
	d.BaseDir = cmp.Or(d.BaseDir, "/var/lib/sublet")
	d.RuntimeUser = cmp.Or(d.RuntimeUser, "sublet-runtime")
	d.BuilderUser = cmp.Or(d.BuilderUser, "sublet-builder")
	if d.Runner == nil {
		d.Runner = backend.ExecRunner{}
	}
	if d.LookPath == nil {
		d.LookPath = exec.LookPath
	}
	if d.ReadFile == nil {
		d.ReadFile = os.ReadFile
	}
	if d.Stat == nil {
		d.Stat = os.Stat
	}
	if d.Lstat == nil {
		d.Lstat = os.Lstat
	}
	if d.Readlink == nil {
		d.Readlink = os.Readlink
	}
	if d.ReadDir == nil {
		d.ReadDir = os.ReadDir
	}
	if d.MkdirAll == nil {
		d.MkdirAll = os.MkdirAll
	}
	if d.WriteFile == nil {
		d.WriteFile = func(name string, data []byte, perm os.FileMode) error {
			if err := os.WriteFile(name, data, perm); err != nil {
				return err
			}
			return os.Chmod(name, perm)
		}
	}
	if d.HomeDirOf == nil {
		d.HomeDirOf = func(username string) string {
			if u, err := user.Lookup(username); err == nil && u.HomeDir != "" {
				return u.HomeDir
			}
			return filepath.Join("/var/lib/sublet", strings.TrimPrefix(username, "sublet-"))
		}
	}
	if d.FileOwner == nil {
		d.FileOwner = defaultFileOwner
	}
	if d.LookupGroupGID == nil {
		d.LookupGroupGID = defaultLookupGroupGID
	}
	if d.LookupUID == nil {
		d.LookupUID = defaultLookupUID
	}
	if d.UserGroups == nil {
		d.UserGroups = defaultUserGroups
	}
	if d.CurrentUID == nil {
		d.CurrentUID = os.Geteuid
	}
	if d.DiskStat == nil {
		d.DiskStat = defaultDiskStat
	}
	if d.HasDefaultACL == nil {
		d.HasDefaultACL = defaultHasDefaultACL
	}
	if d.LocalAddrs == nil {
		d.LocalAddrs = defaultLocalAddrs
	}
	if d.CheckNetworkDNS == nil {
		d.CheckNetworkDNS = func(ctx context.Context, runtimeUID int) error {
			return backend.NewRootless(backend.RootlessConfig{RuntimeUID: runtimeUID}).CheckNetworkDNS(ctx)
		}
	}
	if d.Now == nil {
		d.Now = time.Now
	}
}

func defaultLookupUID(username string) (uint32, error) {
	u, err := user.Lookup(username)
	if err != nil {
		return 0, err
	}
	id, err := strconv.ParseUint(u.Uid, 10, 32)
	if err != nil {
		return 0, err
	}
	return uint32(id), nil
}

func defaultUserGroups(username string) ([]string, error) {
	u, err := user.Lookup(username)
	if err != nil {
		return nil, err
	}
	gids, err := u.GroupIds()
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(gids))
	for _, gid := range gids {
		if grp, gErr := user.LookupGroupId(gid); gErr == nil {
			names = append(names, grp.Name)
		}
	}
	return names, nil
}

// Run executes host preflight checks (plus live synthetic probes when Probe is true)
// scoped according to d.Scope ("all"/"" default, "runtime", or "builder").
func (d *Doctor) Run(ctx context.Context) Report {
	d.initDefaults()
	if d.Scope == "builder" {
		checks := []CheckResult{d.checkBuilderStorage()}
		if d.Probe {
			checks = append(checks, d.runBuilderProbes(ctx)...)
		}
		return Report{Checks: checks}
	}

	checks := []CheckResult{
		d.checkOSSupport(),
		d.checkBinaries(),
		d.checkAppArmorUserns(),
		d.checkSubIDFile("/etc/subuid", "subuid"),
		d.checkSubIDFile("/etc/subgid", "subgid"),
		d.checkCgroupDelegation(),
		d.checkLinger(),
		d.checkDirectories(),
		d.checkDiskSpace(),
	}
	if d.Scope != "runtime" {
		checks = append(checks, d.checkBuilderStorage())
	}
	checks = append(checks,
		d.checkRuntimeStorage(),
		d.checkRuntimeDNS(ctx),
		d.checkStoragePOSIXACL(),
		d.checkNFTables(ctx),
		d.checkFirewallConflicts(ctx),
		d.checkTraefik(ctx),
		d.checkEgress(ctx),
		d.checkO11y(ctx),
		d.checkUpgradeDrift(),
	)
	if d.Probe {
		checks = append(checks, d.runLiveProbes(ctx)...)
		reconcileNFTablesWithProbe(checks)
	}
	return Report{Checks: checks}
}

// reconcileNFTablesWithProbe upgrades the unprivileged nftables-egress warning
// to OK when live probe-egress-block confirms inet sublet_egress actively rejects
// egress from sublet-runtime.
func reconcileNFTablesWithProbe(checks []CheckResult) {
	probeOK := false
	for _, c := range checks {
		if c.Name == "probe-egress-block" && c.Status == StatusOK {
			probeOK = true
			break
		}
	}
	if !probeOK {
		return
	}
	for i := range checks {
		if checks[i].Name == "nftables-egress" && checks[i].Status == StatusWarn {
			checks[i].Status = StatusOK
			checks[i].Message = "/etc/nftables.d/sublet-egress.nft present and valid; live egress reject verified by probe-egress-block (run as root for full kernel table audit)"
			checks[i].Hint = ""
			return
		}
	}
}

func (d *Doctor) checkBinaries() CheckResult {
	required := []string{"podman", "fuse-overlayfs", "pasta", "nft", "rsync"}
	var missing []string
	for _, bin := range required {
		if _, err := d.LookPath(bin); err != nil {
			// On Debian, nft may live in /usr/sbin which isn't always on non-root PATH.
			if bin == "nft" {
				if _, sbinErr := d.Stat("/usr/sbin/nft"); sbinErr == nil {
					continue
				}
			}
			missing = append(missing, bin)
		}
	}
	if len(missing) > 0 {
		return CheckResult{
			Name:    "binaries",
			Status:  StatusFail,
			Message: "missing required binaries: " + strings.Join(missing, ", "),
			Hint:    "install the sublet Debian package (apt install ./sublet_*.deb)",
		}
	}
	return CheckResult{
		Name:    "binaries",
		Status:  StatusOK,
		Message: "podman, fuse-overlayfs, pasta, nft, rsync present",
	}
}

func (d *Doctor) checkSubIDFile(path, name string) CheckResult {
	raw, err := d.ReadFile(path)
	if err != nil {
		return CheckResult{
			Name:    name,
			Status:  StatusFail,
			Message: fmt.Sprintf("cannot read %s: %v", path, err),
		}
	}
	ranges := ParseSubIDFile(string(raw))
	var rtRanges, bldRanges, otherRanges []SubIDRange
	for _, r := range ranges {
		switch r.User {
		case d.RuntimeUser:
			rtRanges = append(rtRanges, r)
		case d.BuilderUser:
			bldRanges = append(bldRanges, r)
		default:
			otherRanges = append(otherRanges, r)
		}
	}

	if len(rtRanges) != 1 {
		return CheckResult{
			Name:    name,
			Status:  StatusFail,
			Message: fmt.Sprintf("%s has %d %s entries (must have exactly 1 contiguous entry)", d.RuntimeUser, len(rtRanges), name),
			Hint:    fmt.Sprintf("set a single line `%s:1000000:65536000` in %s", d.RuntimeUser, path),
		}
	}
	rt := rtRanges[0]
	if rt.Count < 100*backend.UIDSliceSize {
		return CheckResult{
			Name:    name,
			Status:  StatusFail,
			Message: fmt.Sprintf("%s range count %d is too small (need >= %d for 100+ apps)", d.RuntimeUser, rt.Count, 100*backend.UIDSliceSize),
			Hint:    fmt.Sprintf("allocate 65536000 IDs for %s in %s", d.RuntimeUser, path),
		}
	}
	if len(bldRanges) != 1 || bldRanges[0].Count < backend.UIDSliceSize {
		return CheckResult{
			Name:    name,
			Status:  StatusFail,
			Message: fmt.Sprintf("%s must have exactly 1 %s entry with >= 65536 IDs (found %d)", d.BuilderUser, name, len(bldRanges)),
			Hint:    fmt.Sprintf("add `%s:200000:65536` in %s", d.BuilderUser, path),
		}
	}
	bld := bldRanges[0]
	if rangesOverlap(rt, bld) {
		return CheckResult{
			Name:    name,
			Status:  StatusFail,
			Message: fmt.Sprintf("%s [%d,%d) overlaps %s [%d,%d)", d.BuilderUser, bld.Start, bld.Start+bld.Count, d.RuntimeUser, rt.Start, rt.Start+rt.Count),
			Hint:    "assign strictly disjoint ranges in " + path,
		}
	}
	for _, other := range otherRanges {
		if rangesOverlap(rt, other) {
			return CheckResult{
				Name:    name,
				Status:  StatusFail,
				Message: fmt.Sprintf("%s [%d,%d) overlaps %s [%d,%d)", d.RuntimeUser, rt.Start, rt.Start+rt.Count, other.User, other.Start, other.Start+other.Count),
				Hint:    "assign strictly disjoint ranges in " + path,
			}
		}
		if rangesOverlap(bld, other) {
			return CheckResult{
				Name:    name,
				Status:  StatusFail,
				Message: fmt.Sprintf("%s [%d,%d) overlaps %s [%d,%d)", d.BuilderUser, bld.Start, bld.Start+bld.Count, other.User, other.Start, other.Start+other.Count),
				Hint:    "assign strictly disjoint ranges in " + path,
			}
		}
	}
	return CheckResult{
		Name:    name,
		Status:  StatusOK,
		Message: fmt.Sprintf("%s=%d:%d (%d apps), %s=%d:%d (disjoint)", d.RuntimeUser, rt.Start, rt.Count, rt.Count/backend.UIDSliceSize, d.BuilderUser, bld.Start, bld.Count),
	}
}

var requiredDelegatedControllers = []string{"cpu", "cpuset", "io", "memory", "pids"}

const perUIDDelegationDropIn = "[Service]\nDelegate=cpu cpuset io memory pids\n"

type delegationState struct {
	all  bool
	have map[string]bool
}

func (s *delegationState) apply(raw string) bool {
	if s.have == nil {
		s.have = make(map[string]bool, len(requiredDelegatedControllers))
	}
	inService := false
	modified := false
	for line := range strings.SplitSeq(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			inService = line == "[Service]"
			continue
		}
		if !inService {
			continue
		}
		key, val, ok := strings.Cut(line, "=")
		if !ok || strings.TrimSpace(key) != "Delegate" {
			continue
		}
		modified = true
		fields := strings.Fields(val)
		if len(fields) == 0 {
			s.all = false
			clear(s.have)
			continue
		}
		for _, f := range fields {
			switch strings.ToLower(f) {
			case "yes", "true", "1", "on":
				s.all = true
			case "no", "false", "0", "off":
				s.all = false
				clear(s.have)
			default:
				s.have[f] = true
			}
		}
	}
	return modified
}

func (s *delegationState) satisfied() bool {
	if s.all {
		return true
	}
	for _, req := range requiredDelegatedControllers {
		if !s.have[req] {
			return false
		}
	}
	return true
}

func (d *Doctor) userDelegationDropIn(uid uint32) (string, bool) {
	dir := fmt.Sprintf("/etc/systemd/system/user@%d.service.d", uid)
	entries, err := d.ReadDir(dir)
	if err != nil {
		return "", false
	}
	sorted := slices.Clone(entries)
	slices.SortFunc(sorted, func(a, b os.DirEntry) int {
		return cmp.Compare(a.Name(), b.Name())
	})
	var state delegationState
	lastPath := ""
	for _, ent := range sorted {
		if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".conf") {
			continue
		}
		path := filepath.Join(dir, ent.Name())
		raw, err := d.ReadFile(path)
		if err != nil {
			continue
		}
		if state.apply(string(raw)) {
			lastPath = path
		}
	}
	if state.satisfied() {
		return lastPath, true
	}
	return "", false
}

func (d *Doctor) checkCgroupDelegation() CheckResult {
	var found []string
	var missing []string
	for _, u := range []string{d.BuilderUser, d.RuntimeUser} {
		uid, err := d.LookupUID(u)
		if err != nil {
			missing = append(missing, fmt.Sprintf("%s (uid lookup failed: %v)", u, err))
			continue
		}
		if path, ok := d.userDelegationDropIn(uid); ok {
			found = append(found, path)
		} else {
			missing = append(missing, fmt.Sprintf("%s (/etc/systemd/system/user@%d.service.d/)", u, uid))
		}
	}
	if len(missing) > 0 {
		return CheckResult{
			Name:    "cgroup-delegation",
			Status:  StatusFail,
			Message: "missing per-UID Delegate=cpu cpuset io memory pids drop-in for " + strings.Join(missing, ", "),
			Hint:    "run `sudo sublet doctor --fix` or install /etc/systemd/system/user@<uid>.service.d/zz-sublet-delegate.conf and run systemctl daemon-reload",
		}
	}

	var staleGlobal []string
	for _, p := range []string{
		"/usr/lib/systemd/system/user@.service.d/sublet-delegate.conf",
		"/etc/systemd/system/user@.service.d/sublet-delegate.conf",
	} {
		if _, err := d.Stat(p); err == nil {
			staleGlobal = append(staleGlobal, p)
		}
	}
	if len(staleGlobal) > 0 {
		return CheckResult{
			Name:    "cgroup-delegation",
			Status:  StatusWarn,
			Message: fmt.Sprintf("per-UID cgroup v2 delegation configured (%s), but stale global drop-in still exists: %s", strings.Join(found, ", "), strings.Join(staleGlobal, ", ")),
			Hint:    "remove " + strings.Join(staleGlobal, " ") + " and run systemctl daemon-reload",
		}
	}

	return CheckResult{
		Name:    "cgroup-delegation",
		Status:  StatusOK,
		Message: "per-UID cgroup v2 delegation configured in " + strings.Join(found, ", "),
	}
}

func missingDelegatedControllers(raw string) []string {
	have := make(map[string]bool, len(requiredDelegatedControllers))
	for f := range strings.FieldsSeq(raw) {
		have[f] = true
	}
	var missing []string
	for _, req := range requiredDelegatedControllers {
		if !have[req] {
			missing = append(missing, req)
		}
	}
	return missing
}

func (d *Doctor) checkLinger() CheckResult {
	var missing []string
	for _, u := range []string{d.RuntimeUser, d.BuilderUser} {
		if _, err := d.Stat(filepath.Join("/var/lib/systemd/linger", u)); err != nil {
			missing = append(missing, u)
		}
	}
	if len(missing) > 0 {
		return CheckResult{
			Name:    "linger",
			Status:  StatusFail,
			Message: "systemd linger disabled for: " + strings.Join(missing, ", "),
			Hint:    "run `sudo loginctl enable-linger " + strings.Join(missing, " ") + "`",
		}
	}
	return CheckResult{
		Name:    "linger",
		Status:  StatusOK,
		Message: fmt.Sprintf("linger enabled for %s and %s", d.RuntimeUser, d.BuilderUser),
	}
}

func (d *Doctor) checkDirectories() CheckResult {
	requiredDirs := []struct {
		rel  string
		sgid bool
	}{
		{"apps", false},
		{"oci-stage", true},
		{"traefik/apps.d", true},
		{"telemetry/apps", false},
	}
	var problems []string
	for _, item := range requiredDirs {
		p := filepath.Join(d.BaseDir, item.rel)
		fi, err := d.Stat(p)
		if err != nil {
			problems = append(problems, p+" missing")
			continue
		}
		if !fi.IsDir() {
			problems = append(problems, p+" not a directory")
			continue
		}
		wantMode := "0750"
		if item.sgid {
			wantMode = "2750"
		}
		if fi.Mode().Perm()&0o027 != 0 {
			problems = append(problems, fmt.Sprintf("%s has overly permissive mode %04o (want %s)", p, fi.Mode().Perm(), wantMode))
		}
		if item.sgid && fi.Mode()&os.ModeSetgid == 0 {
			problems = append(problems, p+" missing setgid bit (want 2750)")
		}
	}
	if len(problems) > 0 {
		return CheckResult{
			Name:    "directories",
			Status:  StatusFail,
			Message: strings.Join(problems, "; "),
			Hint:    "run `sudo systemd-tmpfiles --create /usr/lib/tmpfiles.d/sublet-host.conf`",
		}
	}
	return CheckResult{
		Name:    "directories",
		Status:  StatusOK,
		Message: d.BaseDir + " layout and SGID permissions intact",
	}
}

type storageConf struct {
	Storage struct {
		Driver  string `toml:"driver"`
		Options struct {
			MountProgram string `toml:"mount_program"`
			Overlay      struct {
				MountProgram string `toml:"mount_program"`
			} `toml:"overlay"`
		} `toml:"options"`
	} `toml:"storage"`
}

func parseStorageMountProgram(raw []byte) (string, error) {
	var cfg storageConf
	if _, err := toml.Decode(string(raw), &cfg); err != nil {
		return "", err
	}
	return cmp.Or(cfg.Storage.Options.Overlay.MountProgram, cfg.Storage.Options.MountProgram), nil
}

func (d *Doctor) checkBuilderStorage() CheckResult {
	p := filepath.Join(d.HomeDirOf(d.BuilderUser), ".config", "containers", "storage.conf")
	raw, err := d.ReadFile(p)
	if err != nil {
		return CheckResult{
			Name:    "storage-builder",
			Status:  StatusFail,
			Message: fmt.Sprintf("cannot inspect %s: %v", p, err),
			Hint:    "ensure sublet-builder uses native kernel overlayfs (no fuse-overlayfs)",
		}
	}
	mp, err := parseStorageMountProgram(raw)
	if err != nil {
		return CheckResult{
			Name:    "storage-builder",
			Status:  StatusFail,
			Message: fmt.Sprintf("invalid TOML in %s: %v", p, err),
		}
	}
	if strings.Contains(mp, "fuse-overlayfs") {
		return CheckResult{
			Name:    "storage-builder",
			Status:  StatusFail,
			Message: p + " configures fuse-overlayfs (violates zero-FUSE build invariant)",
			Hint:    "remove mount_program from " + p + " so sublet-builder uses native kernel overlayfs",
		}
	}
	return CheckResult{
		Name:    "storage-builder",
		Status:  StatusOK,
		Message: "sublet-builder configured for native kernel overlayfs (zero FUSE)",
	}
}

func (d *Doctor) checkRuntimeStorage() CheckResult {
	p := filepath.Join(d.HomeDirOf(d.RuntimeUser), ".config", "containers", "storage.conf")
	raw, err := d.ReadFile(p)
	if err != nil {
		return CheckResult{
			Name:    "storage-runtime",
			Status:  StatusFail,
			Message: fmt.Sprintf("cannot inspect %s: %v", p, err),
			Hint:    "ensure sublet-runtime configures mount_program = \"/usr/bin/fuse-overlayfs\"",
		}
	}
	mp, err := parseStorageMountProgram(raw)
	if err != nil {
		return CheckResult{
			Name:    "storage-runtime",
			Status:  StatusFail,
			Message: fmt.Sprintf("invalid TOML in %s: %v", p, err),
		}
	}
	if !strings.Contains(mp, "fuse-overlayfs") {
		return CheckResult{
			Name:    "storage-runtime",
			Status:  StatusFail,
			Message: p + " does not configure fuse-overlayfs (required for zero-copy UID shifting)",
			Hint:    "set mount_program = \"/usr/bin/fuse-overlayfs\" in " + p,
		}
	}
	return CheckResult{
		Name:    "storage-runtime",
		Status:  StatusOK,
		Message: "sublet-runtime configured for fuse-overlayfs UID shifting",
	}
}

func (d *Doctor) checkRuntimeDNS(ctx context.Context) CheckResult {
	uid, err := d.LookupUID(d.RuntimeUser)
	if err != nil {
		return CheckResult{
			Name:    "runtime-dns",
			Status:  StatusWarn,
			Message: fmt.Sprintf("cannot inspect aardvark-dns: user %s not found (%v)", d.RuntimeUser, err),
		}
	}
	if err := d.CheckNetworkDNS(ctx, int(uid)); err != nil {
		if errors.Is(err, os.ErrPermission) {
			return CheckResult{
				Name:    "runtime-dns",
				Status:  StatusWarn,
				Message: fmt.Sprintf("cannot inspect /run/user/%d aardvark-dns without root or %s privileges", uid, d.RuntimeUser),
				Hint:    "Run `sudo sublet doctor` to verify rootless aardvark-dns health.",
			}
		}
		hint := fmt.Sprintf("Run `sudo -u %s sublet _heal-dns` (or redeploy an app) to reap orphaned aardvark-dns processes.", d.RuntimeUser)
		if errors.Is(err, backend.ErrNetworkDNSPinned) {
			hint = fmt.Sprintf("Redeploy or restart affected apps so they rejoin the current Podman network, then run `sudo -u %s sublet _heal-dns`.", d.RuntimeUser)
		}
		return CheckResult{
			Name:    "runtime-dns",
			Status:  StatusFail,
			Message: err.Error(),
			Hint:    hint,
		}
	}
	return CheckResult{
		Name:    "runtime-dns",
		Status:  StatusOK,
		Message: "rootless aardvark-dns healthy (no stale netns orphans)",
	}
}

func (d *Doctor) checkNFTables(ctx context.Context) CheckResult {
	const rulesPath = "/etc/nftables.d/sublet-egress.nft"
	raw, err := d.ReadFile(rulesPath)
	if err != nil {
		return CheckResult{
			Name:    "nftables-egress",
			Status:  StatusFail,
			Message: fmt.Sprintf("missing %s: %v", rulesPath, err),
			Hint:    "reinstall sublet.deb or load inet sublet_egress nftables policy",
		}
	}
	rtUID, rtErr := d.LookupUID(d.RuntimeUser)
	bldUID, bldErr := d.LookupUID(d.BuilderUser)
	haveUIDs := rtErr == nil && bldErr == nil
	if vErr := hostsync.VerifyPolicyText(string(raw), rtUID, bldUID, haveUIDs); vErr != nil {
		return CheckResult{
			Name:    "nftables-egress",
			Status:  StatusFail,
			Message: fmt.Sprintf("%s invalid: %v", rulesPath, vErr),
			Hint:    "run `sudo systemctl restart sublet-nftables.service` to re-render the policy",
		}
	}

	// Best-effort live check (requires root/CAP_NET_ADMIN; warn if unprivileged).
	nftBin := "nft"
	if _, err := d.LookPath("nft"); err != nil {
		nftBin = "/usr/sbin/nft"
	}
	res, err := d.Runner.Run(ctx, backend.Cmd{Name: nftBin, Args: []string{"-n", "list", "table", "inet", "sublet_egress"}})
	if err != nil {
		lower := strings.ToLower(err.Error())
		if strings.Contains(lower, "permission") || strings.Contains(lower, "operation not permitted") {
			return CheckResult{
				Name:    "nftables-egress",
				Status:  StatusWarn,
				Message: rulesPath + " present (run as root to verify live kernel table)",
				Hint:    "run `sublet doctor --probe` for live unprivileged egress verification, or `sudo sublet doctor` to audit the live inet sublet_egress table",
			}
		}
		return CheckResult{
			Name:    "nftables-egress",
			Status:  StatusFail,
			Message: "live inet sublet_egress table not loaded: " + strings.TrimSpace(res.Stderr),
			Hint:    "run `sudo systemctl restart sublet-nftables.service` (or `sudo nft -f " + rulesPath + "`)",
		}
	}
	if liveErr := d.verifyLiveNFTables(res.Stdout); liveErr != "" {
		return CheckResult{
			Name:    "nftables-egress",
			Status:  StatusFail,
			Message: liveErr,
			Hint:    "run `sudo systemctl restart sublet-nftables.service` to re-render live numeric UIDs and rules",
		}
	}
	return CheckResult{
		Name:    "nftables-egress",
		Status:  StatusOK,
		Message: "live inet sublet_egress table active (UIDs and RFC1918/169.254 blocks verified)",
	}
}

func (d *Doctor) verifyLiveNFTables(liveStdout string) string {
	rtUID, rtErr := d.LookupUID(d.RuntimeUser)
	bldUID, bldErr := d.LookupUID(d.BuilderUser)
	haveUIDs := rtErr == nil && bldErr == nil
	if err := hostsync.VerifyPolicyText(liveStdout, rtUID, bldUID, haveUIDs); err != nil {
		return fmt.Sprintf("live inet sublet_egress table invalid: %v", err)
	}
	return ""
}

func (d *Doctor) checkTraefik(ctx context.Context) CheckResult {
	res, err := d.Runner.Run(ctx, backend.Cmd{Name: "systemctl", Args: []string{"is-active", "sublet-traefik.service"}})
	if err != nil || strings.TrimSpace(res.Stdout) != "active" {
		return CheckResult{
			Name:    "traefik",
			Status:  StatusFail,
			Message: "sublet-traefik.service is not active",
			Hint:    "install sublet-traefik.deb or run `sudo systemctl enable --now sublet-traefik.service`",
		}
	}
	return CheckResult{
		Name:    "traefik",
		Status:  StatusOK,
		Message: "sublet-traefik.service is active",
	}
}

// ParseSubIDFile parses /etc/subuid or /etc/subgid lines ("user:start:count").
func ParseSubIDFile(raw string) []SubIDRange {
	return subid.Parse(raw)
}

func rangesOverlap(a, b SubIDRange) bool {
	return a.Start < b.Start+b.Count && b.Start < a.Start+a.Count
}
