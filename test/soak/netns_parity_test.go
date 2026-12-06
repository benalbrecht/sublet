package soak_test

import (
	"context"
	"encoding/json/v2"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/benalbrecht/sublet/internal/manifest"
	"github.com/benalbrecht/sublet/internal/quadlet"
	"github.com/benalbrecht/sublet/internal/state"
)

func TestEvalAppNetNSParity_AllLiveAndAllColocatedOld(t *testing.T) {
	webUnit := quadlet.WebServiceName("demo", state.SlotBlue)
	addonUnit := quadlet.AddonServiceName("demo", "redis")
	required := []string{webUnit, addonUnit}

	containers := []ContainerNetInfo{
		{Unit: webUnit, ContainerID: "web-id", PID: 101, NetNSInode: 1001, Eth0IfLink: 5, HasEth0IfLink: true},
		{Unit: addonUnit, ContainerID: "addon-id", PID: 102, NetNSInode: 1002, Eth0IfLink: 6, HasEth0IfLink: true},
	}

	t.Run("all_live", func(t *testing.T) {
		bridges := []BridgeNSInfo{
			{
				NetNSInode: 9001,
				Label:      "live",
				Complete:   true,
				BridgeName: "podman1",
				BridgeVeths: []BridgeVeth{
					{Name: "veth0", Master: "podman1", IfIndex: 5, PeerNetNSID: 0, HasPeerNetNSID: true},
					{Name: "veth1", Master: "podman1", IfIndex: 6, PeerNetNSID: 1, HasPeerNetNSID: true},
				},
				ResolvedPeerNSIDs: map[uint64]int32{
					1001: 0,
					1002: 1,
				},
			},
		}
		res := evalAppNetNSParity("demo", required, containers, bridges)
		if res.Verdict != ParityOK {
			t.Fatalf("verdict = %s (%s), want %s", res.Verdict, res.Reason, ParityOK)
		}
		if res.MatchedParentNS[webUnit] != 9001 || res.MatchedParentNS[addonUnit] != 9001 {
			t.Fatalf("matched parent ns = %v, want both 9001", res.MatchedParentNS)
		}
	})

	t.Run("all_colocated_old", func(t *testing.T) {
		bridges := []BridgeNSInfo{
			{
				NetNSInode:        9002,
				Label:             "live",
				Complete:          true,
				BridgeName:        "podman1",
				BridgeVeths:       nil,
				ResolvedPeerNSIDs: map[uint64]int32{},
			},
			{
				NetNSInode: 9001,
				Label:      "aardvark:444",
				Complete:   true,
				BridgeName: "podman1",
				BridgeVeths: []BridgeVeth{
					{Name: "veth0", Master: "podman1", IfIndex: 5, PeerNetNSID: 0, HasPeerNetNSID: true},
					{Name: "veth1", Master: "podman1", IfIndex: 6, PeerNetNSID: 1, HasPeerNetNSID: true},
				},
				ResolvedPeerNSIDs: map[uint64]int32{
					1001: 0,
					1002: 1,
				},
			},
		}
		res := evalAppNetNSParity("demo", required, containers, bridges)
		if res.Verdict != ParityOK {
			t.Fatalf("verdict = %s (%s), want %s", res.Verdict, res.Reason, ParityOK)
		}
		if res.MatchedParentNS[webUnit] != 9001 || res.MatchedParentNS[addonUnit] != 9001 {
			t.Fatalf("matched parent ns = %v, want both 9001", res.MatchedParentNS)
		}
	})
}

