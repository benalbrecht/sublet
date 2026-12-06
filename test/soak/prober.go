//go:build linux && podman && soak

package soak_test

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

func traefikHTTPClient(host string) *http.Client {
	dialer := &net.Dialer{Timeout: 2 * time.Second}
	return &http.Client{
		Timeout: 3 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true, ServerName: host},
			DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
				return dialer.DialContext(ctx, network, "127.0.0.1:443")
			},
		},
	}
}

type appProbeState struct {
	strict        bool
	windowID      uint64              // bumped whenever a continuous live window breaks (strict->false or Traefik pause)
	transitionID  uint64              // bumped on every live state/body transition
	inCutover     bool                // true when allowedBodies spans multiple candidate bodies (blue-green/rollback cutover)
	allowedBodies map[string]struct{} // immutable set; nil/empty skips body assertion
	pinnedVer     string              // non-empty when allowedBodies has a single pinned APP_VER
	pinnedAt      time.Time
}

type probeSnapshot struct {
	active        bool
	windowID      uint64
	transitionID  uint64
	inCutover     bool
	allowedBodies map[string]struct{}
	pinnedVer     string
	pinnedAt      time.Time
}

func (s probeSnapshot) windowState() probeWindowState {
	return probeWindowState{
		active:       s.active,
		windowID:     s.windowID,
		transitionID: s.transitionID,
	}
}

type liveProber struct {
	env *soakEnv

	mu           sync.RWMutex
	apps         map[string]*appProbeState
	bgGate       *blueGreenProbeGate
	traefikPause atomic.Bool   // legacy hint; primary restart suppression uses env.events.IsCoveredByDisruptiveNemesis
	wsGen        atomic.Uint64 // monotonic generation bumped on Traefik pause transitions

	httpTotal          atomic.Int64
	httpUnexpected5xx  atomic.Int64
	httpBodyMismatches atomic.Int64
	wsFrames           atomic.Int64
	wsUnexpectedDrops  atomic.Int64

	cancel context.CancelFunc
	wg     sync.WaitGroup
}

func (p *liveProber) HTTPAttempts() int64 { return p.httpTotal.Load() }
func (p *liveProber) WSFramesOK() int64   { return p.wsFrames.Load() }

func (p *liveProber) isCoveredByRestart(app string, reqStartMS, reqEndMS int64) bool {
	return p.env.events.IsCoveredByDisruptiveNemesis(app, reqStartMS, reqEndMS, restartGraceMS)
}

func newLiveProber(env *soakEnv) *liveProber {
	return &liveProber{
		env:    env,
		apps:   map[string]*appProbeState{},
		bgGate: newBlueGreenProbeGate(),
	}
}

func (p *liveProber) BeginBlueGreenDeploy(app string) uint64 {
	return p.bgGate.Begin(app)
}

func (p *liveProber) ResolveBlueGreenDeploy(app string, token uint64, excused bool) {
	p.bgGate.Resolve(app, token, excused, p.emitDeferredFailure)
}

func (p *liveProber) emitDeferredFailure(f deferredProbeFailure) {
	var n int64
	if f.category == "http_status_mismatch" {
		n = p.httpBodyMismatches.Add(1)
	} else {
		n = p.httpUnexpected5xx.Add(1)
	}
	if n <= 10 {
		p.env.recordFailure(f.batch, f.category, "%s", f.msg)
	}
}

func (p *liveProber) recordAvailabilityFailure(app, category, format string, args ...any) {
	f := deferredProbeFailure{
		batch:    int(p.env.metrics.Batches.Load()),
		category: category,
		msg:      fmt.Sprintf(format, args...),
	}
	p.bgGate.RecordOrDefer(app, f, p.emitDeferredFailure)
}

func (p *liveProber) ensureAppLocked(app string) *appProbeState {
	st := p.apps[app]
	if st == nil {
		st = &appProbeState{}
		p.apps[app] = st
	}
	return st
}

func (p *liveProber) SetStrictHTTP(app string, strict bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	st := p.ensureAppLocked(app)
	st.strict = strict
	if !strict {
		st.allowedBodies = nil
		st.inCutover = false
		st.pinnedVer = ""
		st.pinnedAt = time.Time{}
		st.windowID++
	}
	st.transitionID++
}

