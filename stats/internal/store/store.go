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
	UAClass     string // "human", "bot", or "unknown"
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

// OTLPSpanRow represents one OTLP span stamped with kernel-verified app identity.
type OTLPSpanRow struct {
	Timestamp  time.Time
	App        string
	TraceID    string
	SpanID     string
	Name       string
	DurationMS float64
	StatusCode int32
}

// AppMetricRow represents one OTLP or scraped Prometheus metric data point.
type AppMetricRow struct {
	Timestamp time.Time
	App       string
	Name      string
	Labels    string
	Value     float64
	Source    string // "otlp" or "prom"
}

// TailOffset persists a file tailer's position across restarts and log rollovers.
type TailOffset struct {
	Path   string
	Inode  uint64
	Offset int64
}

// DailySalt persists a UTC-day visitor hashing salt across restarts.
type DailySalt struct {
	Day  string
	Salt [16]byte
}

// IngestBatch bundles all rows, file tail offsets, and active daily salts to commit
// atomically in a single DuckDB transaction.
type IngestBatch struct {
	HTTPRequests  []HTTPRequestRow
	Deploys       []DeployRow
	AppEvents     []AppEventRow
	CgroupSamples []CgroupSampleRow
	OTLPSpans     []OTLPSpanRow
	AppMetrics    []AppMetricRow
	Offsets       []TailOffset
	DailySalts    []DailySalt
	SaltKeepDays  int // when > 0, prune daily_salts older than the newest SaltKeepDays days
}

// Store owns the single-writer DuckDB database handle for sublet-stats.
type Store struct {
	mu               sync.RWMutex
	connector        *duckdb.Connector
	db               *sql.DB
	writeConn        driver.Conn
	archiveDir       string
	beforeCommitHook func() error // test-only fault injection hook before tx.Commit()

	cacheMu sync.RWMutex
	cache   *rollupCache
}

// SetArchiveDir configures the root directory containing archived UTC-day Parquet files
// (<archiveDir>/<table>/YYYY-MM-DD.parquet). Queries transparently UNION ALL hot DuckDB
// tables with only the committed archived_days overlapping [since, until].
func (s *Store) SetArchiveDir(dir string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.archiveDir = dir
}

// tableSource returns either the hot table name or a UNION ALL over the hot table and
// only the registered archived_days Parquet files intersecting [since, until].
// Because archived_days is updated in the same transaction as DELETE from hot,
// uncommitted Parquet files left by a mid-archive crash are never double-counted,
// and live 1h/24h queries incur zero Parquet I/O. Caller must hold s.mu.RLock.
func (s *Store) tableSource(ctx context.Context, tbl string, since, until time.Time) (string, error) {
	if s.archiveDir == "" {
		return tbl, nil
	}
	var (
		rows *sql.Rows
		err  error
	)
	if since.IsZero() || until.IsZero() {
		rows, err = s.db.QueryContext(ctx, `SELECT day FROM archived_days WHERE tbl = ? ORDER BY day`, tbl)
	} else {
		sinceDay := since.UTC().Format("2006-01-02")
		untilDay := until.UTC().Format("2006-01-02")
		rows, err = s.db.QueryContext(ctx, `SELECT day FROM archived_days WHERE tbl = ? AND day >= ? AND day <= ? ORDER BY day`, tbl, sinceDay, untilDay)
	}
	if err != nil {
		return "", fmt.Errorf("query archived_days for %s: %w", tbl, err)
	}
	defer rows.Close()

	var files []string
	for rows.Next() {
		var day string
		if err := rows.Scan(&day); err != nil {
			return "", fmt.Errorf("scan archived_days for %s: %w", tbl, err)
		}
		p := filepath.Join(s.archiveDir, tbl, day+".parquet")
		if _, err := os.Stat(p); err != nil {
			return "", fmt.Errorf("archived parquet %s unavailable for %s/%s: %w", p, tbl, day, err)
		}
		escaped := strings.ReplaceAll(p, "'", "''")
		files = append(files, "'"+escaped+"'")
	}
	if err := rows.Err(); err != nil {
		return "", fmt.Errorf("iterate archived_days for %s: %w", tbl, err)
	}
	if len(files) == 0 {
		return tbl, nil
	}
	return fmt.Sprintf("(SELECT * FROM %s UNION ALL SELECT * FROM read_parquet([%s], union_by_name = true))", tbl, strings.Join(files, ", ")), nil
}

