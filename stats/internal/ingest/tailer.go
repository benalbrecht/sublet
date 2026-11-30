package ingest

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/benalbrecht/sublet/stats/internal/store"
)

const (
	maxTailLineBytes       = 64 * 1024
	maxTailBytesPerFileRun = 4 * 1024 * 1024
)

// pendingBatch holds parsed rows and tentative file offsets read in Phase 1.
// Offsets are ONLY committed to DuckDB after all Append* calls succeed in Phase 2,
// making silent data loss on append failure structurally impossible.
type pendingBatch struct {
	httpRows   []store.HTTPRequestRow
	deployRows []store.DeployRow
	appRows    []store.AppEventRow
	offsets    []store.TailOffset
}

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
func NewTailer(ctx context.Context, telemetryDir string, st *store.Store) (*Tailer, error) {
	offsets, err := st.LoadTailOffsets(ctx)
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

// PollOnce reads bounded newly appended lines across telemetry files, flushes micro-batches
// via DuckDB's Appender, and commits updated file offsets ONLY after all appends succeed.
func (t *Tailer) PollOnce(ctx context.Context) (bool, error) {
	batch := t.readPending()

	if err := t.Store.AppendHTTPRequests(batch.httpRows); err != nil {
		return false, err
	}
	if err := t.Store.AppendDeploys(batch.deployRows); err != nil {
		return false, err
	}
	if err := t.Store.AppendAppEvents(batch.appRows); err != nil {
		return false, err
	}

	// Commit tentative offsets only after every DuckDB append flush succeeded.
	for _, off := range batch.offsets {
		t.offsets[off.Path] = off
		if err := t.Store.SaveTailOffset(ctx, off.Path, off.Inode, off.Offset); err != nil {
			return false, err
		}
	}

	changed := len(batch.httpRows) > 0 || len(batch.deployRows) > 0 || len(batch.appRows) > 0
	return changed, nil
}

func (t *Tailer) readPending() pendingBatch {
	var batch pendingBatch

	// 1. Traefik JSON access log.
	accessPath := filepath.Join(t.TelemetryDir, "traefik", "access.log")
	if lines, off, ok := t.readBoundedLines(accessPath); ok {
		for _, line := range lines {
			if row, valid := ParseTraefikAccessLine(line, t.Hasher); valid {
				batch.httpRows = append(batch.httpRows, row)
			}
		}
		batch.offsets = append(batch.offsets, off)
	}

	// 2. Canonical deploy wide events.
	deploysPath := filepath.Join(t.TelemetryDir, "deploys.jsonl")
	if lines, off, ok := t.readBoundedLines(deploysPath); ok {
		for _, line := range lines {
			if row, valid := ParseDeployLine(line); valid {
				batch.deployRows = append(batch.deployRows, row)
			}
		}
		batch.offsets = append(batch.offsets, off)
	}

	// 3. Per-app k8s-file container logs (telemetry/apps/<app>/<role>.log).
	t.readPendingAppLogs(&batch)
	return batch
}

func (t *Tailer) readPendingAppLogs(batch *pendingBatch) {
	appsRoot := filepath.Join(t.TelemetryDir, "apps")
	appDirs, err := os.ReadDir(appsRoot)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			slog.Warn("read telemetry apps dir failed", "dir", appsRoot, "err", err)
		}
		return
	}
	for _, appEnt := range appDirs {
		if !appEnt.IsDir() {
			continue
		}
		t.readAppLogDir(appsRoot, appEnt.Name(), batch)
	}
}

func (t *Tailer) readAppLogDir(appsRoot, appName string, batch *pendingBatch) {
	logFiles, err := os.ReadDir(filepath.Join(appsRoot, appName))
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			slog.Warn("read telemetry app log dir failed", "app", appName, "err", err)
		}
		return
	}
	for _, lf := range logFiles {
		if lf.IsDir() || !strings.HasSuffix(lf.Name(), ".log") {
			continue
		}
		role := strings.TrimSuffix(lf.Name(), ".log")
		fullPath := filepath.Join(appsRoot, appName, lf.Name())
		lines, off, ok := t.readBoundedLines(fullPath)
		if !ok {
			continue
		}
		for _, line := range lines {
			if row, valid := ParseK8sLogLine(appName, role, line); valid {
				batch.appRows = append(batch.appRows, row)
			}
		}
		batch.offsets = append(batch.offsets, off)
	}
}

// readBoundedLines reads up to maxTailBytesPerFileRun bytes of newline-terminated lines from path,
// capping individual line storage to maxTailLineBytes so a huge line can never OOM sublet-stats.
// Does NOT mutate t.offsets or persist to DuckDB.
func (t *Tailer) readBoundedLines(path string) ([]string, store.TailOffset, bool) {
	fi, err := os.Stat(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			slog.Warn("stat telemetry file failed", "path", path, "err", err)
		}
		return nil, store.TailOffset{}, false
	}
	stat, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return nil, store.TailOffset{}, false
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
		return nil, store.TailOffset{}, false
	}

	f, err := os.Open(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			slog.Warn("open telemetry file failed", "path", path, "err", err)
		}
		return nil, store.TailOffset{}, false
	}
	defer func() { _ = f.Close() }()

	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return nil, store.TailOffset{}, false
	}

	reader := bufio.NewReaderSize(f, 64*1024)
	var lines []string
	newOffset := offset
	var bytesRead int64

	for bytesRead < maxTailBytesPerFileRun {
		line, rawLen, complete := readBoundedLine(reader, maxTailLineBytes)
		if !complete {
			// Stop before partial trailing line so we pick it up complete on the next tick.
			break
		}
		newOffset += int64(rawLen)
		bytesRead += int64(rawLen)
		trimmed := strings.TrimRight(line, "\r\n")
		if trimmed != "" {
			lines = append(lines, trimmed)
		}
	}

	if newOffset == prev.Offset && inode == prev.Inode {
		return nil, store.TailOffset{}, false
	}
	return lines, store.TailOffset{Path: path, Inode: inode, Offset: newOffset}, true
}

// readBoundedLine reads one '\n'-terminated line from r, keeping at most maxBytes of text
// while still advancing through the full line length up to '\n' (preventing OOM on huge lines).
func readBoundedLine(r *bufio.Reader, maxBytes int) (text string, rawBytes int, complete bool) {
	var buf bytes.Buffer
	for {
		chunk, err := r.ReadSlice('\n')
		rawBytes += len(chunk)
		if remaining := maxBytes - buf.Len(); remaining > 0 && len(chunk) > 0 {
			buf.Write(chunk[:min(len(chunk), remaining)])
		}
		if err == nil {
			return buf.String(), rawBytes, true
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		// EOF or read error before '\n': incomplete trailing line.
		return "", 0, false
	}
}
