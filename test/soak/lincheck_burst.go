package soak_test

import (
	"encoding/json/v2"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/benalbrecht/sublet/internal/deploy"
	"github.com/benalbrecht/sublet/internal/lincheck"
	"github.com/benalbrecht/sublet/internal/state"
	"github.com/benalbrecht/sublet/internal/validate"
)

// unresolvedWriterTracker records apps (and global domain scope) whose previous
// contention burst left a writer whose termination was not confirmed. Subsequent
// bursts stay not_checked (prior_writer_quiescence_unconfirmed) until termination
// is confirmed and a fresh initial snapshot is taken.
type unresolvedWriterTracker struct {
	mu           sync.Mutex
	apps         map[string]struct{}
	domainGlobal bool
}

func newUnresolvedWriterTracker() *unresolvedWriterTracker {
	return &unresolvedWriterTracker{apps: make(map[string]struct{})}
}

func (u *unresolvedWriterTracker) markUnresolved(app string, touchesDomains bool) {
	if u == nil {
		return
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if app != "" {
		u.apps[app] = struct{}{}
	}
	if touchesDomains {
		u.domainGlobal = true
	}
}

func (u *unresolvedWriterTracker) hasUnresolved(apps []string, touchesDomains bool) bool {
	if u == nil {
		return false
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if touchesDomains && u.domainGlobal {
		return true
	}
	for _, app := range apps {
		if _, bad := u.apps[app]; bad {
			return true
		}
	}
	return false
}

// reconcileBeforeBurst checks whether any unresolved writer overlaps apps/domain scope.
// If so, it invokes probeDead (a global zero-writers check for this soak run's binary);
// once confirmed gone, it clears all unresolved scopes so the caller may take a fresh
// initial snapshot and proceed. Returns true if the burst is clear to check.
func (u *unresolvedWriterTracker) reconcileBeforeBurst(apps []string, touchesDomains bool, probeDead func() bool) bool {
	if !u.hasUnresolved(apps, touchesDomains) {
		return true
	}
	if probeDead == nil || !probeDead() {
		return false
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	u.domainGlobal = false
	clear(u.apps)
	return true
}

type burstOpKind string

const (
	burstOpDeploy         burstOpKind = "deploy"
	burstOpSecretSet      burstOpKind = "secret_set"
	burstOpPurge          burstOpKind = "purge"
	burstOpPrune          burstOpKind = "prune"
	burstOpStop           burstOpKind = "stop"
	burstOpStart          burstOpKind = "start"
	burstOpMaintenanceOn  burstOpKind = "maintenance_on"
	burstOpMaintenanceOff burstOpKind = "maintenance_off"
)

// soakLifecycleResult mirrors cmd/sublet/cmd_ops.go's sanitized JSON output.
type soakLifecycleResult struct {
	App                 string `json:"app"`
	Op                  string `json:"op"`
	MetaSaved           bool   `json:"meta_saved,omitzero"`
	PurgingRejected     bool   `json:"purging_rejected,omitzero"`
	DurabilityUncertain bool   `json:"durability_uncertain,omitzero"`
	PostCommitWarning   bool   `json:"post_commit_warning,omitzero"`
}

// soakSecretSetResult mirrors cmd/sublet/cmd_secret.go's sanitized JSON output.
// It never contains raw secret values—only key names and version tokens.
type soakSecretSetResult struct {
	App                 string            `json:"app"`
	MetaAllocations     int               `json:"meta_allocations,omitzero"`
	PurgingRejected     bool              `json:"purging_rejected,omitzero"`
	MetaSaved           bool              `json:"meta_saved,omitzero"`
	DurabilityUncertain bool              `json:"durability_uncertain,omitzero"`
	Keys                []string          `json:"keys,omitempty"`
	Tokens              map[string]string `json:"tokens,omitempty"`
}

// burstOpRecord captures one completed child operation inside a contention burst.
type burstOpRecord struct {
	Kind               burstOpKind
	ClientID           int
	OpID               int64
	App                string
	CallSeq            int64
	ReturnSeq          int64
	ManifestDomains    []string
	SecretKey          string
	SecretVersionToken string
	Run                runResult
}

// burstSnapshot captures read-only point-in-time state before or after a contention burst.
type burstSnapshot struct {
	Alloc            allocStateSnapshot
	AllocPres        Presence
	AllocErr         error
	Meta             map[string]state.Meta
	MetaPres         map[string]Presence
	MetaErr          map[string]error
	ActiveDomains    map[string][]string // normalized active-release domains (final snapshot only)
	ActiveDomainsErr map[string]error    // manifest read error for active release (final snapshot only)
}

func (s burstSnapshot) metaSnapshotFor(app string) lincheck.MetaSnapshot {
	if s.MetaPres[app] != PresencePresent {
		return lincheck.MetaSnapshot{}
	}
	m := s.Meta[app]
	return lincheck.MetaSnapshotFromState(true, &m)
}

func (s burstSnapshot) domainSnapshot() lincheck.DomainSnapshot {
	if s.AllocPres != PresencePresent {
		return lincheck.DomainSnapshot{}
	}
	return s.Alloc.toLincheckSnapshot()
}

// burstCheckOutcome summarizes linearizability checking for one contention burst.
type burstCheckOutcome struct {
	Eligibility      lincheck.Eligibility
	IneligibleReason string
	Verdict          lincheck.Verdict
	DomainChecked    bool
	MetaAppsChecked  int
	TotalOps         int
	FailureDetail    string
	FailureArtifacts map[string][]byte
	ParityErrors     []string
}

type burstBuildState struct {
	nextID             int64
	domainOps          []lincheck.DomainOp
	metaOpsByApp       map[string][]lincheck.MetaOp
	domainParticipants int
	retainedOwners     map[string]bool
	syncedApps         map[string]bool
	uncertainApps      map[string]bool
}

func newBurstBuildState(apps []string) *burstBuildState {
	metaOps := make(map[string][]lincheck.MetaOp, len(apps))
	return &burstBuildState{
		metaOpsByApp:   metaOps,
		retainedOwners: make(map[string]bool),
		syncedApps:     make(map[string]bool),
		uncertainApps:  make(map[string]bool),
	}
}

func (b *burstBuildState) allocID() int64 {
	b.nextID++
	return b.nextID
}

func (b *burstBuildState) parentIDFor(rec burstOpRecord) int64 {
	if rec.OpID > 0 {
		return rec.OpID
	}
	return b.allocID()
}

type burstBuildErr struct {
	ineligibleReason  string
	contractViolation string
}

func (e burstBuildErr) hasErr() bool {
	return e.ineligibleReason != "" || e.contractViolation != ""
}

func checkedPhase(n int) (uint8, bool) {
	if n < 1 || n > 255 {
		return 0, false
	}
	return uint8(n), true
}

// evaluateBurstLinearizability validates burst eligibility, translates recorded burst
// operations into DomainClaimModel and AppMetaModel histories, runs Porcupine with
// strict verdict aggregation, and performs the read-only quiescent domain parity check.
func evaluateBurstLinearizability(
	apps []string,
	initSnap, finalSnap burstSnapshot,
	ops []burstOpRecord,
) burstCheckOutcome {
	if reason := checkBurstEligibility(apps, initSnap, finalSnap, ops); reason != "" {
		return burstCheckOutcome{
			Eligibility:      lincheck.EligibilityNotChecked,
			IneligibleReason: reason,
		}
	}

	built, bErr := buildBurstHistories(apps, ops)
	if bErr.contractViolation != "" {
		return burstCheckOutcome{
			Eligibility:   lincheck.EligibilityEligible,
			Verdict:       lincheck.VerdictIllegal,
			FailureDetail: bErr.contractViolation,
		}
	}
	if bErr.ineligibleReason != "" {
		return burstCheckOutcome{
			Eligibility:      lincheck.EligibilityNotChecked,
			IneligibleReason: bErr.ineligibleReason,
		}
	}
	if len(built.retainedOwners) > 0 && built.domainParticipants > 1 {
		return burstCheckOutcome{
			Eligibility:      lincheck.EligibilityNotChecked,
			IneligibleReason: lincheck.NotCheckedRetainedReclaimable,
		}
	}

	return runBurstModels(apps, initSnap, finalSnap, built)
}

func checkBurstEligibility(apps []string, initSnap, finalSnap burstSnapshot, ops []burstOpRecord) string {
	for _, op := range ops {
		if !op.Run.WriterQuiescenceKnown {
			return lincheck.NotCheckedWriterUnconfirmed
		}
	}
	if reason := validateSnapshotPresence(apps, "initial", initSnap); reason != "" {
		return reason
	}
	if reason := validateSnapshotPresence(apps, "final", finalSnap); reason != "" {
		return reason
	}
	if initSnap.AllocPres == PresencePresent && len(initSnap.Alloc.Pending) > 0 {
		return "preexisting_pending_claims"
	}
	return ""
}

func validateSnapshotPresence(apps []string, phase string, snap burstSnapshot) string {
	if snap.AllocPres == PresenceUnknown || snap.AllocPres == PresenceCorrupt {
		return fmt.Sprintf("%s_alloc_%s", phase, snap.AllocPres)
	}
	for _, app := range apps {
		p := snap.MetaPres[app]
		if p == PresenceUnknown || p == PresenceCorrupt {
			return fmt.Sprintf("%s_meta_%s", phase, p)
		}
	}
	return ""
}

func buildBurstHistories(apps []string, ops []burstOpRecord) (*burstBuildState, burstBuildErr) {
	b := newBurstBuildState(apps)
	for _, rec := range ops {
		var bErr burstBuildErr
		switch rec.Kind {
		case burstOpPrune:
			// _prune does not mutate meta.toml or .alloc.state.
		case burstOpDeploy:
			bErr = appendBurstDeployOps(b, rec)
		case burstOpSecretSet:
			bErr = appendBurstSecretSetOps(b, rec)
		case burstOpPurge:
			bErr = appendBurstPurgeOps(b, rec)
		case burstOpStop:
			bErr = appendBurstLifecycleOps(b, rec, lincheck.OpMetaStop)
		case burstOpStart:
			bErr = appendBurstLifecycleOps(b, rec, lincheck.OpMetaStart)
		case burstOpMaintenanceOn:
			bErr = appendBurstLifecycleOps(b, rec, lincheck.OpMetaMaintenanceOn)
		case burstOpMaintenanceOff:
			bErr = appendBurstLifecycleOps(b, rec, lincheck.OpMetaMaintenanceOff)
		default:
			bErr = burstBuildErr{ineligibleReason: "unmodeled_operation"}
		}
		if bErr.hasErr() {
			return nil, bErr
		}
	}
	return b, burstBuildErr{}
}

func appendBurstDeployOps(b *burstBuildState, rec burstOpRecord) burstBuildErr {
	raw := strings.TrimSpace(rec.Run.Stdout)
	if raw == "" {
		if rec.Run.ExitCode == 0 {
			return burstBuildErr{contractViolation: fmt.Sprintf("deploy(%s) exited 0 without JSON disposition", rec.App)}
		}
		return burstBuildErr{ineligibleReason: "deploy_disposition_unavailable"}
	}
	var res deploy.Result
	if err := json.Unmarshal([]byte(raw), &res); err != nil {
		if rec.Run.ExitCode == 0 {
			return burstBuildErr{contractViolation: fmt.Sprintf("deploy(%s) exited 0 with invalid JSON disposition: %v", rec.App, err)}
		}
		return burstBuildErr{ineligibleReason: "unclassifiable_deploy_error"}
	}
	b.domainParticipants++

	if res.MetaDurabilityUncertain || res.DomainDurabilityUncertain {
		b.uncertainApps[rec.App] = true
	}

	if reason := appendBurstDeployMetaOps(b, rec, &res); reason != "" {
		return burstBuildErr{ineligibleReason: reason}
	}
	if reason := appendBurstDeployDomainOps(b, rec, &res); reason != "" {
		return burstBuildErr{ineligibleReason: reason}
	}
	return burstBuildErr{}
}

func appendBurstDeployMetaOps(b *burstBuildState, rec burstOpRecord, res *deploy.Result) string {
	mOps := b.metaOpsByApp[rec.App]
	var metaParent int64
	if res.MetaAllocations > 0 {
		if _, ok := checkedPhase(res.MetaAllocations + 1); !ok {
			return "excessive_meta_allocations"
		}
		metaParent = b.parentIDFor(rec)
		for i := range res.MetaAllocations {
			ph, _ := checkedPhase(i + 1)
			mOps = append(mOps, lincheck.MetaOp{
				OpID:     b.allocID(),
				ParentOp: metaParent,
				Phase:    ph,
				ClientID: rec.ClientID,
				App:      rec.App,
				Op:       lincheck.OpMetaAllocate,
				Call:     rec.CallSeq,
				Return:   rec.ReturnSeq,
				ExitCode: rec.Run.ExitCode,
			})
		}
	}
	if res.MetaEffect != "" && res.MetaEffect != deploy.MetaEffectNotAttempted || metaParent > 0 {
		phase := uint8(0)
		if metaParent > 0 {
			phase, _ = checkedPhase(res.MetaAllocations + 1)
		}
		mOps = append(mOps, lincheck.MetaOp{
			OpID:                b.allocID(),
			ParentOp:            metaParent,
			Phase:               phase,
			ClientID:            rec.ClientID,
			App:                 rec.App,
			Op:                  lincheck.OpMetaDeploy,
			Call:                rec.CallSeq,
			Return:              rec.ReturnSeq,
			ExitCode:            rec.Run.ExitCode,
			Disposition:         lincheck.MetaDisposition(res.MetaEffect),
			DurabilityUncertain: res.MetaDurabilityUncertain,
			ReleaseID:           res.ReleaseID,
		})
	}
	b.metaOpsByApp[rec.App] = mOps
	return ""
}

func appendBurstDeployDomainOps(b *burstBuildState, rec burstOpRecord, res *deploy.Result) string {
	switch res.DomainDisposition {
	case "", deploy.DomainDispositionNotAttempted:
		return ""
	case deploy.DomainDispositionConflict:
		b.domainOps = append(b.domainOps, lincheck.DomainOp{
			OpID:            b.allocID(),
			ClientID:        rec.ClientID,
			App:             rec.App,
			Op:              lincheck.OpDomainClaim,
			Call:            rec.CallSeq,
			Return:          rec.ReturnSeq,
			ExitCode:        rec.Run.ExitCode,
			Disposition:     lincheck.DomainConflict,
			MetaDisposition: lincheck.MetaDisposition(res.MetaEffect),
			Domains:         slices.Clone(rec.ManifestDomains),
		})
	case deploy.DomainDispositionRetained:
		if res.ClaimID == "" {
			return "missing_claim_id"
		}
		b.retainedOwners[rec.App] = true
		b.uncertainApps[rec.App] = true
		b.domainOps = append(b.domainOps, lincheck.DomainOp{
			OpID:                b.allocID(),
			ClientID:            rec.ClientID,
			App:                 rec.App,
			Op:                  lincheck.OpDomainClaim,
			Call:                rec.CallSeq,
			Return:              rec.ReturnSeq,
			ExitCode:            rec.Run.ExitCode,
			Disposition:         lincheck.DomainRetained,
			MetaDisposition:     lincheck.MetaDisposition(res.MetaEffect),
			DurabilityUncertain: res.DomainDurabilityUncertain,
			ClaimID:             res.ClaimID,
			Domains:             slices.Clone(rec.ManifestDomains),
		})
	case deploy.DomainDispositionReleased, deploy.DomainDispositionCleanupUnknown:
		if res.ClaimID == "" {
			return "missing_claim_id"
		}
		if res.DomainDisposition == deploy.DomainDispositionCleanupUnknown {
			b.uncertainApps[rec.App] = true
		}
		parent := b.parentIDFor(rec)
		disp := lincheck.DomainDisposition(res.DomainDisposition)
		b.domainOps = append(b.domainOps,
			lincheck.DomainOp{
				OpID:                b.allocID(),
				ParentOp:            parent,
				Phase:               1,
				ClientID:            rec.ClientID,
				App:                 rec.App,
				Op:                  lincheck.OpDomainClaim,
				Call:                rec.CallSeq,
				Return:              rec.ReturnSeq,
				ExitCode:            rec.Run.ExitCode,
				Disposition:         disp,
				MetaDisposition:     lincheck.MetaDisposition(res.MetaEffect),
				DurabilityUncertain: res.DomainDurabilityUncertain,
				ClaimID:             res.ClaimID,
				Domains:             slices.Clone(rec.ManifestDomains),
			},
			lincheck.DomainOp{
				OpID:                b.allocID(),
				ParentOp:            parent,
				Phase:               2,
				ClientID:            rec.ClientID,
				App:                 rec.App,
				Op:                  lincheck.OpDomainRelease,
				Call:                rec.CallSeq,
				Return:              rec.ReturnSeq,
				ExitCode:            rec.Run.ExitCode,
				Disposition:         disp,
				MetaDisposition:     lincheck.MetaDisposition(res.MetaEffect),
				DurabilityUncertain: res.DomainDurabilityUncertain,
				ClaimID:             res.ClaimID,
			},
		)
	case deploy.DomainDispositionSynced:
		if res.ClaimID == "" {
			return "missing_claim_id"
		}
		b.syncedApps[rec.App] = true
		parent := b.parentIDFor(rec)
		b.domainOps = append(b.domainOps,
			lincheck.DomainOp{
				OpID:                b.allocID(),
				ParentOp:            parent,
				Phase:               1,
				ClientID:            rec.ClientID,
				App:                 rec.App,
				Op:                  lincheck.OpDomainClaim,
				Call:                rec.CallSeq,
				Return:              rec.ReturnSeq,
				ExitCode:            rec.Run.ExitCode,
				Disposition:         lincheck.DomainSynced,
				MetaDisposition:     lincheck.MetaDisposition(res.MetaEffect),
				DurabilityUncertain: res.DomainDurabilityUncertain,
				ClaimID:             res.ClaimID,
				Domains:             slices.Clone(rec.ManifestDomains),
			},
			lincheck.DomainOp{
				OpID:                b.allocID(),
				ParentOp:            parent,
				Phase:               2,
				ClientID:            rec.ClientID,
				App:                 rec.App,
				Op:                  lincheck.OpDomainSync,
				Call:                rec.CallSeq,
				Return:              rec.ReturnSeq,
				ExitCode:            rec.Run.ExitCode,
				Disposition:         lincheck.DomainSynced,
				MetaDisposition:     lincheck.MetaDisposition(res.MetaEffect),
				DurabilityUncertain: res.DomainDurabilityUncertain,
				ClaimID:             res.ClaimID,
				Domains:             slices.Clone(res.AuthoritativeDomains),
			},
		)
	default:
		return "unclassifiable_domain_disposition"
	}
	return ""
}

func appendBurstSecretSetOps(b *burstBuildState, rec burstOpRecord) burstBuildErr {
	raw := strings.TrimSpace(rec.Run.Stdout)
	if raw == "" {
		if rec.Run.ExitCode == 0 {
			return burstBuildErr{contractViolation: fmt.Sprintf("secret_set(%s) exited 0 without JSON disposition", rec.App)}
		}
		if (rec.Run.TimedOut || rec.Run.Canceled) && rec.SecretKey != "" && rec.SecretVersionToken != "" {
			b.metaOpsByApp[rec.App] = append(b.metaOpsByApp[rec.App], lincheck.MetaOp{
				OpID:               b.allocID(),
				ClientID:           rec.ClientID,
				App:                rec.App,
				Op:                 lincheck.OpMetaSecretSet,
				Call:               rec.CallSeq,
				Return:             rec.ReturnSeq,
				ExitCode:           rec.Run.ExitCode,
				Disposition:        lincheck.MetaAmbiguousPublish,
				SecretKey:          rec.SecretKey,
				SecretVersionToken: rec.SecretVersionToken,
			})
			return burstBuildErr{}
		}
		return burstBuildErr{ineligibleReason: "unclassifiable_secret_error"}
	}

	var res soakSecretSetResult
	if err := json.Unmarshal([]byte(raw), &res); err != nil {
		if rec.Run.ExitCode == 0 {
			return burstBuildErr{contractViolation: fmt.Sprintf("secret_set(%s) exited 0 with invalid JSON disposition: %v", rec.App, err)}
		}
		return burstBuildErr{ineligibleReason: "unclassifiable_secret_error"}
	}
	if len(res.Keys) > 1 {
		return burstBuildErr{ineligibleReason: "multi_key_secret_unmodeled"}
	}

	mOps := b.metaOpsByApp[rec.App]
	var metaParent int64
	if res.MetaAllocations > 0 {
		if _, ok := checkedPhase(res.MetaAllocations + 1); !ok {
			return burstBuildErr{ineligibleReason: "excessive_meta_allocations"}
		}
		metaParent = b.parentIDFor(rec)
		for i := range res.MetaAllocations {
			ph, _ := checkedPhase(i + 1)
			mOps = append(mOps, lincheck.MetaOp{
				OpID:     b.allocID(),
				ParentOp: metaParent,
				Phase:    ph,
				ClientID: rec.ClientID,
				App:      rec.App,
				Op:       lincheck.OpMetaAllocate,
				Call:     rec.CallSeq,
				Return:   rec.ReturnSeq,
				ExitCode: rec.Run.ExitCode,
			})
		}
	}

	phase := uint8(0)
	if metaParent > 0 {
		phase, _ = checkedPhase(res.MetaAllocations + 1)
	}
	var disp lincheck.MetaDisposition
	token := rec.SecretVersionToken
	switch {
	case res.MetaSaved:
		if t := res.Tokens[rec.SecretKey]; t != "" {
			token = t
		}
	case res.PurgingRejected:
		disp = lincheck.MetaPurgingRejected
	default:
		disp = lincheck.MetaRejected
	}
	mOps = append(mOps, lincheck.MetaOp{
		OpID:                b.allocID(),
		ParentOp:            metaParent,
		Phase:               phase,
		ClientID:            rec.ClientID,
		App:                 rec.App,
		Op:                  lincheck.OpMetaSecretSet,
		Call:                rec.CallSeq,
		Return:              rec.ReturnSeq,
		ExitCode:            rec.Run.ExitCode,
		Disposition:         disp,
		DurabilityUncertain: res.DurabilityUncertain,
		SecretKey:           rec.SecretKey,
		SecretVersionToken:  token,
	})
	b.metaOpsByApp[rec.App] = mOps
	return burstBuildErr{}
}

func appendBurstPurgeOps(b *burstBuildState, rec burstOpRecord) burstBuildErr {
	raw := strings.TrimSpace(rec.Run.Stdout)
	if raw == "" {
		if rec.Run.ExitCode == 0 {
			return burstBuildErr{contractViolation: fmt.Sprintf("purge(%s) exited 0 without JSON disposition", rec.App)}
		}
		return burstBuildErr{ineligibleReason: "unclassifiable_purge_error"}
	}
	var res deploy.RemoveResult
	if err := json.Unmarshal([]byte(raw), &res); err != nil {
		if rec.Run.ExitCode == 0 {
			return burstBuildErr{contractViolation: fmt.Sprintf("purge(%s) exited 0 with invalid JSON disposition: %v", rec.App, err)}
		}
		return burstBuildErr{ineligibleReason: "unclassifiable_purge_error"}
	}
	b.domainParticipants++

	mOps := b.metaOpsByApp[rec.App]
	if res.PurgeAdmitted {
		parent := b.parentIDFor(rec)
		mOps = append(mOps, lincheck.MetaOp{
			OpID:                b.allocID(),
			ParentOp:            parent,
			Phase:               1,
			ClientID:            rec.ClientID,
			App:                 rec.App,
			Op:                  lincheck.OpMetaPurgeAdmit,
			Call:                rec.CallSeq,
			Return:              rec.ReturnSeq,
			ExitCode:            rec.Run.ExitCode,
			DurabilityUncertain: res.DurabilityUncertain,
		})
		if res.AppDeleted {
			mOps = append(mOps, lincheck.MetaOp{
				OpID:                b.allocID(),
				ParentOp:            parent,
				Phase:               2,
				ClientID:            rec.ClientID,
				App:                 rec.App,
				Op:                  lincheck.OpMetaPurgeFinalize,
				Call:                rec.CallSeq,
				Return:              rec.ReturnSeq,
				ExitCode:            rec.Run.ExitCode,
				DurabilityUncertain: res.DurabilityUncertain,
			})
		}
	} else if res.RecoveredAbsent {
		mOps = append(mOps, lincheck.MetaOp{
			OpID:                b.allocID(),
			ClientID:            rec.ClientID,
			App:                 rec.App,
			Op:                  lincheck.OpMetaPurgeRecoverAbsent,
			Call:                rec.CallSeq,
			Return:              rec.ReturnSeq,
			ExitCode:            rec.Run.ExitCode,
			DurabilityUncertain: res.DurabilityUncertain,
		})
	}
	b.metaOpsByApp[rec.App] = mOps

	if res.DomainsCleared {
		b.domainOps = append(b.domainOps, lincheck.DomainOp{
			OpID:                b.allocID(),
			ClientID:            rec.ClientID,
			App:                 rec.App,
			Op:                  lincheck.OpDomainClearCommittedAndDead,
			Call:                rec.CallSeq,
			Return:              rec.ReturnSeq,
			ExitCode:            rec.Run.ExitCode,
			DurabilityUncertain: res.DurabilityUncertain,
		})
	}
	return burstBuildErr{}
}

func appendBurstLifecycleOps(b *burstBuildState, rec burstOpRecord, op lincheck.MetaOpKind) burstBuildErr {
	raw := strings.TrimSpace(rec.Run.Stdout)
	if raw == "" {
		if rec.Run.ExitCode == 0 {
			return burstBuildErr{contractViolation: fmt.Sprintf("%s(%s) exited 0 without JSON disposition", op, rec.App)}
		}
		return burstBuildErr{ineligibleReason: "unclassifiable_lifecycle_error"}
	}
	var res soakLifecycleResult
	if err := json.Unmarshal([]byte(raw), &res); err != nil {
		if rec.Run.ExitCode == 0 {
			return burstBuildErr{contractViolation: fmt.Sprintf("%s(%s) exited 0 with invalid JSON disposition: %v", op, rec.App, err)}
		}
		return burstBuildErr{ineligibleReason: "unclassifiable_lifecycle_error"}
	}
	if res.Op != "" && res.Op != string(op) {
		return burstBuildErr{contractViolation: fmt.Sprintf("%s(%s) reported mismatched op %q", op, rec.App, res.Op)}
	}
	if rec.Run.ExitCode == 0 && res.PostCommitWarning {
		return burstBuildErr{contractViolation: fmt.Sprintf("%s(%s) exited 0 with post_commit_warning=true", op, rec.App)}
	}
	if res.DurabilityUncertain {
		b.uncertainApps[rec.App] = true
	}

	var disp lincheck.MetaDisposition
	switch {
	case res.MetaSaved:
		disp = ""
	case res.PurgingRejected:
		disp = lincheck.MetaPurgingRejected
	default:
		disp = lincheck.MetaRejected
	}
	b.metaOpsByApp[rec.App] = append(b.metaOpsByApp[rec.App], lincheck.MetaOp{
		OpID:                b.allocID(),
		ClientID:            rec.ClientID,
		App:                 rec.App,
		Op:                  op,
		Call:                rec.CallSeq,
		Return:              rec.ReturnSeq,
		ExitCode:            rec.Run.ExitCode,
		Disposition:         disp,
		DurabilityUncertain: res.DurabilityUncertain,
	})
	return burstBuildErr{}
}

func runBurstModels(
	apps []string,
	initSnap, finalSnap burstSnapshot,
	built *burstBuildState,
) burstCheckOutcome {
	const timeout = lincheck.DefaultTimeout
	var runs []lincheck.ModelRun
	var outcome burstCheckOutcome
	var details []string
	var domainHist *lincheck.DomainHistory
	artifacts := map[string][]byte{}

	if len(built.domainOps) > 0 {
		finalDom := finalSnap.domainSnapshot()
		dh := lincheck.DomainHistory{
			SchemaVersion:    lincheck.SchemaVersion,
			Model:            lincheck.ModelDomainClaim,
			Eligibility:      lincheck.EligibilityEligible,
			InitialState:     initSnap.domainSnapshot(),
			Operations:       built.domainOps,
			FinalObservation: &finalDom,
		}
		v, err := lincheck.CheckDomainHistory(&dh, timeout)
		if err != nil {
			v = lincheck.VerdictInconclusive
		}
		domainHist = &dh
		runs = append(runs, lincheck.ModelRun{OpCount: len(built.domainOps), Verdict: v})
		outcome.DomainChecked = true
		outcome.TotalOps += len(built.domainOps)
		if v != lincheck.VerdictLinearizable {
			details = append(details, fmt.Sprintf("domain_claim=%s", v))
			if raw, mErr := lincheck.MarshalDomainHistory(dh); mErr == nil {
				artifacts["lincheck-history.json"] = raw
			}
		}
	}

	sortedApps := slices.Clone(apps)
	slices.Sort(sortedApps)
	for _, app := range sortedApps {
		mOps := built.metaOpsByApp[app]
		if len(mOps) == 0 {
			continue
		}
		finalMeta := finalSnap.metaSnapshotFor(app)
		mh := lincheck.MetaHistory{
			SchemaVersion:    lincheck.SchemaVersion,
			Model:            lincheck.ModelAppMeta,
			Eligibility:      lincheck.EligibilityEligible,
			App:              app,
			InitialState:     initSnap.metaSnapshotFor(app),
			Operations:       mOps,
			FinalObservation: &finalMeta,
		}
		v, err := lincheck.CheckMetaHistory(&mh, timeout)
		if err != nil {
			v = lincheck.VerdictInconclusive
		}
		runs = append(runs, lincheck.ModelRun{OpCount: len(mOps), Verdict: v})
		outcome.MetaAppsChecked++
		outcome.TotalOps += len(mOps)
		if v != lincheck.VerdictLinearizable {
			details = append(details, fmt.Sprintf("app_meta[%s]=%s", app, v))
			if raw, mErr := lincheck.MarshalMetaHistory(mh); mErr == nil {
				name := "lincheck-history.json"
				if _, exists := artifacts[name]; exists {
					name = fmt.Sprintf("lincheck-history-meta-%s.json", app)
				}
				artifacts[name] = raw
			}
		}
	}

	agg := lincheck.AggregateBurst(runs)
	outcome.Eligibility = agg.Eligibility
	outcome.IneligibleReason = agg.IneligibleReason
	outcome.Verdict = agg.Verdict
	if outcome.Eligibility == lincheck.EligibilityEligible && outcome.Verdict == lincheck.VerdictLinearizable {
		outcome.ParityErrors = checkQuiescentDomainParity(apps, finalSnap, built)
		if len(outcome.ParityErrors) > 0 && domainHist != nil {
			if raw, mErr := lincheck.MarshalDomainHistory(*domainHist); mErr == nil {
				artifacts["lincheck-history.json"] = raw
			}
		}
	}
	if len(details) > 0 {
		outcome.FailureDetail = strings.Join(details, "; ")
	}
	if len(artifacts) > 0 {
		outcome.FailureArtifacts = artifacts
	}
	return outcome
}

// checkQuiescentDomainParity asserts that after a clean, quiescent burst with no
// retained/uncertain domain claims, each app's committed domains in .alloc.state match
// its active release manifest domains (catching a faulty sync that returned and persisted stale domains).
func checkQuiescentDomainParity(apps []string, finalSnap burstSnapshot, built *burstBuildState) []string {
	var errs []string
	finalDom := finalSnap.domainSnapshot()
	for _, app := range apps {
		if built.uncertainApps[app] || !built.syncedApps[app] {
			continue
		}
		hasPending := false
		for _, c := range finalDom.Pending {
			if c.App == app {
				hasPending = true
				break
			}
		}
		if hasPending {
			continue
		}
		var committed []string
		for d, owner := range finalDom.Committed {
			if owner == app {
				committed = append(committed, d)
			}
		}
		slices.Sort(committed)

		if finalSnap.MetaPres[app] != PresencePresent {
			if len(committed) > 0 {
				errs = append(errs, fmt.Sprintf("absent app %s still owns committed domains %v", app, committed))
			}
			continue
		}
		meta := finalSnap.Meta[app]
		if meta.Status == state.StatusPurging {
			// Committed domains intentionally remain fenced until FinalizePurge runs.
			continue
		}
		if meta.Status == state.StatusUndeployed || meta.ActiveReleaseID == "" {
			if len(committed) > 0 {
				errs = append(errs, fmt.Sprintf("app %s (status=%s) still owns committed domains %v", app, meta.Status, committed))
			}
			continue
		}
		if mErr := finalSnap.ActiveDomainsErr[app]; mErr != nil {
			errs = append(errs, fmt.Sprintf("app %s active release %s manifest unreadable for parity check: %v",
				app, meta.ActiveReleaseID, mErr))
			continue
		}
		want, ok := finalSnap.ActiveDomains[app]
		if !ok {
			continue
		}
		normWant := validate.NormalizeDomains(want)
		if !slices.Equal(committed, normWant) {
			errs = append(errs, fmt.Sprintf("app %s quiescent committed domains=%v disagree with active release %s domains=%v",
				app, committed, meta.ActiveReleaseID, normWant))
		}
	}
	return errs
}
