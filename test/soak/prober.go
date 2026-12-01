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
	gen           uint64
	strictOffGen  uint64 // bumped only on strict->false or Traefik pause (not allowedBodies updates)
	allowedBodies map[string]struct{} // immutable set; nil/empty skips body assertion
	pinnedVer     string              // non-empty when allowedBodies has a single pinned APP_VER
	pinnedAt      time.Time
}

type liveProber struct {
	env *soakEnv

	mu           sync.RWMutex
	apps         map[string]*appProbeState
	traefikPause atomic.Bool   // true during intentional Traefik restart Nemesis
	wsGen        atomic.Uint64 // monotonic generation bumped on Traefik pause transitions

	httpTotal          atomic.Int64
	httpUnexpected5xx  atomic.Int64
	httpBodyMismatches atomic.Int64
	wsFrames           atomic.Int64
	wsUnexpectedDrops  atomic.Int64

	cancel context.CancelFunc
	wg     sync.WaitGroup
}

func newLiveProber(env *soakEnv) *liveProber {
	return &liveProber{
		env:  env,
		apps: map[string]*appProbeState{},
	}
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
		st.pinnedVer = ""
		st.strictOffGen++
	}
	st.gen++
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
	if len(allowed) == 1 {
		if ver, _, ok := strings.Cut(singleBody, ":"); ok && ver != "" {
			if st.pinnedVer != ver {
				st.pinnedVer = ver
				st.pinnedAt = time.Now()
			}
		} else {
			st.pinnedVer = ""
		}
	} else {
		st.pinnedVer = ""
	}
	st.gen++
}

func (p *liveProber) SetTraefikPaused(paused bool) {
	p.mu.Lock()
	p.traefikPause.Store(paused)
	for _, st := range p.apps {
		st.gen++
		st.strictOffGen++
	}
	p.wsGen.Add(1)
	p.mu.Unlock()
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

func (p *liveProber) strictState(app string) (bool, uint64, map[string]struct{}) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	st := p.apps[app]
	if st == nil {
		return false, 0, nil
	}
	if p.traefikPause.Load() {
		return false, st.gen, nil
	}
	return st.strict, st.gen, st.allowedBodies
}

func (p *liveProber) strictOffState(app string) (strict bool, offGen uint64, pinnedVer string, pinnedAt time.Time) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	st := p.apps[app]
	if st == nil {
		return false, 0, "", time.Time{}
	}
	if p.traefikPause.Load() {
		return false, st.strictOffGen, "", time.Time{}
	}
	return st.strict, st.strictOffGen, st.pinnedVer, st.pinnedAt
}