func TestEvalAppNetNSParity_CollisionAndAbsentVsZero(t *testing.T) {
	webUnit := quadlet.WebServiceName("demo", state.SlotBlue)
	addonUnit := quadlet.AddonServiceName("demo", "redis")
	required := []string{webUnit, addonUnit}

	t.Run("ifindex_and_netnsid_zero_collision_across_namespaces", func(t *testing.T) {
		// Both containers have eth0 iflink=7; namespace A and namespace B both have
		// a bridge veth with ifindex=7 and link_netnsid=0, but web resolves to 0
		// only in A and addon resolves to 0 only in B.
		containers := []ContainerNetInfo{
			{Unit: webUnit, ContainerID: "web-id", PID: 101, NetNSInode: 1001, Eth0IfLink: 7, HasEth0IfLink: true},
			{Unit: addonUnit, ContainerID: "addon-id", PID: 102, NetNSInode: 1002, Eth0IfLink: 7, HasEth0IfLink: true},
		}
		bridges := []BridgeNSInfo{
			{
				NetNSInode: 9001,
				Label:      "old-A",
				Complete:   true,
				BridgeName: "podman1",
				BridgeVeths: []BridgeVeth{
					{Name: "veth0", Master: "podman1", IfIndex: 7, PeerNetNSID: 0, HasPeerNetNSID: true},
				},
				ResolvedPeerNSIDs: map[uint64]int32{
					1001: 0,
				},
			},
			{
				NetNSInode: 9002,
				Label:      "old-B",
				Complete:   true,
				BridgeName: "podman1",
				BridgeVeths: []BridgeVeth{
					{Name: "veth0", Master: "podman1", IfIndex: 7, PeerNetNSID: 0, HasPeerNetNSID: true},
				},
				ResolvedPeerNSIDs: map[uint64]int32{
					1002: 0,
				},
			},
		}

		res := evalAppNetNSParity("demo", required, containers, bridges)
		if res.Verdict != ParitySplitBrain {
			t.Fatalf("verdict = %s (%s), want %s", res.Verdict, res.Reason, ParitySplitBrain)
		}
		if res.MatchedParentNS[webUnit] != 9001 || res.MatchedParentNS[addonUnit] != 9002 {
			t.Fatalf("matched parent ns = %v, want web=9001 addon=9002", res.MatchedParentNS)
		}
	})

	t.Run("absent_resolved_nsid_or_absent_veth_nsid_never_matches_zero", func(t *testing.T) {
		c := ContainerNetInfo{
			Unit:          webUnit,
			ContainerID:   "web-id",
			PID:           101,
			NetNSInode:    1001,
			Eth0IfLink:    7,
			HasEth0IfLink: true,
		}
		// Missing key in ResolvedPeerNSIDs opposite PeerNetNSID=0 (present).
		nsMissingResolved := BridgeNSInfo{
			NetNSInode: 9001,
			Complete:   true,
			BridgeName: "podman1",
			BridgeVeths: []BridgeVeth{
				{Master: "podman1", IfIndex: 7, PeerNetNSID: 0, HasPeerNetNSID: true},
			},
			ResolvedPeerNSIDs: map[uint64]int32{},
		}
		if containerMatchesBridgeNS(c, nsMissingResolved) {
			t.Fatal("expected absent ResolvedPeerNSIDs key not to match veth PeerNetNSID=0")
		}

		// Present ResolvedPeerNSIDs[1001]=0 opposite HasPeerNetNSID=false (PeerNetNSID zero value).
		nsMissingVethAttr := BridgeNSInfo{
			NetNSInode: 9001,
			Complete:   true,
			BridgeName: "podman1",
			BridgeVeths: []BridgeVeth{
				{Master: "podman1", IfIndex: 7, PeerNetNSID: 0, HasPeerNetNSID: false},
			},
			ResolvedPeerNSIDs: map[uint64]int32{1001: 0},
		}
		if containerMatchesBridgeNS(c, nsMissingVethAttr) {
			t.Fatal("expected absent HasPeerNetNSID not to match resolved netnsid=0")
		}

		// Absent HasEth0IfLink must never match.
		cNoIfLink := c
		cNoIfLink.HasEth0IfLink = false
		nsValid := BridgeNSInfo{
			NetNSInode: 9001,
			Complete:   true,
			BridgeName: "podman1",
			BridgeVeths: []BridgeVeth{
				{Master: "podman1", IfIndex: 7, PeerNetNSID: 0, HasPeerNetNSID: true},
			},
			ResolvedPeerNSIDs: map[uint64]int32{1001: 0},
		}
		if containerMatchesBridgeNS(cNoIfLink, nsValid) {
			t.Fatal("expected absent HasEth0IfLink not to match")
		}
	})
}

