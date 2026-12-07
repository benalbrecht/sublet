package soak_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const (
	statsSessionCookieName   = "sublet_stats_sid"
	datastarPatchElementsEvt = "event: datastar-patch-elements"
)

type statsAPISummary struct {
	TotalRequests  int64 `json:"total_requests"`
	UniqueVisitors int64 `json:"unique_visitors"`
	Error5xx       int64 `json:"error_5xx"`
	DeployCount    int64 `json:"deploy_count"`
	OTLPSpans      int64 `json:"otlp_spans"`
	AppMetrics     int64 `json:"app_metrics"`
}

type statsAPISnapshot struct {
	Summary statsAPISummary `json:"summary"`
}

type statsClientSignals struct {
	TabID string           `json:"tabId"`
	View  statsViewSignals `json:"view"`
}

type statsViewSignals struct {
	Page   string `json:"page"`
	Window string `json:"window"`
}

func validateStatsSummaryNonNegative(s statsAPISummary) error {
	if s.TotalRequests < 0 || s.UniqueVisitors < 0 || s.Error5xx < 0 ||
		s.DeployCount < 0 || s.OTLPSpans < 0 || s.AppMetrics < 0 {
		return fmt.Errorf("negative rollup metric in /api/stats summary: %+v", s)
	}
	return nil
}

func fetchStatsSummary(ctx context.Context, client *http.Client, baseURL string) (statsAPISummary, error) {
	reqCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, baseURL+"/api/stats", nil)
	if err != nil {
		return statsAPISummary{}, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return statsAPISummary{}, err
	}
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))
	_ = resp.Body.Close()
	if readErr != nil {
		return statsAPISummary{}, fmt.Errorf("read /api/stats: %w", readErr)
	}
	if resp.StatusCode != http.StatusOK {
		return statsAPISummary{}, fmt.Errorf("GET /api/stats returned HTTP %d", resp.StatusCode)
	}
	var snap statsAPISnapshot
	if err := json.Unmarshal(body, &snap); err != nil {
		return statsAPISummary{}, fmt.Errorf("decode /api/stats JSON: %w", err)
	}
	return snap.Summary, nil
}

// pollStatsIngestion polls GET /api/stats up to timeout asserting valid non-negative
// rollups and cumulative deploy ingestion (plus OTLP span ingestion when wantOTLP is true).
func pollStatsIngestion(ctx context.Context, baseURL string, wantOTLP bool, timeout time.Duration) (statsAPISummary, error) {
	pollCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	client := &http.Client{}
	var lastSummary statsAPISummary
	var lastErr error

	for {
		summary, err := fetchStatsSummary(pollCtx, client, baseURL)
		if err != nil {
			lastErr = err
		} else {
			if vErr := validateStatsSummaryNonNegative(summary); vErr != nil {
				return summary, vErr
			}
			lastSummary = summary
			lastErr = nil
			if summary.DeployCount > 0 && (!wantOTLP || summary.OTLPSpans > 0) {
				return summary, nil
			}
		}
		select {
		case <-pollCtx.Done():
			if lastErr != nil {
				return lastSummary, fmt.Errorf(
					"GET %s/api/stats did not satisfy ingestion check within %s (want deploy_count>0, want_otlp=%v; last=%+v): %w",
					baseURL, timeout, wantOTLP, lastSummary, lastErr,
				)
			}
			return lastSummary, fmt.Errorf(
				"GET %s/api/stats did not satisfy ingestion check within %s (want deploy_count>0, want_otlp=%v; last=%+v)",
				baseURL, timeout, wantOTLP, lastSummary,
			)
		case <-time.After(250 * time.Millisecond):
		}
	}
}

