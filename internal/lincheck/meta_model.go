package lincheck

import (
	"encoding/json/v2"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"time"

	"github.com/anishathalye/porcupine"

	"github.com/benalbrecht/sublet/internal/state"
)

// MetaOpKind identifies an operation in the per-app AppMetaModel.
type MetaOpKind string

const (
	OpMetaAllocate           MetaOpKind = "meta_allocate"
	OpMetaDeploy             MetaOpKind = "deploy"
	OpMetaStop               MetaOpKind = "stop"
	OpMetaStart              MetaOpKind = "start"
	OpMetaMaintenanceOn      MetaOpKind = "maintenance_on"
	OpMetaMaintenanceOff     MetaOpKind = "maintenance_off"
	OpMetaSecretSet          MetaOpKind = "secret_set"
	OpMetaSecretUnset        MetaOpKind = "secret_unset"
	OpMetaPurgeAdmit         MetaOpKind = "purge_admit"
	OpMetaPurgeFinalize      MetaOpKind = "purge_finalize"
	OpMetaPurgeRecoverAbsent MetaOpKind = "purge_recover_absent"
	OpMetaObserve            MetaOpKind = "observe_meta"
)

// MetaSnapshot is the sanitized per-app meta.toml projection modeled by AppMetaModel.
type MetaSnapshot struct {
	Exists          bool              `json:"exists,omitzero"`
	Status          state.AppStatus   `json:"status,omitempty"`
	Maintenance     bool              `json:"maintenance,omitzero"`
	ActiveReleaseID string            `json:"active_release_id,omitempty"`
	Releases        []string          `json:"releases,omitempty"`
	ActiveSecrets   map[string]string `json:"active_secrets,omitempty"`
}

// MetaSnapshotFromState converts a read-only state.Meta into a MetaSnapshot.
func MetaSnapshotFromState(exists bool, m *state.Meta) MetaSnapshot {
	if !exists || m == nil {
		return MetaSnapshot{}
	}
	return MetaSnapshot{
		Exists:          true,
		Status:          m.Status,
		Maintenance:     m.Maintenance,
		ActiveReleaseID: m.ActiveReleaseID,
		Releases:        slices.Clone(m.Releases),
		ActiveSecrets:   maps.Clone(m.ActiveSecrets),
	}
}

// CloneMetaSnapshot returns a deep copy of snap with normalized empty maps.
func CloneMetaSnapshot(snap MetaSnapshot) MetaSnapshot {
	if !snap.Exists {
		return MetaSnapshot{}
	}
	secrets := maps.Clone(snap.ActiveSecrets)
	if secrets == nil {
		secrets = map[string]string{}
	}
	return MetaSnapshot{
		Exists:          true,
		Status:          snap.Status,
		Maintenance:     snap.Maintenance,
		ActiveReleaseID: snap.ActiveReleaseID,
		Releases:        slices.Clone(snap.Releases),
		ActiveSecrets:   secrets,
	}
}

func metaSnapshotsEqual(a, b MetaSnapshot) bool {
	if a.Exists != b.Exists {
		return false
	}
	if !a.Exists {
		return true
	}
	return a.Status == b.Status &&
		a.Maintenance == b.Maintenance &&
		a.ActiveReleaseID == b.ActiveReleaseID &&
		slices.Equal(a.Releases, b.Releases) &&
		maps.Equal(nonNilStringMap(a.ActiveSecrets), nonNilStringMap(b.ActiveSecrets))
}

func nonNilStringMap(m map[string]string) map[string]string {
	if m == nil {
		return map[string]string{}
	}
	return m
}

// MetaOp is a single recorded operation in a per-app metadata linearizability history.
type MetaOp struct {
	OpID                int64           `json:"op_id"`
	ParentOp            int64           `json:"parent_op,omitzero"`
	Phase               uint8           `json:"phase,omitzero"`
	ClientID            int             `json:"client_id,omitzero"`
	App                 string          `json:"app"`
	Op                  MetaOpKind      `json:"op"`
	Call                int64           `json:"call"`
	Return              int64           `json:"return"`
	ExitCode            int             `json:"exit_code,omitzero"`
	Disposition         MetaDisposition `json:"disposition,omitempty"`
	DurabilityUncertain bool            `json:"durability_uncertain,omitzero"`
	ReleaseID           string          `json:"release_id,omitempty"`
	SecretKey           string          `json:"secret_key,omitempty"`
	SecretVersionToken  string          `json:"secret_version_token,omitempty"`
	Observed            *MetaSnapshot   `json:"observed,omitempty"`
}