// SetBeforeCommitHook installs a test-only callback invoked inside IngestBatch
// after all appender flushes and metadata upserts, immediately before tx.Commit().
func (s *Store) SetBeforeCommitHook(fn func() error) {
	s.mu.Lock()
	s.beforeCommitHook = fn
	s.mu.Unlock()
}

// Open opens (or creates) a DuckDB database at dbPath (or ":memory:" for tests)
// with memory_limit=256MB and threads=2 guardrails applied.
func Open(ctx context.Context, dbPath string) (*Store, error) {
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

	writeConn, err := connector.Connect(ctx)
	if err != nil {
		_ = db.Close()
		_ = connector.Close()
		return nil, fmt.Errorf("open duckdb appender conn: %w", err)
	}

	s := &Store{
		connector: connector,
		db:        db,
		writeConn: writeConn,
		cache:     newRollupCache(),
	}
	if err := s.initSchema(ctx); err != nil {
		_ = s.Close()
		return nil, err
	}
	if err := s.hydrateRollupCache(ctx); err != nil {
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
		if err := s.writeConn.Close(); err != nil {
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

func (s *Store) initSchema(ctx context.Context) error {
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
		`CREATE TABLE IF NOT EXISTS otlp_spans (
			ts TIMESTAMP NOT NULL,
			app VARCHAR NOT NULL,
			trace_id VARCHAR NOT NULL,
			span_id VARCHAR NOT NULL,
			name VARCHAR NOT NULL,
			duration_ms DOUBLE NOT NULL,
			status_code INTEGER NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS app_metrics (
			ts TIMESTAMP NOT NULL,
			app VARCHAR NOT NULL,
			name VARCHAR NOT NULL,
			labels VARCHAR NOT NULL,
			value DOUBLE NOT NULL,
			source VARCHAR NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS tail_offsets (
			path VARCHAR PRIMARY KEY,
			inode UBIGINT NOT NULL,
			file_offset BIGINT NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS archived_days (
			tbl VARCHAR NOT NULL,
			day VARCHAR NOT NULL,
			PRIMARY KEY (tbl, day)
		)`,
		`CREATE TABLE IF NOT EXISTS daily_salts (
			day VARCHAR PRIMARY KEY,
			salt BLOB NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS http_rollups (
			tier VARCHAR NOT NULL,
			bucket_ts TIMESTAMP NOT NULL,
			app VARCHAR NOT NULL,
			ua_class VARCHAR NOT NULL,
			requests BIGINT NOT NULL,
			error_5xx BIGINT NOT NULL,
			latency_hist BLOB NOT NULL,
			visitors_hll BLOB NOT NULL,
			last_slot VARCHAR NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS rollup_meta (
			key VARCHAR PRIMARY KEY,
			val VARCHAR NOT NULL
		)`,
	}
	for _, stmt := range stmts {
		if _, err := s.db.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("duckdb init %q: %w", stmt[:min(40, len(stmt))], err)
		}
	}
	return nil
}

// IngestBatch atomically appends telemetry rows and upserts daily_salts and tail_offsets
// in a single DuckDB transaction on s.writeConn. On any failure before Commit(), the
// entire batch (rows, offsets, and salts) rolls back cleanly so retries never duplicate
// rows or advance offsets past uncommitted data.
func (s *Store) IngestBatch(ctx context.Context, batch IngestBatch) error {
	if len(batch.HTTPRequests) == 0 && len(batch.Deploys) == 0 && len(batch.AppEvents) == 0 &&
		len(batch.CgroupSamples) == 0 && len(batch.OTLPSpans) == 0 && len(batch.AppMetrics) == 0 &&
		len(batch.Offsets) == 0 && len(batch.DailySalts) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	s.cacheMu.RLock()
	rollupRows, newOpen2m, newFlushed2m := s.cache.preparePersistRollups(batch.HTTPRequests)
	s.cacheMu.RUnlock()

	beginner, ok := s.writeConn.(driver.ConnBeginTx)
	if !ok {
		return fmt.Errorf("duckdb writeConn does not support BeginTx")
	}
	execer, ok := s.writeConn.(driver.ExecerContext)
	if !ok {
		return fmt.Errorf("duckdb writeConn does not support ExecContext")
	}

	tx, err := beginner.BeginTx(ctx, driver.TxOptions{})
	if err != nil {
		return fmt.Errorf("begin ingest tx: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	if err := s.appendHTTPRequestsLocked(batch.HTTPRequests); err != nil {
		return err
	}
	if err := s.appendPersistedRollupsLocked(rollupRows); err != nil {
		return err
	}
	if err := upsertRollupMetaOnConn(ctx, execer, newFlushed2m); err != nil {
		return err
	}
	if err := s.appendDeploysLocked(batch.Deploys); err != nil {
		return err
	}
	if err := s.appendAppEventsLocked(batch.AppEvents); err != nil {
		return err
	}
	if err := s.appendCgroupSamplesLocked(batch.CgroupSamples); err != nil {
		return err
	}
	if err := s.appendOTLPSpansLocked(batch.OTLPSpans); err != nil {
		return err
	}
	if err := s.appendAppMetricsLocked(batch.AppMetrics); err != nil {
		return err
	}
	if err := upsertDailySaltsOnConn(ctx, execer, batch.DailySalts, batch.SaltKeepDays); err != nil {
		return err
	}
	if err := upsertTailOffsetsOnConn(ctx, execer, batch.Offsets); err != nil {
		return err
	}
	if s.beforeCommitHook != nil {
		if err := s.beforeCommitHook(); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit ingest tx: %w", err)
	}
	committed = true

	// Update in-memory rolling cache strictly AFTER DuckDB commit succeeds.
	s.cacheMu.Lock()
	if newOpen2m != nil {
		s.cache.open2m = newOpen2m
	}
	s.cache.flushed2mThrough = newFlushed2m
	s.cache.ingestBatchLocked(batch)
	s.cacheMu.Unlock()
	return nil
}

func (s *Store) appendHTTPRequestsLocked(rows []HTTPRequestRow) error {
	if len(rows) == 0 {
		return nil
	}
	app, err := duckdb.NewAppenderFromConn(s.writeConn, "", "http_requests")
	if err != nil {
		return fmt.Errorf("new http_requests appender: %w", err)
	}
	for _, r := range rows {
		if err := app.AppendRow(
			r.Timestamp.UTC(), r.App, r.Slot, r.Status, r.DurationMS,
			r.Method, r.Path, r.Referrer, r.UAClass, r.VisitorHash,
		); err != nil {
			_ = app.Close()
			return fmt.Errorf("append http_request: %w", err)
		}
	}
	if err := app.Close(); err != nil {
		return fmt.Errorf("close http_requests appender: %w", err)
	}
	return nil
}

func (s *Store) appendDeploysLocked(rows []DeployRow) error {
	if len(rows) == 0 {
		return nil
	}
	app, err := duckdb.NewAppenderFromConn(s.writeConn, "", "deploys")
	if err != nil {
		return fmt.Errorf("new deploys appender: %w", err)
	}
	for _, r := range rows {
		if err := app.AppendRow(
			r.Timestamp.UTC(), r.Event, r.App, r.Image, r.GitSHA, r.Strategy,
			r.SlotFrom, r.SlotTo, r.Result, r.ErrorStage,
			r.DurationMS, r.HealthcheckMS, r.DrainMS,
		); err != nil {
			_ = app.Close()
			return fmt.Errorf("append deploy: %w", err)
		}
	}
	if err := app.Close(); err != nil {
		return fmt.Errorf("close deploys appender: %w", err)
	}
	return nil
}

func (s *Store) appendAppEventsLocked(rows []AppEventRow) error {
	if len(rows) == 0 {
		return nil
	}
	app, err := duckdb.NewAppenderFromConn(s.writeConn, "", "app_events")
	if err != nil {
		return fmt.Errorf("new app_events appender: %w", err)
	}
	for _, r := range rows {
		if err := app.AppendRow(
			r.Timestamp.UTC(), r.App, r.Role, r.Stream,
			r.Event, r.Level, r.Message, r.Attrs,
		); err != nil {
			_ = app.Close()
			return fmt.Errorf("append app_event: %w", err)
		}
	}
	if err := app.Close(); err != nil {
		return fmt.Errorf("close app_events appender: %w", err)
	}
	return nil
}

func (s *Store) appendCgroupSamplesLocked(rows []CgroupSampleRow) error {
	if len(rows) == 0 {
		return nil
	}
	app, err := duckdb.NewAppenderFromConn(s.writeConn, "", "cgroup_samples")
	if err != nil {
		return fmt.Errorf("new cgroup_samples appender: %w", err)
	}
	for _, r := range rows {
		if err := app.AppendRow(
			r.Timestamp.UTC(), r.App, r.Service,
			r.MemoryBytes, r.CPUUsageUsec, r.OOMKills,
		); err != nil {
			_ = app.Close()
			return fmt.Errorf("append cgroup_sample: %w", err)
		}
	}
	if err := app.Close(); err != nil {
		return fmt.Errorf("close cgroup_samples appender: %w", err)
	}
	return nil
}

func (s *Store) appendOTLPSpansLocked(rows []OTLPSpanRow) error {
	if len(rows) == 0 {
		return nil
	}
	app, err := duckdb.NewAppenderFromConn(s.writeConn, "", "otlp_spans")
	if err != nil {
		return fmt.Errorf("new otlp_spans appender: %w", err)
	}
	for _, r := range rows {
		if err := app.AppendRow(
			r.Timestamp.UTC(), r.App, r.TraceID, r.SpanID, r.Name, r.DurationMS, r.StatusCode,
		); err != nil {
			_ = app.Close()
			return fmt.Errorf("append otlp_span: %w", err)
		}
	}
	if err := app.Close(); err != nil {
		return fmt.Errorf("close otlp_spans appender: %w", err)
	}
	return nil
}

func (s *Store) appendAppMetricsLocked(rows []AppMetricRow) error {
	if len(rows) == 0 {
		return nil
	}
	app, err := duckdb.NewAppenderFromConn(s.writeConn, "", "app_metrics")
	if err != nil {
		return fmt.Errorf("new app_metrics appender: %w", err)
	}
	for _, r := range rows {
		if err := app.AppendRow(
			r.Timestamp.UTC(), r.App, r.Name, r.Labels, r.Value, r.Source,
		); err != nil {
			_ = app.Close()
			return fmt.Errorf("append app_metric: %w", err)
		}
	}
	if err := app.Close(); err != nil {
		return fmt.Errorf("close app_metrics appender: %w", err)
	}
	return nil
}

func upsertDailySaltsOnConn(ctx context.Context, execer driver.ExecerContext, salts []DailySalt, keepDays int) error {
	for _, ds := range salts {
		if _, err := execer.ExecContext(
			ctx,
			`INSERT OR REPLACE INTO daily_salts (day, salt) VALUES (?, ?)`,
			[]driver.NamedValue{
				{Ordinal: 1, Value: ds.Day},
				{Ordinal: 2, Value: append([]byte(nil), ds.Salt[:]...)},
			},
		); err != nil {
			return fmt.Errorf("upsert daily_salt %s: %w", ds.Day, err)
		}
	}
	if keepDays > 0 && len(salts) > 0 {
		if _, err := execer.ExecContext(
			ctx,
			`DELETE FROM daily_salts WHERE day NOT IN (SELECT day FROM daily_salts ORDER BY day DESC LIMIT ?)`,
			[]driver.NamedValue{{Ordinal: 1, Value: int64(keepDays)}},
		); err != nil {
			return fmt.Errorf("prune daily_salts: %w", err)
		}
	}
	return nil
}

func upsertTailOffsetsOnConn(ctx context.Context, execer driver.ExecerContext, offsets []TailOffset) error {
	for _, off := range offsets {
		if _, err := execer.ExecContext(
			ctx,
			`INSERT OR REPLACE INTO tail_offsets (path, inode, file_offset) VALUES (?, CAST(? AS UBIGINT), ?)`,
			[]driver.NamedValue{
				{Ordinal: 1, Value: off.Path},
				{Ordinal: 2, Value: fmt.Sprintf("%d", off.Inode)},
				{Ordinal: 3, Value: off.Offset},
			},
		); err != nil {
			return fmt.Errorf("upsert tail_offset %s: %w", off.Path, err)
		}
	}
	return nil
}

// LoadDailySalts loads all persisted UTC-day visitor salts from DuckDB.
func (s *Store) LoadDailySalts(ctx context.Context) (map[string][16]byte, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	rows, err := s.db.QueryContext(ctx, `SELECT day, salt FROM daily_salts`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := map[string][16]byte{}
	for rows.Next() {
		var (
			day string
			raw []byte
		)
		if err := rows.Scan(&day, &raw); err != nil {
			return nil, err
		}
		if len(raw) != 16 {
			continue
		}
		var salt [16]byte
		copy(salt[:], raw)
		out[day] = salt
	}
	return out, rows.Err()
}

// AppendHTTPRequests bulk-inserts HTTP access rows using DuckDB's Appender.
func (s *Store) AppendHTTPRequests(rows []HTTPRequestRow) error {
	return s.IngestBatch(context.Background(), IngestBatch{HTTPRequests: rows})
}

// AppendDeploys bulk-inserts deploy wide events using DuckDB's Appender.
func (s *Store) AppendDeploys(rows []DeployRow) error {
	return s.IngestBatch(context.Background(), IngestBatch{Deploys: rows})
}

// AppendAppEvents bulk-inserts container wide events using DuckDB's Appender.
func (s *Store) AppendAppEvents(rows []AppEventRow) error {
	return s.IngestBatch(context.Background(), IngestBatch{AppEvents: rows})
}

// AppendCgroupSamples bulk-inserts cgroup v2 resource samples using DuckDB's Appender.
func (s *Store) AppendCgroupSamples(rows []CgroupSampleRow) error {
	return s.IngestBatch(context.Background(), IngestBatch{CgroupSamples: rows})
}

// LoadTailOffsets loads all persisted file-tailer offsets.
func (s *Store) LoadTailOffsets(ctx context.Context) (map[string]TailOffset, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	rows, err := s.db.QueryContext(ctx, `SELECT path, inode, file_offset FROM tail_offsets`)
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
func (s *Store) SaveTailOffset(ctx context.Context, path string, inode uint64, offset int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	_, err := s.db.ExecContext(
		ctx,
		`INSERT OR REPLACE INTO tail_offsets (path, inode, file_offset) VALUES (?, ?, ?)`,
		path, inode, offset,
	)
	return err
}

var archivableTables = []string{"http_requests", "deploys", "app_events", "cgroup_samples", "otlp_spans", "app_metrics"}

func (s *Store) closedDaysBefore(ctx context.Context, tbl string, cutoffDay time.Time) ([]string, error) {
	dayRows, err := s.db.QueryContext(
		ctx,
		fmt.Sprintf(`SELECT DISTINCT strftime(ts, '%%Y-%%m-%%d') FROM %s WHERE ts < ? ORDER BY 1`, tbl),
		cutoffDay,
	)
	if err != nil {
		return nil, err
	}
	defer dayRows.Close()

	var days []string
	for dayRows.Next() {
		var d string
		if err := dayRows.Scan(&d); err == nil && d != "" {
			days = append(days, d)
		}
	}
	if err := dayRows.Err(); err != nil {
		return nil, err
	}
	return days, nil
}

// ArchiveBefore exports closed UTC calendar days strictly before cutoff's UTC day into
// ZSTD-compressed <archiveDir>/<table>/YYYY-MM-DD.parquet files. If a day file already
// exists (e.g., late catch-up logs), hot rows are merged with the existing Parquet file
// before atomically replacing it, and archived_days + hot DELETE commit in one transaction.
func (s *Store) ArchiveBefore(ctx context.Context, archiveDir string, cutoff time.Time) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	cutoffUTC := cutoff.UTC()
	// Archive complete closed UTC days strictly before the UTC day containing cutoff.
	cutoffDay := time.Date(cutoffUTC.Year(), cutoffUTC.Month(), cutoffUTC.Day(), 0, 0, 0, 0, time.UTC)
	archived := 0

	for _, tbl := range archivableTables {
		days, err := s.closedDaysBefore(ctx, tbl, cutoffDay)
		if err != nil {
			return archived, fmt.Errorf("find closed days for %s: %w", tbl, err)
		}
		if len(days) == 0 {
			continue
		}

		tblDir := filepath.Join(archiveDir, tbl)
		if err := os.MkdirAll(tblDir, 0o750); err != nil {
			return archived, err
		}

		for _, dayStr := range days {
			dayStart, err := time.Parse("2006-01-02", dayStr)
			if err != nil {
				continue
			}
			n, err := s.archiveTableDay(ctx, tbl, tblDir, dayStr, dayStart)
			if err != nil {
				return archived, err
			}
			archived += n
		}
	}
	if archived > 0 {
		s.compactAndPruneRollupsLocked(ctx, cutoffUTC.Add(48*time.Hour))
		_, _ = s.db.ExecContext(ctx, `CHECKPOINT`)
	}
	return archived, nil
}

func (s *Store) archiveTableDay(ctx context.Context, tbl, tblDir, dayStr string, dayStart time.Time) (int, error) {
	dayEnd := dayStart.Add(24 * time.Hour)

	var count int
	if err := s.db.QueryRowContext(
		ctx,
		fmt.Sprintf(`SELECT count(*) FROM %s WHERE ts >= ? AND ts < ?`, tbl),
		dayStart, dayEnd,
	).Scan(&count); err != nil {
		return 0, err
	}
	if count == 0 {
		return 0, nil
	}

	outFile := filepath.Join(tblDir, dayStr+".parquet")
	tmpFile := outFile + ".tmp"
	if err := s.exportDayParquet(ctx, tbl, dayStr, dayStart, dayEnd, outFile, tmpFile); err != nil {
		return 0, err
	}
	if err := s.commitArchivedDay(ctx, tbl, dayStr, dayStart, dayEnd); err != nil {
		return 0, err
	}
	return count, nil
}

func (s *Store) exportDayParquet(ctx context.Context, tbl, dayStr string, dayStart, dayEnd time.Time, outFile, tmpFile string) error {
	escTmp := strings.ReplaceAll(tmpFile, "'", "''")
	startLit := dayStart.Format("2006-01-02 15:04:05")
	endLit := dayEnd.Format("2006-01-02 15:04:05")

	// Check if this day was already committed (late catch-up logs): fail closed on lookup
	// or stat errors rather than overwriting an existing Parquet file with hot-only rows.
	var alreadyRegistered int
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM archived_days WHERE tbl = ? AND day = ?`, tbl, dayStr).Scan(&alreadyRegistered); err != nil {
		return fmt.Errorf("check archived_days %s/%s: %w", tbl, dayStr, err)
	}

	var copySQL string
	if alreadyRegistered > 0 {
		if _, statErr := os.Stat(outFile); statErr != nil {
			return fmt.Errorf("existing archive %s unavailable for merge on %s/%s: %w", outFile, tbl, dayStr, statErr)
		}
		escOut := strings.ReplaceAll(outFile, "'", "''")
		copySQL = fmt.Sprintf(
			`COPY (SELECT * FROM %s WHERE ts >= TIMESTAMP '%s' AND ts < TIMESTAMP '%s' UNION ALL SELECT * FROM read_parquet('%s', union_by_name = true)) TO '%s' (FORMAT PARQUET, COMPRESSION ZSTD)`,
			tbl, startLit, endLit, escOut, escTmp,
		)
	}
	if copySQL == "" {
		copySQL = fmt.Sprintf(
			`COPY (SELECT * FROM %s WHERE ts >= TIMESTAMP '%s' AND ts < TIMESTAMP '%s') TO '%s' (FORMAT PARQUET, COMPRESSION ZSTD)`,
			tbl, startLit, endLit, escTmp,
		)
	}
	if _, err := s.db.ExecContext(ctx, copySQL); err != nil {
		_ = os.Remove(tmpFile)
		return fmt.Errorf("archive %s/%s to parquet: %w", tbl, dayStr, err)
	}
	if err := os.Rename(tmpFile, outFile); err != nil {
		_ = os.Remove(tmpFile)
		return fmt.Errorf("rename archived %s/%s parquet: %w", tbl, dayStr, err)
	}
	return nil
}

func (s *Store) commitArchivedDay(ctx context.Context, tbl, dayStr string, dayStart, dayEnd time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin archive commit tx for %s/%s: %w", tbl, dayStr, err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO archived_days (tbl, day) VALUES (?, ?)`, tbl, dayStr); err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("register archived_days %s/%s: %w", tbl, dayStr, err)
	}
	if _, err := tx.ExecContext(ctx, fmt.Sprintf(`DELETE FROM %s WHERE ts >= ? AND ts < ?`, tbl), dayStart, dayEnd); err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("trim archived %s/%s: %w", tbl, dayStr, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit archive tx %s/%s: %w", tbl, dayStr, err)
	}
	return nil
}

type expiredDay struct{ tbl, day string }

func (s *Store) listExpiredArchivedDays(ctx context.Context, cutoffDay string) ([]expiredDay, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT tbl, day FROM archived_days WHERE day < ?`, cutoffDay)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var expired []expiredDay
	for rows.Next() {
		var ed expiredDay
		if err := rows.Scan(&ed.tbl, &ed.day); err == nil {
			expired = append(expired, ed)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return expired, nil
}

// PruneArchiveBefore removes archived Parquet files and archived_days records strictly
// older than cutoff's UTC calendar day.
func (s *Store) PruneArchiveBefore(ctx context.Context, archiveDir string, cutoff time.Time) (int, error) {
	if archiveDir == "" {
		return 0, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	cutoffDay := cutoff.UTC().Format("2006-01-02")
	expired, err := s.listExpiredArchivedDays(ctx, cutoffDay)
	if err != nil {
		return 0, err
	}

	removed := 0
	for _, ed := range expired {
		p := filepath.Join(archiveDir, ed.tbl, ed.day+".parquet")
		_ = os.Remove(p)
		if _, err := s.db.ExecContext(ctx, `DELETE FROM archived_days WHERE tbl = ? AND day = ?`, ed.tbl, ed.day); err == nil {
			removed++
		}
	}
	return removed, nil
}
