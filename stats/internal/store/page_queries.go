package store

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// DeploysFilter specifies query filters for the dedicated /deploys page.
type DeploysFilter struct {
	App    string `json:"app"`
	Result string `json:"result"` // "", "ok", "failed", "warn"
	Window string `json:"window"` // "1h", "6h", "24h", "7d"
}

// DeploysPageView holds the bounded view data for GET /deploys and POST /deploys/_feed.
type DeploysPageView struct {
	GeneratedAt time.Time     `json:"generated_at"`
	WindowStart time.Time     `json:"window_start"`
	WindowEnd   time.Time     `json:"window_end"`
	KnownApps   []string      `json:"known_apps"`
	Filter      DeploysFilter `json:"filter"`
	TotalCount  int64         `json:"total_count"`
	FailedCount int64         `json:"failed_count"`
	Deploys     []DeployRow   `json:"deploys"`
}

// EventsFilter specifies query filters for the dedicated /events page.
type EventsFilter struct {
	App    string `json:"app"`
	Level  string `json:"level"`  // "", "error", "warn", "info"
	Window string `json:"window"` // "1h", "6h", "24h", "7d"
}

// EventsPageView holds the bounded view data for GET /events and POST /events/_feed.
type EventsPageView struct {
	GeneratedAt time.Time     `json:"generated_at"`
	WindowStart time.Time     `json:"window_start"`
	WindowEnd   time.Time     `json:"window_end"`
	KnownApps   []string      `json:"known_apps"`
	Filter      EventsFilter  `json:"filter"`
	Events      []AppEventRow `json:"events"`
}

// O11yFilter specifies query filters for the dedicated /o11y page.
type O11yFilter struct {
	App    string `json:"app"`
	Window string `json:"window"` // "1h", "6h", "24h", "7d"
}

// O11yPageView holds the bounded view data for GET /o11y and POST /o11y/_feed.
type O11yPageView struct {
	GeneratedAt    time.Time      `json:"generated_at"`
	WindowStart    time.Time      `json:"window_start"`
	WindowEnd      time.Time      `json:"window_end"`
	KnownApps      []string       `json:"known_apps"`
	Filter         O11yFilter     `json:"filter"`
	SpanCount      int64          `json:"span_count"`
	ErrorSpanCount int64          `json:"error_span_count"`
	MetricCount    int64          `json:"metric_count"`
	RecentSpans    []OTLPSpanRow  `json:"recent_spans"`
	LatestMetrics  []AppMetricRow `json:"latest_metrics"`
}

// NormalizeDeployResult validates the deploy result filter enum.
func NormalizeDeployResult(r string) string {
	switch strings.ToLower(strings.TrimSpace(r)) {
	case "ok", "failed", "warn":
		return strings.ToLower(strings.TrimSpace(r))
	default:
		return ""
	}
}

// NormalizeEventLevel validates the event level filter enum.
func NormalizeEventLevel(l string) string {
	switch strings.ToLower(strings.TrimSpace(l)) {
	case "error", "warn", "info":
		return strings.ToLower(strings.TrimSpace(l))
	default:
		return ""
	}
}

func (s *Store) knownAppsSnapshot() []string {
	s.cacheMu.RLock()
	defer s.cacheMu.RUnlock()
	return s.cache.sortedKnownApps()
}

