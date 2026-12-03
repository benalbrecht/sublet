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

// pendingBatch holds parsed rows, tentative file offsets, and tentative CRI partial buffers
// read in Phase 1. All rows, offsets, and salts are committed atomically in a single DuckDB
// transaction in Phase 2, and in-memory cursors advance only after Commit() succeeds.
type pendingBatch struct {
	httpRows   []store.HTTPRequestRow
	deployRows []store.DeployRow
	appRows    []store.AppEventRow
	offsets    []store.TailOffset
	partials   map[string]*K8sAssembler
}

// Tailer incrementally tails Traefik access logs, deploys.jsonl, and Podman k8s-file
// container logs into DuckDB using persisted (path, inode, offset) cursors so logrotate
// and conmon max-size rollovers never lose unread lines or re-ingest duplicates.
type Tailer struct {
	TelemetryDir string
	Store        *store.Store
	Hasher       *DailyHasher
	offsets      map[string]store.TailOffset
	partials     map[string]*K8sAssembler
}

// NewTailer creates a Tailer and loads persisted file offsets and daily visitor salts from st.
func NewTailer(ctx context.Context, telemetryDir string, st *store.Store) (*Tailer, error) {
	offsets, err := st.LoadTailOffsets(ctx)
	if err != nil {
		return nil, err
	}
	salts, err := st.LoadDailySalts(ctx)
	if err != nil {
		return nil, err
	}
	return &Tailer{
		TelemetryDir: telemetryDir,
		Store:        st,
		Hasher:       NewDailyHasher(salts),
		offsets:      offsets,
		partials:     make(map[string]*K8sAssembler),
	}, nil
}

// PollOnce reads bounded newly appended lines across telemetry files and commits rows,
// daily visitor salts, and updated file offsets atomically in one DuckDB transaction.
func (t *Tailer) PollOnce(ctx context.Context) (bool, error) {
	batch := t.readPending()
	salts := t.Hasher.PendingSalts()

	if err := t.Store.IngestBatch(ctx, store.IngestBatch{
		HTTPRequests: batch.httpRows,
		Deploys:      batch.deployRows,
		AppEvents:    batch.appRows,
		Offsets:      batch.offsets,
		DailySalts:   salts,
		SaltKeepDays: maxSaltDays,
	}); err != nil {
		return false, err
	}

	// Commit in-memory cursors and partial CRI buffers only after the DuckDB transaction committed.
	for _, off := range batch.offsets {
		t.offsets[off.Path] = off
	}
	for path, asm := range batch.partials {
		if asm.HasPending() {
			t.partials[path] = asm
		} else {
			delete(t.partials, path)
		}
	}
	if len(salts) > 0 {
		t.Hasher.MarkPersisted()
	}

	changed := len(batch.httpRows) > 0 || len(batch.deployRows) > 0 || len(batch.appRows) > 0
	return changed, nil
}

func (t *Tailer) readPending() pendingBatch {
	batch := pendingBatch{
		partials: make(map[string]*K8sAssembler),
	}

	root, err := os.OpenRoot(t.TelemetryDir)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			slog.Warn("open telemetry root failed", "dir", t.TelemetryDir, "err", err)
		}
		return batch
	}
	defer func() { _ = root.Close() }()

	// 1. Traefik JSON access log.
	if lines, off, ok := t.readBoundedLines(root, filepath.Join("traefik", "access.log")); ok {
		for _, line := range lines {
			if row, valid := ParseTraefikAccessLine(line, t.Hasher); valid {
				batch.httpRows = append(batch.httpRows, row)
			}
		}
		batch.offsets = append(batch.offsets, off)
	}

	// 2. Canonical deploy wide events.
	if lines, off, ok := t.readBoundedLines(root, "deploys.jsonl"); ok {
		for _, line := range lines {
			if row, valid := ParseDeployLine(line); valid {
				batch.deployRows = append(batch.deployRows, row)
			}
		}
		batch.offsets = append(batch.offsets, off)
	}

	// 3. Per-app k8s-file container logs (telemetry/apps/<app>/<role>.log).
	t.readPendingAppLogs(root, &batch)
	return batch
}

func (t *Tailer) readPendingAppLogs(root *os.Root, batch *pendingBatch) {
	dirFile, err := root.Open("apps")
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			slog.Warn("read telemetry apps dir failed", "dir", filepath.Join(t.TelemetryDir, "apps"), "err", err)
		}
		return
	}
	appDirs, err := dirFile.ReadDir(-1)
	_ = dirFile.Close()
	if err != nil {
		slog.Warn("read telemetry apps dir failed", "dir", filepath.Join(t.TelemetryDir, "apps"), "err", err)
		return
	}
	for _, appEnt := range appDirs {
		if !appEnt.IsDir() || appEnt.Type()&os.ModeSymlink != 0 {
			continue
		}
		t.readAppLogDir(root, appEnt.Name(), batch)
	}
}