func TestEvalAppNetNSParity_SymmetricPartialMatchSplits(t *testing.T) {
	webUnit := quadlet.WebServiceName("demo", state.SlotBlue)
	addonUnit := quadlet.AddonServiceName("demo", "redis")
	required := []string{webUnit, addonUnit}

	containers := []ContainerNetInfo{
		{Unit: webUnit, ContainerID: "web-id", PID: 101, NetNSInode: 1001, Eth0IfLink: 5, HasEth0IfLink: true},
		{Unit: addonUnit, ContainerID: "addon-id", PID: 102, NetNSInode: 1002, Eth0IfLink: 6, HasEth0IfLink: true},
	}

	for _, tc := range []struct {
		name  string
		label string
		inode uint64
	}{
		{name: "live_B_has_addon_web_absent", label: "live", inode: 9002},
		{name: "old_A_has_addon_web_absent", label: "aardvark:555", inode: 9001},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bridges := []BridgeNSInfo{
				{
					NetNSInode: tc.inode,
					Label:      tc.label,
					Complete:   true,
					BridgeName: "podman1",
					BridgeVeths: []BridgeVeth{
						{Name: "veth1", Master: "podman1", IfIndex: 6, PeerNetNSID: 1, HasPeerNetNSID: true},
					},
					ResolvedPeerNSIDs: map[uint64]int32{
						1002: 1,
					},
				},
			}
			res := evalAppNetNSParity("demo", required, containers, bridges)
			if res.Verdict != ParitySplitBrain {
				t.Fatalf("verdict = %s (%s), want %s", res.Verdict, res.Reason, ParitySplitBrain)
			}
			wantPairs := []UnitPair{canonicalPair(webUnit, addonUnit)}
			if !slices.Equal(res.SeparatedPairs, wantPairs) {
				t.Fatalf("separated pairs = %v, want %v", res.SeparatedPairs, wantPairs)
			}
		})
	}
}

func TestEvalAppNetNSParity_ZeroMatchesAndWrongBridge(t *testing.T) {
	webUnit := quadlet.WebServiceName("demo", state.SlotBlue)
	addonUnit := quadlet.AddonServiceName("demo", "redis")
	required := []string{webUnit, addonUnit}

	containers := []ContainerNetInfo{
		{Unit: webUnit, ContainerID: "web-id", PID: 101, NetNSInode: 1001, Eth0IfLink: 5, HasEth0IfLink: true},
		{Unit: addonUnit, ContainerID: "addon-id", PID: 102, NetNSInode: 1002, Eth0IfLink: 6, HasEth0IfLink: true},
	}

	t.Run("zero_matches_incomplete_discovery", func(t *testing.T) {
		bridges := []BridgeNSInfo{
			{
				NetNSInode:        9002,
				Label:             "live",
				Complete:          true,
				BridgeName:        "podman1",
				BridgeVeths:       nil,
				ResolvedPeerNSIDs: map[uint64]int32{},
			},
		}
		res := evalAppNetNSParity("demo", required, containers, bridges)
		if res.Verdict != ParityInconclusive {
			t.Fatalf("verdict = %s (%s), want %s", res.Verdict, res.Reason, ParityInconclusive)
		}
	})

	t.Run("wrong_bridge_veth_does_not_match", func(t *testing.T) {
		bridges := []BridgeNSInfo{
			{
				NetNSInode: 9001,
				Label:      "live",
				Complete:   true,
				BridgeName: "podman1",
				BridgeVeths: []BridgeVeth{
					// Matching ifindex and peer netnsid, but enslaved to podman2 instead of podman1.
					{Name: "veth0", Master: "podman2", IfIndex: 5, PeerNetNSID: 0, HasPeerNetNSID: true},
					{Name: "veth1", Master: "podman1", IfIndex: 6, PeerNetNSID: 1, HasPeerNetNSID: true},
				},
				ResolvedPeerNSIDs: map[uint64]int32{
					1001: 0,
					1002: 1,
				},
			},
		}
		res := evalAppNetNSParity("demo", required, containers, bridges)
		if res.Verdict != ParitySplitBrain {
			t.Fatalf("verdict = %s (%s), want %s (web veth is on wrong bridge)", res.Verdict, res.Reason, ParitySplitBrain)
		}
		if res.MatchedParentNS[webUnit] != 0 {
			t.Fatalf("expected web not to match wrong bridge, got matched=%d", res.MatchedParentNS[webUnit])
		}
		if res.MatchedParentNS[addonUnit] != 9001 {
			t.Fatalf("expected addon to match 9001, got %d", res.MatchedParentNS[addonUnit])
		}
	})
}

