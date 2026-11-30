package ui

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/starfederation/datastar-go/datastar"

	"github.com/benalbrecht/sublet/stats/internal/store"
)

//go:embed assets/datastar.js
var datastarJS []byte

const (
	sessionCookieName = "sublet_stats_sid"
	sessionIdleTTL    = 10 * time.Minute
	maxTabSessions    = 1024
)

func filterPostAction(key, val string) string {
	return fmt.Sprintf("@post('/filter?%s=%s')", url.QueryEscape(key), url.QueryEscape(val))
}

func boolBtnClass(active bool) string {
	if active {
		return "win-btn active"
	}
	return "win-btn"
}

type tabSignals struct {
	TabID string `json:"tabId"`
}

// tabSession holds all view state for one browser tab keyed by (cookieSID, tabID).
// Clients carry zero filter state; POST /filter mutates this struct and returns
// 204 No Content, waking the tab's persistent GET /stream SSE pipe.
type tabSession struct {
	mu           sync.Mutex
	filter       store.Filter
	notify       chan struct{}
	activeCancel context.CancelFunc
	lastSeen     time.Time
}

func (s *tabSession) getFilter() store.Filter {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.filter
}

func (s *tabSession) wake() {
	select {
	case s.notify <- struct{}{}:
	default:
	}
}

func (s *tabSession) attachStream(cancel context.CancelFunc, now time.Time) {
	s.mu.Lock()
	prev := s.activeCancel
	s.activeCancel = cancel
	s.lastSeen = now
	s.mu.Unlock()
	if prev != nil {
		prev()
	}
}

func (s *tabSession) detachStream(now time.Time) {
	s.mu.Lock()
	s.activeCancel = nil
	s.lastSeen = now
	s.mu.Unlock()
}

// sessionPool enforces a single bounded-capacity admission choke point across all tabs.
type sessionPool struct {
	mu      sync.Mutex
	tabs    map[string]*tabSession
	maxCap  int
	idleTTL time.Duration
}

func newSessionPool(maxCap int, ttl time.Duration) *sessionPool {
	return &sessionPool{
		tabs:    map[string]*tabSession{},
		maxCap:  maxCap,
		idleTTL: ttl,
	}
}

func (p *sessionPool) admitLocked(now time.Time) bool {
	p.pruneIdleLocked(now)
	if len(p.tabs) < p.maxCap {
		return true
	}
	var oldestKey string
	var oldestTime time.Time
	for k, cur := range p.tabs {
		cur.mu.Lock()
		idle := cur.activeCancel == nil
		ts := cur.lastSeen
		cur.mu.Unlock()
		if idle && (oldestKey == "" || ts.Before(oldestTime)) {
			oldestKey = k
			oldestTime = ts
		}
	}
	if oldestKey != "" {
		delete(p.tabs, oldestKey)
		return true
	}
	return false
}

func (p *sessionPool) pruneIdleLocked(now time.Time) {
	for k, sess := range p.tabs {
		sess.mu.Lock()
		expired := sess.activeCancel == nil && now.Sub(sess.lastSeen) > p.idleTTL
		sess.mu.Unlock()
		if expired {
			delete(p.tabs, k)
		}
	}
}

func (p *sessionPool) getOrCreate(key string, initial store.Filter, now time.Time) (*tabSession, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if sess, ok := p.tabs[key]; ok {
		return sess, true
	}
	if !p.admitLocked(now) {
		return nil, false
	}
	sess := &tabSession{
		filter:   initial,
		notify:   make(chan struct{}, 1),
		lastSeen: now,
	}
	p.tabs[key] = sess
	return sess, true
}

func (p *sessionPool) lookup(key string) (*tabSession, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	sess, ok := p.tabs[key]
	return sess, ok
}

func (p *sessionPool) notifyAll() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, sess := range p.tabs {
		sess.wake()
	}
}

// Server serves the templ + Datastar Fat Morph CQRS dashboard and JSON stats API.
type Server struct {
	store    *store.Store
	now      func() time.Time
	mux      *http.ServeMux
	sessions *sessionPool
}

