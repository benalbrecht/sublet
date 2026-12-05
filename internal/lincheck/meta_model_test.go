package lincheck

import (
	"testing"

	"github.com/benalbrecht/sublet/internal/state"
)

// Acceptance Gate #4: Secret / deploy rejected between purge admission and finalization.
func TestMetaGate4_PurgeAdmissionGapAndNegativeTwin(t *testing.T) {
	t.Parallel()

	t.Run("secret_rejected_during_purge_passes", func(t *testing.T) {
		h := MetaHistory{
			SchemaVersion: SchemaVersion,
			Model:         ModelAppMeta,
			Eligibility:   EligibilityEligible,
			App:           "app-a",
			InitialState: MetaSnapshot{
				Exists:          true,
				Status:          state.StatusRunning,
				ActiveReleaseID: "000001",
				Releases:        []string{"000001"},
				ActiveSecrets:   map[string]string{},
			},
			Operations: []MetaOp{
				{OpID: 1, ParentOp: 10, Phase: 1, ClientID: 0, App: "app-a", Op: OpMetaPurgeAdmit, Call: 1, Return: 4},
				{OpID: 2, ParentOp: 10, Phase: 2, ClientID: 0, App: "app-a", Op: OpMetaPurgeFinalize, Call: 1, Return: 4},
				{
					OpID: 3, ClientID: 1, App: "app-a", Op: OpMetaSecretSet,
					Call: 2, Return: 3, ExitCode: 1, Disposition: MetaPurgingRejected,
					SecretKey: "API_KEY", SecretVersionToken: "sublet-app-a-API_KEY-v1",
				},
			},
			FinalObservation: &MetaSnapshot{Exists: false},
		}
		verdict, err := CheckMetaHistory(&h, DefaultTimeout)
		if err != nil {
			t.Fatalf("CheckMetaHistory: %v", err)
		}
		if verdict != VerdictLinearizable {
			t.Fatalf("secret rejected during purge: got %q, want %q", verdict, VerdictLinearizable)
		}
	})

	t.Run("negative_twin_secret_rejected_before_purge_fails", func(t *testing.T) {
		// secret.Return (2) < purge.Call (3) -> StatusPurging not yet admitted.
		h := MetaHistory{
			SchemaVersion: SchemaVersion,
			Model:         ModelAppMeta,
			Eligibility:   EligibilityEligible,
			App:           "app-a",
			InitialState: MetaSnapshot{
				Exists:        true,
				Status:        state.StatusRunning,
				ActiveSecrets: map[string]string{},
			},
			Operations: []MetaOp{
				{
					OpID: 1, ClientID: 1, App: "app-a", Op: OpMetaSecretSet,
					Call: 1, Return: 2, ExitCode: 1, Disposition: MetaPurgingRejected,
					SecretKey: "API_KEY", SecretVersionToken: "sublet-app-a-API_KEY-v1",
				},
				{OpID: 2, ParentOp: 10, Phase: 1, ClientID: 0, App: "app-a", Op: OpMetaPurgeAdmit, Call: 3, Return: 5},
				{OpID: 3, ParentOp: 10, Phase: 2, ClientID: 0, App: "app-a", Op: OpMetaPurgeFinalize, Call: 3, Return: 5},
			},
			FinalObservation: &MetaSnapshot{Exists: false},
		}
		verdict, err := CheckMetaHistory(&h, DefaultTimeout)
		if err != nil {
			t.Fatalf("CheckMetaHistory: %v", err)
		}
		if verdict != VerdictIllegal {
			t.Fatalf("secret rejected before purge: got %q, want %q", verdict, VerdictIllegal)
		}
	})

	t.Run("absent_deploy_allocates_then_purging_rejected_passes", func(t *testing.T) {
		// Linearizes as: meta_allocate -> purge_admit -> purging_rejected -> purge_finalize.
		h := MetaHistory{
			SchemaVersion: SchemaVersion,
			Model:         ModelAppMeta,
			Eligibility:   EligibilityEligible,
			App:           "app-a",
			InitialState:  MetaSnapshot{Exists: false},
			Operations: []MetaOp{
				{OpID: 1, ParentOp: 20, Phase: 1, ClientID: 0, App: "app-a", Op: OpMetaAllocate, Call: 1, Return: 4, ExitCode: 1},
				{OpID: 2, ParentOp: 20, Phase: 2, ClientID: 0, App: "app-a", Op: OpMetaDeploy, Call: 1, Return: 4, ExitCode: 1, Disposition: MetaPurgingRejected},
				{OpID: 3, ParentOp: 30, Phase: 1, ClientID: 1, App: "app-a", Op: OpMetaPurgeAdmit, Call: 2, Return: 5},
				{OpID: 4, ParentOp: 30, Phase: 2, ClientID: 1, App: "app-a", Op: OpMetaPurgeFinalize, Call: 2, Return: 5},
			},
			FinalObservation: &MetaSnapshot{Exists: false},
		}
		verdict, err := CheckMetaHistory(&h, DefaultTimeout)
		if err != nil {
			t.Fatalf("CheckMetaHistory: %v", err)
		}
		if verdict != VerdictLinearizable {
			t.Fatalf("meta_allocate -> purge_admit -> purging_rejected -> purge_finalize: got %q, want %q", verdict, VerdictLinearizable)
		}
	})
}

