package ui

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json/v2"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/benalbrecht/sublet/stats/internal/store"
)

func seedTestStore(t *testing.T, now time.Time) *store.Store {
	t.Helper()
	st, err := store.Open(t.Context(), ":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	if err := st.IngestBatch(t.Context(), store.IngestBatch{
		HTTPRequests: []store.HTTPRequestRow{
			{Timestamp: now.Add(-15 * time.Minute), App: "alpha", Slot: "blue", Status: 200, DurationMS: 18.5, Method: "GET", Path: "/hello", UAClass: "human", VisitorHash: "v1"},
			{Timestamp: now.Add(-10 * time.Minute), App: "alpha", Slot: "green", Status: 502, DurationMS: 210.0, Method: "POST", Path: "/checkout", UAClass: "human", VisitorHash: "v2"},
			{Timestamp: now.Add(-5 * time.Minute), App: "alpha", Slot: "green", Status: 200, DurationMS: 6.0, Method: "GET", Path: "/robots.txt", UAClass: "bot", VisitorHash: "b1"},
		},
		Deploys: []store.DeployRow{
			{Timestamp: now.Add(-12 * time.Minute), Event: "sublet.deploy", App: "alpha", GitSHA: "deadbeef1234", Strategy: "blue-green", SlotFrom: "blue", SlotTo: "green", Result: "ok", DurationMS: 1450},
			{Timestamp: now.Add(-8 * time.Minute), Event: "sublet.deploy", App: "beta", GitSHA: "cafebabe9999", Strategy: "recreate", SlotTo: "blue", Result: "failed", DurationMS: 800},
		},
		AppEvents: []store.AppEventRow{
			{Timestamp: now.Add(-10 * time.Minute), App: "alpha", Role: "web-green", Stream: "stdout", Event: "checkout.failed", Level: "error", Message: "upstream 502", Attrs: `{"order":"ord_9"}`},
			{Timestamp: now.Add(-6 * time.Minute), App: "alpha", Role: "web-green", Stream: "stdout", Event: "worker.ready", Level: "info", Message: "started", Attrs: `{}`},
		},
		OTLPSpans: []store.OTLPSpanRow{
			{Timestamp: now.Add(-4 * time.Minute), App: "alpha", TraceID: "trace-1", SpanID: "span-1", Name: "POST /checkout", DurationMS: 195.2, StatusCode: 2},
		},
		AppMetrics: []store.AppMetricRow{
			{Timestamp: now.Add(-4 * time.Minute), App: "alpha", Name: "http_inflight", Labels: `{"role":"web"}`, Value: 7.0, Source: "otlp"},
		},
	}); err != nil {
		t.Fatalf("IngestBatch: %v", err)
	}
	return st
}

func extractSessionCookie(t *testing.T, rec *httptest.ResponseRecorder) *http.Cookie {
	t.Helper()
	for _, c := range rec.Result().Cookies() {
		if c.Name == sessionCookieName {
			return c
		}
	}
	t.Fatalf("missing %s cookie", sessionCookieName)
	return nil
}

func openPostFeed(ctx context.Context, srv *Server, path string, cookie *http.Cookie, sigs clientSignals) (*bufio.Reader, *io.PipeReader, chan struct{}) {
	pr, pw := io.Pipe()
	rw := &pipeResponseWriter{h: make(http.Header), pw: pw}
	body, _ := json.Marshal(sigs)
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body)).WithContext(ctx)
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(cookie)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer pw.Close()
		srv.ServeHTTP(rw, req)
	}()
	return bufio.NewReader(pr), pr, done
}

func readSSEFrame(t *testing.T, reader *bufio.Reader) string {
	t.Helper()
	var buf strings.Builder
	for {
		line, err := reader.ReadString('\n')
		if err != nil && err != io.EOF {
			t.Fatalf("read SSE frame: %v", err)
		}
		if line == "\n" && buf.Len() == 0 {
			if err == io.EOF {
				return ""
			}
			continue
		}
		buf.WriteString(line)
		if line == "\n" || err == io.EOF {
			return buf.String()
		}
	}
}

