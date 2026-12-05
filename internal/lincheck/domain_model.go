package lincheck

import (
	"maps"
	"slices"
	"time"

	"github.com/anishathalye/porcupine"

	"github.com/benalbrecht/sublet/internal/validate"
)

type domainState struct {
	Committed     map[string]string
	Pending       map[string]PendingClaimSnapshot
	PhaseProgress map[int64]uint8
}

func newDomainState(initial DomainSnapshot) domainState {
	norm := CloneDomainSnapshot(initial)
	return domainState{
		Committed:     norm.Committed,
		Pending:       norm.Pending,
		PhaseProgress: map[int64]uint8{},
	}
}

func (s domainState) clone() domainState {
	pending := make(map[string]PendingClaimSnapshot, len(s.Pending))
	for id, c := range s.Pending {
		pending[id] = PendingClaimSnapshot{
			App:     c.App,
			Domains: slices.Clone(c.Domains),
		}
	}
	return domainState{
		Committed:     maps.Clone(s.Committed),
		Pending:       pending,
		PhaseProgress: maps.Clone(s.PhaseProgress),
	}
}

func (s domainState) snapshot() DomainSnapshot {
	return DomainSnapshot{
		Committed: s.Committed,
		Pending:   s.Pending,
	}
}

func domainStateEqual(a, b domainState) bool {
	if !maps.Equal(a.PhaseProgress, b.PhaseProgress) {
		return false
	}
	return snapshotsEqual(a.snapshot(), b.snapshot())
}

// DomainClaimModel builds the Porcupine NondeterministicModel for Sublet's global
// domain registry (.alloc.state) using live-claimant semantics and explicit per-parent
// phase ordering (PhaseProgress).
func DomainClaimModel(initial DomainSnapshot) *porcupine.NondeterministicModel {
	initState := newDomainState(initial)
	return &porcupine.NondeterministicModel{
		Init: func() []any {
			return []any{initState.clone()}
		},
		Equal: func(s1, s2 any) bool {
			a, ok1 := s1.(domainState)
			b, ok2 := s2.(domainState)
			return ok1 && ok2 && domainStateEqual(a, b)
		},
		Step: func(state any, input any, _ any) []any {
			st, ok1 := state.(domainState)
			op, ok2 := input.(DomainOp)
			if !ok1 || !ok2 {
				return nil
			}
			return stepDomainState(st, op)
		},
	}
}

func stepDomainState(st domainState, op DomainOp) []any {
	switch op.Op {
	case OpDomainClaim:
		return stepDomainClaim(st, op)
	case OpDomainSync, OpDomainCommit:
		return stepDomainSync(st, op)
	case OpDomainRelease:
		return stepDomainRelease(st, op)
	case OpDomainClearCommittedAndDead:
		return stepDomainClearCommitted(st, op)
	case OpDomainObserve:
		return stepDomainObserve(st, op)
	default:
		return nil
	}
}

func stepDomainClaim(st domainState, op DomainOp) []any {
	if op.Disposition == DomainNotAttempted {
		return []any{st}
	}
	if op.ParentOp > 0 && st.PhaseProgress[op.ParentOp] != 0 {
		return nil
	}
	domains := validate.NormalizeDomains(op.Domains)
	hasConflict := hasCrossAppDomainConflict(st, op.App, domains)

	if op.Disposition == DomainConflict {
		if !hasConflict {
			return nil
		}
		// Conflict is a pure stutter: do not advance PhaseProgress.
		return []any{st}
	}

	if hasConflict || op.ClaimID == "" {
		return nil
	}
	next := st.clone()
	if op.ParentOp > 0 {
		next.PhaseProgress[op.ParentOp] = 1
	}
	next.Pending[op.ClaimID] = PendingClaimSnapshot{
		App:     op.App,
		Domains: domains,
	}
	return []any{next}
}

func stepDomainSync(st domainState, op DomainOp) []any {
	if op.ParentOp > 0 && st.PhaseProgress[op.ParentOp] != 1 {
		return nil
	}
	domains := validate.NormalizeDomains(op.Domains)
	hasConflict := hasCrossAppDomainConflict(st, op.App, domains)

	if op.Disposition == DomainConflict {
		if !hasConflict {
			return nil
		}
		// Conflict is a pure stutter: do not advance PhaseProgress.
		return []any{st}
	}

	if hasConflict {
		return nil
	}
	next := st.clone()
	if op.ParentOp > 0 {
		next.PhaseProgress[op.ParentOp] = 2
	}
	if op.ClaimID != "" {
		delete(next.Pending, op.ClaimID)
	}
	clearCommittedForApp(next.Committed, op.App)
	for _, d := range domains {
		next.Committed[d] = op.App
	}
	return []any{next}
}

