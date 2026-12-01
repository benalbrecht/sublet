package hostsync

import (
	"cmp"
	"context"
	"fmt"
	"net/netip"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/benalbrecht/sublet/internal/atomicfile"
	"github.com/benalbrecht/sublet/internal/backend"
)

const (
	// DefaultNFTablesPath is the host path where Sublet writes its egress nftables policy.
	DefaultNFTablesPath = "/etc/nftables.d/sublet-egress.nft"
	// DefaultRuntimeUser is the unprivileged Podman runtime account name.
	DefaultRuntimeUser = "sublet-runtime"
	// DefaultBuilderUser is the unprivileged Podman builder account name.
	DefaultBuilderUser = "sublet-builder"
)

// DeniedIPv4CIDRs is the canonical list of private, link-local, metadata, and CGNAT IPv4 ranges
// blocked for sublet-runtime and sublet-builder egress traffic.
var DeniedIPv4CIDRs = []string{
	"10.0.0.0/8",
	"172.16.0.0/12",
	"192.168.0.0/16",
	"169.254.0.0/16",
	"100.64.0.0/10",
}

// DeniedIPv6CIDRs is the canonical list of ULA and link-local IPv6 ranges
// blocked for sublet-runtime and sublet-builder egress traffic.
var DeniedIPv6CIDRs = []string{
	"fc00::/7",
	"fe80::/10",
}

// RenderNFTablesPolicy renders the canonical host nftables egress isolation policy
// for the given runtime and builder numeric UIDs.
//
// Security invariant: rate-limited `log` statements MUST stay on separate rules from
// unconditional `counter reject` rules. Combining `limit` and `reject` in one rule
// causes packets beyond the rate limit to stop matching and fall through to `policy accept`.
func RenderNFTablesPolicy(runtimeUID, builderUID uint32) string {
	v4Set := strings.Join(DeniedIPv4CIDRs, ", ")
	v6Set := strings.Join(DeniedIPv6CIDRs, ", ")
	return fmt.Sprintf(`add table inet sublet_egress
flush table inet sublet_egress

table inet sublet_egress {
  chain output {
    type filter hook output priority 0; policy accept;

    meta skuid != { %d, %d } accept

    # Allow strictly loopback addresses (NOT oifname "lo", because rootless pasta
    # routes 169.254.1.2 to the host LAN IP via lo).
    ip daddr 127.0.0.0/8 accept
    ip6 daddr ::1 accept

    # Allow DNS egress (udp/tcp 53) so host resolver changes via DHCP/VPC never break lookups.
    udp dport 53 accept
    tcp dport 53 accept

    # Log blocked egress attempts (rate-limited, strictly separate from unconditional reject).
    ip daddr { %s } limit rate 5/minute burst 5 packets log prefix "sublet-egress-drop: "
    ip daddr { %s } counter reject with icmp type admin-prohibited
    ip6 daddr { %s } limit rate 5/minute burst 5 packets log prefix "sublet-egress-drop: "
    ip6 daddr { %s } counter reject with icmpv6 type admin-prohibited
  }
}
`, runtimeUID, builderUID, v4Set, v4Set, v6Set, v6Set)
}

// NFTablesSyncOptions configures SyncNFTables.
type NFTablesSyncOptions struct {
	Path        string
	RuntimeUser string
	BuilderUser string
	WriteOnly   bool
	Runner      backend.Runner
	LookupUID   func(username string) (uint32, error)
	LookNFT     func() string
}