func (t *Tailer) readAppLogDir(root *os.Root, appName string, batch *pendingBatch) {
	relAppDir := filepath.Join("apps", appName)
	dirFile, err := root.Open(relAppDir)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			slog.Warn("read telemetry app log dir failed", "app", appName, "err", err)
		}
		return
	}
	logFiles, err := dirFile.ReadDir(-1)
	_ = dirFile.Close()
	if err != nil {
		slog.Warn("read telemetry app log dir failed", "app", appName, "err", err)
		return
	}
	for _, lf := range logFiles {
		if lf.IsDir() || lf.Type()&os.ModeSymlink != 0 || !strings.HasSuffix(lf.Name(), ".log") {
			continue
		}
		role := strings.TrimSuffix(lf.Name(), ".log")
		relPath := filepath.Join(relAppDir, lf.Name())
		fullPath := filepath.Join(t.TelemetryDir, relPath)
		lines, off, ok := t.readBoundedLines(root, relPath)
		if !ok {
			continue
		}
		asm := t.partials[fullPath].Clone()
		for _, line := range lines {
			batch.appRows = append(batch.appRows, asm.Push(appName, role, line)...)
		}
		batch.partials[fullPath] = asm
		batch.offsets = append(batch.offsets, off)
	}
}

// readBoundedLines reads up to maxTailBytesPerFileRun bytes of newline-terminated lines from
// relPath strictly inside root (with O_NOFOLLOW so symlinks cannot escape telemetry/),
// transparently draining rotated predecessor <relPath>.1 across multiple polls whenever
// logrotate swaps the inode before all bytes of the old inode were read.
// Does NOT mutate t.offsets or persist to DuckDB.
func (t *Tailer) readBoundedLines(root *os.Root, relPath string) ([]string, store.TailOffset, bool) {
	fullPath := filepath.Join(t.TelemetryDir, relPath)
	fi, err := root.Lstat(relPath)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			slog.Warn("stat telemetry file failed", "path", fullPath, "err", err)
		}
		return nil, store.TailOffset{}, false
	}
	if !fi.Mode().IsRegular() {
		return nil, store.TailOffset{}, false
	}
	stat, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return nil, store.TailOffset{}, false
	}
	curInode := stat.Ino
	curSize := fi.Size()

	prev := t.offsets[fullPath]

	// Rotation detected: drain unread tail of <relPath>.1 while its inode still matches prev.Inode.
	if prev.Inode != 0 && prev.Inode != curInode {
		return readRotatedLines(root, relPath, fullPath, prev, curInode, curSize)
	}

	offset := prev.Offset
	// Reset offset cleanly when truncated in place (size < offset) or on initial observation.
	if prev.Inode != curInode || curSize < offset {
		offset = 0
	}
	if curSize == offset {
		return nil, store.TailOffset{}, false
	}

	lines, newOffset, _, err := readFileChunk(root, relPath, offset, maxTailBytesPerFileRun)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			slog.Warn("read telemetry file failed", "path", fullPath, "err", err)
		}
		return nil, store.TailOffset{}, false
	}

	if newOffset == prev.Offset && curInode == prev.Inode {
		return nil, store.TailOffset{}, false
	}
	return lines, store.TailOffset{Path: fullPath, Inode: curInode, Offset: newOffset}, true
}

func readRotatedLines(root *os.Root, relPath, fullPath string, prev store.TailOffset, curInode uint64, curSize int64) ([]string, store.TailOffset, bool) {
	var lines []string
	budget := int64(maxTailBytesPerFileRun)

	if rotLines, newRotOffset, rotBytesRead, ok := drainRotatedPredecessor(root, relPath+".1", prev, budget); ok {
		lines = append(lines, rotLines...)
		if rotBytesRead >= budget {
			// Still hitting the per-run byte cap on <relPath>.1: keep cursor on prev.Inode
			// so the next poll drains the remainder without skipping or duplicating.
			return lines, store.TailOffset{
				Path:   fullPath,
				Inode:  prev.Inode,
				Offset: newRotOffset,
			}, true
		}
		// Finished draining <relPath>.1 (reached EOF or an immutable trailing partial line
		// without '\n'): transition to the new inode at offset 0 with remaining budget.
		budget -= rotBytesRead
	}

	var newCurOffset int64
	if curSize > 0 && budget > 0 {
		if curLines, off, _, readErr := readFileChunk(root, relPath, 0, budget); readErr == nil {
			lines = append(lines, curLines...)
			newCurOffset = off
		}
	}
	return lines, store.TailOffset{
		Path:   fullPath,
		Inode:  curInode,
		Offset: newCurOffset,
	}, true
}

func drainRotatedPredecessor(root *os.Root, rotatedRelPath string, prev store.TailOffset, budget int64) (lines []string, newOffset, bytesRead int64, ok bool) {
	rotFI, err := root.Lstat(rotatedRelPath)
	if err != nil || !rotFI.Mode().IsRegular() {
		return nil, 0, 0, false
	}
	rotStat, statOK := rotFI.Sys().(*syscall.Stat_t)
	if !statOK || rotStat.Ino != prev.Inode || rotFI.Size() <= prev.Offset {
		return nil, 0, 0, false
	}
	lines, newOffset, bytesRead, err = readFileChunk(root, rotatedRelPath, prev.Offset, budget)
	if err != nil {
		return nil, 0, 0, false
	}
	return lines, newOffset, bytesRead, true
}

func readFileChunk(root *os.Root, relPath string, offset, maxBytes int64) (lines []string, newOffset, bytesRead int64, err error) {
	f, err := root.OpenFile(relPath, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, offset, 0, err
	}
	defer func() { _ = f.Close() }()

	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return nil, offset, 0, err
	}

	reader := bufio.NewReaderSize(f, 64*1024)
	newOffset = offset
	for bytesRead < maxBytes {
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
	return lines, newOffset, bytesRead, nil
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
