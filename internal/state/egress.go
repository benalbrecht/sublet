package state

import (
	"bytes"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"github.com/BurntSushi/toml"

	"github.com/benalbrecht/sublet/internal/atomicfile"
	"github.com/benalbrecht/sublet/internal/validate"
)

const (
	// EgressUIDMapDirName is the subdirectory under BaseDir holding uidmap.json.
	EgressUIDMapDirName = "egress"
	// UIDMapFileName is the JSON file mapping app -> uid_offset for sublet-egress.
	UIDMapFileName = "uidmap.json"
	allocStateFile = "apps/.alloc.state"
)

// UIDMapFile is the non-secret app -> uid_offset mapping written atomically under .alloc.lock
// by state.Store (mode 0640 sublet-runtime:sublet-egress) and read by sublet-egress.
type UIDMapFile struct {
	Generation uint64         `json:"generation,omitzero"`
	Apps       map[string]int `json:"apps"`
}

// allocState tracks monotonic ID/port allocation cursors, UIDMap generation, and
// the host's /etc/subuid & /etc/subgid start offsets under .alloc.lock so drift
// underneath existing volumes fails fast.
type allocState struct {
	NextID        int                    `toml:"next_id"`
	NextPort      int                    `toml:"next_port"`
	UIDGen        uint64                 `toml:"uid_gen"`
	SubUIDStart   int                    `toml:"subuid_start,omitempty"`
	SubGIDStart   int                    `toml:"subgid_start,omitempty"`
	Domains       map[string]string      `toml:"domains,omitempty"`
	PendingClaims map[string]DomainClaim `toml:"pending_claims,omitempty"`
}

// AllocSubIDStarts returns the persisted subordinate UID/GID start offsets recorded
// in apps/.alloc.state, or recorded=false when not yet captured.
func (s *Store) AllocSubIDStarts() (uidStart, gidStart int, recorded bool, err error) {
	st, err := s.loadAllocStateLocked()
	if err != nil {
		return 0, 0, false, err
	}
	if st.SubUIDStart <= 0 || st.SubGIDStart <= 0 {
		return 0, 0, false, nil
	}
	return st.SubUIDStart, st.SubGIDStart, true, nil
}

// VerifyAndBackfillSubIDStarts verifies that the host's subordinate UID/GID start
// offsets for sublet-runtime have not drifted underneath existing volumes.
// On upgraded hosts where apps/.alloc.state does not yet record start offsets, it
// backfills them atomically under .alloc.lock.
// Lock ordering: callers must NOT hold any per-app flock (apps/.locks/<app>.lock).
func (s *Store) VerifyAndBackfillSubIDStarts() error {
	if s.SubIDProvider == nil {
		return nil
	}
	liveUID, liveGID, ok := s.SubIDProvider()
	if !ok || liveUID <= 0 || liveGID <= 0 {
		return nil
	}
	// Fast path: check persisted starts without acquiring .alloc.lock.
	st, err := s.loadAllocStateLocked()
	if err != nil {
		return err
	}
	if st.SubUIDStart > 0 && st.SubGIDStart > 0 {
		return checkSubIDDrift(st.SubUIDStart, st.SubGIDStart, liveUID, liveGID)
	}

	allocLock, err := s.acquireLock(filepath.Join("apps", ".alloc.lock"))
	if err != nil {
		return err
	}
	defer func() { _ = allocLock.unlock() }()

	st, err = s.loadAllocStateLocked()
	if err != nil {
		return err
	}
	if st.SubUIDStart > 0 && st.SubGIDStart > 0 {
		return checkSubIDDrift(st.SubUIDStart, st.SubGIDStart, liveUID, liveGID)
	}
	st.SubUIDStart = liveUID
	st.SubGIDStart = liveGID
	return s.saveAllocStateLocked(st)
}

func checkSubIDDrift(recordedUID, recordedGID, liveUID, liveGID int) error {
	if recordedUID == liveUID && recordedGID == liveGID {
		return nil
	}
	return fmt.Errorf(
		"host /etc/subuid or /etc/subgid start offset drifted for sublet-runtime (recorded %d:%d, current %d:%d); refusing to deploy to prevent volume UID/GID corruption — restore original /etc/subuid & /etc/subgid entries or migrate volume ownership",
		recordedUID, recordedGID, liveUID, liveGID,
	)
}

