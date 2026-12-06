package soak_test

import (
	"encoding/json/v2"
	"strings"
	"testing"

	"github.com/benalbrecht/sublet/internal/deploy"
	"github.com/benalbrecht/sublet/internal/lincheck"
	"github.com/benalbrecht/sublet/internal/state"
)

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	return string(raw)
}

func TestUnresolvedWriterTrackerCrossBurstBlockingAndRecovery(t *testing.T) {
	t.Parallel()
	tr := newUnresolvedWriterTracker()

	if !tr.reconcileBeforeBurst([]string{"soak-a"}, true, func() bool { return false }) {
		t.Fatal("fresh tracker must allow burst")
	}
	tr.markUnresolved("soak-a", true)

	// Unrelated app without domain op is not blocked, while domain-touching or soak-a burst is blocked.
	if !tr.reconcileBeforeBurst([]string{"soak-b"}, false, func() bool { return false }) {
		t.Fatal("unrelated app without domain scope should not be blocked")
	}
	if tr.reconcileBeforeBurst([]string{"soak-b"}, true, func() bool { return false }) {
		t.Fatal("domain-touching burst must stay blocked while global domain writer is unresolved")
	}
	if tr.reconcileBeforeBurst([]string{"soak-a"}, false, func() bool { return false }) {
		t.Fatal("soak-a burst must stay blocked while writer is unresolved")
	}

	// Once probeDead confirms zero writers remain globally, tracker clears all apps and domain scope.
	if !tr.reconcileBeforeBurst([]string{"soak-b"}, true, func() bool { return true }) {
		t.Fatal("expected burst to clear once probeDead returns true")
	}
	if tr.hasUnresolved([]string{"soak-a", "soak-b"}, true) {
		t.Fatal("expected all unresolved scopes cleared after confirmed global death")
	}
}

