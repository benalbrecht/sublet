package telemetry

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestRecordAndReadDeploys(t *testing.T) {
	dir := t.TempDir()
	store, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	// Empty store returns empty slice cleanly.
	got, err := store.ReadDeploys("", 10)
	if err != nil || len(got) != 0 {
		t.Fatalf("empty ReadDeploys = (%v, %v), want empty", got, err)
	}

	t0 := time.Date(2026, 11, 29, 15, 0, 0, 0, time.UTC)
	events := []DeployEvent{
		{
			Timestamp:           t0,
			App:                 "alpha",
			Image:               "localhost/sublet-alpha:v1",
			Strategy:            "blue-green",
			SlotTo:              "blue",
			Result:              "ok",
			DurationMS:          1200,
			DaemonReloadMS:      115,
			HealthcheckMS:       310,
			HealthcheckAttempts: 2,
		},
		{
			Timestamp:  t0.Add(time.Minute),
			App:        "beta",
			Image:      "localhost/sublet-beta:v1",
			Strategy:   "recreate",
			SlotTo:     "blue",
			Result:     "error",
			ErrorStage: "healthcheck",
			Error:      "line1\nline2\r\n" + strings.Repeat("x", 600),
			DurationMS: 500,
		},
		{
			Timestamp:     t0.Add(2 * time.Minute),
			App:           "alpha",
			Image:         "localhost/sublet-alpha:v2",
			Strategy:      "blue-green",
			SlotFrom:      "blue",
			SlotTo:        "green",
			Result:        "ok",
			DurationMS:    1850,
			DrainMS:       420,
			SecretsPruned: 1,
		},
	}

	for _, ev := range events {
		if err := store.RecordDeploy(ev); err != nil {
			t.Fatalf("RecordDeploy(%s): %v", ev.App, err)
		}
	}

	// All events returned newest-first.
	all, err := store.ReadDeploys("", 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 3 {
		t.Fatalf("len(all) = %d, want 3", len(all))
	}
	if all[0].Image != "localhost/sublet-alpha:v2" || all[2].Image != "localhost/sublet-alpha:v1" {
		t.Fatalf("unexpected ordering: %+v", all)
	}

	// Error message is single-line and bounded.
	if strings.ContainsAny(all[1].Error, "\r\n") || len(all[1].Error) > maxErrorLength+3 {
		t.Fatalf("error was not sanitized/bounded: len=%d val=%q", len(all[1].Error), all[1].Error)
	}

	// Filter by app + limit.
	alphaOnly, err := store.ReadDeploys("alpha", 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(alphaOnly) != 1 || alphaOnly[0].SlotTo != "green" || alphaOnly[0].SecretsPruned != 1 {
		t.Fatalf("filtered ReadDeploys = %+v", alphaOnly)
	}
}

func TestRecordDeployConcurrent(t *testing.T) {
	dir := t.TempDir()
	store, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	var wg sync.WaitGroup
	for i := range 16 {
		wg.Go(func() {
			if err := store.RecordDeploy(DeployEvent{
				App:        "app-1",
				Result:     "ok",
				DurationMS: int64(100 + i),
			}); err != nil {
				t.Errorf("concurrent RecordDeploy failed: %v", err)
			}
		})
	}
	wg.Wait()

	got, err := store.ReadDeploys("app-1", 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 16 {
		t.Fatalf("got %d events, want 16", len(got))
	}
}

func TestEnsureAppLogFileAndValidation(t *testing.T) {
	dir := t.TempDir()
	store, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	p, err := store.EnsureAppLogFile("myapp", "web-blue.log")
	if err != nil {
		t.Fatalf("EnsureAppLogFile failed: %v", err)
	}
	if p != filepath.Join(dir, "apps", "myapp", "web-blue.log") {
		t.Fatalf("unexpected path %q", p)
	}
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if mode := fi.Mode().Perm(); mode != 0o640 {
		t.Fatalf("log file mode = %o, want 0640", mode)
	}

	for _, bad := range []string{"../escape.log", "a/b.log", "nope.txt", ""} {
		if _, err := store.EnsureAppLogFile("myapp", bad); err == nil {
			t.Errorf("expected error for bad log filename %q", bad)
		}
	}
	if _, err := store.EnsureAppLogFile("../bad", "web-blue.log"); err == nil {
		t.Error("expected error for bad app name")
	}

	// Empty log file returns nil lines cleanly (no phantom blank line).
	emptyLines, err := store.ReadAppLogs("myapp", "web-blue", 10)
	if err != nil || len(emptyLines) != 0 {
		t.Fatalf("ReadAppLogs empty = (%v, %v), want empty", emptyLines, err)
	}
	if err := os.WriteFile(p, []byte("l1\nl2\nl3\nl4\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	tail, err := store.ReadAppLogs("myapp", "web-blue", 2)
	if err != nil || len(tail) != 2 || tail[0] != "l3" || tail[1] != "l4" {
		t.Fatalf("ReadAppLogs tail = (%v, %v), want [l3 l4]", tail, err)
	}

	// UTF-8 multibyte error message truncation must remain valid UTF-8 for encoding/json/v2.
	if err := store.RecordDeploy(DeployEvent{
		App:    "myapp",
		Result: "error",
		Error:  strings.Repeat("🚀", 200),
	}); err != nil {
		t.Fatalf("RecordDeploy with long multi-byte UTF-8 error failed: %v", err)
	}

	// Secret-shaped values in error/stderr must be scrubbed before persisting to deploys.jsonl.
	if err := store.RecordDeploy(DeployEvent{
		App:    "myapp",
		Result: "error",
		Error:  "dial postgres://appuser:supersecret@db:5432/prod failed; Authorization: Bearer eyJtopsecret DB_PASSWORD=hunter2 API_TOKEN=tok123",
	}); err != nil {
		t.Fatalf("RecordDeploy secret scrub: %v", err)
	}
	evs, err := store.ReadDeploys("myapp", 1)
	if err != nil || len(evs) != 1 {
		t.Fatalf("ReadDeploys = (%v, %v)", evs, err)
	}
	for _, leaked := range []string{"supersecret", "eyJtopsecret", "hunter2", "tok123"} {
		if strings.Contains(evs[0].Error, leaked) {
			t.Fatalf("persisted deploy error leaked secret %q: %q", leaked, evs[0].Error)
		}
	}
	if !strings.Contains(evs[0].Error, "[REDACTED]") {
		t.Fatalf("expected [REDACTED] markers in scrubbed error: %q", evs[0].Error)
	}
}

type lockedBuf struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuf) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestFollowAppLogsStreamsAppendsAndRotation(t *testing.T) {
	dir := t.TempDir()
	store, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	logPath, err := store.EnsureAppLogFile("myapp", "worker-bg.log")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(logPath, []byte("old1\nold2\n"), 0o640); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var out lockedBuf
	errCh := make(chan error, 1)
	go func() {
		errCh <- store.FollowAppLogs(ctx, "myapp", "worker-bg", 1, 10*time.Millisecond, &out)
	}()

	waitFor := func(substr string) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if strings.Contains(out.String(), substr) {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %q in follow output:\n%s", substr, out.String())
	}

	// Initial tail should include old2 (not old1).
	waitFor("old2\n")
	if strings.Contains(out.String(), "old1") {
		t.Fatalf("initialLines=1 should not include old1:\n%s", out.String())
	}

	// Append partial line, then complete it.
	f, err := os.OpenFile(logPath, os.O_WRONLY|os.O_APPEND, 0o640)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("appended-"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(25 * time.Millisecond)
	if _, err := f.WriteString("line\n"); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	waitFor("appended-line\n")

	// Simulate log rotation via rename + fresh file.
	if err := os.Rename(logPath, logPath+".1"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(logPath, []byte("after-rotate\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	waitFor("after-rotate\n")

	cancel()
	if err := <-errCh; err != nil {
		t.Fatalf("FollowAppLogs returned error on cancel: %v", err)
	}
}
