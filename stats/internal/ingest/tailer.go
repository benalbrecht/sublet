package ingest

import (
	"bufio"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/benalbrecht/sublet/stats/internal/store"
)

// Tailer incrementally tails Traefik access logs, deploys.jsonl, and Podman k8s-file
// container logs into DuckDB using persisted (path, inode, offset) cursors so logrotate
// and conmon max-size rollovers never lose track or re-ingest duplicates.
type Tailer struct {
	TelemetryDir string
	Store        *store.Store
	Hasher       *DailyHasher
	offsets      map[string]store.TailOffset
}

// NewTailer creates a Tailer and loads persisted offsets from st.
func NewTailer(telemetryDir string, st *store.Store) (*Tailer, error) {
	offsets, err := st.LoadTailOffsets()
	if err != nil {
		return nil, err
	}
	return &Tailer{
		TelemetryDir: telemetryDir,
		Store:        st,
		Hasher:       &DailyHasher{},
		offsets:      offsets,
	}, nil
}

// PollOnce reads all newly appended lines across telemetry files, flushes micro-batches
// via DuckDB's Appender, and reports whether any new rows were ingested.
func (t *Tailer) PollOnce() (bool, error) {
	var (
		httpRows   []store.HTTPRequestRow
		deployRows []store.DeployRow
		appRows    []store.AppEventRow
	)

	// 1. Traefik JSON access log.
	accessPath := filepath.Join(t.TelemetryDir, "traefik", "access.log")
	if lines, err := t.readNewLines(accessPath); err == nil {
		for _, line := range lines {
			if row, ok := ParseTraefikAccessLine(line, t.Hasher); ok {
				httpRows = append(httpRows, row)
			}
		}
	}

	// 2. Canonical deploy wide events.
	deploysPath := filepath.Join(t.TelemetryDir, "deploys.jsonl")
	if lines, err := t.readNewLines(deploysPath); err == nil {
		for _, line := range lines {
			if row, ok := ParseDeployLine(line); ok {
				deployRows = append(deployRows, row)
			}
		}
	}

	// 3. Per-app k8s-file container logs (telemetry/apps/<app>/<role>.log).
	appsRoot := filepath.Join(t.TelemetryDir, "apps")
	if appDirs, err := os.ReadDir(appsRoot); err == nil {
		for _, appEnt := range appDirs {
			if !appEnt.IsDir() {
				continue
			}
			appName := appEnt.Name()
			logFiles, err := os.ReadDir(filepath.Join(appsRoot, appName))
			if err != nil {
				continue
			}
			for _, lf := range logFiles {
				if lf.IsDir() || !strings.HasSuffix(lf.Name(), ".log") {
					continue
				}
				role := strings.TrimSuffix(lf.Name(), ".log")
				fullPath := filepath.Join(appsRoot, appName, lf.Name())
				if lines, err := t.readNewLines(fullPath); err == nil {
					for _, line := range lines {
						if row, ok := ParseK8sLogLine(appName, role, line); ok {
							appRows = append(appRows, row)
						}
					}
				}
			}
		}
	}

	if err := t.Store.AppendHTTPRequests(httpRows); err != nil {
		return false, err
	}
	if err := t.Store.AppendDeploys(deployRows); err != nil {
		return false, err
	}
	if err := t.Store.AppendAppEvents(appRows); err != nil {
		return false, err
	}

	changed := len(httpRows) > 0 || len(deployRows) > 0 || len(appRows) > 0
	return changed, nil
}

func (t *Tailer) readNewLines(path string) ([]string, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	stat, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return nil, nil
	}
	inode := stat.Ino
	size := fi.Size()

	prev := t.offsets[path]
	offset := prev.Offset
	// Reset offset cleanly when rotated (new inode) or truncated in place (size < offset).
	if prev.Inode != inode || size < offset {
		offset = 0
	}
	if size == offset {
		return nil, nil
	}

	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()

	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return nil, err
	}

	reader := bufio.NewReaderSize(f, 64*1024)
	var lines []string
	newOffset := offset
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			// Stop before partial trailing line so we pick it up complete on the next tick.
			break
		}
		newOffset += int64(len(line))
		trimmed := strings.TrimRight(line, "\r\n")
		if trimmed != "" {
			lines = append(lines, trimmed)
		}
	}

	if newOffset != prev.Offset || inode != prev.Inode {
		t.offsets[path] = store.TailOffset{Path: path, Inode: inode, Offset: newOffset}
		_ = t.Store.SaveTailOffset(path, inode, newOffset)
	}
	return lines, nil
}
