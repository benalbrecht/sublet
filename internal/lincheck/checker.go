package lincheck

import (
	"errors"
	"sync/atomic"
	"time"

	"github.com/anishathalye/porcupine"
)

// DefaultTimeout bounds Porcupine search per model check.
const DefaultTimeout = 2 * time.Second

// ErrEmptyOperations is returned when a model checker is invoked with zero operations.
var ErrEmptyOperations = errors.New("lincheck: cannot check empty operation list")

// Sequencer generates strictly monotonic sequence numbers for Tier 1 linearizability tests.
type Sequencer struct {
	next atomic.Int64
}

// Next returns the next strictly increasing positive sequence number.
func (s *Sequencer) Next() int64 {
	return s.next.Add(1)
}

// CheckModel runs Porcupine's NondeterministicModel checker with a strict timeout.
// Empty histories are rejected rather than vacuously passing.
func CheckModel(model *porcupine.NondeterministicModel, ops []porcupine.Operation, timeout time.Duration) (Verdict, error) {
	if len(ops) == 0 {
		return "", ErrEmptyOperations
	}
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	res := porcupine.CheckOperationsTimeout(model.ToModel(), ops, timeout)
	switch res {
	case porcupine.Ok:
		return VerdictLinearizable, nil
	case porcupine.Illegal:
		return VerdictIllegal, nil
	default:
		// porcupine.Unknown (timeout) is never treated as a pass.
		return VerdictInconclusive, nil
	}
}

// ModelRun summarizes one model's execution inside a burst.
type ModelRun struct {
	Kind    ModelKind
	OpCount int
	Verdict Verdict
}

// BurstCheckResult is the aggregated verdict across all models checked for a burst.
type BurstCheckResult struct {
	Eligibility      Eligibility `json:"eligibility"`
	IneligibleReason string      `json:"ineligible_reason,omitempty"`
	Verdict          Verdict     `json:"verdict,omitempty"`
	ModelsChecked    int         `json:"models_checked"`
	TotalOps         int         `json:"total_ops"`
}

// AggregateBurst combines verdicts across checked models.
// Models with zero operations are skipped; if zero models had operations, the burst is
// reported as not_checked (no_modeled_operations) and never aggregates to a pass.
func AggregateBurst(runs []ModelRun) BurstCheckResult {
	var res BurstCheckResult
	hasIllegal := false
	hasInconclusive := false

	for _, run := range runs {
		if run.OpCount <= 0 {
			continue
		}
		res.ModelsChecked++
		res.TotalOps += run.OpCount
		switch run.Verdict {
		case VerdictIllegal:
			hasIllegal = true
		case VerdictInconclusive:
			hasInconclusive = true
		case VerdictLinearizable:
		}
	}

	if res.ModelsChecked == 0 {
		res.Eligibility = EligibilityNotChecked
		res.IneligibleReason = NotCheckedNoModeledOps
		return res
	}

	res.Eligibility = EligibilityEligible
	switch {
	case hasIllegal:
		res.Verdict = VerdictIllegal
	case hasInconclusive:
		res.Verdict = VerdictInconclusive
	default:
		res.Verdict = VerdictLinearizable
	}
	return res
}