func (s *Store) loadAllocStateLocked() (allocState, error) {
	st := allocState{
		NextID:        1,
		NextPort:      MinAppPort,
		Domains:       map[string]string{},
		PendingClaims: map[string]DomainClaim{},
	}
	raw, err := s.root.ReadFile(allocStateFile)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return st, nil
		}
		return allocState{}, fmt.Errorf("read %s: %w", allocStateFile, err)
	}
	if err := toml.Unmarshal(raw, &st); err != nil {
		return allocState{}, fmt.Errorf("decode %s: %w", allocStateFile, err)
	}
	if st.NextID < 1 || st.NextID > MaxAppID {
		st.NextID = 1
	}
	if st.NextPort < MinAppPort || st.NextPort > MaxAppPort-1 || st.NextPort%2 != 0 {
		st.NextPort = MinAppPort
	}
	if st.Domains == nil {
		st.Domains = map[string]string{}
	}
	if st.PendingClaims == nil {
		st.PendingClaims = map[string]DomainClaim{}
	}
	return st, nil
}

func (s *Store) saveAllocStateLocked(st allocState) error {
	var buf bytes.Buffer
	if err := toml.NewEncoder(&buf).Encode(st); err != nil {
		return fmt.Errorf("encode %s: %w", allocStateFile, err)
	}
	if err := atomicfile.Write(s.root, allocStateFile, buf.Bytes(), 0o600); err != nil {
		return err
	}
	_ = atomicfile.RemoveTempsFor(s.root, filepath.Dir(allocStateFile), filepath.Base(allocStateFile))
	return nil
}

// SyncEgressUIDMap acquires .alloc.lock, increments the UIDMap generation, and atomically
// writes the current app -> uid_offset snapshot to uidmap.json.
// Lock ordering: callers must NOT hold any per-app flock (apps/.locks/<app>.lock).
func (s *Store) SyncEgressUIDMap() error {
	allocLock, err := s.acquireLock(filepath.Join("apps", ".alloc.lock"))
	if err != nil {
		return err
	}
	defer func() { _ = allocLock.unlock() }()
	return s.bumpAndWriteUIDMapLocked()
}

func (s *Store) bumpAndWriteUIDMapLocked() error {
	st, err := s.loadAllocStateLocked()
	if err != nil {
		return err
	}
	st.UIDGen++
	if err := s.saveAllocStateLocked(st); err != nil {
		return err
	}
	return s.writeUIDMapLocked(st.UIDGen)
}

func (s *Store) pruneAppDomainsAndDeadClaimsLocked(st *allocState, app string) bool {
	changed := clearAppDomainsFromState(st, app, false)
	for id, claim := range st.PendingClaims {
		if claim.App != app {
			continue
		}
		if s.isPIDAlive(claim.PID) {
			continue
		}
		delete(st.PendingClaims, id)
		changed = true
	}
	return changed
}

func (s *Store) clearDomainsLocked(app string) (uint64, error) {
	st, err := s.loadAllocStateLocked()
	if err != nil {
		return 0, err
	}
	s.pruneAppDomainsAndDeadClaimsLocked(&st, app)
	st.UIDGen++
	if err := s.saveAllocStateLocked(st); err != nil {
		return 0, err
	}
	return st.UIDGen, nil
}

func (s *Store) clearDomainsAndWriteUIDMapLocked(app string) error {
	gen, err := s.clearDomainsLocked(app)
	if err != nil {
		return err
	}
	return s.writeUIDMapLocked(gen)
}

func (s *Store) readCurrentUIDMap() map[string]int {
	var (
		raw []byte
		err error
	)
	if s.EgressUIDMapDir == "" {
		raw, err = s.root.ReadFile(filepath.Join(EgressUIDMapDirName, UIDMapFileName))
	} else {
		root, openErr := os.OpenRoot(s.EgressUIDMapDir)
		if openErr != nil {
			return nil
		}
		raw, err = root.ReadFile(UIDMapFileName)
		_ = root.Close()
	}
	if err != nil {
		return nil
	}
	var payload UIDMapFile
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil
	}
	return payload.Apps
}