func TestEvaluateBurstLinearizability_EligibleAndViolations(t *testing.T) {
	t.Parallel()
	const token = "sublet-soak-a-API_KEY-deadbeef"

	t.Run("deploy_secret_and_prune_linearizable", func(t *testing.T) {
		initSnap := burstSnapshot{
			Alloc:     allocStateSnapshot{Committed: map[string]string{}, Pending: map[string]state.DomainClaim{}},
			AllocPres: PresencePresent,
			Meta:      map[string]state.Meta{},
			MetaPres:  map[string]Presence{"soak-a": PresenceAbsent},
		}
		finalSnap := burstSnapshot{
			Alloc:     allocStateSnapshot{Committed: map[string]string{"soak-a.sublet.test": "soak-a"}, Pending: map[string]state.DomainClaim{}},
			AllocPres: PresencePresent,
			Meta: map[string]state.Meta{
				"soak-a": {
					App:             "soak-a",
					Status:          state.StatusRunning,
					ActiveReleaseID: "000001",
					Releases:        []string{"000001"},
					ActiveSecrets:   map[string]string{"API_KEY": token},
				},
			},
			MetaPres:      map[string]Presence{"soak-a": PresencePresent},
			ActiveDomains: map[string][]string{"soak-a": {"soak-a.sublet.test"}},
		}
		deployOut := mustJSON(t, deploy.Result{
			App:                  "soak-a",
			ReleaseID:            "000001",
			MetaAllocations:      1,
			MetaEffect:           deploy.MetaEffectNewReleasePublished,
			DomainDisposition:    deploy.DomainDispositionSynced,
			ClaimID:              "c1",
			AuthoritativeDomains: []string{"soak-a.sublet.test"},
		})
		secretOut := mustJSON(t, soakSecretSetResult{
			App:       "soak-a",
			MetaSaved: true,
			Keys:      []string{"API_KEY"},
			Tokens:    map[string]string{"API_KEY": token},
		})
		ops := []burstOpRecord{
			{
				Kind:            burstOpDeploy,
				ClientID:        0,
				App:             "soak-a",
				CallSeq:         1,
				ReturnSeq:       4,
				ManifestDomains: []string{"soak-a.sublet.test"},
				Run:             runResult{Stdout: deployOut, ExitCode: 0, WriterQuiescenceKnown: true},
			},
			{
				Kind:               burstOpSecretSet,
				ClientID:           1,
				App:                "soak-a",
				CallSeq:            2,
				ReturnSeq:          5,
				SecretKey:          "API_KEY",
				SecretVersionToken: token,
				Run:                runResult{Stdout: secretOut, ExitCode: 0, WriterQuiescenceKnown: true},
			},
			{
				Kind:      burstOpPrune,
				ClientID:  2,
				App:       "soak-a",
				CallSeq:   3,
				ReturnSeq: 6,
				Run:       runResult{ExitCode: 0, WriterQuiescenceKnown: true},
			},
		}
		got := evaluateBurstLinearizability([]string{"soak-a"}, initSnap, finalSnap, ops)
		if got.Eligibility != lincheck.EligibilityEligible || got.Verdict != lincheck.VerdictLinearizable {
			t.Fatalf("got %+v, want eligible+linearizable", got)
		}
		if !got.DomainChecked || got.MetaAppsChecked != 1 || got.TotalOps == 0 || len(got.ParityErrors) != 0 {
			t.Fatalf("unexpected counts/parity: %+v", got)
		}
	})

	t.Run("quiescent_domain_parity_mismatch_detected", func(t *testing.T) {
		initSnap := burstSnapshot{
			Alloc:     allocStateSnapshot{Committed: map[string]string{}, Pending: map[string]state.DomainClaim{}},
			AllocPres: PresencePresent,
			Meta:      map[string]state.Meta{},
			MetaPres:  map[string]Presence{"soak-a": PresenceAbsent},
		}
		// Deploy returned and persisted stale.sublet.test while active manifest says fresh.sublet.test.
		finalSnap := burstSnapshot{
			Alloc:     allocStateSnapshot{Committed: map[string]string{"stale.sublet.test": "soak-a"}, Pending: map[string]state.DomainClaim{}},
			AllocPres: PresencePresent,
			Meta: map[string]state.Meta{
				"soak-a": {
					App:             "soak-a",
					Status:          state.StatusRunning,
					ActiveReleaseID: "000001",
					Releases:        []string{"000001"},
					ActiveSecrets:   map[string]string{},
				},
			},
			MetaPres:      map[string]Presence{"soak-a": PresencePresent},
			ActiveDomains: map[string][]string{"soak-a": {"fresh.sublet.test"}},
		}
		deployOut := mustJSON(t, deploy.Result{
			App:                  "soak-a",
			ReleaseID:            "000001",
			MetaAllocations:      1,
			MetaEffect:           deploy.MetaEffectNewReleasePublished,
			DomainDisposition:    deploy.DomainDispositionSynced,
			ClaimID:              "c1",
			AuthoritativeDomains: []string{"stale.sublet.test"},
		})
		ops := []burstOpRecord{
			{
				Kind:            burstOpDeploy,
				ClientID:        0,
				App:             "soak-a",
				CallSeq:         1,
				ReturnSeq:       2,
				ManifestDomains: []string{"stale.sublet.test"},
				Run:             runResult{Stdout: deployOut, ExitCode: 0, WriterQuiescenceKnown: true},
			},
		}
		got := evaluateBurstLinearizability([]string{"soak-a"}, initSnap, finalSnap, ops)
		if got.Verdict != lincheck.VerdictLinearizable || len(got.ParityErrors) == 0 {
			t.Fatalf("expected parity error after linearizable stale sync, got %+v", got)
		}
		if len(got.FailureArtifacts["lincheck-history.json"]) == 0 {
			t.Fatal("expected sanitized lincheck-history.json artifact attached on parity failure")
		}
	})

	t.Run("exit_0_missing_or_invalid_json_is_illegal_not_not_checked", func(t *testing.T) {
		baseInit := burstSnapshot{
			Alloc:     allocStateSnapshot{Committed: map[string]string{}, Pending: map[string]state.DomainClaim{}},
			AllocPres: PresencePresent,
			Meta:      map[string]state.Meta{},
			MetaPres:  map[string]Presence{"soak-a": PresenceAbsent},
		}
		for _, tc := range []struct {
			name string
			op   burstOpRecord
		}{
			{
				name: "deploy_exit_0_empty",
				op:   burstOpRecord{Kind: burstOpDeploy, App: "soak-a", OpID: 77, CallSeq: 1, ReturnSeq: 2, Run: runResult{ExitCode: 0, WriterQuiescenceKnown: true}},
			},
			{
				name: "secret_exit_0_corrupt",
				op:   burstOpRecord{Kind: burstOpSecretSet, App: "soak-a", OpID: 78, CallSeq: 1, ReturnSeq: 2, SecretKey: "API_KEY", Run: runResult{Stdout: "{bad", ExitCode: 0, WriterQuiescenceKnown: true}},
			},
			{
				name: "purge_exit_0_empty",
				op:   burstOpRecord{Kind: burstOpPurge, App: "soak-a", OpID: 79, CallSeq: 1, ReturnSeq: 2, Run: runResult{ExitCode: 0, WriterQuiescenceKnown: true}},
			},
		} {
			got := evaluateBurstLinearizability([]string{"soak-a"}, baseInit, baseInit, []burstOpRecord{tc.op})
			if got.Eligibility != lincheck.EligibilityEligible || got.Verdict != lincheck.VerdictIllegal {
				t.Fatalf("%s: got %+v, want eligible+VerdictIllegal", tc.name, got)
			}
		}
	})

	t.Run("parent_op_preserves_event_log_op_id", func(t *testing.T) {
		out := mustJSON(t, deploy.Result{
			App: "soak-a", ReleaseID: "000001", MetaAllocations: 1, MetaEffect: deploy.MetaEffectNewReleasePublished,
			DomainDisposition: deploy.DomainDispositionSynced, ClaimID: "c1", AuthoritativeDomains: []string{"a.sublet.test"},
		})
		built, bErr := buildBurstHistories([]string{"soak-a"}, []burstOpRecord{
			{Kind: burstOpDeploy, OpID: 4242, App: "soak-a", CallSeq: 1, ReturnSeq: 2, ManifestDomains: []string{"a.sublet.test"}, Run: runResult{Stdout: out, WriterQuiescenceKnown: true}},
		})
		if bErr.hasErr() {
			t.Fatalf("unexpected build err: %+v", bErr)
		}
		if len(built.metaOpsByApp["soak-a"]) != 2 || built.metaOpsByApp["soak-a"][0].ParentOp != 4242 || built.metaOpsByApp["soak-a"][1].ParentOp != 4242 {
			t.Fatalf("meta ParentOp did not preserve OpID 4242: %+v", built.metaOpsByApp["soak-a"])
		}
		if len(built.domainOps) != 2 || built.domainOps[0].ParentOp != 4242 || built.domainOps[1].ParentOp != 4242 {
			t.Fatalf("domain ParentOp did not preserve OpID 4242: %+v", built.domainOps)
		}
	})

	t.Run("violation_emits_sanitized_lincheck_history_artifact", func(t *testing.T) {
		initSnap := burstSnapshot{
			Alloc:     allocStateSnapshot{Committed: map[string]string{}, Pending: map[string]state.DomainClaim{}},
			AllocPres: PresencePresent,
			Meta:      map[string]state.Meta{},
			MetaPres:  map[string]Presence{"soak-b": PresenceAbsent, "soak-c": PresenceAbsent},
		}
		finalSnap := burstSnapshot{
			Alloc:     allocStateSnapshot{Committed: map[string]string{"race.sublet.test": "soak-b"}, Pending: map[string]state.DomainClaim{}},
			AllocPres: PresencePresent,
			Meta: map[string]state.Meta{
				"soak-b": {App: "soak-b", Status: state.StatusRunning, ActiveReleaseID: "000001", Releases: []string{"000001"}},
				"soak-c": {App: "soak-c", Status: state.StatusRunning, ActiveReleaseID: "000001", Releases: []string{"000001"}},
			},
			MetaPres: map[string]Presence{"soak-b": PresencePresent, "soak-c": PresencePresent},
		}
		// Double-ack synced deploys on the same hostname -> VerdictIllegal.
		outB := mustJSON(t, deploy.Result{
			App: "soak-b", ReleaseID: "000001", MetaAllocations: 1, MetaEffect: deploy.MetaEffectNewReleasePublished,
			DomainDisposition: deploy.DomainDispositionSynced, ClaimID: "cb", AuthoritativeDomains: []string{"race.sublet.test"},
		})
		outC := mustJSON(t, deploy.Result{
			App: "soak-c", ReleaseID: "000001", MetaAllocations: 1, MetaEffect: deploy.MetaEffectNewReleasePublished,
			DomainDisposition: deploy.DomainDispositionSynced, ClaimID: "cc", AuthoritativeDomains: []string{"race.sublet.test"},
		})
		ops := []burstOpRecord{
			{Kind: burstOpDeploy, ClientID: 0, App: "soak-b", CallSeq: 1, ReturnSeq: 4, ManifestDomains: []string{"race.sublet.test"}, Run: runResult{Stdout: outB, WriterQuiescenceKnown: true}},
			{Kind: burstOpDeploy, ClientID: 1, App: "soak-c", CallSeq: 2, ReturnSeq: 5, ManifestDomains: []string{"race.sublet.test"}, Run: runResult{Stdout: outC, WriterQuiescenceKnown: true}},
		}
		got := evaluateBurstLinearizability([]string{"soak-b", "soak-c"}, initSnap, finalSnap, ops)
		if got.Verdict != lincheck.VerdictIllegal {
			t.Fatalf("double-ack: got %+v, want VerdictIllegal", got)
		}
		raw := got.FailureArtifacts["lincheck-history.json"]
		if len(raw) == 0 {
			t.Fatal("expected lincheck-history.json failure artifact")
		}
		if strings.Contains(string(raw), "SOAK_SENTINEL_") {
			t.Fatal("failure artifact must never contain sentinel plaintext")
		}
	})

	t.Run("ineligibility_gates_never_count_as_pass", func(t *testing.T) {
		baseInit := burstSnapshot{
			Alloc:     allocStateSnapshot{Committed: map[string]string{}, Pending: map[string]state.DomainClaim{}},
			AllocPres: PresencePresent,
			Meta:      map[string]state.Meta{},
			MetaPres:  map[string]Presence{"soak-a": PresenceAbsent},
		}

		// 1. Prune-only burst -> no_modeled_operations.
		pruneOnly := evaluateBurstLinearizability([]string{"soak-a"}, baseInit, baseInit, []burstOpRecord{
			{Kind: burstOpPrune, App: "soak-a", CallSeq: 1, ReturnSeq: 2, Run: runResult{WriterQuiescenceKnown: true}},
		})
		if pruneOnly.Eligibility != lincheck.EligibilityNotChecked || pruneOnly.IneligibleReason != lincheck.NotCheckedNoModeledOps {
			t.Fatalf("prune-only: got %+v, want not_checked/no_modeled_operations", pruneOnly)
		}

		// 2. Unconfirmed writer quiescence -> writer_quiescence_unconfirmed.
		unconfirmed := evaluateBurstLinearizability([]string{"soak-a"}, baseInit, baseInit, []burstOpRecord{
			{Kind: burstOpDeploy, App: "soak-a", CallSeq: 1, ReturnSeq: 2, Run: runResult{TimedOut: true, WriterQuiescenceKnown: false}},
		})
		if unconfirmed.Eligibility != lincheck.EligibilityNotChecked || unconfirmed.IneligibleReason != lincheck.NotCheckedWriterUnconfirmed {
			t.Fatalf("unconfirmed writer: got %+v", unconfirmed)
		}

		// 3. Unknown snapshot -> not_checked.
		unknownInit := baseInit
		unknownInit.MetaPres = map[string]Presence{"soak-a": PresenceUnknown}
		unk := evaluateBurstLinearizability([]string{"soak-a"}, unknownInit, baseInit, []burstOpRecord{
			{Kind: burstOpPrune, App: "soak-a", CallSeq: 1, ReturnSeq: 2, Run: runResult{WriterQuiescenceKnown: true}},
		})
		if unk.Eligibility != lincheck.EligibilityNotChecked || unk.IneligibleReason != "initial_meta_unknown" {
			t.Fatalf("unknown snapshot: got %+v", unk)
		}

		// 4. Pre-existing pending claim -> preexisting_pending_claims.
		pendingInit := baseInit
		pendingInit.Alloc = allocStateSnapshot{
			Committed: map[string]string{},
			Pending:   map[string]state.DomainClaim{"old": {App: "soak-a", Domains: []string{"a.sublet.test"}}},
		}
		prePend := evaluateBurstLinearizability([]string{"soak-a"}, pendingInit, baseInit, []burstOpRecord{
			{Kind: burstOpPrune, App: "soak-a", CallSeq: 1, ReturnSeq: 2, Run: runResult{WriterQuiescenceKnown: true}},
		})
		if prePend.Eligibility != lincheck.EligibilityNotChecked || prePend.IneligibleReason != "preexisting_pending_claims" {
			t.Fatalf("preexisting pending: got %+v", prePend)
		}

		// 5. Retained claim with competing domain op -> retained_claim_reclaimable.
		retOut := mustJSON(t, deploy.Result{
			App: "soak-a", ReleaseID: "000001", MetaAllocations: 1, MetaEffect: deploy.MetaEffectNewReleasePublished,
			MetaDurabilityUncertain: true, DomainDisposition: deploy.DomainDispositionRetained, ClaimID: "c-ret",
		})
		purgeOut := mustJSON(t, deploy.RemoveResult{App: "soak-a", PurgeData: true, RecoveredAbsent: true})
		reclaimable := evaluateBurstLinearizability([]string{"soak-a"}, baseInit, baseInit, []burstOpRecord{
			{Kind: burstOpDeploy, ClientID: 0, App: "soak-a", CallSeq: 1, ReturnSeq: 3, ManifestDomains: []string{"a.sublet.test"}, Run: runResult{Stdout: retOut, ExitCode: 1, WriterQuiescenceKnown: true}},
			{Kind: burstOpPurge, ClientID: 1, App: "soak-a", CallSeq: 2, ReturnSeq: 4, Run: runResult{Stdout: purgeOut, ExitCode: 1, WriterQuiescenceKnown: true}},
		})
		if reclaimable.Eligibility != lincheck.EligibilityNotChecked || reclaimable.IneligibleReason != lincheck.NotCheckedRetainedReclaimable {
			t.Fatalf("retained claim reclaimable: got %+v", reclaimable)
		}
	})

	t.Run("killed_secret_set_confirmed_dead_uses_ambiguous_publish", func(t *testing.T) {
		initSnap := burstSnapshot{
			Alloc:     allocStateSnapshot{Committed: map[string]string{}, Pending: map[string]state.DomainClaim{}},
			AllocPres: PresencePresent,
			Meta:      map[string]state.Meta{},
			MetaPres:  map[string]Presence{"soak-a": PresenceAbsent},
		}
		finalSnap := burstSnapshot{
			Alloc:     allocStateSnapshot{Committed: map[string]string{}, Pending: map[string]state.DomainClaim{}},
			AllocPres: PresencePresent,
			Meta: map[string]state.Meta{
				"soak-a": {App: "soak-a", Status: state.StatusUndeployed, ActiveSecrets: map[string]string{"API_KEY": token}},
			},
			MetaPres: map[string]Presence{"soak-a": PresencePresent},
		}
		ops := []burstOpRecord{
			{
				Kind:               burstOpSecretSet,
				ClientID:           0,
				App:                "soak-a",
				CallSeq:            1,
				ReturnSeq:          3,
				SecretKey:          "API_KEY",
				SecretVersionToken: token,
				Run:                runResult{ExitCode: 137, TimedOut: true, Canceled: true, WriterQuiescenceKnown: true},
			},
		}
		got := evaluateBurstLinearizability([]string{"soak-a"}, initSnap, finalSnap, ops)
		if got.Eligibility != lincheck.EligibilityEligible || got.Verdict != lincheck.VerdictLinearizable {
			t.Fatalf("ambiguous secret set with matching token: got %+v, want linearizable", got)
		}
	})
}

