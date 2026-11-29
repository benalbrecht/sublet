package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	duckdb "github.com/duckdb/duckdb-go/v2"
)

// HTTPRequestRow represents one sanitized Traefik JSON access log entry.
type HTTPRequestRow struct {
	Timestamp   time.Time
	App         string
	Slot        string
	Status      int32
	DurationMS  float64
	Method      string
	Path        string
	Referrer    string
	UAClass     string // "human" or "bot"
	VisitorHash string // daily-salted hash of client IP (never raw IP)
}

// DeployRow represents one canonical deploy/rollback/rm event from deploys.jsonl.
type DeployRow struct {
	Timestamp     time.Time `json:"ts"`
	Event         string    `json:"event"`
	App           string    `json:"app"`
	Image         string    `json:"image"`
	GitSHA        string    `json:"git_sha"`
	Strategy      string    `json:"strategy"`
	SlotFrom      string    `json:"slot_from"`
	SlotTo        string    `json:"slot_to"`
	Result        string    `json:"result"`
	ErrorStage    string    `json:"error_stage"`
	DurationMS    int64     `json:"duration_ms"`
	HealthcheckMS int64     `json:"healthcheck_ms"`
	DrainMS       int64     `json:"drain_ms"`
}

// AppEventRow represents one line/wide-event from Podman k8s-file container logs.
type AppEventRow struct {
	Timestamp time.Time `json:"ts"`
	App       string    `json:"app"`
	Role      string    `json:"role"`
	Stream    string    `json:"stream"`
	Event     string    `json:"event"`
	Level     string    `json:"level"`
	Message   string    `json:"message"`
	Attrs     string    `json:"attrs"`
}

// CgroupSampleRow represents one rootless systemd cgroup v2 resource sample.
type CgroupSampleRow struct {
	Timestamp    time.Time
	App          string
	Service      string
	MemoryBytes  int64
	CPUUsageUsec int64
	OOMKills     int64
}

// TailOffset persists a file tailer's position across restarts and log rollovers.
type TailOffset struct {
	Path   string
	Inode  uint64
	Offset int64
}

// Store owns the single-writer DuckDB database handle for sublet-stats.
type Store struct {
	mu         sync.RWMutex
	connector  *duckdb.Connector
	db         *sql.DB
	writeConn  driver.Conn
	archiveDir string
}

// SetArchiveDir configures the root directory containing archived Parquet files
// (<archiveDir>/<table>/*.parquet). When set, dashboard queries transparently
// UNION ALL hot DuckDB tables with read_parquet(..., union_by_name = true).
func (s *Store) SetArchiveDir(dir string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.archiveDir = dir
}

// tableSource returns either the hot table name or a UNION ALL over the hot
// table and archived Parquet files for tbl. Caller must hold s.mu.RLock.
func (s *Store) tableSource(tbl string) string {
	if s.archiveDir == "" {
		return tbl
	}
	pattern := filepath.Join(s.archiveDir, tbl, "*.parquet")
	matches, err := filepath.Glob(pattern)
	if err != nil || len(matches) == 0 {
		return tbl
	}
	escaped := strings.ReplaceAll(pattern, "'", "''")
	return fmt.Sprintf("(SELECT * FROM %s UNION ALL SELECT * FROM read_parquet('%s', union_by_name = true))", tbl, escaped)
}

// Open opens (or creates) a DuckDB database at dbPath (or ":memory:" for tests)
// with memory_limit=256MB and threads=2 guardrails applied.
func Open(dbPath string) (*Store, error) {
	if dbPath != "" && dbPath != ":memory:" {
		if err := os.MkdirAll(filepath.Dir(dbPath), 0o750); err != nil {
			return nil, fmt.Errorf("mkdir db dir: %w", err)
		}
	}
	connector, err := duckdb.NewConnector(dbPath, nil)
	if err != nil {
		return nil, fmt.Errorf("open duckdb %q: %w", dbPath, err)
	}
	db := sql.OpenDB(connector)
	db.SetMaxOpenConns(4)

	writeConn, err := connector.Connect(context.Background())
	if err != nil {
		_ = db.Close()
		_ = connector.Close()
		return nil, fmt.Errorf("open duckdb appender conn: %w", err)
	}

	s := &Store{
		connector: connector,
		db:        db,
		writeConn: writeConn,
	}
	if err := s.initSchema(); err != nil {
		_ = s.Close()
		return nil, err
	}
	return s, nil
}

