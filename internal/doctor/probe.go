package doctor

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/hostsync"
	"github.com/benalbrecht/sublet/internal/traefik"
)

const (
	// DefaultEgressProbeTarget is the link-local UDP endpoint used to verify
	// that inet sublet_egress actively rejects blocked egress via ICMP admin-prohibited.
	DefaultEgressProbeTarget = "169.254.1.2:9"
)

var errCrossUserUnavailable = errors.New("cross-user probe requires root")

// ProbeEgressBlocked executes a connected UDP probe from the current unprivileged UID
// (never root uid 0) and verifies that nftables rejects packets to target on send/recv.
// Dial-time ENETUNREACH (no host route) and EPERM (sandbox/AppArmor) are rejected rather
// than mistaken for an nftables output-hook reject.
func ProbeEgressBlocked(ctx context.Context, target string) error {
	target = cmp.Or(strings.TrimSpace(target), DefaultEgressProbeTarget)
	if os.Geteuid() == 0 {
		return fmt.Errorf("egress probe must run as sublet-runtime (not root uid 0, which bypasses meta skuid)")
	}
	dialCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	var d net.Dialer
	conn, err := d.DialContext(dialCtx, "udp4", target)
	if err != nil {
		// UDP connect() does not traverse nftables hook output; ENETUNREACH means no host
		// route and EPERM means a sandbox/AppArmor policy blocked socket connect.
		return fmt.Errorf("egress probe dial %s failed before packet send (not an nftables reject): %w", target, err)
	}
	defer func() { _ = conn.Close() }()

	_ = conn.SetDeadline(time.Now().Add(750 * time.Millisecond))
	if _, err := conn.Write([]byte("p")); err != nil {
		if isFastEgressReject(err) {
			return nil
		}
		return fmt.Errorf("egress probe write %s failed without nftables reject: %w", target, err)
	}
	var buf [1]byte
	if _, err := conn.Read(buf[:]); err != nil {
		if isFastEgressReject(err) {
			return nil
		}
		return fmt.Errorf("egress probe to %s did not receive nftables ICMP reject: %w", target, err)
	}
	return fmt.Errorf("egress probe unexpectedly received a reply from %s (nftables inet sublet_egress did not block it)", target)
}

func isFastEgressReject(err error) bool {
	// Never treat ENETUNREACH ("network is unreachable" / missing route) as an nftables reject.
	if errors.Is(err, syscall.ENETUNREACH) {
		return false
	}
	// On Linux hook output, `reject with icmp type admin-prohibited` returns NF_DROP (EPERM)
	// synchronously on send/write or EHOSTUNREACH/EACCES via ICMP error queue on read.
	if errors.Is(err, syscall.EHOSTUNREACH) || errors.Is(err, syscall.EACCES) || errors.Is(err, syscall.EPERM) {
		return true
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "no route to host") ||
		strings.Contains(lower, "permission denied") ||
		strings.Contains(lower, "operation not permitted")
}

func (d *Doctor) runBuilderProbes(ctx context.Context) []CheckResult {
	return []CheckResult{
		d.probeLingeredSystemdFor(ctx, "probe-linger-builder", []string{d.BuilderUser}),
		d.probeCgroupDelegationFor("probe-cgroup-delegation-builder", []string{d.BuilderUser}),
		d.probePodmanUsernsFor(ctx, "probe-podman-builder", []podmanUserSpec{{d.BuilderUser, false}}),
	}
}

func (d *Doctor) runLiveProbes(ctx context.Context) []CheckResult {
	lingerUsers := []string{d.RuntimeUser, d.BuilderUser}
	podmanUsers := []podmanUserSpec{{d.BuilderUser, false}, {d.RuntimeUser, true}}
	if d.Scope == "runtime" {
		lingerUsers = []string{d.RuntimeUser}
		podmanUsers = []podmanUserSpec{{d.RuntimeUser, true}}
	}
	return []CheckResult{
		d.probeLingeredSystemdFor(ctx, "probe-linger", lingerUsers),
		d.probeRuntimeNetNSAnchor(ctx),
		d.probeCgroupDelegationFor("probe-cgroup-delegation", lingerUsers),
		d.probePodmanUsernsFor(ctx, "probe-podman", podmanUsers),
		d.probeQuadletGenerator(ctx),
		d.probeTraefikAPI(ctx),
		d.probeLiveEgressBlock(ctx),
	}
}