func fetchStatsSessionCookie(ctx context.Context, client *http.Client, baseURL string) (*http.Cookie, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/", nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("GET /: %w", err)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4*1024*1024))
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET / returned HTTP %d", resp.StatusCode)
	}
	for _, c := range resp.Cookies() {
		if c.Name == statsSessionCookieName && c.Value != "" {
			return c, nil
		}
	}
	return nil, fmt.Errorf("GET / did not set %s cookie", statsSessionCookieName)
}

func postStatsFilter(ctx context.Context, client *http.Client, baseURL string, cookie *http.Cookie, sigs statsClientSignals) error {
	payload, err := json.Marshal(sigs)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/filter", bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(cookie)
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("POST /filter: %w", err)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("POST /filter returned HTTP %d, want 204", resp.StatusCode)
	}
	return nil
}

func readNextSSEFrame(reader *bufio.Reader) (string, error) {
	var buf strings.Builder
	for {
		line, err := reader.ReadString('\n')
		isBlank := line == "\n" || line == "\r\n"
		if isBlank && buf.Len() == 0 {
			if err != nil {
				return "", err
			}
			continue
		}
		buf.WriteString(line)
		if isBlank {
			return buf.String(), nil
		}
		if err != nil {
			if errors.Is(err, io.EOF) && buf.Len() > 0 {
				return buf.String(), nil
			}
			return "", err
		}
	}
}

func isPatchElementsFrame(frame string) bool {
	return strings.Contains(frame, datastarPatchElementsEvt)
}

// verifyStatsSSERoundtrip runs one bounded Datastar SSE + /filter roundtrip:
// GET / (capture sublet_stats_sid) -> POST /_feed with an unseeded tabId (assert initial
// PatchElements frame) -> POST /filter changing window 24h->1h (assert 204 + second
// PatchElements frame reflecting 1h), canceling the stream context cleanly on exit.
func verifyStatsSSERoundtrip(ctx context.Context, baseURL string, timeout time.Duration) error {
	sseCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	client := &http.Client{}
	cookie, err := fetchStatsSessionCookie(sseCtx, client, baseURL)
	if err != nil {
		return err
	}

	tabID := fmt.Sprintf("soak-tab-%d", time.Now().UnixNano())
	initPayload, err := json.Marshal(statsClientSignals{
		TabID: tabID,
		View:  statsViewSignals{Page: "overview", Window: "24h"},
	})
	if err != nil {
		return err
	}
	feedReq, err := http.NewRequestWithContext(sseCtx, http.MethodPost, baseURL+"/_feed", bytes.NewReader(initPayload))
	if err != nil {
		return err
	}
	feedReq.Header.Set("Content-Type", "application/json")
	feedReq.AddCookie(cookie)

	feedResp, err := client.Do(feedReq)
	if err != nil {
		return fmt.Errorf("POST /_feed: %w", err)
	}
	defer func() {
		cancel()
		_ = feedResp.Body.Close()
	}()
	if feedResp.StatusCode != http.StatusOK {
		return fmt.Errorf("POST /_feed returned HTTP %d, want 200", feedResp.StatusCode)
	}
	if ct := feedResp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		return fmt.Errorf("POST /_feed Content-Type=%q, want text/event-stream", ct)
	}

	reader := bufio.NewReader(feedResp.Body)
	firstFrame, err := readNextSSEFrame(reader)
	if err != nil {
		return fmt.Errorf("read initial SSE frame: %w", err)
	}
	if !isPatchElementsFrame(firstFrame) {
		return fmt.Errorf("initial SSE frame missing %q", datastarPatchElementsEvt)
	}

	if err := postStatsFilter(sseCtx, client, baseURL, cookie, statsClientSignals{
		TabID: tabID,
		View:  statsViewSignals{Page: "overview", Window: "1h"},
	}); err != nil {
		return err
	}

	for {
		frame, err := readNextSSEFrame(reader)
		if err != nil {
			return fmt.Errorf("read post-filter SSE frame: %w", err)
		}
		if isPatchElementsFrame(frame) && strings.Contains(frame, "in last 1h") {
			return nil
		}
	}
}