func TestEvaluateBurstLinearizability_LifecycleOps(t *testing.T) {
	t.Parallel()
	runningMeta := state.Meta{
		App:             "soak-b",
		Status:          state.StatusRunning,
		ActiveReleaseID: "000001",
		Releases:        []string{"000001"},
		ActiveSecrets:   map[string]string{},
	}
	baseSnap := func(m state.Meta) burstSnapshot {
		return burstSnapshot{
			Alloc:         allocStateSnapshot{Committed: map[string]string{"soak-b.sublet.test": "soak-b"}, Pending: map[string]state.DomainClaim{}},
			AllocPres:     PresencePresent,
			Meta:          map[string]state.Meta{"soak-b": m},
			MetaPres:      map[string]Presence{"soak-b": PresencePresent},
			ActiveDomains: map[string][]string{"soak-b": {"soak-b.sublet.test"}},
		}
	}

	t.Run("maintenance_on_and_off_concurrent_with_deploy", func(t *testing.T) {
		initSnap := baseSnap(runningMeta)
		finalMeta := runningMeta
		finalMeta.ActiveReleaseID = "000002"
		finalMeta.Releases = []string{"000002", "000001"}
		finalMeta.Maintenance = false
		finalSnap := baseSnap(finalMeta)

		deployOut := mustJSON(t, deploy.Result{
			App:                  "soak-b",
			ReleaseID:            "000002",
			MetaEffect:           deploy.MetaEffectNewReleasePublished,
			DomainDisposition:    deploy.DomainDispositionSynced,
			ClaimID:              "c2",
			AuthoritativeDomains: []string{"soak-b.sublet.test"},
		})
		maintOnOut := mustJSON(t, soakLifecycleResult{App: "soak-b", Op: "maintenance_on", MetaSaved: true})
		maintOffOut := mustJSON(t, soakLifecycleResult{App: "soak-b", Op: "maintenance_off", MetaSaved: true})

		ops := []burstOpRecord{
			{Kind: burstOpDeploy, ClientID: 0, App: "soak-b", CallSeq: 1, ReturnSeq: 6, ManifestDomains: []string{"soak-b.sublet.test"}, Run: runResult{Stdout: deployOut, ExitCode: 0, WriterQuiescenceKnown: true}},
			{Kind: burstOpMaintenanceOn, ClientID: 1, App: "soak-b", CallSeq: 2, ReturnSeq: 4, Run: runResult{Stdout: maintOnOut, ExitCode: 0, WriterQuiescenceKnown: true}},
			{Kind: burstOpMaintenanceOff, ClientID: 1, App: "soak-b", CallSeq: 5, ReturnSeq: 7, Run: runResult{Stdout: maintOffOut, ExitCode: 0, WriterQuiescenceKnown: true}},
		}
		got := evaluateBurstLinearizability([]string{"soak-b"}, initSnap, finalSnap, ops)
		if got.Eligibility != lincheck.EligibilityEligible || got.Verdict != lincheck.VerdictLinearizable {
			t.Fatalf("got %+v, want eligible+linearizable", got)
		}
	})

	t.Run("stop_post_commit_warning_and_errdirsync_must_reflect_stopped", func(t *testing.T) {
		initSnap := baseSnap(runningMeta)
		stoppedMeta := runningMeta
		stoppedMeta.Status = state.StatusStopped
		stoppedSnap := baseSnap(stoppedMeta)

		stopWarnOut := mustJSON(t, soakLifecycleResult{
			App:                 "soak-b",
			Op:                  "stop",
			MetaSaved:           true,
			PostCommitWarning:   true,
			DurabilityUncertain: true,
		})
		ops := []burstOpRecord{
			{Kind: burstOpStop, ClientID: 0, App: "soak-b", CallSeq: 1, ReturnSeq: 3, Run: runResult{Stdout: stopWarnOut, ExitCode: 1, WriterQuiescenceKnown: true}},
		}
		// Stopped state is linearizable; stale running state is illegal.
		if got := evaluateBurstLinearizability([]string{"soak-b"}, initSnap, stoppedSnap, ops); got.Verdict != lincheck.VerdictLinearizable {
			t.Fatalf("stopped after post-commit warning: got %+v, want linearizable", got)
		}
		if got := evaluateBurstLinearizability([]string{"soak-b"}, initSnap, initSnap, ops); got.Verdict != lincheck.VerdictIllegal {
			t.Fatalf("stale running after post-commit warning: got %+v, want illegal", got)
		}
	})

	t.Run("stop_then_start_and_purging_rejected", func(t *testing.T) {
		initSnap := baseSnap(runningMeta)
		absentSnap := burstSnapshot{
			Alloc:     allocStateSnapshot{Committed: map[string]string{}, Pending: map[string]state.DomainClaim{}},
			AllocPres: PresencePresent,
			Meta:      map[string]state.Meta{},
			MetaPres:  map[string]Presence{"soak-b": PresenceAbsent},
		}
		purgeOut := mustJSON(t, deploy.RemoveResult{App: "soak-b", PurgeData: true, PurgeAdmitted: true, AppDeleted: true, DomainsCleared: true})
		startPurgingOut := mustJSON(t, soakLifecycleResult{App: "soak-b", Op: "start", PurgingRejected: true})
		ops := []burstOpRecord{
			{Kind: burstOpPurge, ClientID: 0, App: "soak-b", CallSeq: 1, ReturnSeq: 5, Run: runResult{Stdout: purgeOut, ExitCode: 0, WriterQuiescenceKnown: true}},
			{Kind: burstOpStart, ClientID: 1, App: "soak-b", CallSeq: 2, ReturnSeq: 4, Run: runResult{Stdout: startPurgingOut, ExitCode: 1, WriterQuiescenceKnown: true}},
		}
		if got := evaluateBurstLinearizability([]string{"soak-b"}, initSnap, absentSnap, ops); got.Verdict != lincheck.VerdictLinearizable {
			t.Fatalf("start purging_rejected overlapping purge: got %+v, want linearizable", got)
		}
	})

	t.Run("exit0_without_json_or_with_warning_is_illegal", func(t *testing.T) {
		initSnap := baseSnap(runningMeta)
		// Missing JSON on exit 0.
		gotMissing := evaluateBurstLinearizability([]string{"soak-b"}, initSnap, initSnap, []burstOpRecord{
			{Kind: burstOpStop, ClientID: 0, App: "soak-b", CallSeq: 1, ReturnSeq: 2, Run: runResult{ExitCode: 0, WriterQuiescenceKnown: true}},
		})
		if gotMissing.Verdict != lincheck.VerdictIllegal {
			t.Fatalf("exit 0 missing json: got %+v, want illegal", gotMissing)
		}
		// Exit 0 with post_commit_warning=true.
		warnOut := mustJSON(t, soakLifecycleResult{App: "soak-b", Op: "stop", MetaSaved: true, PostCommitWarning: true})
		gotWarn := evaluateBurstLinearizability([]string{"soak-b"}, initSnap, initSnap, []burstOpRecord{
			{Kind: burstOpStop, ClientID: 0, App: "soak-b", CallSeq: 1, ReturnSeq: 2, Run: runResult{Stdout: warnOut, ExitCode: 0, WriterQuiescenceKnown: true}},
		})
		if gotWarn.Verdict != lincheck.VerdictIllegal {
			t.Fatalf("exit 0 post_commit_warning: got %+v, want illegal", gotWarn)
		}
	})
}
