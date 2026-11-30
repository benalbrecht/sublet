package ingest

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/benalbrecht/sublet/stats/internal/store"
)

func TestParsersPIIHygieneFormatsAndDeployLines(t *testing.T) {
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

	// App name ending in "-blue" without slot suffix uses RouterName canonically.
	noSlotLine := `{"StartUTC":"2026-11-29T17:00:00Z","RouterName":"app-my-blue@file","ServiceName":"app-my-blue@file","DownstreamStatus":200,"Duration":1000000,"RequestMethod":"GET","RequestPath":"/","ClientHost":"203.0.113.42","request_User-Agent":"curl/8.0"}`
	row2, ok := ParseTraefikAccessLine(noSlotLine, hasher)
	if !ok || row2.App != "my-blue" || row2.Slot != "" || row2.UAClass != "bot" {
		t.Fatalf("unexpected app-my-blue parse: %+v (ok=%v)", row2, ok)
	}

	// Out-of-order midnight timestamps preserve per-day salt consistently.
	day1 := time.Date(2026, 11, 28, 23, 59, 59, 0, time.UTC)
	day2 := time.Date(2026, 11, 29, 0, 0, 1, 0, time.UTC)
	h1a := hasher.Hash("198.51.100.1", day1)
	h2 := hasher.Hash("198.51.100.1", day2)
	h1b := hasher.Hash("198.51.100.1", day1)
	if h1a != h1b || h1a == h2 {
		t.Fatalf("DailyHasher midnight out-of-order failed: day1a=%q day2=%q day1b=%q", h1a, h2, h1b)
	}

	// ParseDeployLine covers valid and invalid lines.
	depLine := `{"ts":"2026-11-29T17:02:00Z","event":"sublet.deploy","app":"my-app","image":"localhost/sublet-my-app:v2","git_sha":"abcdef1","strategy":"blue-green","slot_from":"blue","slot_to":"green","result":"error","error_stage":"healthcheck","duration_ms":910,"healthcheck_ms":300,"drain_ms":120}`
	dep, ok := ParseDeployLine(depLine)
	if !ok || dep.App != "my-app" || dep.Result != "error" || dep.ErrorStage != "healthcheck" || dep.DurationMS != 910 {
		t.Fatalf("unexpected ParseDeployLine: %+v (ok=%v)", dep, ok)
	}
	if _, ok := ParseDeployLine(`{"event":"sublet.deploy"}`); ok {
		t.Fatal("expected ParseDeployLine to reject missing app")
	}

	// Verify k8s-file JSON wide event + plain-text fallback + UTF-8 safe truncation.
	ev1, ok := ParseK8sLogLine("my-app", "web-green", `2026-11-29T17:01:00.123456Z stdout F {"event":"signup","level":"info","msg":"created user","plan":"pro"}`)
	if !ok || ev1.Event != "signup" || ev1.Message != "created user" || ev1.Level != "info" {
		t.Fatalf("unexpected json k8s event: %+v", ev1)
	}
	ev2, ok := ParseK8sLogLine("my-app", "web-green", `2026-11-29T17:01:01.000000Z stderr F panic: nil pointer dereference`)
	if !ok || ev2.Level != "error" || ev2.Message != "panic: nil pointer dereference" {
		t.Fatalf("unexpected plain stderr event: %+v", ev2)
	}
	longUTF8 := "2026-11-29T17:01:02Z stdout F " + strings.Repeat("🚀", 1500)
	ev3, ok := ParseK8sLogLine("my-app", "web-green", longUTF8)
	if !ok || !utf8.ValidString(ev3.Message) {
		t.Fatalf("truncated k8s log message produced invalid UTF-8")
	}
}