// MetaHistory is the sanitized, replayable artifact for AppMetaModel.
type MetaHistory struct {
	SchemaVersion    int           `json:"schema_version"`
	Model            ModelKind     `json:"model"`
	Eligibility      Eligibility   `json:"eligibility"`
	IneligibleReason string        `json:"ineligible_reason,omitempty"`
	App              string        `json:"app"`
	InitialState     MetaSnapshot  `json:"initial_state"`
	Operations       []MetaOp      `json:"operations"`
	FinalObservation *MetaSnapshot `json:"final_observation,omitempty"`
	Verdict          Verdict       `json:"verdict,omitempty"`
	ViolationDetail  string        `json:"violation_detail,omitempty"`
}

// MarshalMetaHistory encodes a MetaHistory to JSON using encoding/json/v2.
func MarshalMetaHistory(h MetaHistory) ([]byte, error) {
	if h.SchemaVersion == 0 {
		h.SchemaVersion = SchemaVersion
	}
	if h.Model == "" {
		h.Model = ModelAppMeta
	}
	return json.Marshal(h)
}

// UnmarshalMetaHistory decodes a MetaHistory from JSON using encoding/json/v2.
func UnmarshalMetaHistory(raw []byte) (MetaHistory, error) {
	var h MetaHistory
	if err := json.Unmarshal(raw, &h); err != nil {
		return MetaHistory{}, err
	}
	if h.SchemaVersion != SchemaVersion {
		return MetaHistory{}, fmt.Errorf("unsupported lincheck history schema_version %d (want %d)", h.SchemaVersion, SchemaVersion)
	}
	return h, nil
}

type metaState struct {
	Exists        bool
	Meta          state.Meta
	MaxReleaseNum uint64
	PhaseProgress map[int64]uint8
}

func newMetaState(initial MetaSnapshot) metaState {
	norm := CloneMetaSnapshot(initial)
	st := metaState{
		Exists:        norm.Exists,
		PhaseProgress: map[int64]uint8{},
	}
	if norm.Exists {
		st.Meta = state.Meta{
			Status:          norm.Status,
			Maintenance:     norm.Maintenance,
			ActiveReleaseID: norm.ActiveReleaseID,
			Releases:        slices.Clone(norm.Releases),
			ActiveSecrets:   maps.Clone(norm.ActiveSecrets),
		}
		st.MaxReleaseNum = maxReleaseNumFromSnapshot(norm)
	}
	return st
}

func maxReleaseNumFromSnapshot(snap MetaSnapshot) uint64 {
	var hi uint64
	if n, ok := parseReleaseNum(snap.ActiveReleaseID); ok && n > hi {
		hi = n
	}
	for _, id := range snap.Releases {
		if n, ok := parseReleaseNum(id); ok && n > hi {
			hi = n
		}
	}
	return hi
}

func parseReleaseNum(id string) (uint64, bool) {
	if id == "" {
		return 0, false
	}
	n, err := strconv.ParseUint(id, 10, 64)
	if err != nil || n == 0 {
		return 0, false
	}
	return n, true
}

func (s metaState) clone() metaState {
	cp := metaState{
		Exists:        s.Exists,
		MaxReleaseNum: s.MaxReleaseNum,
		PhaseProgress: maps.Clone(s.PhaseProgress),
	}
	if s.Exists {
		cp.Meta = *s.Meta.Clone()
		if cp.Meta.ActiveSecrets == nil {
			cp.Meta.ActiveSecrets = map[string]string{}
		}
	}
	return cp
}

func (s metaState) snapshot() MetaSnapshot {
	if !s.Exists {
		return MetaSnapshot{}
	}
	return MetaSnapshot{
		Exists:          true,
		Status:          s.Meta.Status,
		Maintenance:     s.Meta.Maintenance,
		ActiveReleaseID: s.Meta.ActiveReleaseID,
		Releases:        s.Meta.Releases,
		ActiveSecrets:   s.Meta.ActiveSecrets,
	}
}

func metaStateEqual(a, b metaState) bool {
	if a.MaxReleaseNum != b.MaxReleaseNum || !maps.Equal(a.PhaseProgress, b.PhaseProgress) {
		return false
	}
	return metaSnapshotsEqual(a.snapshot(), b.snapshot())
}

// AppMetaModel builds the Porcupine NondeterministicModel for a single app's meta.toml,
// directly exercising state.Meta.Clone, state.Meta.Apply (state.Transition), and
// state.Meta.RecordRelease.
func AppMetaModel(initial MetaSnapshot) *porcupine.NondeterministicModel {
	initState := newMetaState(initial)
	return &porcupine.NondeterministicModel{
		Init: func() []any {
			return []any{initState.clone()}
		},
		Equal: func(s1, s2 any) bool {
			a, ok1 := s1.(metaState)
			b, ok2 := s2.(metaState)
			return ok1 && ok2 && metaStateEqual(a, b)
		},
		Step: func(stAny any, inAny any, _ any) []any {
			st, ok1 := stAny.(metaState)
			op, ok2 := inAny.(MetaOp)
			if !ok1 || !ok2 {
				return nil
			}
			return stepMetaState(st, op)
		},
	}
}

