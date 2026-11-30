package hostsync_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/hostsync"
)

type recordingRunner struct {
	cmds []backend.Cmd
}

func (r *recordingRunner) Run(_ context.Context, cmd backend.Cmd) (backend.Result, error) {
	r.cmds = append(r.cmds, cmd)
	return backend.Result{}, nil
}

func TestRenderNFTablesPolicySeparatesLimitLogFromReject(t *testing.T) {
	policy := hostsync.RenderNFTablesPolicy(1001, 1002)
	if !strings.Contains(policy, "meta skuid != { 1001, 1002 } accept") {
		t.Fatalf("missing expected skuid set:\n%s", policy)
	}

	logRules := 0
	rejectRules := 0
	for line := range strings.SplitSeq(policy, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if strings.Contains(trimmed, "limit ") && strings.Contains(trimmed, "reject") {
			t.Fatalf("SECURITY VIOLATION: nftables rule combines limit and reject on one line: %s", trimmed)
		}
		if strings.Contains(trimmed, `log prefix "sublet-egress-drop: "`) {
			logRules++
		}
		if strings.Contains(trimmed, "counter reject with icmp") {
			rejectRules++
		}
	}
	if logRules != 2 || rejectRules != 2 {
		t.Fatalf("expected 2 log rules and 2 counter reject rules (IPv4+IPv6), got log=%d reject=%d", logRules, rejectRules)
	}
}

func TestSyncNFTablesWriteOnlyAndApply(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sublet-egress.nft")
	runner := &recordingRunner{}
	lookup := func(u string) (uint32, error) {
		if u == "sublet-runtime" {
			return 1005, nil
		}
		return 1004, nil
	}

	if err := hostsync.SyncNFTables(t.Context(), hostsync.NFTablesSyncOptions{
		Path:      path,
		WriteOnly: true,
		Runner:    runner,
		LookupUID: lookup,
		LookNFT:   func() string { return "/usr/sbin/nft" },
	}); err != nil {
		t.Fatalf("SyncNFTables WriteOnly: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "meta skuid != { 1005, 1004 } accept") {
		t.Fatalf("unexpected written policy:\n%s", string(raw))
	}
	if len(runner.cmds) != 1 || strings.Join(runner.cmds[0].Args, " ") != "-c -f "+path {
		t.Fatalf("expected only syntax check in WriteOnly mode, got %+v", runner.cmds)
	}

	runner.cmds = nil
	if err := hostsync.SyncNFTables(t.Context(), hostsync.NFTablesSyncOptions{
		Path:      path,
		WriteOnly: false,
		Runner:    runner,
		LookupUID: lookup,
		LookNFT:   func() string { return "/usr/sbin/nft" },
	}); err != nil {
		t.Fatalf("SyncNFTables Apply: %v", err)
	}
	if len(runner.cmds) != 2 || strings.Join(runner.cmds[1].Args, " ") != "-f "+path {
		t.Fatalf("expected syntax check + apply, got %+v", runner.cmds)
	}
}

func TestParseLiveRejectCounters(t *testing.T) {
	sample := `table inet sublet_egress {
  chain output {
    ip daddr { 10.0.0.0/8 } counter packets 7 bytes 420 reject with icmp type admin-prohibited
    ip6 daddr { fc00::/7 } counter packets 2 bytes 160 reject with icmpv6 type admin-prohibited
  }
}`
	pkts, b, ok := hostsync.ParseLiveRejectCounters(sample)
	if !ok || pkts != 9 || b != 580 {
		t.Fatalf("ParseLiveRejectCounters = (%d, %d, %v), want (9, 580, true)", pkts, b, ok)
	}
}