func (d *Doctor) probeCgroupDelegationFor(name string, users []string) CheckResult {
	var problems []string
	for _, u := range users {
		uid, err := d.LookupUID(u)
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s: lookup uid: %v", u, err))
			continue
		}
		path := fmt.Sprintf("/sys/fs/cgroup/user.slice/user-%d.slice/user@%d.service/cgroup.controllers", uid, uid)
		raw, err := d.ReadFile(path)
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s: cannot read %s (%v)", u, path, err))
			continue
		}
		if missing := missingDelegatedControllers(string(raw)); len(missing) > 0 {
			problems = append(problems, fmt.Sprintf("%s: missing live controllers [%s] in %s", u, strings.Join(missing, " "), path))
		}
	}
	if len(problems) > 0 {
		return CheckResult{
			Name:    name,
			Status:  StatusFail,
			Message: strings.Join(problems, "; "),
			Hint:    "install per-UID zz-sublet-delegate.conf via `sudo sublet doctor --fix` and restart user@<uid>.service (or reboot)",
		}
	}
	return CheckResult{
		Name:    name,
		Status:  StatusOK,
		Message: "live cgroup v2 controllers (cpu cpuset io memory pids) delegated for " + strings.Join(users, ", "),
	}
}

type podmanUserSpec struct {
	name     string
	wantFuse bool
}

func (d *Doctor) runAsUser(ctx context.Context, username string, cmdName string, args ...string) (backend.Result, error) {
	uid, err := d.LookupUID(username)
	if err != nil {
		return backend.Result{}, fmt.Errorf("lookup uid for %s: %w", username, err)
	}
	home := d.HomeDirOf(username)
	xdg := fmt.Sprintf("/run/user/%d", uid)
	env := []string{
		"HOME=" + home,
		"XDG_CONFIG_HOME=" + filepath.Join(home, ".config"),
		"XDG_DATA_HOME=" + filepath.Join(home, ".local", "share"),
		"XDG_RUNTIME_DIR=" + xdg,
		"DBUS_SESSION_BUS_ADDRESS=unix:path=" + xdg + "/bus",
	}

	curUID := d.CurrentUID()
	if curUID == int(uid) {
		return d.Runner.Run(ctx, backend.Cmd{Name: cmdName, Args: args, Env: env, Dir: "/"})
	}
	if curUID != 0 {
		return backend.Result{}, errCrossUserUnavailable
	}

	runArgs := []string{
		"-u", username, "--",
		"env",
		"HOME=" + home,
		"XDG_CONFIG_HOME=" + filepath.Join(home, ".config"),
		"XDG_DATA_HOME=" + filepath.Join(home, ".local", "share"),
		"XDG_RUNTIME_DIR=" + xdg,
		"DBUS_SESSION_BUS_ADDRESS=unix:path=" + xdg + "/bus",
		cmdName,
	}
	runArgs = append(runArgs, args...)
	return d.Runner.Run(ctx, backend.Cmd{Name: "runuser", Args: runArgs, Dir: "/"})
}

const defaultStartingWaitTimeout = 60 * time.Second

func (d *Doctor) startingWaitTimeout() time.Duration {
	return cmp.Or(d.StartingWaitTimeout, defaultStartingWaitTimeout)
}

