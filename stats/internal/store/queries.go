package store

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"time"
)

// Filter specifies dashboard query filters controlled by server-side session state.
type Filter struct {
	App      string `json:"app"`
	Window   string `json:"window"` // "1h", "6h", "24h", "7d"
	HideBots bool   `json:"hideBots"`
}

// NormalizeWindow returns the validated window label, duration, and chart bucket step.
func NormalizeWindow(w string) (label string, dur, step time.Duration) {
	switch w {
	case "1h":
		return "1h", time.Hour, 2 * time.Minute
	case "6h":
		return "6h", 6 * time.Hour, 10 * time.Minute
	case "7d":
		return "7d", 7 * 24 * time.Hour, 4 * time.Hour
	default:
		return "24h", 24 * time.Hour, 30 * time.Minute
	}
}

// Summary holds top-level KPI metrics for the selected window and filter.
type Summary struct {
	TotalRequests  int64   `json:"total_requests"`
	UniqueVisitors int64   `json:"unique_visitors"`
	Error5xx       int64   `json:"error_5xx"`
	ErrorRatePct   float64 `json:"error_rate_pct"`
	BotPct         float64 `json:"bot_pct"`
	P50MS          float64 `json:"p50_ms"`
	P95MS          float64 `json:"p95_ms"`
	P99MS          float64 `json:"p99_ms"`
	DeployCount    int64   `json:"deploy_count"`
	OTLPSpans      int64   `json:"otlp_spans,omitzero"`
	AppMetrics     int64   `json:"app_metrics,omitzero"`
}

// TimeBucket represents one time slice for SVG charts.
type TimeBucket struct {
	Timestamp time.Time `json:"ts"`
	Requests  int64     `json:"requests"`
	Error5xx  int64     `json:"error_5xx"`
	P95MS     float64   `json:"p95_ms"`
}

// maxDeployMarkerBuckets bounds the number of clustered deploy markers returned for
// time-series charts so high-churn periods (e.g. soak runs with thousands of deploys)
// never bloat the SVG DOM or JSON API while preserving the exact Summary.DeployCount.
const maxDeployMarkerBuckets = 60

// DeployMarker represents a deploy (or time-bucketed cluster of deploys) vertical
// annotation on the time-series charts.
type DeployMarker struct {
	Timestamp   time.Time `json:"ts"`
	App         string    `json:"app"`
	GitSHA      string    `json:"git_sha"`
	SlotFrom    string    `json:"slot_from"`
	SlotTo      string    `json:"slot_to"`
	Result      string    `json:"result"`
	Count       int64     `json:"count,omitzero"`
	FailedCount int64     `json:"failed_count,omitzero"`
	WarnCount   int64     `json:"warn_count,omitzero"`
}

// AppSummary aggregates per-app traffic, latency, active slot, and cgroup resources.
type AppSummary struct {
	App          string  `json:"app"`
	Requests     int64   `json:"requests"`
	Error5xx     int64   `json:"error_5xx"`
	ErrorRatePct float64 `json:"error_rate_pct"`
	P95MS        float64 `json:"p95_ms"`
	ActiveSlot   string  `json:"active_slot"`
	MemoryMB     float64 `json:"memory_mb"`
	OOMKills     int64   `json:"oom_kills"`
}

// PathStat summarizes top paths.
type PathStat struct {
	App      string  `json:"app"`
	Path     string  `json:"path"`
	Requests int64   `json:"requests"`
	Error5xx int64   `json:"error_5xx"`
	P95MS    float64 `json:"p95_ms"`
}

// DashboardView is the complete immediate-mode server view rendered by templ & Datastar Fat Morph.
type DashboardView struct {
	GeneratedAt   time.Time      `json:"generated_at"`
	WindowStart   time.Time      `json:"window_start"`
	WindowEnd     time.Time      `json:"window_end"`
	Filter        Filter         `json:"filter"`
	KnownApps     []string       `json:"known_apps"`
	Summary       Summary        `json:"summary"`
	Buckets       []TimeBucket   `json:"buckets"`
	DeployMarkers []DeployMarker `json:"deploy_markers"`
	AppStats      []AppSummary   `json:"app_stats"`
	TopPaths      []PathStat     `json:"top_paths"`
	RecentDeploys []DeployRow    `json:"recent_deploys"`
	RecentEvents  []AppEventRow  `json:"recent_events"`
}

