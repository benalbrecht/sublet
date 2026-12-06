package soak_test

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/benalbrecht/sublet/internal/manifest"
	"github.com/benalbrecht/sublet/internal/quadlet"
	"github.com/benalbrecht/sublet/internal/state"
)

// ParityVerdict classifies the outcome of an intra-app rootless-netns bridge parity check.
type ParityVerdict string

const (
	ParityOK           ParityVerdict = "ok"
	ParitySplitBrain   ParityVerdict = "split_brain"
	ParityInconclusive ParityVerdict = "inconclusive"
)

const (
	netnsHelperJSONBegin = "SUBLET_NETNS_JSON_BEGIN"
	netnsHelperJSONEnd   = "SUBLET_NETNS_JSON_END"
)

// ContainerIdentity captures the stable identity of a running container unit
// before and after netns inspection.
type ContainerIdentity struct {
	Unit          string `json:"unit"`
	ContainerID   string `json:"container_id"`
	ContainerName string `json:"container_name,omitempty"`
	PID           int    `json:"pid"`
	NetNSInode    uint64 `json:"netns_inode"`
}

// ContainerNetInfo captures a required container's identity and eth0 peer iflink
// read via NETLINK_ROUTE inside the container's pinned network namespace.
type ContainerNetInfo struct {
	Unit          string `json:"unit"`
	ContainerID   string `json:"container_id"`
	ContainerName string `json:"container_name,omitempty"`
	PID           int    `json:"pid"`
	NetNSInode    uint64 `json:"netns_inode"`
	Eth0IfLink    int32  `json:"eth0_iflink"`
	HasEth0IfLink bool   `json:"has_eth0_iflink"`
}

// BridgeVeth describes a veth interface enslaved to a bridge inside a candidate
// rootless-netns namespace. HasPeerNetNSID distinguishes an absent IFLA_LINK_NETNSID
// attribute from the valid Linux netnsid 0.
type BridgeVeth struct {
	Name           string `json:"name,omitempty"`
	Master         string `json:"master"`
	IfIndex        int32  `json:"ifindex"`
	PeerNetNSID    int32  `json:"peer_netnsid"`
	HasPeerNetNSID bool   `json:"has_peer_netnsid"`
}

// BridgeNSInfo captures the bridge veth dump and resolved container netnsids for
// a single candidate rootless-netns namespace.
type BridgeNSInfo struct {
	NetNSInode        uint64           `json:"netns_inode"`
	Label             string           `json:"label,omitempty"`
	Complete          bool             `json:"complete"`
	BridgeName        string           `json:"bridge_name"`
	BridgeVeths       []BridgeVeth     `json:"bridge_veths,omitempty"`
	ResolvedPeerNSIDs map[uint64]int32 `json:"resolved_peer_nsids,omitempty"`
	Err               string           `json:"err,omitempty"`
}

// UnitPair represents a canonical ordered pair (First < Second) of required units
// proven separated across bridge namespaces.
type UnitPair struct {
	First  string `json:"first"`
	Second string `json:"second"`
}

// ParityResult holds the verdict and diagnostic evidence of an app netns parity check.
type ParityResult struct {
	App              string              `json:"app"`
	BridgeName       string              `json:"bridge_name,omitempty"`
	Verdict          ParityVerdict       `json:"verdict"`
	Reason           string              `json:"reason,omitempty"`
	RequiredUnits    []string            `json:"required_units,omitempty"`
	MatchedParentNS  map[string]uint64   `json:"matched_parent_ns,omitempty"`
	SeparatedPairs   []UnitPair          `json:"separated_pairs,omitempty"`
	Pre              []ContainerIdentity `json:"pre,omitempty"`
	Post             []ContainerIdentity `json:"post,omitempty"`
	Containers       []ContainerNetInfo  `json:"containers,omitempty"`
	BridgeNamespaces []BridgeNSInfo      `json:"bridge_namespaces,omitempty"`
}