func (d *Doctor) probeUserSystemRunning(ctx context.Context, u string) (string, error) {
	uRes, uErr := d.runAsUser(ctx, u, "systemctl", "--user", "is-system-running")
	if errors.Is(uErr, errCrossUserUnavailable) {
		return "", uErr
	}
	state := strings.TrimSpace(uRes.Stdout)
	if state != "starting" {
		return state, uErr
	}

	waitCtx, cancel := context.WithTimeout(ctx, d.startingWaitTimeout())
	defer cancel()
	wRes, wErr := d.runAsUser(waitCtx, u, "systemctl", "--user", "is-system-running", "--wait")
	if ws := strings.TrimSpace(wRes.Stdout); ws != "" {
		return ws, wErr
	}
	return state, wErr
}

func (d *Doctor) probeLingeredSystemdFor(ctx context.Context, checkName string, users []string) CheckResult {
	var fails, warns []string
	for _, u := range users {
		uid, err := d.LookupUID(u)
		if err != nil {
			fails = append(fails, fmt.Sprintf("%s: cannot lookup uid (%v)", u, err))
			continue
		}
		res, err := d.Runner.Run(ctx, backend.Cmd{
			Name: "systemctl",
			Args: []string{"is-active", fmt.Sprintf("user@%d.service", uid)},
		})
		if err != nil || strings.TrimSpace(res.Stdout) != "active" {
			fails = append(fails, fmt.Sprintf("%s: user@%d.service not active", u, uid))
			continue
		}

		busPath := fmt.Sprintf("/run/user/%d/bus", uid)
		if d.CurrentUID() == 0 || d.CurrentUID() == int(uid) {
			fi, sErr := d.Stat(busPath)
			if sErr != nil || fi.Mode()&os.ModeSocket == 0 {
				fails = append(fails, fmt.Sprintf("%s: missing bus socket %s", u, busPath))
				continue
			}
		}

		state, uErr := d.probeUserSystemRunning(ctx, u)
		if errors.Is(uErr, errCrossUserUnavailable) {
			warns = append(warns, fmt.Sprintf("%s: cross-user bus probe requires root", u))
			continue
		}
		if state != "running" && state != "degraded" {
			detail := fmt.Sprintf("%s: user systemd state=%q (%v)", u, state, uErr)
			if state == "starting" {
				detail += d.formatStartingJobs(ctx, u)
			}
			fails = append(fails, detail)
		}
	}

	if len(fails) > 0 {
		return CheckResult{
			Name:    checkName,
			Status:  StatusFail,
			Message: strings.Join(fails, "; "),
			Hint:    "run `sudo sublet doctor --fix` to enable linger and start user@<uid>.service",
		}
	}
	if len(warns) > 0 {
		return CheckResult{
			Name:    checkName,
			Status:  StatusWarn,
			Message: strings.Join(warns, "; "),
			Hint:    "run `sudo sublet doctor --probe` to verify both user sessions",
		}
	}
	return CheckResult{
		Name:    checkName,
		Status:  StatusOK,
		Message: "lingered user@<uid>.service and D-Bus sessions responsive for " + strings.Join(users, " and "),
	}
}

func (d *Doctor) probeRuntimeNetNSAnchor(ctx context.Context) CheckResult {
	res, err := d.runAsUser(ctx, d.RuntimeUser, "systemctl", "--user", "is-active", "sublet-netns-anchor.service")
	if errors.Is(err, errCrossUserUnavailable) {
		return CheckResult{
			Name:    "probe-netns-anchor",
			Status:  StatusWarn,
			Message: fmt.Sprintf("%s: cross-user netns anchor check requires root", d.RuntimeUser),
			Hint:    "run `sudo sublet doctor --probe` to verify sublet-netns-anchor.service",
		}
	}
	state := strings.TrimSpace(res.Stdout)
	if err != nil || state != "active" {
		if state == "" {
			state = "unknown"
		}
		return CheckResult{
			Name:    "probe-netns-anchor",
			Status:  StatusFail,
			Message: fmt.Sprintf("sublet-netns-anchor.service is not active for %s (state=%q)", d.RuntimeUser, state),
			Hint:    fmt.Sprintf("upgrade sublet-host or run `sudo systemctl --machine=%s@.host --user enable --now sublet-netns-anchor.service`", d.RuntimeUser),
		}
	}
	return CheckResult{
		Name:    "probe-netns-anchor",
		Status:  StatusOK,
		Message: fmt.Sprintf("sublet-netns-anchor.service is active for %s", d.RuntimeUser),
	}
}

