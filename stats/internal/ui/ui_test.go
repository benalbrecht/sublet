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
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/benalbrecht/sublet/stats/internal/store"
)

func TestDashboardCQRSCookieTabIDAnd204Commands(t *testing.T) {
	st, err := store.Open(t.Context(), ":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	now := time.Date(2026, 11, 29, 18, 0, 0, 0, time.UTC)
	if err := st.AppendHTTPRequests([]store.HTTPRequestRow{
		{Timestamp: now.Add(-15 * time.Minute), App: "alpha", Slot: "blue", Status: 200, DurationMS: 18.5, Method: "GET", Path: "/hello", UAClass: "human", VisitorHash: "v1"},
		{Timestamp: now.Add(-10 * time.Minute), App: "alpha", Slot: "green", Status: 502, DurationMS: 210.0, Method: "POST", Path: "/checkout", UAClass: "human", VisitorHash: "v2"},
		{Timestamp: now.Add(-5 * time.Minute), App: "alpha", Slot: "green", Status: 200, DurationMS: 6.0, Method: "GET", Path: "/robots.txt", UAClass: "bot", VisitorHash: "b1"},
	}); err != nil {
		t.Fatalf("AppendHTTPRequests: %v", err)
	}
	if err := st.AppendDeploys([]store.DeployRow{
		{Timestamp: now.Add(-12 * time.Minute), Event: "sublet.deploy", App: "alpha", GitSHA: "deadbeef1234", Strategy: "blue-green", SlotFrom: "blue", SlotTo: "green", Result: "ok", DurationMS: 1450},
	}); err != nil {
		t.Fatalf("AppendDeploys: %v", err)
	}
	if err := st.AppendAppEvents([]store.AppEventRow{
		{Timestamp: now.Add(-10 * time.Minute), App: "alpha", Role: "web-green", Stream: "stdout", Event: "checkout.failed", Level: "error", Message: "upstream 502", Attrs: `{"order":"ord_9"}`},
	}); err != nil {
		t.Fatalf("AppendAppEvents: %v", err)
	}

	srv := NewServer(st)
	srv.now = func() time.Time { return now }

	// 1. GET / sets HttpOnly SameSite=Lax session cookie, renders data-signals:tab-id
	// initialized once from sessionStorage, and clean @get('/stream') + @post('/filter?...') actions.
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / status = %d, body = %s", rec.Code, rec.Body.String())
	}
	cookies := rec.Result().Cookies()
	var sessCookie *http.Cookie
	for _, c := range cookies {
		if c.Name == sessionCookieName {
			sessCookie = c
		}
	}
	if sessCookie == nil || !sessCookie.HttpOnly || sessCookie.SameSite != http.SameSiteLaxMode {
		t.Fatalf("expected HttpOnly SameSite=Lax %s cookie, got %+v", sessionCookieName, cookies)
	}

	html := rec.Body.String()
	for _, want := range []string{
		`/assets/datastar.js`,
		`data-signals:tab-id__ifmissing=`,
		`data-init="@get('/stream')"`,
		`@post('/filter?app=')`,
		`@post('/filter?toggleBots=1')`,
		`<main id="dashboard">`,
		`<svg class="chart"`,
		`data-ignore`,
		`alpha`,
		`deadbee`,
		`checkout.failed`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("GET / HTML missing %q", want)
		}
	}
	if strings.Contains(html, "sessionStorage") {
		t.Errorf("GET / HTML should not use inline sessionStorage JS")
	}

	// 2. GET /assets/datastar.js embedded asset.
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/assets/datastar.js", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Datastar") {
		t.Fatalf("GET /assets/datastar.js unexpected response: code=%d len=%d", rec.Code, rec.Body.Len())
	}

	// 3. GET /api/stats JSON with bot filter.
	rec = httptest.NewRecorder()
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

	// 4. Open persistent GET /stream for tab-A (cookie + tabId signal).
	openStream := func(ctx context.Context, tabID string) (*bufio.Reader, *io.PipeReader, chan struct{}) {
		pr, pw := io.Pipe()
		rw := &pipeResponseWriter{h: make(http.Header), pw: pw}
		sigQ := url.QueryEscape(`{"tabId":"` + tabID + `"}`)
		req := httptest.NewRequest(http.MethodGet, "/stream?datastar="+sigQ, nil).WithContext(ctx)
		req.AddCookie(sessCookie)
		done := make(chan struct{})
		go func() {
			defer close(done)
			defer pw.Close()
			srv.ServeHTTP(rw, req)
		}()
		return bufio.NewReader(pr), pr, done
	}

	readSSEFrame := func(reader *bufio.Reader) string {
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

	ctxA, cancelA := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancelA()
	readerA, prA, doneA := openStream(ctxA, "tab-aaa-111")

	ctxB, cancelB := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancelB()
	readerB, prB, doneB := openStream(ctxB, "tab-bbb-222")

	// Both tabs initially see /robots.txt (hideBots=false by default).
	frameA1 := readSSEFrame(readerA)
	frameB1 := readSSEFrame(readerB)
	if !strings.Contains(frameA1, "/robots.txt") || !strings.Contains(frameB1, "/robots.txt") {
		t.Fatalf("initial frames missing /robots.txt")
	}

	// 5. POST /filter for tab-A with JSON signal {"tabId":"tab-aaa-111"} ALWAYS returns 204 No Content.
	cmdReq := httptest.NewRequest(http.MethodPost, "/filter?app=alpha&window=1h&toggleBots=1", bytes.NewBufferString(`{"tabId":"tab-aaa-111"}`))
	cmdReq.Header.Set("Content-Type", "application/json")
	cmdReq.AddCookie(sessCookie)
	cmdRec := httptest.NewRecorder()
	srv.ServeHTTP(cmdRec, cmdReq)
	if cmdRec.Code != http.StatusNoContent || cmdRec.Body.Len() != 0 {
		t.Fatalf("POST /filter = (%d, %q), want (204, empty)", cmdRec.Code, cmdRec.Body.String())
	}

	// tab-A's open SSE stream immediately pushes the morphed view with Bots hidden & 1h window.
	frameA2 := readSSEFrame(readerA)
	if !strings.Contains(frameA2, "Bots hidden") || !strings.Contains(frameA2, "in last 1h") || strings.Contains(frameA2, "/robots.txt") {
		t.Fatalf("tab-A stream did not apply server-side filter: %s", frameA2)
	}

	// 6. Live Notify() broadcasts independently per tab:
	// tab-A hides bots, while tab-B still shows bots!
	if err := st.AppendHTTPRequests([]store.HTTPRequestRow{
		{Timestamp: now.Add(-1 * time.Minute), App: "alpha", Slot: "green", Status: 200, DurationMS: 11.0, Method: "GET", Path: "/live-human", UAClass: "human", VisitorHash: "v9"},
		{Timestamp: now.Add(-1 * time.Minute), App: "alpha", Slot: "green", Status: 200, DurationMS: 5.0, Method: "GET", Path: "/live-bot", UAClass: "bot", VisitorHash: "b9"},
	}); err != nil {
		t.Fatalf("AppendHTTPRequests live: %v", err)
	}
	srv.Notify()

	frameA3 := readSSEFrame(readerA)
	frameB2 := readSSEFrame(readerB)
	if !strings.Contains(frameA3, "/live-human") || strings.Contains(frameA3, "/live-bot") {
		t.Fatalf("tab-A live push did not respect hideBots=true")
	}
	if !strings.Contains(frameB2, "/live-human") || !strings.Contains(frameB2, "/live-bot") {
		t.Fatalf("tab-B live push was unexpectedly mutated by tab-A")
	}

	// 7. Reconnecting/reloading tab-A with the same (cookie, tabId) supersedes the old stream
	// cleanly AND preserves tab-A's server-side filter state!
	ctxA2, cancelA2 := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancelA2()
	readerA2, prA2, doneA2 := openStream(ctxA2, "tab-aaa-111")

	frameReload := readSSEFrame(readerA2)
	if !strings.Contains(frameReload, "Bots hidden") || !strings.Contains(frameReload, "in last 1h") {
		t.Fatalf("reloaded tab-A lost server-side filter state")
	}
	// Old stream for tab-A must exit promptly (supersede / zombie prevention).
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

	// Missing cookie/tabId returns 400 on /stream and /filter.
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/stream", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("missing cookie on /stream = %d, want 400", rec.Code)
	}
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/filter?window=1h", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("missing cookie on /filter = %d, want 400", rec.Code)
	}

	// Enforce maxTabSessions cap when all sessions have active streams.
	s1, ok1 := srv.sessions.getOrCreate("s1:t1", store.Filter{Window: "24h"}, now)
	s2, ok2 := srv.sessions.getOrCreate("s2:t2", store.Filter{Window: "24h"}, now)
	if !ok1 || !ok2 {
		t.Fatal("expected initial 2 sessions admitted")
	}
	s1.attachStream(func() {}, now)
	s2.attachStream(func() {}, now)
	if _, ok3 := srv.sessions.getOrCreate("s3:t3", store.Filter{Window: "24h"}, now); ok3 {
		t.Fatal("expected pool to reject when full of active streams")
	}
	s1.detachStream(now)
	if _, ok4 := srv.sessions.getOrCreate("s3:t3", store.Filter{Window: "24h"}, now.Add(10*time.Minute)); !ok4 {
		t.Fatal("expected expired idle session to be pruned and new session admitted")
	}

	// Chart helpers: failed "error" deploy marker renders red (#ef4444), and <5 buckets never duplicate XLabels.
	markers := buildMarkers([]store.DeployMarker{
		{Timestamp: now.Add(-10 * time.Minute), App: "api", GitSHA: "123456789", SlotFrom: "blue", SlotTo: "green", Result: "error"},
		{Timestamp: now.Add(-5 * time.Minute), App: "api", Result: "warn"},
	}, now.Add(-time.Hour), now)
	if len(markers) != 2 || markers[0].Color != "#ef4444" || markers[1].Color != "#f59e0b" {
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

	// GET /?app=alpha&window=7d&hideBots=1 pre-seeds the tab session so the first SSE frame keeps the query filter.
	srv2 := NewServer(st)
	srv2.now = func() time.Time { return now }
	recQ := httptest.NewRecorder()
	srv2.ServeHTTP(recQ, httptest.NewRequest(http.MethodGet, "/?app=alpha&window=7d&hideBots=1", nil))
	if recQ.Code != http.StatusOK {
		t.Fatalf("GET /?app=alpha&window=7d&hideBots=1 status = %d", recQ.Code)
	}
	var qCookie *http.Cookie
	for _, c := range recQ.Result().Cookies() {
		if c.Name == sessionCookieName {
			qCookie = c
		}
	}
	body := recQ.Body.String()
	_, afterSig, ok := strings.Cut(body, `data-signals:tab-id__ifmissing="&#39;`)
	if !ok {
		_, afterSig, ok = strings.Cut(body, `data-signals:tab-id__ifmissing="'`)
	}
	if !ok || qCookie == nil {
		t.Fatalf("failed to extract cookie/tabId from index HTML")
	}
	tabID, _, _ := strings.Cut(afterSig, `&`)
	tabID, _, _ = strings.Cut(tabID, `'`)
	sess, found := srv2.sessions.lookup(qCookie.Value + ":" + tabID)
	if !found {
		t.Fatalf("expected pre-seeded session for query-filtered GET /")
	}
	gotFilter := sess.getFilter()
	if gotFilter.App != "alpha" || gotFilter.Window != "7d" || !gotFilter.HideBots {
		t.Fatalf("pre-seeded filter = %+v, want {App:alpha Window:7d HideBots:true}", gotFilter)
	}
}

