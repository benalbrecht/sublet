package telemetry

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/benalbrecht/sublet/internal/validate"
)

const (
	DeploysFile    = "deploys.jsonl"
	EventDeploy    = "sublet.deploy"
	EventRollback  = "sublet.rollback"
	EventRemove    = "sublet.rm"
	maxErrorLength = 512
)

var skipSyncForTesting atomic.Bool

// SetSkipSyncForTesting toggles fsync skipping in RecordDeploy during high-iteration
// tests (such as Hegel stateful suites). It is a no-op outside `go test` binaries
// (guarded by testing.Testing()) and restores the previous value via tb.Cleanup.
func SetSkipSyncForTesting(tb testing.TB, skip bool) {
	tb.Helper()
	if !testing.Testing() {
		return
	}
	prev := skipSyncForTesting.Swap(skip)
	tb.Cleanup(func() {
		skipSyncForTesting.Store(prev)
	})
}

// DeployEvent is the canonical wide event written to /var/lib/sublet/telemetry/deploys.jsonl
// for every deploy, rollback, or removal lifecycle operation.
type DeployEvent struct {
	Timestamp            time.Time `json:"ts"`
	Event                string    `json:"event"`
	DeployID             string    `json:"deploy_id,omitempty"`
	App                  string    `json:"app"`
	Image                string    `json:"image,omitempty"`
	GitSHA               string    `json:"git_sha,omitempty"`
	Strategy             string    `json:"strategy,omitempty"`
	SlotFrom             string    `json:"slot_from,omitempty"`
	SlotTo               string    `json:"slot_to,omitempty"`
	Result               string    `json:"result"`
	ErrorStage           string    `json:"error_stage,omitempty"`
	Error                string    `json:"error,omitempty"`
	DurationMS           int64     `json:"duration_ms"`
	RsyncMS              int64     `json:"rsync_ms,omitzero"`
	BuildMS              int64     `json:"build_ms,omitzero"`
	StageTransferMS      int64     `json:"stage_transfer_ms,omitzero"`
	ReleaseHookMS        int64     `json:"release_hook_ms,omitzero"`
	DaemonReloadMS       int64     `json:"daemon_reload_ms,omitzero"`
	HealthcheckMS        int64     `json:"healthcheck_ms,omitzero"`
	HealthcheckAttempts  int       `json:"healthcheck_attempts,omitzero"`
	DrainMS              int64     `json:"drain_ms,omitzero"`
	SecretsPruned        int       `json:"secrets_pruned,omitzero"`
	RejoinedDisplacedWeb bool      `json:"rejoined_displaced_web,omitzero"`
}

// Store manages bounded append-only telemetry handoff files under /var/lib/sublet/telemetry
// strictly through an *os.Root.
type Store struct {
	dir     string
	root    *os.Root
	writeMu sync.Mutex
}

// Open opens (creating if necessary) the telemetry root directory.
// deploys.jsonl is opened lazily on write so read-only callers (e.g. `sublet history`)
// never fail with EACCES when they lack write permission.
func Open(telemetryDir string) (*Store, error) {
	if _, err := os.Stat(telemetryDir); errors.Is(err, os.ErrNotExist) {
		//nolint:gosec // G301: telemetry root requires 0755 traverse for sublet-runtime and sublet-stats
		if mkErr := os.MkdirAll(telemetryDir, 0o755); mkErr != nil {
			return nil, fmt.Errorf("mkdir telemetry dir %q: %w", telemetryDir, mkErr)
		}
	}
	root, err := os.OpenRoot(telemetryDir)
	if err != nil {
		return nil, fmt.Errorf("open telemetry root %q: %w", telemetryDir, err)
	}
	return &Store{dir: telemetryDir, root: root}, nil
}

// Close releases the underlying *os.Root handle.
func (s *Store) Close() error {
	if s.root == nil {
		return nil
	}
	return s.root.Close()
}

// Dir returns the absolute host path of the telemetry directory.
func (s *Store) Dir() string {
	return s.dir
}

// AppLogDir returns the host path for an app's k8s-file container logs after validating app.
func (s *Store) AppLogDir(app string) (string, error) {
	if err := validate.AppName(app); err != nil {
		return "", err
	}
	return filepath.Join(s.dir, "apps", app), nil
}

