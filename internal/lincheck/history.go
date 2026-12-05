package lincheck

import (
	"encoding/json/v2"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// SchemaVersion is the current wire version for sanitized lincheck-history.json artifacts.
const SchemaVersion = 1

// ModelKind identifies which sequential specification checked a history.
type ModelKind string

const (
	ModelDomainClaim ModelKind = "domain_claim"
	ModelAppMeta     ModelKind = "app_meta"
)

// Eligibility reports whether a history was eligible for linearizability checking.
type Eligibility string

const (
	EligibilityEligible   Eligibility = "eligible"
	EligibilityNotChecked Eligibility = "not_checked"
)

// Standard ineligibility reasons (never counted as passes).
const (
	NotCheckedNoModeledOps         = "no_modeled_operations"
	NotCheckedWriterUnconfirmed    = "writer_quiescence_unconfirmed"
	NotCheckedPriorWriterUnconfirm = "prior_writer_quiescence_unconfirmed"
	NotCheckedRetainedReclaimable  = "retained_claim_reclaimable"
)

// Verdict is the outcome of a linearizability check.
type Verdict string

const (
	VerdictLinearizable Verdict = "linearizable"
	VerdictIllegal      Verdict = "illegal"
	VerdictInconclusive Verdict = "inconclusive"
)

// DomainDisposition captures the machine-readable domain-claim outcome of an operation.
type DomainDisposition string

const (
	DomainNotAttempted   DomainDisposition = "not_attempted"
	DomainConflict       DomainDisposition = "conflict"
	DomainReleased       DomainDisposition = "released"
	DomainRetained       DomainDisposition = "retained"
	DomainCleanupUnknown DomainDisposition = "cleanup_unknown"
	DomainSynced         DomainDisposition = "synced"
)

// MetaDisposition captures the machine-readable metadata outcome of an operation.
type MetaDisposition string

const (
	MetaNotAttempted          MetaDisposition = "not_attempted"
	MetaRejected              MetaDisposition = "rejected"
	MetaPurgingRejected       MetaDisposition = "purging_rejected"
	MetaNewReleasePublished   MetaDisposition = "new_release_published"
	MetaFailedStatusPublished MetaDisposition = "failed_status_published"
	MetaAmbiguousPublish      MetaDisposition = "ambiguous_publish"
)

// DomainOpKind identifies an operation in the DomainClaimModel.
type DomainOpKind string

const (
	OpDomainClaim                 DomainOpKind = "claim"
	OpDomainSync                  DomainOpKind = "sync"
	OpDomainCommit                DomainOpKind = "commit"
	OpDomainRelease               DomainOpKind = "release"
	OpDomainClearCommittedAndDead DomainOpKind = "clear_committed_and_dead"
	OpDomainObserve               DomainOpKind = "observe_domains"
)

// PendingClaimSnapshot is the sanitized domain-claim state modeled by DomainClaimModel.
type PendingClaimSnapshot struct {
	App     string   `json:"app"`
	Domains []string `json:"domains,omitempty"`
}

// DomainSnapshot is a read-only point-in-time snapshot of .alloc.state's domain registry.
type DomainSnapshot struct {
	Committed map[string]string               `json:"committed,omitempty"`
	Pending   map[string]PendingClaimSnapshot `json:"pending,omitempty"`
}

// DomainOp is a single recorded operation in a domain-claim linearizability history.
type DomainOp struct {
	OpID                int64             `json:"op_id"`
	ParentOp            int64             `json:"parent_op,omitzero"`
	Phase               uint8             `json:"phase,omitzero"`
	ClientID            int               `json:"client_id,omitzero"`
	App                 string            `json:"app,omitempty"`
	Op                  DomainOpKind      `json:"op"`
	Call                int64             `json:"call"`
	Return              int64             `json:"return"`
	ExitCode            int               `json:"exit_code,omitzero"`
	Disposition         DomainDisposition `json:"disposition,omitempty"`
	MetaDisposition     MetaDisposition   `json:"meta_disposition,omitempty"`
	DurabilityUncertain bool              `json:"durability_uncertain,omitzero"`
	ClaimID             string            `json:"claim_id,omitempty"`
	Domains             []string          `json:"domains,omitempty"`
	Observed            *DomainSnapshot   `json:"observed,omitempty"`
}

// DomainHistory is the sanitized, replayable artifact for DomainClaimModel.
type DomainHistory struct {
	SchemaVersion    int             `json:"schema_version"`
	Model            ModelKind       `json:"model"`
	Eligibility      Eligibility     `json:"eligibility"`
	IneligibleReason string          `json:"ineligible_reason,omitempty"`
	InitialState     DomainSnapshot  `json:"initial_state"`
	Operations       []DomainOp      `json:"operations"`
	FinalObservation *DomainSnapshot `json:"final_observation,omitempty"`
	Verdict          Verdict         `json:"verdict,omitempty"`
	ViolationDetail  string          `json:"violation_detail,omitempty"`
}

// MarshalDomainHistory encodes a DomainHistory to JSON using encoding/json/v2.
func MarshalDomainHistory(h DomainHistory) ([]byte, error) {
	if h.SchemaVersion == 0 {
		h.SchemaVersion = SchemaVersion
	}
	if h.Model == "" {
		h.Model = ModelDomainClaim
	}
	return json.Marshal(h)
}

// UnmarshalDomainHistory decodes a DomainHistory from JSON using encoding/json/v2.
func UnmarshalDomainHistory(raw []byte) (DomainHistory, error) {
	var h DomainHistory
	if err := json.Unmarshal(raw, &h); err != nil {
		return DomainHistory{}, err
	}
	if h.SchemaVersion != SchemaVersion {
		return DomainHistory{}, fmt.Errorf("unsupported lincheck history schema_version %d (want %d)", h.SchemaVersion, SchemaVersion)
	}
	return h, nil
}

// ValidateCallerContract verifies that an operation's caller-visible exit code agrees with
// its internal metadata and domain dispositions before Porcupine replay.
func ValidateCallerContract(exitCode int, parentOp int64, metaDisp MetaDisposition, domainDisp DomainDisposition) error {
	if exitCode != 0 {
		// Non-zero exit is legal with post-commit warnings / ErrDirSync (e.g. new_release_published,
		// failed_status_published, synced, retained, released, cleanup_unknown, conflict, rejected).
		return nil
	}
	switch metaDisp {
	case MetaRejected, MetaPurgingRejected, MetaFailedStatusPublished, MetaAmbiguousPublish:
		return fmt.Errorf("caller exited 0 despite metadata disposition %q", metaDisp)
	case MetaNotAttempted, MetaNewReleasePublished:
	}
	switch domainDisp {
	case DomainConflict:
		return fmt.Errorf("caller exited 0 despite domain disposition %q", domainDisp)
	case DomainReleased, DomainRetained, DomainCleanupUnknown:
		if parentOp > 0 {
			return fmt.Errorf("two-phase caller (parent_op=%d) exited 0 despite domain disposition %q", parentOp, domainDisp)
		}
	case DomainNotAttempted, DomainSynced:
	}
	return nil
}

// NormalizeDomains returns a lowercased, trimmed, deduplicated, sorted copy of domains,
// matching internal/state/domains.go's normalizeDomains contract.
func NormalizeDomains(domains []string) []string {
	if len(domains) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(domains))
	out := make([]string, 0, len(domains))
	for _, raw := range domains {
		d := strings.ToLower(strings.TrimSpace(raw))
		if d == "" {
			continue
		}
		if _, dup := seen[d]; dup {
			continue
		}
		seen[d] = struct{}{}
		out = append(out, d)
	}
	slices.Sort(out)
	return out
}

// CloneDomainSnapshot returns a deep, normalized copy of snap.
func CloneDomainSnapshot(snap DomainSnapshot) DomainSnapshot {
	committed := make(map[string]string, len(snap.Committed))
	for d, app := range snap.Committed {
		nd := strings.ToLower(strings.TrimSpace(d))
		if nd == "" {
			continue
		}
		committed[nd] = app
	}
	pending := make(map[string]PendingClaimSnapshot, len(snap.Pending))
	for id, c := range snap.Pending {
		pending[id] = PendingClaimSnapshot{
			App:     c.App,
			Domains: NormalizeDomains(c.Domains),
		}
	}
	return DomainSnapshot{
		Committed: committed,
		Pending:   pending,
	}
}

func snapshotsEqual(a, b DomainSnapshot) bool {
	if !maps.Equal(a.Committed, b.Committed) {
		return false
	}
	if len(a.Pending) != len(b.Pending) {
		return false
	}
	for id, ca := range a.Pending {
		cb, ok := b.Pending[id]
		if !ok || ca.App != cb.App || !slices.Equal(ca.Domains, cb.Domains) {
			return false
		}
	}
	return true
}
