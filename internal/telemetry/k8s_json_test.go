package telemetry

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestK8sLogJoinerTable(t *testing.T) {
	const (
		ts1 = "2026-12-07T15:00:00.000000001Z"
		ts2 = "2026-12-07T15:00:00.000000002Z"
		ts3 = "2026-12-07T15:00:00.000000003Z"
		ts4 = "2026-12-07T15:00:00.000000004Z"
	)

	type inputLine struct {
		service string
		raw     string
	}
	tests := []struct {
		name       string
		maxPartial int
		inputs     []inputLine
		want       []LogRecord
	}{
		{
			name: "single F line stdout and stderr",
			inputs: []inputLine{
				{"web-blue", ts1 + " stdout F hello world\n"},
				{"web-blue", ts2 + " stderr F boom\n"},
			},
			want: []LogRecord{
				{Timestamp: ts1, Stream: "stdout", Service: "web-blue", Line: "hello world"},
				{Timestamp: ts2, Stream: "stderr", Service: "web-blue", Line: "boom"},
			},
		},
		{
			name: "multi-chunk P+P+F joins with first timestamp",
			inputs: []inputLine{
				{"web-blue", ts1 + " stdout P part1-\n"},
				{"web-blue", ts2 + " stdout P part2-\n"},
				{"web-blue", ts3 + " stdout F part3\n"},
			},
			want: []LogRecord{
				{Timestamp: ts1, Stream: "stdout", Service: "web-blue", Line: "part1-part2-part3"},
			},
		},
		{
			name: "interleaved stdout and stderr partials buffer independently",
			inputs: []inputLine{
				{"web-blue", ts1 + " stdout P out-1 \n"},
				{"web-blue", ts2 + " stderr P err-1 \n"},
				{"web-blue", ts3 + " stdout F out-2\n"},
				{"web-blue", ts4 + " stderr F err-2\n"},
			},
			want: []LogRecord{
				{Timestamp: ts1, Stream: "stdout", Service: "web-blue", Line: "out-1 out-2"},
				{Timestamp: ts2, Stream: "stderr", Service: "web-blue", Line: "err-1 err-2"},
			},
		},
		{
			name: "interleaved services buffer independently",
			inputs: []inputLine{
				{"web-blue", ts1 + " stdout P blue-a\n"},
				{"web-green", ts2 + " stdout P green-a\n"},
				{"web-green", ts3 + " stdout F -b\n"},
				{"web-blue", ts4 + " stdout F -b\n"},
			},
			want: []LogRecord{
				{Timestamp: ts2, Stream: "stdout", Service: "web-green", Line: "green-a-b"},
				{Timestamp: ts1, Stream: "stdout", Service: "web-blue", Line: "blue-a-b"},
			},
		},
		{
			name: "dangling P flushed on EOF in deterministic order",
			inputs: []inputLine{
				{"web-blue", ts1 + " stdout P unfinished-out\n"},
				{"web-blue", ts2 + " stderr P unfinished-err\n"},
			},
			want: []LogRecord{
				{Timestamp: ts1, Stream: "stdout", Service: "web-blue", Line: "unfinished-out"},
				{Timestamp: ts2, Stream: "stderr", Service: "web-blue", Line: "unfinished-err"},
			},
		},
		{
			name: "empty message with and without trailing space",
			inputs: []inputLine{
				{"web-blue", ts1 + " stdout F \n"},
				{"web-blue", ts2 + " stderr F\n"},
			},
			want: []LogRecord{
				{Timestamp: ts1, Stream: "stdout", Service: "web-blue", Line: ""},
				{Timestamp: ts2, Stream: "stderr", Service: "web-blue", Line: ""},
			},
		},
		{
			name: "malformed and non-k8s fallback lines preserve raw text",
			inputs: []inputLine{
				{"web-blue", "plain non-k8s line\n"},
				{"web-blue", "not-a-timestamp stdout F hello\n"},
				{"web-blue", ts1 + " weirdstream F hello\n"},
				{"web-blue", ts1 + " stdout X badtag\n"},
			},
			want: []LogRecord{
				{Service: "web-blue", Line: "plain non-k8s line"},
				{Service: "web-blue", Line: "not-a-timestamp stdout F hello"},
				{Service: "web-blue", Line: ts1 + " weirdstream F hello"},
				{Service: "web-blue", Line: ts1 + " stdout X badtag"},
			},
		},
		{
			name:       "per-partial byte cap bounds memory and flushes UTF-8 safely",
			maxPartial: 8,
			inputs: []inputLine{
				{"web-blue", ts1 + " stdout P 123456\n"},
				{"web-blue", ts2 + " stdout P 7890ab\n"},
				{"web-blue", ts3 + " stdout F cd\n"},
			},
			want: []LogRecord{
				{Timestamp: ts1, Stream: "stdout", Service: "web-blue", Line: "12345678"},
				{Timestamp: ts2, Stream: "stdout", Service: "web-blue", Line: "90abcd"},
			},
		},
		{
			name:       "per-partial byte cap splits cleanly on multi-byte UTF-8 rune boundary",
			maxPartial: 5,
			inputs: []inputLine{
				{"web-blue", ts1 + " stdout P abc\n"},
				{"web-blue", ts2 + " stdout P éé\n"}, // each 'é' is 2 bytes: abc (3) + é (2) = 5, remainder é (2)
				{"web-blue", ts3 + " stdout F !\n"},
			},
			want: []LogRecord{
				{Timestamp: ts1, Stream: "stdout", Service: "web-blue", Line: "abcé"},
				{Timestamp: ts2, Stream: "stdout", Service: "web-blue", Line: "é!"},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			j := NewK8sLogJoiner(tc.maxPartial)
			var got []LogRecord
			for _, in := range tc.inputs {
				got = append(got, j.Push(in.service, in.raw)...)
			}
			got = append(got, j.Flush()...)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %+v\nwant %+v", got, tc.want)
			}
		})
	}
}

