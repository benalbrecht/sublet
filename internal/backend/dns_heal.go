package backend

import (
	"cmp"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// ErrNetworkDNSPinned is returned by CheckNetworkDNS when an older aardvark-dns
// process outside the current rootless-netns is still keeping active container
// bridge interfaces alive and therefore must not be killed automatically.
var ErrNetworkDNSPinned = errors.New("running containers are still attached to an older Podman network")

type netnsID struct {
	dev   uint64
	ino   uint64
	ctime time.Time
}

func (n netnsID) sameNS(other netnsID) bool {
	return n.dev == other.dev && n.ino == other.ino
}

type dnsHealOps struct {
	runtimeDir   string
	procRoot     string
	statNetNS    func(path string) (netnsID, error)
	signalProc   func(pid int, sig syscall.Signal) error
	sleep        func(time.Duration)
	liveNetNSIPs func(ctx context.Context, wantIno uint64) (map[netip.Addr]struct{}, bool)
}

func (r *Rootless) resolvedDNSOps() (dnsHealOps, bool) {
	if r.dnsOps != nil {
		ops := *r.dnsOps
		ops.runtimeDir = cmp.Or(ops.runtimeDir, fmt.Sprintf("/run/user/%d", r.uid))
		ops.procRoot = cmp.Or(ops.procRoot, "/proc")
		if ops.statNetNS == nil {
			ops.statNetNS = defaultStatNetNS
		}
		if ops.signalProc == nil {
			ops.signalProc = syscall.Kill
		}
		if ops.sleep == nil {
			ops.sleep = time.Sleep
		}
		return ops, true
	}
	if runtime.GOOS != "linux" || r.uid <= 0 {
		return dnsHealOps{}, false
	}
	if _, isReal := r.runner.(ExecRunner); !isReal {
		return dnsHealOps{}, false
	}
	return dnsHealOps{
		runtimeDir:   fmt.Sprintf("/run/user/%d", r.uid),
		procRoot:     "/proc",
		statNetNS:    defaultStatNetNS,
		signalProc:   syscall.Kill,
		sleep:        time.Sleep,
		liveNetNSIPs: r.probeLiveRootlessNetNSIPs,
	}, true
}

func defaultStatNetNS(path string) (netnsID, error) {
	var st unix.Stat_t
	if err := unix.Stat(path, &st); err != nil {
		return netnsID{}, err
	}
	var ctime time.Time
	if st.Ctim.Sec > 0 {
		ctime = time.Unix(int64(st.Ctim.Sec), int64(st.Ctim.Nsec)) //nolint:unconvert // Sec/Nsec are int64 on linux/amd64
	}
	return netnsID{
		dev:   uint64(st.Dev), //nolint:unconvert,gosec // Stat_t.Dev is int32 on darwin and uint64 on linux
		ino:   st.Ino,
		ctime: ctime,
	}, nil
}

type dnsSnapshot struct {
	hasLiveNetNS  bool
	liveNS        netnsID
	hasPIDFile    bool
	pidFromFile   int
	liveNetnsPids []int
	orphanedPids  []int
	pinnedOldPids []int
}

func inspectNetworkDNS(uid int, ops dnsHealOps) (dnsSnapshot, bool, error) {
	networksDir := filepath.Join(ops.runtimeDir, "containers", "networks")
	aardvarkDir := filepath.Join(networksDir, "aardvark-dns")
	if _, err := os.Stat(aardvarkDir); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return dnsSnapshot{}, false, nil
		}
		return dnsSnapshot{}, false, err
	}

	var snap dnsSnapshot
	liveNS, liveNSPath, hasLive := resolveLiveRootlessNetNSWithPath(ops)
	snap.hasLiveNetNS = hasLive
	snap.liveNS = liveNS

	pidFile := filepath.Join(aardvarkDir, "aardvark.pid")
	if raw, err := os.ReadFile(pidFile); err == nil { // #nosec G304 -- fixed runtime path under /run/user/<uid>
		snap.hasPIDFile = true
		if pid, pErr := strconv.Atoi(strings.TrimSpace(string(raw))); pErr == nil && pid > 0 {
			snap.pidFromFile = pid
		}
	}

	pids := findAardvarkPIDs(ops.procRoot, uid)
	for _, pid := range pids {
		nsPath := filepath.Join(ops.procRoot, strconv.Itoa(pid), "ns", "net")
		ns, err := ops.statNetNS(nsPath)
		if err != nil {
			continue
		}
		switch {
		case snap.hasLiveNetNS && ns.sameNS(liveNS):
			snap.liveNetnsPids = append(snap.liveNetnsPids, pid)
		case netnsHasActiveVeths(ops.procRoot, pid):
			snap.pinnedOldPids = append(snap.pinnedOldPids, pid)
		default:
			snap.orphanedPids = append(snap.orphanedPids, pid)
		}
	}
	slices.Sort(snap.liveNetnsPids)
	slices.Sort(snap.orphanedPids)
	slices.Sort(snap.pinnedOldPids)
	if snap.hasLiveNetNS && !hasValidTimestamp(snap.liveNS.ctime) {
		snap.liveNS.ctime = fallbackLiveNetNSCreationTime(ops, pidFile, liveNSPath, snap)
	}
	return snap, true, nil
}