// AppLogDirExists reports whether apps/<app> exists inside the telemetry *os.Root.
func (s *Store) AppLogDirExists(app string) (bool, error) {
	if err := validate.AppName(app); err != nil {
		return false, err
	}
	if _, err := s.root.Stat(filepath.Join("apps", app)); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// RemoveApp deletes an app's telemetry log directory (apps/<app>) strictly inside *os.Root.
func (s *Store) RemoveApp(app string) error {
	if err := validate.AppName(app); err != nil {
		return err
	}
	if err := s.root.RemoveAll(filepath.Join("apps", app)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove telemetry logs for %q: %w", app, err)
	}
	return nil
}

// EnsureAppLogFile creates apps/<app>/<filename> with mode 0640 inside *os.Root so
// Podman's conmon (which otherwise forces 0600 on newly created k8s-file logs) preserves
// group-readable permissions for sublet-stats.
func (s *Store) EnsureAppLogFile(app, filename string) (string, error) {
	if err := validate.AppName(app); err != nil {
		return "", err
	}
	if err := validateLogFilename(filename); err != nil {
		return "", err
	}
	relDir := filepath.Join("apps", app)
	if err := s.root.MkdirAll(relDir, 0o750); err != nil {
		return "", fmt.Errorf("mkdir telemetry app dir %q: %w", relDir, err)
	}
	relFile := filepath.Join(relDir, filename)
	f, err := s.root.OpenFile(relFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o640)
	if err != nil {
		return "", fmt.Errorf("create telemetry log file %q: %w", relFile, err)
	}
	if err := f.Chmod(0o640); err != nil {
		_ = f.Close()
		return "", fmt.Errorf("chmod telemetry log file %q: %w", relFile, err)
	}
	if err := f.Close(); err != nil {
		return "", fmt.Errorf("close telemetry log file %q: %w", relFile, err)
	}
	return filepath.Join(s.dir, relFile), nil
}

func resolveAppLogRelPath(app, service string) (relPath, logName string, err error) {
	if err := validate.AppName(app); err != nil {
		return "", "", err
	}
	logName = service
	if !strings.HasSuffix(logName, ".log") {
		logName += ".log"
	}
	if err := validateLogFilename(logName); err != nil {
		return "", "", err
	}
	return filepath.Join("apps", app, logName), logName, nil
}

// ReadAppLogs reads up to maxLines trailing lines from apps/<app>/<service>.log via *os.Root.
// Shared by both `sublet logs` and the MCP `sublet_logs` tool.
func (s *Store) ReadAppLogs(app, service string, maxLines int) ([]string, error) {
	relPath, logName, err := resolveAppLogRelPath(app, service)
	if err != nil {
		return nil, err
	}
	if maxLines <= 0 {
		maxLines = 100
	}
	f, err := s.root.Open(relPath)
	if err != nil {
		return nil, fmt.Errorf("read %s for %q: %w", logName, app, err)
	}
	defer func() { _ = f.Close() }()

	lines, err := readTrailingLines(f, maxLines)
	if err != nil {
		return nil, fmt.Errorf("scan %s for %q: %w", logName, app, err)
	}
	return lines, nil
}

func readTrailingLines(r io.Reader, maxLines int) ([]string, error) {
	// Ring buffer keeps memory bounded to O(maxLines) rather than loading the entire 10MB file.
	ring := make([]string, maxLines)
	count := 0
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 16*1024), 1024*1024)
	for sc.Scan() {
		ring[count%maxLines] = sc.Text()
		count++
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if count == 0 {
		return nil, nil
	}
	if count <= maxLines {
		return ring[:count], nil
	}
	start := count % maxLines
	out := make([]string, 0, maxLines)
	out = append(out, ring[start:]...)
	out = append(out, ring[:start]...)
	return out, nil
}

// FollowAppLogs prints up to initialLines trailing lines (if > 0) from apps/<app>/<service>.log
// via *os.Root and then streams newly appended lines to out until ctx is canceled, transparently
// following log rotation and truncation.
func (s *Store) FollowAppLogs(ctx context.Context, app, service string, initialLines int, pollInterval time.Duration, out io.Writer) error {
	relPath, logName, err := resolveAppLogRelPath(app, service)
	if err != nil {
		return err
	}
	f, err := s.root.Open(relPath)
	if err != nil {
		return fmt.Errorf("read %s for %q: %w", logName, app, err)
	}
	defer func() { _ = f.Close() }()

	if initialLines > 0 {
		lines, err := readTrailingLines(f, initialLines)
		if err != nil {
			return fmt.Errorf("scan %s for %q: %w", logName, app, err)
		}
		for _, line := range lines {
			if _, err := fmt.Fprintln(out, line); err != nil {
				return err
			}
		}
	} else if _, err := f.Seek(0, io.SeekEnd); err != nil {
		return fmt.Errorf("seek %s for %q: %w", logName, app, err)
	}

	curInfo, err := f.Stat()
	if err != nil {
		return fmt.Errorf("stat %s for %q: %w", logName, app, err)
	}
	reader := bufio.NewReader(f)
	var partial string

	ticker := time.NewTicker(cmp.Or(pollInterval, 200*time.Millisecond))
	defer ticker.Stop()

	for {
		var writeErr error
		partial, writeErr = drainAppendedLines(reader, partial, out)
		if writeErr != nil {
			return writeErr
		}

		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}

		nextFile, nextInfo, rotated := s.maybeReopenRotatedLog(relPath, f, curInfo)
		if rotated {
			_ = f.Close()
			f = nextFile
			curInfo = nextInfo
			reader = bufio.NewReader(f)
			partial = ""
		}
	}
}

func drainAppendedLines(r *bufio.Reader, partial string, out io.Writer) (string, error) {
	for {
		chunk, err := r.ReadString('\n')
		if len(chunk) > 0 {
			partial += chunk
			if strings.HasSuffix(partial, "\n") {
				if _, wErr := io.WriteString(out, partial); wErr != nil {
					return "", wErr
				}
				partial = ""
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return partial, nil
			}
			return partial, err
		}
	}
}