func TestTailerHandlesAllSourcesPartialLinesRotationAndTruncation(t *testing.T) {
	telDir := t.TempDir()
	_ = os.MkdirAll(filepath.Join(telDir, "traefik"), 0o750)
	_ = os.MkdirAll(filepath.Join(telDir, "apps", "demo"), 0o750)

	st, err := store.Open(t.Context(), ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	tailer, err := NewTailer(t.Context(), telDir, st)
	if err != nil {
		t.Fatal(err)
	}

	// Write access.log, deploys.jsonl, and k8s-file log (with a partial trailing line).
	accessFile := filepath.Join(telDir, "traefik", "access.log")
	_ = os.WriteFile(accessFile, []byte(
		`{"StartUTC":"2026-11-29T17:50:00Z","RouterName":"app-demo@file","ServiceName":"app-demo-blue@file","DownstreamStatus":200,"Duration":5000000,"RequestMethod":"GET","RequestPath":"/","ClientHost":"203.0.113.10","request_User-Agent":"Mozilla/5.0"}`+"\n",
	), 0o640)

	deploysFile := filepath.Join(telDir, "deploys.jsonl")
	_ = os.WriteFile(deploysFile, []byte(
		`{"ts":"2026-11-29T17:49:00Z","event":"sublet.deploy","app":"demo","git_sha":"1111111","strategy":"blue-green","slot_to":"blue","result":"ok","duration_ms":500}`+"\n",
	), 0o640)

	logFile := filepath.Join(telDir, "apps", "demo", "web-blue.log")
	_ = os.WriteFile(logFile, []byte("2026-11-29T17:50:00Z stdout F {\"event\":\"first\"}\n2026-11-29T17:50:01Z stdout F {\"event\":\"partial"), 0o640)

	changed, err := tailer.PollOnce(t.Context())
	if err != nil || !changed {
		t.Fatalf("first PollOnce = (%v, %v), want (true, nil)", changed, err)
	}

	// Complete the partial trailing line on the next write.
	f, err := os.OpenFile(logFile, os.O_WRONLY|os.O_APPEND, 0o640)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString("\"}\n")
	_ = f.Close()

	changed, err = tailer.PollOnce(t.Context())
	if err != nil || !changed {
		t.Fatalf("partial-completion PollOnce = (%v, %v), want (true, nil)", changed, err)
	}

	// Idle poll with no new data reports changed=false.
	changed, err = tailer.PollOnce(t.Context())
	if err != nil || changed {
		t.Fatalf("idle PollOnce = (%v, %v), want (false, nil)", changed, err)
	}

	// Simulate conmon max-size truncation rollover (same inode, smaller size).
	_ = os.WriteFile(logFile, []byte("2026-11-29T17:55:00Z stdout F {\"event\":\"after_trunc\"}\n"), 0o640)
	// Simulate logrotate inode rollover on access.log (rename old file + create new file so Linux doesn't recycle the freed inode).
	if err := os.Rename(accessFile, accessFile+".1"); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(accessFile, []byte(
		`{"StartUTC":"2026-11-29T17:56:00Z","RouterName":"app-demo@file","ServiceName":"app-demo-blue@file","DownstreamStatus":200,"Duration":6000000,"RequestMethod":"GET","RequestPath":"/v2","ClientHost":"203.0.113.11","request_User-Agent":"Mozilla/5.0"}`+"\n",
	), 0o640)

	changed, err = tailer.PollOnce(t.Context())
	if err != nil || !changed {
		t.Fatalf("post-rollover PollOnce = (%v, %v), want (true, nil)", changed, err)
	}

	view, err := st.QueryDashboard(t.Context(), store.Filter{App: "demo", Window: "1h"}, time.Date(2026, 11, 29, 18, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if len(view.RecentEvents) != 3 {
		t.Fatalf("expected 3 ingested app events across partial+rollover, got %d", len(view.RecentEvents))
	}
	if view.Summary.TotalRequests != 2 || view.Summary.DeployCount != 1 {
		t.Fatalf("expected 2 http requests + 1 deploy, got %+v", view.Summary)
	}
}

func TestPollCgroupsInjectiveUnitGrammar(t *testing.T) {
	if got := RootlessCgroupSlicePath(1002); got != "/sys/fs/cgroup/user.slice/user-1002.slice/user@1002.service/app.slice" {
		t.Fatalf("RootlessCgroupSlicePath = %q", got)
	}
	cgRoot := t.TempDir()
	// Verify injective parsing even when app name contains "-addon" and worker name contains "-addon-".
	for _, svc := range []string{
		"app_my-app_web-green.service",
		"app_foo-addon_worker-bar-addon-1.service",
		"unrelated.service",
	} {
		unitDir := filepath.Join(cgRoot, svc)
		_ = os.MkdirAll(unitDir, 0o755)
		_ = os.WriteFile(filepath.Join(unitDir, "memory.current"), []byte("104857600\n"), 0o644)
		_ = os.WriteFile(filepath.Join(unitDir, "cpu.stat"), []byte("usage_usec 987654\nuser_usec 500000\n"), 0o644)
		_ = os.WriteFile(filepath.Join(unitDir, "memory.events"), []byte("low 0\noom 2\noom_kill 1\n"), 0o644)
	}

	rows := PollCgroups(cgRoot, time.Now())
	if len(rows) != 2 {
		t.Fatalf("got %d cgroup rows, want 2: %+v", len(rows), rows)
	}
	gotApps := map[string]bool{}
	for _, r := range rows {
		gotApps[r.App] = true
		if r.MemoryBytes != 104857600 || r.CPUUsageUsec != 987654 || r.OOMKills != 1 {
			t.Fatalf("unexpected cgroup row: %+v", r)
		}
	}
	if !gotApps["my-app"] || !gotApps["foo-addon"] {
		t.Fatalf("unexpected extracted apps: %+v", gotApps)
	}
}
