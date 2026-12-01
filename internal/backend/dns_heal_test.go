package backend

import (
	"fmt"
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
	pid  int
	uid  int
	comm string
	ns   netnsID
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