// Acceptance Gate #5: Same-boot SaveMeta ErrDirSync (deploy & failed recreate twins).
func TestMetaGate5_SameBootSaveMetaErrDirSync(t *testing.T) {
	t.Parallel()

	initial := MetaSnapshot{
		Exists:          true,
		Status:          state.StatusRunning,
		ActiveReleaseID: "000001",
		Releases:        []string{"000001"},
		ActiveSecrets:   map[string]string{},
	}

	t.Run("deploy_err_dir_sync_must_show_new_release", func(t *testing.T) {
		stale := MetaHistory{
			SchemaVersion: SchemaVersion,
			Model:         ModelAppMeta,
			Eligibility:   EligibilityEligible,
			App:           "app-a",
			InitialState:  initial,
			Operations: []MetaOp{
				{
					OpID: 1, ClientID: 0, App: "app-a", Op: OpMetaDeploy,
					Call: 1, Return: 2, ExitCode: 1,
					Disposition: MetaNewReleasePublished, DurabilityUncertain: true,
					ReleaseID: "000002",
				},
				{OpID: 2, ClientID: 1, App: "app-a", Op: OpMetaObserve, Call: 3, Return: 3, Observed: &initial},
			},
		}
		if v, err := CheckMetaHistory(&stale, DefaultTimeout); err != nil || v != VerdictIllegal {
			t.Fatalf("deploy ErrDirSync stale read: got (%q, %v), want %q", v, err, VerdictIllegal)
		}

		renamed := MetaSnapshot{
			Exists:          true,
			Status:          state.StatusRunning,
			ActiveReleaseID: "000002",
			Releases:        []string{"000002", "000001"},
			ActiveSecrets:   map[string]string{},
		}
		fresh := stale
		fresh.Operations = append([]MetaOp(nil), stale.Operations...)
		fresh.Operations[1].Observed = &renamed
		if v, err := CheckMetaHistory(&fresh, DefaultTimeout); err != nil || v != VerdictLinearizable {
			t.Fatalf("deploy ErrDirSync renamed read: got (%q, %v), want %q", v, err, VerdictLinearizable)
		}
	})

	t.Run("failed_recreate_err_dir_sync_must_show_failed_and_old_ring", func(t *testing.T) {
		stale := MetaHistory{
			SchemaVersion: SchemaVersion,
			Model:         ModelAppMeta,
			Eligibility:   EligibilityEligible,
			App:           "app-a",
			InitialState:  initial,
			Operations: []MetaOp{
				{
					OpID: 1, ClientID: 0, App: "app-a", Op: OpMetaDeploy,
					Call: 1, Return: 2, ExitCode: 1,
					Disposition: MetaFailedStatusPublished, DurabilityUncertain: true,
				},
				{OpID: 2, ClientID: 1, App: "app-a", Op: OpMetaObserve, Call: 3, Return: 3, Observed: &initial},
			},
		}
		if v, err := CheckMetaHistory(&stale, DefaultTimeout); err != nil || v != VerdictIllegal {
			t.Fatalf("failed recreate ErrDirSync stale running read: got (%q, %v), want %q", v, err, VerdictIllegal)
		}

		failed := MetaSnapshot{
			Exists:          true,
			Status:          state.StatusFailed,
			ActiveReleaseID: "000001",
			Releases:        []string{"000001"},
			ActiveSecrets:   map[string]string{},
		}
		fresh := stale
		fresh.Operations = append([]MetaOp(nil), stale.Operations...)
		fresh.Operations[1].Observed = &failed
		if v, err := CheckMetaHistory(&fresh, DefaultTimeout); err != nil || v != VerdictLinearizable {
			t.Fatalf("failed recreate ErrDirSync StatusFailed+old ring: got (%q, %v), want %q", v, err, VerdictLinearizable)
		}
	})
}

