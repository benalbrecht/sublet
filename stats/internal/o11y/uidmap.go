package o11y

import (
	"cmp"
	"encoding/json/v2"
	"errors"
	"fmt"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	// DefaultUIDMapPath is the canonical Store-owned app -> UID slice mapping.
	DefaultUIDMapPath = "/var/lib/sublet/egress/uidmap.json"
	// DefaultSubUIDPath is the host subordinate UID table.
	DefaultSubUIDPath = "/etc/subuid"
	// DefaultRuntimeUser is the rootless Podman runtime user owning app UID slices.
	DefaultRuntimeUser = "sublet-runtime"
	uidSliceSize       = 65536
)

type uidMapFile struct {
	Version    int            `json:"version"`
	Generation uint64         `json:"generation"`
	Apps       map[string]int `json:"apps"`
}

// UIDResolver maps a host UID (from kernel SO_PEERCRED) to its canonical Sublet
// app name using sublet-runtime's /etc/subuid range and /var/lib/sublet/egress/uidmap.json,
// reloading automatically whenever the file's inode, mtime, or size changes.
type UIDResolver struct {
	path        string
	subuidPath  string
	runtimeUser string

	mu          sync.RWMutex
	subuidStart uint32
	subuidCount uint32
	subuidOK    bool
	ino         uint64
	hasIno      bool
	mtime       time.Time
	size        int64
	generation  uint64
	slices      []uidSlice
}

type uidSlice struct {
	app   string
	start uint32
	end   uint32
}

// NewUIDResolver creates a UIDResolver backed by uidmapPath and subuidPath for runtimeUser.
func NewUIDResolver(uidmapPath, subuidPath, runtimeUser string) *UIDResolver {
	return &UIDResolver{
		path:        cmp.Or(uidmapPath, DefaultUIDMapPath),
		subuidPath:  cmp.Or(subuidPath, DefaultSubUIDPath),
		runtimeUser: cmp.Or(runtimeUser, DefaultRuntimeUser),
	}
}

