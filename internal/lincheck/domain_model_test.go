package lincheck

import (
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/anishathalye/porcupine"
)

// Acceptance Gate #1: Leaked claim after acknowledged release must FAIL (VerdictIllegal).
// Without PhaseProgress, Porcupine could linearize release before claim and falsely pass.
func TestDomainGate1_LeakedClaimAfterRelease(t *testing.T) {
	t.Parallel()

	leakedHistory := DomainHistory{
		SchemaVersion: SchemaVersion,
		Model:         ModelDomainClaim,
		Eligibility:   EligibilityEligible,
		InitialState:  DomainSnapshot{},
		Operations: []DomainOp{
			{
				OpID:        1,
				ParentOp:    100,
				Phase:       1,
				App:         "app-a",
				Op:          OpDomainClaim,
				Call:        1,
				Return:      2,
				ExitCode:    1,
				Disposition: DomainReleased,
				ClaimID:     "claim-1",
				Domains:     []string{"a.example.com"},
			},
			{
				OpID:        2,
				ParentOp:    100,
				Phase:       2,
				App:         "app-a",
				Op:          OpDomainRelease,
				Call:        1,
				Return:      2,
				ExitCode:    1,
				Disposition: DomainReleased,
				ClaimID:     "claim-1",
			},
			{
				OpID:   3,
				Op:     OpDomainObserve,
				Call:   3,
				Return: 3,
				Observed: &DomainSnapshot{
					Pending: map[string]PendingClaimSnapshot{
						"claim-1": {App: "app-a", Domains: []string{"a.example.com"}},
					},
				},
			},
		},
	}

	verdict, err := CheckDomainHistory(&leakedHistory, DefaultTimeout)
	if err != nil {
		t.Fatalf("CheckDomainHistory unexpected error: %v", err)
	}
	if verdict != VerdictIllegal {
		t.Fatalf("leaked claim after release: got %q, want %q", verdict, VerdictIllegal)
	}

	// Same rule for ReleaseDomainClaim ErrDirSync: rename already removed the claim on this boot.
	dirSyncLeaked := leakedHistory
	dirSyncLeaked.Operations = append([]DomainOp(nil), leakedHistory.Operations...)
	dirSyncLeaked.Operations[1].DurabilityUncertain = true
	verdict, err = CheckDomainHistory(&dirSyncLeaked, DefaultTimeout)
	if err != nil {
		t.Fatalf("CheckDomainHistory (ErrDirSync leaked) unexpected error: %v", err)
	}
	if verdict != VerdictIllegal {
		t.Fatalf("leaked claim after ErrDirSync release: got %q, want %q", verdict, VerdictIllegal)
	}

	// Positive twin: trailing snapshot is empty after acknowledged release -> VerdictLinearizable.
	cleanHistory := leakedHistory
	cleanHistory.Operations = append([]DomainOp(nil), leakedHistory.Operations...)
	cleanHistory.Operations[2].Observed = &DomainSnapshot{}
	verdict, err = CheckDomainHistory(&cleanHistory, DefaultTimeout)
	if err != nil {
		t.Fatalf("CheckDomainHistory (clean twin) unexpected error: %v", err)
	}
	if verdict != VerdictLinearizable {
		t.Fatalf("clean release twin: got %q, want %q", verdict, VerdictLinearizable)
	}

	// cleanup_unknown forks [retained, released]: both empty and retained pass; unrelated claim fails.
	for _, tc := range []struct {
		name     string
		observed DomainSnapshot
		want     Verdict
	}{
		{
			name:     "cleanup_unknown_released",
			observed: DomainSnapshot{},
			want:     VerdictLinearizable,
		},
		{
			name: "cleanup_unknown_retained",
			observed: DomainSnapshot{
				Pending: map[string]PendingClaimSnapshot{
					"claim-1": {App: "app-a", Domains: []string{"a.example.com"}},
				},
			},
			want: VerdictLinearizable,
		},
		{
			name: "cleanup_unknown_unrelated_claim",
			observed: DomainSnapshot{
				Pending: map[string]PendingClaimSnapshot{
					"claim-other": {App: "app-b", Domains: []string{"b.example.com"}},
				},
			},
			want: VerdictIllegal,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := leakedHistory
			h.Operations = append([]DomainOp(nil), leakedHistory.Operations...)
			h.Operations[0].Disposition = DomainCleanupUnknown
			h.Operations[1].Disposition = DomainCleanupUnknown
			obs := tc.observed
			h.Operations[2].Observed = &obs
			got, err := CheckDomainHistory(&h, DefaultTimeout)
			if err != nil {
				t.Fatalf("CheckDomainHistory unexpected error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("%s: got %q, want %q", tc.name, got, tc.want)
			}
		})
	}
}

