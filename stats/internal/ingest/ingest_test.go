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
func TestClassifyUAUnknownAndDailyHasherRestartPersistence(t *testing.T) {
	if got := classifyUA(""); got != "unknown" {
		t.Fatalf("classifyUA(\"\") = %q, want unknown", got)
	}
	if got := classifyUA("   "); got != "unknown" {
		t.Fatalf("classifyUA(whitespace) = %q, want unknown", got)
	}
	line := `{"StartUTC":"2026-11-29T17:00:00Z","RouterName":"app-demo@file","ServiceName":"app-demo-blue@file","DownstreamStatus":200,"Duration":1000000,"RequestMethod":"GET","RequestPath":"/","ClientHost":"203.0.113.5"}`
	row, ok := ParseTraefikAccessLine(line, nil)
	if !ok || row.UAClass != "unknown" {
		t.Fatalf("empty UA row = (%+v, %v), want UAClass=unknown", row, ok)
	}

	// Verify DailyHasher salts survive Tailer/Store restart across UTC midnight boundaries.
	telDir := t.TempDir()
	_ = os.MkdirAll(filepath.Join(telDir, "traefik"), 0o750)
	accessPath := filepath.Join(telDir, "traefik", "access.log")
	dbPath := filepath.Join(t.TempDir(), "stats.duckdb")

	_ = os.WriteFile(accessPath, []byte(
		`{"StartUTC":"2026-11-28T23:59:59Z","RouterName":"app-demo@file","ServiceName":"app-demo-blue@file","DownstreamStatus":200,"Duration":1000000,"RequestMethod":"GET","RequestPath":"/d1","ClientHost":"203.0.113.5","request_User-Agent":"Mozilla/5.0"}`+"\n"+
			`{"StartUTC":"2026-11-29T00:00:01Z","RouterName":"app-demo@file","ServiceName":"app-demo-blue@file","DownstreamStatus":200,"Duration":1000000,"RequestMethod":"GET","RequestPath":"/d2","ClientHost":"203.0.113.5","request_User-Agent":"Mozilla/5.0"}`+"\n",
	), 0o640)

	st1, err := store.Open(t.Context(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t1, err := NewTailer(t.Context(), telDir, st1)
	if err != nil {
		t.Fatal(err)
	}
	if changed, err := t1.PollOnce(t.Context()); err != nil || !changed {
		t.Fatalf("t1 PollOnce = (%v, %v)", changed, err)
	}
	d1HashBefore := t1.Hasher.Hash("203.0.113.5", time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC))
	d2HashBefore := t1.Hasher.Hash("203.0.113.5", time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC))
	if d1HashBefore == d2HashBefore {
		t.Fatalf("expected distinct salts across UTC days, got %q", d1HashBefore)
	}
	if err := st1.Close(); err != nil {
		t.Fatal(err)
	}

	// Reopen DB + Tailer and verify both days' hashes match identically.
	st2, err := store.Open(t.Context(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st2.Close() })
	t2, err := NewTailer(t.Context(), telDir, st2)
	if err != nil {
		t.Fatal(err)
	}
	if got := t2.Hasher.Hash("203.0.113.5", time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)); got != d1HashBefore {
		t.Fatalf("day1 hash changed across restart: got %q want %q", got, d1HashBefore)
	}
	if got := t2.Hasher.Hash("203.0.113.5", time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)); got != d2HashBefore {
		t.Fatalf("day2 hash changed across restart: got %q want %q", got, d2HashBefore)
	}
}