// SetStrictHTTPBodies enables strict HTTP probing for app and constrains GET / responses
// to HTTP 200 with a trimmed body in bodies. Passing no non-empty bodies disables body matching
// while keeping strict 5xx checks enabled.
func (p *liveProber) SetStrictHTTPBodies(app string, bodies ...string) {
	var allowed map[string]struct{}
	var singleBody string
	for _, b := range bodies {
		b = strings.TrimSpace(b)
		if b == "" {
			continue
		}
		if allowed == nil {
			allowed = make(map[string]struct{}, len(bodies))
		}
		allowed[b] = struct{}{}
		singleBody = b
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	st := p.ensureAppLocked(app)
	st.strict = true
	st.allowedBodies = allowed
	st.inCutover = len(allowed) > 1
	if len(allowed) == 1 {
		if ver, _, ok := strings.Cut(singleBody, ":"); ok && ver != "" {
			if st.pinnedVer != ver {
				st.pinnedVer = ver
				st.pinnedAt = time.Now()
			}
		} else {
			st.pinnedVer = ""
			st.pinnedAt = time.Time{}
		}
	} else {
		st.pinnedVer = ""
		st.pinnedAt = time.Time{}
	}
	st.transitionID++
}

func (p *liveProber) SetTraefikPaused(paused bool) {
	p.traefikPause.Store(paused)
	p.wsGen.Add(1)
}

func (p *liveProber) StrictApps() []string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	var strict []string
	for app, st := range p.apps {
		if st.strict {
			strict = append(strict, app)
		}
	}
	slices.Sort(strict)
	return strict
}

func (p *liveProber) Start(parent context.Context, apps []string, wsApp string) {
	p.StartWithSwap(parent, apps, wsApp, "")
}

// StartWithSwap starts the HTTP probers, untouched sibling WS prober, and—when swapApp is
// non-empty—both the in-flight slow HTTP (/slow?ms=1500) and swapped-app WS reconnect probers.
func (p *liveProber) StartWithSwap(parent context.Context, apps []string, wsApp, swapApp string) {
	ctx, cancel := context.WithCancel(parent)
	p.cancel = cancel

	for _, app := range apps {
		p.wg.Go(func() {
			p.runHTTPProbe(ctx, app)
		})
	}
	if wsApp != "" {
		p.wg.Go(func() {
			p.runWSProbe(ctx, wsApp)
		})
	}
	if swapApp != "" {
		p.wg.Go(func() {
			p.runSlowHTTPProbe(ctx, swapApp)
		})
		p.wg.Go(func() {
			p.runSwapWSProbe(ctx, swapApp)
		})
	}
}

func (p *liveProber) Stop() {
	if p.cancel != nil {
		p.cancel()
	}
	p.wg.Wait()
}

func (p *liveProber) snapshot(app string) probeSnapshot {
	p.mu.RLock()
	defer p.mu.RUnlock()
	st := p.apps[app]
	if st == nil {
		return probeSnapshot{}
	}
	return probeSnapshot{
		active:        st.strict,
		windowID:      st.windowID,
		transitionID:  st.transitionID,
		inCutover:     st.inCutover,
		allowedBodies: st.allowedBodies,
		pinnedVer:     st.pinnedVer,
		pinnedAt:      st.pinnedAt,
	}
}