func (d *Doctor) formatStartingJobs(ctx context.Context, user string) string {
	jRes, jErr := d.runAsUser(ctx, user, "systemctl", "--user", "list-jobs", "--no-pager", "--no-legend")
	if jErr != nil {
		return ""
	}
	jobs := strings.TrimSpace(jRes.Stdout)
	if jobs == "" {
		return ""
	}
	return fmt.Sprintf(" [jobs: %s]", strings.ReplaceAll(jobs, "\n", "; "))
}

type podmanInfoSummary struct {
	Store struct {
		GraphDriverName string            `json:"graphDriverName"`
		GraphStatus     map[string]string `json:"graphStatus"`
	} `json:"store"`
}

func (d *Doctor) probePodmanUsernsFor(ctx context.Context, checkName string, users []podmanUserSpec) CheckResult {
	var fails, warns []string

	for _, item := range users {
		_, err := d.runAsUser(ctx, item.name, "podman", "unshare", "true")
		if errors.Is(err, errCrossUserUnavailable) {
			warns = append(warns, item.name+": cross-user podman probe requires root")
			continue
		}
		if err != nil {
			fails = append(fails, fmt.Sprintf("%s: podman unshare failed (%v)", item.name, err))
			continue
		}
		res, err := d.runAsUser(ctx, item.name, "podman", "info", "--format", "json")
		if err != nil {
			fails = append(fails, fmt.Sprintf("%s: podman info failed (%v)", item.name, err))
			continue
		}
		var info podmanInfoSummary
		if err := json.Unmarshal([]byte(res.Stdout), &info); err != nil {
			fails = append(fails, fmt.Sprintf("%s: parse podman info json: %v", item.name, err))
			continue
		}
		if info.Store.GraphDriverName != "overlay" {
			fails = append(fails, fmt.Sprintf("%s: graphDriverName=%q (want overlay)", item.name, info.Store.GraphDriverName))
		}
		shifting := strings.EqualFold(info.Store.GraphStatus["Supports shifting"], "true")
		native := strings.EqualFold(info.Store.GraphStatus["Native Overlay Diff"], "true")
		if item.wantFuse && !shifting {
			fails = append(fails, item.name+": runtime Podman storage does not report Supports shifting=true (fuse-overlayfs)")
		}
		if !item.wantFuse && !native && shifting {
			warns = append(warns, item.name+": builder Podman reports shifting overlay (verify zero-FUSE native overlayfs)")
		}
	}

	if len(fails) > 0 {
		msg := strings.Join(fails, "; ")
		hint := "verify AppArmor userns policy, /etc/subuid, and storage.conf for builder/runtime"
		lower := strings.ToLower(msg)
		if strings.Contains(lower, "podman system migrate") || strings.Contains(lower, "invalid internal status") {
			hint = fmt.Sprintf("run `sudo -u %s sublet _heal-dns` (or `podman system migrate`) to reset the rootless Podman pause process", d.RuntimeUser)
		}
		return CheckResult{
			Name:    checkName,
			Status:  StatusFail,
			Message: msg,
			Hint:    hint,
		}
	}
	if len(warns) > 0 {
		return CheckResult{
			Name:    checkName,
			Status:  StatusWarn,
			Message: strings.Join(warns, "; "),
			Hint:    "run `sudo sublet doctor --probe` to verify both builder and runtime Podman userns",
		}
	}
	names := make([]string, 0, len(users))
	for _, u := range users {
		names = append(names, u.name)
	}
	return CheckResult{
		Name:    checkName,
		Status:  StatusOK,
		Message: "podman unshare and overlay storage verified for " + strings.Join(names, " and "),
	}
}

