package ui

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json/v2"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/benalbrecht/sublet/stats/internal/store"
)

func TestDashboardCQRSCookieTabIDAnd204Commands(t *testing.T) {
	st, err := store.Open(":memory:")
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

type pipeResponseWriter struct {
	h    http.Header
	pw   *io.PipeWriter
	code int
}

func (p *pipeResponseWriter) Header() http.Header         { return p.h }
func (p *pipeResponseWriter) WriteHeader(statusCode int)  { p.code = statusCode }
func (p *pipeResponseWriter) Write(b []byte) (int, error) { return p.pw.Write(b) }
func (p *pipeResponseWriter) Flush()                      {}