// runSlowHTTPProbe continuously sends 1.5s in-flight GET /slow?ms=1500 requests against app
// while strict probing is active, asserting that blue-green cutovers drain cleanly with 0 5xx
// or premature disconnects. SlowInFlightOK counts only requests that genuinely spanned a live
// cutover/rollback transition within the same continuous strict window.
func sleepOrDone(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

func (p *liveProber) runSlowHTTPProbe(ctx context.Context, app string) {
	host := app + ".sublet.test"
	client := traefikHTTPClient(host)
	client.Timeout = 10 * time.Second

	for ctx.Err() == nil {
		if delay := p.probeSlowHTTPOnce(ctx, app, host, client); delay > 0 {
			if !sleepOrDone(ctx, delay) {
				return
			}
		}
	}
}

func (p *liveProber) probeSlowHTTPOnce(ctx context.Context, app, host string, client *http.Client) time.Duration {
	start := p.snapshot(app)
	if !start.active {
		return 150 * time.Millisecond
	}

	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+host+"/slow?ms=1500", nil)
	reqStartMS := p.env.events.NowMS()
	resp, err := client.Do(req)
	reqEndMS := p.env.events.NowMS()
	end := p.snapshot(app)
	sameWindow := sameLiveWindow(start.windowState(), end.windowState()) && ctx.Err() == nil
	if err != nil {
		if sameWindow {
			covered := p.isCoveredByRestart(app, reqStartMS, reqEndMS)
			p.env.events.Record(soakEvent{
				Actor:    "prober",
				Op:       "http_slow_err",
				App:      app,
				Batch:    int(p.env.metrics.Batches.Load()),
				TStartMS: reqStartMS,
				TEndMS:   reqEndMS,
				Error:    err.Error(),
			})
			if !covered {
				p.recordAvailabilityFailure(app, "http_slow_err",
					"in-flight slow GET /slow?ms=1500 on live blue-green app %s failed: %v", app, err)
			}
		}
		return 100 * time.Millisecond
	}
	bodyBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()
	if !sameWindow {
		return 0
	}
	body := strings.TrimSpace(string(bodyBytes))
	if resp.StatusCode != http.StatusOK {
		covered := p.isCoveredByRestart(app, reqStartMS, reqEndMS)
		p.env.events.Record(soakEvent{
			Actor:      "prober",
			Op:         "http_slow_status",
			App:        app,
			Batch:      int(p.env.metrics.Batches.Load()),
			TStartMS:   reqStartMS,
			TEndMS:     reqEndMS,
			HTTPStatus: resp.StatusCode,
			Detail:     body,
		})
		if !covered {
			p.recordAvailabilityFailure(app, "http_slow_status",
				"in-flight slow GET /slow?ms=1500 on live app %s returned status=%d body=%q", app, resp.StatusCode, body)
		}
		return 0
	}
	if !strings.HasPrefix(body, "SLOW_OK:") {
		// HTTP 200 with invalid/wrong-app body is never excused, even during restarts.
		p.env.events.Record(soakEvent{
			Actor:      "prober",
			Op:         "http_body_mismatch",
			App:        app,
			Batch:      int(p.env.metrics.Batches.Load()),
			TStartMS:   reqStartMS,
			TEndMS:     reqEndMS,
			HTTPStatus: resp.StatusCode,
			Detail:     fmt.Sprintf("slow body=%q", body),
		})
		if p.httpBodyMismatches.Add(1) <= 10 {
			p.env.recordFailure(int(p.env.metrics.Batches.Load()), "http_body_mismatch",
				"in-flight slow GET /slow?ms=1500 on live app %s returned HTTP 200 with unexpected body=%q", app, body)
		}
		return 0
	}
	if start.inCutover || end.inCutover || end.transitionID != start.transitionID {
		p.env.metrics.SlowInFlightOK.Add(1)
	}
	return 200 * time.Millisecond
}

// runSwapWSProbe maintains a WebSocket to a blue-green swapped app, asserting that when the
// old slot drains and closes the connection, the client promptly reconnects to the new APP_VER.
// SwapWSReconnects counts only version transitions within the same continuous strict window.
func (p *liveProber) runSwapWSProbe(ctx context.Context, app string) {
	host := app + ".sublet.test"
	var lastWindow uint64
	var lastVer string
	var disconnectedAt time.Time
	var disconnectWindow uint64
	var reconnectErrs atomic.Int64

	for ctx.Err() == nil {
		start := p.snapshot(app)
		if !start.active {
			disconnectedAt = time.Time{}
			lastVer = ""
			if !sleepOrDone(ctx, 150*time.Millisecond) {
				return
			}
			continue
		}

		dialStartMS := p.env.events.NowMS()
		conn, br, err := dialTraefikWS(ctx, host, "/ws")
		dialEndMS := p.env.events.NowMS()
		if err != nil {
			end := p.snapshot(app)
			if sameLiveWindow(start.windowState(), end.windowState()) && ctx.Err() == nil {
				p.handleSwapWSDialErr(app, start.windowID, dialStartMS, dialEndMS, err, &disconnectedAt, &disconnectWindow, &reconnectErrs)
			}
			if !sleepOrDone(ctx, 200*time.Millisecond) {
				return
			}
			continue
		}
		disconnectedAt = time.Time{}
		p.runSwapWSConn(ctx, app, start.windowID, conn, br, &lastWindow, &lastVer, &reconnectErrs)
		_ = conn.Close()
	}
}