func (d *Doctor) probeQuadletGenerator(ctx context.Context) CheckResult {
	gen := backend.FindQuadletGenerator(d.Stat)
	if gen == "" {
		return CheckResult{
			Name:    "probe-quadlet",
			Status:  StatusWarn,
			Message: "podman-system-generator binary not found in standard paths",
			Hint:    "verify podman >= 5.4 is installed",
		}
	}
	res, err := d.runAsUser(ctx, d.RuntimeUser, gen, "-user", "-dryrun")
	if errors.Is(err, errCrossUserUnavailable) {
		return CheckResult{
			Name:    "probe-quadlet",
			Status:  StatusWarn,
			Message: "quadlet dry-run probe requires root or sublet-runtime",
			Hint:    "run `sudo sublet doctor --probe`",
		}
	}
	if err != nil {
		return CheckResult{
			Name:    "probe-quadlet",
			Status:  StatusFail,
			Message: fmt.Sprintf("quadlet generator dry-run failed: %s", strings.TrimSpace(cmp.Or(res.Stderr, err.Error()))),
			Hint:    "inspect units under ~/.config/containers/systemd/ with `sublet diagnose -a <app>`",
		}
	}
	if stderr := strings.TrimSpace(res.Stderr); strings.Contains(strings.ToLower(stderr), "error") {
		return CheckResult{
			Name:    "probe-quadlet",
			Status:  StatusWarn,
			Message: "quadlet generator reported stderr: " + stderr,
			Hint:    "inspect affected app unit with `sublet diagnose -a <app>`",
		}
	}
	return CheckResult{
		Name:    "probe-quadlet",
		Status:  StatusOK,
		Message: "podman-system-generator -user -dryrun succeeded cleanly",
	}
}

func (d *Doctor) probeTraefikAPI(ctx context.Context) CheckResult {
	apiURL := cmp.Or(strings.TrimSpace(d.TraefikAPIURL), traefik.DefaultAPIURL)
	endpoint := strings.TrimRight(apiURL, "/") + "/api/http/routers/app-sublet-probe@file"
	client := d.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 2 * time.Second}
	}
	reqCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return CheckResult{
			Name:    "probe-traefik-api",
			Status:  StatusWarn,
			Message: fmt.Sprintf("invalid Traefik API URL %q: %v", apiURL, err),
		}
	}
	resp, err := client.Do(req)
	if err != nil {
		return CheckResult{
			Name:    "probe-traefik-api",
			Status:  StatusWarn,
			Message: fmt.Sprintf("Traefik loopback API at %s unreachable: %v", apiURL, err),
			Hint:    "verify sublet-traefik.service is running and /var/lib/sublet/traefik/apps.d/_internal/api.yml is present",
		}
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()
	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusNotFound {
		return CheckResult{
			Name:    "probe-traefik-api",
			Status:  StatusOK,
			Message: fmt.Sprintf("Traefik loopback API at %s responsive (HTTP %d)", apiURL, resp.StatusCode),
		}
	}
	return CheckResult{
		Name:    "probe-traefik-api",
		Status:  StatusWarn,
		Message: fmt.Sprintf("Traefik loopback API at %s returned unexpected HTTP %d", apiURL, resp.StatusCode),
		Hint:    "check entryPoints.sublet-api in /etc/sublet/traefik.yml and /var/lib/sublet/traefik/apps.d/_internal/api.yml",
	}
}

