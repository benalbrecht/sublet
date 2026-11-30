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

// allocState tracks monotonic ID/port allocation cursors and UIDMap generation under .alloc.lock.
type allocState struct {
	NextID   int    `toml:"next_id"`
	NextPort int    `toml:"next_port"`
	UIDGen   uint64 `toml:"uid_gen"`
}

func (s *Store) loadAllocStateLocked() (allocState, error) {
	st := allocState{
		NextID:   1,
		NextPort: MinAppPort,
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
	return st, nil
}

func (s *Store) saveAllocStateLocked(st allocState) error {
	var buf bytes.Buffer
	if err := toml.NewEncoder(&buf).Encode(st); err != nil {
		return fmt.Errorf("encode %s: %w", allocStateFile, err)
	}
	return atomicfile.Write(s.root, allocStateFile, buf.Bytes(), 0o600)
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

// ensureUIDMapExists backfills uidmap.json (under .alloc.lock, before any per-app lock is held)
// when an upgraded host has existing apps allocated before Store maintained uidmap.json.
func (s *Store) ensureUIDMapExists() error {
	if s.EgressUIDMapDir == "" {
		if _, err := s.root.Stat(filepath.Join(EgressUIDMapDirName, UIDMapFileName)); err == nil {
			return nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	} else {
		if _, err := os.Stat(filepath.Join(s.EgressUIDMapDir, UIDMapFileName)); err == nil {
			return nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return s.SyncEgressUIDMap()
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

func (s *Store) writeUIDMapLocked(gen uint64) error {
	apps, err := s.ListApps()
	if err != nil {
		return fmt.Errorf("list apps for uidmap: %w", err)
	}
	offsets := make(map[string]int, len(apps))
	for _, a := range apps {
		if err := validate.AppName(a.App); err != nil {
			continue
		}
		if a.UIDOffset >= 1 {
			offsets[a.App] = a.UIDOffset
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
		return atomicfile.Write(s.root, filepath.Join(EgressUIDMapDirName, UIDMapFileName), raw, 0o640)
	}
	if err := os.MkdirAll(s.EgressUIDMapDir, 0o750); err != nil {
		return fmt.Errorf("mkdir egress uidmap dir %q: %w", s.EgressUIDMapDir, err)
	}
	root, err := os.OpenRoot(s.EgressUIDMapDir)
	if err != nil {
		return fmt.Errorf("open egress uidmap dir %q: %w", s.EgressUIDMapDir, err)
	}
	defer root.Close()
	return atomicfile.Write(root, UIDMapFileName, raw, 0o640)
}
