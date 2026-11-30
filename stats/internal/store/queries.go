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

	view := &DashboardView{
		GeneratedAt:   now,
		WindowStart:   since,
		WindowEnd:     now,
		Filter:        f,
		KnownApps:     []string{},
		Buckets:       []TimeBucket{},
		DeployMarkers: []DeployMarker{},
		AppStats:      []AppSummary{},
		TopPaths:      []PathStat{},
		RecentDeploys: []DeployRow{},
		RecentEvents:  []AppEventRow{},
	}

	// Prune Parquet inputs to the requested [since, now] range (0 Parquet files for live 1h/24h windows).
	httpSrc := s.tableSource(ctx, "http_requests", since, now)
	deploysSrc := s.tableSource(ctx, "deploys", since, now)
	allDeploysSrc := s.tableSource(ctx, "deploys", time.Time{}, time.Time{})
	eventsSrc := s.tableSource(ctx, "app_events", since, now)
	cgroupSrc := s.tableSource(ctx, "cgroup_samples", since, now)

	// 1. Known apps across all active sources.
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
	for appRows.Next() {
		var a string
		if err := appRows.Scan(&a); err == nil {
			view.KnownApps = append(view.KnownApps, a)
		}
	}
	if err := appRows.Err(); err != nil {
		return nil, fmt.Errorf("scan known apps: %w", err)
	}

	// Build reusable WHERE clause for http_requests bounded strictly to [since, now].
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

	// 2. Summary KPIs (visitor_hash ignores empty strings; BotPct reflects the unfiltered window).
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
		return nil, fmt.Errorf("query summary: %w", err)
	}
	var allReqs, botReqs int64
	//nolint:gosec // G201: table source and WHERE clause are internal constants; values are bound via ?
	botQ := fmt.Sprintf(`
		SELECT count(*), coalesce(sum(CASE WHEN ua_class = 'bot' THEN 1 ELSE 0 END), 0)
		FROM %s WHERE %s`, httpSrc, unfilteredWhere)
	if err := s.db.QueryRowContext(ctx, botQ, unfilteredArgs...).Scan(&allReqs, &botReqs); err != nil {
		return nil, fmt.Errorf("query bot share: %w", err)
	}
	view.Summary = Summary{
		TotalRequests:  total,
		UniqueVisitors: visitors,
		Error5xx:       err5xx,
		P50MS:          p50,
		P95MS:          p95,
		P99MS:          p99,
	}
	if total > 0 {
		view.Summary.ErrorRatePct = float64(err5xx) * 100 / float64(total)
	}
	if allReqs > 0 {
		view.Summary.BotPct = float64(botReqs) * 100 / float64(allReqs)
	}

	// 3. Time-bucketed traffic & latency series (filled to complete grid for smooth SVG rendering).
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

	startBucket := (since.Unix() / stepSecs) * stepSecs
	endBucket := (now.Unix() / stepSecs) * stepSecs
	for tSec := startBucket; tSec <= endBucket; tSec += stepSecs {
		if tb, ok := byEpoch[tSec]; ok {
			view.Buckets = append(view.Buckets, tb)
		} else {
			view.Buckets = append(view.Buckets, TimeBucket{Timestamp: time.Unix(tSec, 0).UTC()})
		}
	}

	// 4. Deploy count & bucketed chart markers in window (bounded to <= ~61 markers).
	//nolint:gosec // G101: SQL filter clause, not credentials
	depWhere := `ts >= ? AND ts <= ?`
	depArgs := []any{since, now}
	if f.App != "" {
		//nolint:gosec // G101: SQL filter clause, not credentials
		depWhere += ` AND app = ?`
		depArgs = append(depArgs, f.App)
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
		return nil, fmt.Errorf("query deploy markers: %w", err)
	}
	defer dRows.Close()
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
			view.DeployMarkers = append(view.DeployMarkers, dm)
		}
	}
	if err := dRows.Err(); err != nil {
		return nil, fmt.Errorf("scan deploy markers: %w", err)
	}
	view.Summary.DeployCount = totalDeploys

	// 5. Per-app fleet stats (HTTP + latest cgroup snapshot RAM + windowed OOM kills).
	appMap := map[string]*AppSummary{}
	for _, a := range view.KnownApps {
		if f.App != "" && a != f.App {
			continue
		}
		appMap[a] = &AppSummary{App: a}
	}
	aRows, err := s.db.QueryContext(ctx, fmt.Sprintf(`
		SELECT app,
			count(*),
			coalesce(sum(CASE WHEN status >= 500 THEN 1 ELSE 0 END), 0),
			coalesce(quantile_cont(duration_ms, 0.95), 0),
			arg_max(slot, ts)
		FROM %s WHERE %s GROUP BY app`, httpSrc, httpWhere), httpArgs...)
	if err != nil {
		return nil, fmt.Errorf("query per-app http: %w", err)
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
		return nil, fmt.Errorf("scan per-app http: %w", err)
	}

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
		return nil, fmt.Errorf("query cgroup stats: %w", err)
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
		return nil, fmt.Errorf("scan cgroup stats: %w", err)
	}

	for _, as := range appMap {
		view.AppStats = append(view.AppStats, *as)
	}
	slices.SortFunc(view.AppStats, func(a, b AppSummary) int {
		if c := cmp.Compare(b.Requests, a.Requests); c != 0 {
			return c
		}
		return cmp.Compare(a.App, b.App)
	})

	// 6. Top paths.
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
	for pRows.Next() {
		var ps PathStat
		if err := pRows.Scan(&ps.App, &ps.Path, &ps.Requests, &ps.Error5xx, &ps.P95MS); err == nil {
			view.TopPaths = append(view.TopPaths, ps)
		}
	}
	if err := pRows.Err(); err != nil {
		return nil, fmt.Errorf("scan top paths: %w", err)
	}

	// 7. Recent deploys.
	rdWhere := `1=1`
	rdArgs := []any{}
	if f.App != "" {
		rdWhere = `app = ?`
		rdArgs = append(rdArgs, f.App)
	}
	rdRows, err := s.db.QueryContext(ctx, fmt.Sprintf(`
		SELECT ts, event, app, image, git_sha, strategy, slot_from, slot_to, result, error_stage, duration_ms, healthcheck_ms, drain_ms
		FROM %s WHERE %s ORDER BY ts DESC LIMIT 12`, allDeploysSrc, rdWhere), rdArgs...)
	if err != nil {
		return nil, fmt.Errorf("query recent deploys: %w", err)
	}
	defer rdRows.Close()
	for rdRows.Next() {
		var dr DeployRow
		if err := rdRows.Scan(
			&dr.Timestamp, &dr.Event, &dr.App, &dr.Image, &dr.GitSHA, &dr.Strategy,
			&dr.SlotFrom, &dr.SlotTo, &dr.Result, &dr.ErrorStage,
			&dr.DurationMS, &dr.HealthcheckMS, &dr.DrainMS,
		); err == nil {
			view.RecentDeploys = append(view.RecentDeploys, dr)
		}
	}
	if err := rdRows.Err(); err != nil {
		return nil, fmt.Errorf("scan recent deploys: %w", err)
	}

	// 8. Recent app wide events.
	evWhere := `ts >= ? AND ts <= ?`
	evArgs := []any{since, now}
	if f.App != "" {
		evWhere += ` AND app = ?`
		evArgs = append(evArgs, f.App)
	}
	evRows, err := s.db.QueryContext(ctx, fmt.Sprintf(`
		SELECT ts, app, role, stream, event, level, message, attrs
		FROM %s WHERE %s ORDER BY ts DESC LIMIT 20`, eventsSrc, evWhere), evArgs...)
	if err != nil {
		return nil, fmt.Errorf("query recent events: %w", err)
	}
	defer evRows.Close()
	for evRows.Next() {
		var er AppEventRow
		if err := evRows.Scan(&er.Timestamp, &er.App, &er.Role, &er.Stream, &er.Event, &er.Level, &er.Message, &er.Attrs); err == nil {
			view.RecentEvents = append(view.RecentEvents, er)
		}
	}
	if err := evRows.Err(); err != nil {
		return nil, fmt.Errorf("scan recent events: %w", err)
	}

	return view, nil
}