func (p *liveProber) handleSwapWSDialErr(
	app string,
	windowID uint64,
	dialStartMS, dialEndMS int64,
	err error,
	disconnectedAt *time.Time,
	disconnectWindow *uint64,
	reconnectErrs *atomic.Int64,
) {
	covered := p.isCoveredByRestart(app, dialStartMS, dialEndMS)
	p.env.events.Record(soakEvent{
		Actor:    "prober",
		Op:       "swap_ws_err",
		App:      app,
		Batch:    int(p.env.metrics.Batches.Load()),
		TStartMS: dialStartMS,
		TEndMS:   dialEndMS,
		Error:    err.Error(),
	})
	if covered {
		*disconnectedAt = time.Time{}
		return
	}
	if disconnectedAt.IsZero() || *disconnectWindow != windowID {
		*disconnectedAt = time.Now()
		*disconnectWindow = windowID
		return
	}
	if time.Since(*disconnectedAt) > 10*time.Second {
		if reconnectErrs.Add(1) <= 5 {
			p.env.recordFailure(int(p.env.metrics.Batches.Load()), "swap_ws_reconnect_err",
				"swapped-app WebSocket on %s failed to reconnect within 10s: %v", app, err)
		}
		*disconnectedAt = time.Now()
	}
}

func (p *liveProber) runSwapWSConn(
	ctx context.Context,
	app string,
	startWindow uint64,
	conn net.Conn,
	br *bufio.Reader,
	lastWindow *uint64,
	lastVer *string,
	reconnectErrs *atomic.Int64,
) {
	staleReported := false
	for ctx.Err() == nil {
		cur := p.snapshot(app)
		if !cur.active || cur.windowID != startWindow {
			*lastVer = ""
			return
		}
		_ = conn.SetDeadline(time.Now().Add(4 * time.Second))
		if err := writeMaskedClientFrame(conn, 0x1, []byte("ver")); err != nil {
			return
		}
		op, reply, err := readServerWSFrame(br)
		if err != nil || op != 0x1 {
			return
		}
		if gotVer, ok := strings.CutPrefix(strings.TrimSpace(string(reply)), "ver:"); ok && gotVer != "" {
			if *lastWindow == startWindow && *lastVer != "" && gotVer != *lastVer {
				p.env.metrics.SwapWSReconnects.Add(1)
			}
			*lastWindow = startWindow
			*lastVer = gotVer
			if cur.pinnedVer != "" && gotVer != cur.pinnedVer && !cur.pinnedAt.IsZero() && time.Since(cur.pinnedAt) > 10*time.Second && !staleReported {
				staleReported = true
				if reconnectErrs.Add(1) <= 5 {
					p.env.recordFailure(int(p.env.metrics.Batches.Load()), "swap_ws_stale_ver",
						"swapped-app WebSocket on %s stayed on old APP_VER=%q >10s after pinned APP_VER=%q", app, gotVer, cur.pinnedVer)
				}
			}
		}
		if !sleepOrDone(ctx, 250*time.Millisecond) {
			return
		}
	}
}

// volWriter continuously appends fsynced monotonic sequence numbers to POST /vol/append
// on app while enabled (strictly gated on app being live with /data volume mounted).
type volWriter struct {
	env *soakEnv
	app string

	mu      sync.Mutex
	enabled bool
	batch   int
	seq     int64
	acked   []string

	reqMu sync.Mutex // held around each HTTP POST /vol/append; lock order: reqMu before mu

	cancel context.CancelFunc
	wg     sync.WaitGroup
}

func newVolWriter(env *soakEnv, app string) *volWriter {
	return &volWriter{env: env, app: app}
}

func (w *volWriter) Start(parent context.Context) {
	ctx, cancel := context.WithCancel(parent)
	w.cancel = cancel
	w.wg.Go(func() {
		w.run(ctx)
	})
}

