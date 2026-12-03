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
	Path         string
	RuntimeUser  string
	BuilderUser  string
	WriteOnly    bool
	Runner       backend.Runner
	LookupUID    func(username string) (uint32, error)
	LookNFT      func() string
	RenderPolicy func(runtimeUID, builderUID uint32) string // optional override for testing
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

	renderFn := opts.RenderPolicy
	if renderFn == nil {
		renderFn = RenderNFTablesPolicy
	}
	policy := renderFn(rtUID, bldUID)
	if err := VerifyPolicyText(policy, rtUID, bldUID, true); err != nil {
		return fmt.Errorf("nftables policy semantic check failed before write: %w", err)
	}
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
	hasTable       bool
	hasChain       bool
	hasOutputHook  bool
	hasSKUID       bool
	skuidMatch     bool
	hasLoopV4      bool
	hasLoopV6      bool
	hasRejectV4    bool
	hasRejectV6    bool
	foundV4        map[netip.Prefix]bool
	foundV6        map[netip.Prefix]bool
	depth          int
	inTargetTable  bool
	inTargetChain  bool
	targetTableDep int
	targetChainDep int
}

func (s *nftPolicyScan) allRejectsSeen() bool {
	return s.hasRejectV4 && s.hasRejectV6 &&
		len(missingPrefixes(DeniedIPv4CIDRs, s.foundV4)) == 0 &&
		len(missingPrefixes(DeniedIPv6CIDRs, s.foundV6)) == 0
}

func (s *nftPolicyScan) processLine(rawLine string, rtUID, bldUID uint32) error {
	code := stripNFTComment(rawLine)
	for _, part := range splitNFTSemicolons(code) {
		stmt := strings.TrimSpace(part)
		if stmt == "" {
			continue
		}
		if err := s.recordScopedStmt(stmt, rtUID, bldUID); err != nil {
			return err
		}
	}
	return nil
}

func (s *nftPolicyScan) recordScopedStmt(stmt string, rtUID, bldUID uint32) error {
	opens, closes := countNFTBraces(stmt)
	trimmed := strings.TrimSpace(stmt)

	// Pure closing brace(s) unwind block scope.
	if strings.Trim(trimmed, "} \t") == "" {
		return s.unwindBraces(closes)
	}

	// Table block header at top level (depth 0).
	if s.depth == 0 && strings.HasPrefix(trimmed, "table ") && opens > closes {
		header := strings.TrimSpace(strings.TrimSuffix(trimmed, "{"))
		s.depth += opens - closes
		if header == "table inet sublet_egress" {
			s.hasTable = true
			s.inTargetTable = true
			s.targetTableDep = s.depth
		}
		return nil
	}

	// Chain block header directly inside a table (depth 1).
	if s.depth == 1 && strings.HasPrefix(trimmed, "chain ") && opens > closes {
		header := strings.TrimSpace(strings.TrimSuffix(trimmed, "{"))
		s.depth += opens - closes
		if s.inTargetTable && header == "chain output" {
			s.hasChain = true
			s.inTargetChain = true
			s.targetChainDep = s.depth
		}
		return nil
	}

	// Any nested block (e.g. named set/map) inside table or chain: adjust depth and skip rules inside it.
	if opens > closes {
		s.depth += opens - closes
		return nil
	}

	// Evaluate statements strictly inside `table inet sublet_egress` -> `chain output` at chain depth.
	if s.inTargetTable && !s.inTargetChain {
		tokens := strings.Fields(trimmed)
		if hasToken(tokens, "reject") && hasToken(tokens, "limit") {
			return fmt.Errorf("nftables rule combines limit and reject (fail-open risk): %s", trimmed)
		}
	} else if s.inTargetChain && s.depth == s.targetChainDep {
		cleanStmt := strings.TrimSpace(strings.TrimRight(trimmed, "}"))
		if cleanStmt != "" {
			if err := s.recordOutputRule(cleanStmt, rtUID, bldUID); err != nil {
				return err
			}
		}
	}

	if closes > opens {
		return s.unwindBraces(closes - opens)
	}
	return nil
}

func (s *nftPolicyScan) unwindBraces(n int) error {
	if n > s.depth {
		return fmt.Errorf("unexpected closing brace '}' in nftables policy")
	}
	s.depth -= n
	if s.inTargetChain && s.depth < s.targetChainDep {
		s.inTargetChain = false
	}
	if s.inTargetTable && s.depth < s.targetTableDep {
		s.inTargetTable = false
	}
	return nil
}