func (d *Doctor) probeLiveEgressBlock(ctx context.Context) CheckResult {
	uid, err := d.LookupUID(d.RuntimeUser)
	if err != nil {
		return CheckResult{
			Name:    "probe-egress-block",
			Status:  StatusWarn,
			Message: fmt.Sprintf("cannot lookup %s uid: %v", d.RuntimeUser, err),
		}
	}
	curUID := d.CurrentUID()
	if curUID == int(uid) {
		probeFn := d.DialProbe
		if probeFn == nil {
			if err := ProbeEgressBlocked(ctx, DefaultEgressProbeTarget); err != nil {
				return CheckResult{
					Name:    "probe-egress-block",
					Status:  StatusFail,
					Message: err.Error(),
					Hint:    "run `sudo systemctl restart sublet-nftables.service` and check `sudo nft list table inet sublet_egress`",
				}
			}
			return CheckResult{
				Name:    "probe-egress-block",
				Status:  StatusOK,
				Message: "live egress probe from sublet-runtime to 169.254.1.2 rejected by nftables",
			}
		}
		if err := probeFn(ctx, "udp4", DefaultEgressProbeTarget); err != nil {
			return classifyEgressProbeErr(err)
		}
		return CheckResult{
			Name:    "probe-egress-block",
			Status:  StatusFail,
			Message: "live egress probe to " + DefaultEgressProbeTarget + " did not fail (inet sublet_egress NOT blocking!)",
			Hint:    "run `sudo systemctl restart sublet-nftables.service` immediately",
		}
	}

	beforePackets, haveBefore := d.readLiveNFTRejectPackets(ctx)
	subletBin := cmp.Or(d.SubletBin, "/usr/bin/sublet")
	res, err := d.runAsUser(ctx, d.RuntimeUser, subletBin, "_egress-probe")
	if errors.Is(err, errCrossUserUnavailable) {
		return CheckResult{
			Name:    "probe-egress-block",
			Status:  StatusWarn,
			Message: "live egress probe requires root or sublet-runtime",
			Hint:    "run `sudo sublet doctor --probe`",
		}
	}
	if err != nil {
		return CheckResult{
			Name:    "probe-egress-block",
			Status:  StatusFail,
			Message: fmt.Sprintf("live egress probe failed: %s", strings.TrimSpace(cmp.Or(res.Stderr, err.Error()))),
			Hint:    "run `sudo systemctl restart sublet-nftables.service` and check `sudo nft list table inet sublet_egress`",
		}
	}
	if haveBefore {
		if afterPackets, haveAfter := d.readLiveNFTRejectPackets(ctx); haveAfter && afterPackets <= beforePackets {
			return CheckResult{
				Name:    "probe-egress-block",
				Status:  StatusFail,
				Message: fmt.Sprintf("live egress probe exited without incrementing inet sublet_egress reject counters (packets=%d -> %d; likely blocked by sandbox/routing rather than nftables)", beforePackets, afterPackets),
				Hint:    "verify `sudo nft list table inet sublet_egress` and ensure the probe packet reaches netfilter output",
			}
		}
	}
	return CheckResult{
		Name:    "probe-egress-block",
		Status:  StatusOK,
		Message: "live egress probe from sublet-runtime to 169.254.1.2 rejected by nftables",
	}
}

func (d *Doctor) readLiveNFTRejectPackets(ctx context.Context) (uint64, bool) {
	if d.CurrentUID() != 0 {
		return 0, false
	}
	nftBin := "nft"
	if _, err := d.LookPath("nft"); err != nil {
		nftBin = "/usr/sbin/nft"
	}
	res, err := d.Runner.Run(ctx, backend.Cmd{Name: nftBin, Args: []string{"-n", "list", "table", "inet", "sublet_egress"}})
	if err != nil {
		return 0, false
	}
	pkts, _, found := hostsync.ParseLiveRejectCounters(res.Stdout)
	return pkts, found
}

func classifyEgressProbeErr(err error) CheckResult {
	if isFastEgressReject(err) {
		return CheckResult{
			Name:    "probe-egress-block",
			Status:  StatusOK,
			Message: "live egress probe from sublet-runtime to 169.254.1.2 rejected by nftables",
		}
	}
	return CheckResult{
		Name:    "probe-egress-block",
		Status:  StatusFail,
		Message: fmt.Sprintf("live egress probe to %s returned unexpected error (expected fast reject): %v", DefaultEgressProbeTarget, err),
		Hint:    "run `sudo systemctl restart sublet-nftables.service` and inspect `sudo nft list table inet sublet_egress`",
	}
}