func TestMultiPageDashboardFeedsSignalsAndReplaceURL(t *testing.T) {
	now := time.Date(2026, 11, 29, 18, 0, 0, 0, time.UTC)
	st := seedTestStore(t, now)

	srv := NewServer(st)
	srv.now = func() time.Time { return now }

	// 1. All 5 separate HTML pages render cleanly with nav links and #sse-status outside <main>.
	for _, tc := range []struct {
		url     string
		want    []string
		notWant []string
	}{
		{
			url: "/",
			want: []string{
				`/assets/datastar.js`,
				`id="sse-status"`,
				`/_feed`,
				`retry`,
				`always`,
				`$_controller`,
				`<main id="dashboard">`,
				`href="/apps/alpha"`,
				`href="/deploys"`,
				`href="/events"`,
				`href="/o11y"`,
				`deadbee`,
			},
		},
		{
			url: "/apps/alpha",
			want: []string{
				`/apps/alpha/_feed`,
				`<strong>alpha</strong>`,
				`/checkout`,
				`/robots.txt`,
				`checkout.failed`,
			},
		},
		{
			url:     "/deploys?result=failed",
			want:    []string{`/deploys/_feed?result=failed`, `cafebab`, `failed`},
			notWant: []string{`deadbee`},
		},
		{
			url:     "/events?level=error",
			want:    []string{`/events/_feed?level=error`, `checkout.failed`},
			notWant: []string{`worker.ready`},
		},
		{
			url:  "/o11y",
			want: []string{`/o11y/_feed`, `POST /checkout`, `http_inflight`},
		},
	} {
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tc.url, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s status = %d, body = %s", tc.url, rec.Code, rec.Body.String())
		}
		html := rec.Body.String()
		// Verify data-init is strictly outside <main id="dashboard">.
		initIdx := strings.Index(html, `data-init=`)
		mainIdx := strings.Index(html, `<main id="dashboard">`)
		if initIdx < 0 || mainIdx < 0 || initIdx > mainIdx {
			t.Fatalf("GET %s: data-init (%d) must appear before <main id=\"dashboard\"> (%d)", tc.url, initIdx, mainIdx)
		}
		for _, w := range tc.want {
			if !strings.Contains(html, w) {
				t.Errorf("GET %s missing %q", tc.url, w)
			}
		}
		for _, nw := range tc.notWant {
			if strings.Contains(html, nw) {
				t.Errorf("GET %s unexpectedly contained %q", tc.url, nw)
			}
		}
	}

	// 2. GET /api/stats JSON remains backward-compatible.
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/stats?app=alpha&window=1h&hideBots=true", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/stats status = %d", rec.Code)
	}
	var apiView store.DashboardView
	if err := json.Unmarshal(rec.Body.Bytes(), &apiView); err != nil {
		t.Fatalf("decode /api/stats: %v", err)
	}
	if apiView.Summary.TotalRequests != 2 || apiView.Summary.Error5xx != 1 || apiView.Summary.DeployCount != 1 {
		t.Fatalf("unexpected /api/stats summary: %+v", apiView.Summary)
	}

	// 3. Open two independent POST /apps/alpha/_feed tabs.
	recHome := httptest.NewRecorder()
	srv.ServeHTTP(recHome, httptest.NewRequest(http.MethodGet, "/apps/alpha", nil))
	sessCookie := extractSessionCookie(t, recHome)

	ctxA, cancelA := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancelA()
	readerA, prA, doneA := openPostFeed(ctxA, srv, "/apps/alpha/_feed", sessCookie, clientSignals{
		TabID: "tab-aaa-111",
		View:  viewSignals{Page: pageApp, App: "alpha", Window: "24h"},
	})
	ctxB, cancelB := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancelB()
	readerB, prB, doneB := openPostFeed(ctxB, srv, "/apps/alpha/_feed", sessCookie, clientSignals{
		TabID: "tab-bbb-222",
		View:  viewSignals{Page: pageApp, App: "alpha", Window: "24h"},
	})

	frameA1 := readSSEFrame(t, readerA)
	frameB1 := readSSEFrame(t, readerB)
	if !strings.Contains(frameA1, "/robots.txt") || !strings.Contains(frameB1, "/robots.txt") {
		t.Fatalf("initial frames missing /robots.txt")
	}

	// 4. POST /filter with whole $view signal group returns 204, morphs tab-A, and emits ReplaceURL.
	filterBody, _ := json.Marshal(clientSignals{
		TabID: "tab-aaa-111",
		View:  viewSignals{Page: pageApp, App: "alpha", Window: "1h", HideBots: true},
	})
	cmdReq := httptest.NewRequest(http.MethodPost, "/filter", bytes.NewReader(filterBody))
	cmdReq.Header.Set("Content-Type", "application/json")
	cmdReq.AddCookie(sessCookie)
	cmdRec := httptest.NewRecorder()
	srv.ServeHTTP(cmdRec, cmdReq)
	if cmdRec.Code != http.StatusNoContent || cmdRec.Body.Len() != 0 {
		t.Fatalf("POST /filter = (%d, %q), want (204, empty)", cmdRec.Code, cmdRec.Body.String())
	}

	frameA2 := readSSEFrame(t, readerA)
	if !strings.Contains(frameA2, "Bots hidden") || !strings.Contains(frameA2, "in last 1h") || strings.Contains(frameA2, "/robots.txt") {
		t.Fatalf("tab-A stream did not apply server-side filter: %s", frameA2)
	}
	frameURL := readSSEFrame(t, readerA)
	if !strings.Contains(frameURL, "window.history.replaceState") || !strings.Contains(frameURL, "/apps/alpha?hideBots=1&window=1h") {
		t.Fatalf("expected sse.ReplaceURL frame for tab-A, got: %s", frameURL)
	}

	// 5. Notify() fans out independently per tab.
	if err := st.AppendHTTPRequests([]store.HTTPRequestRow{
		{Timestamp: now.Add(-1 * time.Minute), App: "alpha", Slot: "green", Status: 200, DurationMS: 11.0, Method: "GET", Path: "/live-human", UAClass: "human", VisitorHash: "v9"},
		{Timestamp: now.Add(-1 * time.Minute), App: "alpha", Slot: "green", Status: 200, DurationMS: 5.0, Method: "GET", Path: "/live-bot", UAClass: "bot", VisitorHash: "b9"},
	}); err != nil {
		t.Fatalf("AppendHTTPRequests live: %v", err)
	}
	srv.Notify()

	frameA3 := readSSEFrame(t, readerA)
	frameB2 := readSSEFrame(t, readerB)
	if !strings.Contains(frameA3, "/live-human") || strings.Contains(frameA3, "/live-bot") {
		t.Fatalf("tab-A live push did not respect hideBots=true")
	}
	if !strings.Contains(frameB2, "/live-human") || !strings.Contains(frameB2, "/live-bot") {
		t.Fatalf("tab-B live push was unexpectedly mutated by tab-A")
	}

	// 6. Reconnecting same (cookie, tabId) supersedes old stream cleanly and preserves filter state.
	ctxA2, cancelA2 := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancelA2()
	readerA2, prA2, doneA2 := openPostFeed(ctxA2, srv, "/apps/alpha/_feed", sessCookie, clientSignals{
		TabID: "tab-aaa-111",
		View:  viewSignals{Page: pageApp, App: "alpha", Window: "1h", HideBots: true},
	})
	frameReload := readSSEFrame(t, readerA2)
	if !strings.Contains(frameReload, "Bots hidden") || !strings.Contains(frameReload, "in last 1h") {
		t.Fatalf("reloaded tab-A lost server-side filter state")
	}
	_ = prA.Close()
	select {
	case <-doneA:
	case <-time.After(2 * time.Second):
		t.Fatalf("superseded SSE stream for tab-A did not exit")
	}

	cancelA2()
	cancelB()
	_ = prA2.Close()
	_ = prB.Close()
	<-doneA2
	<-doneB
}