func TestRunNetNSParityProtocol_SilentRestartMidObservation(t *testing.T) {
	webUnit := quadlet.WebServiceName("demo", state.SlotBlue)
	addonUnit := quadlet.AddonServiceName("demo", "redis")
	required := []string{webUnit, addonUnit}

	// Simulate web restarting between pre and post identity checks with zero syscall errors.
	// Even though the container/bridge payload would look like a split, the unstable snapshot
	// must trigger a retry and return ParityInconclusive (never ParitySplitBrain).
	var attempts int
	var settles int
	res := runNetNSParityProtocol(
		t.Context(),
		"demo",
		required,
		func(context.Context) error {
			settles++
			return nil
		},
		func(context.Context) parityObservation {
			attempts++
			return parityObservation{
				BridgeName: "podman1",
				Pre: []ContainerIdentity{
					{Unit: webUnit, ContainerID: "web-old", PID: 101, NetNSInode: 1001},
					{Unit: addonUnit, ContainerID: "addon-1", PID: 102, NetNSInode: 1002},
				},
				Post: []ContainerIdentity{
					{Unit: webUnit, ContainerID: "web-new", PID: 201, NetNSInode: 2001},
					{Unit: addonUnit, ContainerID: "addon-1", PID: 102, NetNSInode: 1002},
				},
				Containers: []ContainerNetInfo{
					{Unit: webUnit, ContainerID: "web-old", PID: 101, NetNSInode: 1001, Eth0IfLink: 5, HasEth0IfLink: true},
					{Unit: addonUnit, ContainerID: "addon-1", PID: 102, NetNSInode: 1002, Eth0IfLink: 6, HasEth0IfLink: true},
				},
				BridgeNamespaces: []BridgeNSInfo{
					{
						NetNSInode: 9002,
						Complete:   true,
						BridgeName: "podman1",
						BridgeVeths: []BridgeVeth{
							{Master: "podman1", IfIndex: 6, PeerNetNSID: 1, HasPeerNetNSID: true},
						},
						ResolvedPeerNSIDs: map[uint64]int32{1002: 1},
					},
				},
			}
		},
	)

	if res.Verdict != ParityInconclusive {
		t.Fatalf("verdict = %s (%s), want %s", res.Verdict, res.Reason, ParityInconclusive)
	}
	if attempts != 2 || settles != 1 {
		t.Fatalf("attempts=%d settles=%d, want 2 attempts and 1 retry settle", attempts, settles)
	}
}