// SyncNFTables resolves the current numeric UIDs of sublet-runtime and sublet-builder,
// atomically writes the rendered nftables policy file, validates syntax with `nft -c -f`,
// and applies it live with `nft -f` unless WriteOnly is set.
func SyncNFTables(ctx context.Context, opts NFTablesSyncOptions) error {
	path := cmp.Or(opts.Path, DefaultNFTablesPath)
	rtUser := cmp.Or(opts.RuntimeUser, DefaultRuntimeUser)
	bldUser := cmp.Or(opts.BuilderUser, DefaultBuilderUser)
	lookup := opts.LookupUID
	if lookup == nil {
		lookup = defaultLookupUID
	}
	runner := opts.Runner
	if runner == nil {
		runner = backend.ExecRunner{}
	}
	lookNFT := opts.LookNFT
	if lookNFT == nil {
		lookNFT = defaultLookNFT
	}

	rtUID, err := lookup(rtUser)
	if err != nil {
		return fmt.Errorf("lookup uid for %q: %w", rtUser, err)
	}
	bldUID, err := lookup(bldUser)
	if err != nil {
		return fmt.Errorf("lookup uid for %q: %w", bldUser, err)
	}

	policy := RenderNFTablesPolicy(rtUID, bldUID)
	if err := writePolicyFile(path, []byte(policy)); err != nil {
		return err
	}

	nftBin := lookNFT()
	if nftBin == "" {
		if opts.WriteOnly {
			return nil
		}
		return fmt.Errorf("nft binary not found in PATH or /usr/sbin/nft")
	}

	if _, err := runner.Run(ctx, backend.Cmd{
		Name: nftBin,
		Args: []string{"-c", "-f", path},
	}); err != nil {
		return fmt.Errorf("validate nftables policy %s: %w", path, err)
	}
	if opts.WriteOnly {
		return nil
	}
	if _, err := runner.Run(ctx, backend.Cmd{
		Name: nftBin,
		Args: []string{"-f", path},
	}); err != nil {
		return fmt.Errorf("apply nftables policy %s: %w", path, err)
	}
	return nil
}