// Acceptance Gate #6: Ambiguous disconnect (confirmed dead writer, known version token).
func TestMetaGate6_AmbiguousDisconnectSecretSet(t *testing.T) {
	t.Parallel()

	const token = "sublet-app-a-API_KEY-deadbeef"
	cases := []struct {
		name     string
		observed MetaSnapshot
		want     Verdict
	}{
		{
			name:     "still_absent",
			observed: MetaSnapshot{Exists: false},
			want:     VerdictLinearizable,
		},
		{
			name: "allocated_without_key",
			observed: MetaSnapshot{
				Exists:        true,
				Status:        state.StatusUndeployed,
				ActiveSecrets: map[string]string{},
			},
			want: VerdictLinearizable,
		},
		{
			name: "allocated_with_submitted_token",
			observed: MetaSnapshot{
				Exists:        true,
				Status:        state.StatusUndeployed,
				ActiveSecrets: map[string]string{"API_KEY": token},
			},
			want: VerdictLinearizable,
		},
		{
			name: "unrelated_token_rejected",
			observed: MetaSnapshot{
				Exists:        true,
				Status:        state.StatusUndeployed,
				ActiveSecrets: map[string]string{"API_KEY": "sublet-app-a-API_KEY-unrelated"},
			},
			want: VerdictIllegal,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			obs := tc.observed
			h := MetaHistory{
				SchemaVersion: SchemaVersion,
				Model:         ModelAppMeta,
				Eligibility:   EligibilityEligible,
				App:           "app-a",
				InitialState:  MetaSnapshot{Exists: false},
				Operations: []MetaOp{
					{
						OpID: 1, ClientID: 0, App: "app-a", Op: OpMetaSecretSet,
						Call: 1, Return: 4, ExitCode: 137,
						Disposition:        MetaAmbiguousPublish,
						SecretKey:          "API_KEY",
						SecretVersionToken: token,
					},
				},
				FinalObservation: &obs,
			}
			got, err := CheckMetaHistory(&h, DefaultTimeout)
			if err != nil {
				t.Fatalf("CheckMetaHistory: %v", err)
			}
			if got != tc.want {
				t.Fatalf("%s: got %q, want %q", tc.name, got, tc.want)
			}
		})
	}
}

