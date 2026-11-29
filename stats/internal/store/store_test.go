package store

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestStoreAppenderQueriesAndParquetArchive(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "stats.duckdb")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	now := time.Date(2026, 11, 29, 18, 0, 0, 0, time.UTC)

	if err := st.AppendHTTPRequests([]HTTPRequestRow{
		{Timestamp: now.Add(-15 * time.Minute), App: "alpha", Slot: "blue", Status: 200, DurationMS: 12.5, Method: "GET", Path: "/", UAClass: "human", VisitorHash: "h1"},
		{Timestamp: now.Add(-10 * time.Minute), App: "alpha", Slot: "green", Status: 500, DurationMS: 220.0, Method: "POST", Path: "/api/order", UAClass: "human", VisitorHash: "h2"},
		{Timestamp: now.Add(-5 * time.Minute), App: "alpha", Slot: "green", Status: 200, DurationMS: 8.0, Method: "GET", Path: "/", UAClass: "bot", VisitorHash: "b1"},
		{Timestamp: now.Add(-48 * time.Hour), App: "oldapp", Slot: "blue", Status: 200, DurationMS: 5.0, Method: "GET", Path: "/old", UAClass: "human", VisitorHash: "o1"},
	}); err != nil {
		t.Fatalf("AppendHTTPRequests: %v", err)
	}

	if err := st.AppendDeploys([]DeployRow{
		{Timestamp: now.Add(-12 * time.Minute), Event: "sublet.deploy", App: "alpha", Image: "localhost/sublet-alpha:v2", GitSHA: "a1b2c3d", Strategy: "blue-green", SlotFrom: "blue", SlotTo: "green", Result: "ok", DurationMS: 1200},
	}); err != nil {
		t.Fatalf("AppendDeploys: %v", err)
	}

	if err := st.AppendAppEvents([]AppEventRow{
		{Timestamp: now.Add(-10 * time.Minute), App: "alpha", Role: "web-green", Stream: "stdout", Event: "order.failed", Level: "error", Message: "db timeout", Attrs: `{"order_id":"ord_1"}`},
	}); err != nil {
		t.Fatalf("AppendAppEvents: %v", err)
	}

	if err := st.AppendCgroupSamples([]CgroupSampleRow{
		{Timestamp: now.Add(-1 * time.Minute), App: "alpha", Service: "app-alpha-web-green.service", MemoryBytes: 64 * 1024 * 1024, CPUUsageUsec: 500000, OOMKills: 1},
	}); err != nil {
		t.Fatalf("AppendCgroupSamples: %v", err)
	}

	// Verify tail offset round-trip.
	if err := st.SaveTailOffset("/srv/sublet/telemetry/deploys.jsonl", 42, 1024); err != nil {
		t.Fatalf("SaveTailOffset: %v", err)
	}
	offsets, err := st.LoadTailOffsets()
	if err != nil || offsets["/srv/sublet/telemetry/deploys.jsonl"].Offset != 1024 {
		t.Fatalf("LoadTailOffsets = (%+v, %v)", offsets, err)
	}

	// Query 1h window with bots hidden.
	view, err := st.QueryDashboard(t.Context(), Filter{App: "alpha", Window: "1h", HideBots: true}, now)
	if err != nil {
		t.Fatalf("QueryDashboard: %v", err)
	}
	if view.Summary.TotalRequests != 2 || view.Summary.Error5xx != 1 || view.Summary.DeployCount != 1 {
		t.Fatalf("unexpected summary: %+v", view.Summary)
	}
	if len(view.AppStats) != 1 || view.AppStats[0].MemoryMB < 63.9 || view.AppStats[0].OOMKills != 1 {
		t.Fatalf("unexpected app stats: %+v", view.AppStats)
	}
	if len(view.RecentEvents) != 1 || view.RecentEvents[0].Event != "order.failed" {
		t.Fatalf("unexpected recent events: %+v", view.RecentEvents)
	}

	// Archive rows older than 24h to Parquet.
	archiveDir := filepath.Join(t.TempDir(), "archive")
	n, err := st.ArchiveBefore(archiveDir, now.Add(-24*time.Hour))
	if err != nil {
		t.Fatalf("ArchiveBefore: %v", err)
	}
	if n != 1 {
		t.Fatalf("archived %d rows, want 1", n)
	}
	matches, _ := filepath.Glob(filepath.Join(archiveDir, "http_requests", "*.parquet"))
	if len(matches) != 1 {
		t.Fatalf("expected 1 parquet archive file, got %v", matches)
	}
	if fi, err := os.Stat(matches[0]); err != nil || fi.Size() == 0 {
		t.Fatalf("parquet file invalid: err=%v info=%v", err, fi)
	}

	// Without SetArchiveDir, the 48h-old row is trimmed from hot DuckDB.
	hotOnly, err := st.QueryDashboard(t.Context(), Filter{Window: "7d"}, now)
	if err != nil {
		t.Fatalf("QueryDashboard hotOnly: %v", err)
	}
	if hotOnly.Summary.TotalRequests != 3 {
		t.Fatalf("hotOnly TotalRequests = %d, want 3", hotOnly.Summary.TotalRequests)
	}

	// With SetArchiveDir, 7d query seamlessly UNION ALLs hot DuckDB + archived Parquet.
	st.SetArchiveDir(archiveDir)
	combined, err := st.QueryDashboard(t.Context(), Filter{Window: "7d"}, now)
	if err != nil {
		t.Fatalf("QueryDashboard combined: %v", err)
	}
	if combined.Summary.TotalRequests != 4 {
		t.Fatalf("combined TotalRequests = %d, want 4 (3 hot + 1 parquet)", combined.Summary.TotalRequests)
	}
}