// NewServer constructs the UI HTTP server backed by s.
func NewServer(s *store.Store) *Server {
	srv := &Server{
		store:    s,
		now:      time.Now,
		mux:      http.NewServeMux(),
		sessions: newSessionPool(maxTabSessions, sessionIdleTTL),
	}
	srv.mux.HandleFunc("GET /{$}", srv.handleIndex)
	srv.mux.HandleFunc("GET /assets/datastar.js", srv.handleDatastarJS)
	srv.mux.HandleFunc("GET /stream", srv.handleStream)
	srv.mux.HandleFunc("POST /filter", srv.handleFilterCommand)
	srv.mux.HandleFunc("GET /api/stats", srv.handleAPIStats)
	srv.mux.HandleFunc("GET /healthz", srv.handleHealthz)
	return srv
}

// ServeHTTP implements http.Handler.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mux.ServeHTTP(w, r)
}

// Notify wakes all active SSE streams so they push a fresh Fat Morph frame
// rendered from each tab's server-side filter state.
func (s *Server) Notify() {
	s.sessions.notifyAll()
}

func (s *Server) ensureSessionCookie(w http.ResponseWriter, r *http.Request) string {
	if c, err := r.Cookie(sessionCookieName); err == nil && isValidToken(c.Value) {
		return c.Value
	}
	sid := newRandomToken()
	//nolint:gosec // G124: Secure is set dynamically for HTTPS/reverse-proxy requests; plain localhost SSH tunnels are supported
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    sid,
		Path:     "/",
		HttpOnly: true,
		Secure:   r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https"),
		SameSite: http.SameSiteLaxMode,
	})
	return sid
}

func (s *Server) readTabKey(r *http.Request) (string, bool) {
	c, err := r.Cookie(sessionCookieName)
	if err != nil || !isValidToken(c.Value) {
		return "", false
	}
	var sigs tabSignals
	if err := datastar.ReadSignals(r, &sigs); err != nil {
		return "", false
	}
	if !isValidTabID(sigs.TabID) {
		return "", false
	}
	return c.Value + ":" + sigs.TabID, true
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	f := filterFromQuery(r)
	now := s.now()
	view, err := s.store.QueryDashboard(r.Context(), f, now)
	if err != nil {
		slog.Error("query dashboard failed", "err", err)
		http.Error(w, "failed to query stats", http.StatusInternalServerError)
		return
	}
	sid := s.ensureSessionCookie(w, r)
	tabID := newRandomToken()
	if hasExplicitFilterQuery(r) {
		_, _ = s.sessions.getOrCreate(sid+":"+tabID, f, now)
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	//nolint:contextcheck // templ components accept ctx in Render(), not in their constructor
	if err := Page(tabID, view).Render(r.Context(), w); err != nil {
		slog.Debug("render index failed", "err", err)
	}
}

func (s *Server) handleDatastarJS(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	_, _ = w.Write(datastarJS)
}

// handleStream is the sole read/render SSE connection for a browser tab.
func (s *Server) handleStream(w http.ResponseWriter, r *http.Request) {
	key, ok := s.readTabKey(r)
	if !ok {
		http.Error(w, "missing or invalid session/tab identity", http.StatusBadRequest)
		return
	}
	sess, admitted := s.sessions.getOrCreate(key, store.Filter{Window: "24h"}, s.now())
	if !admitted {
		http.Error(w, "too many active dashboard sessions", http.StatusServiceUnavailable)
		return
	}

	streamCtx, cancel := context.WithCancel(r.Context())
	defer cancel()

	// Supersede any previous SSE stream for the exact same (cookie, tabId) to avoid zombies on reload.
	sess.attachStream(cancel, s.now())
	defer func() {
		// Only clear activeCancel if we haven't already been superseded by a newer stream.
		sess.mu.Lock()
		if streamCtx.Err() == nil {
			sess.activeCancel = nil
		}
		sess.lastSeen = s.now()
		sess.mu.Unlock()
	}()

	sse := datastar.NewSSE(w, r.WithContext(streamCtx))

	var (
		renderBuf bytes.Buffer
		lastHash  [sha256.Size]byte
		hasSent   bool
	)

	render := func() bool {
		view, err := s.store.QueryDashboard(streamCtx, sess.getFilter(), s.now())
		if err != nil {
			slog.Error("stream query failed", "err", err)
			return false
		}
		renderBuf.Reset()
		//nolint:contextcheck // templ components accept ctx in Render(), not in their constructor
		if err := DashboardMain(view).Render(streamCtx, &renderBuf); err != nil {
			slog.Error("stream render failed", "err", err)
			return false
		}
		sum := sha256.Sum256(renderBuf.Bytes())
		if hasSent && sum == lastHash {
			return true
		}
		if err := sse.PatchElements(renderBuf.String()); err != nil {
			return false
		}
		lastHash = sum
		hasSent = true
		return true
	}

	if !render() {
		return
	}

	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-streamCtx.Done():
			return
		case <-sess.notify:
			if !render() {
				return
			}
		case <-ticker.C:
			if !render() {
				return
			}
		}
	}
}