// QueryDashboard executes all analytical queries for the dashboard under a single read lock.
func (s *Store) QueryDashboard(ctx context.Context, f Filter, now time.Time) (*DashboardView, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	winLabel, winDur, step := NormalizeWindow(f.Window)
	f.Window = winLabel
	since := now.Add(-winDur)

	// Prune Parquet inputs to the requested [since, now] range (0 Parquet files for live 1h/24h windows).
	httpSrc, err := s.tableSource(ctx, "http_requests", since, now)
	if err != nil {
		return nil, err
	}
	deploysSrc, err := s.tableSource(ctx, "deploys", since, now)
	if err != nil {
		return nil, err
	}
	allDeploysSrc, err := s.tableSource(ctx, "deploys", time.Time{}, time.Time{})
	if err != nil {
		return nil, err
	}
	eventsSrc, err := s.tableSource(ctx, "app_events", since, now)
	if err != nil {
		return nil, err
	}
	cgroupSrc, err := s.tableSource(ctx, "cgroup_samples", since, now)
	if err != nil {
		return nil, err
	}

	knownApps, err := s.queryKnownApps(ctx, httpSrc, allDeploysSrc, eventsSrc, cgroupSrc)
	if err != nil {
		return nil, err
	}

	unfilteredWhere := `ts >= ? AND ts <= ?`
	unfilteredArgs := []any{since, now}
	if f.App != "" {
		unfilteredWhere += ` AND app = ?`
		unfilteredArgs = append(unfilteredArgs, f.App)
	}
	httpWhere := unfilteredWhere
	httpArgs := slices.Clone(unfilteredArgs)
	if f.HideBots {
		//nolint:gosec // G101: SQL filter clause, not credentials
		httpWhere += ` AND ua_class != 'bot'`
	}

	summary, err := s.querySummaryKPIs(ctx, httpSrc, httpWhere, httpArgs, unfilteredWhere, unfilteredArgs)
	if err != nil {
		return nil, err
	}
	buckets, err := s.queryTimeBuckets(ctx, httpSrc, httpWhere, httpArgs, since, now, step)
	if err != nil {
		return nil, err
	}
	deployMarkers, totalDeploys, err := s.queryDeployMarkers(ctx, deploysSrc, since, now, winDur, f.App)
	if err != nil {
		return nil, err
	}
	summary.DeployCount = totalDeploys
	if spansSrc, err := s.tableSource(ctx, "otlp_spans", since, now); err == nil {
		_ = s.db.QueryRowContext(ctx, fmt.Sprintf(`SELECT count(*) FROM %s WHERE %s`, spansSrc, unfilteredWhere), unfilteredArgs...).Scan(&summary.OTLPSpans)
	}
	if metricsSrc, err := s.tableSource(ctx, "app_metrics", since, now); err == nil {
		_ = s.db.QueryRowContext(ctx, fmt.Sprintf(`SELECT count(*) FROM %s WHERE %s`, metricsSrc, unfilteredWhere), unfilteredArgs...).Scan(&summary.AppMetrics)
	}

	appStats, err := s.queryAppStats(ctx, knownApps, f.App, httpSrc, httpWhere, httpArgs, cgroupSrc, since, now)
	if err != nil {
		return nil, err
	}
	topPaths, err := s.queryTopPaths(ctx, httpSrc, httpWhere, httpArgs)
	if err != nil {
		return nil, err
	}
	recentDeploys, err := s.queryRecentDeploys(ctx, allDeploysSrc, f.App)
	if err != nil {
		return nil, err
	}
	recentEvents, err := s.queryRecentEvents(ctx, eventsSrc, since, now, f.App)
	if err != nil {
		return nil, err
	}

	return &DashboardView{
		GeneratedAt:   now,
		WindowStart:   since,
		WindowEnd:     now,
		Filter:        f,
		KnownApps:     knownApps,
		Summary:       summary,
		Buckets:       buckets,
		DeployMarkers: deployMarkers,
		AppStats:      appStats,
		TopPaths:      topPaths,
		RecentDeploys: recentDeploys,
		RecentEvents:  recentEvents,
	}, nil
}