func TestRunNetNSParityProtocol_TransientSplitToOKAndDisjointSplits(t *testing.T) {
	webUnit := quadlet.WebServiceName("demo", state.SlotBlue)
	addonUnit := quadlet.AddonServiceName("demo", "redis")
	workerUnit := quadlet.WorkerServiceName("demo", "jobs")
	required := []string{webUnit, addonUnit}

	t.Run("transient_split_to_ok_unchanged_identities", func(t *testing.T) {
		ids := []ContainerIdentity{
			{Unit: webUnit, ContainerID: "web-1", PID: 101, NetNSInode: 1001},
			{Unit: addonUnit, ContainerID: "addon-1", PID: 102, NetNSInode: 1002},
		}
		containers := []ContainerNetInfo{
			{Unit: webUnit, ContainerID: "web-1", PID: 101, NetNSInode: 1001, Eth0IfLink: 5, HasEth0IfLink: true},
			{Unit: addonUnit, ContainerID: "addon-1", PID: 102, NetNSInode: 1002, Eth0IfLink: 6, HasEth0IfLink: true},
		}

		var calls, settles int
		res := runNetNSParityProtocol(
			t.Context(),
			"demo",
			required,
			func(context.Context) error {
				settles++
				return nil
			},
			func(context.Context) parityObservation {
				calls++
				if calls == 1 {
					// First stable read: web transiently absent from bridge.
					return parityObservation{
						BridgeName: "podman1",
						Pre:        ids,
						Post:       ids,
						Containers: containers,
						BridgeNamespaces: []BridgeNSInfo{
							{
								NetNSInode: 9001,
								Complete:   true,
								BridgeName: "podman1",
								BridgeVeths: []BridgeVeth{
									{Master: "podman1", IfIndex: 6, PeerNetNSID: 1, HasPeerNetNSID: true},
								},
								ResolvedPeerNSIDs: map[uint64]int32{1002: 1},
							},
						},
					}
				}
				// Second stable read: both attached to the same bridge namespace.
				return parityObservation{
					BridgeName: "podman1",
					Pre:        ids,
					Post:       ids,
					Containers: containers,
					BridgeNamespaces: []BridgeNSInfo{
						{
							NetNSInode: 9001,
							Complete:   true,
							BridgeName: "podman1",
							BridgeVeths: []BridgeVeth{
								{Master: "podman1", IfIndex: 5, PeerNetNSID: 0, HasPeerNetNSID: true},
								{Master: "podman1", IfIndex: 6, PeerNetNSID: 1, HasPeerNetNSID: true},
							},
							ResolvedPeerNSIDs: map[uint64]int32{1001: 0, 1002: 1},
						},
					},
				}
			},
		)

		if res.Verdict != ParityOK {
			t.Fatalf("verdict = %s (%s), want %s", res.Verdict, res.Reason, ParityOK)
		}
		if calls != 2 || settles != 1 {
			t.Fatalf("calls=%d settles=%d, want 2 calls and 1 confirmation settle", calls, settles)
		}
	})

	t.Run("disjoint_split_pairs_inconclusive", func(t *testing.T) {
		first := ParityResult{
			App:            "demo",
			Verdict:        ParitySplitBrain,
			SeparatedPairs: []UnitPair{canonicalPair(webUnit, addonUnit)},
		}
		second := ParityResult{
			App:            "demo",
			Verdict:        ParitySplitBrain,
			SeparatedPairs: []UnitPair{canonicalPair(webUnit, workerUnit)},
		}
		got := confirmNetNSParity(first, second)
		if got.Verdict != ParityInconclusive {
			t.Fatalf("verdict = %s (%s), want %s", got.Verdict, got.Reason, ParityInconclusive)
		}
		if len(got.SeparatedPairs) != 0 {
			t.Fatalf("expected empty separated pairs on disjoint split, got %v", got.SeparatedPairs)
		}
	})

	t.Run("confirmed_persistent_split_reports_shared_pairs", func(t *testing.T) {
		shared := canonicalPair(webUnit, addonUnit)
		first := ParityResult{
			App:            "demo",
			Verdict:        ParitySplitBrain,
			SeparatedPairs: []UnitPair{shared},
		}
		second := ParityResult{
			App:            "demo",
			Verdict:        ParitySplitBrain,
			SeparatedPairs: []UnitPair{shared, canonicalPair(webUnit, workerUnit)},
		}
		got := confirmNetNSParity(first, second)
		if got.Verdict != ParitySplitBrain {
			t.Fatalf("verdict = %s (%s), want %s", got.Verdict, got.Reason, ParitySplitBrain)
		}
		if !slices.Equal(got.SeparatedPairs, []UnitPair{shared}) {
			t.Fatalf("separated pairs = %v, want [%v]", got.SeparatedPairs, shared)
		}
	})
}