func (s *nftPolicyScan) recordOutputRule(stmt string, rtUID, bldUID uint32) error {
	tokens := strings.Fields(stmt)
	if len(tokens) == 0 {
		return nil
	}
	if isOutputBaseChainDecl(tokens) {
		s.hasOutputHook = true
		return nil
	}
	if len(tokens) == 2 && tokens[0] == "policy" && (tokens[1] == "accept" || tokens[1] == "drop") {
		return nil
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
			return nil
		}
	}
	if stmt == "ip daddr 127.0.0.0/8 accept" {
		s.hasLoopV4 = true
		return nil
	}
	if stmt == "ip6 daddr ::1 accept" {
		s.hasLoopV6 = true
		return nil
	}
	if stmt == "udp dport 53 accept" || stmt == "tcp dport 53 accept" {
		return nil
	}
	// Reject any other `accept` rule appearing before all RFC1918/link-local/ULA rejects
	// (prevents fail-open bypasses like `oifname "lo" accept` or `ip daddr 10.0.0.0/8 accept`).
	if hasToken(tokens, "accept") && !s.allRejectsSeen() {
		return fmt.Errorf("disallowed accept rule before egress reject rules in chain output: %s", stmt)
	}
	return s.recordRejectStmt(stmt, tokens)
}

func isOutputBaseChainDecl(tokens []string) bool {
	return len(tokens) >= 4 &&
		tokens[0] == "type" && tokens[1] == "filter" &&
		tokens[2] == "hook" && tokens[3] == "output"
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
	if s.depth != 0 {
		return fmt.Errorf("unbalanced braces in nftables policy (depth=%d)", s.depth)
	}
	if !s.hasTable || !s.hasChain {
		return fmt.Errorf("missing table inet sublet_egress / chain output declaration")
	}
	if !s.hasOutputHook {
		return fmt.Errorf("chain output in table inet sublet_egress missing `type filter hook output` declaration")
	}
	if !s.hasSKUID {
		return fmt.Errorf("missing meta skuid != { ... } accept rule in chain output")
	}
	if requireUIDs && !s.skuidMatch {
		return fmt.Errorf("meta skuid set does not cover runtime UID %d and builder UID %d", rtUID, bldUID)
	}
	if !s.hasLoopV4 || !s.hasLoopV6 {
		return fmt.Errorf("missing required loopback accept rules (127.0.0.0/8 and ::1) in chain output")
	}
	if !s.hasRejectV4 {
		return fmt.Errorf("missing unconditional IPv4 counter reject rule in chain output")
	}
	if missing := missingPrefixes(DeniedIPv4CIDRs, s.foundV4); len(missing) > 0 {
		return fmt.Errorf("IPv4 reject rule missing required CIDRs: %s", strings.Join(missing, ", "))
	}
	if !s.hasRejectV6 {
		return fmt.Errorf("missing unconditional IPv6 counter reject rule in chain output")
	}
	if missing := missingPrefixes(DeniedIPv6CIDRs, s.foundV6); len(missing) > 0 {
		return fmt.Errorf("IPv6 reject rule missing required CIDRs: %s", strings.Join(missing, ", "))
	}
	return nil
}

// VerifyPolicyText structurally and semantically validates either a rendered sublet-egress.nft
// file or live `nft -n list table inet sublet_egress` output against Sublet's egress invariants:
//   - tracks table/chain `{`/`}` block scope strictly inside `table inet sublet_egress` -> `chain output`
//   - requires base chain `type filter hook output`
//   - allows only the canonical early UID guard (`meta skuid`), loopback (`127.0.0.0/8`, `::1`),
//     and DNS `:53` accept exceptions before the RFC1918/link-local/ULA reject rules
//   - rejects any `limit` + `reject` combination (fail-open prevention)
//   - requires unconditional IPv4 and IPv6 counter reject rules covering all DeniedIPv4CIDRs and DeniedIPv6CIDRs
func VerifyPolicyText(text string, rtUID, bldUID uint32, requireUIDs bool) error {
	scan := nftPolicyScan{
		foundV4: make(map[netip.Prefix]bool),
		foundV6: make(map[netip.Prefix]bool),
	}
	for line := range strings.SplitSeq(text, "\n") {
		if err := scan.processLine(line, rtUID, bldUID); err != nil {
			return err
		}
	}
	return scan.validate(rtUID, bldUID, requireUIDs)
}

func stripNFTComment(line string) string {
	inQuote := false
	for i := range len(line) {
		switch line[i] {
		case '"':
			inQuote = !inQuote
		case '#':
			if !inQuote {
				return line[:i]
			}
		}
	}
	return line
}

func splitNFTSemicolons(code string) []string {
	var parts []string
	start := 0
	inQuote := false
	for i := range len(code) {
		switch code[i] {
		case '"':
			inQuote = !inQuote
		case ';':
			if !inQuote {
				parts = append(parts, code[start:i])
				start = i + 1
			}
		}
	}
	parts = append(parts, code[start:])
	return parts
}

func countNFTBraces(stmt string) (opens, closes int) {
	inQuote := false
	for i := range len(stmt) {
		switch stmt[i] {
		case '"':
			inQuote = !inQuote
		case '{':
			if !inQuote {
				opens++
			}
		case '}':
			if !inQuote {
				closes++
			}
		}
	}
	return opens, closes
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
