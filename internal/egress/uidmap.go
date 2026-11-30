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
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/benalbrecht/sublet/internal/atomicfile"
	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/validate"
)

// UIDMapFile is the non-secret app -> uid_offset mapping written to /srv/sublet/egress/uidmap.json
// by sublet-runtime (mode 0640 sublet-runtime:sublet-egress) and read by sublet-egress.
type UIDMapFile struct {
	Apps map[string]int `json:"apps"`
}

// WriteUIDMap atomically writes uidmap.json inside dir via *os.Root with mode 0640.
func WriteUIDMap(dir string, apps map[string]int) error {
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

	raw, err := json.Marshal(UIDMapFile{Apps: clean})
	if err != nil {
		return fmt.Errorf("marshal uidmap: %w", err)
	}
	raw = append(raw, '\n')
	return atomicfile.Write(root, UIDMapFileName, raw, 0o640)
}

// ParseRuntimeSubUIDStart parses /etc/subuid and returns the start of runtimeUser's
// contiguous subordinate UID range.
func ParseRuntimeSubUIDStart(subuidPath, runtimeUser string) (uint32, error) {
	raw, err := os.ReadFile(subuidPath)
	if err != nil {
		return 0, fmt.Errorf("read %s: %w", subuidPath, err)
	}
	var matches []uint32
	for line := range strings.SplitSeq(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.Split(line, ":")
		if len(parts) != 3 || strings.TrimSpace(parts[0]) != runtimeUser {
			continue
		}
		start, err1 := strconv.ParseUint(strings.TrimSpace(parts[1]), 10, 32)
		count, err2 := strconv.ParseUint(strings.TrimSpace(parts[2]), 10, 32)
		if err1 != nil || err2 != nil || count < backend.UIDSliceSize {
			continue
		}
		matches = append(matches, uint32(start))
	}
	if len(matches) != 1 {
		return 0, fmt.Errorf("expected exactly 1 contiguous subuid range for %q in %s, found %d", runtimeUser, subuidPath, len(matches))
	}
	return matches[0], nil
}

type uidRange struct {
	start uint32
	end   uint32 // exclusive
	app   string
}

// UIDResolver maps a kernel SO_PEERCRED host UID to its owning Sublet app name
// using sublet-runtime's /etc/subuid start and /srv/sublet/egress/uidmap.json.
type UIDResolver struct {
	subuidStart uint32
	sliceSize   uint32
	uidMapDir   string

	mu      sync.RWMutex
	modTime time.Time
	size    int64
	ranges  []uidRange
}

// NewUIDResolver creates a UIDResolver backed by uidMapDir/uidmap.json.
func NewUIDResolver(subuidStart uint32, uidMapDir string) *UIDResolver {
	return &UIDResolver{
		subuidStart: subuidStart,
		sliceSize:   backend.UIDSliceSize,
		uidMapDir:   uidMapDir,
	}
}

// Lookup resolves hostUID to its Sublet app name. On a cache miss it reloads uidmap.json
// if its mtime/size changed so newly deployed apps are recognized without daemon restart.
func (r *UIDResolver) Lookup(hostUID uint32) (string, bool) {
	if app, ok := r.lookupCached(hostUID); ok {
		return app, true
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

// Refresh reloads uidmap.json via *os.Root if its stat metadata has changed.
func (r *UIDResolver) Refresh() error {
	root, err := os.OpenRoot(r.uidMapDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("open uidmap dir %q: %w", r.uidMapDir, err)
	}
	defer root.Close()

	fi, err := root.Stat(UIDMapFileName)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			r.mu.Lock()
			r.ranges = nil
			r.modTime = time.Time{}
			r.size = 0
			r.mu.Unlock()
			return nil
		}
		return fmt.Errorf("stat %s: %w", UIDMapFileName, err)
	}

	r.mu.RLock()
	unchanged := fi.ModTime().Equal(r.modTime) && fi.Size() == r.size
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

	ranges := make([]uidRange, 0, len(file.Apps))
	for app, off := range file.Apps {
		if validate.AppName(app) != nil || off < 1 {
			continue
		}
		// In rootless Podman, intermediate UID 1 maps to subuidStart + 0.
		start64 := uint64(r.subuidStart) + uint64(off-1)
		end64 := start64 + uint64(r.sliceSize)
		if start64 > math.MaxUint32 || end64 > math.MaxUint32 {
			continue
		}
		ranges = append(ranges, uidRange{
			start: uint32(start64),
			end:   uint32(end64),
			app:   app,
		})
	}
	slices.SortFunc(ranges, func(a, b uidRange) int {
		return cmp.Compare(a.start, b.start)
	})

	r.mu.Lock()
	r.ranges = ranges
	r.modTime = fi.ModTime()
	r.size = fi.Size()
	r.mu.Unlock()
	return nil
}