func TestRequiredBridgeUnitsAndCallerEgressEligibility(t *testing.T) {
	webBlue := quadlet.WebServiceName("demo", state.SlotBlue)
	egressSvc := quadlet.EgressServiceName("demo")
	o11ySvc := quadlet.O11yServiceName("demo")
	addonSvc := quadlet.AddonServiceName("demo", "redis")
	workerSvc := quadlet.WorkerServiceName("demo", "jobs")

	t.Run("web_plus_o11y_eligible", func(t *testing.T) {
		m := &manifest.Manifest{
			App: "demo",
			Telemetry: manifest.TelemetryConfig{
				OTLP: true,
			},
		}
		got := requiredBridgeUnits("demo", state.SlotBlue, m, false)
		want := []string{webBlue, o11ySvc}
		if !slices.Equal(got, want) {
			t.Fatalf("requiredBridgeUnits = %v, want %v", got, want)
		}
	})

	t.Run("same_manifest_egress_toggled_by_host_config", func(t *testing.T) {
		m := &manifest.Manifest{App: "demo"}
		if got := requiredBridgeUnits("demo", state.SlotBlue, m, false); got != nil {
			t.Fatalf("hasEgress=false: got %v, want nil", got)
		}
		got := requiredBridgeUnits("demo", state.SlotBlue, m, true)
		want := []string{webBlue, egressSvc}
		if !slices.Equal(got, want) {
			t.Fatalf("hasEgress=true: got %v, want %v", got, want)
		}
	})

	t.Run("web_plus_cron_only_ineligible", func(t *testing.T) {
		m := &manifest.Manifest{
			App: "demo",
			Cron: map[string]manifest.CronConfig{
				"nightly": {Schedule: "daily"},
			},
		}
		if got := requiredBridgeUnits("demo", state.SlotBlue, m, false); got != nil {
			t.Fatalf("web+cron only: got %v, want nil", got)
		}
	})

	t.Run("all_companions_included_cron_excluded", func(t *testing.T) {
		m := &manifest.Manifest{
			App:       "demo",
			Addons:    map[string]manifest.AddonConfig{"redis": {}},
			Workers:   map[string]manifest.WorkerConfig{"jobs": {}},
			Cron:      map[string]manifest.CronConfig{"nightly": {Schedule: "daily"}},
			Telemetry: manifest.TelemetryConfig{OTLP: true},
		}
		got := requiredBridgeUnits("demo", state.SlotBlue, m, true)
		want := []string{webBlue, addonSvc, egressSvc, o11ySvc, workerSvc}
		if !slices.Equal(got, want) {
			t.Fatalf("requiredBridgeUnits = %v, want %v", got, want)
		}
	})

	t.Run("caller_level_inactive_egress_stays_eligible_and_inconclusive", func(t *testing.T) {
		// Host egress config authorizes a route for demo (hasEgress=true), while
		// app_demo_egress.service remains inactive/uninspectable across retry.
		m := &manifest.Manifest{App: "demo"}
		var attempts int
		checked, res := checkAppNetNSParityWith(
			t.Context(),
			"demo",
			state.SlotBlue,
			m,
			true,
			func(context.Context) error { return nil },
			func(_ context.Context, units []string) parityObservation {
				attempts++
				if !slices.Contains(units, egressSvc) {
					t.Fatalf("expected egress unit %s in required units %v", egressSvc, units)
				}
				return parityObservation{
					BridgeName: "podman1",
					Pre: []ContainerIdentity{
						{Unit: webBlue, ContainerID: "web-1", PID: 101, NetNSInode: 1001},
					},
					Post: []ContainerIdentity{
						{Unit: webBlue, ContainerID: "web-1", PID: 101, NetNSInode: 1001},
					},
					Err: errors.New("inspect systemd-app_demo_egress: container not running"),
				}
			},
		)
		if !checked {
			t.Fatal("expected app with host-authorized egress to remain eligible (checked=true)")
		}
		if res.Verdict != ParityInconclusive {
			t.Fatalf("verdict = %s (%s), want %s", res.Verdict, res.Reason, ParityInconclusive)
		}
		if attempts != 2 {
			t.Fatalf("attempts = %d, want 2 (initial + 1 retry)", attempts)
		}
	})
}