func TestFeedReconnectAfterRestartReconstructsState(t *testing.T) {
	now := time.Date(2026, 11, 29, 18, 0, 0, 0, time.UTC)
	st := seedTestStore(t, now)

	// Fresh Server simulates a sublet-stats restart with an empty sessionPool.
	restartedSrv := NewServer(st)
	restartedSrv.now = func() time.Time { return now }

	cookie := &http.Cookie{Name: sessionCookieName, Value: "0123456789abcdef01234567"}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	// Reconnecting POST /events/_feed carries client's post-load $view signals (level=error, window=7d).
	reader, pr, done := openPostFeed(ctx, restartedSrv, "/events/_feed", cookie, clientSignals{
		TabID: "tab-after-restart",
		View:  viewSignals{Page: pageEvents, App: "alpha", Window: "7d", Level: "error"},
	})
	frame := readSSEFrame(t, reader)
	if !strings.Contains(frame, "checkout.failed") || strings.Contains(frame, "worker.ready") {
		t.Fatalf("reconnected feed after restart did not reconstruct level=error filter: %s", frame)
	}
	cancel()
	_ = pr.Close()
	<-done
}

func TestSSRHashDedupSkipsRedundantFirstFrame(t *testing.T) {
	now := time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)
	st, err := store.Open(t.Context(), ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	srv := NewServer(st)
	srv.now = func() time.Time { return now }

	// GET / seeds tabSession with the SSR main hash.
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	cookie := extractSessionCookie(t, rec)

	body := rec.Body.String()
	_, after, ok := strings.Cut(body, `tabId&#34;:&#34;`)
	if !ok {
		_, after, ok = strings.Cut(body, `"tabId":"`)
	}
	if !ok {
		t.Fatalf("failed to extract minted tabId from SSR HTML")
	}
	tabID, _, _ := strings.Cut(after, `&`)
	tabID, _, _ = strings.Cut(tabID, `"`)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	reader, pr, done := openPostFeed(ctx, srv, "/_feed", cookie, clientSignals{
		TabID: tabID,
		View:  viewSignals{Page: pageOverview, Window: "24h"},
	})

	frames := make(chan string, 4)
	go func() {
		var buf strings.Builder
		for {
			line, err := reader.ReadString('\n')
			if err != nil {
				return
			}
			if line == "\n" && buf.Len() == 0 {
				continue
			}
			buf.WriteString(line)
			if line == "\n" {
				frames <- buf.String()
				buf.Reset()
			}
		}
	}()

	// Initial connect + unchanged Notify() must NOT emit a redundant frame because SSR hash matches.
	srv.Notify()
	select {
	case extra := <-frames:
		t.Fatalf("unexpected redundant SSE frame matching SSR hash: %q", extra[:min(120, len(extra))])
	case <-time.After(150 * time.Millisecond):
	}

	// Appending new data + Notify() MUST emit an updated frame.
	if err := st.AppendHTTPRequests([]store.HTTPRequestRow{
		{Timestamp: now.Add(-1 * time.Minute), App: "alpha", Slot: "blue", Status: 200, DurationMS: 5, Method: "GET", Path: "/dedup-check", UAClass: "human", VisitorHash: "v1"},
	}); err != nil {
		t.Fatal(err)
	}
	srv.Notify()
	select {
	case f := <-frames:
		if !strings.Contains(f, `href="/apps/alpha"`) {
			t.Fatalf("updated frame missing alpha app link")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for updated SSE frame after data change")
	}

	cancel()
	_ = pr.Close()
	<-done
}

func TestHealthzSessionPoolCapAndChartHelpers(t *testing.T) {
	st, err := store.Open(t.Context(), ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	srv := NewServer(st)
	now := time.Date(2026, 11, 29, 18, 0, 0, 0, time.UTC)
	srv.now = func() time.Time { return now }
	srv.sessions = newSessionPool(2, 5*time.Minute)

	// /healthz returns 200 ok.
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"ok"`) {
		t.Fatalf("GET /healthz = (%d, %q)", rec.Code, rec.Body.String())
	}

	// Missing cookie/tabId returns 400 on /_feed and /filter.
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/_feed", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("missing cookie on /_feed = %d, want 400", rec.Code)
	}
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/filter", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("missing cookie on /filter = %d, want 400", rec.Code)
	}

	// Enforce maxTabSessions cap when all sessions have active streams.
	s1, ok1 := srv.sessions.getOrCreate("s1:t1", viewSignals{Page: pageOverview, Window: "24h"}, "/", now)
	s2, ok2 := srv.sessions.getOrCreate("s2:t2", viewSignals{Page: pageOverview, Window: "24h"}, "/", now)
	if !ok1 || !ok2 {
		t.Fatal("expected initial 2 sessions admitted")
	}
	s1.attachStream(func() {}, now)
	s2.attachStream(func() {}, now)
	if _, ok3 := srv.sessions.getOrCreate("s3:t3", viewSignals{Page: pageOverview, Window: "24h"}, "/", now); ok3 {
		t.Fatal("expected pool to reject when full of active streams")
	}
	s1.mu.Lock()
	s1.activeCancel = nil
	s1.lastSeen = now
	s1.mu.Unlock()
	if _, ok4 := srv.sessions.getOrCreate("s3:t3", viewSignals{Page: pageOverview, Window: "24h"}, "/", now.Add(10*time.Minute)); !ok4 {
		t.Fatal("expected expired idle session to be pruned and new session admitted")
	}

	// Chart helpers and marker clustering.
	markers := buildMarkers([]store.DeployMarker{
		{Timestamp: now.Add(-10 * time.Minute), App: "api", GitSHA: "123456789", SlotFrom: "blue", SlotTo: "green", Result: "error"},
		{Timestamp: now.Add(-5 * time.Minute), App: "api", Result: "warn"},
	}, now.Add(-time.Hour), now)
	if len(markers) != 2 || markers[0].Color != "var(--deny)" || markers[1].Color != "var(--warn)" {
		t.Fatalf("unexpected deploy marker colors: %+v", markers)
	}
	labels := buildXLabels([]store.TimeBucket{
		{Timestamp: now.Add(-20 * time.Minute)},
		{Timestamp: now.Add(-10 * time.Minute)},
		{Timestamp: now},
	}, "1h")
	if len(labels) != 3 {
		t.Fatalf("expected 3 non-duplicate XLabels for 3 buckets, got %d: %+v", len(labels), labels)
	}
	if got := niceCeil(15, 4); got != 20 {
		t.Fatalf("niceCeil(15, 4) = %v, want 20", got)
	}
	if fmtCompactInt(1_500_000) != "1.5M" || fmtCompactInt(2_500) != "2.5k" {
		t.Fatalf("unexpected fmtCompactInt")
	}
	if fmtMB(0) != "—" || fmtMB(2048) != "2.00 GB" || slotTransition("", "blue") != "blue" || slotTransition("", "") != "—" {
		t.Fatalf("unexpected chart format helpers")
	}
	if resultClass("error") != "badge badge-err" || levelClass("warn") != "badge badge-warn" {
		t.Fatalf("unexpected badge class helpers")
	}

	// Dense raw markers cluster cleanly.
	winStart := now.Add(-24 * time.Hour)
	raw := make([]store.DeployMarker, 0, 1000)
	for i := range 1000 {
		res := "ok"
		if i == 500 {
			res = "failed"
		}
		raw = append(raw, store.DeployMarker{
			Timestamp: winStart.Add(time.Duration(i) * time.Minute),
			App:       "soak-a",
			GitSHA:    "1234567890",
			Result:    res,
		})
	}
	clustered := buildMarkers(raw, winStart, now)
	maxAllowed := int(math.Ceil(chartPlotW/minMarkerGapPx)) + 2
	if len(clustered) == 0 || len(clustered) > maxAllowed {
		t.Fatalf("len(clustered) = %d, want 1..%d", len(clustered), maxAllowed)
	}
}

func TestFeedDisconnectReleasesSessionSlot(t *testing.T) {
	now := time.Date(2026, 4, 15, 12, 0, 0, 0, time.UTC)
	st := seedTestStore(t, now)

	srv := NewServer(st)
	srv.now = func() time.Time { return now }
	srv.sessions = newSessionPool(2, 10*time.Minute)

	recHome := httptest.NewRecorder()
	srv.ServeHTTP(recHome, httptest.NewRequest(http.MethodGet, "/", nil))
	cookie := extractSessionCookie(t, recHome)

	// Fill both session slots with real POST /_feed streams, then disconnect via client context cancel.
	for _, tabID := range []string{"tab-disc-0", "tab-disc-1"} {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		reader, pr, done := openPostFeed(ctx, srv, "/_feed", cookie, clientSignals{
			TabID: tabID,
			View:  viewSignals{Page: pageOverview, Window: "24h"},
		})
		_ = readSSEFrame(t, reader)
		cancel()
		_ = pr.Close()
		<-done
	}

	// A 3rd distinct tab must be admitted (idle disconnected sessions are evictable, never stuck at 503).
	ctx3, cancel3 := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel3()
	reader3, pr3, done3 := openPostFeed(ctx3, srv, "/_feed", cookie, clientSignals{
		TabID: "tab-disc-2",
		View:  viewSignals{Page: pageOverview, Window: "24h"},
	})
	_ = readSSEFrame(t, reader3)

	// Re-attaching on the same tab must cancel the old stream without clearing the new stream's activeCancel.
	ctx3b, cancel3b := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel3b()
	reader3b, pr3b, done3b := openPostFeed(ctx3b, srv, "/_feed", cookie, clientSignals{
		TabID: "tab-disc-2",
		View:  viewSignals{Page: pageOverview, Window: "24h"},
	})
	_ = readSSEFrame(t, reader3b)
	_ = pr3.Close()
	<-done3

	srv.sessions.mu.Lock()
	sess := srv.sessions.tabs[cookie.Value+":tab-disc-2"]
	srv.sessions.mu.Unlock()
	if sess == nil {
		t.Fatal("expected tab-disc-2 session to remain present")
	}
	sess.mu.Lock()
	hasActive := sess.activeCancel != nil
	sess.mu.Unlock()
	if !hasActive {
		t.Fatal("older replaced stream cleared activeCancel of replacement stream")
	}

	cancel3b()
	_ = pr3b.Close()
	<-done3b
}

type pipeResponseWriter struct {
	h    http.Header
	pw   *io.PipeWriter
	code int
}

func (p *pipeResponseWriter) Header() http.Header         { return p.h }
func (p *pipeResponseWriter) WriteHeader(statusCode int)  { p.code = statusCode }
func (p *pipeResponseWriter) Write(b []byte) (int, error) { return p.pw.Write(b) }
func (p *pipeResponseWriter) Flush()                      {}

func TestFontAssetsServedLocally(t *testing.T) {
	srv := NewServer(nil)
	for _, name := range []string{"plex-sans-var.woff2", "plex-mono-400.woff2", "plex-mono-500.woff2"} {
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/assets/fonts/"+name, nil))
		if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "font/woff2" || !bytes.HasPrefix(rec.Body.Bytes(), []byte("wOF2")) {
			t.Fatalf("GET %s: code=%d type=%q", name, rec.Code, rec.Header().Get("Content-Type"))
		}
	}
	for _, path := range []string{"/assets/fonts/OFL.txt", "/assets/fonts/missing.woff2", "/assets/fonts/..%2Fdatastar.js"} {
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("GET %s: code=%d, want 404", path, rec.Code)
		}
	}
}