func TestBuildMarkersClusteringAndSSEDeduplication(t *testing.T) {
	now := time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)
	winStart := now.Add(-24 * time.Hour)

	// Dense raw markers must cluster cleanly below chartPlotW/minMarkerGapPx + 2
	// and preserve worst-severity color (#ef4444) and clustered tooltips.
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
	var sawRedCluster bool
	for _, m := range clustered {
		if m.Color == "#ef4444" && strings.Contains(m.Tooltip, "deploys (") && strings.Contains(m.Tooltip, "1 failed") {
			sawRedCluster = true
		}
	}
	if !sawRedCluster {
		t.Fatalf("expected clustered red marker with failed count tooltip, got %+v", clustered[:min(5, len(clustered))])
	}

	// SSE stream skips duplicate identical HTML frames on unchanged Notify().
	st, err := store.Open(t.Context(), ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	srv := NewServer(st)
	srv.now = func() time.Time { return now }

	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	var sessCookie *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == sessionCookieName {
			sessCookie = c
		}
	}
	if sessCookie == nil {
		t.Fatal("missing session cookie")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	pr, pw := io.Pipe()
	rw := &pipeResponseWriter{h: make(http.Header), pw: pw}
	req := httptest.NewRequest(http.MethodGet, "/stream?datastar="+url.QueryEscape(`{"tabId":"dedup-tab"}`), nil).WithContext(ctx)
	req.AddCookie(sessCookie)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer pw.Close()
		srv.ServeHTTP(rw, req)
	}()

	reader := bufio.NewReader(pr)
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

	// Initial frame arrives.
	select {
	case <-frames:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for initial SSE frame")
	}

	// Notify with no data/time change must NOT emit a duplicate frame.
	srv.Notify()
	select {
	case extra := <-frames:
		t.Fatalf("unexpected duplicate SSE frame on unchanged Notify(): %q", extra[:min(120, len(extra))])
	case <-time.After(150 * time.Millisecond):
	}

	// Appending data + Notify MUST emit a new frame.
	if err := st.AppendHTTPRequests([]store.HTTPRequestRow{
		{Timestamp: now.Add(-1 * time.Minute), App: "alpha", Slot: "blue", Status: 200, DurationMS: 5, Method: "GET", Path: "/dedup-check", UAClass: "human", VisitorHash: "v1"},
	}); err != nil {
		t.Fatal(err)
	}
	srv.Notify()
	select {
	case f := <-frames:
		if !strings.Contains(f, "/dedup-check") {
			t.Fatalf("updated frame missing /dedup-check")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for updated SSE frame after data change")
	}

	cancel()
	_ = pr.Close()
	<-done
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