func (w *volWriter) Stop() {
	if w.cancel != nil {
		w.cancel()
	}
	w.wg.Wait()
}

func (w *volWriter) ResetBatch(batch int) {
	w.mu.Lock()
	w.enabled = false
	w.mu.Unlock()

	w.reqMu.Lock()
	defer w.reqMu.Unlock()

	w.mu.Lock()
	w.batch = batch
	w.seq = 0
	w.acked = nil
	w.mu.Unlock()
}

func (w *volWriter) SetEnabled(enabled bool) {
	w.mu.Lock()
	w.enabled = enabled
	w.mu.Unlock()
}

// Drain disables new writes, waits for any in-flight POST /vol/append to settle,
// and returns the exact quiescent slice of acknowledged write IDs.
func (w *volWriter) Drain() []string {
	w.mu.Lock()
	w.enabled = false
	w.mu.Unlock()

	w.reqMu.Lock()
	defer w.reqMu.Unlock()

	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.acked)
}

func (w *volWriter) run(ctx context.Context) {
	host := w.app + ".sublet.test"
	client := traefikHTTPClient(host)
	ticker := time.NewTicker(120 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			w.reqMu.Lock()
			w.mu.Lock()
			if !w.enabled {
				w.mu.Unlock()
				w.reqMu.Unlock()
				continue
			}
			batch := w.batch
			w.seq++
			id := fmt.Sprintf("b%d-%d", batch, w.seq)
			w.mu.Unlock()

			req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "https://"+host+"/vol/append?seq="+id, nil)
			resp, err := client.Do(req)
			if err != nil {
				w.reqMu.Unlock()
				continue
			}
			b, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK && strings.TrimSpace(string(b)) == "ACK:"+id {
				w.mu.Lock()
				if w.batch == batch {
					w.acked = append(w.acked, id)
					w.env.metrics.VolWritesAcked.Add(1)
				}
				w.mu.Unlock()
			}
			w.reqMu.Unlock()
		}
	}
}

func (p *liveProber) runHTTPProbe(ctx context.Context, app string) {
	host := app + ".sublet.test"
	client := traefikHTTPClient(host)
	ticker := time.NewTicker(40 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			p.probeHTTPOnce(ctx, app, host, client)
		}
	}
}

func (p *liveProber) probeHTTPOnce(ctx context.Context, app, host string, client *http.Client) {
	start := p.snapshot(app)
	if !start.active {
		return
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+host+"/", nil)
	if err != nil {
		return
	}
	p.httpTotal.Add(1)
	reqStartMS := p.env.events.NowMS()
	resp, err := client.Do(req)
	reqEndMS := p.env.events.NowMS()
	// Re-check app lifecycle window and transition after request completes so an in-flight
	// probe started before a maintenance/stop/allowed-set change cannot falsely trip.
	end := p.snapshot(app)
	sameWindow := sameLiveWindow(start.windowState(), end.windowState()) && ctx.Err() == nil
	sameTransition := sameBodyTransition(start.windowState(), end.windowState()) && ctx.Err() == nil
	if err != nil {
		if sameWindow {
			covered := p.isCoveredByRestart(app, reqStartMS, reqEndMS)
			p.env.events.Record(soakEvent{
				Actor:    "prober",
				Op:       "http_err",
				App:      app,
				Batch:    int(p.env.metrics.Batches.Load()),
				TStartMS: reqStartMS,
				TEndMS:   reqEndMS,
				Error:    err.Error(),
			})
			if !covered {
				p.recordAvailabilityFailure(app, "http_probe_err",
					"unexpected HTTP error on live blue-green app %s: %v", app, err)
			}
		}
		return
	}
	bodyBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()
	if !sameWindow {
		return
	}
	if resp.StatusCode >= 500 {
		covered := p.isCoveredByRestart(app, reqStartMS, reqEndMS)
		p.env.events.Record(soakEvent{
			Actor:      "prober",
			Op:         "http_5xx",
			App:        app,
			Batch:      int(p.env.metrics.Batches.Load()),
			TStartMS:   reqStartMS,
			TEndMS:     reqEndMS,
			HTTPStatus: resp.StatusCode,
		})
		if !covered {
			p.recordAvailabilityFailure(app, "http_5xx",
				"unexpected HTTP %d on live blue-green app %s", resp.StatusCode, app)
		}
		return
	}
	if len(start.allowedBodies) > 0 && sameTransition {
		p.verifyHTTPBody(app, resp.StatusCode, strings.TrimSpace(string(bodyBytes)), start.allowedBodies, reqStartMS, reqEndMS)
	}
}