// Acceptance Gate #2: Caller exit-0 vs. internal rejected mismatch must FAIL pre-replay
// validation (VerdictIllegal), while non-zero exit + post-commit warning passes.
func TestDomainGate2_CallerContractValidation(t *testing.T) {
	t.Parallel()

	t.Run("exit_0_with_meta_rejected_fails_pre_replay", func(t *testing.T) {
		h := DomainHistory{
			SchemaVersion: SchemaVersion,
			Model:         ModelDomainClaim,
			Eligibility:   EligibilityEligible,
			InitialState:  DomainSnapshot{},
			Operations: []DomainOp{
				{
					OpID:            1,
					App:             "app-a",
					Op:              OpDomainClaim,
					Call:            1,
					Return:          2,
					ExitCode:        0,
					Disposition:     DomainNotAttempted,
					MetaDisposition: MetaRejected,
				},
			},
		}
		verdict, err := CheckDomainHistory(&h, DefaultTimeout)
		if err != nil {
			t.Fatalf("CheckDomainHistory unexpected error: %v", err)
		}
		if verdict != VerdictIllegal {
			t.Fatalf("exit 0 + meta rejected: got %q, want %q", verdict, VerdictIllegal)
		}
	})

	t.Run("exit_0_with_domain_conflict_fails_pre_replay", func(t *testing.T) {
		h := DomainHistory{
			SchemaVersion: SchemaVersion,
			Model:         ModelDomainClaim,
			Eligibility:   EligibilityEligible,
			InitialState:  DomainSnapshot{Committed: map[string]string{"a.example.com": "app-a"}},
			Operations: []DomainOp{
				{
					OpID:        1,
					App:         "app-b",
					Op:          OpDomainClaim,
					Call:        1,
					Return:      2,
					ExitCode:    0,
					Disposition: DomainConflict,
					Domains:     []string{"a.example.com"},
				},
			},
		}
		verdict, err := CheckDomainHistory(&h, DefaultTimeout)
		if err != nil {
			t.Fatalf("CheckDomainHistory unexpected error: %v", err)
		}
		if verdict != VerdictIllegal {
			t.Fatalf("exit 0 + domain conflict: got %q, want %q", verdict, VerdictIllegal)
		}
	})

	t.Run("nonzero_exit_with_post_commit_warning_passes", func(t *testing.T) {
		h := DomainHistory{
			SchemaVersion: SchemaVersion,
			Model:         ModelDomainClaim,
			Eligibility:   EligibilityEligible,
			InitialState:  DomainSnapshot{},
			Operations: []DomainOp{
				{
					OpID:            1,
					ParentOp:        10,
					Phase:           1,
					App:             "app-a",
					Op:              OpDomainClaim,
					Call:            1,
					Return:          2,
					ExitCode:        1,
					Disposition:     DomainSynced,
					MetaDisposition: MetaNewReleasePublished,
					ClaimID:         "c1",
					Domains:         []string{"a.example.com"},
				},
				{
					OpID:            2,
					ParentOp:        10,
					Phase:           2,
					App:             "app-a",
					Op:              OpDomainSync,
					Call:            1,
					Return:          2,
					ExitCode:        1,
					Disposition:     DomainSynced,
					MetaDisposition: MetaNewReleasePublished,
					ClaimID:         "c1",
					Domains:         []string{"a.example.com"},
				},
			},
			FinalObservation: &DomainSnapshot{
				Committed: map[string]string{"a.example.com": "app-a"},
			},
		}
		verdict, err := CheckDomainHistory(&h, DefaultTimeout)
		if err != nil {
			t.Fatalf("CheckDomainHistory unexpected error: %v", err)
		}
		if verdict != VerdictLinearizable {
			t.Fatalf("non-zero exit + post-commit warning: got %q, want %q", verdict, VerdictLinearizable)
		}
	})

	t.Run("standalone_release_exit_0_is_idempotent", func(t *testing.T) {
		h := DomainHistory{
			SchemaVersion: SchemaVersion,
			Model:         ModelDomainClaim,
			Eligibility:   EligibilityEligible,
			InitialState:  DomainSnapshot{},
			Operations: []DomainOp{
				{
					OpID:        1,
					ParentOp:    0,
					App:         "app-a",
					Op:          OpDomainRelease,
					Call:        1,
					Return:      2,
					ExitCode:    0,
					Disposition: DomainReleased,
					ClaimID:     "unknown-claim",
				},
			},
			FinalObservation: &DomainSnapshot{},
		}
		verdict, err := CheckDomainHistory(&h, DefaultTimeout)
		if err != nil {
			t.Fatalf("CheckDomainHistory unexpected error: %v", err)
		}
		if verdict != VerdictLinearizable {
			t.Fatalf("standalone release exit 0: got %q, want %q", verdict, VerdictLinearizable)
		}
	})

	t.Run("standalone_release_retained_and_cleanup_unknown_reject_exit_0", func(t *testing.T) {
		for _, disp := range []DomainDisposition{DomainRetained, DomainCleanupUnknown} {
			h := DomainHistory{
				SchemaVersion: SchemaVersion,
				Model:         ModelDomainClaim,
				Eligibility:   EligibilityEligible,
				InitialState:  DomainSnapshot{},
				Operations: []DomainOp{
					{
						OpID:        1,
						ParentOp:    0,
						App:         "app-a",
						Op:          OpDomainRelease,
						Call:        1,
						Return:      2,
						ExitCode:    0,
						Disposition: disp,
						ClaimID:     "unknown-claim",
					},
				},
				FinalObservation: &DomainSnapshot{},
			}
			verdict, err := CheckDomainHistory(&h, DefaultTimeout)
			if err != nil {
				t.Fatalf("CheckDomainHistory(%s): %v", disp, err)
			}
			if verdict != VerdictIllegal {
				t.Fatalf("standalone %s with exit 0: got %q, want %q", disp, verdict, VerdictIllegal)
			}
		}
	})

	t.Run("standalone_retained_release_preserves_pending_claim", func(t *testing.T) {
		initSnap := DomainSnapshot{
			Pending: map[string]PendingClaimSnapshot{
				"c1": {App: "app-a", Domains: []string{"a.example.com"}},
			},
		}
		kept := DomainHistory{
			SchemaVersion: SchemaVersion,
			Model:         ModelDomainClaim,
			Eligibility:   EligibilityEligible,
			InitialState:  initSnap,
			Operations: []DomainOp{
				{
					OpID:        1,
					ParentOp:    0,
					App:         "app-a",
					Op:          OpDomainRelease,
					Call:        1,
					Return:      2,
					ExitCode:    1,
					Disposition: DomainRetained,
					ClaimID:     "c1",
				},
			},
			FinalObservation: &initSnap,
		}
		if v, err := CheckDomainHistory(&kept, DefaultTimeout); err != nil || v != VerdictLinearizable {
			t.Fatalf("retained release keeping claim: got (%q, %v), want %q", v, err, VerdictLinearizable)
		}

		dropped := kept
		dropped.FinalObservation = &DomainSnapshot{}
		if v, err := CheckDomainHistory(&dropped, DefaultTimeout); err != nil || v != VerdictIllegal {
			t.Fatalf("retained release dropping claim: got (%q, %v), want %q", v, err, VerdictIllegal)
		}
	})

	t.Run("conflict_does_not_advance_phase_progress", func(t *testing.T) {
		initSnap := DomainSnapshot{
			Committed: map[string]string{"a.example.com": "app-b"},
		}
		h := DomainHistory{
			SchemaVersion: SchemaVersion,
			Model:         ModelDomainClaim,
			Eligibility:   EligibilityEligible,
			InitialState:  initSnap,
			Operations: []DomainOp{
				{
					OpID:        1,
					ParentOp:    7,
					Phase:       1,
					App:         "app-a",
					Op:          OpDomainClaim,
					Call:        1,
					Return:      2,
					ExitCode:    1,
					Disposition: DomainConflict,
					Domains:     []string{"a.example.com"},
				},
				{
					OpID:        2,
					ParentOp:    7,
					Phase:       2,
					App:         "app-a",
					Op:          OpDomainRelease,
					Call:        1,
					Return:      2,
					ExitCode:    1,
					Disposition: DomainReleased,
				},
			},
			FinalObservation: &initSnap,
		}
		if v, err := CheckDomainHistory(&h, DefaultTimeout); err != nil || v != VerdictIllegal {
			t.Fatalf("conflict advancing phase to enable release: got (%q, %v), want %q", v, err, VerdictIllegal)
		}
	})

	t.Run("exit_0_durability_uncertain_meta_not_attempted_and_zero_phase_rejected", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			op   DomainOp
		}{
			{
				name: "exit_0_durability_uncertain",
				op: DomainOp{
					OpID: 1, App: "app-a", Op: OpDomainRelease, Call: 1, Return: 2,
					ExitCode: 0, Disposition: DomainReleased, DurabilityUncertain: true, ClaimID: "c1",
				},
			},
			{
				name: "exit_0_meta_not_attempted",
				op: DomainOp{
					OpID: 1, App: "app-a", Op: OpDomainClaim, Call: 1, Return: 2,
					ExitCode: 0, Disposition: DomainSynced, MetaDisposition: MetaNotAttempted, ClaimID: "c1", Domains: []string{"a.example.com"},
				},
			},
			{
				name: "parent_op_without_phase",
				op: DomainOp{
					OpID: 1, ParentOp: 7, Phase: 0, App: "app-a", Op: OpDomainClaim, Call: 1, Return: 2,
					ExitCode: 0, Disposition: DomainSynced, ClaimID: "c1", Domains: []string{"a.example.com"},
				},
			},
		} {
			h := DomainHistory{
				SchemaVersion: SchemaVersion,
				Model:         ModelDomainClaim,
				Eligibility:   EligibilityEligible,
				InitialState:  DomainSnapshot{},
				Operations:    []DomainOp{tc.op},
			}
			if v, err := CheckDomainHistory(&h, DefaultTimeout); err != nil || v != VerdictIllegal {
				t.Fatalf("%s: got (%q, %v), want %q", tc.name, v, err, VerdictIllegal)
			}
		}
	})
}