// parityObservation is a single raw collection pass fed into runNetNSParityProtocol.
type parityObservation struct {
	BridgeName       string
	Pre              []ContainerIdentity
	Post             []ContainerIdentity
	Containers       []ContainerNetInfo
	BridgeNamespaces []BridgeNSInfo
	Err              error
}

// netnsHelperResponse is the framed stdout JSON payload returned by TestNetNSParityHelper.
type netnsHelperResponse struct {
	Containers       []ContainerNetInfo `json:"containers,omitempty"`
	BridgeNamespaces []BridgeNSInfo     `json:"bridge_namespaces,omitempty"`
	Err              string             `json:"err,omitempty"`
}

// requiredBridgeUnits returns the systemd service names of all long-running
// bridge-networked containers for an app that must share a parent rootless-netns.
// Cron timers and one-shot cron services are excluded. Returns nil when the app
// has no long-running bridge companions (e.g. web-only or web + cron only).
func requiredBridgeUnits(app string, activeSlot state.Slot, m *manifest.Manifest, hasEgress bool) []string {
	if app == "" || activeSlot == "" || m == nil {
		return nil
	}
	var companions []string
	for name := range m.Addons {
		companions = append(companions, quadlet.AddonServiceName(app, name))
	}
	if hasEgress {
		companions = append(companions, quadlet.EgressServiceName(app))
	}
	if m.HasTelemetry() {
		companions = append(companions, quadlet.O11yServiceName(app))
	}
	for name := range m.Workers {
		companions = append(companions, quadlet.WorkerServiceName(app, name))
	}
	if len(companions) == 0 {
		return nil
	}
	slices.Sort(companions)
	units := make([]string, 0, 1+len(companions))
	units = append(units, quadlet.WebServiceName(app, activeSlot))
	units = append(units, companions...)
	return units
}

// SnapshotStable reports whether pre and post container identity snapshots represent
// the exact same set of running containers with unchanged (ContainerID, PID, NetNSInode).
func SnapshotStable(pre, post []ContainerIdentity) bool {
	if len(pre) == 0 || len(pre) != len(post) {
		return false
	}
	preByUnit := make(map[string]ContainerIdentity, len(pre))
	for _, id := range pre {
		if !validContainerIdentity(id) {
			return false
		}
		if _, dup := preByUnit[id.Unit]; dup {
			return false
		}
		preByUnit[id.Unit] = id
	}
	seen := make(map[string]struct{}, len(post))
	for _, id := range post {
		if !validContainerIdentity(id) {
			return false
		}
		if _, dup := seen[id.Unit]; dup {
			return false
		}
		want, ok := preByUnit[id.Unit]
		if !ok || want.ContainerID != id.ContainerID || want.PID != id.PID || want.NetNSInode != id.NetNSInode {
			return false
		}
		seen[id.Unit] = struct{}{}
	}
	return len(seen) == len(preByUnit)
}

func validContainerIdentity(id ContainerIdentity) bool {
	return id.Unit != "" && id.ContainerID != "" && id.PID > 0 && id.NetNSInode > 0
}

func snapshotCoversUnits(requiredUnits []string, ids []ContainerIdentity) bool {
	if len(requiredUnits) == 0 || len(ids) < len(requiredUnits) {
		return false
	}
	present := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		if validContainerIdentity(id) {
			present[id.Unit] = struct{}{}
		}
	}
	for _, u := range requiredUnits {
		if _, ok := present[u]; !ok {
			return false
		}
	}
	return true
}