func TestReadTrailingLogRecordsCountsLogicalLines(t *testing.T) {
	const (
		ts1 = "2026-12-07T15:00:01Z"
		ts2 = "2026-12-07T15:00:02Z"
		ts3 = "2026-12-07T15:00:03Z"
		ts4 = "2026-12-07T15:00:04Z"
		ts5 = "2026-12-07T15:00:05Z"
		ts6 = "2026-12-07T15:00:06Z"
	)
	// 6 raw lines -> 3 logical records (first is F, second is P+P+F, third is P+F).
	// Asking for maxRecords=2 must return logical records 2 and 3 in full (NOT raw last 2 lines).
	raw := strings.Join([]string{
		ts1 + " stdout F first",
		ts2 + " stdout P second-a-",
		ts3 + " stdout P second-b-",
		ts4 + " stdout F second-c",
		ts5 + " stderr P third-a-",
		ts6 + " stderr F third-b",
	}, "\n") + "\n"

	got, err := ReadTrailingLogRecords(strings.NewReader(raw), "web-blue", 2)
	if err != nil {
		t.Fatalf("ReadTrailingLogRecords: %v", err)
	}
	want := []LogRecord{
		{Timestamp: ts2, Stream: "stdout", Service: "web-blue", Line: "second-a-second-b-second-c"},
		{Timestamp: ts5, Stream: "stderr", Service: "web-blue", Line: "third-a-third-b"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}
}

type syncBuf struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

func decodeJSONLLines(t *testing.T, raw string) []LogRecord {
	t.Helper()
	var out []LogRecord
	for line := range strings.SplitSeq(strings.TrimSpace(raw), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var rec LogRecord
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("invalid JSONL line %q: %v", line, err)
		}
		out = append(out, rec)
	}
	return out
}

func waitForJSONLCount(t *testing.T, buf *syncBuf, want int) []LogRecord {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		recs := decodeJSONLLines(t, buf.String())
		if len(recs) >= want {
			return recs
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %d JSONL records; got:\n%s", want, buf.String())
	return nil
}

func TestFollowAppLogsJSONPartialAcrossWrites(t *testing.T) {
	dir := t.TempDir()
	store, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	logPath, err := store.EnsureAppLogFile("demo", "worker-default.log")
	if err != nil {
		t.Fatal(err)
	}

	const (
		ts1 = "2026-12-07T15:10:00.000000001Z"
		ts2 = "2026-12-07T15:10:00.000000002Z"
		ts3 = "2026-12-07T15:10:00.000000003Z"
	)
	// Start file with one completed line plus an in-flight P partial.
	initial := ts1 + " stdout F booted\n" + ts2 + " stdout P chunk1-"
	if err := os.WriteFile(logPath, []byte(initial+"\n"), 0o640); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	out := &syncBuf{}
	done := make(chan error, 1)
	go func() {
		done <- store.FollowAppLogsJSON(ctx, "demo", "worker-default", 10, 15*time.Millisecond, out)
	}()

	// Wait for the initial F record; the in-flight P chunk must NOT emit prematurely.
	waitForJSONLCount(t, out, 1)
	time.Sleep(60 * time.Millisecond)
	recs := decodeJSONLLines(t, out.String())
	if len(recs) != 1 || recs[0].Line != "booted" || recs[0].Service != "worker-default" {
		t.Fatalf("expected only booted record before F arrives, got %+v", recs)
	}

	// Append the matching F chunk; should emit exactly one joined JSONL record.
	f, err := os.OpenFile(logPath, os.O_WRONLY|os.O_APPEND, 0o640)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(ts3 + " stdout F chunk2\n"); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	_ = f.Close()

	recs = waitForJSONLCount(t, out, 2)
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("FollowAppLogsJSON: %v", err)
	}

	want := []LogRecord{
		{Timestamp: ts1, Stream: "stdout", Service: "worker-default", Line: "booted"},
		{Timestamp: ts2, Stream: "stdout", Service: "worker-default", Line: "chunk1-chunk2"},
	}
	if !reflect.DeepEqual(recs, want) {
		t.Fatalf("got %+v\nwant %+v", recs, want)
	}
}