func (s *Store) writeUIDMapLocked(gen uint64) error {
	f, err := s.root.Open("apps")
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return s.writeUIDMapPayload(UIDMapFile{Generation: gen, Apps: map[string]int{}})
		}
		return fmt.Errorf("list apps for uidmap: %w", err)
	}
	entries, readErr := f.ReadDir(-1)
	_ = f.Close()
	if readErr != nil {
		return fmt.Errorf("list apps for uidmap: %w", readErr)
	}

	prevOffsets := s.readCurrentUIDMap()
	offsets := make(map[string]int, len(entries))
	for _, e := range entries {
		name := e.Name()
		if !e.IsDir() || validate.AppName(name) != nil {
			continue
		}
		meta, loadErr := s.LoadMeta(name)
		if loadErr != nil {
			if errors.Is(loadErr, os.ErrNotExist) {
				continue
			}
			// Corrupt sibling meta.toml: preserve its last known UIDOffset from uidmap.json
			// so live egress/stats SO_PEERCRED attribution stays intact without blocking purge
			// of healthy sibling apps or of the corrupt app itself.
			if prev, ok := prevOffsets[name]; ok && prev >= 1 {
				offsets[name] = prev
				fmt.Fprintf(os.Stderr, "sublet: warning: corrupt meta.toml for %q; preserving existing uidmap entry\n", name)
			} else {
				fmt.Fprintf(os.Stderr, "sublet: warning: corrupt meta.toml for %q; omitting from uidmap (no prior entry)\n", name)
			}
			continue
		}
		if meta.UIDOffset >= 1 {
			offsets[meta.App] = meta.UIDOffset
		}
	}
	return s.writeUIDMapPayload(UIDMapFile{
		Generation: gen,
		Apps:       offsets,
	})
}

func (s *Store) writeUIDMapPayload(payload UIDMapFile) error {
	clean := make(map[string]int, len(payload.Apps))
	for _, app := range slices.Sorted(maps.Keys(payload.Apps)) {
		if err := validate.AppName(app); err != nil {
			return err
		}
		off := payload.Apps[app]
		if off < 1 {
			return fmt.Errorf("uidmap %q: invalid uid_offset %d", app, off)
		}
		clean[app] = off
	}
	raw, err := json.Marshal(UIDMapFile{
		Generation: payload.Generation,
		Apps:       clean,
	})
	if err != nil {
		return fmt.Errorf("marshal uidmap: %w", err)
	}
	raw = append(raw, '\n')

	if s.EgressUIDMapDir == "" {
		if err := atomicfile.Write(s.root, filepath.Join(EgressUIDMapDirName, UIDMapFileName), raw, 0o640); err != nil {
			return err
		}
		_ = atomicfile.RemoveTempsFor(s.root, EgressUIDMapDirName, UIDMapFileName)
		return nil
	}
	if err := os.MkdirAll(s.EgressUIDMapDir, 0o750); err != nil {
		return fmt.Errorf("mkdir egress uidmap dir %q: %w", s.EgressUIDMapDir, err)
	}
	root, err := os.OpenRoot(s.EgressUIDMapDir)
	if err != nil {
		return fmt.Errorf("open egress uidmap dir %q: %w", s.EgressUIDMapDir, err)
	}
	defer root.Close()
	if err := atomicfile.Write(root, UIDMapFileName, raw, 0o640); err != nil {
		return err
	}
	_ = atomicfile.RemoveTempsFor(root, ".", UIDMapFileName)
	return nil
}

func (s *Store) uidMapHasApp(app string, expectedOffset int) bool {
	var (
		raw []byte
		err error
	)
	if s.EgressUIDMapDir == "" {
		raw, err = s.root.ReadFile(filepath.Join(EgressUIDMapDirName, UIDMapFileName))
	} else {
		root, openErr := os.OpenRoot(s.EgressUIDMapDir)
		if openErr != nil {
			return false
		}
		raw, err = root.ReadFile(UIDMapFileName)
		_ = root.Close()
	}
	if err != nil {
		return false
	}
	var payload UIDMapFile
	if err := json.Unmarshal(raw, &payload); err != nil {
		return false
	}
	off, ok := payload.Apps[app]
	return ok && off == expectedOffset
}

// uidMapNeedsCleanupForApp reports whether uidmap.json currently lists app (by key presence)
// or is unreadable/corrupt and needs to be rewritten. A missing uidmap.json returns false.
func (s *Store) uidMapNeedsCleanupForApp(app string) bool {
	var (
		raw []byte
		err error
	)
	if s.EgressUIDMapDir == "" {
		raw, err = s.root.ReadFile(filepath.Join(EgressUIDMapDirName, UIDMapFileName))
	} else {
		root, openErr := os.OpenRoot(s.EgressUIDMapDir)
		if openErr != nil {
			return !errors.Is(openErr, os.ErrNotExist)
		}
		raw, err = root.ReadFile(UIDMapFileName)
		_ = root.Close()
	}
	if err != nil {
		return !errors.Is(err, os.ErrNotExist)
	}
	var payload UIDMapFile
	if err := json.Unmarshal(raw, &payload); err != nil {
		return true
	}
	_, ok := payload.Apps[app]
	return ok
}
