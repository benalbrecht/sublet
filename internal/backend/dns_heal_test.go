package backend

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

type fakeProcSpec struct {
	pid    int
	uid    int
	comm   string
	ns     netnsID
	netDev string
}

func setupFakeDNSRuntime(t *testing.T, runtimeUID int, liveNS *netnsID, pidFile string, netFiles []string, procs []fakeProcSpec) (*Rootless, string, *[]int, map[string]netnsID) {
	t.Helper()
	tmp := t.TempDir()
	runtimeDir := filepath.Join(tmp, fmt.Sprintf("run-user-%d", runtimeUID))
	procRoot := filepath.Join(tmp, "proc")
	networksDir := filepath.Join(runtimeDir, "containers", "networks")
	aardvarkDir := filepath.Join(networksDir, "aardvark-dns")
	if err := os.MkdirAll(aardvarkDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(procRoot, 0o750); err != nil {
		t.Fatal(err)
	}

	nsMap := make(map[string]netnsID)
	if liveNS != nil {
		pausePIDPath := filepath.Join(runtimeDir, "libpod", "tmp", "pause.pid")
		if err := os.MkdirAll(filepath.Dir(pausePIDPath), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(pausePIDPath, []byte("4242\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		relNetNS := strings.TrimPrefix(filepath.Join(networksDir, "rootless-netns", "rootless-netns"), "/")
		nsMap[filepath.Join(procRoot, "4242", "root", relNetNS)] = *liveNS
	}

	if pidFile != "" {
		if err := os.WriteFile(filepath.Join(aardvarkDir, "aardvark.pid"), []byte(pidFile+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, nf := range netFiles {
		if err := os.WriteFile(filepath.Join(aardvarkDir, nf), []byte("10.89.0.2 cache\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	for _, p := range procs {
		pdir := filepath.Join(procRoot, strconv.Itoa(p.pid))
		if err := os.MkdirAll(filepath.Join(pdir, "ns"), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(pdir, "comm"), []byte(p.comm+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		status := fmt.Sprintf("Name:\t%s\nUid:\t%d\t%d\t%d\t%d\n", p.comm, p.uid, p.uid, p.uid, p.uid)
		if err := os.WriteFile(filepath.Join(pdir, "status"), []byte(status), 0o600); err != nil {
			t.Fatal(err)
		}
		if p.netDev != "" {
			if err := os.MkdirAll(filepath.Join(pdir, "net"), 0o750); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(pdir, "net", "dev"), []byte(p.netDev), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		nsMap[filepath.Join(pdir, "ns", "net")] = p.ns
	}

	var killed []int
	b := NewRootless(RootlessConfig{RuntimeUID: runtimeUID})
	b.dnsOps = &dnsHealOps{
		runtimeDir: runtimeDir,
		procRoot:   procRoot,
		statNetNS: func(path string) (netnsID, error) {
			if id, ok := nsMap[path]; ok {
				return id, nil
			}
			return netnsID{}, os.ErrNotExist
		},
		signalProc: func(pid int, sig syscall.Signal) error {
			if sig == 0 {
				return syscall.ESRCH // exited after SIGTERM
			}
			killed = append(killed, pid)
			return nil
		},
		sleep: func(time.Duration) {},
	}
	return b, aardvarkDir, &killed, nsMap
}

func TestHealNetworkDNS_HealthyIsNoOp(t *testing.T) {
	t.Parallel()
	live := netnsID{dev: 4, ino: 4026532001}
	b, aardvarkDir, killed, _ := setupFakeDNSRuntime(t, 1002, &live, "5001", []string{"app_a_net"}, []fakeProcSpec{
		{pid: 5001, uid: 1002, comm: "aardvark-dns", ns: live},
		{pid: 9999, uid: 1001, comm: "aardvark-dns", ns: netnsID{dev: 4, ino: 1111}}, // different UID must be ignored
	})

	if err := b.CheckNetworkDNS(t.Context()); err != nil {
		t.Fatalf("CheckNetworkDNS unexpected error: %v", err)
	}
	if err := b.HealNetworkDNS(t.Context()); err != nil {
		t.Fatalf("HealNetworkDNS unexpected error: %v", err)
	}
	if len(*killed) != 0 {
		t.Fatalf("expected no killed PIDs, got %v", *killed)
	}
	if _, err := os.Stat(filepath.Join(aardvarkDir, "aardvark.pid")); err != nil {
		t.Fatalf("expected aardvark.pid preserved: %v", err)
	}
	if _, err := os.Stat(filepath.Join(aardvarkDir, "app_a_net")); err != nil {
		t.Fatalf("expected app_a_net preserved: %v", err)
	}
}

func TestHealNetworkDNS_OrphanedWithLiveNetNSPreservesNetFiles(t *testing.T) {
	t.Parallel()
	live := netnsID{dev: 4, ino: 4026532001}
	stale := netnsID{dev: 4, ino: 4026531999}
	b, aardvarkDir, killed, _ := setupFakeDNSRuntime(t, 1002, &live, "6001", []string{"app_a_net"}, []fakeProcSpec{
		{pid: 6001, uid: 1002, comm: "aardvark-dns", ns: stale},
		{pid: 6002, uid: 1002, comm: "aardvark-dns", ns: stale}, // duplicate untracked orphan
	})

	if err := b.CheckNetworkDNS(t.Context()); err == nil {
		t.Fatal("expected CheckNetworkDNS to detect orphaned aardvark-dns")
	}
	if err := b.HealNetworkDNS(t.Context()); err != nil {
		t.Fatalf("HealNetworkDNS failed: %v", err)
	}
	if !slices.Equal(*killed, []int{6001, 6002}) {
		t.Fatalf("expected [6001 6002] killed, got %v", *killed)
	}
	if _, err := os.Stat(filepath.Join(aardvarkDir, "aardvark.pid")); !os.IsNotExist(err) {
		t.Fatal("expected stale aardvark.pid removed")
	}
	if _, err := os.Stat(filepath.Join(aardvarkDir, "app_a_net")); err != nil {
		t.Fatalf("expected app_a_net preserved when rootless-netns is live: %v", err)
	}
}

func TestHealNetworkDNS_OrphanedWithoutLiveNetNSCleansAllFiles(t *testing.T) {
	t.Parallel()
	stale := netnsID{dev: 4, ino: 4026531999}
	b, aardvarkDir, killed, _ := setupFakeDNSRuntime(t, 1002, nil, "7001", []string{"app_a_net"}, []fakeProcSpec{
		{pid: 7001, uid: 1002, comm: "aardvark-dns", ns: stale},
	})

	if err := b.CheckNetworkDNS(t.Context()); err == nil {
		t.Fatal("expected CheckNetworkDNS to detect orphaned aardvark-dns when rootless-netns is absent")
	}
	if err := b.HealNetworkDNS(t.Context()); err != nil {
		t.Fatalf("HealNetworkDNS failed: %v", err)
	}
	if !slices.Equal(*killed, []int{7001}) {
		t.Fatalf("expected [7001] killed, got %v", *killed)
	}
	if _, err := os.Stat(filepath.Join(aardvarkDir, "aardvark.pid")); !os.IsNotExist(err) {
		t.Fatal("expected aardvark.pid removed")
	}
	if _, err := os.Stat(filepath.Join(aardvarkDir, "app_a_net")); !os.IsNotExist(err) {
		t.Fatal("expected stale app_a_net removed when rootless-netns is absent")
	}
}

func TestHealNetworkDNS_DuplicateLivePIDs(t *testing.T) {
	t.Parallel()
	live := netnsID{dev: 4, ino: 4026532001}

	t.Run("kills extra PID when aardvark.pid is valid", func(t *testing.T) {
		t.Parallel()
		b, aardvarkDir, killed, _ := setupFakeDNSRuntime(t, 1002, &live, "8001", []string{"app_a_net"}, []fakeProcSpec{
			{pid: 8001, uid: 1002, comm: "aardvark-dns", ns: live},
			{pid: 8002, uid: 1002, comm: "aardvark-dns", ns: live},
		})
		if err := b.CheckNetworkDNS(t.Context()); err == nil {
			t.Fatal("expected CheckNetworkDNS to detect duplicate aardvark-dns")
		}
		if err := b.HealNetworkDNS(t.Context()); err != nil {
			t.Fatalf("HealNetworkDNS failed: %v", err)
		}
		if !slices.Equal(*killed, []int{8002}) {
			t.Fatalf("expected only duplicate [8002] killed, got %v", *killed)
		}
		if _, err := os.Stat(filepath.Join(aardvarkDir, "aardvark.pid")); err != nil {
			t.Fatalf("expected valid aardvark.pid preserved: %v", err)
		}
	})

	t.Run("does not kill when aardvark.pid is absent mid-startup", func(t *testing.T) {
		t.Parallel()
		b, _, killed, _ := setupFakeDNSRuntime(t, 1002, &live, "", nil, []fakeProcSpec{
			{pid: 8101, uid: 1002, comm: "aardvark-dns", ns: live},
			{pid: 8102, uid: 1002, comm: "aardvark-dns", ns: live},
		})
		if err := b.HealNetworkDNS(t.Context()); err != nil {
			t.Fatalf("HealNetworkDNS failed: %v", err)
		}
		if len(*killed) != 0 {
			t.Fatalf("expected 0 killed when aardvark.pid absent, got %v", *killed)
		}
	})
}

func TestResolveLiveRootlessNetNS_IgnoresUnmountedTmpfsStub(t *testing.T) {
	t.Parallel()
	tmpfsStub := netnsID{dev: 54, ino: 141617}
	b, _, _, nsMap := setupFakeDNSRuntime(t, 1002, &tmpfsStub, "9001", []string{"app_a_net"}, []fakeProcSpec{
		{pid: 9001, uid: 1002, comm: "aardvark-dns", ns: netnsID{dev: 4, ino: 4026532455}},
	})
	hostStubPath := filepath.Join(b.dnsOps.runtimeDir, "containers", "networks", "rootless-netns", "rootless-netns")
	nsMap[hostStubPath] = tmpfsStub

	if _, ok := resolveLiveRootlessNetNS(*b.dnsOps); ok {
		t.Fatal("expected unmounted tmpfs stub (matching host dev) to report hasLiveNetNS=false")
	}
}

type pauseHealFakeRunner struct {
	cmds      []Cmd
	unshareFn func() (Result, error)
	migrateFn func() (Result, error)
}

func (f *pauseHealFakeRunner) Run(_ context.Context, cmd Cmd) (Result, error) {
	f.cmds = append(f.cmds, cmd)
	if len(cmd.Args) >= 1 && cmd.Args[0] == "unshare" && f.unshareFn != nil {
		return f.unshareFn()
	}
	if len(cmd.Args) >= 2 && cmd.Args[0] == "system" && cmd.Args[1] == "migrate" && f.migrateFn != nil {
		return f.migrateFn()
	}
	return Result{}, nil
}

func TestHealPodmanPause(t *testing.T) {
	t.Parallel()

	t.Run("no-op when alive file absent", func(t *testing.T) {
		t.Parallel()
		runtimeDir := t.TempDir()
		runner := &pauseHealFakeRunner{}
		b := NewRootless(RootlessConfig{RuntimeUID: 1002, Runner: runner})
		b.dnsOps = &dnsHealOps{
			runtimeDir: runtimeDir,
			signalProc: func(int, syscall.Signal) error { return syscall.ESRCH },
			sleep:      func(time.Duration) {},
		}
		if err := b.HealNetworkDNS(t.Context()); err != nil {
			t.Fatalf("HealNetworkDNS failed: %v", err)
		}
		if len(runner.cmds) != 0 {
			t.Fatalf("expected 0 commands when alive file absent, got %d", len(runner.cmds))
		}
	})

	t.Run("no-op when pause.pid is alive", func(t *testing.T) {
		t.Parallel()
		runtimeDir := t.TempDir()
		tmpDir := filepath.Join(runtimeDir, "libpod", "tmp")
		if err := os.MkdirAll(tmpDir, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(tmpDir, "alive"), []byte("uuid\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(tmpDir, "pause.pid"), []byte("4242\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		runner := &pauseHealFakeRunner{}
		b := NewRootless(RootlessConfig{RuntimeUID: 1002, Runner: runner})
		b.dnsOps = &dnsHealOps{
			runtimeDir: runtimeDir,
			signalProc: func(pid int, sig syscall.Signal) error {
				if pid == 4242 && sig == 0 {
					return nil
				}
				return syscall.ESRCH
			},
			sleep: func(time.Duration) {},
		}
		if err := b.HealNetworkDNS(t.Context()); err != nil {
			t.Fatalf("HealNetworkDNS failed: %v", err)
		}
		if len(runner.cmds) != 0 {
			t.Fatalf("expected 0 commands when pause.pid is live, got %d", len(runner.cmds))
		}
	})

	t.Run("clears stale alive and pause.pid and re-probes when unshare reports invalid internal status", func(t *testing.T) {
		t.Parallel()
		runtimeDir := t.TempDir()
		tmpDir := filepath.Join(runtimeDir, "libpod", "tmp")
		if err := os.MkdirAll(tmpDir, 0o750); err != nil {
			t.Fatal(err)
		}
		alivePath := filepath.Join(tmpDir, "alive")
		pausePath := filepath.Join(tmpDir, "pause.pid")
		if err := os.WriteFile(alivePath, []byte("uuid\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(pausePath, []byte("9999\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		calls := 0
		runner := &pauseHealFakeRunner{
			unshareFn: func() (Result, error) {
				calls++
				if calls == 1 {
					return Result{
						Stderr: `level=error msg="invalid internal status, try resetting the pause process with \"podman system migrate\": could not find any running process: no such process"`,
					}, errors.New("exit status 1")
				}
				return Result{}, nil
			},
		}
		b := NewRootless(RootlessConfig{RuntimeUID: 1002, Runner: runner})
		b.dnsOps = &dnsHealOps{
			runtimeDir: runtimeDir,
			signalProc: func(int, syscall.Signal) error { return syscall.ESRCH },
			sleep:      func(time.Duration) {},
		}
		if err := b.HealNetworkDNS(t.Context()); err != nil {
			t.Fatalf("HealNetworkDNS failed: %v", err)
		}
		if _, err := os.Stat(alivePath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected stale alive file removed, stat err=%v", err)
		}
		if _, err := os.Stat(pausePath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected stale pause.pid removed, stat err=%v", err)
		}
		if len(runner.cmds) != 2 {
			t.Fatalf("expected 2 unshare probe commands, got %d: %+v", len(runner.cmds), runner.cmds)
		}
		for i, cmd := range runner.cmds {
			if !slices.Equal(cmd.Args, []string{"unshare", "true"}) || cmd.Dir != "/" {
				t.Fatalf("cmd[%d] = %+v, want [unshare true] in Dir=/", i, cmd)
			}
		}
	})

	t.Run("falls back to podman system migrate when re-probe still reports invalid internal status", func(t *testing.T) {
		t.Parallel()
		runtimeDir := t.TempDir()
		tmpDir := filepath.Join(runtimeDir, "libpod", "tmp")
		if err := os.MkdirAll(tmpDir, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(tmpDir, "alive"), []byte("uuid\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		runner := &pauseHealFakeRunner{
			unshareFn: func() (Result, error) {
				return Result{Stderr: `invalid internal status, try resetting the pause process with "podman system migrate"`}, errors.New("exit status 1")
			},
			migrateFn: func() (Result, error) {
				return Result{}, errors.New("migrate boom")
			},
		}
		b := NewRootless(RootlessConfig{RuntimeUID: 1002, Runner: runner})
		b.dnsOps = &dnsHealOps{
			runtimeDir: runtimeDir,
			signalProc: func(int, syscall.Signal) error { return syscall.ESRCH },
			sleep:      func(time.Duration) {},
		}
		err := b.HealNetworkDNS(t.Context())
		if err == nil || !strings.Contains(err.Error(), "migrate boom") {
			t.Fatalf("expected migrate fallback error, got %v", err)
		}
		if len(runner.cmds) != 3 || !slices.Equal(runner.cmds[2].Args, []string{"system", "migrate"}) {
			t.Fatalf("expected 2 unshare probes + [system migrate], got %+v", runner.cmds)
		}
	})

	t.Run("skips migrate when unshare succeeds despite dead pause.pid", func(t *testing.T) {
		t.Parallel()
		runtimeDir := t.TempDir()
		tmpDir := filepath.Join(runtimeDir, "libpod", "tmp")
		if err := os.MkdirAll(tmpDir, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(tmpDir, "alive"), []byte("uuid\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(tmpDir, "pause.pid"), []byte("9999\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		runner := &pauseHealFakeRunner{}
		b := NewRootless(RootlessConfig{RuntimeUID: 1002, Runner: runner})
		b.dnsOps = &dnsHealOps{
			runtimeDir: runtimeDir,
			signalProc: func(int, syscall.Signal) error { return syscall.ESRCH },
			sleep:      func(time.Duration) {},
		}
		if err := b.HealNetworkDNS(t.Context()); err != nil {
			t.Fatalf("HealNetworkDNS failed: %v", err)
		}
		if len(runner.cmds) != 1 || !slices.Equal(runner.cmds[0].Args, []string{"unshare", "true"}) {
			t.Fatalf("expected only [unshare true], got %+v", runner.cmds)
		}
	})
}

const sampleNetDevWithVeth = `Inter-|   Receive                                                |  Transmit
 face |bytes    packets errs drop fifo frame compressed multicast|bytes    packets errs drop fifo colls carrier compressed
    lo:       0       0    0    0    0     0          0         0        0       0    0    0    0     0       0          0
podman2:      0       0    0    0    0     0          0         0        0       0    0    0    0     0       0          0
 veth5:    1024      10    0    0    0     0          0         0     1024      10    0    0    0     0       0          0
`

const sampleNetDevNoVeth = `Inter-|   Receive                                                |  Transmit
 face |bytes    packets errs drop fifo frame compressed multicast|bytes    packets errs drop fifo colls carrier compressed
    lo:       0       0    0    0    0     0          0         0        0       0    0    0    0     0       0          0
podman2:      0       0    0    0    0     0          0         0        0       0    0    0    0     0       0          0
`

func TestHealNetworkDNS_PinnedOldVethsPreservedAndStaleNetPruned(t *testing.T) {
	t.Parallel()
	live := netnsID{dev: 4, ino: 4026532001}
	stale := netnsID{dev: 4, ino: 4026531999}
	b, aardvarkDir, killed, _ := setupFakeDNSRuntime(t, 1002, &live, "6101", nil, []fakeProcSpec{
		{pid: 6101, uid: 1002, comm: "aardvark-dns", ns: stale, netDev: sampleNetDevWithVeth},
		{pid: 6102, uid: 1002, comm: "aardvark-dns", ns: stale, netDev: sampleNetDevNoVeth},
	})
	if err := os.WriteFile(filepath.Join(aardvarkDir, "app_soak-a-v2_net"), []byte("10.89.0.1\nabc 10.89.0.2  web\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(aardvarkDir, "app_soak-a_net"), []byte("10.89.1.1\ndef 10.89.1.2  web\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var probedIno uint64
	b.dnsOps.liveNetNSIPs = func(_ context.Context, wantIno uint64) (map[netip.Addr]struct{}, bool) {
		probedIno = wantIno
		return map[netip.Addr]struct{}{
			netip.MustParseAddr("127.0.0.1"): {},
			netip.MustParseAddr("10.89.0.1"): {},
		}, true
	}

	if err := b.HealNetworkDNS(t.Context()); err != nil {
		t.Fatalf("HealNetworkDNS failed: %v", err)
	}
	if probedIno != live.ino {
		t.Fatalf("expected liveNetNSIPs probed with ino %d, got %d", live.ino, probedIno)
	}
	if !slices.Equal(*killed, []int{6102}) {
		t.Fatalf("expected only empty orphan [6102] killed (preserving pinned 6101), got %v", *killed)
	}
	if _, err := os.Stat(filepath.Join(aardvarkDir, "aardvark.pid")); !os.IsNotExist(err) {
		t.Fatal("expected stale aardvark.pid removed")
	}
	if _, err := os.Stat(filepath.Join(aardvarkDir, "app_soak-a_net")); !os.IsNotExist(err) {
		t.Fatal("expected stale app_soak-a_net (10.89.1.1 absent from liveNS) removed")
	}
	if _, err := os.Stat(filepath.Join(aardvarkDir, "app_soak-a-v2_net")); err != nil {
		t.Fatalf("expected live app_soak-a-v2_net (10.89.0.1 present in liveNS) preserved: %v", err)
	}
}

func TestHealNetworkDNS_PinnedOldVethsWithoutLiveNetNS(t *testing.T) {
	t.Parallel()
	stale := netnsID{dev: 4, ino: 4026531999}
	b, aardvarkDir, killed, _ := setupFakeDNSRuntime(t, 1002, nil, "6201", []string{"app_soak-a_net"}, []fakeProcSpec{
		{pid: 6201, uid: 1002, comm: "aardvark-dns", ns: stale, netDev: sampleNetDevWithVeth},
	})

	err := b.CheckNetworkDNS(t.Context())
	if !errors.Is(err, ErrNetworkDNSPinned) {
		t.Fatalf("expected ErrNetworkDNSPinned, got %v", err)
	}
	if err := b.HealNetworkDNS(t.Context()); err != nil {
		t.Fatalf("HealNetworkDNS failed: %v", err)
	}
	if len(*killed) != 0 {
		t.Fatalf("expected pinned PID 6201 preserved, got killed=%v", *killed)
	}
	if _, err := os.Stat(filepath.Join(aardvarkDir, "aardvark.pid")); !os.IsNotExist(err) {
		t.Fatal("expected aardvark.pid removed when rootless-netns is absent")
	}
	if _, err := os.Stat(filepath.Join(aardvarkDir, "app_soak-a_net")); !os.IsNotExist(err) {
		t.Fatal("expected stale app_soak-a_net removed when rootless-netns is absent")
	}
}

func TestHealNetworkDNS_PinnedOldWithHealthyLivePIDSkipsProbe(t *testing.T) {
	t.Parallel()
	live := netnsID{dev: 4, ino: 4026532001}
	stale := netnsID{dev: 4, ino: 4026531999}
	b, aardvarkDir, killed, _ := setupFakeDNSRuntime(t, 1002, &live, "6302", []string{"app_soak-b_net"}, []fakeProcSpec{
		{pid: 6301, uid: 1002, comm: "aardvark-dns", ns: stale, netDev: sampleNetDevWithVeth},
		{pid: 6302, uid: 1002, comm: "aardvark-dns", ns: live, netDev: sampleNetDevWithVeth},
	})

	probed := false
	b.dnsOps.liveNetNSIPs = func(_ context.Context, _ uint64) (map[netip.Addr]struct{}, bool) {
		probed = true
		return nil, false
	}

	if err := b.HealNetworkDNS(t.Context()); err != nil {
		t.Fatalf("HealNetworkDNS failed: %v", err)
	}
	if probed {
		t.Fatal("expected zero-subprocess fast path when healthy aardvark-dns already matches aardvark.pid")
	}
	if len(*killed) != 0 {
		t.Fatalf("expected 0 killed, got %v", *killed)
	}
	if _, err := os.Stat(filepath.Join(aardvarkDir, "aardvark.pid")); err != nil {
		t.Fatalf("expected valid aardvark.pid preserved: %v", err)
	}
	if _, err := os.Stat(filepath.Join(aardvarkDir, "app_soak-b_net")); err != nil {
		t.Fatalf("expected app_soak-b_net preserved: %v", err)
	}
}

func TestHealNetworkDNS_InvertedOrderAndFailSafe(t *testing.T) {
	t.Parallel()
	live := netnsID{dev: 4, ino: 4026532001}
	stale := netnsID{dev: 4, ino: 4026531999}

	t.Run("concurrent file written during liveNS probe is never deleted", func(t *testing.T) {
		t.Parallel()
		b, aardvarkDir, _, _ := setupFakeDNSRuntime(t, 1002, &live, "6401", nil, []fakeProcSpec{
			{pid: 6401, uid: 1002, comm: "aardvark-dns", ns: stale, netDev: sampleNetDevWithVeth},
		})
		if err := os.WriteFile(filepath.Join(aardvarkDir, "app_old_net"), []byte("10.89.1.1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		b.dnsOps.liveNetNSIPs = func(_ context.Context, _ uint64) (map[netip.Addr]struct{}, bool) {
			// Simulate concurrent container start writing a brand-new network file after snapshot.
			_ = os.WriteFile(filepath.Join(aardvarkDir, "app_new_net"), []byte("10.89.2.1\n"), 0o600)
			return map[netip.Addr]struct{}{
				netip.MustParseAddr("127.0.0.1"): {},
			}, true
		}

		if err := b.HealNetworkDNS(t.Context()); err != nil {
			t.Fatalf("HealNetworkDNS failed: %v", err)
		}
		if _, err := os.Stat(filepath.Join(aardvarkDir, "app_old_net")); !os.IsNotExist(err) {
			t.Fatal("expected pre-existing stale app_old_net removed")
		}
		if _, err := os.Stat(filepath.Join(aardvarkDir, "app_new_net")); err != nil {
			t.Fatalf("expected concurrently written app_new_net preserved: %v", err)
		}
	})

	t.Run("probe failure fails safe and preserves network files", func(t *testing.T) {
		t.Parallel()
		b, aardvarkDir, _, _ := setupFakeDNSRuntime(t, 1002, &live, "6501", nil, []fakeProcSpec{
			{pid: 6501, uid: 1002, comm: "aardvark-dns", ns: stale, netDev: sampleNetDevWithVeth},
		})
		if err := os.WriteFile(filepath.Join(aardvarkDir, "app_keep_net"), []byte("10.89.1.1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		b.dnsOps.liveNetNSIPs = func(_ context.Context, _ uint64) (map[netip.Addr]struct{}, bool) {
			return nil, false
		}

		if err := b.HealNetworkDNS(t.Context()); err != nil {
			t.Fatalf("HealNetworkDNS failed: %v", err)
		}
		if _, err := os.Stat(filepath.Join(aardvarkDir, "app_keep_net")); err != nil {
			t.Fatalf("expected app_keep_net preserved on probe failure: %v", err)
		}
	})
}

func TestParseLiveNetNSProbe(t *testing.T) {
	t.Parallel()
	const sampleProbe = `net:[4026532001]
---FIB---
Main:
  +-- 0.0.0.0/0 3 0 5
     +-- 10.89.0.0/24 2 0 2
        |-- 10.89.0.0
           /24 link UNICAST
Local:
  +-- 10.89.0.0/24 2 0 2
     |-- 10.89.0.0
        /32 link BROADCAST
     |-- 10.89.0.1
        /32 host LOCAL
     |-- 10.89.0.255
        /32 link BROADCAST
  |-- 127.0.0.1
     /32 host LOCAL
---INET6---
00000000000000000000000000000001 01 80 10 80       lo
fd000000000000000000000000000001 02 40 00 80  podman1
`

	addrs, ok := parseLiveNetNSProbe(sampleProbe, 4026532001)
	if !ok {
		t.Fatal("expected parseLiveNetNSProbe to succeed for matching inode")
	}
	for _, want := range []string{"10.89.0.1", "127.0.0.1", "::1", "fd00::1"} {
		if _, exists := addrs[netip.MustParseAddr(want)]; !exists {
			t.Fatalf("expected %s in parsed liveNS addrs, got %v", want, addrs)
		}
	}
	for _, reject := range []string{"10.89.0.0", "10.89.0.255"} {
		if _, exists := addrs[netip.MustParseAddr(reject)]; exists {
			t.Fatalf("unexpected non-LOCAL addr %s in parsed liveNS addrs", reject)
		}
	}

	if _, ok := parseLiveNetNSProbe(sampleProbe, 9999999999); ok {
		t.Fatal("expected parseLiveNetNSProbe to fail on inode mismatch")
	}
}

type displacedFakeRunner struct {
	cmds    []Cmd
	psOut   string
	inspOut string
}

func (f *displacedFakeRunner) Run(_ context.Context, cmd Cmd) (Result, error) {
	f.cmds = append(f.cmds, cmd)
	if len(cmd.Args) > 0 && cmd.Args[0] == "ps" {
		return Result{Stdout: f.psOut}, nil
	}
	if len(cmd.Args) > 0 && cmd.Args[0] == "inspect" {
		return Result{Stdout: f.inspOut}, nil
	}
	return Result{}, nil
}

func TestDisplacedAppUnits(t *testing.T) {
	t.Parallel()
	liveAt := time.Date(2026, 12, 1, 23, 9, 39, 962000000, time.UTC)
	live := netnsID{dev: 4, ino: 4026532001, ctime: liveAt}
	stale := netnsID{dev: 4, ino: 4026531999}

	t.Run("healthy fast path skips subprocesses", func(t *testing.T) {
		t.Parallel()
		b, _, _, _ := setupFakeDNSRuntime(t, 1002, &live, "5001", []string{"app_demo_net"}, []fakeProcSpec{
			{pid: 5001, uid: 1002, comm: "aardvark-dns", ns: live, netDev: sampleNetDevWithVeth},
		})
		runner := &displacedFakeRunner{}
		b.runner = runner
		units, err := b.DisplacedAppUnits(t.Context(), "demo")
		if err != nil {
			t.Fatalf("DisplacedAppUnits unexpected error: %v", err)
		}
		if len(units) != 0 || len(runner.cmds) != 0 {
			t.Fatalf("expected fast-path nil with 0 cmds, got units=%v cmds=%v", units, runner.cmds)
		}
	})

	t.Run("returns only containers started before liveNS ctime", func(t *testing.T) {
		t.Parallel()
		b, _, _, _ := setupFakeDNSRuntime(t, 1002, &live, "6101", []string{"app_demo_net"}, []fakeProcSpec{
			{pid: 6101, uid: 1002, comm: "aardvark-dns", ns: stale, netDev: sampleNetDevWithVeth},
		})
		runner := &displacedFakeRunner{
			psOut: "cid1\ncid2\ncid3\n",
			inspOut: strings.Join([]string{
				"systemd-app_demo_addon-cache\t2026-12-01T23:09:16.881460561Z",
				"systemd-app_demo_web-blue\t2026-12-01T23:09:40.004529125Z",
				"systemd-app_demo_worker-bg\t2026-12-01T23:09:17.000000000Z",
				"systemd-app_other_web-blue\t2026-12-01T23:09:10.000000000Z",
			}, "\n") + "\n",
		}
		b.runner = runner
		units, err := b.DisplacedAppUnits(t.Context(), "demo")
		if err != nil {
			t.Fatalf("DisplacedAppUnits failed: %v", err)
		}
		want := []string{"app_demo_addon-cache.service", "app_demo_worker-bg.service"}
		if !slices.Equal(units, want) {
			t.Fatalf("DisplacedAppUnits = %v, want %v", units, want)
		}
	})

	t.Run("without liveNS treats all running bridge containers of app as displaced", func(t *testing.T) {
		t.Parallel()
		b, _, _, _ := setupFakeDNSRuntime(t, 1002, nil, "6201", []string{"app_demo_net"}, []fakeProcSpec{
			{pid: 6201, uid: 1002, comm: "aardvark-dns", ns: stale, netDev: sampleNetDevWithVeth},
		})
		runner := &displacedFakeRunner{
			psOut:   "cid1\n",
			inspOut: "systemd-app_demo_addon-cache\t2026-12-01T23:09:16.881460561Z\n",
		}
		b.runner = runner
		units, err := b.DisplacedAppUnits(t.Context(), "demo")
		if err != nil {
			t.Fatalf("DisplacedAppUnits failed: %v", err)
		}
		want := []string{"app_demo_addon-cache.service"}
		if !slices.Equal(units, want) {
			t.Fatalf("DisplacedAppUnits = %v, want %v", units, want)
		}
	})

	t.Run("prefers live aardvark.pid ctime over drifted tmpfs parent dir ctime", func(t *testing.T) {
		t.Parallel()
		nsEpoch := netnsID{dev: 4, ino: 4026532001, ctime: time.Unix(0, 0)}
		b, aardvarkDir, _, nsMap := setupFakeDNSRuntime(t, 1002, &nsEpoch, "6352", []string{"app_demo_net"}, []fakeProcSpec{
			{pid: 6351, uid: 1002, comm: "aardvark-dns", ns: stale, netDev: sampleNetDevWithVeth},
			{pid: 6352, uid: 1002, comm: "aardvark-dns", ns: nsEpoch, netDev: sampleNetDevWithVeth},
		})
		// aardvark.pid written once at liveAt; rootless-netns/ dir drifted 5 minutes forward!
		nsMap[filepath.Join(aardvarkDir, "aardvark.pid")] = netnsID{dev: 54, ino: 888, ctime: liveAt}
		relDir := strings.TrimPrefix(filepath.Join(b.dnsOps.runtimeDir, "containers", "networks", "rootless-netns"), "/")
		nsMap[filepath.Join(b.dnsOps.procRoot, "4242", "root", relDir)] = netnsID{dev: 54, ino: 999, ctime: liveAt.Add(5 * time.Minute)}

		runner := &displacedFakeRunner{
			psOut: "cid1\ncid2\n",
			inspOut: strings.Join([]string{
				"systemd-app_demo_addon-cache\t2026-12-01T23:09:16.881460561Z",
				"systemd-app_demo_web-blue\t2026-12-01T23:09:40.004529125Z",
			}, "\n") + "\n",
		}
		b.runner = runner
		units, err := b.DisplacedAppUnits(t.Context(), "demo")
		if err != nil {
			t.Fatalf("DisplacedAppUnits failed: %v", err)
		}
		// Only addon-cache (before liveAt) is displaced; web-blue (after liveAt, before drifted dir ctime) is NOT.
		want := []string{"app_demo_addon-cache.service"}
		if !slices.Equal(units, want) {
			t.Fatalf("DisplacedAppUnits = %v, want %v", units, want)
		}
	})

	t.Run("falls back to tmpfs parent dir ctime when nsfs ctime is unix epoch", func(t *testing.T) {
		t.Parallel()
		nsEpoch := netnsID{dev: 4, ino: 4026532001, ctime: time.Unix(0, 0)}
		b, _, _, nsMap := setupFakeDNSRuntime(t, 1002, &nsEpoch, "6301", []string{"app_demo_net"}, []fakeProcSpec{
			{pid: 6301, uid: 1002, comm: "aardvark-dns", ns: stale, netDev: sampleNetDevWithVeth},
		})
		relDir := strings.TrimPrefix(filepath.Join(b.dnsOps.runtimeDir, "containers", "networks", "rootless-netns"), "/")
		nsMap[filepath.Join(b.dnsOps.procRoot, "4242", "root", relDir)] = netnsID{dev: 54, ino: 999, ctime: liveAt}

		runner := &displacedFakeRunner{
			psOut: "cid1\ncid2\n",
			inspOut: strings.Join([]string{
				"systemd-app_demo_addon-cache\t2026-12-01T23:09:16.881460561Z",
				"systemd-app_demo_web-blue\t2026-12-01T23:09:40.004529125Z",
			}, "\n") + "\n",
		}
		b.runner = runner
		units, err := b.DisplacedAppUnits(t.Context(), "demo")
		if err != nil {
			t.Fatalf("DisplacedAppUnits failed: %v", err)
		}
		want := []string{"app_demo_addon-cache.service"}
		if !slices.Equal(units, want) {
			t.Fatalf("DisplacedAppUnits = %v, want %v", units, want)
		}
	})

	t.Run("returns nil safely when both nsfs and parent dir have epoch ctime", func(t *testing.T) {
		t.Parallel()
		nsEpoch := netnsID{dev: 4, ino: 4026532001, ctime: time.Unix(0, 0)}
		b, _, _, _ := setupFakeDNSRuntime(t, 1002, &nsEpoch, "6401", []string{"app_demo_net"}, []fakeProcSpec{
			{pid: 6401, uid: 1002, comm: "aardvark-dns", ns: stale, netDev: sampleNetDevWithVeth},
		})
		runner := &displacedFakeRunner{psOut: "cid1\n"}
		b.runner = runner
		units, err := b.DisplacedAppUnits(t.Context(), "demo")
		if err != nil {
			t.Fatalf("DisplacedAppUnits unexpected error: %v", err)
		}
		if len(units) != 0 || len(runner.cmds) != 0 {
			t.Fatalf("expected safe nil with 0 cmds on epoch ctime, got units=%v cmds=%v", units, runner.cmds)
		}
	})
}

func TestHealNetworkDNS_RetriesStaleNetPruneAfterPriorProbeFailure(t *testing.T) {
	t.Parallel()
	live := netnsID{dev: 4, ino: 4026532001}
	// Simulate state after a prior HealNetworkDNS removed aardvark.pid and reaped orphans,
	// but failed to probe liveNS IPs — leaving a stale network file with 0 live aardvark-dns PIDs.
	b, aardvarkDir, _, _ := setupFakeDNSRuntime(t, 1002, &live, "", nil, nil)
	if err := os.WriteFile(filepath.Join(aardvarkDir, "app_stale_net"), []byte("10.89.1.1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	b.dnsOps.liveNetNSIPs = func(_ context.Context, _ uint64) (map[netip.Addr]struct{}, bool) {
		return map[netip.Addr]struct{}{netip.MustParseAddr("127.0.0.1"): {}}, true
	}

	if err := b.HealNetworkDNS(t.Context()); err != nil {
		t.Fatalf("HealNetworkDNS failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(aardvarkDir, "app_stale_net")); !os.IsNotExist(err) {
		t.Fatal("expected leftover stale app_stale_net removed on retry when 0 live aardvark-dns PIDs exist")
	}
}

func TestNetNSRejoinStatus(t *testing.T) {
	t.Parallel()
	live := netnsID{dev: 4, ino: 4026532001, ctime: time.Now()}

	bNoLive, _, _, _ := setupFakeDNSRuntime(t, 1002, nil, "", nil, nil)
	if st := bNoLive.NetNSRejoinStatus(); st.Live || st.RefCount != 0 || st.Inode != 0 {
		t.Fatalf("without live netns: got %+v, want zero NetNSStatus", st)
	}

	bLive, _, _, _ := setupFakeDNSRuntime(t, 1002, &live, "5001", nil, nil)
	refPath := filepath.Join(bLive.dnsOps.runtimeDir, "containers", "networks", "rootless-netns", "ref-count")
	if err := os.MkdirAll(filepath.Dir(refPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(refPath, []byte("3\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if st := bLive.NetNSRejoinStatus(); !st.Live || st.RefCount != 3 || st.Inode != live.ino {
		t.Fatalf("with live netns + ref-count=3: got %+v, want {Live:true RefCount:3 Inode:%d}", st, live.ino)
	}
}

func TestHealNetworkDNS_ConcurrentNetNSCreationPreservesNewFiles(t *testing.T) {
	t.Parallel()
	live := netnsID{dev: 4, ino: 4026532099}
	// Start with liveNS=nil (unmounted), pause.pid present, and a freshly spawned
	// aardvark-dns (pid 7101) in liveNS whose netns mount appears right after the
	// initial inspectNetworkDNS call (simulating concurrent podman/netavark startup).
	b, aardvarkDir, killed, nsMap := setupFakeDNSRuntime(t, 1002, nil, "7101", []string{"app_soak-sc-10_net"}, []fakeProcSpec{
		{pid: 7101, uid: 1002, comm: "aardvark-dns", ns: live},
	})
	pausePIDPath := filepath.Join(b.dnsOps.runtimeDir, "libpod", "tmp", "pause.pid")
	if err := os.MkdirAll(filepath.Dir(pausePIDPath), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pausePIDPath, []byte("4242\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	relNetNS := strings.TrimPrefix(filepath.Join(b.dnsOps.runtimeDir, "containers", "networks", "rootless-netns", "rootless-netns"), "/")
	liveNSPath := filepath.Join(b.dnsOps.procRoot, "4242", "root", relNetNS)

	origStat := b.dnsOps.statNetNS
	var rootlessLookups int
	b.dnsOps.statNetNS = func(path string) (netnsID, error) {
		if path == liveNSPath {
			rootlessLookups++
			if rootlessLookups == 1 {
				// First lookup during inspectNetworkDNS observes !hasLiveNetNS.
				return netnsID{}, os.ErrNotExist
			}
			// Subsequent lookups observe the newly mounted rootless-netns.
			return live, nil
		}
		return origStat(path)
	}
	_ = nsMap

	if err := b.HealNetworkDNS(t.Context()); err != nil {
		t.Fatalf("HealNetworkDNS failed: %v", err)
	}
	if len(*killed) != 0 {
		t.Fatalf("expected newly spawned aardvark-dns in liveNS not to be killed, got killed=%v", *killed)
	}
	if _, err := os.Stat(filepath.Join(aardvarkDir, "aardvark.pid")); err != nil {
		t.Fatalf("expected aardvark.pid preserved when rootless-netns appeared concurrently: %v", err)
	}
	if _, err := os.Stat(filepath.Join(aardvarkDir, "app_soak-sc-10_net")); err != nil {
		t.Fatalf("expected app_soak-sc-10_net preserved when rootless-netns appeared concurrently: %v", err)
	}
}

func TestHealNetworkDNS_ConcurrentAardvarkPIDReplacementPreservesPIDFile(t *testing.T) {
	t.Parallel()
	live := netnsID{dev: 4, ino: 4026532001}
	stale := netnsID{dev: 4, ino: 4026531999}
	b, aardvarkDir, killed, nsMap := setupFakeDNSRuntime(t, 1002, &live, "6001", []string{"app_soak-sc-10_net"}, []fakeProcSpec{
		{pid: 6001, uid: 1002, comm: "aardvark-dns", ns: stale},
	})

	// Simulate a concurrent netavark spawning a new live aardvark-dns (pid 6009)
	// and updating aardvark.pid while HealNetworkDNS is terminating orphan 6001.
	origSignal := b.dnsOps.signalProc
	b.dnsOps.signalProc = func(pid int, sig syscall.Signal) error {
		if pid == 6001 && sig == syscall.SIGTERM {
			nsMap[filepath.Join(b.dnsOps.procRoot, "6009", "ns", "net")] = live
			if err := os.WriteFile(filepath.Join(aardvarkDir, "aardvark.pid"), []byte("6009\n"), 0o600); err != nil {
				t.Errorf("write replacement aardvark.pid: %v", err)
			}
		}
		return origSignal(pid, sig)
	}
	probeCalled := false
	b.dnsOps.liveNetNSIPs = func(_ context.Context, _ uint64) (map[netip.Addr]struct{}, bool) {
		probeCalled = true
		return nil, false
	}

	if err := b.HealNetworkDNS(t.Context()); err != nil {
		t.Fatalf("HealNetworkDNS failed: %v", err)
	}
	if !slices.Equal(*killed, []int{6001}) {
		t.Fatalf("expected stale orphan [6001] killed, got %v", *killed)
	}
	raw, err := os.ReadFile(filepath.Join(aardvarkDir, "aardvark.pid"))
	if err != nil {
		t.Fatalf("expected live replacement aardvark.pid preserved: %v", err)
	}
	if strings.TrimSpace(string(raw)) != "6009" {
		t.Fatalf("aardvark.pid = %q, want 6009", strings.TrimSpace(string(raw)))
	}
	if probeCalled {
		t.Fatal("expected fast path without liveNetNSIPs probe once live replacement aardvark.pid was confirmed")
	}
}
