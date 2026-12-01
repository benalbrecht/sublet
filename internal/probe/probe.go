// Package probe provides hardened loopback HTTP healthcheck probing shared by
// deploy readiness checks and `sublet diagnose`.
package probe

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"time"
)

const defaultProbeTimeout = 2 * time.Second

func noRedirect(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}

// NewLoopbackClient returns a hardened *http.Client that never follows HTTP redirects.
// When injected is nil and pinLoopback is true, the client's transport pins every TCP dial
// strictly to 127.0.0.1:<port> so health probes can never be steered off loopback.
func NewLoopbackClient(port int, injected *http.Client, pinLoopback bool) *http.Client {
	if injected != nil {
		cp := *injected
		cp.CheckRedirect = noRedirect
		return &cp
	}
	c := &http.Client{
		Timeout:       defaultProbeTimeout,
		CheckRedirect: noRedirect,
	}
	if pinLoopback {
		pinnedAddr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
		dialer := &net.Dialer{Timeout: defaultProbeTimeout}
		c.Transport = &http.Transport{
			DisableKeepAlives: true,
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return dialer.DialContext(ctx, "tcp4", pinnedAddr)
			},
		}
	}
	return c
}

// LoopbackURL formats the default loopback probe URL for port and healthPath.
func LoopbackURL(port int, healthPath string) string {
	return fmt.Sprintf("http://127.0.0.1:%d%s", port, healthPath)
}

// HTTPOnce performs one GET healthcheck probe against targetURL using client.
// Only 2xx status codes (200..299) are treated as healthy; 3xx redirects, 4xx, and 5xx fail.
func HTTPOnce(ctx context.Context, client *http.Client, targetURL string) (statusCode int, latencyMS int64, ok bool, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return 0, 0, false, err
	}
	start := time.Now()
	resp, err := client.Do(req)
	lat := time.Since(start).Milliseconds()
	if err != nil {
		return 0, lat, false, err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return resp.StatusCode, lat, true, nil
	}
	return resp.StatusCode, lat, false, fmt.Errorf("HTTP %d from %s", resp.StatusCode, targetURL)
}