// Acceptance Gate #3: Old/new hostname rejection sequence (must PASS) + negative twin (must FAIL)
// + double-ack synced deploys (must FAIL).
func TestDomainGate3_OldNewHostnameRejection(t *testing.T) {
	t.Parallel()

	baseOps := func(cCall, cReturn int64) DomainHistory {
		return DomainHistory{
			SchemaVersion: SchemaVersion,
			Model:         ModelDomainClaim,
			Eligibility:   EligibilityEligible,
			InitialState: DomainSnapshot{
				Committed: map[string]string{"old.example.com": "app-a"},
			},
			Operations: []DomainOp{
				// App A moves from old -> new over [1, 6].
				{
					OpID:        1,
					ParentOp:    1,
					Phase:       1,
					ClientID:    0,
					App:         "app-a",
					Op:          OpDomainClaim,
					Call:        1,
					Return:      6,
					Disposition: DomainSynced,
					ClaimID:     "claim-a",
					Domains:     []string{"new.example.com"},
				},
				{
					OpID:        2,
					ParentOp:    1,
					Phase:       2,
					ClientID:    0,
					App:         "app-a",
					Op:          OpDomainSync,
					Call:        1,
					Return:      6,
					Disposition: DomainSynced,
					ClaimID:     "claim-a",
					Domains:     []string{"new.example.com"},
				},
				// Sibling B rejected on new over [2, 3].
				{
					OpID:        3,
					ClientID:    1,
					App:         "app-b",
					Op:          OpDomainClaim,
					Call:        2,
					Return:      3,
					ExitCode:    1,
					Disposition: DomainConflict,
					Domains:     []string{"new.example.com"},
				},
				// Sibling C rejected on old over [cCall, cReturn].
				{
					OpID:        4,
					ClientID:    2,
					App:         "app-c",
					Op:          OpDomainClaim,
					Call:        cCall,
					Return:      cReturn,
					ExitCode:    1,
					Disposition: DomainConflict,
					Domains:     []string{"old.example.com"},
				},
			},
			FinalObservation: &DomainSnapshot{
				Committed: map[string]string{"new.example.com": "app-a"},
			},
		}
	}

	t.Run("overlapping_B_then_C_passes", func(t *testing.T) {
		// B.Return (3) < C.Call (4) and C.Call (4) < A.Return (6).
		h := baseOps(4, 5)
		verdict, err := CheckDomainHistory(&h, DefaultTimeout)
		if err != nil {
			t.Fatalf("CheckDomainHistory unexpected error: %v", err)
		}
		if verdict != VerdictLinearizable {
			t.Fatalf("old/new rejection sequence: got %q, want %q", verdict, VerdictLinearizable)
		}
	})

	t.Run("negative_twin_C_after_A_returns_fails", func(t *testing.T) {
		// C.Call (7) > A.Return (6): old.example.com is no longer owned, so rejecting it is illegal.
		h := baseOps(7, 8)
		verdict, err := CheckDomainHistory(&h, DefaultTimeout)
		if err != nil {
			t.Fatalf("CheckDomainHistory unexpected error: %v", err)
		}
		if verdict != VerdictIllegal {
			t.Fatalf("negative twin (C after A): got %q, want %q", verdict, VerdictIllegal)
		}
	})

	t.Run("double_ack_same_hostname_fails", func(t *testing.T) {
		h := DomainHistory{
			SchemaVersion: SchemaVersion,
			Model:         ModelDomainClaim,
			Eligibility:   EligibilityEligible,
			InitialState:  DomainSnapshot{},
			Operations: []DomainOp{
				{
					OpID: 1, ParentOp: 1, Phase: 1, ClientID: 0, App: "app-a",
					Op: OpDomainClaim, Call: 1, Return: 4, Disposition: DomainSynced,
					ClaimID: "ca", Domains: []string{"race.example.com"},
				},
				{
					OpID: 2, ParentOp: 1, Phase: 2, ClientID: 0, App: "app-a",
					Op: OpDomainSync, Call: 1, Return: 4, Disposition: DomainSynced,
					ClaimID: "ca", Domains: []string{"race.example.com"},
				},
				{
					OpID: 3, ParentOp: 2, Phase: 1, ClientID: 1, App: "app-b",
					Op: OpDomainClaim, Call: 2, Return: 5, Disposition: DomainSynced,
					ClaimID: "cb", Domains: []string{"race.example.com"},
				},
				{
					OpID: 4, ParentOp: 2, Phase: 2, ClientID: 1, App: "app-b",
					Op: OpDomainSync, Call: 2, Return: 5, Disposition: DomainSynced,
					ClaimID: "cb", Domains: []string{"race.example.com"},
				},
			},
		}
		verdict, err := CheckDomainHistory(&h, DefaultTimeout)
		if err != nil {
			t.Fatalf("CheckDomainHistory unexpected error: %v", err)
		}
		if verdict != VerdictIllegal {
			t.Fatalf("double-ack synced deploys: got %q, want %q", verdict, VerdictIllegal)
		}
	})
}