// runSlowHTTPProbe continuously sends 1.5s in-flight GET /slow?ms=1500 requests against app
// while strict probing is active, asserting that blue-green cutovers drain cleanly with 0 5xx
// or premature disconnects (using strictOffGen so allowed-set narrowing does not discard requests
// that genuinely spanned a cutover).
func (p *liveProber) runSlowHTTPProbe(ctx context.Context, app string) {
	host := app + ".sublet.test"
	client := traefikHTTPClient(host)
	client.Timeout = 10 * time.Second

	for ctx.Err() == nil {
		strict, startOffGen, _, _ := p.strictOffState(app)
		if !strict {
			select {
			case <-ctx.Done():
				return
			case <-time.After(150 * time.Millisecond):
			}
			continue
		}

		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+host+"/slow?ms=1500", nil)
		resp, err := client.Do(req)
		stillStrict, endOffGen, _, _ := p.strictOffState(app)
		sameWindow := stillStrict && endOffGen == startOffGen
		if err != nil {
			if sameWindow && ctx.Err() == nil {
				n := p.httpUnexpected5xx.Add(1)
				if n <= 10 {
					p.env.recordFailure(int(p.env.metrics.Batches.Load()), "http_slow_err",
						"in-flight slow GET /slow?ms=1500 on live blue-green app %s failed: %v", app, err)
				}
			}
			continue
		}
		bodyBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		if !sameWindow {
			continue
		}
		body := strings.TrimSpace(string(bodyBytes))
		if resp.StatusCode != http.StatusOK || !strings.HasPrefix(body, "SLOW_OK:") {
			n := p.httpUnexpected5xx.Add(1)
			if n <= 10 {
				p.env.recordFailure(int(p.env.metrics.Batches.Load()), "http_slow_status",
					"in-flight slow GET /slow?ms=1500 on live app %s returned status=%d body=%q", app, resp.StatusCode, body)
			}
			continue
		}
		p.env.metrics.SlowInFlightOK.Add(1)

		select {
		case <-ctx.Done():
			return
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// runSwapWSProbe maintains a WebSocket to a blue-green swapped app, asserting that when the
// old slot drains and closes the connection, the client promptly reconnects to the new APP_VER.
func (p *liveProber) runSwapWSProbe(ctx context.Context, app string) {
	host := app + ".sublet.test"
	var lastVer string
	var disconnectedAt time.Time
	var disconnectGen uint64
	var reconnectErrs atomic.Int64

	for ctx.Err() == nil {
		strict, startOffGen, _, _ := p.strictOffState(app)
		if !strict {
			disconnectedAt = time.Time{}
			select {
			case <-ctx.Done():
				return
			case <-time.After(150 * time.Millisecond):
			}
			continue
		}

		conn, br, err := dialTraefikWS(ctx, host, "/ws")
		if err != nil {
			stillStrict, endOffGen, _, _ := p.strictOffState(app)
			if stillStrict && endOffGen == startOffGen && ctx.Err() == nil {
				if disconnectedAt.IsZero() || disconnectGen != startOffGen {
					disconnectedAt = time.Now()
					disconnectGen = startOffGen
				} else if time.Since(disconnectedAt) > 10*time.Second {
					if reconnectErrs.Add(1) <= 5 {
						p.env.recordFailure(int(p.env.metrics.Batches.Load()), "swap_ws_reconnect_err",
							"swapped-app WebSocket on %s failed to reconnect within 10s: %v", app, err)
					}
					disconnectedAt = time.Now()
				}
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(200 * time.Millisecond):
			}
			continue
		}
		disconnectedAt = time.Time{}

		staleReported := false
		for ctx.Err() == nil {
			stillStrict, curOffGen, pinnedVer, pinnedAt := p.strictOffState(app)
			if !stillStrict || curOffGen != startOffGen {
				break
			}
			_ = conn.SetDeadline(time.Now().Add(4 * time.Second))
			if err := writeMaskedClientFrame(conn, 0x1, []byte("ver")); err != nil {
				break
			}
			op, reply, err := readServerWSFrame(br)
			if err != nil || op != 0x1 {
				break
			}
			gotVer, ok := strings.CutPrefix(strings.TrimSpace(string(reply)), "ver:")
			if ok && gotVer != "" {
				if lastVer != "" && gotVer != lastVer {
					p.env.metrics.SwapWSReconnects.Add(1)
				}
				lastVer = gotVer
				if pinnedVer != "" && gotVer != pinnedVer && !pinnedAt.IsZero() && time.Since(pinnedAt) > 10*time.Second && !staleReported {
					staleReported = true
					if reconnectErrs.Add(1) <= 5 {
						p.env.recordFailure(int(p.env.metrics.Batches.Load()), "swap_ws_stale_ver",
							"swapped-app WebSocket on %s stayed on old APP_VER=%q >10s after pinned APP_VER=%q", app, gotVer, pinnedVer)
					}
				}
			}
			select {
			case <-ctx.Done():
				_ = conn.Close()
				return
			case <-time.After(250 * time.Millisecond):
			}
		}
		_ = conn.Close()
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

func (w *volWriter) Acked() []string {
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
			w.mu.Lock()
			if !w.enabled {
				w.mu.Unlock()
				continue
			}
			batch := w.batch
			w.seq++
			id := fmt.Sprintf("b%d-%d", batch, w.seq)
			w.mu.Unlock()

			req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "https://"+host+"/vol/append?seq="+id, nil)
			resp, err := client.Do(req)
			if err != nil {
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
			strict, startGen, allowed := p.strictState(app)
			if !strict {
				continue
			}
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+host+"/", nil)
			if err != nil {
				continue
			}
			p.httpTotal.Add(1)
			resp, err := client.Do(req)
			// Re-check strictness and generation after request completes so an in-flight probe
			// started before a pause/disable/allowed-set transition cannot falsely trip.
			stillStrict, endGen, _ := p.strictState(app)
			sameGen := stillStrict && endGen == startGen
			if err != nil {
				if sameGen && ctx.Err() == nil {
					n := p.httpUnexpected5xx.Add(1)
					if n <= 10 {
						p.env.recordFailure(int(p.env.metrics.Batches.Load()), "http_probe_err",
							"unexpected HTTP error on live blue-green app %s: %v", app, err)
					}
				}
				continue
			}
			bodyBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			if !sameGen {
				continue
			}
			if resp.StatusCode >= 500 {
				n := p.httpUnexpected5xx.Add(1)
				if n <= 10 {
					p.env.recordFailure(int(p.env.metrics.Batches.Load()), "http_5xx",
						"unexpected HTTP %d on live blue-green app %s", resp.StatusCode, app)
				}
				continue
			}
			if len(allowed) > 0 {
				body := strings.TrimSpace(string(bodyBytes))
				p.env.metrics.BodyAssertions.Add(1)
				if resp.StatusCode != http.StatusOK {
					n := p.httpBodyMismatches.Add(1)
					if n <= 10 {
						p.env.recordFailure(int(p.env.metrics.Batches.Load()), "http_status_mismatch",
							"unexpected HTTP %d on live app %s (body=%q allowed=%v)",
							resp.StatusCode, app, body, slices.Sorted(maps.Keys(allowed)))
					}
				} else if _, ok := allowed[body]; !ok {
					n := p.httpBodyMismatches.Add(1)
					if n <= 10 {
						p.env.recordFailure(int(p.env.metrics.Batches.Load()), "http_body_mismatch",
							"unexpected body on live app %s: got=%q allowed=%v",
							app, body, slices.Sorted(maps.Keys(allowed)))
					}
				}
			}
		}
	}
}

func (p *liveProber) runWSProbe(ctx context.Context, wsApp string) {
	host := wsApp + ".sublet.test"
	var seq int64
	for ctx.Err() == nil {
		if p.traefikPause.Load() {
			time.Sleep(150 * time.Millisecond)
			continue
		}
		conn, br, err := dialTraefikWS(ctx, host, "/ws")
		if err != nil {
			// Wait for wsApp to come online or recover after Traefik restart.
			time.Sleep(250 * time.Millisecond)
			continue
		}

		dropped := false
		startGen := p.wsGen.Load()
		for ctx.Err() == nil {
			if p.traefikPause.Load() {
				break
			}
			startGen = p.wsGen.Load()
			seq++
			msg := fmt.Sprintf("ping-%d", seq)
			_ = conn.SetDeadline(time.Now().Add(4 * time.Second))
			if err := writeMaskedClientFrame(conn, 0x1, []byte(msg)); err != nil {
				dropped = true
				break
			}
			op, reply, err := readServerWSFrame(br)
			if err != nil || op != 0x1 || string(reply) != msg {
				dropped = true
				break
			}
			p.wsFrames.Add(1)
			select {
			case <-ctx.Done():
				_ = conn.Close()
				return
			case <-time.After(200 * time.Millisecond):
			}
		}
		_ = conn.Close()

		if dropped && !p.traefikPause.Load() && p.wsGen.Load() == startGen && ctx.Err() == nil {
			n := p.wsUnexpectedDrops.Add(1)
			if n <= 10 {
				p.env.recordFailure(int(p.env.metrics.Batches.Load()), "ws_drop",
					"untouched sibling WebSocket on %s dropped unexpectedly (drop #%d)", wsApp, n)
			}
			time.Sleep(250 * time.Millisecond)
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