// QueryDeploysPage runs a bounded query over deploys for the dedicated /deploys page.
func (s *Store) QueryDeploysPage(ctx context.Context, f DeploysFilter, now time.Time) (*DeploysPageView, error) {
	now = normalizeNow(now)
	winLabel, winDur, _ := NormalizeWindow(f.Window)
	f.Window = winLabel
	f.Result = NormalizeDeployResult(f.Result)
	since := now.Add(-winDur)

	s.mu.RLock()
	defer s.mu.RUnlock()

	src, err := s.tableSource(ctx, "deploys", since, now)
	if err != nil {
		return nil, err
	}
	where, args := buildDeploysWhere(since, now, f)

	var total, failed int64
	//nolint:gosec // G201: table source and WHERE clause are internal constants; values are bound via ?
	if err := s.db.QueryRowContext(ctx, fmt.Sprintf(`
		SELECT count(*), coalesce(sum(CASE WHEN result IN ('failed', 'error') THEN 1 ELSE 0 END), 0)
		FROM %s WHERE %s`, src, where), args...).Scan(&total, &failed); err != nil {
		return nil, fmt.Errorf("query deploys summary: %w", err)
	}

	//nolint:gosec // G201: table source and WHERE clause are internal constants; values are bound via ?
	rows, err := s.db.QueryContext(ctx, fmt.Sprintf(`
		SELECT ts, event, app, image, git_sha, strategy, slot_from, slot_to, result, error_stage, duration_ms, healthcheck_ms, drain_ms
		FROM %s WHERE %s ORDER BY ts DESC LIMIT 100`, src, where), args...)
	if err != nil {
		return nil, fmt.Errorf("query deploys page: %w", err)
	}
	defer rows.Close()

	deploys := []DeployRow{}
	for rows.Next() {
		var d DeployRow
		if err := rows.Scan(
			&d.Timestamp, &d.Event, &d.App, &d.Image, &d.GitSHA, &d.Strategy,
			&d.SlotFrom, &d.SlotTo, &d.Result, &d.ErrorStage,
			&d.DurationMS, &d.HealthcheckMS, &d.DrainMS,
		); err != nil {
			return nil, fmt.Errorf("scan deploy page row: %w", err)
		}
		deploys = append(deploys, d)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate deploys page: %w", err)
	}

	return &DeploysPageView{
		GeneratedAt: now,
		WindowStart: since,
		WindowEnd:   now,
		KnownApps:   s.knownAppsSnapshot(),
		Filter:      f,
		TotalCount:  total,
		FailedCount: failed,
		Deploys:     deploys,
	}, nil
}

func buildDeploysWhere(since, now time.Time, f DeploysFilter) (string, []any) {
	where := `ts >= ? AND ts <= ?`
	args := []any{since, now}
	if f.App != "" {
		where += ` AND app = ?`
		args = append(args, f.App)
	}
	switch f.Result {
	case "ok":
		where += ` AND result IN ('ok', '')`
	case "failed":
		where += ` AND result IN ('failed', 'error')`
	case "warn":
		where += ` AND result NOT IN ('ok', '', 'failed', 'error')`
	}
	return where, args
}

// QueryEventsPage runs a bounded query over app_events for the dedicated /events page.
func (s *Store) QueryEventsPage(ctx context.Context, f EventsFilter, now time.Time) (*EventsPageView, error) {
	now = normalizeNow(now)
	winLabel, winDur, _ := NormalizeWindow(f.Window)
	f.Window = winLabel
	f.Level = NormalizeEventLevel(f.Level)
	since := now.Add(-winDur)

	s.mu.RLock()
	defer s.mu.RUnlock()

	src, err := s.tableSource(ctx, "app_events", since, now)
	if err != nil {
		return nil, err
	}
	where := `ts >= ? AND ts <= ?`
	args := []any{since, now}
	if f.App != "" {
		where += ` AND app = ?`
		args = append(args, f.App)
	}
	if f.Level != "" {
		where += ` AND lower(level) = ?`
		args = append(args, f.Level)
	}

	//nolint:gosec // G201: table source and WHERE clause are internal constants; values are bound via ?
	rows, err := s.db.QueryContext(ctx, fmt.Sprintf(`
		SELECT ts, app, role, stream, event, level, message, attrs
		FROM %s WHERE %s ORDER BY ts DESC LIMIT 100`, src, where), args...)
	if err != nil {
		return nil, fmt.Errorf("query events page: %w", err)
	}
	defer rows.Close()

	events := []AppEventRow{}
	for rows.Next() {
		var ev AppEventRow
		if err := rows.Scan(&ev.Timestamp, &ev.App, &ev.Role, &ev.Stream, &ev.Event, &ev.Level, &ev.Message, &ev.Attrs); err != nil {
			return nil, fmt.Errorf("scan event page row: %w", err)
		}
		events = append(events, ev)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate events page: %w", err)
	}

	return &EventsPageView{
		GeneratedAt: now,
		WindowStart: since,
		WindowEnd:   now,
		KnownApps:   s.knownAppsSnapshot(),
		Filter:      f,
		Events:      events,
	}, nil
}