func hasValidTimestamp(t time.Time) bool {
	return !t.IsZero() && t.Unix() > 0
}

// fallbackLiveNetNSCreationTime resolves a creation timestamp for liveNS on kernels
// where nsfs leaves i_ctime as 0 (1970-01-01). It prefers aardvark.pid's ctime when
// aardvark.pid belongs to a live aardvark-dns in liveNS (written once on startup,
// never drifts on subsequent container starts), falling back to the tmpfs parent
// directory's ctime only when no live aardvark-dns exists yet.
func fallbackLiveNetNSCreationTime(ops dnsHealOps, pidFile, liveNSPath string, snap dnsSnapshot) time.Time {
	if snap.hasPIDFile && slices.Contains(snap.liveNetnsPids, snap.pidFromFile) {
		if st, err := ops.statNetNS(pidFile); err == nil && hasValidTimestamp(st.ctime) {
			return st.ctime
		}
	}
	if len(snap.liveNetnsPids) == 0 && liveNSPath != "" {
		if st, err := ops.statNetNS(filepath.Dir(liveNSPath)); err == nil && hasValidTimestamp(st.ctime) {
			return st.ctime
		}
	}
	return time.Time{}
}

// resolveLiveRootlessNetNS returns the nsfs (dev, ino) of the live rootless-netns.
// Rootless Podman bind-mounts rootless-netns inside its private user+mount namespace
// anchored by libpod/tmp/pause.pid, so stating the host path directly returns the
// underlying tmpfs mountpoint inode instead of the nsfs inode. Traversing through
// /proc/<pausePid>/root resolves the actual nsfs bind-mount for both sublet-runtime and root.
func resolveLiveRootlessNetNS(ops dnsHealOps) (netnsID, bool) {
	ns, _, ok := resolveLiveRootlessNetNSWithPath(ops)
	return ns, ok
}

func resolveLiveRootlessNetNSWithPath(ops dnsHealOps) (netnsID, string, bool) {
	pausePIDPath := filepath.Join(ops.runtimeDir, "libpod", "tmp", "pause.pid")
	raw, err := os.ReadFile(pausePIDPath) // #nosec G304 -- fixed runtime path under /run/user/<uid>
	if err != nil {
		return netnsID{}, "", false
	}
	pausePID, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || pausePID <= 0 {
		return netnsID{}, "", false
	}
	hostPath := filepath.Join(ops.runtimeDir, "containers", "networks", "rootless-netns", "rootless-netns")
	relNetNS := strings.TrimPrefix(hostPath, "/")
	nsPath := filepath.Join(ops.procRoot, strconv.Itoa(pausePID), "root", relNetNS)
	ns, err := ops.statNetNS(nsPath)
	if err != nil {
		return netnsID{}, "", false
	}
	// Guard against an unmounted tmpfs stub (same device/inode as the host mountpoint).
	if hostStub, hostErr := ops.statNetNS(hostPath); hostErr == nil && ns.dev == hostStub.dev {
		return netnsID{}, "", false
	}
	return ns, nsPath, true
}

