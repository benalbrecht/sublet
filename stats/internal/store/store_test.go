package store

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestStoreAppenderQueriesBlueGreenRAMAndDayParquetArchive(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "stats.duckdb")
	st, err := Open(t.Context(), dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	now := time.Date(2026, 11, 29, 18, 0, 0, 0, time.UTC)

	if err := st.AppendHTTPRequests([]HTTPRequestRow{
		{Timestamp: now.Add(-15 * time.Minute), App: "alpha", Slot: "blue", Status: 200, DurationMS: 12.5, Method: "GET", Path: "/", UAClass: "human", VisitorHash: "h1"},
		{Timestamp: now.Add(-10 * time.Minute), App: "alpha", Slot: "green", Status: 500, DurationMS: 220.0, Method: "POST", Path: "/api/order", UAClass: "human", VisitorHash: "h2"},
		{Timestamp: now.Add(-5 * time.Minute), App: "alpha", Slot: "green", Status: 200, DurationMS: 8.0, Method: "GET", Path: "/", UAClass: "bot", VisitorHash: ""},
		// Closed UTC day 2026-11-26 (3 days before now).
		{Timestamp: time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC), App: "oldapp", Slot: "blue", Status: 200, DurationMS: 5.0, Method: "GET", Path: "/old", UAClass: "human", VisitorHash: "o1"},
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

	// Simulate blue -> green cutover: old web-blue stopped 20m ago (100MB), web-green live now (64MB).
	// Live RAM must report 64MB (NOT 164MB double-counted!).
	if err := st.AppendCgroupSamples([]CgroupSampleRow{
		{Timestamp: now.Add(-20 * time.Minute), App: "alpha", Service: "app_alpha_web-blue.service", MemoryBytes: 100 * 1024 * 1024, CPUUsageUsec: 300000, OOMKills: 0},
		{Timestamp: now.Add(-1 * time.Minute), App: "alpha", Service: "app_alpha_web-green.service", MemoryBytes: 64 * 1024 * 1024, CPUUsageUsec: 500000, OOMKills: 1},
	}); err != nil {
		t.Fatalf("AppendCgroupSamples: %v", err)
	}

	// Verify tail offset round-trip.
	if err := st.SaveTailOffset(t.Context(), "/var/lib/sublet/telemetry/deploys.jsonl", 42, 1024); err != nil {
		t.Fatalf("SaveTailOffset: %v", err)
	}
	offsets, err := st.LoadTailOffsets(t.Context())
	if err != nil || offsets["/var/lib/sublet/telemetry/deploys.jsonl"].Offset != 1024 {
		t.Fatalf("LoadTailOffsets = (%+v, %v)", offsets, err)
	}

	// Query 1h window with bots hidden: BotPct must still reflect the 1/3 (~33.3%) unfiltered bot share,
	// empty VisitorHash must not be counted, and RAM must be ~64MB (not 164MB).
	view, err := st.QueryDashboard(t.Context(), Filter{App: "alpha", Window: "1h", HideBots: true}, now)
	if err != nil {
		t.Fatalf("QueryDashboard: %v", err)
	}
	if view.Summary.TotalRequests != 2 || view.Summary.UniqueVisitors != 2 || view.Summary.Error5xx != 1 || view.Summary.DeployCount != 1 {
		t.Fatalf("unexpected summary: %+v", view.Summary)
	}
	if view.Summary.BotPct < 30 || view.Summary.BotPct > 35 {
		t.Fatalf("BotPct = %.1f, want ~33.3%% even when HideBots=true", view.Summary.BotPct)
	}
	if len(view.AppStats) != 1 || view.AppStats[0].MemoryMB < 63.9 || view.AppStats[0].MemoryMB > 64.1 || view.AppStats[0].OOMKills != 1 {
		t.Fatalf("unexpected app stats (blue slot double-counted?): %+v", view.AppStats)
	}

	// Archive closed UTC days older than 48h to YYYY-MM-DD.parquet.
	archiveDir := filepath.Join(t.TempDir(), "archive")
	n, err := st.ArchiveBefore(t.Context(), archiveDir, now.Add(-48*time.Hour))
	if err != nil {
		t.Fatalf("ArchiveBefore: %v", err)
	}
	if n != 1 {
		t.Fatalf("archived %d rows, want 1", n)
	}
	dayFile := filepath.Join(archiveDir, "http_requests", "2026-11-26.parquet")
	if fi, err := os.Stat(dayFile); err != nil || fi.Size() == 0 {
		t.Fatalf("expected 2026-11-26.parquet, err=%v info=%v", err, fi)
	}

	// Simulate late catch-up log for already-archived day 2026-11-26: must MERGE without losing original row!
	if err := st.AppendHTTPRequests([]HTTPRequestRow{
		{Timestamp: time.Date(2026, 11, 26, 18, 0, 0, 0, time.UTC), App: "oldapp", Slot: "blue", Status: 200, DurationMS: 7.0, Method: "GET", Path: "/late", UAClass: "human", VisitorHash: "o2"},
	}); err != nil {
		t.Fatal(err)
	}
	if n2, err := st.ArchiveBefore(t.Context(), archiveDir, now.Add(-48*time.Hour)); err != nil || n2 != 1 {
		t.Fatalf("late catch-up ArchiveBefore = (%d, %v), want (1, nil)", n2, err)
	}

	// With SetArchiveDir, 7d query seamlessly UNION ALLs hot DuckDB + merged 2026-11-26.parquet (3 hot + 2 parquet = 5).
	st.SetArchiveDir(archiveDir)
	combined, err := st.QueryDashboard(t.Context(), Filter{Window: "7d"}, now)
	if err != nil {
		t.Fatalf("QueryDashboard combined: %v", err)
	}
	if combined.Summary.TotalRequests != 5 {
		t.Fatalf("combined TotalRequests = %d, want 5 (3 hot + 2 merged parquet)", combined.Summary.TotalRequests)
	}

	// PruneArchiveBefore removes expired day files and archived_days records.
	pruned, err := st.PruneArchiveBefore(t.Context(), archiveDir, time.Date(2026, 11, 27, 0, 0, 0, 0, time.UTC))
	if err != nil || pruned != 1 {
		t.Fatalf("PruneArchiveBefore = (%d, %v), want (1, nil)", pruned, err)
	}
	if _, err := os.Stat(dayFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected pruned parquet file removed")
	}
}

func TestDeployMarkersBucketedUnderSoakLoad(t *testing.T) {
	st, err := Open(t.Context(), ":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	now := time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)
	const totalDeploys = 600
	rows := make([]DeployRow, 0, totalDeploys)
	for i := range totalDeploys {
		res := "ok"
		switch i {
		case 100:
			res = "failed"
		case 250:
			res = "warn"
		}
		rows = append(rows, DeployRow{
			Timestamp: now.Add(-24*time.Hour + time.Duration(i)*2*time.Minute),
			Event:     "sublet.deploy",
			App:       "soak-a",
			GitSHA:    "abcdef123456",
			Strategy:  "blue-green",
			SlotFrom:  "blue",
			SlotTo:    "green",
			Result:    res,
		})
	}
	if err := st.AppendDeploys(rows); err != nil {
		t.Fatalf("AppendDeploys: %v", err)
	}

	view, err := st.QueryDashboard(t.Context(), Filter{Window: "24h"}, now)
	if err != nil {
		t.Fatalf("QueryDashboard: %v", err)
	}
	if view.Summary.DeployCount != totalDeploys {
		t.Fatalf("Summary.DeployCount = %d, want %d", view.Summary.DeployCount, totalDeploys)
	}
	if len(view.DeployMarkers) == 0 || len(view.DeployMarkers) > maxDeployMarkerBuckets+1 {
		t.Fatalf("len(DeployMarkers) = %d, want 1..%d", len(view.DeployMarkers), maxDeployMarkerBuckets+1)
	}
	var sumCount, sumFailed, sumWarn int64
	var sawFailedResult, sawWarnResult bool
	for _, m := range view.DeployMarkers {
		sumCount += m.Count
		sumFailed += m.FailedCount
		sumWarn += m.WarnCount
		if m.FailedCount > 0 && m.Result == "failed" {
			sawFailedResult = true
		}
		if m.WarnCount > 0 && m.FailedCount == 0 && m.Result == "warn" {
			sawWarnResult = true
		}
	}
	if sumCount != totalDeploys || sumFailed != 1 || sumWarn != 1 {
		t.Fatalf("marker sums = (count=%d, failed=%d, warn=%d), want (%d, 1, 1)", sumCount, sumFailed, sumWarn, totalDeploys)
	}
	if !sawFailedResult || !sawWarnResult {
		t.Fatalf("clustered marker worst-severity results not preserved: failed=%v warn=%v", sawFailedResult, sawWarnResult)
	}
}
func TestStoreIngestBatchRollbackZeroDuplicatesAndSaltPersistence(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "stats.duckdb")
	st, err := Open(t.Context(), dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	now := time.Date(2026, 11, 29, 18, 0, 0, 0, time.UTC)
	salt1 := [16]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}
	batch := IngestBatch{
		HTTPRequests: []HTTPRequestRow{
			{Timestamp: now, App: "alpha", Slot: "blue", Status: 200, DurationMS: 10, Method: "GET", Path: "/", UAClass: "human", VisitorHash: "vh1"},
		},
		Deploys: []DeployRow{
			{Timestamp: now, Event: "sublet.deploy", App: "alpha", GitSHA: "abc1234", Strategy: "blue-green", SlotTo: "blue", Result: "ok"},
		},
		AppEvents: []AppEventRow{
			{Timestamp: now, App: "alpha", Role: "web-blue", Stream: "stdout", Event: "boot", Level: "info", Message: "ready", Attrs: `{}`},
		},
		Offsets: []TailOffset{
			{Path: "/tmp/access.log", Inode: 101, Offset: 512},
		},
		DailySalts: []DailySalt{
			{Day: "2026-11-29", Salt: salt1},
		},
		SaltKeepDays: 7,
	}

	// Inject failure right before Commit: every table, offset, and daily_salt MUST roll back.
	injected := errors.New("simulated mid-batch failure")
	st.SetBeforeCommitHook(func() error { return injected })
	if err := st.IngestBatch(t.Context(), batch); !errors.Is(err, injected) {
		t.Fatalf("expected injected rollback error, got %v", err)
	}

	view, err := st.QueryDashboard(t.Context(), Filter{Window: "1h"}, now.Add(time.Minute))
	if err != nil {
		t.Fatalf("QueryDashboard after rollback: %v", err)
	}
	if view.Summary.TotalRequests != 0 || view.Summary.DeployCount != 0 || len(view.RecentEvents) != 0 {
		t.Fatalf("expected 0 rows after rollback, got summary=%+v events=%d", view.Summary, len(view.RecentEvents))
	}
	if offs, err := st.LoadTailOffsets(t.Context()); err != nil || len(offs) != 0 {
		t.Fatalf("expected 0 tail_offsets after rollback, got (%+v, %v)", offs, err)
	}
	if salts, err := st.LoadDailySalts(t.Context()); err != nil || len(salts) != 0 {
		t.Fatalf("expected 0 daily_salts after rollback, got (%+v, %v)", salts, err)
	}

	// Retry the exact same batch without fault: commits cleanly with zero duplicates.
	st.SetBeforeCommitHook(nil)
	if err := st.IngestBatch(t.Context(), batch); err != nil {
		t.Fatalf("retry IngestBatch: %v", err)
	}
	view, err = st.QueryDashboard(t.Context(), Filter{Window: "1h"}, now.Add(time.Minute))
	if err != nil {
		t.Fatalf("QueryDashboard after commit: %v", err)
	}
	if view.Summary.TotalRequests != 1 || view.Summary.DeployCount != 1 || len(view.RecentEvents) != 1 {
		t.Fatalf("unexpected counts after retry commit: summary=%+v events=%d", view.Summary, len(view.RecentEvents))
	}

	// Verify SaltKeepDays prunes salts older than the newest 7 UTC days.
	var manySalts []DailySalt
	for i := range 10 {
		d := time.Date(2026, 11, 20+i, 0, 0, 0, 0, time.UTC).Format("2006-01-02")
		var s [16]byte
		s[0] = byte(i + 1)
		manySalts = append(manySalts, DailySalt{Day: d, Salt: s})
	}
	if err := st.IngestBatch(t.Context(), IngestBatch{DailySalts: manySalts, SaltKeepDays: 7}); err != nil {
		t.Fatalf("IngestBatch prune salts: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Reopen from disk and verify daily_salts + tail_offsets survived restart.
	st2, err := Open(t.Context(), dbPath)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	t.Cleanup(func() { _ = st2.Close() })
	salts, err := st2.LoadDailySalts(t.Context())
	if err != nil {
		t.Fatalf("LoadDailySalts: %v", err)
	}
	if len(salts) != 7 {
		t.Fatalf("len(salts) = %d, want 7 (pruned)", len(salts))
	}
	if _, ok := salts["2026-11-29"]; !ok {
		t.Fatalf("expected newest day 2026-11-29 retained, got %v", salts)
	}
	if _, ok := salts["2026-11-20"]; ok {
		t.Fatalf("expected oldest day 2026-11-20 pruned, got %v", salts)
	}
	offs, err := st2.LoadTailOffsets(t.Context())
	if err != nil || offs["/tmp/access.log"].Offset != 512 || offs["/tmp/access.log"].Inode != 101 {
		t.Fatalf("tail_offsets after reopen = (%+v, %v)", offs, err)
	}
}

func TestStoreFailClosedArchiveLookupAndMissingParquet(t *testing.T) {
	st, err := Open(t.Context(), filepath.Join(t.TempDir(), "stats.duckdb"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	now := time.Date(2026, 11, 29, 18, 0, 0, 0, time.UTC)
	oldTS := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	if err := st.AppendHTTPRequests([]HTTPRequestRow{
		{Timestamp: oldTS, App: "alpha", Slot: "blue", Status: 200, DurationMS: 5, Method: "GET", Path: "/old", UAClass: "human", VisitorHash: "v1"},
	}); err != nil {
		t.Fatal(err)
	}

	archiveDir := filepath.Join(t.TempDir(), "archive")
	if n, err := st.ArchiveBefore(t.Context(), archiveDir, now.Add(-48*time.Hour)); err != nil || n != 1 {
		t.Fatalf("ArchiveBefore = (%d, %v), want (1, nil)", n, err)
	}
	st.SetArchiveDir(archiveDir)

	// Remove the registered parquet file: BOTH QueryDashboard AND late catch-up ArchiveBefore must fail closed.
	parquetPath := filepath.Join(archiveDir, "http_requests", "2026-11-26.parquet")
	if err := os.Remove(parquetPath); err != nil {
		t.Fatal(err)
	}

	if _, err := st.QueryDashboard(t.Context(), Filter{Window: "7d"}, now); err == nil {
		t.Fatal("expected QueryDashboard to fail closed when registered archive parquet is missing")
	}

	if err := st.AppendHTTPRequests([]HTTPRequestRow{
		{Timestamp: oldTS.Add(time.Hour), App: "alpha", Slot: "blue", Status: 200, DurationMS: 6, Method: "GET", Path: "/late", UAClass: "human", VisitorHash: "v2"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ArchiveBefore(t.Context(), archiveDir, now.Add(-48*time.Hour)); err == nil {
		t.Fatal("expected ArchiveBefore to fail closed instead of overwriting missing registered archive with hot-only rows")
	}
	if _, statErr := os.Stat(parquetPath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected missing archive NOT recreated with hot-only rows, stat err=%v", statErr)
	}
}
