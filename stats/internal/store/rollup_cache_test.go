package store

import (
	"fmt"
	"math"
	"path/filepath"
	"testing"
	"time"
)

func TestRollupCachePersistenceAndColdStartHydration(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "stats.duckdb")
	st, err := Open(t.Context(), dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	now := time.Date(2026, 12, 5, 16, 0, 0, 0, time.UTC)

	// 1. Ingest rows across 2 days, 6h ago, 30m ago, and current open 2m bucket
	// so both 2m and 4h buckets close and flush to http_rollups.
	batches := [][]HTTPRequestRow{
		{
			{Timestamp: now.Add(-36 * time.Hour), App: "alpha", Slot: "blue", Status: 200, DurationMS: 15, Method: "GET", Path: "/a", UAClass: "human", VisitorHash: "v1"},
			{Timestamp: now.Add(-36 * time.Hour), App: "alpha", Slot: "blue", Status: 502, DurationMS: 120, Method: "GET", Path: "/a", UAClass: "human", VisitorHash: "v2"},
		},
		{
			{Timestamp: now.Add(-5 * time.Hour), App: "alpha", Slot: "green", Status: 200, DurationMS: 25, Method: "GET", Path: "/b", UAClass: "human", VisitorHash: "v3"},
			{Timestamp: now.Add(-5 * time.Hour), App: "beta", Slot: "blue", Status: 200, DurationMS: 10, Method: "GET", Path: "/bot", UAClass: "bot", VisitorHash: "b1"},
		},
		{
			{Timestamp: now.Add(-15 * time.Minute), App: "alpha", Slot: "green", Status: 500, DurationMS: 300, Method: "POST", Path: "/pay", UAClass: "human", VisitorHash: "v4"},
		},
		{
			// Current open 2m bucket (not yet closed in http_rollups).
			{Timestamp: now.Add(-10 * time.Second), App: "alpha", Slot: "green", Status: 200, DurationMS: 8, Method: "GET", Path: "/live", UAClass: "human", VisitorHash: "v5"},
		},
		{
			// Late-arriving log for an already-closed 2m bucket (15m ago).
			{Timestamp: now.Add(-15*time.Minute + 5*time.Second), App: "alpha", Slot: "green", Status: 200, DurationMS: 20, Method: "GET", Path: "/late", UAClass: "human", VisitorHash: "v6"},
		},
	}
	for i, b := range batches {
		if err := st.AppendHTTPRequests(b); err != nil {
			t.Fatalf("batch %d: %v", i, err)
		}
	}

	before24h, err := st.QueryDashboard(t.Context(), Filter{Window: "24h"}, now)
	if err != nil {
		t.Fatalf("QueryDashboard 24h before close: %v", err)
	}
	before7d, err := st.QueryDashboard(t.Context(), Filter{Window: "7d"}, now)
	if err != nil {
		t.Fatalf("QueryDashboard 7d before close: %v", err)
	}
	if before24h.Summary.TotalRequests != 5 || before24h.Summary.Error5xx != 1 {
		t.Fatalf("before24h = %+v, want 5 reqs / 1 5xx", before24h.Summary)
	}
	if before7d.Summary.TotalRequests != 7 || before7d.Summary.Error5xx != 2 {
		t.Fatalf("before7d = %+v, want 7 reqs / 2 5xx", before7d.Summary)
	}

	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Reopen from disk: cold-start hydration must match pre-close totals with zero double-counting.
	start := time.Now()
	st2, err := Open(t.Context(), dbPath)
	if err != nil {
		t.Fatalf("Reopen: %v", err)
	}
	t.Cleanup(func() { _ = st2.Close() })
	t.Logf("cold-start reopen took %s", time.Since(start))

	after24h, err := st2.QueryDashboard(t.Context(), Filter{Window: "24h"}, now)
	if err != nil {
		t.Fatalf("QueryDashboard 24h after reopen: %v", err)
	}
	after7d, err := st2.QueryDashboard(t.Context(), Filter{Window: "7d"}, now)
	if err != nil {
		t.Fatalf("QueryDashboard 7d after reopen: %v", err)
	}

	if after24h.Summary.TotalRequests != before24h.Summary.TotalRequests ||
		after24h.Summary.Error5xx != before24h.Summary.Error5xx ||
		after24h.Summary.UniqueVisitors != before24h.Summary.UniqueVisitors {
		t.Fatalf("24h mismatch after reopen:\nbefore=%+v\nafter =%+v", before24h.Summary, after24h.Summary)
	}
	if after7d.Summary.TotalRequests != before7d.Summary.TotalRequests ||
		after7d.Summary.Error5xx != before7d.Summary.Error5xx ||
		after7d.Summary.UniqueVisitors != before7d.Summary.UniqueVisitors {
		t.Fatalf("7d mismatch after reopen:\nbefore=%+v\nafter =%+v", before7d.Summary, after7d.Summary)
	}
	if math.Abs(after24h.Summary.P95MS-before24h.Summary.P95MS) > 1e-6 {
		t.Fatalf("24h p95 mismatch: before=%.2f after=%.2f", before24h.Summary.P95MS, after24h.Summary.P95MS)
	}

	// Archive closed UTC days older than 48h, compacting 2m -> 4h rollups, then reopen and verify 7d still matches.
	archiveDir := filepath.Join(t.TempDir(), "archive")
	oldTS := now.Add(-72 * time.Hour)
	if err := st2.AppendHTTPRequests([]HTTPRequestRow{
		{Timestamp: oldTS, App: "oldapp", Slot: "blue", Status: 200, DurationMS: 14, Method: "GET", Path: "/old", UAClass: "human", VisitorHash: "old1"},
	}); err != nil {
		t.Fatalf("append old row: %v", err)
	}
	if _, err := st2.ArchiveBefore(t.Context(), archiveDir, now.Add(-48*time.Hour)); err != nil {
		t.Fatalf("ArchiveBefore: %v", err)
	}
	if err := st2.Close(); err != nil {
		t.Fatalf("Close st2: %v", err)
	}
	st3, err := Open(t.Context(), dbPath)
	if err != nil {
		t.Fatalf("Reopen after archive compaction: %v", err)
	}
	t.Cleanup(func() { _ = st3.Close() })
	afterArchive7d, err := st3.QueryDashboard(t.Context(), Filter{Window: "7d"}, now)
	if err != nil {
		t.Fatalf("QueryDashboard 7d after archive reopen: %v", err)
	}
	if afterArchive7d.Summary.TotalRequests != before7d.Summary.TotalRequests+1 {
		t.Fatalf("7d TotalRequests after 2m->4h compaction = %d, want %d", afterArchive7d.Summary.TotalRequests, before7d.Summary.TotalRequests+1)
	}
}