// Acceptance Gate #8: Zero-models-checked never passes, and JSON round-trip via
// encoding/json/v2 preserves VerdictIllegal on a failing multiphase history.
func TestDomainGate8_ZeroModelsAndJSONRoundTrip(t *testing.T) {
	t.Parallel()

	t.Run("zero_ops_rejected_by_checkers", func(t *testing.T) {
		if _, err := CheckModel(DomainClaimModel(DomainSnapshot{}), nil, DefaultTimeout); !errors.Is(err, ErrEmptyOperations) {
			t.Fatalf("CheckModel(nil): got err=%v, want %v", err, ErrEmptyOperations)
		}
		h := DomainHistory{SchemaVersion: SchemaVersion, Model: ModelDomainClaim}
		if _, err := CheckDomainHistory(&h, DefaultTimeout); !errors.Is(err, ErrEmptyOperations) {
			t.Fatalf("CheckDomainHistory(empty): got err=%v, want %v", err, ErrEmptyOperations)
		}
	})

	t.Run("aggregate_burst_zero_models_is_not_checked", func(t *testing.T) {
		res := AggregateBurst([]ModelRun{
			{OpCount: 0},
			{OpCount: 0},
		})
		if res.Eligibility != EligibilityNotChecked {
			t.Fatalf("Eligibility = %q, want %q", res.Eligibility, EligibilityNotChecked)
		}
		if res.IneligibleReason != NotCheckedNoModeledOps {
			t.Fatalf("IneligibleReason = %q, want %q", res.IneligibleReason, NotCheckedNoModeledOps)
		}
		if res.Verdict != "" {
			t.Fatalf("Verdict = %q, want empty", res.Verdict)
		}
	})

	t.Run("aggregate_burst_verdict_precedence", func(t *testing.T) {
		res := AggregateBurst([]ModelRun{
			{OpCount: 3, Verdict: VerdictLinearizable},
			{OpCount: 2, Verdict: VerdictInconclusive},
		})
		if res.Verdict != VerdictInconclusive {
			t.Fatalf("linearizable + inconclusive: got %q, want %q", res.Verdict, VerdictInconclusive)
		}
		res = AggregateBurst([]ModelRun{
			{OpCount: 3, Verdict: VerdictInconclusive},
			{OpCount: 2, Verdict: VerdictIllegal},
		})
		if res.Verdict != VerdictIllegal {
			t.Fatalf("inconclusive + illegal: got %q, want %q", res.Verdict, VerdictIllegal)
		}
	})

	t.Run("json_v2_round_trip_preserves_multiphase_illegal", func(t *testing.T) {
		obsSnap := DomainSnapshot{
			Pending: map[string]PendingClaimSnapshot{
				"c42": {App: "app-a", Domains: []string{"rt.example.com"}},
			},
		}
		orig := DomainHistory{
			SchemaVersion: SchemaVersion,
			Model:         ModelDomainClaim,
			Eligibility:   EligibilityEligible,
			InitialState:  DomainSnapshot{},
			Operations: []DomainOp{
				{
					OpID: 1, ParentOp: 42, Phase: 1, App: "app-a",
					Op: OpDomainClaim, Call: 1, Return: 2, ExitCode: 1,
					Disposition: DomainReleased, ClaimID: "c42", Domains: []string{"RT.Example.COM"},
				},
				{
					OpID: 2, ParentOp: 42, Phase: 2, App: "app-a",
					Op: OpDomainRelease, Call: 1, Return: 2, ExitCode: 1,
					Disposition: DomainReleased, DurabilityUncertain: true, ClaimID: "c42",
				},
				{
					OpID: 3, Op: OpDomainObserve, Call: 3, Return: 3, Observed: &obsSnap,
				},
			},
			FinalObservation: &obsSnap,
		}

		v1, err := CheckDomainHistory(&orig, DefaultTimeout)
		if err != nil {
			t.Fatalf("initial CheckDomainHistory error: %v", err)
		}
		if v1 != VerdictIllegal {
			t.Fatalf("initial verdict = %q, want %q", v1, VerdictIllegal)
		}

		raw, err := MarshalDomainHistory(orig)
		if err != nil {
			t.Fatalf("MarshalDomainHistory: %v", err)
		}
		decoded, err := UnmarshalDomainHistory(raw)
		if err != nil {
			t.Fatalf("UnmarshalDomainHistory: %v", err)
		}
		if !reflect.DeepEqual(decoded, orig) {
			t.Fatalf("JSON round-trip lost fields:\ngot:  %+v\nwant: %+v", decoded, orig)
		}
		decoded.Verdict = ""
		v2, err := CheckDomainHistory(&decoded, DefaultTimeout)
		if err != nil {
			t.Fatalf("replayed CheckDomainHistory error: %v", err)
		}
		if v2 != VerdictIllegal {
			t.Fatalf("replayed verdict = %q, want %q", v2, VerdictIllegal)
		}
	})
}