// A first deploy can publish meta.toml, lose it to a purge, and publish again
// before returning. All phases share one ParentOp in strict intra-call order.
func TestMetaReallocateAfterPurge(t *testing.T) {
	t.Parallel()

	published := MetaSnapshot{
		Exists:          true,
		Status:          state.StatusRunning,
		ActiveReleaseID: "000001",
		Releases:        []string{"000001"},
		ActiveSecrets:   map[string]string{},
	}
	h := MetaHistory{
		SchemaVersion: SchemaVersion,
		Model:         ModelAppMeta,
		Eligibility:   EligibilityEligible,
		App:           "app-a",
		InitialState:  MetaSnapshot{Exists: false},
		Operations: []MetaOp{
			{OpID: 1, ParentOp: 10, Phase: 1, ClientID: 0, App: "app-a", Op: OpMetaAllocate, Call: 1, Return: 6},
			{OpID: 2, ParentOp: 10, Phase: 2, ClientID: 0, App: "app-a", Op: OpMetaAllocate, Call: 1, Return: 6},
			{
				OpID: 3, ParentOp: 10, Phase: 3, ClientID: 0, App: "app-a", Op: OpMetaDeploy,
				Call: 1, Return: 6, Disposition: MetaNewReleasePublished, ReleaseID: "000001",
			},
			{OpID: 4, ParentOp: 20, Phase: 1, ClientID: 1, App: "app-a", Op: OpMetaPurgeAdmit, Call: 2, Return: 5},
			{OpID: 5, ParentOp: 20, Phase: 2, ClientID: 1, App: "app-a", Op: OpMetaPurgeFinalize, Call: 2, Return: 5},
		},
		FinalObservation: &published,
	}
	if v, err := CheckMetaHistory(&h, DefaultTimeout); err != nil || v != VerdictLinearizable {
		t.Fatalf("second generation after purge: got (%q, %v), want %q", v, err, VerdictLinearizable)
	}

	// Phase inversion forbidden: alloc2 -> deploy -> purge -> alloc1 cannot explain StatusUndeployed.
	lostRelease := h
	lostRelease.FinalObservation = &MetaSnapshot{
		Exists:        true,
		Status:        state.StatusUndeployed,
		ActiveSecrets: map[string]string{},
	}
	if v, err := CheckMetaHistory(&lostRelease, DefaultTimeout); err != nil || v != VerdictIllegal {
		t.Fatalf("phase inversion losing published release: got (%q, %v), want %q", v, err, VerdictIllegal)
	}

	// One allocate cannot sit on both sides of purge_finalize.
	h.Operations = []MetaOp{
		{OpID: 1, ParentOp: 10, Phase: 1, ClientID: 0, App: "app-a", Op: OpMetaAllocate, Call: 1, Return: 6},
		{
			OpID: 2, ParentOp: 10, Phase: 2, ClientID: 0, App: "app-a", Op: OpMetaDeploy,
			Call: 1, Return: 6, Disposition: MetaNewReleasePublished, ReleaseID: "000001",
		},
		{OpID: 3, ParentOp: 20, Phase: 1, ClientID: 1, App: "app-a", Op: OpMetaPurgeAdmit, Call: 2, Return: 5},
		{OpID: 4, ParentOp: 20, Phase: 2, ClientID: 1, App: "app-a", Op: OpMetaPurgeFinalize, Call: 2, Return: 5},
	}
	if v, err := CheckMetaHistory(&h, DefaultTimeout); err != nil || v != VerdictIllegal {
		t.Fatalf("single allocate republished after purge: got (%q, %v), want %q", v, err, VerdictIllegal)
	}
}