// handleFilterCommand mutates server-side tab state, wakes the tab's SSE stream,
// and always returns 204 No Content (Datastar CQRS pattern).
func (s *Server) handleFilterCommand(w http.ResponseWriter, r *http.Request) {
	key, ok := s.readTabKey(r)
	if !ok {
		http.Error(w, "missing or invalid session/tab identity", http.StatusBadRequest)
		return
	}
	sess, admitted := s.sessions.getOrCreate(key, store.Filter{Window: "24h"}, s.now())
	if !admitted {
		http.Error(w, "too many active dashboard sessions", http.StatusServiceUnavailable)
		return
	}

	q := r.URL.Query()
	sess.mu.Lock()
	if q.Has("app") {
		sess.filter.App = q.Get("app")
	}
	if q.Has("window") {
		win, _, _ := store.NormalizeWindow(q.Get("window"))
		sess.filter.Window = win
	}
	if q.Get("toggleBots") == "1" {
		sess.filter.HideBots = !sess.filter.HideBots
	}
	sess.lastSeen = s.now()
	sess.mu.Unlock()

	sess.wake()
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleAPIStats(w http.ResponseWriter, r *http.Request) {
	f := filterFromQuery(r)
	view, err := s.store.QueryDashboard(r.Context(), f, s.now())
	if err != nil {
		slog.Error("api stats query failed", "err", err)
		http.Error(w, "failed to query stats", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if err := json.MarshalWrite(w, view); err != nil {
		slog.Debug("api stats encode failed", "err", err)
	}
}

func (s *Server) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_, _ = w.Write([]byte(`{"status":"ok"}` + "\n"))
}

func hasExplicitFilterQuery(r *http.Request) bool {
	q := r.URL.Query()
	return q.Has("app") || q.Has("window") || q.Has("hideBots")
}

func filterFromQuery(r *http.Request) store.Filter {
	q := r.URL.Query()
	win, _, _ := store.NormalizeWindow(q.Get("window"))
	hideBots := q.Get("hideBots") == "true" || q.Get("hideBots") == "1"
	return store.Filter{
		App:      q.Get("app"),
		Window:   win,
		HideBots: hideBots,
	}
}

func newRandomToken() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func isValidToken(tok string) bool {
	if len(tok) < 16 || len(tok) > 64 {
		return false
	}
	for i := range len(tok) {
		c := tok[i]
		isHex := (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')
		if !isHex {
			return false
		}
	}
	return true
}

func isValidTabID(id string) bool {
	if len(id) < 4 || len(id) > 64 {
		return false
	}
	for i := range len(id) {
		c := id[i]
		ok := (c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '-' || c == '_'
		if !ok {
			return false
		}
	}
	return true
}