func findAardvarkPIDs(procRoot string, wantUID int) []int {
	entries, err := os.ReadDir(procRoot)
	if err != nil {
		return nil
	}
	var pids []int
	for _, ent := range entries {
		if !ent.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(ent.Name())
		if err != nil || pid <= 0 {
			continue
		}
		pidDir := filepath.Join(procRoot, ent.Name())
		comm, err := os.ReadFile(filepath.Join(pidDir, "comm")) // #nosec G304 -- /proc/<pid>/comm
		if err != nil || strings.TrimSpace(string(comm)) != "aardvark-dns" {
			continue
		}
		if !procOwnedByUID(pidDir, wantUID) {
			continue
		}
		pids = append(pids, pid)
	}
	return pids
}

func procOwnedByUID(pidDir string, wantUID int) bool {
	if status, err := os.ReadFile(filepath.Join(pidDir, "status")); err == nil { // #nosec G304 -- /proc/<pid>/status
		for line := range strings.SplitSeq(string(status), "\n") {
			rest, ok := strings.CutPrefix(line, "Uid:")
			if !ok {
				continue
			}
			fields := strings.Fields(rest)
			if len(fields) > 0 {
				uid, pErr := strconv.Atoi(fields[0])
				return pErr == nil && uid == wantUID
			}
		}
	}
	info, err := os.Stat(pidDir)
	if err != nil {
		return false
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		return int(st.Uid) == wantUID
	}
	return false
}

// CheckNetworkDNS performs a read-only check for orphaned or duplicate rootless
// aardvark-dns processes attached to a stale network namespace.
func (r *Rootless) CheckNetworkDNS(_ context.Context) error {
	ops, ok := r.resolvedDNSOps()
	if !ok {
		return nil
	}
	snap, exists, err := inspectNetworkDNS(r.uid, ops)
	if err != nil || !exists {
		return err
	}
	if len(snap.orphanedPids) > 0 {
		return fmt.Errorf("orphaned aardvark-dns process(es) %v running outside live rootless-netns (live_netns=%v)", snap.orphanedPids, snap.hasLiveNetNS)
	}
	if len(snap.pinnedOldPids) > 0 {
		return fmt.Errorf("%w (DNS PID %v); redeploy or restart affected apps to move them to the current network", ErrNetworkDNSPinned, snap.pinnedOldPids)
	}
	if snap.hasLiveNetNS && len(snap.liveNetnsPids) > 1 && snap.hasPIDFile && slices.Contains(snap.liveNetnsPids, snap.pidFromFile) {
		return fmt.Errorf("duplicate aardvark-dns processes %v in rootless-netns (aardvark.pid=%d)", snap.liveNetnsPids, snap.pidFromFile)
	}
	return nil
}

// HealNetworkDNS heals a wedged rootless Podman pause process (e.g. after a
// user@<uid>.service restart that stopped podman-pause-*.scope while preserving
// /run/user/<uid>/libpod/tmp/alive) and reaps orphaned or duplicate rootless
// aardvark-dns processes whose network namespace no longer matches the live
// rootless-netns. Any older aardvark-dns process still pinning active container
// veth interfaces is preserved so live container networking is never severed,
// while stale aardvark.pid and per-network files whose gateway IPs are absent
// from the live rootless-netns are pruned so new containers can start cleanly.
func (r *Rootless) HealNetworkDNS(ctx context.Context) error {
	ops, ok := r.resolvedDNSOps()
	if !ok {
		return nil
	}
	if err := r.healPodmanPause(ctx, ops); err != nil {
		return err
	}
	networksDir := filepath.Join(ops.runtimeDir, "containers", "networks")
	aardvarkDir := filepath.Join(networksDir, "aardvark-dns")
	if _, err := os.Stat(aardvarkDir); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}

	unlock, err := lockHealFile(networksDir, ".sublet-dns-heal.lock")
	if err != nil {
		return err
	}
	defer unlock()

	snap, exists, err := inspectNetworkDNS(r.uid, ops)
	if err != nil || !exists {
		return err
	}

	if len(snap.orphanedPids) > 0 {
		liveNS, hasLive := snap.liveNS, snap.hasLiveNetNS
		if !hasLive {
			liveNS, hasLive = resolveLiveRootlessNetNS(ops)
		}
		for _, pid := range snap.orphanedPids {
			if hasLive && pidInNetNS(ops, pid, liveNS) {
				continue
			}
			terminateProc(ops, pid)
		}
	}
	if snap.hasLiveNetNS && len(snap.liveNetnsPids) > 1 && snap.hasPIDFile && slices.Contains(snap.liveNetnsPids, snap.pidFromFile) {
		for _, pid := range snap.liveNetnsPids {
			if pid != snap.pidFromFile {
				terminateProc(ops, pid)
			}
		}
	}

	return cleanAardvarkDir(ctx, aardvarkDir, snap, ops)
}

