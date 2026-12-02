package o11y

import (
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/benalbrecht/sublet/stats/internal/store"
)

const (
	// DefaultSocketPath is the default UDS path served by sublet-stats.
	DefaultSocketPath = "/run/sublet-o11y/otlp.sock"
	maxOTLPBodyBytes  = 4 << 20
	maxPromBodyBytes  = 2 << 20
	defaultReqsPerSec = 20.0
	defaultBurstReqs  = 40
	defaultQueueSize  = 64
)

// ServerConfig configures the sublet-stats UDS O11y collector.
type ServerConfig struct {
	SocketPath    string
	UIDMapPath    string
	SubUIDPath    string
	RuntimeUser   string
	Store         *store.Store
	MaxReqsPerSec float64
	BurstReqs     int
	QueueSize     int
	PeerUIDFunc   func(net.Conn) (uint32, error) // optional test override
	OnReady       func()                         // optional test hook
}

type peerAppKey struct{}

// Server receives OTLP/HTTP and Prometheus scrapes over a UDS gated by kernel SO_PEERCRED.
type Server struct {
	cfg      ServerConfig
	resolver *UIDResolver
	limiter  *appRateLimiter
	queue    chan store.IngestBatch
}

// NewServer constructs an O11y UDS collector Server.
func NewServer(cfg ServerConfig) *Server {
	cfg.SocketPath = cmp.Or(cfg.SocketPath, DefaultSocketPath)
	cfg.UIDMapPath = cmp.Or(cfg.UIDMapPath, DefaultUIDMapPath)
	cfg.SubUIDPath = cmp.Or(cfg.SubUIDPath, DefaultSubUIDPath)
	cfg.RuntimeUser = cmp.Or(cfg.RuntimeUser, DefaultRuntimeUser)
	if cfg.MaxReqsPerSec <= 0 {
		cfg.MaxReqsPerSec = defaultReqsPerSec
	}
	if cfg.BurstReqs <= 0 {
		cfg.BurstReqs = defaultBurstReqs
	}
	if cfg.QueueSize <= 0 {
		cfg.QueueSize = defaultQueueSize
	}
	if cfg.PeerUIDFunc == nil {
		cfg.PeerUIDFunc = peerUID
	}
	return &Server{
		cfg:      cfg,
		resolver: NewUIDResolver(cfg.UIDMapPath, cfg.SubUIDPath, cfg.RuntimeUser),
		limiter:  newAppRateLimiter(cfg.MaxReqsPerSec, cfg.BurstReqs),
		queue:    make(chan store.IngestBatch, cfg.QueueSize),
	}
}

// Run listens on the configured UDS and ingests verified OTLP/Prometheus batches
// into DuckDB until ctx is canceled.
func (s *Server) Run(ctx context.Context) error {
	if err := os.MkdirAll(filepath.Dir(s.cfg.SocketPath), 0o755); err != nil { // #nosec G301 -- 0755 socket dir allows app UID slices to traverse
		return fmt.Errorf("mkdir o11y socket dir: %w", err)
	}
	_ = os.Remove(s.cfg.SocketPath)

	var lc net.ListenConfig
	rawLn, err := lc.Listen(ctx, "unix", s.cfg.SocketPath)
	if err != nil {
		return fmt.Errorf("listen o11y uds %q: %w", s.cfg.SocketPath, err)
	}
	if err := os.Chmod(s.cfg.SocketPath, 0o666); err != nil { // #nosec G302 -- access gated by kernel SO_PEERCRED + uidmap.json
		_ = rawLn.Close()
		return fmt.Errorf("chmod o11y uds %q: %w", s.cfg.SocketPath, err)
	}

	ln := &peerCredListener{
		Listener:    rawLn,
		resolver:    s.resolver,
		peerUIDFunc: s.cfg.PeerUIDFunc,
	}

	httpSrv := &http.Server{
		Handler:           http.HandlerFunc(s.handleRequest),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       60 * time.Second,
		ConnContext: func(ctx context.Context, c net.Conn) context.Context {
			if pc, ok := c.(*peerCredConn); ok {
				return context.WithValue(ctx, peerAppKey{}, pc.app)
			}
			return ctx
		},
	}

	var flushWG sync.WaitGroup
	flushWG.Go(func() {
		s.flushLoop(context.WithoutCancel(ctx))
	})

	if s.cfg.OnReady != nil {
		s.cfg.OnReady()
	}

	errCh := make(chan error, 1)
	go func() {
		if sErr := httpSrv.Serve(ln); sErr != nil && !errors.Is(sErr, http.ErrServerClosed) {
			errCh <- sErr
		}
		close(errCh)
	}()

	var runErr error
	select {
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutCtx)
	case sErr := <-errCh:
		runErr = sErr
	}

	close(s.queue)
	flushWG.Wait()
	_ = os.Remove(s.cfg.SocketPath)
	return runErr
}

func (s *Server) flushLoop(baseCtx context.Context) {
	for batch := range s.queue {
		if s.cfg.Store == nil {
			continue
		}
		fCtx, cancel := context.WithTimeout(baseCtx, 10*time.Second)
		if err := s.cfg.Store.IngestBatch(fCtx, batch); err != nil {
			slog.Warn("o11y ingest batch failed", "err", err)
		}
		cancel()
	}
}