func TestForcedTimeoutReturnsInconclusive(t *testing.T) {
	t.Parallel()

	// Test-only slow Step + short timeout verifies Porcupine Unknown maps to VerdictInconclusive.
	slowModel := &porcupine.NondeterministicModel{
		Init: func() []any { return []any{0} },
		Equal: func(s1, s2 any) bool {
			a, ok1 := s1.(int)
			b, ok2 := s2.(int)
			return ok1 && ok2 && a == b
		},
		Step: func(state any, input any, _ any) []any {
			time.Sleep(15 * time.Millisecond)
			n, ok1 := state.(int)
			in, ok2 := input.(int)
			if !ok1 || !ok2 || in == -1 {
				return nil
			}
			return []any{n + 1}
		},
	}

	// Overlapping ops with an unsatisfiable op force exploration long enough to trip the 20ms timeout.
	ops := make([]porcupine.Operation, 0, 8)
	for i := range 7 {
		ops = append(ops, porcupine.Operation{ClientId: i, Input: i, Call: 1, Return: 10})
	}
	ops = append(ops, porcupine.Operation{ClientId: 7, Input: -1, Call: 1, Return: 10})

	verdict, err := CheckModel(slowModel, ops, 20*time.Millisecond)
	if err != nil {
		t.Fatalf("CheckModel unexpected error: %v", err)
	}
	if verdict != VerdictInconclusive {
		t.Fatalf("forced timeout verdict = %q, want %q", verdict, VerdictInconclusive)
	}
}