func TestRollupCacheTopPathsCappedPerHour(t *testing.T) {
	st, err := Open(t.Context(), ":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	now := time.Date(2026, 12, 5, 16, 0, 0, 0, time.UTC)
	var rows []HTTPRequestRow
	for i := range 50 {
		// Higher index gets more requests so paths /p49../p40 are the top 10.
		for range i + 1 {
			rows = append(rows, HTTPRequestRow{
				Timestamp:  now.Add(-5 * time.Minute),
				App:        "alpha",
				Slot:       "blue",
				Status:     200,
				DurationMS: 12,
				Method:     "GET",
				Path:       fmt.Sprintf("/p%02d", i),
				UAClass:    "human",
			})
		}
	}
	if err := st.AppendHTTPRequests(rows); err != nil {
		t.Fatalf("AppendHTTPRequests: %v", err)
	}

	view, err := st.QueryDashboard(t.Context(), Filter{App: "alpha", Window: "1h"}, now)
	if err != nil {
		t.Fatalf("QueryDashboard: %v", err)
	}
	if len(view.TopPaths) != 10 {
		t.Fatalf("len(TopPaths) = %d, want 10", len(view.TopPaths))
	}
	if view.TopPaths[0].Path != "/p49" || view.TopPaths[0].Requests != 50 {
		t.Fatalf("top path = %+v, want /p49 with 50 reqs", view.TopPaths[0])
	}
}

func TestRollupCache3MRowsQueryUnder50ms(t *testing.T) {
	st, err := Open(t.Context(), ":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	now := time.Date(2026, 12, 5, 16, 0, 0, 0, time.UTC)

	// Populate the 30m (24h) rolling cache with 3,000,000 synthetic requests across 48 buckets x 10 apps.
	const (
		numBuckets    = 48
		numApps       = 10
		reqsPerCell   = 6250 // 48 * 10 * 6250 = 3,000,000
		err5xxPerCell = 12
	)
	var sampleHist LogHistogram
	for i := range 100 {
		sampleHist.Add(float64(5 + i))
	}
	// Scale histogram counts up to reqsPerCell.
	var scaledHist LogHistogram
	for range reqsPerCell / 100 {
		scaledHist.Merge(&sampleHist)
	}
	var sampleVisitors VisitorSketch
	for i := range 400 {
		sampleVisitors.Add(fmt.Sprintf("v-%d", i))
	}

	st.cacheMu.Lock()
	tier30m := st.cache.tiers[tierName30m]
	for b := range numBuckets {
		bSec := floorDiv(now.Add(-time.Duration(b)*30*time.Minute).Unix(), step30mSecs) * step30mSecs
		for a := range numApps {
			app := fmt.Sprintf("soak-app-%02d", a)
			st.cache.addKnownApp(app)
			cell := &httpRollupCell{
				requests: reqsPerCell,
				error5xx: err5xxPerCell,
				hist:     scaledHist,
				latestTS: now,
				lastSlot: "green",
			}
			cell.visitors.Merge(&sampleVisitors)
			tier30m.mergeCell(bSec, rollupKey{app: app, uaClass: "other"}, cell)
		}
	}
	st.cache.observeTS(now)
	st.cacheMu.Unlock()

	start := time.Now()
	view, err := st.QueryDashboard(t.Context(), Filter{Window: "24h"}, now)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("QueryDashboard 24h: %v", err)
	}
	t.Logf("3M-row 24h QueryDashboard took %s (reqs=%d, p95=%.2fms, visitors=%d)",
		elapsed, view.Summary.TotalRequests, view.Summary.P95MS, view.Summary.UniqueVisitors)

	if view.Summary.TotalRequests != 3_000_000 {
		t.Fatalf("TotalRequests = %d, want 3000000", view.Summary.TotalRequests)
	}
	if elapsed > 50*time.Millisecond {
		t.Fatalf("QueryDashboard took %s at 3M rows, want <50ms", elapsed)
	}
}
