package egress

import (
	"cmp"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/benalbrecht/sublet/internal/atomicfile"
	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/state"
	"github.com/benalbrecht/sublet/internal/subid"
	"github.com/benalbrecht/sublet/internal/validate"
)

// UIDMapFile aliases state.UIDMapFile so writer and reader share one schema.
type UIDMapFile = state.UIDMapFile

// WriteUIDMap atomically writes uidmap.json inside dir via *os.Root with mode 0640.
// Production callers should prefer state.Store's lock-protected projection.
func WriteUIDMap(dir string, apps map[string]int) error {
	return writeUIDMapWithGen(dir, 0, apps)
}

func writeUIDMapWithGen(dir string, gen uint64, apps map[string]int) error {
	clean := make(map[string]int, len(apps))
	for _, app := range slices.Sorted(maps.Keys(apps)) {
		if err := validate.AppName(app); err != nil {
			return err
		}
		off := apps[app]
		if off < 1 {
			return fmt.Errorf("uidmap %q: invalid uid_offset %d", app, off)
		}
		clean[app] = off
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("mkdir egress uidmap dir %q: %w", dir, err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return fmt.Errorf("open egress uidmap dir %q: %w", dir, err)
	}
	defer root.Close()

	raw, err := json.Marshal(UIDMapFile{Generation: gen, Apps: clean})
	if err != nil {
		return fmt.Errorf("marshal uidmap: %w", err)
	}
	raw = append(raw, '\n')
	return atomicfile.Write(root, UIDMapFileName, raw, 0o640)
}

// ParseRuntimeSubUIDRange parses /etc/subuid and returns the start and count of
// runtimeUser's single contiguous subordinate UID range.
func ParseRuntimeSubUIDRange(subuidPath, runtimeUser string) (start, count uint32, err error) {
	raw, err := os.ReadFile(subuidPath)
	if err != nil {
		return 0, 0, fmt.Errorf("read %s: %w", subuidPath, err)
	}
	var matches []subid.Range
	for _, rg := range subid.Parse(string(raw)) {
		if rg.User != runtimeUser || rg.Count < backend.UIDSliceSize {
			continue
		}
		matches = append(matches, rg)
	}
	if len(matches) != 1 {
		return 0, 0, fmt.Errorf("expected exactly 1 contiguous subuid range for %q in %s, found %d", runtimeUser, subuidPath, len(matches))
	}
	m := matches[0]
	if m.Start < 0 || m.Count <= 0 || m.Start > math.MaxUint32 || m.Count > math.MaxUint32 || int64(m.Start)+int64(m.Count) > math.MaxUint32 {
		return 0, 0, fmt.Errorf("subuid range for %q (%d:%d) overflows uint32", runtimeUser, m.Start, m.Count)
	}
	return uint32(m.Start), uint32(m.Count), nil
}

type uidRange struct {
	start uint32
	end   uint32 // exclusive
	app   string
}

// UIDResolver maps a kernel SO_PEERCRED host UID to its owning Sublet app name
// using sublet-runtime's /etc/subuid range and /var/lib/sublet/egress/uidmap.json.
// Every Lookup validates uidmap.json freshness (inode + mtime + size) so recycled
// UID slices can never impersonate a previously cached app.
type UIDResolver struct {
	subuidStart uint32
	subuidCount uint32
	sliceSize   uint32
	uidMapDir   string

	mu         sync.RWMutex
	modTime    time.Time
	size       int64
	ino        uint64
	hasIno     bool
	generation uint64
	ranges     []uidRange
}

// NewUIDResolver creates a UIDResolver backed by uidMapDir/uidmap.json, strictly bounded
// to [subuidStart, subuidStart+subuidCount).
func NewUIDResolver(subuidStart, subuidCount uint32, uidMapDir string) *UIDResolver {
	return &UIDResolver{
		subuidStart: subuidStart,
		subuidCount: subuidCount,
		sliceSize:   backend.UIDSliceSize,
		uidMapDir:   uidMapDir,
	}
}

// Lookup refreshes uidmap.json if its inode, mtime, or size changed, then resolves hostUID
// to its Sublet app name. Fails closed if uidmap.json cannot be validated.
func (r *UIDResolver) Lookup(hostUID uint32) (string, bool) {
	if r.subuidCount < r.sliceSize {
		return "", false
	}
	if err := r.Refresh(); err != nil {
		return "", false
	}
	return r.lookupCached(hostUID)
}

func (r *UIDResolver) lookupCached(hostUID uint32) (string, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, rg := range r.ranges {
		if hostUID >= rg.start && hostUID < rg.end {
			return rg.app, true
		}
	}
	return "", false
}

// Refresh reloads uidmap.json via *os.Root if its stat identity (inode, mtime, size) changed.
func (r *UIDResolver) Refresh() error {
	if r.subuidCount < r.sliceSize {
		return fmt.Errorf("invalid subuid count %d (minimum %d)", r.subuidCount, r.sliceSize)
	}
	root, err := os.OpenRoot(r.uidMapDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			r.clearCache()
			return nil
		}
		return fmt.Errorf("open uidmap dir %q: %w", r.uidMapDir, err)
	}
	defer root.Close()

	fi, err := root.Stat(UIDMapFileName)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			r.clearCache()
			return nil
		}
		return fmt.Errorf("stat %s: %w", UIDMapFileName, err)
	}

	ino, hasIno := fileInode(fi)
	r.mu.RLock()
	unchanged := !r.modTime.IsZero() &&
		fi.ModTime().Equal(r.modTime) &&
		fi.Size() == r.size &&
		(!hasIno || (r.hasIno && ino == r.ino))
	prevGen := r.generation
	r.mu.RUnlock()
	if unchanged {
		return nil
	}

	raw, err := root.ReadFile(UIDMapFileName)
	if err != nil {
		return fmt.Errorf("read %s: %w", UIDMapFileName, err)
	}
	var file UIDMapFile
	if err := json.Unmarshal(raw, &file); err != nil {
		return fmt.Errorf("parse %s: %w", UIDMapFileName, err)
	}
	if file.Generation > 0 && prevGen > 0 && file.Generation < prevGen {
		return fmt.Errorf("stale %s generation %d < %d", UIDMapFileName, file.Generation, prevGen)
	}

	subuidEnd := uint64(r.subuidStart) + uint64(r.subuidCount)
	ranges := make([]uidRange, 0, len(file.Apps))
	for app, off := range file.Apps {
		if err := validate.AppName(app); err != nil {
			return fmt.Errorf("invalid app name in %s: %w", UIDMapFileName, err)
		}
		if off < 1 {
			return fmt.Errorf("invalid uid_offset %d for %q in %s", off, app, UIDMapFileName)
		}
		// In rootless Podman, intermediate UID 1 maps to subuidStart + 0.
		hostStart, ok := subid.HostID(int(r.subuidStart), off, 0)
		if !ok {
			return fmt.Errorf("uid slice for %q overflows uint32 (subuidStart=%d, off=%d)", app, r.subuidStart, off)
		}
		start64 := uint64(hostStart)
		end64 := start64 + uint64(r.sliceSize)
		if end64 > subuidEnd || end64 > math.MaxUint32 {
			return fmt.Errorf("uid slice for %q [%d,%d) exceeds subuid range [%d,%d)",
				app, start64, end64, r.subuidStart, subuidEnd)
		}
		ranges = append(ranges, uidRange{
			start: hostStart,
			end:   uint32(end64),
			app:   app,
		})
	}
	slices.SortFunc(ranges, func(a, b uidRange) int {
		return cmp.Compare(a.start, b.start)
	})
	for i := 1; i < len(ranges); i++ {
		if ranges[i].start < ranges[i-1].end {
			return fmt.Errorf("overlapping uid slices in %s: %q [%d,%d) and %q [%d,%d)",
				UIDMapFileName, ranges[i-1].app, ranges[i-1].start, ranges[i-1].end,
				ranges[i].app, ranges[i].start, ranges[i].end)
		}
	}

	r.mu.Lock()
	r.ranges = ranges
	r.modTime = fi.ModTime()
	r.size = fi.Size()
	r.ino = ino
	r.hasIno = hasIno
	if file.Generation > 0 {
		r.generation = file.Generation
	}
	r.mu.Unlock()
	return nil
}

func (r *UIDResolver) clearCache() {
	r.mu.Lock()
	r.ranges = nil
	r.modTime = time.Time{}
	r.size = 0
	r.ino = 0
	r.hasIno = false
	r.mu.Unlock()
}