// QueryO11yPage runs bounded queries over otlp_spans and app_metrics for the dedicated /o11y page.
func (s *Store) QueryO11yPage(ctx context.Context, f O11yFilter, now time.Time) (*O11yPageView, error) {
	now = normalizeNow(now)
	winLabel, winDur, _ := NormalizeWindow(f.Window)
	f.Window = winLabel
	since := now.Add(-winDur)

	s.mu.RLock()
	defer s.mu.RUnlock()

	where := `ts >= ? AND ts <= ?`
	args := []any{since, now}
	if f.App != "" {
		where += ` AND app = ?`
		args = append(args, f.App)
	}

	spanCount, errSpanCount, spans, err := s.queryO11ySpansLocked(ctx, since, now, where, args)
	if err != nil {
		return nil, err
	}
	metricCount, metrics, err := s.queryO11yMetricsLocked(ctx, since, now, where, args)
	if err != nil {
		return nil, err
	}

	return &O11yPageView{
		GeneratedAt:    now,
		WindowStart:    since,
		WindowEnd:      now,
		KnownApps:      s.knownAppsSnapshot(),
		Filter:         f,
		SpanCount:      spanCount,
		ErrorSpanCount: errSpanCount,
		MetricCount:    metricCount,
		RecentSpans:    spans,
		LatestMetrics:  metrics,
	}, nil
}

func (s *Store) queryO11ySpansLocked(ctx context.Context, since, now time.Time, where string, args []any) (int64, int64, []OTLPSpanRow, error) {
	src, err := s.tableSource(ctx, "otlp_spans", since, now)
	if err != nil {
		return 0, 0, nil, err
	}
	var total, errCnt int64
	//nolint:gosec // G201: table source and WHERE clause are internal constants; values are bound via ?
	if err := s.db.QueryRowContext(ctx, fmt.Sprintf(`
		SELECT count(*), coalesce(sum(CASE WHEN status_code = 2 THEN 1 ELSE 0 END), 0)
		FROM %s WHERE %s`, src, where), args...).Scan(&total, &errCnt); err != nil {
		return 0, 0, nil, fmt.Errorf("query otlp_spans summary: %w", err)
	}
	//nolint:gosec // G201: table source and WHERE clause are internal constants; values are bound via ?
	rows, err := s.db.QueryContext(ctx, fmt.Sprintf(`
		SELECT ts, app, trace_id, span_id, name, duration_ms, status_code
		FROM %s WHERE %s ORDER BY ts DESC LIMIT 50`, src, where), args...)
	if err != nil {
		return 0, 0, nil, fmt.Errorf("query otlp_spans page: %w", err)
	}
	defer rows.Close()

	spans := []OTLPSpanRow{}
	for rows.Next() {
		var sp OTLPSpanRow
		if err := rows.Scan(&sp.Timestamp, &sp.App, &sp.TraceID, &sp.SpanID, &sp.Name, &sp.DurationMS, &sp.StatusCode); err != nil {
			return 0, 0, nil, fmt.Errorf("scan otlp_span: %w", err)
		}
		spans = append(spans, sp)
	}
	return total, errCnt, spans, rows.Err()
}

func (s *Store) queryO11yMetricsLocked(ctx context.Context, since, now time.Time, where string, args []any) (int64, []AppMetricRow, error) {
	src, err := s.tableSource(ctx, "app_metrics", since, now)
	if err != nil {
		return 0, nil, err
	}
	var total int64
	//nolint:gosec // G201: table source and WHERE clause are internal constants; values are bound via ?
	if err := s.db.QueryRowContext(ctx, fmt.Sprintf(`SELECT count(*) FROM %s WHERE %s`, src, where), args...).Scan(&total); err != nil {
		return 0, nil, fmt.Errorf("query app_metrics summary: %w", err)
	}
	//nolint:gosec // G201: table source and WHERE clause are internal constants; values are bound via ?
	rows, err := s.db.QueryContext(ctx, fmt.Sprintf(`
		SELECT max(ts), app, name, labels, arg_max(value, ts), arg_max(source, ts)
		FROM %s WHERE %s
		GROUP BY app, name, labels
		ORDER BY max(ts) DESC LIMIT 50`, src, where), args...)
	if err != nil {
		return 0, nil, fmt.Errorf("query app_metrics page: %w", err)
	}
	defer rows.Close()

	metrics := []AppMetricRow{}
	for rows.Next() {
		var m AppMetricRow
		if err := rows.Scan(&m.Timestamp, &m.App, &m.Name, &m.Labels, &m.Value, &m.Source); err != nil {
			return 0, nil, fmt.Errorf("scan app_metric: %w", err)
		}
		metrics = append(metrics, m)
	}
	return total, metrics, rows.Err()
}

func normalizeNow(now time.Time) time.Time {
	if now.IsZero() {
		return time.Now().UTC()
	}
	return now.UTC()
}