func TestMetaSecretReallocateAfterPurge(t *testing.T) {
	t.Parallel()

	const token = "sublet-app-a-API_KEY-deadbeef"
	final := MetaSnapshot{
		Exists:        true,
		Status:        state.StatusUndeployed,
		ActiveSecrets: map[string]string{"API_KEY": token},
	}
	h := MetaHistory{
		SchemaVersion: SchemaVersion,
		Model:         ModelAppMeta,
		Eligibility:   EligibilityEligible,
		App:           "app-a",
		InitialState:  MetaSnapshot{Exists: false},
		Operations: []MetaOp{
			{OpID: 1, ParentOp: 10, Phase: 1, ClientID: 0, App: "app-a", Op: OpMetaAllocate, Call: 1, Return: 6},
			{OpID: 2, ParentOp: 10, Phase: 2, ClientID: 0, App: "app-a", Op: OpMetaAllocate, Call: 1, Return: 6},
			{
				OpID: 3, ParentOp: 10, Phase: 3, ClientID: 0, App: "app-a", Op: OpMetaSecretSet,
				Call: 1, Return: 6, SecretKey: "API_KEY", SecretVersionToken: token,
			},
			{OpID: 4, ParentOp: 20, Phase: 1, ClientID: 1, App: "app-a", Op: OpMetaPurgeAdmit, Call: 2, Return: 5},
			{OpID: 5, ParentOp: 20, Phase: 2, ClientID: 1, App: "app-a", Op: OpMetaPurgeFinalize, Call: 2, Return: 5},
		},
		FinalObservation: &final,
	}
	if v, err := CheckMetaHistory(&h, DefaultTimeout); err != nil || v != VerdictLinearizable {
		t.Fatalf("secret set second generation: got (%q, %v), want %q", v, err, VerdictLinearizable)
	}

	// Phase inversion forbidden: alloc2 -> secret_set -> purge -> alloc1 cannot explain missing key.
	lostKey := h
	lostKey.FinalObservation = &MetaSnapshot{
		Exists:        true,
		Status:        state.StatusUndeployed,
		ActiveSecrets: map[string]string{},
	}
	if v, err := CheckMetaHistory(&lostKey, DefaultTimeout); err != nil || v != VerdictIllegal {
		t.Fatalf("secret phase inversion losing key: got (%q, %v), want %q", v, err, VerdictIllegal)
	}

	// One allocate cannot sit on both sides of purge_finalize (secret_set must not silently re-allocate).
	singleAlloc := h
	singleAlloc.Operations = []MetaOp{
		{OpID: 1, ParentOp: 10, Phase: 1, ClientID: 0, App: "app-a", Op: OpMetaAllocate, Call: 1, Return: 6},
		{
			OpID: 2, ParentOp: 10, Phase: 2, ClientID: 0, App: "app-a", Op: OpMetaSecretSet,
			Call: 1, Return: 6, SecretKey: "API_KEY", SecretVersionToken: token,
		},
		{OpID: 3, ParentOp: 20, Phase: 1, ClientID: 1, App: "app-a", Op: OpMetaPurgeAdmit, Call: 2, Return: 5},
		{OpID: 4, ParentOp: 20, Phase: 2, ClientID: 1, App: "app-a", Op: OpMetaPurgeFinalize, Call: 2, Return: 5},
	}
	if v, err := CheckMetaHistory(&singleAlloc, DefaultTimeout); err != nil || v != VerdictIllegal {
		t.Fatalf("single allocate secret_set after purge: got (%q, %v), want %q", v, err, VerdictIllegal)
	}

	// Standalone secret_set starting absent without OpMetaAllocate must fail.
	noAlloc := MetaHistory{
		SchemaVersion: SchemaVersion,
		Model:         ModelAppMeta,
		Eligibility:   EligibilityEligible,
		App:           "app-a",
		InitialState:  MetaSnapshot{Exists: false},
		Operations: []MetaOp{
			{
				OpID: 1, ClientID: 0, App: "app-a", Op: OpMetaSecretSet,
				Call: 1, Return: 2, SecretKey: "API_KEY", SecretVersionToken: token,
			},
		},
		FinalObservation: &final,
	}
	if v, err := CheckMetaHistory(&noAlloc, DefaultTimeout); err != nil || v != VerdictIllegal {
		t.Fatalf("secret_set without OpMetaAllocate from absent: got (%q, %v), want %q", v, err, VerdictIllegal)
	}
}

func TestMetaCallerContractValidation(t *testing.T) {
	t.Parallel()

	initial := MetaSnapshot{
		Exists:          true,
		Status:          state.StatusRunning,
		ActiveReleaseID: "000001",
		Releases:        []string{"000001"},
		ActiveSecrets:   map[string]string{},
	}
	cases := []struct {
		name string
		op   MetaOp
	}{
		{
			name: "exit_0_with_durability_uncertain",
			op: MetaOp{
				OpID: 1, App: "app-a", Op: OpMetaDeploy, Call: 1, Return: 2,
				ExitCode: 0, Disposition: MetaNewReleasePublished, DurabilityUncertain: true, ReleaseID: "000002",
			},
		},
		{
			name: "exit_0_with_not_attempted",
			op: MetaOp{
				OpID: 1, App: "app-a", Op: OpMetaDeploy, Call: 1, Return: 2,
				ExitCode: 0, Disposition: MetaNotAttempted,
			},
		},
		{
			name: "parent_op_without_phase",
			op: MetaOp{
				OpID: 1, ParentOp: 10, Phase: 0, App: "app-a", Op: OpMetaDeploy, Call: 1, Return: 2,
				ExitCode: 0, Disposition: MetaNewReleasePublished, ReleaseID: "000002",
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := MetaHistory{
				SchemaVersion: SchemaVersion,
				Model:         ModelAppMeta,
				Eligibility:   EligibilityEligible,
				App:           "app-a",
				InitialState:  initial,
				Operations:    []MetaOp{tc.op},
			}
			if v, err := CheckMetaHistory(&h, DefaultTimeout); err != nil || v != VerdictIllegal {
				t.Fatalf("%s: got (%q, %v), want %q", tc.name, v, err, VerdictIllegal)
			}
		})
	}
}