func (p *liveProber) verifyHTTPBody(app string, statusCode int, body string, allowedBodies map[string]struct{}, reqStartMS, reqEndMS int64) {
	p.env.metrics.BodyAssertions.Add(1)
	if statusCode != http.StatusOK {
		covered := p.isCoveredByRestart(app, reqStartMS, reqEndMS)
		p.env.events.Record(soakEvent{
			Actor:      "prober",
			Op:         "http_status_mismatch",
			App:        app,
			Batch:      int(p.env.metrics.Batches.Load()),
			TStartMS:   reqStartMS,
			TEndMS:     reqEndMS,
			HTTPStatus: statusCode,
			Detail:     body,
		})
		if !covered {
			p.recordAvailabilityFailure(app, "http_status_mismatch",
				"unexpected HTTP %d on live app %s (body=%q allowed=%v)",
				statusCode, app, body, slices.Sorted(maps.Keys(allowedBodies)))
		}
		return
	}
	if _, ok := allowedBodies[body]; !ok {
		// HTTP 200 with wrong-app or unexpected body is NEVER excused, even during restarts.
		p.env.events.Record(soakEvent{
			Actor:      "prober",
			Op:         "http_body_mismatch",
			App:        app,
			Batch:      int(p.env.metrics.Batches.Load()),
			TStartMS:   reqStartMS,
			TEndMS:     reqEndMS,
			HTTPStatus: statusCode,
			Detail:     fmt.Sprintf("got=%q allowed=%v", body, slices.Sorted(maps.Keys(allowedBodies))),
		})
		if p.httpBodyMismatches.Add(1) <= 10 {
			p.env.recordFailure(int(p.env.metrics.Batches.Load()), "http_body_mismatch",
				"unexpected body on live app %s: got=%q allowed=%v",
				app, body, slices.Sorted(maps.Keys(allowedBodies)))
		}
	}
}

func (p *liveProber) runWSProbe(ctx context.Context, wsApp string) {
	host := wsApp + ".sublet.test"
	var seq int64
	wsReady := false
	for ctx.Err() == nil {
		dialStartMS := p.env.events.NowMS()
		conn, br, err := dialTraefikWS(ctx, host, "/ws")
		dialEndMS := p.env.events.NowMS()
		if err != nil {
			// Once readiness was established, continued upgrade failure outside a covering
			// restart window (including after grace expires) must be recorded and alerted.
			if wsReady && ctx.Err() == nil {
				p.recordWSEventAndFailure(wsApp, "ws_dial_err", dialStartMS, dialEndMS, err.Error(),
					func(_ int64) string {
						return fmt.Sprintf("untouched sibling WebSocket on %s failed to reconnect: %v", wsApp, err)
					})
			}
			if !sleepOrDone(ctx, 250*time.Millisecond) {
				return
			}
			continue
		}

		dropped, dropStartMS, dropEndMS, dropErr := p.runWSConn(ctx, conn, br, &seq, &wsReady)
		_ = conn.Close()

		if dropped && ctx.Err() == nil {
			p.recordWSEventAndFailure(wsApp, "ws_drop", dropStartMS, dropEndMS, dropErr,
				func(n int64) string {
					return fmt.Sprintf("untouched sibling WebSocket on %s dropped unexpectedly (drop #%d): %s", wsApp, n, dropErr)
				})
			if !sleepOrDone(ctx, 250*time.Millisecond) {
				return
			}
		}
	}
}