func TestNetNSHelperJSONFraming(t *testing.T) {
	want := netnsHelperResponse{
		Containers: []ContainerNetInfo{
			{
				Unit:          "app_demo_web-blue.service",
				ContainerID:   "abc123",
				PID:           42,
				NetNSInode:    12345,
				Eth0IfLink:    7,
				HasEth0IfLink: true,
			},
		},
	}
	rawJSON, err := json.Marshal(want)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	stdout := "=== RUN   TestNetNSParityHelper\n" +
		frameNetNSHelperJSON(rawJSON) +
		"--- PASS: TestNetNSParityHelper (0.01s)\nPASS\n"

	got, err := decodeNetNSHelperResponse([]byte(stdout))
	if err != nil {
		t.Fatalf("decodeNetNSHelperResponse: %v", err)
	}
	if len(got.Containers) != 1 || got.Containers[0] != want.Containers[0] {
		t.Fatalf("decoded = %+v, want %+v", got.Containers, want.Containers)
	}

	for _, tc := range []struct {
		name string
		raw  string
	}{
		{name: "missing_markers", raw: "PASS\n"},
		{name: "missing_end_marker", raw: netnsHelperJSONBegin + "\n{}\n"},
		{name: "empty_payload", raw: netnsHelperJSONBegin + "\n   \n" + netnsHelperJSONEnd + "\n"},
		{name: "invalid_json", raw: netnsHelperJSONBegin + "\n{not-json\n" + netnsHelperJSONEnd + "\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := decodeNetNSHelperResponse([]byte(tc.raw)); err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
		})
	}
}

func TestFormatParityReport(t *testing.T) {
	report := FormatParityReport(ParityResult{
		App:             "demo",
		BridgeName:      "podman1",
		Verdict:         ParitySplitBrain,
		Reason:          "confirmed persistent split",
		RequiredUnits:   []string{"app_demo_web-blue.service", "app_demo_addon-redis.service"},
		MatchedParentNS: map[string]uint64{"app_demo_web-blue.service": 9001, "app_demo_addon-redis.service": 9002},
		SeparatedPairs:  []UnitPair{{First: "app_demo_addon-redis.service", Second: "app_demo_web-blue.service"}},
		Pre: []ContainerIdentity{
			{Unit: "app_demo_web-blue.service", ContainerID: "web-1", PID: 101, NetNSInode: 1001},
		},
		Post: []ContainerIdentity{
			{Unit: "app_demo_web-blue.service", ContainerID: "web-1", PID: 101, NetNSInode: 1001},
		},
		Containers: []ContainerNetInfo{
			{Unit: "app_demo_web-blue.service", PID: 101, NetNSInode: 1001, Eth0IfLink: 7, HasEth0IfLink: true},
		},
		BridgeNamespaces: []BridgeNSInfo{
			{
				NetNSInode: 9001,
				Label:      "live",
				Complete:   true,
				BridgeName: "podman1",
				BridgeVeths: []BridgeVeth{
					{Name: "veth0", Master: "podman1", IfIndex: 7, PeerNetNSID: 0, HasPeerNetNSID: true},
				},
				ResolvedPeerNSIDs: map[uint64]int32{1001: 0},
			},
		},
	})
	for _, want := range []string{"bridge_name: podman1", "verdict: split_brain", "matched_parent_ns=9001", "veth name=veth0"} {
		if !strings.Contains(report, want) {
			t.Fatalf("report missing %q:\n%s", want, report)
		}
	}
}