// containerMatchesBridgeNS reports whether container c is proven attached to
// bridge namespace ns on ns.BridgeName with explicit presence on both sides.
func containerMatchesBridgeNS(c ContainerNetInfo, ns BridgeNSInfo) bool {
	if c.NetNSInode == 0 || !c.HasEth0IfLink || c.Eth0IfLink <= 0 {
		return false
	}
	if ns.NetNSInode == 0 || ns.BridgeName == "" {
		return false
	}
	peerID, ok := ns.ResolvedPeerNSIDs[c.NetNSInode]
	if !ok || peerID < 0 {
		return false
	}
	for _, v := range ns.BridgeVeths {
		if v.Master != ns.BridgeName {
			continue
		}
		if v.IfIndex == c.Eth0IfLink && v.HasPeerNetNSID && v.PeerNetNSID >= 0 && v.PeerNetNSID == peerID {
			return true
		}
	}
	return false
}

// evalAppNetNSParity evaluates a single stable observation of required bridge containers
// against candidate rootless-netns bridge dumps using symmetric, namespace-agnostic rules.
func evalAppNetNSParity(
	app string,
	requiredUnits []string,
	containers []ContainerNetInfo,
	bridgeNamespaces []BridgeNSInfo,
) ParityResult {
	res := ParityResult{
		App:              app,
		RequiredUnits:    slices.Clone(requiredUnits),
		MatchedParentNS:  make(map[string]uint64, len(requiredUnits)),
		Containers:       slices.Clone(containers),
		BridgeNamespaces: slices.Clone(bridgeNamespaces),
	}
	if len(requiredUnits) == 0 {
		res.Verdict = ParityOK
		return res
	}
	for _, ns := range bridgeNamespaces {
		if ns.BridgeName != "" {
			res.BridgeName = ns.BridgeName
			break
		}
	}

	byUnit, ok := indexRequiredContainers(requiredUnits, containers)
	if !ok {
		res.Verdict = ParityInconclusive
		res.Reason = "missing or incomplete container identity for one or more required units"
		return res
	}

	// Track which required units match each candidate bridge namespace.
	matchesByNS := make([]map[string]bool, len(bridgeNamespaces))
	for i, ns := range bridgeNamespaces {
		m := make(map[string]bool, len(requiredUnits))
		for _, u := range requiredUnits {
			if containerMatchesBridgeNS(byUnit[u], ns) {
				m[u] = true
				if _, exists := res.MatchedParentNS[u]; !exists {
					res.MatchedParentNS[u] = ns.NetNSInode
				}
			}
		}
		matchesByNS[i] = m
	}

	// 1. All required containers match the same candidate bridge namespace -> ParityOK.
	for i, ns := range bridgeNamespaces {
		if len(matchesByNS[i]) == len(requiredUnits) {
			for _, u := range requiredUnits {
				res.MatchedParentNS[u] = ns.NetNSInode
			}
			res.Verdict = ParityOK
			return res
		}
	}

	// 2. Any complete candidate bridge namespace that matches at least one required
	//    container while leaving at least one other required container absent -> ParitySplitBrain.
	pairs := collectSeparatedPairs(requiredUnits, bridgeNamespaces, matchesByNS)
	if len(pairs) > 0 {
		res.Verdict = ParitySplitBrain
		res.SeparatedPairs = pairs
		res.Reason = fmt.Sprintf("separated unit pairs across bridge namespaces: %s", formatUnitPairs(pairs))
		return res
	}

	// 3. Zero matches or only incomplete candidate dumps -> ParityInconclusive.
	res.Verdict = ParityInconclusive
	if len(res.MatchedParentNS) == 0 {
		res.Reason = "no required container matched any visible candidate bridge namespace"
	} else {
		res.Reason = "candidate bridge namespace dump incomplete"
	}
	return res
}

func indexRequiredContainers(requiredUnits []string, containers []ContainerNetInfo) (map[string]ContainerNetInfo, bool) {
	byUnit := make(map[string]ContainerNetInfo, len(containers))
	for _, c := range containers {
		if c.Unit == "" || c.ContainerID == "" || c.PID <= 0 || c.NetNSInode == 0 {
			continue
		}
		byUnit[c.Unit] = c
	}
	for _, u := range requiredUnits {
		if _, ok := byUnit[u]; !ok {
			return nil, false
		}
	}
	return byUnit, true
}