func (s *Store) queryKnownApps(ctx context.Context, httpSrc, allDeploysSrc, eventsSrc, cgroupSrc string) ([]string, error) {
	appRows, err := s.db.QueryContext(ctx, fmt.Sprintf(`
		SELECT DISTINCT app FROM (
			SELECT app FROM %s
			UNION ALL SELECT app FROM %s
			UNION ALL SELECT app FROM %s
			UNION ALL SELECT app FROM %s
		) WHERE app != '' ORDER BY app`, httpSrc, allDeploysSrc, eventsSrc, cgroupSrc))
	if err != nil {
		return nil, fmt.Errorf("query known apps: %w", err)
	}
	defer appRows.Close()
	apps := []string{}
	for appRows.Next() {
		var a string
		if err := appRows.Scan(&a); err == nil {
			apps = append(apps, a)
		}
	}
	if err := appRows.Err(); err != nil {
		return nil, fmt.Errorf("scan known apps: %w", err)
	}
	return apps, nil
}

func (s *Store) querySummaryKPIs(ctx context.Context, httpSrc, httpWhere string, httpArgs []any, unfilteredWhere string, unfilteredArgs []any) (Summary, error) {
	var total, visitors, err5xx int64
	var p50, p95, p99 float64
	//nolint:gosec // G201: table source and WHERE clause are internal constants; values are bound via ?
	sumQ := fmt.Sprintf(`
		SELECT
			count(*),
			count(DISTINCT NULLIF(visitor_hash, '')),
			coalesce(sum(CASE WHEN status >= 500 THEN 1 ELSE 0 END), 0),
			coalesce(quantile_cont(duration_ms, 0.50), 0),
			coalesce(quantile_cont(duration_ms, 0.95), 0),
			coalesce(quantile_cont(duration_ms, 0.99), 0)
		FROM %s WHERE %s`, httpSrc, httpWhere)
	if err := s.db.QueryRowContext(ctx, sumQ, httpArgs...).Scan(&total, &visitors, &err5xx, &p50, &p95, &p99); err != nil {
		return Summary{}, fmt.Errorf("query summary: %w", err)
	}
	var allReqs, botReqs int64
	//nolint:gosec // G201: table source and WHERE clause are internal constants; values are bound via ?
	botQ := fmt.Sprintf(`
		SELECT count(*), coalesce(sum(CASE WHEN ua_class = 'bot' THEN 1 ELSE 0 END), 0)
		FROM %s WHERE %s`, httpSrc, unfilteredWhere)
	if err := s.db.QueryRowContext(ctx, botQ, unfilteredArgs...).Scan(&allReqs, &botReqs); err != nil {
		return Summary{}, fmt.Errorf("query bot share: %w", err)
	}
	sum := Summary{
		TotalRequests:  total,
		UniqueVisitors: visitors,
		Error5xx:       err5xx,
		P50MS:          p50,
		P95MS:          p95,
		P99MS:          p99,
	}
	if total > 0 {
		sum.ErrorRatePct = float64(err5xx) * 100 / float64(total)
	}
	if allReqs > 0 {
		sum.BotPct = float64(botReqs) * 100 / float64(allReqs)
	}
	return sum, nil
}