func (p *liveProber) runWSConn(ctx context.Context, conn net.Conn, br *bufio.Reader, seq *int64, wsReady *bool) (dropped bool, startMS, endMS int64, dropErr string) {
	for ctx.Err() == nil {
		*seq++
		msg := fmt.Sprintf("ping-%d", *seq)
		frameStartMS := p.env.events.NowMS()
		_ = conn.SetDeadline(time.Now().Add(4 * time.Second))
		if err := writeMaskedClientFrame(conn, 0x1, []byte(msg)); err != nil {
			return true, frameStartMS, p.env.events.NowMS(), err.Error()
		}
		op, reply, err := readServerWSFrame(br)
		if err != nil || op != 0x1 || string(reply) != msg {
			errMsg := fmt.Sprintf("unexpected frame op=%d reply=%q", op, string(reply))
			if err != nil {
				errMsg = err.Error()
			}
			return true, frameStartMS, p.env.events.NowMS(), errMsg
		}
		*wsReady = true
		p.wsFrames.Add(1)
		if !sleepOrDone(ctx, 200*time.Millisecond) {
			return false, 0, 0, ""
		}
	}
	return false, 0, 0, ""
}

func (p *liveProber) recordWSEventAndFailure(wsApp, op string, startMS, endMS int64, errStr string, msgFn func(dropNum int64) string) {
	covered := p.isCoveredByRestart(wsApp, startMS, endMS)
	p.env.events.Record(soakEvent{
		Actor:    "prober",
		Op:       op,
		App:      wsApp,
		Batch:    int(p.env.metrics.Batches.Load()),
		TStartMS: startMS,
		TEndMS:   endMS,
		Error:    errStr,
	})
	if !covered {
		if n := p.wsUnexpectedDrops.Add(1); n <= 10 {
			p.env.recordFailure(int(p.env.metrics.Batches.Load()), op, "%s", msgFn(n))
		}
	}
}

func dialTraefikWS(ctx context.Context, host, path string) (net.Conn, *bufio.Reader, error) {
	dialer := &tls.Dialer{
		NetDialer: &net.Dialer{Timeout: 3 * time.Second},
		Config:    &tls.Config{InsecureSkipVerify: true, ServerName: host},
	}
	conn, err := dialer.DialContext(ctx, "tcp", "127.0.0.1:443")
	if err != nil {
		return nil, nil, err
	}
	var keyBytes [16]byte
	_, _ = rand.Read(keyBytes[:])
	key := base64.StdEncoding.EncodeToString(keyBytes[:])

	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
	req := fmt.Sprintf("GET %s HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: %s\r\nSec-WebSocket-Version: 13\r\n\r\n",
		path, host, key)
	if _, err := io.WriteString(conn, req); err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	br := bufio.NewReader(conn)
	statusLine, err := br.ReadString('\n')
	if err != nil || !strings.Contains(statusLine, "101") {
		_ = conn.Close()
		return nil, nil, fmt.Errorf("ws upgrade failed: %q (%v)", strings.TrimSpace(statusLine), err)
	}
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			_ = conn.Close()
			return nil, nil, err
		}
		if line == "\r\n" || line == "\n" {
			break
		}
	}
	return conn, br, nil
}

func writeMaskedClientFrame(w io.Writer, op byte, payload []byte) error {
	var mask [4]byte
	_, _ = rand.Read(mask[:])
	var hdr []byte
	hdr = append(hdr, 0x80|op)
	if len(payload) < 126 {
		hdr = append(hdr, 0x80|byte(len(payload)))
	} else {
		hdr = append(hdr, 0x80|126, byte(len(payload)>>8), byte(len(payload)))
	}
	hdr = append(hdr, mask[:]...)
	masked := make([]byte, len(payload))
	for i := range payload {
		masked[i] = payload[i] ^ mask[i%4]
	}
	if _, err := w.Write(hdr); err != nil {
		return err
	}
	_, err := w.Write(masked)
	return err
}

func readServerWSFrame(r *bufio.Reader) (byte, []byte, error) {
	var hdr [2]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, nil, err
	}
	op := hdr[0] & 0x0F
	n := uint64(hdr[1] & 0x7F)
	switch n {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(r, ext[:]); err != nil {
			return 0, nil, err
		}
		n = uint64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(r, ext[:]); err != nil {
			return 0, nil, err
		}
		n = binary.BigEndian.Uint64(ext[:])
	}
	if n > 64*1024 {
		return 0, nil, fmt.Errorf("ws frame too large")
	}
	payload := make([]byte, n)
	if _, err := io.ReadFull(r, payload); err != nil {
		return 0, nil, err
	}
	return op, payload, nil
}
