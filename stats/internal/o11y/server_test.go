package o11y

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/binary"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/benalbrecht/sublet/stats/internal/store"
)

func protoFieldBytes(fieldNum int, data []byte) []byte {
	var buf []byte
	buf = binary.AppendUvarint(buf, uint64(fieldNum<<3|2))
	buf = binary.AppendUvarint(buf, uint64(len(data)))
	return append(buf, data...)
}

func protoFieldFixed64(fieldNum int, val uint64) []byte {
	var buf []byte
	buf = binary.AppendUvarint(buf, uint64(fieldNum<<3|1))
	return binary.LittleEndian.AppendUint64(buf, val)
}

func TestO11yServerEndToEndPeerCredProtoJSONGzipAndProm(t *testing.T) {
	tmpDir, err := os.MkdirTemp("/tmp", "sublet-stats-o11y-*") //nolint:usetesting // short /tmp path required for Unix socket sun_path limit
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmpDir) })

	dbPath := filepath.Join(tmpDir, "stats.duckdb")
	st, err := store.Open(t.Context(), dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	subuidPath := filepath.Join(tmpDir, "subuid")
	if err := os.WriteFile(subuidPath, []byte("sublet-builder:165536:65536\nsublet-runtime:231072:65536000\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	uidMapPath := filepath.Join(tmpDir, "uidmap.json")
	if err := os.WriteFile(uidMapPath, []byte(`{"version":1,"generation":1,"apps":{"app-a":1,"app-b":65537}}`), 0o644); err != nil {
		t.Fatal(err)
	}

	var curUID atomic.Uint32
	curUID.Store(231072) // app-a (subuidStart=231072 + offset 1 - 1)

	sockPath := filepath.Join(tmpDir, "otlp.sock")
	ready := make(chan struct{})
	srv := NewServer(ServerConfig{
		SocketPath:    sockPath,
		UIDMapPath:    uidMapPath,
		SubUIDPath:    subuidPath,
		Store:         st,
		MaxReqsPerSec: 100,
		BurstReqs:     100,
		PeerUIDFunc:   func(net.Conn) (uint32, error) { return curUID.Load(), nil },
		OnReady:       func() { close(ready) },
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	errCh := make(chan error, 1)
	go func() { errCh <- srv.Run(ctx) }()
	<-ready

	newClient := func() *http.Client {
		return &http.Client{
			Timeout: 3 * time.Second,
			Transport: &http.Transport{
				DisableKeepAlives: true, // force fresh Accept() so curUID changes take effect immediately
				DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
					var d net.Dialer
					return d.DialContext(ctx, "unix", sockPath)
				},
			},
		}
	}
	client := newClient()

	// 1. JSON traces with forged service.name="app-b" must still be stamped under "app-a" (SO_PEERCRED).
	nowNS := uint64(time.Now().UnixNano())
	jsonTrace := `{"resourceSpans":[{"resource":{"attributes":[{"key":"service.name","value":{"stringValue":"app-b"}}]},"scopeSpans":[{"spans":[{"traceId":"abcd","spanId":"1234","name":"GET /hello","startTimeUnixNano":"` +
		strconvFormatUint(nowNS) + `","endTimeUnixNano":"` + strconvFormatUint(nowNS+5_000_000) + `"}]}]}]}`
	resp, err := client.Post("http://unix/v1/traces", "application/json", strings.NewReader(jsonTrace))
	if err != nil {
		t.Fatalf("POST JSON trace: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST JSON trace status = %d, want 200", resp.StatusCode)
	}

	// 2. Gzip-compressed protobuf trace.
	span := append(protoFieldBytes(1, []byte{1, 2, 3, 4}), protoFieldBytes(2, []byte{5, 6})...)
	span = append(span, protoFieldBytes(5, []byte("POST /orders"))...)
	span = append(span, protoFieldFixed64(7, nowNS)...)
	span = append(span, protoFieldFixed64(8, nowNS+2_000_000)...)
	pbTrace := protoFieldBytes(1, protoFieldBytes(2, protoFieldBytes(2, span)))
	var gzBuf bytes.Buffer
	gzw := gzip.NewWriter(&gzBuf)
	_, _ = gzw.Write(pbTrace)
	_ = gzw.Close()
	gzReq, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://unix/v1/traces", &gzBuf)
	gzReq.Header.Set("Content-Type", "application/x-protobuf")
	gzReq.Header.Set("Content-Encoding", "gzip")
	gzResp, err := client.Do(gzReq)
	if err != nil {
		t.Fatalf("POST gzip protobuf trace: %v", err)
	}
	_ = gzResp.Body.Close()
	if gzResp.StatusCode != http.StatusOK {
		t.Fatalf("POST gzip protobuf trace status = %d, want 200", gzResp.StatusCode)
	}

	// 3. Prometheus scrape payload.
	promResp, err := client.Post("http://unix/v1/prom", "text/plain", strings.NewReader("# HELP x\nhttp_jobs_total{env=\"prod\"} 7\n"))
	if err != nil {
		t.Fatalf("POST /v1/prom: %v", err)
	}
	_ = promResp.Body.Close()
	if promResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /v1/prom status = %d, want 200", promResp.StatusCode)
	}

	// 4. Unauthorized UID is rejected (connection closed on Accept).
	curUID.Store(999999)
	if unauthResp, uErr := client.Post("http://unix/v1/traces", "application/json", strings.NewReader("{}")); uErr == nil {
		_ = unauthResp.Body.Close()
		t.Fatalf("expected unauthorized UID to be rejected, got status %d", unauthResp.StatusCode)
	}

	// Shutdown flushes all queued batches cleanly.
	cancel()
	if sErr := <-errCh; sErr != nil {
		t.Fatalf("Server.Run shutdown: %v", sErr)
	}

	// Verify app-a got 2 spans + 1 metric, and app-b got 0 (anti-spoofing!).
	viewA, err := st.QueryDashboard(t.Context(), store.Filter{App: "app-a", Window: "1h"}, time.Now())
	if err != nil {
		t.Fatalf("QueryDashboard(app-a): %v", err)
	}
	if viewA.Summary.OTLPSpans != 2 || viewA.Summary.AppMetrics != 1 {
		t.Fatalf("app-a summary = (spans=%d, metrics=%d), want (2, 1)", viewA.Summary.OTLPSpans, viewA.Summary.AppMetrics)
	}
	viewB, err := st.QueryDashboard(t.Context(), store.Filter{App: "app-b", Window: "1h"}, time.Now())
	if err != nil {
		t.Fatalf("QueryDashboard(app-b): %v", err)
	}
	if viewB.Summary.OTLPSpans != 0 || viewB.Summary.AppMetrics != 0 {
		t.Fatalf("app-b unexpectedly received spoofed telemetry: spans=%d metrics=%d", viewB.Summary.OTLPSpans, viewB.Summary.AppMetrics)
	}
}

func strconvFormatUint(v uint64) string {
	var buf [20]byte
	i := len(buf)
	for v >= 10 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	i--
	buf[i] = byte('0' + v)
	return string(buf[i:])
}