func (s *Store) queryTimeBuckets(ctx context.Context, httpSrc, httpWhere string, httpArgs []any, since, now time.Time, step time.Duration) ([]TimeBucket, error) {
	stepSecs := int64(step.Seconds())
	//nolint:gosec // G201: table source, bucket step, and WHERE clause are internal; values are bound via ?
	bucketQ := fmt.Sprintf(`
		SELECT
			to_timestamp(floor(epoch(ts) / %d) * %d)::TIMESTAMP AS b,
			count(*),
			coalesce(sum(CASE WHEN status >= 500 THEN 1 ELSE 0 END), 0),
			coalesce(quantile_cont(duration_ms, 0.95), 0)
		FROM %s
		WHERE %s
		GROUP BY 1 ORDER BY 1`, stepSecs, stepSecs, httpSrc, httpWhere)
	bRows, err := s.db.QueryContext(ctx, bucketQ, httpArgs...)
	if err != nil {
		return nil, fmt.Errorf("query buckets: %w", err)
	}
	defer bRows.Close()
	byEpoch := map[int64]TimeBucket{}
	for bRows.Next() {
		var tb TimeBucket
		if err := bRows.Scan(&tb.Timestamp, &tb.Requests, &tb.Error5xx, &tb.P95MS); err == nil {
			key := (tb.Timestamp.UTC().Unix() / stepSecs) * stepSecs
			tb.Timestamp = time.Unix(key, 0).UTC()
			byEpoch[key] = tb
		}
	}
	if err := bRows.Err(); err != nil {
		return nil, fmt.Errorf("scan buckets: %w", err)
	}

	buckets := []TimeBucket{}
	startBucket := (since.Unix() / stepSecs) * stepSecs
	endBucket := (now.Unix() / stepSecs) * stepSecs
	for tSec := startBucket; tSec <= endBucket; tSec += stepSecs {
		if tb, ok := byEpoch[tSec]; ok {
			buckets = append(buckets, tb)
		} else {
			buckets = append(buckets, TimeBucket{Timestamp: time.Unix(tSec, 0).UTC()})
		}
	}
	return buckets, nil
}

func (s *Store) queryDeployMarkers(ctx context.Context, deploysSrc string, since, now time.Time, winDur time.Duration, appFilter string) ([]DeployMarker, int64, error) {
	//nolint:gosec // G101: SQL filter clause, not credentials
	depWhere := `ts >= ? AND ts <= ?`
	depArgs := []any{since, now}
	if appFilter != "" {
		//nolint:gosec // G101: SQL filter clause, not credentials
		depWhere += ` AND app = ?`
		depArgs = append(depArgs, appFilter)
	}
	markerStepSecs := max(int64(winDur.Seconds())/maxDeployMarkerBuckets, 1)
	dRows, err := s.db.QueryContext(ctx, fmt.Sprintf(`
		SELECT
			max(ts) AS latest_ts,
			count(*) AS cnt,
			coalesce(sum(CASE WHEN result IN ('failed', 'error') THEN 1 ELSE 0 END), 0) AS failed_cnt,
			coalesce(sum(CASE WHEN result NOT IN ('ok', '', 'failed', 'error') THEN 1 ELSE 0 END), 0) AS warn_cnt,
			arg_max(app, ts),
			arg_max(git_sha, ts),
			arg_max(slot_from, ts),
			arg_max(slot_to, ts),
			arg_max(result, ts)
		FROM %s WHERE %s
		GROUP BY floor(epoch(ts) / %d)
		ORDER BY 1 ASC`, deploysSrc, depWhere, markerStepSecs), depArgs...)
	if err != nil {
		return nil, 0, fmt.Errorf("query deploy markers: %w", err)
	}
	defer dRows.Close()
	markers := []DeployMarker{}
	var totalDeploys int64
	for dRows.Next() {
		var dm DeployMarker
		if err := dRows.Scan(
			&dm.Timestamp, &dm.Count, &dm.FailedCount, &dm.WarnCount,
			&dm.App, &dm.GitSHA, &dm.SlotFrom, &dm.SlotTo, &dm.Result,
		); err == nil {
			totalDeploys += dm.Count
			if dm.Count > 1 {
				switch {
				case dm.FailedCount > 0:
					dm.Result = "failed"
				case dm.WarnCount > 0:
					dm.Result = "warn"
				default:
					dm.Result = "ok"
				}
			}
			markers = append(markers, dm)
		}
	}
	if err := dRows.Err(); err != nil {
		return nil, 0, fmt.Errorf("scan deploy markers: %w", err)
	}
	return markers, totalDeploys, nil
}