// LookupApp resolves hostUID to its canonical app name. Returns ("", false) on
// any error or unknown UID (fail-closed).
func (r *UIDResolver) LookupApp(hostUID uint32) (string, bool) {
	if err := r.refreshIfChanged(); err != nil {
		return "", false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, sl := range r.slices {
		if hostUID >= sl.start && hostUID < sl.end {
			return sl.app, true
		}
	}
	return "", false
}

func (r *UIDResolver) ensureSubUIDRange() (uint32, uint32, error) {
	r.mu.RLock()
	if r.subuidOK {
		start, count := r.subuidStart, r.subuidCount
		r.mu.RUnlock()
		return start, count, nil
	}
	r.mu.RUnlock()

	start, count, err := parseRuntimeSubUIDRange(r.subuidPath, r.runtimeUser)
	if err != nil {
		return 0, 0, err
	}
	r.mu.Lock()
	r.subuidStart = start
	r.subuidCount = count
	r.subuidOK = true
	r.mu.Unlock()
	return start, count, nil
}

func parseRuntimeSubUIDRange(subuidPath, runtimeUser string) (start, count uint32, err error) {
	raw, err := os.ReadFile(subuidPath) // #nosec G304 -- fixed operator-configured /etc/subuid path
	if err != nil {
		return 0, 0, fmt.Errorf("read %s: %w", subuidPath, err)
	}
	type subRange struct {
		start int64
		count int64
	}
	var matches []subRange
	for line := range strings.SplitSeq(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.Split(line, ":")
		if len(parts) != 3 || parts[0] != runtimeUser {
			continue
		}
		s, err1 := strconv.ParseInt(parts[1], 10, 64)
		c, err2 := strconv.ParseInt(parts[2], 10, 64)
		if err1 != nil || err2 != nil || c < uidSliceSize {
			continue
		}
		matches = append(matches, subRange{start: s, count: c})
	}
	if len(matches) != 1 {
		return 0, 0, fmt.Errorf("expected exactly 1 contiguous subuid range for %q in %s, found %d", runtimeUser, subuidPath, len(matches))
	}
	m := matches[0]
	if m.start < 0 || m.count <= 0 || m.start > math.MaxUint32 || m.count > math.MaxUint32 || m.start+m.count > math.MaxUint32 {
		return 0, 0, fmt.Errorf("subuid range for %q (%d:%d) overflows uint32", runtimeUser, m.start, m.count)
	}
	return uint32(m.start), uint32(m.count), nil
}

func (r *UIDResolver) refreshIfChanged() error {
	subuidStart, subuidCount, err := r.ensureSubUIDRange()
	if err != nil {
		return err
	}

	fi, err := os.Stat(r.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			r.clearCache()
			return nil
		}
		return err
	}
	var ino uint64
	var hasIno bool
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		ino = st.Ino
		hasIno = true
	}
	r.mu.RLock()
	unchanged := !r.mtime.IsZero() &&
		r.mtime.Equal(fi.ModTime()) &&
		r.size == fi.Size() &&
		(!hasIno || (r.hasIno && r.ino == ino))
	prevGen := r.generation
	r.mu.RUnlock()
	if unchanged {
		return nil
	}

	raw, err := os.ReadFile(r.path) // #nosec G304 -- fixed operator-configured uidmap path
	if err != nil {
		return err
	}
	var doc uidMapFile
	if err := json.Unmarshal(raw, &doc); err != nil {
		return fmt.Errorf("parse uidmap: %w", err)
	}
	if doc.Generation > 0 && prevGen > 0 && doc.Generation < prevGen {
		return fmt.Errorf("stale uidmap generation %d < %d", doc.Generation, prevGen)
	}

	parsed, err := buildUIDSlices(doc.Apps, subuidStart, subuidCount)
	if err != nil {
		return err
	}

	r.mu.Lock()
	r.ino = ino
	r.hasIno = hasIno
	r.mtime = fi.ModTime()
	r.size = fi.Size()
	if doc.Generation > 0 {
		r.generation = doc.Generation
	}
	r.slices = parsed
	r.mu.Unlock()
	return nil
}

func buildUIDSlices(apps map[string]int, subuidStart, subuidCount uint32) ([]uidSlice, error) {
	subuidEnd := uint64(subuidStart) + uint64(subuidCount)
	out := make([]uidSlice, 0, len(apps))
	for app, off := range apps {
		if app == "" || off < 1 {
			return nil, fmt.Errorf("invalid uidmap entry %q=%d", app, off)
		}
		// In rootless Podman, intermediate UID 1 maps to subuidStart + 0.
		start64 := uint64(subuidStart) + uint64(off-1)
		end64 := start64 + uidSliceSize
		if end64 > subuidEnd || end64 > math.MaxUint32 {
			return nil, fmt.Errorf("uid slice for %q [%d,%d) exceeds subuid range [%d,%d)",
				app, start64, end64, subuidStart, subuidEnd)
		}
		out = append(out, uidSlice{app: app, start: uint32(start64), end: uint32(end64)})
	}
	slices.SortFunc(out, func(a, b uidSlice) int {
		return cmp.Compare(a.start, b.start)
	})
	for i := 1; i < len(out); i++ {
		if out[i].start < out[i-1].end {
			return nil, fmt.Errorf("overlapping uid slices: %q [%d,%d) and %q [%d,%d)",
				out[i-1].app, out[i-1].start, out[i-1].end, out[i].app, out[i].start, out[i].end)
		}
	}
	return out, nil
}

func (r *UIDResolver) clearCache() {
	r.mu.Lock()
	r.slices = nil
	r.mtime = time.Time{}
	r.size = 0
	r.ino = 0
	r.hasIno = false
	r.mu.Unlock()
}
