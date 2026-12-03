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

	// Wrong-chain fixture must fail semantic check BEFORE writing policy file or invoking nft.
	prevBytes, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	runner.cmds = nil
	wrongChain := `table inet sublet_egress {
  chain decoy {
    type filter hook output priority 0; policy accept;
    meta skuid != { 1005, 1004 } accept
    ip daddr 127.0.0.0/8 accept
    ip6 daddr ::1 accept
    ip daddr { 10.0.0.0/8, 172.16.0.0/12, 192.168.0.0/16, 169.254.0.0/16, 100.64.0.0/10 } counter reject
    ip6 daddr { fc00::/7, fe80::/10 } counter reject
  }
}`
	if err := hostsync.SyncNFTables(t.Context(), hostsync.NFTablesSyncOptions{
		Path:         path,
		WriteOnly:    false,
		Runner:       runner,
		LookupUID:    lookup,
		LookNFT:      func() string { return "/usr/sbin/nft" },
		RenderPolicy: func(_, _ uint32) string { return wrongChain },
	}); err == nil {
		t.Fatal("expected SyncNFTables to reject wrong-chain policy before write/apply")
	}
	if len(runner.cmds) != 0 {
		t.Fatalf("expected zero nft invocations on semantic rejection, got %+v", runner.cmds)
	}
	afterBytes, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(afterBytes) != string(prevBytes) {
		t.Fatalf("previous policy file was modified despite pre-write semantic rejection")
	}

	// Early accept bypass (`oifname "lo" accept` before rejects) must be rejected.
	earlyBypass := strings.Replace(
		hostsync.RenderNFTablesPolicy(1005, 1004),
		"ip daddr 127.0.0.0/8 accept",
		"oifname \"lo\" accept\n    ip daddr 127.0.0.0/8 accept",
		1,
	)
	if err := hostsync.VerifyPolicyText(earlyBypass, 1005, 1004, true); err == nil || !strings.Contains(err.Error(), "disallowed accept") {
		t.Fatalf("expected early accept bypass to be rejected, got: %v", err)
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
func TestVerifyPolicyTextRenderedLiveReorderedAndInvalid(t *testing.T) {
	rendered := hostsync.RenderNFTablesPolicy(1002, 1001)
	if err := hostsync.VerifyPolicyText(rendered, 1002, 1001, true); err != nil {
		t.Fatalf("rendered policy failed VerifyPolicyText: %v", err)
	}

	// Real Debian 13 `nft -n list table inet sublet_egress` output with sorted sets & numeric icmp codes.
	liveOutput := `table inet sublet_egress {
	chain output {
		type filter hook output priority 0; policy accept;
		meta skuid != { 1001, 1002 } accept
		ip daddr 127.0.0.0/8 accept
		ip6 daddr ::1 accept
		udp dport 53 accept
		tcp dport 53 accept
		ip daddr { 10.0.0.0/8, 100.64.0.0/10, 169.254.0.0/16, 172.16.0.0/12, 192.168.0.0/16 } limit rate 5/minute burst 5 packets log prefix "sublet-egress-drop: "
		ip daddr { 10.0.0.0/8, 100.64.0.0/10, 169.254.0.0/16, 172.16.0.0/12, 192.168.0.0/16 } counter packets 30 bytes 2044 reject with icmp 13
		ip6 daddr { fc00::/7, fe80::/10 } limit rate 5/minute burst 5 packets log prefix "sublet-egress-drop: "
		ip6 daddr { fc00::/7, fe80::/10 } counter packets 0 bytes 0 reject with icmpv6 1
	}
}`
	if err := hostsync.VerifyPolicyText(liveOutput, 1002, 1001, true); err != nil {
		t.Fatalf("live nft -n output failed VerifyPolicyText: %v", err)
	}

	// Shrunken firewall missing 100.64.0.0/10 MUST fail.
	shrunken := strings.ReplaceAll(liveOutput, "100.64.0.0/10, ", "")
	if err := hostsync.VerifyPolicyText(shrunken, 1002, 1001, true); err == nil || !strings.Contains(err.Error(), "100.64.0.0/10") {
		t.Fatalf("expected missing 100.64.0.0/10 error, got: %v", err)
	}

	// Missing IPv6 reject MUST fail.
	noV6 := strings.ReplaceAll(liveOutput, "ip6 daddr { fc00::/7, fe80::/10 } counter packets 0 bytes 0 reject with icmpv6 1", "")
	if err := hostsync.VerifyPolicyText(noV6, 1002, 1001, true); err == nil {
		t.Fatal("expected error when IPv6 reject rule is missing")
	}

	// Combining limit and reject on one rule MUST fail.
	failOpen := strings.Replace(liveOutput, "counter packets 30 bytes 2044 reject", "limit rate 5/minute counter packets 30 bytes 2044 reject", 1)
	if err := hostsync.VerifyPolicyText(failOpen, 1002, 1001, true); err == nil || !strings.Contains(err.Error(), "limit") {
		t.Fatalf("expected limit+reject failure, got: %v", err)
	}

	// Wrong UIDs when requireUIDs=true MUST fail.
	if err := hostsync.VerifyPolicyText(liveOutput, 1002, 9999, true); err == nil {
		t.Fatal("expected UID mismatch failure")
	}
}
