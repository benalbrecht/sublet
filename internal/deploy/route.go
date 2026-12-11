package deploy

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/benalbrecht/sublet/internal/probe"
	"github.com/benalbrecht/sublet/internal/traefik"
)

// publishRoute atomically writes cfg to Traefik's apps.d/ and confirms Traefik activated
// the router via the loopback API before returning. When waitDrainSettle is true (blue-green
// slot swap), it also waits CutoverSettleDelay so in-flight requests finish on the old slot.
func (e *Engine) publishRoute(ctx context.Context, cfg traefik.RouteConfig, waitDrainSettle bool) error {
	if err := e.Traefik.WriteApp(cfg); err != nil {
		return fmt.Errorf("write traefik route: %w", err)
	}
	return e.confirmTraefikRoute(ctx, cfg, waitDrainSettle)
}

func (e *Engine) confirmTraefikRoute(ctx context.Context, cfg traefik.RouteConfig, waitDrainSettle bool) error {
	apiURL := strings.TrimSpace(e.TraefikAPIURL)
	if apiURL == "" && e.CutoverDelay >= 0 {
		apiURL = traefik.DefaultAPIURL
	}
	if apiURL != "" && !strings.EqualFold(apiURL, "off") {
		confirmed, fallback, err := e.pollTraefikRouter(ctx, apiURL, cfg)
		if err != nil {
			return err
		}
		if confirmed {
			if !waitDrainSettle {
				return nil
			}
			floor := e.CutoverSettleDelay
			if floor == 0 {
				floor = defaultCutoverSettleFloor
			}
			return sleepContext(ctx, floor)
		}
		if !fallback {
			return fmt.Errorf("traefik loopback API at %s did not confirm all %d router(s) for app %s", apiURL, len(cfg.Routes), cfg.App)
		}
	}

	fallbackDelay := e.CutoverDelay
	if fallbackDelay == 0 {
		fallbackDelay = defaultCutoverFallback
	}
	return sleepContext(ctx, fallbackDelay)
}

type routerProbeState uint8

const (
	routerPending routerProbeState = iota
	routerConfirmed
	routerFallback
)

func parseTraefikLoopbackBase(apiURL string) (baseURL *url.URL, port int, pinIPv4 bool, err error) {
	u, err := url.Parse(apiURL)
	if err != nil || u.Scheme != "http" || u.Host == "" {
		return nil, 0, false, fmt.Errorf("invalid traefik API URL %q", apiURL)
	}
	host := u.Hostname()
	addr, addrErr := netip.ParseAddr(host)
	if host != "localhost" && (addrErr != nil || !addr.IsLoopback()) {
		return nil, 0, false, fmt.Errorf("traefik API URL %q must use a loopback host", apiURL)
	}
	port = 80
	if p := u.Port(); p != "" {
		port, err = strconv.Atoi(p)
		if err != nil || port <= 0 || port > 65535 {
			return nil, 0, false, fmt.Errorf("invalid traefik API port in %q", apiURL)
		}
	}
	u.Path = strings.TrimRight(u.Path, "/")
	u.RawQuery = ""
	u.Fragment = ""
	return u, port, host == "127.0.0.1", nil
}

type expectedTraefikRouter struct {
	routerName      string
	endpoint        string
	wantService     string
	wantRule        string
	wantEntryPoints []string
}

func (e *Engine) pollTraefikRouter(ctx context.Context, apiURL string, cfg traefik.RouteConfig) (confirmed bool, fallback bool, err error) {
	baseURL, port, pinIPv4, err := parseTraefikLoopbackBase(apiURL)
	if err != nil {
		return false, false, err
	}
	// Only the configured loopback API endpoint can confirm these routers, never a redirect target.
	client := probe.NewLoopbackClient(port, e.HTTPClient, pinIPv4)
	wantRetryMW := cfg.Retry && !cfg.Maintenance
	expected := traefik.ExpectedRouters(cfg)
	targets := make([]expectedTraefikRouter, len(expected))
	for i, er := range expected {
		epURL := baseURL.Clone()
		epURL.Path = baseURL.Path + "/api/http/routers/" + url.PathEscape(er.Name) + "@file"
		targets[i] = expectedTraefikRouter{
			routerName:      er.Name,
			endpoint:        epURL.String(),
			wantService:     er.Service,
			wantRule:        er.Rule,
			wantEntryPoints: er.EntryPoints,
		}
	}

	poll := 25 * time.Millisecond
	if e.PollInterval > 0 && e.PollInterval < poll {
		poll = e.PollInterval
	}
	confirmLimit := cmp.Or(e.CutoverConfirmTimeout, defaultCutoverConfirmLimit)
	deadline := time.Now().Add(confirmLimit)
	ticker := time.NewTicker(poll)
	defer ticker.Stop()

	for {
		allConfirmed := true
		for _, target := range targets {
			st, probeErr := probeTraefikRouterOnce(ctx, client, target.endpoint, cfg.App, target.routerName, target.wantService, target.wantRule, target.wantEntryPoints, wantRetryMW, cfg.TLS)
			if probeErr != nil {
				return false, false, probeErr
			}
			if st == routerFallback {
				return false, true, nil
			}
			if st != routerConfirmed {
				allConfirmed = false
				break
			}
		}
		if allConfirmed {
			return true, false, nil
		}
		if !time.Now().Before(deadline) {
			return false, false, fmt.Errorf("traefik loopback API at %s did not activate all %d router(s) for app %s within %s", apiURL, len(targets), cfg.App, confirmLimit)
		}
		select {
		case <-ctx.Done():
			return false, false, ctx.Err()
		case <-ticker.C:
		}
	}
}