func (s *Store) queryAppStats(ctx context.Context, knownApps []string, appFilter, httpSrc, httpWhere string, httpArgs []any, cgroupSrc string, since, now time.Time) ([]AppSummary, error) {
	appMap := map[string]*AppSummary{}
	for _, a := range knownApps {
		if appFilter != "" && a != appFilter {
			continue
		}
		appMap[a] = &AppSummary{App: a}
	}
	if err := s.populateAppHTTPStats(ctx, appMap, httpSrc, httpWhere, httpArgs); err != nil {
		return nil, err
	}
	if err := s.populateAppCgroupStats(ctx, appMap, cgroupSrc, since, now); err != nil {
		return nil, err
	}
	stats := make([]AppSummary, 0, len(appMap))
	for _, as := range appMap {
		stats = append(stats, *as)
	}
	slices.SortFunc(stats, func(a, b AppSummary) int {
		if c := cmp.Compare(b.Requests, a.Requests); c != 0 {
			return c
		}
		return cmp.Compare(a.App, b.App)
	})
	return stats, nil
}

func (s *Store) populateAppHTTPStats(ctx context.Context, appMap map[string]*AppSummary, httpSrc, httpWhere string, httpArgs []any) error {
	aRows, err := s.db.QueryContext(ctx, fmt.Sprintf(`
		SELECT app,
			count(*),
			coalesce(sum(CASE WHEN status >= 500 THEN 1 ELSE 0 END), 0),
			coalesce(quantile_cont(duration_ms, 0.95), 0),
			arg_max(slot, ts)
		FROM %s WHERE %s GROUP BY app`, httpSrc, httpWhere), httpArgs...)
	if err != nil {
		return fmt.Errorf("query per-app http: %w", err)
	}
	defer aRows.Close()
	for aRows.Next() {
		var appName, slot string
		var reqs, errs int64
		var ap95 float64
		if err := aRows.Scan(&appName, &reqs, &errs, &ap95, &slot); err == nil {
			as, ok := appMap[appName]
			if !ok {
				as = &AppSummary{App: appName}
				appMap[appName] = as
			}
			as.Requests = reqs
			as.Error5xx = errs
			if reqs > 0 {
				as.ErrorRatePct = float64(errs) * 100 / float64(reqs)
			}
			as.P95MS = ap95
			as.ActiveSlot = slot
		}
	}
	if err := aRows.Err(); err != nil {
		return fmt.Errorf("scan per-app http: %w", err)
	}
	return nil
}

func (s *Store) populateAppCgroupStats(ctx context.Context, appMap map[string]*AppSummary, cgroupSrc string, since, now time.Time) error {
	// Live RAM gauge: sum memory_bytes ONLY across services seen in each app's most recent
	// cgroup poll snapshot (within 60s of the app's latest sample) so stopped blue/green slots
	// never double-count RAM across the query window. OOM kills still report the window max.
	cgRows, err := s.db.QueryContext(ctx, fmt.Sprintf(`
		WITH scoped AS (
			SELECT app, service, ts, memory_bytes, oom_kills
			FROM %s
			WHERE ts >= ? AND ts <= ?
		),
		app_latest AS (
			SELECT app, max(ts) AS max_ts FROM scoped GROUP BY app
		),
		live_ram AS (
			SELECT s.app, coalesce(sum(s.latest_mem), 0) AS mem_bytes
			FROM (
				SELECT sc.app, sc.service, arg_max(sc.memory_bytes, sc.ts) AS latest_mem
				FROM scoped sc
				JOIN app_latest al ON sc.app = al.app
				WHERE sc.ts >= al.max_ts - INTERVAL '60 seconds'
				GROUP BY sc.app, sc.service
			) s
			GROUP BY s.app
		),
		win_oom AS (
			SELECT app, coalesce(sum(svc_oom), 0) AS total_oom
			FROM (
				SELECT app, service, max(oom_kills) AS svc_oom
				FROM scoped
				GROUP BY app, service
			)
			GROUP BY app
		)
		SELECT o.app, coalesce(r.mem_bytes, 0), o.total_oom
		FROM win_oom o
		LEFT JOIN live_ram r ON o.app = r.app`, cgroupSrc), since, now)
	if err != nil {
		return fmt.Errorf("query cgroup stats: %w", err)
	}
	defer cgRows.Close()
	for cgRows.Next() {
		var appName string
		var memBytes, ooms int64
		if err := cgRows.Scan(&appName, &memBytes, &ooms); err == nil {
			if as, ok := appMap[appName]; ok {
				as.MemoryMB = float64(memBytes) / (1024 * 1024)
				as.OOMKills = ooms
			}
		}
	}
	if err := cgRows.Err(); err != nil {
		return fmt.Errorf("scan cgroup stats: %w", err)
	}
	return nil
}