func (s *Store) maybeReopenRotatedLog(relPath string, cur *os.File, curInfo os.FileInfo) (*os.File, os.FileInfo, bool) {
	pos, posErr := cur.Seek(0, io.SeekCurrent)
	diskInfo, statErr := s.root.Stat(relPath)
	if statErr != nil {
		return nil, nil, false
	}
	if os.SameFile(curInfo, diskInfo) && (posErr != nil || diskInfo.Size() >= pos) {
		return nil, nil, false
	}
	next, err := s.root.Open(relPath)
	if err != nil {
		return nil, nil, false
	}
	nextInfo, err := next.Stat()
	if err != nil {
		_ = next.Close()
		return nil, nil, false
	}
	return next, nextInfo, true
}

func validateLogFilename(name string) error {
	if name == "" || strings.ContainsAny(name, "/\\\x00") || strings.Contains(name, "..") || !strings.HasSuffix(name, ".log") {
		return fmt.Errorf("invalid log filename %q", name)
	}
	return nil
}

// RecordDeploy appends a single canonical JSON line to deploys.jsonl under an exclusive flock.
func (s *Store) RecordDeploy(ev DeployEvent) error {
	if err := validate.AppName(ev.App); err != nil {
		return err
	}
	if ev.Timestamp.IsZero() {
		ev.Timestamp = time.Now().UTC()
	} else {
		ev.Timestamp = ev.Timestamp.UTC()
	}
	ev.Event = cmp.Or(ev.Event, EventDeploy)
	ev.Result = cmp.Or(ev.Result, "ok")
	ev.Error = sanitizeError(ev.Error)

	line, err := json.Marshal(ev)
	if err != nil {
		return fmt.Errorf("marshal deploy event: %w", err)
	}
	line = append(line, '\n')

	// Serialize in-process opens so concurrent RecordDeploy calls never race on
	// os.Root O_CREATE initial file creation (while keeping Open() read-only safe).
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	f, err := s.root.OpenFile(DeploysFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o640)
	if err != nil {
		return fmt.Errorf("open %s: %w", DeploysFile, err)
	}
	defer func() { _ = f.Close() }()

	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		return fmt.Errorf("flock %s: %w", DeploysFile, err)
	}
	defer func() { _ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN) }()

	// Ensure group-readable mode for sublet-stats even under strict umasks (e.g. 0077).
	_ = f.Chmod(0o640)

	if _, err := f.Write(line); err != nil {
		return fmt.Errorf("append %s: %w", DeploysFile, err)
	}
	if testing.Testing() && skipSyncForTesting.Load() {
		return nil
	}
	return f.Sync()
}

// ReadDeploys returns up to limit deploy events (newest first), optionally filtered by app.
// If limit <= 0, all matching events are returned.
func (s *Store) ReadDeploys(app string, limit int) ([]DeployEvent, error) {
	if app != "" {
		if err := validate.AppName(app); err != nil {
			return nil, err
		}
	}
	f, err := s.root.Open(DeploysFile)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("open %s: %w", DeploysFile, err)
	}
	defer func() { _ = f.Close() }()

	var events []DeployEvent
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		raw := strings.TrimSpace(sc.Text())
		if raw == "" {
			continue
		}
		var ev DeployEvent
		if err := json.Unmarshal([]byte(raw), &ev); err != nil {
			continue // skip truncated/corrupt lines gracefully
		}
		if app != "" && ev.App != app {
			continue
		}
		events = append(events, ev)
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("scan %s: %w", DeploysFile, err)
	}

	slices.Reverse(events)
	if limit > 0 && len(events) > limit {
		events = events[:limit]
	}
	return events, nil
}

var (
	urlCredsRe     = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://)([^/\s@:]+:[^/\s@]+)@`)
	bearerTokenRe  = regexp.MustCompile(`(?i)\b(Bearer\s+)(\S+)`)
	secretAssignRe = regexp.MustCompile(`(?i)\b([A-Z0-9_.-]*(?:PASSWORD|PASSWD|SECRET[A-Z0-9_]*|TOKEN|API_KEY|PRIVATE_KEY|DATABASE_URL))\s*([:=])\s*(\S+)`)
)

func sanitizeError(msg string) string {
	if msg == "" {
		return ""
	}
	msg = strings.ReplaceAll(msg, "\r", " ")
	msg = strings.ReplaceAll(msg, "\n", " ")
	msg = urlCredsRe.ReplaceAllString(msg, "${1}[REDACTED]@")
	msg = bearerTokenRe.ReplaceAllString(msg, "${1}[REDACTED]")
	msg = secretAssignRe.ReplaceAllString(msg, "${1}${2}[REDACTED]")
	msg = strings.TrimSpace(msg)
	if len(msg) > maxErrorLength {
		return validate.TruncateUTF8(msg, maxErrorLength) + "..."
	}
	return msg
}