func writePolicyFile(path string, data []byte) error {
	dir := filepath.Dir(path)
	name := filepath.Base(path)
	//nolint:gosec // G301: /etc/nftables.d requires 0755 traverse for unprivileged sublet doctor checks
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("mkdir %s: %w", dir, err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return fmt.Errorf("open %s: %w", dir, err)
	}
	defer func() { _ = root.Close() }()
	if err := atomicfile.Write(root, name, data, 0o644); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	return nil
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

func defaultLookNFT() string {
	if p, err := exec.LookPath("nft"); err == nil {
		return p
	}
	if fi, err := os.Stat("/usr/sbin/nft"); err == nil && !fi.IsDir() {
		return "/usr/sbin/nft"
	}
	return ""
}

// ParseLiveRejectCounters extracts packet counts from `nft list table inet sublet_egress`
// output for counter+reject rules (IPv4 + IPv6 combined).
func ParseLiveRejectCounters(nftOutput string) (packets uint64, bytes uint64, found bool) {
	for line := range strings.SplitSeq(nftOutput, "\n") {
		if !strings.Contains(line, "reject") || !strings.Contains(line, "counter packets ") {
			continue
		}
		_, after, ok := strings.Cut(line, "counter packets ")
		if !ok {
			continue
		}
		fields := strings.Fields(after)
		if len(fields) < 3 || fields[1] != "bytes" {
			continue
		}
		p, err1 := strconv.ParseUint(fields[0], 10, 64)
		b, err2 := strconv.ParseUint(fields[2], 10, 64)
		if err1 == nil && err2 == nil {
			packets += p
			bytes += b
			found = true
		}
	}
	return packets, bytes, found
}

type nftPolicyScan struct {
	hasTable    bool
	hasChain    bool
	hasSKUID    bool
	skuidMatch  bool
	hasLoopV4   bool
	hasLoopV6   bool
	hasRejectV4 bool
	hasRejectV6 bool
	foundV4     map[netip.Prefix]bool
	foundV6     map[netip.Prefix]bool
}

func (s *nftPolicyScan) recordStmt(stmt string, rtUID, bldUID uint32) error {
	tokens := strings.Fields(stmt)
	if len(tokens) == 0 {
		return nil
	}
	if strings.HasPrefix(stmt, "table inet sublet_egress") {
		s.hasTable = true
	}
	if strings.HasPrefix(stmt, "chain output") {
		s.hasChain = true
	}
	if hasToken(tokens, "reject") && hasToken(tokens, "limit") {
		return fmt.Errorf("nftables rule combines limit and reject (fail-open risk): %s", stmt)
	}
	if strings.HasPrefix(stmt, "meta skuid !=") && hasToken(tokens, "accept") {
		if uids, ok := parseNFTUIDSet(stmt); ok && len(uids) > 0 {
			s.hasSKUID = true
			if uids[rtUID] && uids[bldUID] {
				s.skuidMatch = true
			}
		}
	}
	if stmt == "ip daddr 127.0.0.0/8 accept" {
		s.hasLoopV4 = true
	}
	if stmt == "ip6 daddr ::1 accept" {
		s.hasLoopV6 = true
	}
	return s.recordRejectStmt(stmt, tokens)
}

func (s *nftPolicyScan) recordRejectStmt(stmt string, tokens []string) error {
	if !isUnconditionalCounterReject(tokens) {
		return nil
	}
	if strings.HasPrefix(stmt, "ip daddr {") {
		prefixes, err := parseNFTPrefixSet(stmt)
		if err != nil {
			return fmt.Errorf("invalid IPv4 reject rule %q: %w", stmt, err)
		}
		s.hasRejectV4 = true
		for p := range prefixes {
			s.foundV4[p] = true
		}
	}
	if strings.HasPrefix(stmt, "ip6 daddr {") {
		prefixes, err := parseNFTPrefixSet(stmt)
		if err != nil {
			return fmt.Errorf("invalid IPv6 reject rule %q: %w", stmt, err)
		}
		s.hasRejectV6 = true
		for p := range prefixes {
			s.foundV6[p] = true
		}
	}
	return nil
}

func (s *nftPolicyScan) validate(rtUID, bldUID uint32, requireUIDs bool) error {
	if !s.hasTable || !s.hasChain {
		return fmt.Errorf("missing table inet sublet_egress / chain output declaration")
	}
	if !s.hasSKUID {
		return fmt.Errorf("missing meta skuid != { ... } accept rule")
	}
	if requireUIDs && !s.skuidMatch {
		return fmt.Errorf("meta skuid set does not cover runtime UID %d and builder UID %d", rtUID, bldUID)
	}
	if !s.hasLoopV4 || !s.hasLoopV6 {
		return fmt.Errorf("missing required loopback accept rules (127.0.0.0/8 and ::1)")
	}
	if !s.hasRejectV4 {
		return fmt.Errorf("missing unconditional IPv4 counter reject rule")
	}
	if missing := missingPrefixes(DeniedIPv4CIDRs, s.foundV4); len(missing) > 0 {
		return fmt.Errorf("IPv4 reject rule missing required CIDRs: %s", strings.Join(missing, ", "))
	}
	if !s.hasRejectV6 {
		return fmt.Errorf("missing unconditional IPv6 counter reject rule")
	}
	if missing := missingPrefixes(DeniedIPv6CIDRs, s.foundV6); len(missing) > 0 {
		return fmt.Errorf("IPv6 reject rule missing required CIDRs: %s", strings.Join(missing, ", "))
	}
	return nil
}

// VerifyPolicyText structurally validates either a rendered sublet-egress.nft file or live
// `nft -n list table inet sublet_egress` output against Sublet's egress security invariants:
//   - table inet sublet_egress and chain output exist
//   - meta skuid != { rtUID, bldUID } accept guard is present (order-independent)
//   - loopback accept rules (127.0.0.0/8 and ::1) are present
//   - NO reject rule ever carries a `limit` qualifier (fail-open prevention)
//   - unconditional IPv4 and IPv6 counter reject rules cover all DeniedIPv4CIDRs and DeniedIPv6CIDRs
//     (order-independent, accepting both `counter reject` and `counter packets N bytes M reject`)
func VerifyPolicyText(text string, rtUID, bldUID uint32, requireUIDs bool) error {
	scan := nftPolicyScan{
		foundV4: make(map[netip.Prefix]bool),
		foundV6: make(map[netip.Prefix]bool),
	}
	for _, stmt := range splitNFTStatements(text) {
		if err := scan.recordStmt(stmt, rtUID, bldUID); err != nil {
			return err
		}
	}
	return scan.validate(rtUID, bldUID, requireUIDs)
}

func splitNFTStatements(raw string) []string {
	var stmts []string
	for line := range strings.SplitSeq(raw, "\n") {
		code, _, _ := strings.Cut(line, "#")
		// Split semicolon-separated statements on one line while preserving braces in sets.
		for part := range strings.SplitSeq(code, ";") {
			s := strings.TrimSpace(part)
			if s == "" || s == "}" {
				continue
			}
			stmts = append(stmts, s)
		}
	}
	return stmts
}

func hasToken(tokens []string, want string) bool {
	return slices.Contains(tokens, want)
}

// isUnconditionalCounterReject accepts `counter reject ...` and `counter packets <N> bytes <M> reject ...`
// while rejecting any rule containing `limit`.
func isUnconditionalCounterReject(tokens []string) bool {
	if hasToken(tokens, "limit") {
		return false
	}
	for i := range len(tokens) {
		if tokens[i] != "counter" {
			continue
		}
		if i+1 < len(tokens) && tokens[i+1] == "reject" {
			return true
		}
		if i+5 < len(tokens) && tokens[i+1] == "packets" && tokens[i+3] == "bytes" && tokens[i+5] == "reject" {
			if _, err1 := strconv.ParseUint(tokens[i+2], 10, 64); err1 == nil {
				if _, err2 := strconv.ParseUint(tokens[i+4], 10, 64); err2 == nil {
					return true
				}
			}
		}
	}
	return false
}

func parseNFTUIDSet(stmt string) (map[uint32]bool, bool) {
	uids := make(map[uint32]bool)
	if start := strings.IndexByte(stmt, '{'); start >= 0 {
		end := strings.IndexByte(stmt[start+1:], '}')
		if end < 0 {
			return nil, false
		}
		inner := stmt[start+1 : start+1+end]
		for item := range strings.SplitSeq(inner, ",") {
			s := strings.TrimSpace(item)
			if s == "" {
				continue
			}
			id, err := strconv.ParseUint(s, 10, 32)
			if err != nil {
				return nil, false
			}
			uids[uint32(id)] = true
		}
		return uids, len(uids) > 0
	}
	// Single UID form: `meta skuid != 1001 accept`
	rest, ok := strings.CutPrefix(stmt, "meta skuid !=")
	if !ok {
		return nil, false
	}
	fields := strings.Fields(rest)
	if len(fields) == 0 {
		return nil, false
	}
	id, err := strconv.ParseUint(fields[0], 10, 32)
	if err != nil {
		return nil, false
	}
	uids[uint32(id)] = true
	return uids, true
}

func parseNFTPrefixSet(stmt string) (map[netip.Prefix]bool, error) {
	start := strings.IndexByte(stmt, '{')
	if start < 0 {
		return nil, fmt.Errorf("missing CIDR set braces")
	}
	end := strings.IndexByte(stmt[start+1:], '}')
	if end < 0 {
		return nil, fmt.Errorf("unterminated CIDR set braces")
	}
	inner := stmt[start+1 : start+1+end]
	out := make(map[netip.Prefix]bool)
	for item := range strings.SplitSeq(inner, ",") {
		s := strings.TrimSpace(item)
		if s == "" {
			continue
		}
		p, err := netip.ParsePrefix(s)
		if err != nil {
			return nil, fmt.Errorf("parse CIDR %q: %w", s, err)
		}
		out[p.Masked()] = true
	}
	return out, nil
}

func missingPrefixes(required []string, got map[netip.Prefix]bool) []string {
	var missing []string
	for _, raw := range required {
		p := netip.MustParsePrefix(raw).Masked()
		if !got[p] {
			missing = append(missing, raw)
		}
	}
	return missing
}
