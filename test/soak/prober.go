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

type liveProber struct {
	env *soakEnv

	mu           sync.RWMutex
	strictApps   map[string]bool // app -> true when expecting 0 HTTP 5xx (live blue-green steady/cutover)
	traefikPause atomic.Bool     // true during intentional Traefik restart Nemesis
	httpGen      atomic.Uint64   // monotonic generation bumped on any strict/pause transition
	wsGen        atomic.Uint64   // monotonic generation bumped on Traefik pause transitions

	httpTotal         atomic.Int64
	httpUnexpected5xx atomic.Int64
	wsFrames          atomic.Int64
	wsUnexpectedDrops atomic.Int64

	cancel context.CancelFunc
	wg     sync.WaitGroup
}

func newLiveProber(env *soakEnv) *liveProber {
	return &liveProber{
		env:        env,
		strictApps: map[string]bool{},
	}
}

func (p *liveProber) SetStrictHTTP(app string, strict bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if strict {
		p.strictApps[app] = true
	} else {
		delete(p.strictApps, app)
	}
	p.httpGen.Add(1)
}

func (p *liveProber) SetTraefikPaused(paused bool) {
	p.mu.Lock()
	p.traefikPause.Store(paused)
	p.httpGen.Add(1)
	p.wsGen.Add(1)
	p.mu.Unlock()
}

func (p *liveProber) StrictApps() []string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return slices.Sorted(maps.Keys(p.strictApps))
}

func (p *liveProber) Start(parent context.Context, apps []string, wsApp string) {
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
}

func (p *liveProber) Stop() {
	if p.cancel != nil {
		p.cancel()
	}
	p.wg.Wait()
}

func (p *liveProber) strictState(app string) (bool, uint64) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	gen := p.httpGen.Load()
	if p.traefikPause.Load() {
		return false, gen
	}
	return p.strictApps[app], gen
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
			strict, startGen := p.strictState(app)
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
			// started before a pause/disable transition cannot falsely trip after it resumes.
			stillStrict, endGen := p.strictState(app)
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
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode >= 500 && sameGen {
				n := p.httpUnexpected5xx.Add(1)
				if n <= 10 {
					p.env.recordFailure(int(p.env.metrics.Batches.Load()), "http_5xx",
						"unexpected HTTP %d on live blue-green app %s", resp.StatusCode, app)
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