func stepMetaState(st metaState, op MetaOp) []any {
	switch op.Op {
	case OpMetaAllocate:
		return stepMetaAllocate(st, op)
	case OpMetaDeploy:
		return stepMetaDeploy(st, op)
	case OpMetaStop:
		return stepMetaLifecycle(st, op, state.EventStop)
	case OpMetaStart:
		return stepMetaLifecycle(st, op, state.EventStart)
	case OpMetaMaintenanceOn:
		return stepMetaLifecycle(st, op, state.EventMaintenanceOn)
	case OpMetaMaintenanceOff:
		return stepMetaLifecycle(st, op, state.EventMaintenanceOff)
	case OpMetaSecretSet:
		return stepMetaSecretSet(st, op)
	case OpMetaSecretUnset:
		return stepMetaSecretUnset(st, op)
	case OpMetaPurgeAdmit:
		return stepMetaPurgeAdmit(st, op)
	case OpMetaPurgeFinalize:
		return stepMetaPurgeFinalize(st, op)
	case OpMetaPurgeRecoverAbsent:
		return stepMetaPurgeRecoverAbsent(st)
	case OpMetaObserve:
		return stepMetaObserve(st, op)
	default:
		return nil
	}
}

func stepMetaAllocate(st metaState, op MetaOp) []any {
	if op.ParentOp > 0 && st.PhaseProgress[op.ParentOp] != 0 {
		return nil
	}
	if st.Exists {
		return nil
	}
	next := st.clone()
	next.Exists = true
	next.Meta = state.Meta{
		App:           op.App,
		Status:        state.StatusUndeployed,
		ActiveSecrets: map[string]string{},
	}
	if op.ParentOp > 0 {
		next.PhaseProgress[op.ParentOp] = 1
	}
	return []any{next}
}

func stepMetaDeploy(st metaState, op MetaOp) []any {
	if op.ParentOp > 0 && st.PhaseProgress[op.ParentOp] != 1 {
		return nil
	}
	next := st.clone()
	if op.ParentOp > 0 {
		next.PhaseProgress[op.ParentOp] = 2
	}

	switch op.Disposition {
	case MetaNotAttempted, MetaRejected:
		return []any{next}
	case MetaPurgingRejected:
		if !next.Exists || next.Meta.Status != state.StatusPurging {
			return nil
		}
		return []any{next}
	case MetaNewReleasePublished:
		if !next.Exists {
			return nil
		}
		num, ok := parseReleaseNum(op.ReleaseID)
		if !ok || num <= next.MaxReleaseNum {
			return nil
		}
		if err := next.Meta.Apply(state.EventDeployOK); err != nil {
			return nil
		}
		next.Meta.RecordRelease(op.ReleaseID, state.DefaultReleaseRetention)
		next.MaxReleaseNum = num
		return []any{next}
	case MetaFailedStatusPublished:
		if !next.Exists {
			return nil
		}
		if err := next.Meta.Apply(state.EventRecreateFailNoRollback); err != nil {
			return nil
		}
		return []any{next}
	case MetaAmbiguousPublish:
		return nil
	default:
		return nil
	}
}

func stepMetaLifecycle(st metaState, op MetaOp, ev state.LifecycleEvent) []any {
	switch op.Disposition {
	case MetaNotAttempted, MetaRejected:
		return []any{st}
	case MetaPurgingRejected:
		if !st.Exists || st.Meta.Status != state.StatusPurging {
			return nil
		}
		return []any{st}
	case MetaNewReleasePublished, MetaFailedStatusPublished, MetaAmbiguousPublish:
		return nil
	}
	if !st.Exists {
		return nil
	}
	next := st.clone()
	if err := next.Meta.Apply(ev); err != nil {
		return nil
	}
	return []any{next}
}

func stepMetaSecretSet(st metaState, op MetaOp) []any {
	if op.ParentOp > 0 && st.PhaseProgress[op.ParentOp] != 1 {
		return nil
	}
	if op.Disposition == MetaAmbiguousPublish {
		return stepMetaSecretSetAmbiguous(st, op)
	}
	next := st.clone()
	if op.ParentOp > 0 {
		next.PhaseProgress[op.ParentOp] = 2
	}
	switch op.Disposition {
	case MetaNotAttempted, MetaRejected:
		return []any{next}
	case MetaPurgingRejected:
		if !next.Exists || next.Meta.Status != state.StatusPurging {
			return nil
		}
		return []any{next}
	case MetaNewReleasePublished, MetaFailedStatusPublished, MetaAmbiguousPublish:
		return nil
	}

	if op.SecretKey == "" || op.SecretVersionToken == "" {
		return nil
	}
	if !next.Exists {
		next.Exists = true
		next.Meta = state.Meta{
			App:           op.App,
			Status:        state.StatusUndeployed,
			ActiveSecrets: map[string]string{},
		}
	}
	if next.Meta.Status == state.StatusPurging {
		return nil
	}
	next.Meta.ActiveSecrets[op.SecretKey] = op.SecretVersionToken
	return []any{next}
}