// NetNSRejoinStatus reports whether a live rootless-netns currently exists, its
// inode, and its Podman ref-count (0 if missing or unreadable). Callers use this
// to decide whether stranded siblings must be evacuated before container start
// (!Live) or can safely be restarted after container start (Live && RefCount > len(displaced))
// without driving Podman's global ref-count to zero and destroying the live netns.
func (r *Rootless) NetNSRejoinStatus() NetNSStatus {
	ops, ok := r.resolvedDNSOps()
	if !ok {
		return NetNSStatus{}
	}
	ns, _, hasLive := resolveLiveRootlessNetNSWithPath(ops)
	if !hasLive {
		return NetNSStatus{}
	}
	st := NetNSStatus{Live: true, Inode: ns.ino}
	raw, err := os.ReadFile(filepath.Join(ops.runtimeDir, "containers", "networks", "rootless-netns", "ref-count")) // #nosec G304 -- fixed runtime path under /run/user/<uid>
	if err != nil {
		return st
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || n < 0 {
		return st
	}
	st.RefCount = n
	return st
}

// DisplacedAppUnits returns the sorted systemd unit names (e.g.
// "app_myapp_addon-redis.service") of running containers belonging to app's
// bridge network (`app_<app>_net`) that are still attached to an older,
// displaced rootless-netns after a Podman network namespace split-brain.
//
// On the healthy fast path (no pinned older aardvark-dns processes), it
// returns nil immediately without spawning any subprocesses.
func (r *Rootless) DisplacedAppUnits(ctx context.Context, app string) ([]string, error) {
	ops, ok := r.resolvedDNSOps()
	if !ok {
		return nil, nil
	}
	snap, exists, err := inspectNetworkDNS(r.uid, ops)
	if err != nil || !exists || len(snap.pinnedOldPids) == 0 {
		return nil, err
	}
	if snap.hasLiveNetNS && (snap.liveNS.ctime.IsZero() || snap.liveNS.ctime.Unix() <= 0) {
		return nil, nil
	}

	env := r.Systemd().Env
	psRes, err := r.runner.Run(ctx, Cmd{
		Name: "podman",
		Args: []string{
			"ps", "-q",
			"--filter", "status=running",
			"--filter", "network=app_" + app + "_net",
		},
		Env: env,
		Dir: "/",
	})
	if err != nil {
		return nil, fmt.Errorf("list running containers on app_%s_net: %w", app, err)
	}
	ids := strings.Fields(psRes.Stdout)
	if len(ids) == 0 {
		return nil, nil
	}

	inspectArgs := append([]string{
		"inspect",
		"--format", `{{.Name}}	{{.State.StartedAt.Format "2006-01-02T15:04:05.999999999Z07:00"}}`,
	}, ids...)
	insRes, err := r.runner.Run(ctx, Cmd{
		Name: "podman",
		Args: inspectArgs,
		Env:  env,
		Dir:  "/",
	})
	if err != nil {
		return nil, fmt.Errorf("inspect running containers on app_%s_net: %w", app, err)
	}

	prefix := "systemd-app_" + app + "_"
	var units []string
	for line := range strings.SplitSeq(insRes.Stdout, "\n") {
		name, tsRaw, ok := strings.Cut(strings.TrimSpace(line), "\t")
		if !ok {
			continue
		}
		name = strings.TrimPrefix(strings.TrimSpace(name), "/")
		if !strings.HasPrefix(name, prefix) {
			continue
		}
		if snap.hasLiveNetNS {
			startedAt, pErr := time.Parse(time.RFC3339Nano, strings.TrimSpace(tsRaw))
			if pErr != nil || !startedAt.Before(snap.liveNS.ctime) {
				continue
			}
		}
		units = append(units, strings.TrimPrefix(name, "systemd-")+".service")
	}
	slices.Sort(units)
	return slices.Compact(units), nil
}

func (r *Rootless) healPodmanPause(ctx context.Context, ops dnsHealOps) error {
	if !pauseNeedsCheck(ops) {
		return nil
	}
	unlock, err := lockHealFile(ops.runtimeDir, ".sublet-pause-heal.lock")
	if err != nil {
		return err
	}
	defer unlock()

	if !pauseNeedsCheck(ops) {
		return nil
	}

	env := r.Systemd().Env
	probeCmd := Cmd{
		Name: "podman",
		Args: []string{"unshare", "true"},
		Env:  env,
		Dir:  "/",
	}
	res, err := r.runner.Run(ctx, probeCmd)
	if err == nil {
		return nil
	}
	if !isPodmanPauseStaleError(err, res.Stderr) {
		return fmt.Errorf("probe rootless podman pause process: %w", err)
	}

	// Podman 5.7+ can panic in `podman system migrate` (nil network backend during
	// container teardown) after user@<uid>.service stops podman-pause-*.scope while
	// leaving libpod/tmp/alive behind. Removing the stale tmpfs sentinel files lets
	// Podman perform its normal cold-start pause/db refresh cleanly.
	if cErr := clearStalePauseFiles(ops.runtimeDir); cErr != nil {
		return fmt.Errorf("clear stale rootless podman pause files: %w", cErr)
	}
	res, err = r.runner.Run(ctx, probeCmd)
	if err == nil {
		return nil
	}
	if !isPodmanPauseStaleError(err, res.Stderr) {
		return fmt.Errorf("re-probe rootless podman pause process: %w", err)
	}
	if _, mErr := r.runner.Run(ctx, Cmd{
		Name: "podman",
		Args: []string{"system", "migrate"},
		Env:  env,
		Dir:  "/",
	}); mErr != nil {
		return fmt.Errorf("reset rootless podman pause process: %w", mErr)
	}
	return nil
}

func clearStalePauseFiles(runtimeDir string) error {
	tmpDir := filepath.Join(runtimeDir, "libpod", "tmp")
	root, err := os.OpenRoot(tmpDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	defer func() { _ = root.Close() }()

	for _, name := range []string{"alive", "pause.pid"} {
		if err := root.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

func pauseNeedsCheck(ops dnsHealOps) bool {
	alivePath := filepath.Join(ops.runtimeDir, "libpod", "tmp", "alive")
	if _, err := os.Stat(alivePath); err != nil {
		return false
	}
	pausePIDPath := filepath.Join(ops.runtimeDir, "libpod", "tmp", "pause.pid")
	raw, err := os.ReadFile(pausePIDPath) // #nosec G304 -- fixed runtime path under /run/user/<uid>
	if err != nil {
		return true
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || pid <= 0 {
		return true
	}
	return ops.signalProc(pid, 0) != nil
}

func isPodmanPauseStaleError(err error, stderr string) bool {
	combined := strings.ToLower(stderr + " " + err.Error())
	return strings.Contains(combined, "podman system migrate") ||
		strings.Contains(combined, "invalid internal status")
}

func lockHealFile(dir, lockName string) (func(), error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("open heal lock dir %q: %w", dir, err)
	}
	f, err := root.OpenFile(lockName, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		_ = root.Close()
		return nil, fmt.Errorf("open %s: %w", lockName, err)
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX); err != nil {
		_ = f.Close()
		_ = root.Close()
		return nil, fmt.Errorf("lock %s: %w", lockName, err)
	}
	return func() {
		_ = unix.Flock(int(f.Fd()), unix.LOCK_UN)
		_ = f.Close()
		_ = root.Close()
	}, nil
}

func terminateProc(ops dnsHealOps, pid int) {
	if err := ops.signalProc(pid, syscall.SIGTERM); err != nil {
		return
	}
	for range 10 {
		ops.sleep(50 * time.Millisecond)
		if err := ops.signalProc(pid, 0); err != nil {
			return
		}
	}
	_ = ops.signalProc(pid, syscall.SIGKILL)
}

func pidInNetNS(ops dnsHealOps, pid int, want netnsID) bool {
	if pid <= 0 {
		return false
	}
	nsPath := filepath.Join(ops.procRoot, strconv.Itoa(pid), "ns", "net")
	ns, err := ops.statNetNS(nsPath)
	return err == nil && ns.sameNS(want)
}

func readAardvarkPID(root *os.Root) (int, bool) {
	raw, err := root.ReadFile("aardvark.pid")
	if err != nil {
		return 0, false
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || pid <= 0 {
		return 0, false
	}
	return pid, true
}

func cleanAardvarkDirWithoutLiveNetNS(root *os.Root, aardvarkDir string, ops dnsHealOps) error {
	// Snapshot candidate filenames BEFORE re-checking rootless-netns so a concurrent
	// container start that mounts rootless-netns and writes new per-network files or
	// aardvark.pid never has its files wiped.
	entries, err := os.ReadDir(aardvarkDir)
	if err != nil {
		return err
	}
	var names []string
	for _, ent := range entries {
		if ent.IsDir() {
			continue
		}
		names = append(names, ent.Name())
	}
	if len(names) == 0 {
		return nil
	}
	if _, hasLive := resolveLiveRootlessNetNS(ops); hasLive {
		return nil
	}
	for _, name := range names {
		_ = root.Remove(name)
	}
	return nil
}

func cleanAardvarkDir(ctx context.Context, aardvarkDir string, snap dnsSnapshot, ops dnsHealOps) error {
	root, err := os.OpenRoot(aardvarkDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	defer func() { _ = root.Close() }()

	if !snap.hasLiveNetNS {
		// No live rootless-netns active: clear aardvark.pid and stale network files so the
		// next fresh rootless-netns starts cleanly (any pinned older aardvark-dns keeps its
		// in-memory config because it only reloads on SIGHUP).
		return cleanAardvarkDirWithoutLiveNetNS(root, aardvarkDir, ops)
	}

	// If a healthy aardvark-dns already matches aardvark.pid inside liveNS, take the
	// zero-subprocess fast path.
	if snap.hasPIDFile && slices.Contains(snap.liveNetnsPids, snap.pidFromFile) {
		return nil
	}

	if snap.hasPIDFile {
		// Re-read aardvark.pid and verify directly against liveNS before unlinking so a
		// freshly spawned aardvark-dns that wrote aardvark.pid concurrently is never
		// unlinked (which would cause netavark to spawn a duplicate aardvark-dns).
		if curPID, ok := readAardvarkPID(root); ok && pidInNetNS(ops, curPID, snap.liveNS) {
			return nil
		}
		if err := root.Remove("aardvark.pid"); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}

	if ops.liveNetNSIPs == nil {
		return nil
	}
	if len(snap.liveNetnsPids) > 0 && len(snap.orphanedPids) == 0 && len(snap.pinnedOldPids) == 0 && !snap.hasPIDFile {
		return nil
	}

	// Inverted snapshot-before-probe order: snapshot existing network files BEFORE querying
	// liveNS IPs so a concurrent container start writing a new file after the snapshot is
	// never pruned.
	candidates := snapshotAardvarkNetFiles(root, aardvarkDir)
	if len(candidates) == 0 {
		return nil
	}
	liveIPs, ok := ops.liveNetNSIPs(ctx, snap.liveNS.ino)
	if !ok {
		return nil
	}
	for name, bindIPs := range candidates {
		if anyAddrMissing(bindIPs, liveIPs) {
			_ = root.Remove(name)
		}
	}
	return nil
}

// netnsHasActiveVeths reports whether the network namespace of pid still has any
// veth* interfaces (indicating running containers attached to bridges in that netns).
// ENOENT means the process already exited (false); any other error fails safe (true)
// so we never blindly kill an aardvark-dns process we could not inspect.
func netnsHasActiveVeths(procRoot string, pid int) bool {
	raw, err := os.ReadFile(filepath.Join(procRoot, strconv.Itoa(pid), "net", "dev")) // #nosec G304 -- /proc/<pid>/net/dev
	if err != nil {
		return !errors.Is(err, os.ErrNotExist)
	}
	for line := range strings.SplitSeq(string(raw), "\n") {
		iface, _, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		if strings.HasPrefix(strings.TrimSpace(iface), "veth") {
			return true
		}
	}
	return false
}

func snapshotAardvarkNetFiles(root *os.Root, aardvarkDir string) map[string][]netip.Addr {
	entries, err := os.ReadDir(aardvarkDir)
	if err != nil {
		return nil
	}
	out := make(map[string][]netip.Addr)
	for _, ent := range entries {
		name := ent.Name()
		if ent.IsDir() || name == "aardvark.pid" {
			continue
		}
		raw, err := root.ReadFile(name)
		if err != nil {
			continue
		}
		if addrs, ok := parseAardvarkBindIPs(string(raw)); ok {
			out[name] = addrs
		}
	}
	return out
}

// parseAardvarkBindIPs parses line 1 of an aardvark-dns per-network config file:
// `<bind_ip1>[,<bind_ip2>...] [upstream_dns...]`.
func parseAardvarkBindIPs(content string) ([]netip.Addr, bool) {
	firstLine, _, _ := strings.Cut(content, "\n")
	fields := strings.Fields(firstLine)
	if len(fields) == 0 {
		return nil, false
	}
	var addrs []netip.Addr
	for tok := range strings.SplitSeq(fields[0], ",") {
		addr, err := netip.ParseAddr(strings.TrimSpace(tok))
		if err != nil {
			return nil, false
		}
		addrs = append(addrs, addr.Unmap())
	}
	return addrs, len(addrs) > 0
}

func anyAddrMissing(want []netip.Addr, live map[netip.Addr]struct{}) bool {
	for _, addr := range want {
		if _, ok := live[addr]; !ok {
			return true
		}
	}
	return false
}

const (
	fibTrieMarker = "---FIB---"
	ifInet6Marker = "---INET6---"
)

func (r *Rootless) probeLiveRootlessNetNSIPs(ctx context.Context, wantIno uint64) (map[netip.Addr]struct{}, bool) {
	res, err := r.runner.Run(ctx, Cmd{
		Name: "podman",
		Args: []string{
			"unshare", "--rootless-netns", "sh", "-c",
			"readlink /proc/self/ns/net; echo " + fibTrieMarker + "; cat /proc/self/net/fib_trie 2>/dev/null; echo " + ifInet6Marker + "; cat /proc/self/net/if_inet6 2>/dev/null",
		},
		Env: r.Systemd().Env,
		Dir: "/",
	})
	if err != nil {
		return nil, false
	}
	return parseLiveNetNSProbe(res.Stdout, wantIno)
}

func parseLiveNetNSProbe(stdout string, wantIno uint64) (map[netip.Addr]struct{}, bool) {
	firstLine, rest, ok := strings.Cut(stdout, "\n")
	if !ok {
		return nil, false
	}
	gotIno, ok := parseNetNSLinkInode(strings.TrimSpace(firstLine))
	if !ok || gotIno != wantIno {
		return nil, false
	}
	_, afterFib, ok := strings.Cut(rest, fibTrieMarker+"\n")
	if !ok {
		return nil, false
	}
	fibSection, inet6Section, _ := strings.Cut(afterFib, ifInet6Marker+"\n")
	addrs := make(map[netip.Addr]struct{})
	parseFibTrieLocalIPv4(fibSection, addrs)
	parseIfInet6(inet6Section, addrs)
	return addrs, true
}

func parseNetNSLinkInode(link string) (uint64, bool) {
	inner, ok := strings.CutPrefix(link, "net:[")
	if !ok {
		return 0, false
	}
	inner, ok = strings.CutSuffix(inner, "]")
	if !ok {
		return 0, false
	}
	ino, err := strconv.ParseUint(inner, 10, 64)
	return ino, err == nil
}

func parseFibTrieLocalIPv4(content string, out map[netip.Addr]struct{}) {
	var lastIP string
	for line := range strings.SplitSeq(content, "\n") {
		trimmed := strings.TrimSpace(line)
		if rest, ok := strings.CutPrefix(trimmed, "|-- "); ok {
			lastIP = strings.TrimSpace(rest)
			continue
		}
		if strings.HasPrefix(trimmed, "+-- ") || strings.HasSuffix(trimmed, ":") {
			lastIP = ""
			continue
		}
		if lastIP != "" && strings.Contains(trimmed, "host LOCAL") {
			if addr, err := netip.ParseAddr(lastIP); err == nil {
				out[addr.Unmap()] = struct{}{}
			}
		}
	}
}

func parseIfInet6(content string, out map[netip.Addr]struct{}) {
	for line := range strings.SplitSeq(content, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 || len(fields[0]) != 32 {
			continue
		}
		raw, err := hex.DecodeString(fields[0])
		if err != nil || len(raw) != 16 {
			continue
		}
		out[netip.AddrFrom16([16]byte(raw)).Unmap()] = struct{}{}
	}
}