// Close flushes and closes the DuckDB handles.
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var firstErr error
	if s.writeConn != nil {
		if err := s.writeConn.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
		s.writeConn = nil
	}
	if s.db != nil {
		if err := s.db.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
		s.db = nil
	}
	if s.connector != nil {
		if err := s.connector.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
		s.connector = nil
	}
	return firstErr
}

func (s *Store) initSchema() error {
	stmts := []string{
		`SET memory_limit = '256MB'`,
		`SET threads = 2`,
		`CREATE TABLE IF NOT EXISTS http_requests (
			ts TIMESTAMP NOT NULL,
			app VARCHAR NOT NULL,
			slot VARCHAR NOT NULL,
			status INTEGER NOT NULL,
			duration_ms DOUBLE NOT NULL,
			method VARCHAR NOT NULL,
			path VARCHAR NOT NULL,
			referrer VARCHAR NOT NULL,
			ua_class VARCHAR NOT NULL,
			visitor_hash VARCHAR NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS deploys (
			ts TIMESTAMP NOT NULL,
			event VARCHAR NOT NULL,
			app VARCHAR NOT NULL,
			image VARCHAR NOT NULL,
			git_sha VARCHAR NOT NULL,
			strategy VARCHAR NOT NULL,
			slot_from VARCHAR NOT NULL,
			slot_to VARCHAR NOT NULL,
			result VARCHAR NOT NULL,
			error_stage VARCHAR NOT NULL,
			duration_ms BIGINT NOT NULL,
			healthcheck_ms BIGINT NOT NULL,
			drain_ms BIGINT NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS app_events (
			ts TIMESTAMP NOT NULL,
			app VARCHAR NOT NULL,
			role VARCHAR NOT NULL,
			stream VARCHAR NOT NULL,
			event VARCHAR NOT NULL,
			level VARCHAR NOT NULL,
			message VARCHAR NOT NULL,
			attrs VARCHAR NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS cgroup_samples (
			ts TIMESTAMP NOT NULL,
			app VARCHAR NOT NULL,
			service VARCHAR NOT NULL,
			memory_bytes BIGINT NOT NULL,
			cpu_usage_usec BIGINT NOT NULL,
			oom_kills BIGINT NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS tail_offsets (
			path VARCHAR PRIMARY KEY,
			inode UBIGINT NOT NULL,
			file_offset BIGINT NOT NULL
		)`,
	}
	for _, stmt := range stmts {
		if _, err := s.db.Exec(stmt); err != nil {
			return fmt.Errorf("duckdb init %q: %w", stmt[:min(40, len(stmt))], err)
		}
	}
	return nil
}

// AppendHTTPRequests bulk-inserts HTTP access rows using DuckDB's Appender.
func (s *Store) AppendHTTPRequests(rows []HTTPRequestRow) error {
	if len(rows) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	app, err := duckdb.NewAppenderFromConn(s.writeConn, "", "http_requests")
	if err != nil {
		return fmt.Errorf("new http_requests appender: %w", err)
	}
	defer func() { _ = app.Close() }()

	for _, r := range rows {
		if err := app.AppendRow(
			r.Timestamp.UTC(), r.App, r.Slot, r.Status, r.DurationMS,
			r.Method, r.Path, r.Referrer, r.UAClass, r.VisitorHash,
		); err != nil {
			return fmt.Errorf("append http_request: %w", err)
		}
	}
	return app.Flush()
}

// AppendDeploys bulk-inserts deploy wide events using DuckDB's Appender.
func (s *Store) AppendDeploys(rows []DeployRow) error {
	if len(rows) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	app, err := duckdb.NewAppenderFromConn(s.writeConn, "", "deploys")
	if err != nil {
		return fmt.Errorf("new deploys appender: %w", err)
	}
	defer func() { _ = app.Close() }()

	for _, r := range rows {
		if err := app.AppendRow(
			r.Timestamp.UTC(), r.Event, r.App, r.Image, r.GitSHA, r.Strategy,
			r.SlotFrom, r.SlotTo, r.Result, r.ErrorStage,
			r.DurationMS, r.HealthcheckMS, r.DrainMS,
		); err != nil {
			return fmt.Errorf("append deploy: %w", err)
		}
	}
	return app.Flush()
}

