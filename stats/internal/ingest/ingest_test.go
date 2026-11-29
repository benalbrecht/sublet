package ingest

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/benalbrecht/sublet/stats/internal/store"
)

func TestParsersPIIHygieneAndFormats(t *testing.T) {
	hasher := &DailyHasher{}
	line := `{"StartUTC":"2026-11-29T17:00:00Z","RouterName":"app-my-app@file","ServiceName":"app-my-app-green@file","DownstreamStatus":200,"Duration":15500000,"RequestMethod":"GET","RequestPath":"/callback?code=secret_oauth_token","ClientHost":"203.0.113.42","request_User-Agent":"Mozilla/5.0","request_Referer":"https://news.ycombinator.com/item?id=123"}`

	row, ok := ParseTraefikAccessLine(line, hasher)
	if !ok {
		t.Fatal("ParseTraefikAccessLine returned false")
	}
	if row.App != "my-app" || row.Slot != "green" || row.Status != 200 || row.DurationMS != 15.5 {
		t.Fatalf("unexpected parsed row: %+v", row)
	}
	if row.Path != "/callback" {
		t.Fatalf("query string not stripped: %q", row.Path)
	}
	if row.Referrer != "news.ycombinator.com" {
		t.Fatalf("referrer not stripped to host: %q", row.Referrer)
	}
	if row.VisitorHash == "" || row.VisitorHash == "203.0.113.42" {
		t.Fatalf("IP not hashed safely: %q", row.VisitorHash)
	}
	if row.UAClass != "human" {
		t.Fatalf("UAClass = %q, want human", row.UAClass)
	}

	// Verify k8s-file JSON wide event + plain-text fallback.
	ev1, ok := ParseK8sLogLine("my-app", "web-green", `2026-11-29T17:01:00.123456Z stdout F {"event":"signup","level":"info","msg":"created user","plan":"pro"}`)
	if !ok || ev1.Event != "signup" || ev1.Message != "created user" || ev1.Level != "info" {
		t.Fatalf("unexpected json k8s event: %+v", ev1)
	}
	ev2, ok := ParseK8sLogLine("my-app", "web-green", `2026-11-29T17:01:01.000000Z stderr F panic: nil pointer dereference`)
	if !ok || ev2.Level != "error" || ev2.Message != "panic: nil pointer dereference" {
		t.Fatalf("unexpected plain stderr event: %+v", ev2)
	}
}

func TestTailerHandlesAppendAndTruncationRollover(t *testing.T) {
	telDir := t.TempDir()
	_ = os.MkdirAll(filepath.Join(telDir, "traefik"), 0o750)
	_ = os.MkdirAll(filepath.Join(telDir, "apps", "demo"), 0o750)

	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	tailer, err := NewTailer(telDir, st)
	if err != nil {
		t.Fatal(err)
	}

	logFile := filepath.Join(telDir, "apps", "demo", "web-blue.log")
	_ = os.WriteFile(logFile, []byte("2026-11-29T17:50:00Z stdout F {\"event\":\"first\"}\n2026-11-29T17:50:01Z stdout F {\"event\":\"second\"}\n"), 0o640)

	changed, err := tailer.PollOnce()
	if err != nil || !changed {
		t.Fatalf("first PollOnce = (%v, %v), want (true, nil)", changed, err)
	}

	// Second poll with no new data reports changed=false.
	changed, err = tailer.PollOnce()
	if err != nil || changed {
		t.Fatalf("idle PollOnce = (%v, %v), want (false, nil)", changed, err)
	}

	// Simulate conmon max-size rollover (truncate to smaller file).
	_ = os.WriteFile(logFile, []byte("2026-11-29T17:55:00Z stdout F {\"event\":\"after_rollover\"}\n"), 0o640)
	changed, err = tailer.PollOnce()
	if err != nil || !changed {
		t.Fatalf("post-rollover PollOnce = (%v, %v), want (true, nil)", changed, err)
	}

	view, err := st.QueryDashboard(t.Context(), store.Filter{App: "demo", Window: "1h"}, time.Date(2026, 11, 29, 18, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if len(view.RecentEvents) != 3 {
		t.Fatalf("expected 3 ingested events across rollover, got %d", len(view.RecentEvents))
	}
}

func TestPollCgroups(t *testing.T) {
	cgRoot := t.TempDir()
	unitDir := filepath.Join(cgRoot, "app-my-app-web-green.service")
	_ = os.MkdirAll(unitDir, 0o755)
	_ = os.WriteFile(filepath.Join(unitDir, "memory.current"), []byte("104857600\n"), 0o644)
	_ = os.WriteFile(filepath.Join(unitDir, "cpu.stat"), []byte("usage_usec 987654\nuser_usec 500000\n"), 0o644)
	_ = os.WriteFile(filepath.Join(unitDir, "memory.events"), []byte("low 0\noom 2\noom_kill 1\n"), 0o644)

	rows := PollCgroups(cgRoot, time.Now())
	if len(rows) != 1 {
		t.Fatalf("got %d cgroup rows, want 1", len(rows))
	}
	if rows[0].App != "my-app" || rows[0].MemoryBytes != 104857600 || rows[0].CPUUsageUsec != 987654 || rows[0].OOMKills != 1 {
		t.Fatalf("unexpected cgroup row: %+v", rows[0])
	}
}
