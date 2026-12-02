package o11y

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestRunSidecarForwardsOTLPAndScrapesMetrics(t *testing.T) {
	// Use a short socket dir under /tmp to stay within macOS/Linux sun_path limits.
	sockDir, err := os.MkdirTemp("/tmp", "sublet-o11y-*") //nolint:usetesting // short /tmp path required for Unix socket sun_path limit
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "otlp.sock")

	type receivedReq struct {
		path string
		ct   string
		ce   string
		body string
	}
	var mu sync.Mutex
	var got []receivedReq
	promCh := make(chan receivedReq, 4)

	udsLn, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	udsSrv := &http.Server{
		ReadHeaderTimeout: 5 * time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			rec := receivedReq{
				path: r.URL.Path,
				ct:   r.Header.Get("Content-Type"),
				ce:   r.Header.Get("Content-Encoding"),
				body: string(b),
			}
			mu.Lock()
			got = append(got, rec)
			mu.Unlock()
			if r.URL.Path == "/v1/prom" {
				select {
				case promCh <- rec:
				default:
				}
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		}),
	}
	go func() { _ = udsSrv.Serve(udsLn) }()
	t.Cleanup(func() { _ = udsSrv.Close() })

	metricsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/metrics" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/plain; version=0.0.4")
		_, _ = w.Write([]byte("app_requests_total 42\n"))
	}))
	t.Cleanup(metricsSrv.Close)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	readyCh := make(chan string, 1)
	errCh := make(chan error, 1)
	go func() {
		errCh <- RunSidecar(ctx, SidecarConfig{
			ListenAddr:     "127.0.0.1:0",
			UDSPath:        sockPath,
			ScrapeURL:      metricsSrv.URL + "/metrics",
			ScrapeInterval: 40 * time.Millisecond,
			OnReady:        func(addr string) { readyCh <- addr },
		})
	}()

	var addr string
	select {
	case addr = <-readyCh:
	case sErr := <-errCh:
		t.Fatalf("RunSidecar exited early: %v", sErr)
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for sidecar ready")
	}

	client := &http.Client{Timeout: 3 * time.Second}

	// 1. Valid OTLP POST /v1/traces forwards body + headers over UDS.
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://"+addr+"/v1/traces", strings.NewReader(`{"resourceSpans":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Content-Encoding", "gzip")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("POST /v1/traces: %v", err)
	}
	respBody, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(respBody) != `{"ok":true}` {
		t.Fatalf("POST /v1/traces = (%d, %q)", resp.StatusCode, respBody)
	}

	// 2. Unknown path returns 404; GET on /v1/traces returns 405.
	badPathResp, err := client.Post("http://"+addr+"/v1/unknown", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	_ = badPathResp.Body.Close()
	if badPathResp.StatusCode != http.StatusNotFound {
		t.Fatalf("POST /v1/unknown = %d, want 404", badPathResp.StatusCode)
	}

	getResp, err := client.Get("http://" + addr + "/v1/traces")
	if err != nil {
		t.Fatal(err)
	}
	_ = getResp.Body.Close()
	if getResp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET /v1/traces = %d, want 405", getResp.StatusCode)
	}

	// 3. Oversized payload (>4 MiB) returns 413 without hitting upstream.
	bigResp, err := client.Post("http://"+addr+"/v1/metrics", "application/x-protobuf", bytes.NewReader(make([]byte, MaxOTLPBodyBytes+10)))
	if err != nil {
		t.Fatal(err)
	}
	_ = bigResp.Body.Close()
	if bigResp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized POST = %d, want 413", bigResp.StatusCode)
	}

	// 4. Scraper posts /metrics to /v1/prom over UDS.
	select {
	case rec := <-promCh:
		if !strings.Contains(rec.body, "app_requests_total 42") {
			t.Fatalf("unexpected scraped prom body: %q", rec.body)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for scraped /v1/prom delivery")
	}

	cancel()
	if sErr := <-errCh; sErr != nil {
		t.Fatalf("RunSidecar shutdown error: %v", sErr)
	}

	mu.Lock()
	defer mu.Unlock()
	foundTrace := false
	for _, r := range got {
		if r.path == "/v1/traces" && r.ct == "application/json" && r.ce == "gzip" && r.body == `{"resourceSpans":[]}` {
			foundTrace = true
		}
	}
	if !foundTrace {
		t.Fatalf("did not observe forwarded /v1/traces request, got %+v", got)
	}
}