func TestFollowWebLogsJSONSlotSwitchPreservesService(t *testing.T) {
	dir := t.TempDir()
	store, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	bluePath, err := store.EnsureAppLogFile("demo", "web-blue.log")
	if err != nil {
		t.Fatal(err)
	}
	const (
		ts1 = "2026-12-07T15:20:01Z"
		ts2 = "2026-12-07T15:20:02Z"
		ts3 = "2026-12-07T15:20:03Z"
		ts4 = "2026-12-07T15:20:04Z"
	)
	if err := os.WriteFile(bluePath, []byte(ts1+" stdout F blue-ready\n"), 0o640); err != nil {
		t.Fatal(err)
	}

	var activeSlot atomic.Pointer[string]
	activeSlot.Store(new("blue"))

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	out := &syncBuf{}
	done := make(chan error, 1)
	go func() {
		done <- store.FollowWebLogs(ctx, WebLogFollow{
			App:          "demo",
			InitialLines: 10,
			PollInterval: 15 * time.Millisecond,
			IdleTimeout:  200 * time.Millisecond,
			ResolveSlot:  func() (string, error) { return *activeSlot.Load(), nil },
			JSON:         true,
		}, out)
	}()

	waitForJSONLCount(t, out, 1)

	// Start green candidate while blue is still active (both slots emitting simultaneously!).
	greenPath := filepath.Join(dir, "apps", "demo", "web-green.log")
	if err := os.WriteFile(greenPath, []byte(ts2+" stdout P green-\n"+ts3+" stdout F live\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	// Also append another blue line during overlap to verify no "[blue] " text prefix corrupts JSONL.
	bf, err := os.OpenFile(bluePath, os.O_WRONLY|os.O_APPEND, 0o640)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = bf.WriteString(ts4 + " stderr F blue-draining\n")
	_ = bf.Close()

	activeSlot.Store(new("green"))

	recs := waitForJSONLCount(t, out, 3)
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("FollowWebLogs JSON: %v", err)
	}

	if strings.Contains(out.String(), "[blue]") || strings.Contains(out.String(), "[green]") {
		t.Fatalf("text slot prefix leaked into JSONL output:\n%s", out.String())
	}

	byService := map[string][]string{}
	for _, r := range recs {
		byService[r.Service] = append(byService[r.Service], r.Stream+":"+r.Line)
	}
	if !reflect.DeepEqual(byService["web-blue"], []string{"stdout:blue-ready", "stderr:blue-draining"}) {
		t.Fatalf("web-blue records = %v", byService["web-blue"])
	}
	if !reflect.DeepEqual(byService["web-green"], []string{"stdout:green-live"}) {
		t.Fatalf("web-green records = %v", byService["web-green"])
	}
}

func TestReadAppLogsJoinsK8sPartialsInTextMode(t *testing.T) {
	dir := t.TempDir()
	store, err := Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	logPath := filepath.Join(dir, "apps", "pyapp", "web-blue.log")
	if err := os.MkdirAll(filepath.Dir(logPath), 0o750); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	const (
		ts1 = "2026-12-08T00:04:59.361198717+00:00"
		ts2 = "2026-12-08T00:04:59.378255742+00:00"
		ts3 = "2026-12-08T00:04:59.378291982+00:00"
	)
	content := strings.Join([]string{
		ts1 + " stdout F listening on :8080",
		ts2 + ` stdout P 192.168.0.60 - "GET / HTTP/1.1" 200 -`,
		ts3 + " stdout F ",
		"plain fallback line",
	}, "\n") + "\n"
	if err := os.WriteFile(logPath, []byte(content), 0o640); err != nil {
		t.Fatalf("write: %v", err)
	}

	got, err := store.ReadAppLogs("pyapp", "web-blue", 10)
	if err != nil {
		t.Fatalf("ReadAppLogs: %v", err)
	}
	want := []string{
		ts1 + " stdout listening on :8080",
		ts2 + ` stdout 192.168.0.60 - "GET / HTTP/1.1" 200 -`,
		"plain fallback line",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ReadAppLogs:\n got=%q\nwant=%q", got, want)
	}
}