// AppendAppEvents bulk-inserts container wide events using DuckDB's Appender.
func (s *Store) AppendAppEvents(rows []AppEventRow) error {
	if len(rows) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	app, err := duckdb.NewAppenderFromConn(s.writeConn, "", "app_events")
	if err != nil {
		return fmt.Errorf("new app_events appender: %w", err)
	}
	defer func() { _ = app.Close() }()

	for _, r := range rows {
		if err := app.AppendRow(
			r.Timestamp.UTC(), r.App, r.Role, r.Stream,
			r.Event, r.Level, r.Message, r.Attrs,
		); err != nil {
			return fmt.Errorf("append app_event: %w", err)
		}
	}
	return app.Flush()
}

// AppendCgroupSamples bulk-inserts cgroup v2 resource samples using DuckDB's Appender.
func (s *Store) AppendCgroupSamples(rows []CgroupSampleRow) error {
	if len(rows) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	app, err := duckdb.NewAppenderFromConn(s.writeConn, "", "cgroup_samples")
	if err != nil {
		return fmt.Errorf("new cgroup_samples appender: %w", err)
	}
	defer func() { _ = app.Close() }()

	for _, r := range rows {
		if err := app.AppendRow(
			r.Timestamp.UTC(), r.App, r.Service,
			r.MemoryBytes, r.CPUUsageUsec, r.OOMKills,
		); err != nil {
			return fmt.Errorf("append cgroup_sample: %w", err)
		}
	}
	return app.Flush()
}

// LoadTailOffsets loads all persisted file-tailer offsets.
func (s *Store) LoadTailOffsets() (map[string]TailOffset, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	rows, err := s.db.Query(`SELECT path, inode, file_offset FROM tail_offsets`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := map[string]TailOffset{}
	for rows.Next() {
		var t TailOffset
		if err := rows.Scan(&t.Path, &t.Inode, &t.Offset); err != nil {
			return nil, err
		}
		out[t.Path] = t
	}
	return out, rows.Err()
}

// SaveTailOffset upserts a single file tailer's (inode, offset) state.
func (s *Store) SaveTailOffset(path string, inode uint64, offset int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	_, err := s.db.Exec(
		`INSERT OR REPLACE INTO tail_offsets (path, inode, file_offset) VALUES (?, ?, ?)`,
		path, inode, offset,
	)
	return err
}

// ArchiveBefore exports rows older than cutoff into compressed Parquet files under archiveDir
// and deletes them from the hot DuckDB tables so the active DB stays small.
func (s *Store) ArchiveBefore(archiveDir string, cutoff time.Time) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	cutoff = cutoff.UTC()
	dateLabel := cutoff.Format("2006-01-02T150405Z")
	tables := []string{"http_requests", "deploys", "app_events", "cgroup_samples"}
	archived := 0

	for _, tbl := range tables {
		var count int
		if err := s.db.QueryRow(fmt.Sprintf(`SELECT count(*) FROM %s WHERE ts < ?`, tbl), cutoff).Scan(&count); err != nil {
			return archived, err
		}
		if count == 0 {
			continue
		}
		tblDir := filepath.Join(archiveDir, tbl)
		if err := os.MkdirAll(tblDir, 0o750); err != nil {
			return archived, err
		}
		outFile := filepath.Join(tblDir, dateLabel+".parquet")
		tmpFile := outFile + ".tmp"
		escapedPath := strings.ReplaceAll(tmpFile, "'", "''")
		copySQL := fmt.Sprintf(
			`COPY (SELECT * FROM %s WHERE ts < TIMESTAMP '%s') TO '%s' (FORMAT PARQUET, COMPRESSION ZSTD)`,
			tbl, cutoff.Format("2006-01-02 15:04:05.000000"), escapedPath,
		)
		if _, err := s.db.Exec(copySQL); err != nil {
			_ = os.Remove(tmpFile)
			return archived, fmt.Errorf("archive %s to parquet: %w", tbl, err)
		}
		if err := os.Rename(tmpFile, outFile); err != nil {
			_ = os.Remove(tmpFile)
			return archived, fmt.Errorf("rename archived %s parquet: %w", tbl, err)
		}
		if _, err := s.db.Exec(fmt.Sprintf(`DELETE FROM %s WHERE ts < ?`, tbl), cutoff); err != nil {
			return archived, fmt.Errorf("trim archived %s: %w", tbl, err)
		}
		archived += count
	}
	if archived > 0 {
		_, _ = s.db.Exec(`CHECKPOINT`)
	}
	return archived, nil
}
