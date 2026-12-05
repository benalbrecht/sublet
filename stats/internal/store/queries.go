package store

import (
	"cmp"
	"context"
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

func tierNameForWindow(winLabel string) string {
	switch winLabel {
	case "1h":
		return tierName2m
	case "6h":
		return tierName10m
	case "7d":
		return tierName4h
	default:
		return tierName30m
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

// QueryDashboard builds the dashboard view directly from the bounded in-memory rolling
// cache under cacheMu.RLock() with zero DuckDB scan overhead or write-lock contention.
func (s *Store) QueryDashboard(ctx context.Context, f Filter, now time.Time) (*DashboardView, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	winLabel, winDur, step := NormalizeWindow(f.Window)
	f.Window = winLabel
	since := now.Add(-winDur)

	// Fail closed if any registered archived Parquet file intersecting [since, now] is missing.
	if err := s.verifyArchivedDays(ctx, since, now); err != nil {
		return nil, err
	}

	s.cacheMu.RLock()
	defer s.cacheMu.RUnlock()

	c := s.cache
	knownApps := c.sortedKnownApps()
	summary, buckets, appStats := c.buildHTTPRollupView(f, knownApps, since, now, step)
	deployMarkers, totalDeploys := c.buildDeployMarkers(f.App, since, now, winDur)
	summary.DeployCount = totalDeploys
	summary.OTLPSpans, summary.AppMetrics = c.sumO11yCounts(f.App, since, now)
	c.applyCgroupStats(appStats, since, now)
	topPaths := c.buildTopPaths(f, since, now)
	recentDeploys := c.listRecentDeploys(f.App, 12)
	recentEvents := c.listRecentEvents(f.App, since, now, 20)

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

func (c *rollupCache) sortedKnownApps() []string {
	apps := make([]string, 0, len(c.knownApps))
	for a := range c.knownApps {
		apps = append(apps, a)
	}
	slices.Sort(apps)
	return apps
}

type appRollupAccum struct {
	summary  AppSummary
	hist     LogHistogram
	latestTS time.Time
}

type bucketRollupAccum struct {
	requests int64
	error5xx int64
	hist     LogHistogram
}

type httpViewAccum struct {
	totalReqs      int64
	err5xx         int64
	allReqs        int64
	botReqs        int64
	globalHist     LogHistogram
	globalVisitors VisitorSketch
	bucketAcc      map[int64]*bucketRollupAccum
	appAcc         map[string]*appRollupAccum
}

func (c *rollupCache) buildHTTPRollupView(
	f Filter, knownApps []string, since, now time.Time, step time.Duration,
) (Summary, []TimeBucket, []AppSummary) {
	tier := c.tiers[tierNameForWindow(f.Window)]
	stepSecs := int64(step.Seconds())
	startBucket := floorDiv(since.Unix(), stepSecs) * stepSecs
	endBucket := floorDiv(now.Unix(), stepSecs) * stepSecs

	acc := &httpViewAccum{
		bucketAcc: make(map[int64]*bucketRollupAccum),
		appAcc:    make(map[string]*appRollupAccum, len(knownApps)),
	}
	for _, a := range knownApps {
		if f.App != "" && a != f.App {
			continue
		}
		acc.appAcc[a] = &appRollupAccum{summary: AppSummary{App: a}}
	}

	for bSec, slot := range tier.slots {
		if bSec < startBucket || bSec > endBucket {
			continue
		}
		acc.foldSlot(f, bSec, slot)
	}

	return acc.finalize(startBucket, endBucket, stepSecs)
}

func (acc *httpViewAccum) foldSlot(f Filter, bSec int64, slot map[rollupKey]*httpRollupCell) {
	for k, cell := range slot {
		if f.App != "" && k.app != f.App {
			continue
		}
		acc.allReqs += cell.requests
		if k.uaClass == "bot" {
			acc.botReqs += cell.requests
			if f.HideBots {
				continue
			}
		}
		acc.totalReqs += cell.requests
		acc.err5xx += cell.error5xx
		acc.globalHist.Merge(&cell.hist)
		acc.globalVisitors.Merge(&cell.visitors)
		acc.addBucketCell(bSec, cell)
		acc.addAppCell(k.app, cell)
	}
}

func (acc *httpViewAccum) addBucketCell(bSec int64, cell *httpRollupCell) {
	ba, ok := acc.bucketAcc[bSec]
	if !ok {
		ba = &bucketRollupAccum{}
		acc.bucketAcc[bSec] = ba
	}
	ba.requests += cell.requests
	ba.error5xx += cell.error5xx
	ba.hist.Merge(&cell.hist)
}

func (acc *httpViewAccum) addAppCell(app string, cell *httpRollupCell) {
	aa, ok := acc.appAcc[app]
	if !ok {
		aa = &appRollupAccum{summary: AppSummary{App: app}}
		acc.appAcc[app] = aa
	}
	aa.summary.Requests += cell.requests
	aa.summary.Error5xx += cell.error5xx
	aa.hist.Merge(&cell.hist)
	if !cell.latestTS.Before(aa.latestTS) && cell.lastSlot != "" {
		aa.latestTS = cell.latestTS
		aa.summary.ActiveSlot = cell.lastSlot
	}
}

func (acc *httpViewAccum) finalize(startBucket, endBucket, stepSecs int64) (Summary, []TimeBucket, []AppSummary) {
	sum := Summary{
		TotalRequests:  acc.totalReqs,
		UniqueVisitors: acc.globalVisitors.Count(),
		Error5xx:       acc.err5xx,
		P50MS:          acc.globalHist.Quantile(0.50),
		P95MS:          acc.globalHist.Quantile(0.95),
		P99MS:          acc.globalHist.Quantile(0.99),
	}
	if acc.totalReqs > 0 {
		sum.ErrorRatePct = float64(acc.err5xx) * 100 / float64(acc.totalReqs)
	}
	if acc.allReqs > 0 {
		sum.BotPct = float64(acc.botReqs) * 100 / float64(acc.allReqs)
	}

	buckets := make([]TimeBucket, 0, int((endBucket-startBucket)/stepSecs)+1)
	for tSec := startBucket; tSec <= endBucket; tSec += stepSecs {
		tb := TimeBucket{Timestamp: time.Unix(tSec, 0).UTC()}
		if ba, ok := acc.bucketAcc[tSec]; ok {
			tb.Requests = ba.requests
			tb.Error5xx = ba.error5xx
			tb.P95MS = ba.hist.Quantile(0.95)
		}
		buckets = append(buckets, tb)
	}

	appStats := make([]AppSummary, 0, len(acc.appAcc))
	for _, aa := range acc.appAcc {
		if aa.summary.Requests > 0 {
			aa.summary.ErrorRatePct = float64(aa.summary.Error5xx) * 100 / float64(aa.summary.Requests)
		}
		aa.summary.P95MS = aa.hist.Quantile(0.95)
		appStats = append(appStats, aa.summary)
	}
	slices.SortFunc(appStats, func(a, b AppSummary) int {
		if d := cmp.Compare(b.Requests, a.Requests); d != 0 {
			return d
		}
		return cmp.Compare(a.App, b.App)
	})
	return sum, buckets, appStats
}

func (c *rollupCache) buildDeployMarkers(appFilter string, since, now time.Time, winDur time.Duration) ([]DeployMarker, int64) {
	sinceSec := floorDiv(since.Unix(), step10mSecs) * step10mSecs
	nowSec := now.Unix()
	markerStepSecs := max(int64(winDur.Seconds())/maxDeployMarkerBuckets, 1)

	grouped := make(map[int64]*deployBucketCell)
	var totalDeploys int64

	for bSec, slot := range c.deploySlots {
		if bSec < sinceSec || bSec > nowSec {
			continue
		}
		for app, cell := range slot {
			if appFilter != "" && app != appFilter {
				continue
			}
			if cell.latestTS.Before(since) || cell.latestTS.After(now) {
				continue
			}
			mKey := floorDiv(cell.latestTS.Unix(), markerStepSecs)
			agg, ok := grouped[mKey]
			if !ok {
				cp := *cell
				grouped[mKey] = &cp
			} else {
				agg.merge(cell)
			}
			totalDeploys += cell.count
		}
	}

	markers := make([]DeployMarker, 0, len(grouped))
	for _, cell := range grouped {
		dm := DeployMarker{
			Timestamp:   cell.latestTS,
			App:         cell.app,
			GitSHA:      cell.gitSHA,
			SlotFrom:    cell.slotFrom,
			SlotTo:      cell.slotTo,
			Result:      cell.result,
			Count:       cell.count,
			FailedCount: cell.failedCount,
			WarnCount:   cell.warnCount,
		}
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
	slices.SortFunc(markers, func(a, b DeployMarker) int {
		return a.Timestamp.Compare(b.Timestamp)
	})
	return markers, totalDeploys
}

func (c *rollupCache) sumO11yCounts(appFilter string, since, now time.Time) (int64, int64) {
	sinceSec := floorDiv(since.Unix(), step10mSecs) * step10mSecs
	nowSec := now.Unix()
	var spans, metrics int64
	for bSec, slot := range c.o11ySlots {
		if bSec < sinceSec || bSec > nowSec {
			continue
		}
		for app, cell := range slot {
			if appFilter != "" && app != appFilter {
				continue
			}
			spans += cell.spans
			metrics += cell.metrics
		}
	}
	return spans, metrics
}

func (c *rollupCache) applyCgroupStats(appStats []AppSummary, since, now time.Time) {
	for i := range appStats {
		svcs, ok := c.cgroups[appStats[i].App]
		if !ok {
			continue
		}
		var maxTS time.Time
		var totalOOM int64
		for _, st := range svcs {
			if st.latestTS.Before(since) || st.latestTS.After(now) {
				continue
			}
			if st.latestTS.After(maxTS) {
				maxTS = st.latestTS
			}
			totalOOM += st.maxOOM
		}
		if maxTS.IsZero() {
			continue
		}
		liveCutoff := maxTS.Add(-60 * time.Second)
		var liveBytes int64
		for _, st := range svcs {
			if !st.latestTS.Before(liveCutoff) && !st.latestTS.After(now) {
				liveBytes += st.memoryBytes
			}
		}
		appStats[i].MemoryMB = float64(liveBytes) / (1024 * 1024)
		appStats[i].OOMKills = totalOOM
	}
}

func (c *rollupCache) buildTopPaths(f Filter, since, now time.Time) []PathStat {
	sinceSec := floorDiv(since.Unix(), step1hSecs) * step1hSecs
	nowSec := now.Unix()

	type key struct {
		app  string
		path string
	}
	acc := make(map[key]*pathRollupCell)
	for hSec, slot := range c.pathSlots {
		if hSec < sinceSec || hSec > nowSec {
			continue
		}
		for pk, cell := range slot {
			if f.App != "" && pk.app != f.App {
				continue
			}
			if f.HideBots && pk.uaClass == "bot" {
				continue
			}
			k := key{app: pk.app, path: pk.path}
			cur, ok := acc[k]
			if !ok {
				cur = &pathRollupCell{}
				acc[k] = cur
			}
			cur.requests += cell.requests
			cur.error5xx += cell.error5xx
			cur.hist.Merge(&cell.hist)
		}
	}

	out := make([]PathStat, 0, len(acc))
	for k, cell := range acc {
		out = append(out, PathStat{
			App:      k.app,
			Path:     k.path,
			Requests: cell.requests,
			Error5xx: cell.error5xx,
			P95MS:    cell.hist.Quantile(0.95),
		})
	}
	slices.SortFunc(out, func(a, b PathStat) int {
		if d := cmp.Compare(b.Requests, a.Requests); d != 0 {
			return d
		}
		if d := cmp.Compare(a.App, b.App); d != 0 {
			return d
		}
		return cmp.Compare(a.Path, b.Path)
	})
	if len(out) > 10 {
		out = out[:10]
	}
	return out
}

func (c *rollupCache) listRecentDeploys(appFilter string, limit int) []DeployRow {
	src := c.recentDeploys
	if appFilter != "" {
		src = c.recentDeploysApp[appFilter]
	}
	if len(src) == 0 {
		return []DeployRow{}
	}
	n := min(len(src), limit)
	return slices.Clone(src[:n])
}

func (c *rollupCache) listRecentEvents(appFilter string, since, now time.Time, limit int) []AppEventRow {
	src := c.recentEvents
	if appFilter != "" {
		src = c.recentEventsApp[appFilter]
	}
	out := make([]AppEventRow, 0, min(len(src), limit))
	for _, ev := range src {
		if ev.Timestamp.Before(since) || ev.Timestamp.After(now) {
			continue
		}
		out = append(out, ev)
		if len(out) >= limit {
			break
		}
	}
	return out
}
