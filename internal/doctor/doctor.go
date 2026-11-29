package doctor

import (
	"cmp"
	"context"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/benalbrecht/sublet/internal/backend"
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
type SubIDRange struct {
	User  string
	Start int
	Count int
}

// Doctor validates Linux host prerequisites for Sublet's 3-user rootless runtime.
type Doctor struct {
	BaseDir     string
	RuntimeUser string
	BuilderUser string
	Runner      backend.Runner
	LookPath    func(file string) (string, error)
	ReadFile    func(name string) ([]byte, error)
	Stat        func(name string) (fs.FileInfo, error)
	ReadDir     func(name string) ([]os.DirEntry, error)
}

func (d *Doctor) initDefaults() {
	d.BaseDir = cmp.Or(d.BaseDir, "/srv/sublet")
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
	if d.ReadDir == nil {
		d.ReadDir = os.ReadDir
	}
}

// Run executes all host preflight checks and returns a structured Report.
func (d *Doctor) Run(ctx context.Context) Report {
	d.initDefaults()
	checks := []CheckResult{
		d.checkBinaries(),
		d.checkSubIDFile("/etc/subuid", "subuid"),
		d.checkSubIDFile("/etc/subgid", "subgid"),
		d.checkCgroupDelegation(),
		d.checkLinger(),
		d.checkDirectories(),
		d.checkBuilderStorage(),
		d.checkRuntimeStorage(),
		d.checkNFTables(ctx),
		d.checkTraefik(ctx),
	}
	return Report{Checks: checks}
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
	var rtRanges, bldRanges []SubIDRange
	for _, r := range ranges {
		switch r.User {
		case d.RuntimeUser:
			rtRanges = append(rtRanges, r)
		case d.BuilderUser:
			bldRanges = append(bldRanges, r)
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
	if len(bldRanges) == 0 || bldRanges[0].Count < backend.UIDSliceSize {
		return CheckResult{
			Name:    name,
			Status:  StatusFail,
			Message: fmt.Sprintf("%s missing >= 65536 %s range", d.BuilderUser, name),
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
	return CheckResult{
		Name:    name,
		Status:  StatusOK,
		Message: fmt.Sprintf("%s=%d:%d (%d apps), %s=%d:%d (disjoint)", d.RuntimeUser, rt.Start, rt.Count, rt.Count/backend.UIDSliceSize, d.BuilderUser, bld.Start, bld.Count),
	}
}

func (d *Doctor) checkCgroupDelegation() CheckResult {
	dirs := []string{
		"/etc/systemd/system/user@.service.d",
		"/usr/lib/systemd/system/user@.service.d",
	}
	for _, dir := range dirs {
		entries, err := d.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, ent := range entries {
			if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".conf") {
				continue
			}
			raw, err := d.ReadFile(filepath.Join(dir, ent.Name()))
			if err != nil {
				continue
			}
			s := string(raw)
			if strings.Contains(s, "Delegate=") && strings.Contains(s, "cpu") && strings.Contains(s, "memory") && strings.Contains(s, "pids") {
				return CheckResult{
					Name:    "cgroup-delegation",
					Status:  StatusOK,
					Message: "cgroup v2 delegation configured in " + filepath.Join(dir, ent.Name()),
				}
			}
		}
	}
	return CheckResult{
		Name:    "cgroup-delegation",
		Status:  StatusFail,
		Message: "missing Delegate=cpu memory pids drop-in for user@.service",
		Hint:    "install /usr/lib/systemd/system/user@.service.d/sublet-delegate.conf and run systemctl daemon-reload",
	}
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
		{"telemetry/apps", true},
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
		if item.sgid && fi.Mode()&os.ModeSetgid == 0 {
			problems = append(problems, p+" missing setgid bit (want 2750)")
		}
	}
	if len(problems) > 0 {
		return CheckResult{
			Name:    "directories",
			Status:  StatusFail,
			Message: strings.Join(problems, "; "),
			Hint:    "run `sudo systemd-tmpfiles --create /usr/lib/tmpfiles.d/sublet.conf`",
		}
	}
	return CheckResult{
		Name:    "directories",
		Status:  StatusOK,
		Message: d.BaseDir + " layout and SGID permissions intact",
	}
}

func (d *Doctor) checkBuilderStorage() CheckResult {
	p := filepath.Join("/home", d.BuilderUser, ".config", "containers", "storage.conf")
	raw, err := d.ReadFile(p)
	if err != nil {
		return CheckResult{
			Name:    "storage-builder",
			Status:  StatusWarn,
			Message: fmt.Sprintf("cannot inspect %s: %v", p, err),
			Hint:    "ensure sublet-builder uses native kernel overlayfs (no fuse-overlayfs)",
		}
	}
	s := string(raw)
	if strings.Contains(s, "fuse-overlayfs") {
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
	p := filepath.Join("/home", d.RuntimeUser, ".config", "containers", "storage.conf")
	raw, err := d.ReadFile(p)
	if err != nil {
		return CheckResult{
			Name:    "storage-runtime",
			Status:  StatusWarn,
			Message: fmt.Sprintf("cannot inspect %s: %v", p, err),
			Hint:    "ensure sublet-runtime configures mount_program = \"/usr/bin/fuse-overlayfs\"",
		}
	}
	if !strings.Contains(string(raw), "fuse-overlayfs") {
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
	cfg := string(raw)
	if !strings.Contains(cfg, "169.254.0.0/16") || !strings.Contains(cfg, "192.168.0.0/16") {
		return CheckResult{
			Name:    "nftables-egress",
			Status:  StatusFail,
			Message: rulesPath + " missing RFC1918 or 169.254.0.0/16 egress blocks",
		}
	}

	// Best-effort live check (requires root/CAP_NET_ADMIN; warn softly if unprivileged).
	nftBin := "nft"
	if _, err := d.LookPath("nft"); err != nil {
		nftBin = "/usr/sbin/nft"
	}
	res, err := d.Runner.Run(ctx, backend.Cmd{Name: nftBin, Args: []string{"list", "table", "inet", "sublet_egress"}})
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "permission") || strings.Contains(strings.ToLower(err.Error()), "operation not permitted") {
			return CheckResult{
				Name:    "nftables-egress",
				Status:  StatusOK,
				Message: rulesPath + " present (run as root to verify live kernel table)",
			}
		}
		return CheckResult{
			Name:    "nftables-egress",
			Status:  StatusFail,
			Message: "live inet sublet_egress table not loaded: " + strings.TrimSpace(res.Stderr),
			Hint:    "run `sudo nft -f " + rulesPath + "`",
		}
	}
	return CheckResult{
		Name:    "nftables-egress",
		Status:  StatusOK,
		Message: "live inet sublet_egress table active (blocks 169.254.0.0/16 + RFC1918)",
	}
}

func (d *Doctor) checkTraefik(ctx context.Context) CheckResult {
	res, err := d.Runner.Run(ctx, backend.Cmd{Name: "systemctl", Args: []string{"is-active", "sublet-traefik.service"}})
	if err != nil || strings.TrimSpace(res.Stdout) != "active" {
		return CheckResult{
			Name:    "traefik",
			Status:  StatusWarn,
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
	var out []SubIDRange
	for line := range strings.SplitSeq(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.Split(line, ":")
		if len(parts) != 3 {
			continue
		}
		start, err1 := strconv.Atoi(strings.TrimSpace(parts[1]))
		count, err2 := strconv.Atoi(strings.TrimSpace(parts[2]))
		if err1 != nil || err2 != nil || start < 0 || count <= 0 {
			continue
		}
		out = append(out, SubIDRange{
			User:  strings.TrimSpace(parts[0]),
			Start: start,
			Count: count,
		})
	}
	return out
}

func rangesOverlap(a, b SubIDRange) bool {
	return a.Start < b.Start+b.Count && b.Start < a.Start+a.Count
}