func TestTailerMultiChunkLogrotateDrainWithTrailingPartialLine(t *testing.T) {
	telDir := t.TempDir()
	_ = os.MkdirAll(filepath.Join(telDir, "traefik"), 0o750)
	accessPath := filepath.Join(telDir, "traefik", "access.log")

	st, err := store.Open(t.Context(), ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	tailer, err := NewTailer(t.Context(), telDir, st)
	if err != nil {
		t.Fatal(err)
	}

	// Seed initial line so tailer records the original inode & offset.
	lineTemplate := `{"StartUTC":"2026-11-29T17:50:00Z","RouterName":"app-demo@file","ServiceName":"app-demo-blue@file","DownstreamStatus":200,"Duration":1000000,"RequestMethod":"GET","RequestPath":"/p","ClientHost":"203.0.113.1","request_User-Agent":"Mozilla/5.0"}` + "\n"
	if err := os.WriteFile(accessPath, []byte(lineTemplate), 0o640); err != nil {
		t.Fatal(err)
	}
	if changed, err := tailer.PollOnce(t.Context()); err != nil || !changed {
		t.Fatalf("seed PollOnce = (%v, %v)", changed, err)
	}
	oldInode := tailer.offsets[accessPath].Inode

	// Append > 4 MiB of complete lines PLUS an incomplete trailing line without '\n',
	// then rotate access.log -> access.log.1 and create a new access.log with 3 fresh lines.
	unreadLines := (maxTailBytesPerFileRun / len(lineTemplate)) + 500
	var bigBuf strings.Builder
	bigBuf.Grow(unreadLines*len(lineTemplate) + 64)
	for range unreadLines {
		bigBuf.WriteString(lineTemplate)
	}
	bigBuf.WriteString(`{"StartUTC":"2026-11-29T17:50:01Z","truncated_no_newline":true`)

	f, err := os.OpenFile(accessPath, os.O_WRONLY|os.O_APPEND, 0o640)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(bigBuf.String()); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	_ = f.Close()

	if err := os.Rename(accessPath, accessPath+".1"); err != nil {
		t.Fatal(err)
	}
	const newFileLines = 3
	if err := os.WriteFile(accessPath, []byte(strings.Repeat(lineTemplate, newFileLines)), 0o640); err != nil {
		t.Fatal(err)
	}

	// Poll 1: hits the 4 MiB per-run budget on access.log.1; cursor MUST remain on oldInode.
	changed, err := tailer.PollOnce(t.Context())
	if err != nil || !changed {
		t.Fatalf("drain chunk 1 PollOnce = (%v, %v)", changed, err)
	}
	if tailer.offsets[accessPath].Inode != oldInode {
		t.Fatalf("expected cursor to stay on old inode %d while draining >4MiB .1, got %d", oldInode, tailer.offsets[accessPath].Inode)
	}

	// Poll 2: finishes draining .1 (ignoring the immutable partial trailing line without spinning),
	// transitions cleanly to the new inode, and drains the 3 lines from the new access.log.
	changed, err = tailer.PollOnce(t.Context())
	if err != nil || !changed {
		t.Fatalf("drain chunk 2 PollOnce = (%v, %v)", changed, err)
	}
	if tailer.offsets[accessPath].Inode == oldInode {
		t.Fatalf("expected cursor to transition off old inode %d after finishing .1 with trailing partial line", oldInode)
	}

	// Poll 3: must be completely idle (no infinite loop on trailing partial line in .1).
	changed, err = tailer.PollOnce(t.Context())
	if err != nil || changed {
		t.Fatalf("post-drain idle PollOnce = (%v, %v), want (false, nil)", changed, err)
	}

	wantTotal := int64(1 + unreadLines + newFileLines)
	view, err := st.QueryDashboard(t.Context(), store.Filter{App: "demo", Window: "1h"}, time.Date(2026, 11, 29, 18, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if view.Summary.TotalRequests != wantTotal {
		t.Fatalf("TotalRequests = %d, want %d (zero loss across >4MiB rotation)", view.Summary.TotalRequests, wantTotal)
	}
}

func TestTailerRollbackPreservesOffsetsAndCRIPartials(t *testing.T) {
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

	accessPath := filepath.Join(telDir, "traefik", "access.log")
	_ = os.WriteFile(accessPath, []byte(
		`{"StartUTC":"2026-11-29T17:50:00Z","RouterName":"app-demo@file","ServiceName":"app-demo-blue@file","DownstreamStatus":200,"Duration":2000000,"RequestMethod":"GET","RequestPath":"/","ClientHost":"203.0.113.9","request_User-Agent":"Mozilla/5.0"}`+"\n",
	), 0o640)
	logPath := filepath.Join(telDir, "apps", "demo", "web-blue.log")
	_ = os.WriteFile(logPath, []byte(
		"2026-11-29T17:50:00Z stdout P {\"event\":\"split\",\n"+
			"2026-11-29T17:50:00Z stdout F \"msg\":\"reassembled\"}\n"+
			"2026-11-29T17:50:01Z stdout P {\"event\":\"pending\"\n",
	), 0o640)

	st.SetBeforeCommitHook(func() error { return os.ErrDeadlineExceeded })
	if _, err := tailer.PollOnce(t.Context()); err == nil {
		t.Fatal("expected PollOnce to fail on injected commit error")
	}
	if len(tailer.offsets) != 0 || len(tailer.partials) != 0 {
		t.Fatalf("rollback must not advance in-memory state: offsets=%+v partials=%+v", tailer.offsets, tailer.partials)
	}

	// Retry cleanly: exact 1 http request, 1 completed CRI event, 1 buffered partial.
	st.SetBeforeCommitHook(nil)
	if changed, err := tailer.PollOnce(t.Context()); err != nil || !changed {
		t.Fatalf("retry PollOnce = (%v, %v)", changed, err)
	}
	if !tailer.partials[logPath].HasPending() {
		t.Fatal("expected trailing CRI P chunk buffered after commit")
	}

	// Complete the second CRI event on next write.
	f, err := os.OpenFile(logPath, os.O_WRONLY|os.O_APPEND, 0o640)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString("2026-11-29T17:50:01Z stdout F ,\"msg\":\"second\"}\n")
	_ = f.Close()

	if changed, err := tailer.PollOnce(t.Context()); err != nil || !changed {
		t.Fatalf("second PollOnce = (%v, %v)", changed, err)
	}
	view, err := st.QueryDashboard(t.Context(), store.Filter{App: "demo", Window: "1h"}, time.Date(2026, 11, 29, 18, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if view.Summary.TotalRequests != 1 || len(view.RecentEvents) != 2 {
		t.Fatalf("unexpected counts after rollback+retry: requests=%d events=%d", view.Summary.TotalRequests, len(view.RecentEvents))
	}
}

func TestParseK8sLargeJSONCRIReassemblyAndRecursiveRedaction(t *testing.T) {
	bigMsg := strings.Repeat("x", 5000)
	payload := `{"event":"auth.login","level":"WARN","message":"` + bigMsg + `","password":"p1","nested":{"api-key":"k1","API_KEY":"k2","deep":[{"access_token":"t1","Set-Cookie":"sid=abc","safe":"keepme"}]},"Authorization":"Bearer xyz","cookie":"c1","secret":"s1","token":"t2"}`
	if len(payload) <= maxLogBodyLen {
		t.Fatalf("test payload must exceed 4096 bytes, got %d", len(payload))
	}

	var asm K8sAssembler
	part1 := payload[:2000]
	part2 := payload[2000:4500]
	part3 := payload[4500:]

	if rows := asm.Push("demo", "web-blue", "2026-11-29T17:50:00Z stdout P "+part1); len(rows) != 0 {
		t.Fatalf("P chunk 1 should not emit rows, got %d", len(rows))
	}
	if rows := asm.Push("demo", "web-blue", "2026-11-29T17:50:00Z stdout P "+part2); len(rows) != 0 {
		t.Fatalf("P chunk 2 should not emit rows, got %d", len(rows))
	}
	rows := asm.Push("demo", "web-blue", "2026-11-29T17:50:00Z stdout F "+part3)
	if len(rows) != 1 {
		t.Fatalf("final F chunk emitted %d rows, want 1", len(rows))
	}
	row := rows[0]
	if row.Event != "auth.login" || row.Level != "warn" {
		t.Fatalf("JSON fields lost on >4KiB payload: event=%q level=%q", row.Event, row.Level)
	}
	if len(row.Message) != maxLogBodyLen {
		t.Fatalf("Message len = %d, want truncated to %d", len(row.Message), maxLogBodyLen)
	}
	for _, secret := range []string{"p1", "k1", "k2", "t1", "sid=abc", "Bearer xyz", "c1", "s1", "t2"} {
		if strings.Contains(row.Attrs, secret) {
			t.Errorf("secret %q leaked into Attrs: %s", secret, row.Attrs)
		}
	}
	if !strings.Contains(row.Attrs, "keepme") || !strings.Contains(row.Attrs, redactedValue) {
		t.Fatalf("unexpected Attrs redaction result: %s", row.Attrs)
	}

	// Oversized serialized Attrs (>8 KiB) must be capped cleanly to valid JSON.
	hugeAttrs := `{"event":"huge","msg":"ok","blob":"` + strings.Repeat("a", maxSerializedAttrsBytes+1000) + `"}`
	hugeRow, ok := ParseK8sLogLine("demo", "web-blue", "2026-11-29T17:50:02Z stdout F "+hugeAttrs)
	if !ok || hugeRow.Event != "huge" || hugeRow.Message != "ok" || hugeRow.Attrs != `{"_truncated":true}` {
		t.Fatalf("oversized attrs handling failed: %+v (ok=%v)", hugeRow, ok)
	}

	// Structured JSON without message/msg/event must still redact row.Message (never retain raw JSON body).
	noMsgJSON := `{"level":"info","authorization":"Bearer super-secret-jwt","password":"hunter2","user":"alice"}`
	noMsgRow, ok := ParseK8sLogLine("demo", "web-blue", "2026-11-29T17:50:03Z stdout F "+noMsgJSON)
	if !ok {
		t.Fatal("expected valid row for JSON log without message/msg/event")
	}
	for _, secret := range []string{"super-secret-jwt", "hunter2"} {
		if strings.Contains(noMsgRow.Message, secret) {
			t.Fatalf("row.Message leaked unredacted JSON secret %q: %s", secret, noMsgRow.Message)
		}
		if strings.Contains(noMsgRow.Attrs, secret) {
			t.Fatalf("row.Attrs leaked secret %q: %s", secret, noMsgRow.Attrs)
		}
	}
	if !strings.Contains(noMsgRow.Message, "[REDACTED]") {
		t.Fatalf("expected [REDACTED] in row.Message, got %q", noMsgRow.Message)
	}
}

func TestPropertyCRIChunkingAndRecursiveRedaction(t *testing.T) {
	sensitiveKeys := []string{
		"password", "Password", "SECRET", "token", "Authorization",
		"api_key", "api-key", "apiKey", "access_token", "access-token",
		"cookie", "set_cookie", "Set-Cookie",
	}
	for trial := range 150 {
		secretVal := "SENSITIVE_VALUE_" + string(rune('A'+(trial%26))) + "_" + strings.Repeat("Z", (trial%7)+3)
		keyA := sensitiveKeys[trial%len(sensitiveKeys)]
		keyB := sensitiveKeys[(trial*3+1)%len(sensitiveKeys)]
		keyC := sensitiveKeys[(trial*5+2)%len(sensitiveKeys)]
		msgLen := (trial * 73) % 6000
		msg := strings.Repeat("m", msgLen)

		rawJSON := `{"event":"ev.` + string(rune('a'+(trial%26))) + `","level":"INFO","msg":"` + msg + `","` + keyA + `":"` + secretVal + `","nested":{"` + keyB + `":"` + secretVal + `","items":[{"` + keyC + `":"` + secretVal + `","ok":true}]}}`

		// Split rawJSON into 1..6 CRI P chunks + terminating F chunk.
		nChunks := (trial % 6) + 1
		var asm K8sAssembler
		var emitted []store.AppEventRow
		step := max(1, len(rawJSON)/nChunks)
		pos := 0
		for pos < len(rawJSON) {
			end := min(len(rawJSON), pos+step)
			tag := "P"
			if end == len(rawJSON) {
				tag = "F"
			}
			emitted = append(emitted, asm.Push("demo", "web-blue", "2026-11-29T17:50:00Z stdout "+tag+" "+rawJSON[pos:end])...)
			pos = end
		}
		if len(emitted) != 1 {
			t.Fatalf("trial %d: emitted %d rows, want 1", trial, len(emitted))
		}
		got := emitted[0]
		if got.Event != "ev."+string(rune('a'+(trial%26))) {
			t.Fatalf("trial %d: Event = %q", trial, got.Event)
		}
		if len(got.Message) > maxLogBodyLen || !utf8.ValidString(got.Message) {
			t.Fatalf("trial %d: invalid Message len=%d", trial, len(got.Message))
		}
		if len(got.Attrs) > maxSerializedAttrsBytes {
			t.Fatalf("trial %d: Attrs exceeded cap: %d", trial, len(got.Attrs))
		}
		if strings.Contains(got.Attrs, secretVal) || strings.Contains(got.Message, secretVal) {
			t.Fatalf("trial %d: secret leaked! attrs=%s", trial, got.Attrs)
		}
	}
}

func TestTailerBlocksSymlinkEscapeAndRedactsCompoundSecretKeys(t *testing.T) {
	// 1. Compound secret JSON keys must be redacted while non-secret keys remain intact.
	line := `2026-11-29T17:50:00Z stdout F {"event":"cfg","DB_PASSWORD":"pw1","STRIPE_SECRET_KEY":"sk1","API_TOKEN":"tk1","DATABASE_URL":"postgres://u:p@h/db","token_count":42}`
	row, ok := ParseK8sLogLine("demo", "web-blue", line)
	if !ok {
		t.Fatal("ParseK8sLogLine returned false")
	}
	for _, secret := range []string{"pw1", "sk1", "tk1", "postgres://u:p@h/db"} {
		if strings.Contains(row.Attrs, secret) {
			t.Errorf("compound secret %q leaked into Attrs: %s", secret, row.Attrs)
		}
	}
	if !strings.Contains(row.Attrs, `"token_count":42`) {
		t.Errorf("non-secret key token_count was unexpectedly redacted: %s", row.Attrs)
	}

	// 2. Symlink inside telemetry/apps/<app>/ pointing outside telemetry/ must NOT be followed.
	outside := filepath.Join(t.TempDir(), "host-secret.log")
	if err := os.WriteFile(outside, []byte("2026-11-29T17:50:00Z stdout F leaked-outside-file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	telDir := t.TempDir()
	appDir := filepath.Join(telDir, "apps", "demo")
	if err := os.MkdirAll(appDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(appDir, "web-blue.log")); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(t.Context(), ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	tailer, err := NewTailer(t.Context(), telDir, st)
	if err != nil {
		t.Fatal(err)
	}
	changed, err := tailer.PollOnce(t.Context())
	if err != nil {
		t.Fatalf("PollOnce: %v", err)
	}
	if changed {
		t.Fatal("expected Tailer to ignore symlink escaping telemetry/")
	}
}

func TestParseTraefikAppAndSlotMultiRoute(t *testing.T) {
	cases := []struct {
		svc      string
		rtr      string
		wantApp  string
		wantSlot string
	}{
		{"app-minio_0-blue@file", "app-minio_0@file", "minio", "blue"},
		{"app-minio_0-blue@file", "app-minio_0-internal@file", "minio", "blue"},
		{"app-minio_1-green@file", "app-minio_1@file", "minio", "green"},
		{"app-minio_1-green@file", "app-minio_1-internal@file", "minio", "green"},
		{"app-my-blue_0-green@file", "app-my-blue_0@file", "my-blue", "green"},
		{"app-minio_1-maint@file", "app-minio_1@file", "minio", ""},
		{"app-minio_0-blue@file", "", "minio", "blue"},
		{"app-minio_1-green@file", "", "minio", "green"},
	}
	for _, tc := range cases {
		app, slot := parseTraefikAppAndSlot(tc.svc, tc.rtr)
		if app != tc.wantApp || slot != tc.wantSlot {
			t.Errorf("parseTraefikAppAndSlot(%q, %q) = (%q, %q), want (%q, %q)", tc.svc, tc.rtr, app, slot, tc.wantApp, tc.wantSlot)
		}
	}
}