func stepMetaSecretSetAmbiguous(st metaState, op MetaOp) []any {
	if op.SecretKey == "" || op.SecretVersionToken == "" {
		return nil
	}
	unchanged := st.clone()
	if op.ParentOp > 0 {
		unchanged.PhaseProgress[op.ParentOp] = 2
	}
	if st.Exists {
		if st.Meta.Status == state.StatusPurging {
			return []any{unchanged}
		}
		applied := unchanged.clone()
		applied.Meta.ActiveSecrets[op.SecretKey] = op.SecretVersionToken
		return []any{unchanged, applied}
	}

	// Starting absent: three legal outcomes — absent, allocated without key, or allocated with token.
	allocOnly := unchanged.clone()
	allocOnly.Exists = true
	allocOnly.Meta = state.Meta{
		App:           op.App,
		Status:        state.StatusUndeployed,
		ActiveSecrets: map[string]string{},
	}
	allocWithToken := allocOnly.clone()
	allocWithToken.Meta.ActiveSecrets[op.SecretKey] = op.SecretVersionToken
	return []any{unchanged, allocOnly, allocWithToken}
}

func stepMetaSecretUnset(st metaState, op MetaOp) []any {
	switch op.Disposition {
	case MetaNotAttempted, MetaRejected:
		return []any{st}
	case MetaPurgingRejected:
		if !st.Exists || st.Meta.Status != state.StatusPurging {
			return nil
		}
		return []any{st}
	case MetaNewReleasePublished, MetaFailedStatusPublished, MetaAmbiguousPublish:
		return nil
	}
	if !st.Exists || st.Meta.Status == state.StatusPurging || op.SecretKey == "" {
		return nil
	}
	next := st.clone()
	delete(next.Meta.ActiveSecrets, op.SecretKey)
	return []any{next}
}

func stepMetaPurgeAdmit(st metaState, op MetaOp) []any {
	if op.ParentOp > 0 && st.PhaseProgress[op.ParentOp] != 0 {
		return nil
	}
	if !st.Exists {
		return nil
	}
	next := st.clone()
	if err := next.Meta.Apply(state.EventPurgeBegin); err != nil {
		return nil
	}
	if op.ParentOp > 0 {
		next.PhaseProgress[op.ParentOp] = 1
	}
	return []any{next}
}

func stepMetaPurgeFinalize(st metaState, op MetaOp) []any {
	if op.ParentOp > 0 && st.PhaseProgress[op.ParentOp] != 1 {
		return nil
	}
	if !st.Exists || st.Meta.Status != state.StatusPurging {
		return nil
	}
	next := st.clone()
	next.Exists = false
	next.Meta = state.Meta{}
	next.MaxReleaseNum = 0
	if op.ParentOp > 0 {
		next.PhaseProgress[op.ParentOp] = 2
	}
	return []any{next}
}

func stepMetaPurgeRecoverAbsent(st metaState) []any {
	if st.Exists {
		return nil
	}
	return []any{st}
}

func stepMetaObserve(st metaState, op MetaOp) []any {
	if op.Observed == nil {
		return nil
	}
	want := CloneMetaSnapshot(*op.Observed)
	if !metaSnapshotsEqual(st.snapshot(), want) {
		return nil
	}
	return []any{st}
}

// CheckMetaHistory validates caller contracts and checks h against AppMetaModel.
func CheckMetaHistory(h *MetaHistory, timeout time.Duration) (Verdict, error) {
	if h == nil || len(h.Operations) == 0 {
		return "", ErrEmptyOperations
	}
	for _, op := range h.Operations {
		if err := ValidateCallerContract(op.ExitCode, op.ParentOp, op.Disposition, ""); err != nil {
			h.Verdict = VerdictIllegal
			h.ViolationDetail = fmt.Sprintf("op %d (%s): %v", op.OpID, op.Op, err)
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
		obsSnap := CloneMetaSnapshot(*h.FinalObservation)
		obsOp := MetaOp{
			App:      h.App,
			Op:       OpMetaObserve,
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

	verdict, err := CheckModel(AppMetaModel(h.InitialState), ops, timeout)
	if err != nil {
		return "", err
	}
	h.Verdict = verdict
	if verdict == VerdictLinearizable {
		h.ViolationDetail = ""
	}
	return verdict, nil
}