func stepDomainRelease(st domainState, op DomainOp) []any {
	if op.ParentOp > 0 && st.PhaseProgress[op.ParentOp] != 1 {
		return nil
	}
	switch op.Disposition {
	case DomainRetained:
		// Known pre-rename release failure never publishes a deletion; claim must remain.
		next := st.clone()
		if op.ParentOp > 0 {
			next.PhaseProgress[op.ParentOp] = 2
		}
		return []any{next}
	case DomainCleanupUnknown:
		retained := st.clone()
		released := st.clone()
		if op.ParentOp > 0 {
			retained.PhaseProgress[op.ParentOp] = 2
			released.PhaseProgress[op.ParentOp] = 2
		}
		if op.ClaimID != "" {
			delete(released.Pending, op.ClaimID)
		}
		return []any{retained, released}
	case DomainReleased, "":
		next := st.clone()
		if op.ParentOp > 0 {
			next.PhaseProgress[op.ParentOp] = 2
		}
		if op.ClaimID != "" {
			delete(next.Pending, op.ClaimID)
		}
		return []any{next}
	case DomainNotAttempted, DomainConflict, DomainSynced:
		return nil
	default:
		return nil
	}
}

func stepDomainClearCommitted(st domainState, op DomainOp) []any {
	next := st.clone()
	clearCommittedForApp(next.Committed, op.App)
	return []any{next}
}

func stepDomainObserve(st domainState, op DomainOp) []any {
	if op.Observed == nil {
		return nil
	}
	want := CloneDomainSnapshot(*op.Observed)
	if !snapshotsEqual(st.snapshot(), want) {
		return nil
	}
	return []any{st}
}

func hasCrossAppDomainConflict(st domainState, selfApp string, normalized []string) bool {
	if len(normalized) == 0 {
		return false
	}
	want := make(map[string]struct{}, len(normalized))
	for _, d := range normalized {
		if owner, exists := st.Committed[d]; exists && owner != selfApp {
			return true
		}
		want[d] = struct{}{}
	}
	for _, claim := range st.Pending {
		if claim.App == selfApp {
			continue
		}
		for _, d := range claim.Domains {
			if _, ok := want[d]; ok {
				return true
			}
		}
	}
	return false
}

func clearCommittedForApp(committed map[string]string, app string) {
	for d, owner := range committed {
		if owner == app {
			delete(committed, d)
		}
	}
}

// CheckDomainHistory validates caller contracts and checks h against DomainClaimModel.
func CheckDomainHistory(h *DomainHistory, timeout time.Duration) (Verdict, error) {
	if h == nil || len(h.Operations) == 0 {
		return "", ErrEmptyOperations
	}
	for _, op := range h.Operations {
		if !ValidateCallerContract(op.ExitCode, op.ParentOp, op.MetaDisposition, op.Disposition) {
			h.Verdict = VerdictIllegal
			return VerdictIllegal, nil
		}
	}

	ops := make([]porcupine.Operation, 0, len(h.Operations)+1)
	var maxReturn int64
	for _, op := range h.Operations {
		if op.Return > maxReturn {
			maxReturn = op.Return
		}
		ops = append(ops, porcupine.Operation{
			ClientId: op.ClientID,
			Input:    op,
			Call:     op.Call,
			Return:   op.Return,
		})
	}
	if h.FinalObservation != nil {
		obsSeq := maxReturn + 1
		obsSnap := CloneDomainSnapshot(*h.FinalObservation)
		obsOp := DomainOp{
			Op:       OpDomainObserve,
			Call:     obsSeq,
			Return:   obsSeq,
			Observed: &obsSnap,
		}
		ops = append(ops, porcupine.Operation{
			Input:  obsOp,
			Call:   obsSeq,
			Return: obsSeq,
		})
	}

	verdict, err := CheckModel(DomainClaimModel(h.InitialState), ops, timeout)
	if err != nil {
		return "", err
	}
	h.Verdict = verdict
	return verdict, nil
}