func collectSeparatedPairs(requiredUnits []string, bridgeNamespaces []BridgeNSInfo, matchesByNS []map[string]bool) []UnitPair {
	pairSet := make(map[UnitPair]struct{})
	for i, ns := range bridgeNamespaces {
		if !ns.Complete {
			continue
		}
		m := matchesByNS[i]
		if len(m) == 0 || len(m) == len(requiredUnits) {
			continue
		}
		for a := range len(requiredUnits) {
			for b := a + 1; b < len(requiredUnits); b++ {
				u1, u2 := requiredUnits[a], requiredUnits[b]
				if m[u1] != m[u2] {
					pairSet[canonicalPair(u1, u2)] = struct{}{}
				}
			}
		}
	}
	if len(pairSet) == 0 {
		return nil
	}
	pairs := make([]UnitPair, 0, len(pairSet))
	for p := range pairSet {
		pairs = append(pairs, p)
	}
	sortUnitPairs(pairs)
	return pairs
}

func canonicalPair(a, b string) UnitPair {
	if a < b {
		return UnitPair{First: a, Second: b}
	}
	return UnitPair{First: b, Second: a}
}

func sortUnitPairs(pairs []UnitPair) {
	slices.SortFunc(pairs, func(a, b UnitPair) int {
		if c := cmp.Compare(a.First, b.First); c != 0 {
			return c
		}
		return cmp.Compare(a.Second, b.Second)
	})
}

func intersectUnitPairs(a, b []UnitPair) []UnitPair {
	if len(a) == 0 || len(b) == 0 {
		return nil
	}
	inB := make(map[UnitPair]struct{}, len(b))
	for _, p := range b {
		inB[canonicalPair(p.First, p.Second)] = struct{}{}
	}
	var shared []UnitPair
	seen := make(map[UnitPair]struct{})
	for _, p := range a {
		cp := canonicalPair(p.First, p.Second)
		if _, ok := inB[cp]; !ok {
			continue
		}
		if _, dup := seen[cp]; dup {
			continue
		}
		seen[cp] = struct{}{}
		shared = append(shared, cp)
	}
	sortUnitPairs(shared)
	return shared
}

func formatUnitPairs(pairs []UnitPair) string {
	parts := make([]string, len(pairs))
	for i, p := range pairs {
		parts[i] = fmt.Sprintf("(%s, %s)", p.First, p.Second)
	}
	return strings.Join(parts, ", ")
}

// confirmNetNSParity applies stage-2 persistent-split confirmation between two
// evaluated observations (first must be ParitySplitBrain).
func confirmNetNSParity(first, second ParityResult) ParityResult {
	if second.Verdict == ParityOK {
		return second
	}
	if second.Verdict != ParitySplitBrain {
		second.Verdict = ParityInconclusive
		if second.Reason == "" {
			second.Reason = "confirmation observation was inconclusive"
		}
		return second
	}
	shared := intersectUnitPairs(first.SeparatedPairs, second.SeparatedPairs)
	if len(shared) == 0 {
		res := second
		res.Verdict = ParityInconclusive
		res.SeparatedPairs = nil
		res.Reason = fmt.Sprintf("disjoint separated unit pairs across confirmation reads: first=%s second=%s",
			formatUnitPairs(first.SeparatedPairs), formatUnitPairs(second.SeparatedPairs))
		return res
	}
	res := second
	res.SeparatedPairs = shared
	res.Reason = fmt.Sprintf("confirmed persistent split across bridge namespaces: %s", formatUnitPairs(shared))
	return res
}

