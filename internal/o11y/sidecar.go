package o11y

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"
)

const (
	// DefaultSocketDir is the host directory holding the preserved sublet-stats O11y UDS.
	DefaultSocketDir = "/run/sublet-o11y"
	// DefaultSocketName is the Unix domain socket filename inside DefaultSocketDir.
	DefaultSocketName = "otlp.sock"
	// DefaultSocketPath is the default host path to the O11y UDS.
	DefaultSocketPath = DefaultSocketDir + "/" + DefaultSocketName
	// ContainerSocketDir is the mount path inside app_<app>_o11y.container.
	ContainerSocketDir = "/run/sublet-o11y"
	// DefaultListenAddr is the OTLP/HTTP port exposed on app_<app>_net (alias: otel).
	DefaultListenAddr = ":4318"
	// DefaultOTLPPort is the numeric OTLP/HTTP port.
	DefaultOTLPPort = 4318

	// MaxOTLPBodyBytes caps incoming OTLP/HTTP request bodies (4 MiB).
	MaxOTLPBodyBytes = 4 << 20
	// MaxPromBodyBytes caps scraped Prometheus /metrics response bodies (2 MiB).
	MaxPromBodyBytes = 2 << 20

	maxUpstreamRespBytes = 64 << 10
	forwardTimeout       = 10 * time.Second
	scrapeTimeout        = 5 * time.Second
)

// SidecarConfig configures `sublet _o11y-sidecar`.
type SidecarConfig struct {
	ListenAddr     string
	UDSPath        string
	ScrapeURL      string
	ScrapeInterval time.Duration
	OnReady        func(listenAddr string) // optional test hook when listening on :0
}

// RunSidecar runs the OTLP/HTTP-to-UDS forwarder and optional private /metrics
// scraper until ctx is canceled.
func RunSidecar(ctx context.Context, cfg SidecarConfig) error {
	listenAddr := cmp.Or(cfg.ListenAddr, DefaultListenAddr)
	udsPath := cmp.Or(cfg.UDSPath, DefaultSocketPath)
	scrapeInterval := cfg.ScrapeInterval
	if scrapeInterval <= 0 {
		scrapeInterval = 30 * time.Second
	}

	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", listenAddr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", listenAddr, err)
	}
	defer func() { _ = ln.Close() }()

	udsClient := newUDSClient(udsPath)
	srv := &http.Server{
		Handler:           newForwardHandler(udsClient),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	if cfg.ScrapeURL != "" {
		go runMetricsScraper(ctx, cfg.ScrapeURL, scrapeInterval, udsClient)
	}

	if cfg.OnReady != nil {
		cfg.OnReady(ln.Addr().String())
	}

	errCh := make(chan error, 1)
	go func() {
		if sErr := srv.Serve(ln); sErr != nil && !errors.Is(sErr, http.ErrServerClosed) {
			errCh <- sErr
		}
		close(errCh)
	}()

	select {
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
		return nil
	case sErr := <-errCh:
		return sErr
	}
}

func newUDSClient(udsPath string) *http.Client {
	dialer := &net.Dialer{Timeout: 3 * time.Second}
	return &http.Client{
		Timeout: forwardTimeout,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return dialer.DialContext(ctx, "unix", udsPath)
			},
			MaxIdleConns:        8,
			MaxIdleConnsPerHost: 8,
			IdleConnTimeout:     30 * time.Second,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func newForwardHandler(udsClient *http.Client) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var targetURL string
		switch r.URL.Path {
		case "/v1/traces":
			targetURL = "http://unix/v1/traces"
		case "/v1/metrics":
			targetURL = "http://unix/v1/metrics"
		case "/v1/logs":
			targetURL = "http://unix/v1/logs"
		default:
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}

		body, err := io.ReadAll(io.LimitReader(r.Body, MaxOTLPBodyBytes+1))
		if err != nil {
			http.Error(w, "failed to read request body", http.StatusBadRequest)
			return
		}
		if len(body) > MaxOTLPBodyBytes {
			http.Error(w, "payload too large", http.StatusRequestEntityTooLarge)
			return
		}

		upReq, err := http.NewRequestWithContext(r.Context(), http.MethodPost, targetURL, bytes.NewReader(body))
		if err != nil {
			http.Error(w, "invalid upstream request", http.StatusInternalServerError)
			return
		}
		if ct := r.Header.Get("Content-Type"); ct != "" {
			upReq.Header.Set("Content-Type", ct)
		}
		if ce := r.Header.Get("Content-Encoding"); ce != "" {
			upReq.Header.Set("Content-Encoding", ce)
		}

		resp, err := udsClient.Do(upReq) // #nosec G704 -- fixed UDS transport with allowlisted OTLP path
		if err != nil {
			http.Error(w, "o11y collector unavailable", http.StatusServiceUnavailable)
			return
		}
		defer func() { _ = resp.Body.Close() }()

		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, maxUpstreamRespBytes))
		if ct := resp.Header.Get("Content-Type"); ct != "" {
			w.Header().Set("Content-Type", ct)
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(respBody)
	})
}

func runMetricsScraper(ctx context.Context, scrapeURL string, interval time.Duration, udsClient *http.Client) {
	scrapeClient := &http.Client{
		Timeout: scrapeTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			scrapeOnce(ctx, scrapeClient, scrapeURL, udsClient)
		}
	}
}

func scrapeOnce(ctx context.Context, scrapeClient *http.Client, scrapeURL string, udsClient *http.Client) {
	reqCtx, cancel := context.WithTimeout(ctx, scrapeTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, scrapeURL, nil)
	if err != nil {
		return
	}
	req.Header.Set("Accept", "application/openmetrics-text;version=1.0.0;q=0.5,text/plain;version=0.0.4;q=0.4,*/*;q=0.1")
	resp, err := scrapeClient.Do(req)
	if err != nil {
		return
	}
	body, rErr := io.ReadAll(io.LimitReader(resp.Body, MaxPromBodyBytes+1))
	_ = resp.Body.Close()
	if rErr != nil || resp.StatusCode != http.StatusOK || len(body) == 0 || len(body) > MaxPromBodyBytes {
		return
	}

	fwdCtx, fwdCancel := context.WithTimeout(ctx, forwardTimeout)
	defer fwdCancel()
	upReq, err := http.NewRequestWithContext(fwdCtx, http.MethodPost, "http://unix/v1/prom", bytes.NewReader(body))
	if err != nil {
		return
	}
	if ct := resp.Header.Get("Content-Type"); ct != "" {
		upReq.Header.Set("Content-Type", ct)
	} else {
		upReq.Header.Set("Content-Type", "text/plain; version=0.0.4")
	}
	upResp, err := udsClient.Do(upReq)
	if err != nil {
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(upResp.Body, maxUpstreamRespBytes))
	_ = upResp.Body.Close()
}