func (s *Server) handleRequest(w http.ResponseWriter, r *http.Request) {
	app, _ := r.Context().Value(peerAppKey{}).(string)
	if app == "" {
		http.Error(w, "unauthorized peer", http.StatusForbidden)
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !s.limiter.allow(app) {
		http.Error(w, "rate limit exceeded", http.StatusTooManyRequests)
		return
	}

	maxBytes := int64(maxOTLPBodyBytes)
	if r.URL.Path == "/v1/prom" {
		maxBytes = maxPromBodyBytes
	}
	body, status, err := readBoundedBody(r, maxBytes)
	if err != nil {
		http.Error(w, err.Error(), status)
		return
	}

	batch, status, err := decodeO11yBatch(app, r.URL.Path, r.Header.Get("Content-Type"), body, time.Now())
	if err != nil {
		http.Error(w, err.Error(), status)
		return
	}
	if len(batch.OTLPSpans) == 0 && len(batch.AppMetrics) == 0 && len(batch.AppEvents) == 0 {
		w.WriteHeader(http.StatusOK)
		return
	}

	select {
	case s.queue <- batch:
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{}`))
	default:
		http.Error(w, "ingest queue full", http.StatusTooManyRequests)
	}
}

func readBoundedBody(r *http.Request, maxBytes int64) ([]byte, int, error) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxBytes+1))
	if err != nil {
		return nil, http.StatusBadRequest, errors.New("read body failed")
	}
	if int64(len(raw)) > maxBytes {
		return nil, http.StatusRequestEntityTooLarge, errors.New("payload too large")
	}
	if !strings.EqualFold(strings.TrimSpace(r.Header.Get("Content-Encoding")), "gzip") {
		return raw, http.StatusOK, nil
	}
	gz, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		return nil, http.StatusBadRequest, errors.New("invalid gzip body")
	}
	defer func() { _ = gz.Close() }()
	unpacked, err := io.ReadAll(io.LimitReader(gz, maxBytes+1))
	if err != nil {
		return nil, http.StatusBadRequest, errors.New("decompress gzip body failed")
	}
	if int64(len(unpacked)) > maxBytes {
		return nil, http.StatusRequestEntityTooLarge, errors.New("decompressed payload too large")
	}
	return unpacked, http.StatusOK, nil
}

func decodeO11yBatch(app, path, ct string, body []byte, now time.Time) (store.IngestBatch, int, error) {
	switch path {
	case "/v1/traces":
		spans, err := DecodeTraces(app, ct, body, now)
		if err != nil {
			return store.IngestBatch{}, http.StatusBadRequest, err
		}
		return store.IngestBatch{OTLPSpans: spans}, http.StatusOK, nil
	case "/v1/metrics":
		metrics, err := DecodeMetrics(app, ct, body, now)
		if err != nil {
			return store.IngestBatch{}, http.StatusBadRequest, err
		}
		return store.IngestBatch{AppMetrics: metrics}, http.StatusOK, nil
	case "/v1/logs":
		events, err := DecodeLogs(app, ct, body, now)
		if err != nil {
			return store.IngestBatch{}, http.StatusBadRequest, err
		}
		return store.IngestBatch{AppEvents: events}, http.StatusOK, nil
	case "/v1/prom":
		metrics := DecodePrometheus(app, body, now)
		return store.IngestBatch{AppMetrics: metrics}, http.StatusOK, nil
	default:
		return store.IngestBatch{}, http.StatusNotFound, errors.New("unknown endpoint")
	}
}

type peerCredListener struct {
	net.Listener
	resolver    *UIDResolver
	peerUIDFunc func(net.Conn) (uint32, error)
}

type peerCredConn struct {
	net.Conn
	app string
}

func (l *peerCredListener) Accept() (net.Conn, error) {
	for {
		conn, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		uid, err := l.peerUIDFunc(conn)
		if err != nil {
			_ = conn.Close()
			continue
		}
		app, ok := l.resolver.LookupApp(uid)
		if !ok {
			_ = conn.Close()
			continue
		}
		return &peerCredConn{Conn: conn, app: app}, nil
	}
}

type appRateLimiter struct {
	mu      sync.Mutex
	rate    float64
	burst   float64
	buckets map[string]*tokenBucket
}

type tokenBucket struct {
	tokens float64
	last   time.Time
}

func newAppRateLimiter(rate float64, burst int) *appRateLimiter {
	return &appRateLimiter{
		rate:    rate,
		burst:   float64(burst),
		buckets: make(map[string]*tokenBucket),
	}
}

func (l *appRateLimiter) allow(app string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	b, ok := l.buckets[app]
	if !ok {
		b = &tokenBucket{tokens: l.burst, last: now}
		l.buckets[app] = b
	}
	elapsed := now.Sub(b.last).Seconds()
	if elapsed > 0 {
		b.tokens = min(l.burst, b.tokens+elapsed*l.rate)
		b.last = now
	}
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}