// runNetNSParityProtocol executes the two-stage observation and persistent-split
// confirmation protocol using caller-provided settle and observe hooks.
func runNetNSParityProtocol(
	ctx context.Context,
	app string,
	requiredUnits []string,
	settle func(context.Context) error,
	observe func(context.Context) parityObservation,
) ParityResult {
	if len(requiredUnits) == 0 {
		return ParityResult{App: app, Verdict: ParityOK}
	}
	first := observeStableNetNSParity(ctx, app, requiredUnits, settle, observe)
	if first.Verdict != ParitySplitBrain {
		return first
	}
	if err := settle(ctx); err != nil {
		return ParityResult{
			App:           app,
			RequiredUnits: slices.Clone(requiredUnits),
			Verdict:       ParityInconclusive,
			Reason:        fmt.Sprintf("settle before confirmation failed: %v", err),
		}
	}
	second := observeStableNetNSParity(ctx, app, requiredUnits, settle, observe)
	return confirmNetNSParity(first, second)
}

func observeStableNetNSParity(
	ctx context.Context,
	app string,
	requiredUnits []string,
	settle func(context.Context) error,
	observe func(context.Context) parityObservation,
) ParityResult {
	var lastObs parityObservation
	var lastReason string
	for attempt := range 2 {
		if attempt > 0 {
			if err := settle(ctx); err != nil {
				return ParityResult{
					App:           app,
					RequiredUnits: slices.Clone(requiredUnits),
					Verdict:       ParityInconclusive,
					Reason:        fmt.Sprintf("settle before retry failed: %v", err),
				}
			}
		}
		obs := observe(ctx)
		lastObs = obs
		if obs.Err != nil {
			lastReason = fmt.Sprintf("observation error: %v", obs.Err)
			continue
		}
		if !snapshotCoversUnits(requiredUnits, obs.Pre) || !SnapshotStable(obs.Pre, obs.Post) {
			lastReason = "container identities changed or were incomplete during observation"
			continue
		}
		res := evalAppNetNSParity(app, requiredUnits, obs.Containers, obs.BridgeNamespaces)
		if res.BridgeName == "" {
			res.BridgeName = obs.BridgeName
		}
		res.Pre = slices.Clone(obs.Pre)
		res.Post = slices.Clone(obs.Post)
		return res
	}
	return ParityResult{
		App:              app,
		BridgeName:       lastObs.BridgeName,
		Verdict:          ParityInconclusive,
		Reason:           lastReason,
		RequiredUnits:    slices.Clone(requiredUnits),
		Pre:              slices.Clone(lastObs.Pre),
		Post:             slices.Clone(lastObs.Post),
		Containers:       slices.Clone(lastObs.Containers),
		BridgeNamespaces: slices.Clone(lastObs.BridgeNamespaces),
	}
}

// checkAppNetNSParityWith combines deploy-side required unit eligibility with the
// two-stage netns parity protocol. Returns checked=false only when the app has no
// long-running bridge companions.
func checkAppNetNSParityWith(
	ctx context.Context,
	app string,
	activeSlot state.Slot,
	m *manifest.Manifest,
	hasEgress bool,
	settle func(context.Context) error,
	observe func(context.Context, []string) parityObservation,
) (bool, ParityResult) {
	required := requiredBridgeUnits(app, activeSlot, m, hasEgress)
	if len(required) == 0 {
		return false, ParityResult{App: app, Verdict: ParityOK}
	}
	res := runNetNSParityProtocol(ctx, app, required, settle, func(ctx context.Context) parityObservation {
		return observe(ctx, required)
	})
	return true, res
}

// frameNetNSHelperJSON wraps a JSON payload in explicit line markers so the caller
// can extract it cleanly from Go test binary stdout (which also emits PASS lines).
func frameNetNSHelperJSON(payload []byte) string {
	return netnsHelperJSONBegin + "\n" + string(bytes.TrimSpace(payload)) + "\n" + netnsHelperJSONEnd + "\n"
}

