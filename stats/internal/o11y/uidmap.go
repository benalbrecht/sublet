package o11y

import (
	"encoding/json/v2"
	"fmt"
	"os"
	"sync"
	"syscall"
	"time"
)

const (
	// DefaultUIDMapPath is the canonical Store-owned app -> UID slice mapping.
	DefaultUIDMapPath = "/var/lib/sublet/egress/uidmap.json"
	uidSliceSize      = 65536
)

type uidMapFile struct {
	Version    int            `json:"version"`
	Generation uint64         `json:"generation"`
	Apps       map[string]int `json:"apps"`
}

// UIDResolver maps a host UID (from kernel SO_PEERCRED) to its canonical Sublet
// app name using /var/lib/sublet/egress/uidmap.json, reloading automatically
// whenever the file's inode, mtime, or size changes.
type UIDResolver struct {
	path string

	mu     sync.RWMutex
	ino    uint64
	mtime  time.Time
	size   int64
	slices []uidSlice
}

type uidSlice struct {
	app   string
	start uint32
	end   uint32
}

// NewUIDResolver creates a UIDResolver backed by uidmapPath.
func NewUIDResolver(uidmapPath string) *UIDResolver {
	return &UIDResolver{path: uidmapPath}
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

func (r *UIDResolver) refreshIfChanged() error {
	fi, err := os.Stat(r.path)
	if err != nil {
		return err
	}
	var ino uint64
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		ino = st.Ino
	}
	r.mu.RLock()
	unchanged := r.slices != nil && r.ino == ino && r.mtime.Equal(fi.ModTime()) && r.size == fi.Size()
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
	slices := make([]uidSlice, 0, len(doc.Apps))
	for app, off := range doc.Apps {
		if app == "" || off <= 0 || off > int(^uint32(0)-uidSliceSize) {
			continue
		}
		start := uint32(off) //nolint:gosec // G115: bounds-checked above
		slices = append(slices, uidSlice{app: app, start: start, end: start + uidSliceSize})
	}

	r.mu.Lock()
	r.ino = ino
	r.mtime = fi.ModTime()
	r.size = fi.Size()
	r.slices = slices
	r.mu.Unlock()
	return nil
}
