package backend

import (
	"cmp"
	"context"
	"errors"
	"fmt"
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

type netnsID struct {
	dev uint64
	ino uint64
}

type dnsHealOps struct {
	runtimeDir string
	procRoot   string
	statNetNS  func(path string) (netnsID, error)
	signalProc func(pid int, sig syscall.Signal) error
	sleep      func(time.Duration)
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
		runtimeDir: fmt.Sprintf("/run/user/%d", r.uid),
		procRoot:   "/proc",
		statNetNS:  defaultStatNetNS,
		signalProc: syscall.Kill,
		sleep:      time.Sleep,
	}, true
}

func defaultStatNetNS(path string) (netnsID, error) {
	var st unix.Stat_t
	if err := unix.Stat(path, &st); err != nil {
		return netnsID{}, err
	}
	return netnsID{dev: uint64(st.Dev), ino: st.Ino}, nil //nolint:unconvert,gosec // Stat_t.Dev is int32 on darwin and uint64 on linux
}

type dnsSnapshot struct {
	hasLiveNetNS  bool
	hasPIDFile    bool
	pidFromFile   int
	liveNetnsPids []int
	orphanedPids  []int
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
	liveNS, hasLive := resolveLiveRootlessNetNS(ops)
	snap.hasLiveNetNS = hasLive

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
		if snap.hasLiveNetNS && ns == liveNS {
			snap.liveNetnsPids = append(snap.liveNetnsPids, pid)
		} else {
			snap.orphanedPids = append(snap.orphanedPids, pid)
		}
	}
	slices.Sort(snap.liveNetnsPids)
	slices.Sort(snap.orphanedPids)
	return snap, true, nil
}

// resolveLiveRootlessNetNS returns the nsfs (dev, ino) of the live rootless-netns.
// Rootless Podman bind-mounts rootless-netns inside its private user+mount namespace
// anchored by libpod/tmp/pause.pid, so stating the host path directly returns the
// underlying tmpfs mountpoint inode instead of the nsfs inode. Traversing through
// /proc/<pausePid>/root resolves the actual nsfs bind-mount for both sublet-runtime and root.
func resolveLiveRootlessNetNS(ops dnsHealOps) (netnsID, bool) {
	pausePIDPath := filepath.Join(ops.runtimeDir, "libpod", "tmp", "pause.pid")
	raw, err := os.ReadFile(pausePIDPath) // #nosec G304 -- fixed runtime path under /run/user/<uid>
	if err != nil {
		return netnsID{}, false
	}
	pausePID, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || pausePID <= 0 {
		return netnsID{}, false
	}
	hostPath := filepath.Join(ops.runtimeDir, "containers", "networks", "rootless-netns", "rootless-netns")
	relNetNS := strings.TrimPrefix(hostPath, "/")
	nsPath := filepath.Join(ops.procRoot, strconv.Itoa(pausePID), "root", relNetNS)
	ns, err := ops.statNetNS(nsPath)
	if err != nil {
		return netnsID{}, false
	}
	// Guard against an unmounted tmpfs stub (same device/inode as the host mountpoint).
	if hostStub, hostErr := ops.statNetNS(hostPath); hostErr == nil && ns.dev == hostStub.dev {
		return netnsID{}, false
	}
	return ns, true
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
	if snap.hasLiveNetNS && len(snap.liveNetnsPids) > 1 && snap.hasPIDFile && slices.Contains(snap.liveNetnsPids, snap.pidFromFile) {
		return fmt.Errorf("duplicate aardvark-dns processes %v in rootless-netns (aardvark.pid=%d)", snap.liveNetnsPids, snap.pidFromFile)
	}
	return nil
}

// HealNetworkDNS heals a wedged rootless Podman pause process (e.g. after a
// user@<uid>.service restart that stopped podman-pause-*.scope while preserving
// /run/user/<uid>/libpod/tmp/alive) and reaps orphaned or duplicate rootless
// aardvark-dns processes whose network namespace no longer matches the live
// rootless-netns. When rootless-netns is live, existing per-network DNS config
// files are preserved.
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

	for _, pid := range snap.orphanedPids {
		terminateProc(ops, pid)
	}
	if snap.hasLiveNetNS && len(snap.liveNetnsPids) > 1 && snap.hasPIDFile && slices.Contains(snap.liveNetnsPids, snap.pidFromFile) {
		for _, pid := range snap.liveNetnsPids {
			if pid != snap.pidFromFile {
				terminateProc(ops, pid)
			}
		}
	}

	return cleanAardvarkDir(aardvarkDir, snap)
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

func cleanAardvarkDir(aardvarkDir string, snap dnsSnapshot) error {
	root, err := os.OpenRoot(aardvarkDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	defer func() { _ = root.Close() }()

	if !snap.hasLiveNetNS {
		// No bridge containers / rootless-netns active: safe to clear aardvark.pid and stale network files.
		entries, err := os.ReadDir(aardvarkDir)
		if err != nil {
			return err
		}
		for _, ent := range entries {
			if ent.IsDir() {
				continue
			}
			_ = root.Remove(ent.Name())
		}
		return nil
	}

	// rootless-netns is live: preserve per-network DNS config files; only remove stale aardvark.pid.
	if snap.hasPIDFile && !slices.Contains(snap.liveNetnsPids, snap.pidFromFile) {
		if err := root.Remove("aardvark.pid"); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}