// extractNetNSHelperJSON extracts the framed JSON payload emitted by TestNetNSParityHelper.
func extractNetNSHelperJSON(raw []byte) ([]byte, error) {
	_, afterBegin, ok := bytes.Cut(raw, []byte(netnsHelperJSONBegin))
	if !ok {
		return nil, errors.New("missing netns helper JSON begin marker")
	}
	body, _, ok := bytes.Cut(afterBegin, []byte(netnsHelperJSONEnd))
	if !ok {
		return nil, errors.New("missing netns helper JSON end marker")
	}
	body = bytes.TrimSpace(body)
	if len(body) == 0 {
		return nil, errors.New("empty netns helper JSON payload")
	}
	return body, nil
}

func decodeNetNSHelperResponse(raw []byte) (netnsHelperResponse, error) {
	payload, err := extractNetNSHelperJSON(raw)
	if err != nil {
		return netnsHelperResponse{}, err
	}
	var resp netnsHelperResponse
	if err := json.Unmarshal(payload, &resp); err != nil {
		return netnsHelperResponse{}, fmt.Errorf("unmarshal netns helper response: %w", err)
	}
	return resp, nil
}

// FormatParityReport formats a ParityResult into a human-readable diagnostic artifact
// suitable for netns-parity.txt in failure bundles.
func FormatParityReport(res ParityResult) string {
	var b strings.Builder
	fmt.Fprintf(&b, "app: %s\n", res.App)
	fmt.Fprintf(&b, "verdict: %s\n", res.Verdict)
	if res.BridgeName != "" {
		fmt.Fprintf(&b, "bridge_name: %s\n", res.BridgeName)
	}
	if res.Reason != "" {
		fmt.Fprintf(&b, "reason: %s\n", res.Reason)
	}
	if len(res.SeparatedPairs) > 0 {
		fmt.Fprintf(&b, "separated_pairs: %s\n", formatUnitPairs(res.SeparatedPairs))
	}
	fmt.Fprintf(&b, "required_units: %s\n", strings.Join(res.RequiredUnits, ", "))

	if len(res.Pre) > 0 || len(res.Post) > 0 {
		b.WriteString("\npre_identities:\n")
		for _, id := range res.Pre {
			fmt.Fprintf(&b, "  - unit=%s container=%s id=%s pid=%d netns_ino=%d\n",
				id.Unit, id.ContainerName, id.ContainerID, id.PID, id.NetNSInode)
		}
		b.WriteString("post_identities:\n")
		for _, id := range res.Post {
			fmt.Fprintf(&b, "  - unit=%s container=%s id=%s pid=%d netns_ino=%d\n",
				id.Unit, id.ContainerName, id.ContainerID, id.PID, id.NetNSInode)
		}
	}

	if len(res.Containers) > 0 {
		b.WriteString("\ncontainers:\n")
		for _, c := range res.Containers {
			parentNS := res.MatchedParentNS[c.Unit]
			fmt.Fprintf(&b, "  - unit=%s container=%s pid=%d netns_ino=%d eth0_iflink=%d has_iflink=%t matched_parent_ns=%d\n",
				c.Unit, c.ContainerName, c.PID, c.NetNSInode, c.Eth0IfLink, c.HasEth0IfLink, parentNS)
		}
	}

	if len(res.BridgeNamespaces) > 0 {
		b.WriteString("\ncandidate_bridge_namespaces:\n")
		for _, ns := range res.BridgeNamespaces {
			fmt.Fprintf(&b, "  - label=%q netns_ino=%d complete=%t bridge=%s veths=%d resolved_peers=%d err=%q\n",
				ns.Label, ns.NetNSInode, ns.Complete, ns.BridgeName, len(ns.BridgeVeths), len(ns.ResolvedPeerNSIDs), ns.Err)
			for _, v := range ns.BridgeVeths {
				fmt.Fprintf(&b, "      veth name=%s master=%s ifindex=%d peer_netnsid=%d has_peer_netnsid=%t\n",
					v.Name, v.Master, v.IfIndex, v.PeerNetNSID, v.HasPeerNetNSID)
			}
		}
	}
	return b.String()
}