func probeTraefikRouterOnce(ctx context.Context, client *http.Client, endpoint, app, routerName, wantService, wantRule string, wantEntryPoints []string, wantRetryMW, wantTLS bool) (routerProbeState, error) {
	type routerResp struct {
		Service     string          `json:"service"`
		Rule        string          `json:"rule"`
		EntryPoints []string        `json:"entryPoints"`
		Middlewares []string        `json:"middlewares"`
		TLS         *map[string]any `json:"tls"`
		Status      string          `json:"status"`
		Error       []string        `json:"error"`
	}

	reqCtx, cancel := context.WithTimeout(ctx, 1*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, endpoint, nil) // #nosec G704 -- endpoint is validated loopback Traefik API URL
	if err != nil {
		return routerPending, fmt.Errorf("invalid traefik API URL %q: %w", endpoint, err)
	}
	resp, err := client.Do(req) // #nosec G704 -- endpoint is validated loopback Traefik API URL
	if err != nil {
		if ctx.Err() != nil {
			return routerPending, ctx.Err()
		}
		if errors.Is(err, syscall.ECONNREFUSED) {
			// Loopback API disabled / not listening: fall back to fixed CutoverDelay.
			return routerFallback, nil
		}
		return routerPending, fmt.Errorf("query traefik loopback API %s: %w", endpoint, err)
	}
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, 16*1024))
	_ = resp.Body.Close()
	if readErr != nil {
		return routerPending, fmt.Errorf("read traefik router response for %s@file: %w", routerName, readErr)
	}

	if resp.StatusCode == http.StatusNotFound {
		return routerPending, nil
	}
	if resp.StatusCode != http.StatusOK {
		return routerPending, fmt.Errorf("traefik loopback API returned HTTP %d for %s@file", resp.StatusCode, routerName)
	}
	var rr routerResp
	if json.Unmarshal(body, &rr) != nil {
		return routerPending, nil
	}
	if rr.Status == "disabled" || rr.Status == "warning" || len(rr.Error) > 0 {
		detail := cmp.Or(strings.Join(rr.Error, "; "), "status="+rr.Status)
		return routerPending, fmt.Errorf("traefik rejected router %s@file (%s)", routerName, detail)
	}
	if rr.Status != "enabled" || rr.Service != wantService {
		return routerPending, nil
	}
	if rr.Rule != "" && wantRule != "" && rr.Rule != wantRule {
		return routerPending, nil
	}
	if len(rr.EntryPoints) > 0 && len(wantEntryPoints) > 0 && !equalStringSet(rr.EntryPoints, wantEntryPoints) {
		return routerPending, nil
	}
	if wantTLS && len(rr.EntryPoints) > 0 && slices.Contains(wantEntryPoints, "websecure") && rr.TLS == nil {
		return routerPending, fmt.Errorf("traefik router %s@file on websecure has no active TLS (add `http: { tls: {} }` under entryPoints.websecure in /etc/sublet/traefik.yml)", routerName)
	}
	retryName := traefik.RetryMiddlewareName(app)
	hasRetryMW := slices.ContainsFunc(rr.Middlewares, func(mw string) bool {
		return mw == retryName || mw == retryName+"@file"
	})
	if hasRetryMW != wantRetryMW {
		return routerPending, nil
	}
	return routerConfirmed, nil
}

func equalStringSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	sa := slices.Clone(a)
	sb := slices.Clone(b)
	slices.Sort(sa)
	slices.Sort(sb)
	return slices.Equal(sa, sb)
}

func sleepContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
