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

func TestDashboardHTMLAPIAndFatMorphSSE(t *testing.T) {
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

	// 1. GET / initial SSR HTML.
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / status = %d, body = %s", rec.Code, rec.Body.String())
	}
	html := rec.Body.String()
	for _, want := range []string{
		`/assets/datastar.js`,
		`data-init="@get('/stream')"`,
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

	// 4. POST /filter returns immediate Datastar Fat Morph SSE frame.
	body := bytes.NewBufferString(`{"clientId":"cid1","app":"alpha","window":"1h","hideBots":true}`)
	req := httptest.NewRequest(http.MethodPost, "/filter", body)
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /filter status = %d, body = %s", rec.Code, rec.Body.String())
	}
	sseBody := rec.Body.String()
	if !strings.Contains(sseBody, "event: datastar-patch-elements") || !strings.Contains(sseBody, `<main id="dashboard">`) {
		t.Fatalf("POST /filter missing datastar-patch-elements morph: %s", sseBody)
	}
	if !strings.Contains(sseBody, "Bots hidden") {
		t.Errorf("POST /filter response did not reflect hideBots=true")
	}

	// 5. GET /stream persistent SSE pushes initial frame + live Notify() morph frame
	// using an in-memory pipe (no TCP sockets needed).
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	pr, pw := io.Pipe()
	rw := &pipeResponseWriter{h: make(http.Header), pw: pw}
	sigJSON := url.QueryEscape(`{"clientId":"live1","app":"alpha","window":"24h","hideBots":false}`)
	streamReq := httptest.NewRequest(http.MethodGet, "/stream?datastar="+sigJSON, nil).WithContext(ctx)

	done := make(chan struct{})
	go func() {
		defer close(done)
		defer pw.Close()
		srv.ServeHTTP(rw, streamReq)
	}()

	reader := bufio.NewReader(pr)
	readSSEFrame := func() string {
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

	frame1 := readSSEFrame()
	if !strings.Contains(frame1, "event: datastar-patch-elements") || !strings.Contains(frame1, `/hello`) {
		t.Fatalf("unexpected initial SSE frame: %s", frame1)
	}

	// Append a fresh request and broadcast Notify().
	if err := st.AppendHTTPRequests([]store.HTTPRequestRow{
		{Timestamp: now.Add(-1 * time.Minute), App: "alpha", Slot: "green", Status: 200, DurationMS: 11.0, Method: "GET", Path: "/live-morph-ping", UAClass: "human", VisitorHash: "v9"},
	}); err != nil {
		t.Fatalf("AppendHTTPRequests live: %v", err)
	}
	srv.Notify()

	frame2 := readSSEFrame()
	if !strings.Contains(frame2, "event: datastar-patch-elements") || !strings.Contains(frame2, "/live-morph-ping") {
		t.Fatalf("unexpected live Notify() SSE frame: %s", frame2)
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
