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
	waitFor("appended-line\n")
	if _, err := f.WriteString("before-rotate\n"); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()

	// Rename immediately so the last line may still be sitting on the unlinked descriptor.
	if err := os.Rename(logPath, logPath+".1"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(logPath, []byte("after-rotate\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	waitFor("before-rotate\n")
	waitFor("after-rotate\n")

	cancel()
	if err := <-errCh; err != nil {
		t.Fatalf("FollowAppLogs returned error on cancel: %v", err)
	}
}

func waitLog(t *testing.T, buf *lockedBuf, substr string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(buf.String(), substr) {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %q in follow output:\n%s", substr, buf.String())
}

func appendLog(t *testing.T, path, body string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o640)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if _, err := f.WriteString(body); err != nil {
		t.Fatal(err)
	}
}

type webFollowHarness struct {
	store  *Store
	blue   string
	green  string
	out    lockedBuf
	cancel context.CancelFunc
	errCh  chan error
	mu     sync.Mutex
	slot   string
}

func startWebFollow(t *testing.T, initial string) *webFollowHarness {
	t.Helper()
	dir := t.TempDir()
	store, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	blue, err := store.EnsureAppLogFile("myapp", "web-blue.log")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(blue, []byte(initial), 0o640); err != nil {
		t.Fatal(err)
	}
	h := &webFollowHarness{
		store: store,
		blue:  blue,
		green: filepath.Join(dir, "apps", "myapp", "web-green.log"),
		errCh: make(chan error, 1),
		slot:  "blue",
	}
	ctx, cancel := context.WithCancel(t.Context())
	h.cancel = cancel
	t.Cleanup(cancel)
	go func() {
		h.errCh <- store.FollowWebLogs(ctx, WebLogFollow{
			App:          "myapp",
			InitialLines: 10,
			PollInterval: 10 * time.Millisecond,
			IdleTimeout:  50 * time.Millisecond,
			ResolveSlot: func() (string, error) {
				h.mu.Lock()
				defer h.mu.Unlock()
				return h.slot, nil
			},
		}, &h.out)
	}()
	waitLog(t, &h.out, initial)
	return h
}

func (h *webFollowHarness) setSlot(slot string) {
	h.mu.Lock()
	h.slot = slot
	h.mu.Unlock()
}

func TestFollowAppLogsWaitsForMissingFile(t *testing.T) {
	dir := t.TempDir()
	store, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var out lockedBuf
	errCh := make(chan error, 1)
	go func() {
		errCh <- store.FollowAppLogs(ctx, "myapp", "worker-bg", 100, 10*time.Millisecond, &out)
	}()

	select {
	case err := <-errCh:
		t.Fatalf("follow returned before the log file existed: %v", err)
	case <-time.After(40 * time.Millisecond):
	}

	path, err := store.EnsureAppLogFile("myapp", "worker-bg.log")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("appeared\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	waitLog(t, &out, "appeared\n")
	cancel()
	if err := <-errCh; err != nil {
		t.Fatalf("FollowAppLogs returned error on cancel: %v", err)
	}
}

func TestFollowWebLogsOverlapAndCutover(t *testing.T) {
	h := startWebFollow(t, "live\n")
	if strings.Contains(h.out.String(), "[blue]") || strings.Contains(h.out.String(), "[green]") {
		t.Fatalf("steady-state history should be unprefixed:\n%s", h.out.String())
	}

	appendLog(t, h.green, "candidate\n")
	waitLog(t, &h.out, "[green] candidate\n")
	appendLog(t, h.blue, "drain\n")
	waitLog(t, &h.out, "[blue] drain\n")

	h.setSlot("green")
	time.Sleep(180 * time.Millisecond)
	before := len(h.out.String())
	appendLog(t, h.green, "steady\n")
	waitLog(t, &h.out, "steady\n")
	suffix := h.out.String()[before:]
	if strings.Contains(suffix, "[green]") || !strings.Contains(suffix, "steady\n") {
		t.Fatalf("active slot after idle should be unprefixed, suffix=%q\nfull:\n%s", suffix, h.out.String())
	}
}

func TestFollowWebLogsFailedCandidateDropsAfterIdle(t *testing.T) {
	h := startWebFollow(t, "live\n")
	appendLog(t, h.green, "boot\ncrash\n")
	waitLog(t, &h.out, "[green] boot\n")
	waitLog(t, &h.out, "[green] crash\n")

	time.Sleep(180 * time.Millisecond)
	before := len(h.out.String())
	appendLog(t, h.blue, "recovered\n")
	waitLog(t, &h.out, "recovered\n")
	suffix := h.out.String()[before:]
	if strings.Contains(suffix, "[blue]") || !strings.Contains(suffix, "recovered\n") {
		t.Fatalf("active slot should stay unprefixed after the failed candidate goes idle, suffix=%q\nfull:\n%s", suffix, h.out.String())
	}
}

func TestFollowWebLogsKeepsQuietActiveSlot(t *testing.T) {
	h := startWebFollow(t, "live\n")
	appendLog(t, h.blue, "hel")
	time.Sleep(40 * time.Millisecond)
	time.Sleep(180 * time.Millisecond)
	appendLog(t, h.blue, "lo\n")
	waitLog(t, &h.out, "hello\n")
	if strings.Contains(h.out.String(), "\nlo\n") {
		t.Fatalf("quiet active slot dropped a partial line:\n%s", h.out.String())
	}
}

func TestFollowWebLogsIgnoresPreexistingInactiveHistoryAndRebaselines(t *testing.T) {
	dir := t.TempDir()
	store, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	blue, err := store.EnsureAppLogFile("myapp", "web-blue.log")
	if err != nil {
		t.Fatal(err)
	}
	green, err := store.EnsureAppLogFile("myapp", "web-green.log")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(blue, []byte("blue-live\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(green, []byte("stale-prev-release\n"), 0o640); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	slot := "blue"
	var out lockedBuf
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	errCh := make(chan error, 1)
	go func() {
		errCh <- store.FollowWebLogs(ctx, WebLogFollow{
			App:          "myapp",
			InitialLines: 10,
			PollInterval: 10 * time.Millisecond,
			IdleTimeout:  50 * time.Millisecond,
			ResolveSlot: func() (string, error) {
				mu.Lock()
				defer mu.Unlock()
				return slot, nil
			},
		}, &out)
	}()

	waitLog(t, &out, "blue-live\n")
	appendLog(t, green, "cand-1\n")
	waitLog(t, &out, "[green] cand-1\n")
	if strings.Contains(out.String(), "stale-prev-release") {
		t.Fatalf("preexisting inactive log was replayed:\n%s", out.String())
	}

	// Cut over to green and let blue go idle and re-baseline.
	mu.Lock()
	slot = "green"
	mu.Unlock()
	time.Sleep(180 * time.Millisecond)

	// Second deploy writes to blue again: must join at new baseline without replaying blue-live.
	before := len(out.String())
	appendLog(t, blue, "cand-2\n")
	waitLog(t, &out, "[blue] cand-2\n")
	if strings.Contains(out.String()[before:], "blue-live") {
		t.Fatalf("second deploy replayed old blue history:\n%s", out.String())
	}

	cancel()
	if err := <-errCh; err != nil {
		t.Fatalf("FollowWebLogs returned error on cancel: %v", err)
	}
}

func TestFollowWebLogsInactiveTruncatedToZeroThenRewritten(t *testing.T) {
	dir := t.TempDir()
	store, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	blue, err := store.EnsureAppLogFile("myapp", "web-blue.log")
	if err != nil {
		t.Fatal(err)
	}
	green, err := store.EnsureAppLogFile("myapp", "web-green.log")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(blue, []byte("live\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(green, []byte("old-release-payload\n"), 0o640); err != nil {
		t.Fatal(err)
	}

	var out lockedBuf
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	errCh := make(chan error, 1)
	go func() {
		errCh <- store.FollowWebLogs(ctx, WebLogFollow{
			App:          "myapp",
			InitialLines: 10,
			PollInterval: 10 * time.Millisecond,
			IdleTimeout:  50 * time.Millisecond,
			ResolveSlot:  func() (string, error) { return "blue", nil },
		}, &out)
	}()

	waitLog(t, &out, "live\n")
	// Truncate inactive slot to 0 and let at least one poll observe size 0.
	if err := os.Truncate(green, 0); err != nil {
		t.Fatal(err)
	}
	time.Sleep(40 * time.Millisecond)

	// Write a payload longer than the previous markSize so stale markSize would skip its prefix.
	appendLog(t, green, "fresh-candidate-longer-than-before\n")
	waitLog(t, &out, "[green] fresh-candidate-longer-than-before\n")

	cancel()
	if err := <-errCh; err != nil {
		t.Fatalf("FollowWebLogs returned error on cancel: %v", err)
	}
}

func TestFollowWebLogsWaitsForMissingActiveSlot(t *testing.T) {
	dir := t.TempDir()
	store, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	var out lockedBuf
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	errCh := make(chan error, 1)
	go func() {
		errCh <- store.FollowWebLogs(ctx, WebLogFollow{
			App:          "myapp",
			InitialLines: 10,
			PollInterval: 10 * time.Millisecond,
			IdleTimeout:  50 * time.Millisecond,
			ResolveSlot:  func() (string, error) { return "blue", nil },
		}, &out)
	}()

	select {
	case err := <-errCh:
		t.Fatalf("FollowWebLogs exited before active log existed: %v", err)
	case <-time.After(40 * time.Millisecond):
	}

	blue, err := store.EnsureAppLogFile("myapp", "web-blue.log")
	if err != nil {
		t.Fatal(err)
	}
	appendLog(t, blue, "booted\n")
	waitLog(t, &out, "booted\n")
	if strings.Contains(out.String(), "[blue]") {
		t.Fatalf("single active slot should be unprefixed:\n%s", out.String())
	}

	cancel()
	if err := <-errCh; err != nil {
		t.Fatalf("FollowWebLogs returned error on cancel: %v", err)
	}
}