func (s *Store) queryTopPaths(ctx context.Context, httpSrc, httpWhere string, httpArgs []any) ([]PathStat, error) {
	pRows, err := s.db.QueryContext(ctx, fmt.Sprintf(`
		SELECT app, path, count(*),
			coalesce(sum(CASE WHEN status >= 500 THEN 1 ELSE 0 END), 0),
			coalesce(quantile_cont(duration_ms, 0.95), 0)
		FROM %s WHERE %s
		GROUP BY app, path
		ORDER BY count(*) DESC
		LIMIT 10`, httpSrc, httpWhere), httpArgs...)
	if err != nil {
		return nil, fmt.Errorf("query top paths: %w", err)
	}
	defer pRows.Close()
	paths := []PathStat{}
	for pRows.Next() {
		var ps PathStat
		if err := pRows.Scan(&ps.App, &ps.Path, &ps.Requests, &ps.Error5xx, &ps.P95MS); err == nil {
			paths = append(paths, ps)
		}
	}
	if err := pRows.Err(); err != nil {
		return nil, fmt.Errorf("scan top paths: %w", err)
	}
	return paths, nil
}

func (s *Store) queryRecentDeploys(ctx context.Context, allDeploysSrc, appFilter string) ([]DeployRow, error) {
	rdWhere := `1=1`
	rdArgs := []any{}
	if appFilter != "" {
		rdWhere = `app = ?`
		rdArgs = append(rdArgs, appFilter)
	}
	rdRows, err := s.db.QueryContext(ctx, fmt.Sprintf(`
		SELECT ts, event, app, image, git_sha, strategy, slot_from, slot_to, result, error_stage, duration_ms, healthcheck_ms, drain_ms
		FROM %s WHERE %s ORDER BY ts DESC LIMIT 12`, allDeploysSrc, rdWhere), rdArgs...)
	if err != nil {
		return nil, fmt.Errorf("query recent deploys: %w", err)
	}
	defer rdRows.Close()
	deploys := []DeployRow{}
	for rdRows.Next() {
		var dr DeployRow
		if err := rdRows.Scan(
			&dr.Timestamp, &dr.Event, &dr.App, &dr.Image, &dr.GitSHA, &dr.Strategy,
			&dr.SlotFrom, &dr.SlotTo, &dr.Result, &dr.ErrorStage,
			&dr.DurationMS, &dr.HealthcheckMS, &dr.DrainMS,
		); err == nil {
			deploys = append(deploys, dr)
		}
	}
	if err := rdRows.Err(); err != nil {
		return nil, fmt.Errorf("scan recent deploys: %w", err)
	}
	return deploys, nil
}

func (s *Store) queryRecentEvents(ctx context.Context, eventsSrc string, since, now time.Time, appFilter string) ([]AppEventRow, error) {
	evWhere := `ts >= ? AND ts <= ?`
	evArgs := []any{since, now}
	if appFilter != "" {
		evWhere += ` AND app = ?`
		evArgs = append(evArgs, appFilter)
	}
	evRows, err := s.db.QueryContext(ctx, fmt.Sprintf(`
		SELECT ts, app, role, stream, event, level, message, attrs
		FROM %s WHERE %s ORDER BY ts DESC LIMIT 20`, eventsSrc, evWhere), evArgs...)
	if err != nil {
		return nil, fmt.Errorf("query recent events: %w", err)
	}
	defer evRows.Close()
	events := []AppEventRow{}
	for evRows.Next() {
		var er AppEventRow
		if err := evRows.Scan(&er.Timestamp, &er.App, &er.Role, &er.Stream, &er.Event, &er.Level, &er.Message, &er.Attrs); err == nil {
			events = append(events, er)
		}
	}
	if err := evRows.Err(); err != nil {
		return nil, fmt.Errorf("scan recent events: %w", err)
	}
	return events, nil
}