// Acceptance Gate #7: Post-deletion uidmap.json failure & recovery purge starting absent.
func TestMetaGate7_PostDeleteUIDMapFailureAndRecoveryPurge(t *testing.T) {
	t.Parallel()

	t.Run("post_delete_uidmap_failure_requires_app_and_domains_gone", func(t *testing.T) {
		mh := MetaHistory{
			SchemaVersion: SchemaVersion,
			Model:         ModelAppMeta,
			Eligibility:   EligibilityEligible,
			App:           "app-a",
			InitialState: MetaSnapshot{
				Exists:          true,
				Status:          state.StatusRunning,
				ActiveReleaseID: "000001",
				Releases:        []string{"000001"},
				ActiveSecrets:   map[string]string{},
			},
			Operations: []MetaOp{
				{OpID: 1, ParentOp: 50, Phase: 1, App: "app-a", Op: OpMetaPurgeAdmit, Call: 1, Return: 2, ExitCode: 1},
				{OpID: 2, ParentOp: 50, Phase: 2, App: "app-a", Op: OpMetaPurgeFinalize, Call: 1, Return: 2, ExitCode: 1},
			},
			FinalObservation: &MetaSnapshot{Exists: false},
		}
		if v, err := CheckMetaHistory(&mh, DefaultTimeout); err != nil || v != VerdictLinearizable {
			t.Fatalf("meta post-delete uidmap failure (absent): got (%q, %v), want %q", v, err, VerdictLinearizable)
		}

		// If app still existed, checker must fail.
		stillPresent := mh
		stillPresent.FinalObservation = &MetaSnapshot{Exists: true, Status: state.StatusPurging}
		if v, err := CheckMetaHistory(&stillPresent, DefaultTimeout); err != nil || v != VerdictIllegal {
			t.Fatalf("meta post-delete uidmap failure (still present): got (%q, %v), want %q", v, err, VerdictIllegal)
		}

		dh := DomainHistory{
			SchemaVersion: SchemaVersion,
			Model:         ModelDomainClaim,
			Eligibility:   EligibilityEligible,
			InitialState:  DomainSnapshot{Committed: map[string]string{"a.example.com": "app-a"}},
			Operations: []DomainOp{
				{OpID: 1, App: "app-a", Op: OpDomainClearCommittedAndDead, Call: 1, Return: 2, ExitCode: 1},
			},
			FinalObservation: &DomainSnapshot{},
		}
		if v, err := CheckDomainHistory(&dh, DefaultTimeout); err != nil || v != VerdictLinearizable {
			t.Fatalf("domain post-delete uidmap failure (cleared): got (%q, %v), want %q", v, err, VerdictLinearizable)
		}
	})

	t.Run("recovery_purge_starting_absent_does_not_invent_purging", func(t *testing.T) {
		mh := MetaHistory{
			SchemaVersion: SchemaVersion,
			Model:         ModelAppMeta,
			Eligibility:   EligibilityEligible,
			App:           "app-a",
			InitialState:  MetaSnapshot{Exists: false},
			Operations: []MetaOp{
				{OpID: 1, App: "app-a", Op: OpMetaPurgeRecoverAbsent, Call: 1, Return: 2},
			},
			FinalObservation: &MetaSnapshot{Exists: false},
		}
		if v, err := CheckMetaHistory(&mh, DefaultTimeout); err != nil || v != VerdictLinearizable {
			t.Fatalf("recovery purge absent: got (%q, %v), want %q", v, err, VerdictLinearizable)
		}

		// Round-trip MetaHistory through encoding/json/v2.
		raw, err := MarshalMetaHistory(mh)
		if err != nil {
			t.Fatalf("MarshalMetaHistory: %v", err)
		}
		decoded, err := UnmarshalMetaHistory(raw)
		if err != nil {
			t.Fatalf("UnmarshalMetaHistory: %v", err)
		}
		decoded.Verdict = ""
		if v, err := CheckMetaHistory(&decoded, DefaultTimeout); err != nil || v != VerdictLinearizable {
			t.Fatalf("replayed MetaHistory: got (%q, %v), want %q", v, err, VerdictLinearizable)
		}
	})
}
