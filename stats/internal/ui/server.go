package ui

import (
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/starfederation/datastar-go/datastar"

	"github.com/benalbrecht/sublet/stats/internal/store"
)

//go:embed assets/datastar.js
var datastarJS []byte

const (
	sessionCookieName = "sublet_stats_sid"
	tabIdleTTL        = 15 * time.Minute
	maxTabs           = 1024
)

// tabSignal carries only the per-tab identifier initialized once on page load
// (via data-signals:tab-id in sessionStorage). All application/filter state
// lives exclusively on the server.
type tabSignal struct {
	TabID string `json:"tabId"`
}

func filterPostAction(key, val string) string {
	return fmt.Sprintf("@post('/filter?%s=%s')", url.QueryEscape(key), url.QueryEscape(val))
}

func boolBtnClass(active bool) string {
	if active {
		return "win-btn active"
	}
	return "win-btn"
}

// tabState holds server-side view state for one (sessionCookie, tabId) pair.
// POST commands mutate filter state, wake notify, and always return 204 No Content.
// GET /stream is the sole SSE Fat Morph read pipe; reconnecting with the same
// (sessionCookie, tabId) supersedes any prior zombie stream immediately.
type tabState struct {
	mu           sync.Mutex
	filter       store.Filter
	notify       chan struct{}
	cancelStream context.CancelFunc
	streamSeq    uint64
	lastSeen     time.Time
}

func (t *tabState) getFilter() store.Filter {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.filter
}

func (t *tabState) wake() {
	select {
	case t.notify <- struct{}{}:
	default:
	}
}

// Server serves the templ + Datastar Fat Morph CQRS dashboard and JSON stats API.
type Server struct {
	store *store.Store
	now   func() time.Time
	mux   *http.ServeMux

	mu   sync.Mutex
	tabs map[string]*tabState
}

// NewServer constructs the UI HTTP server backed by s.
func NewServer(s *store.Store) *Server {
	srv := &Server{
		store: s,
		now:   time.Now,
		mux:   http.NewServeMux(),
		tabs:  map[string]*tabState{},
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
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, tab := range s.tabs {
		tab.wake()
	}
}

func (s *Server) ensureSessionCookie(w http.ResponseWriter, r *http.Request) string {
	if c, err := r.Cookie(sessionCookieName); err == nil && isValidToken(c.Value) {
		return c.Value
	}
	sid := newRandomHex(16)
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    sid,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https",
	})
	return sid
}

func (s *Server) readTabKey(r *http.Request) string {
	sid := "anon"
	if c, err := r.Cookie(sessionCookieName); err == nil && isValidToken(c.Value) {
		sid = c.Value
	}
	var sig tabSignal
	_ = datastar.ReadSignals(r, &sig)
	tabID := "default"
	if isValidToken(sig.TabID) {
		tabID = sig.TabID
	}
	return sid + ":" + tabID
}

func (s *Server) getOrCreateTab(key string) *tabState {
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()

	if tab, ok := s.tabs[key]; ok {
		return tab
	}
	s.pruneIdleLocked(now)
	if len(s.tabs) >= maxTabs {
		var oldestKey string
		var oldestTime time.Time
		for k, cur := range s.tabs {
			cur.mu.Lock()
			idle := cur.cancelStream == nil
			ts := cur.lastSeen
			cur.mu.Unlock()
			if idle && (oldestKey == "" || ts.Before(oldestTime)) {
				oldestKey = k
				oldestTime = ts
			}
		}
		if oldestKey != "" {
			delete(s.tabs, oldestKey)
		}
	}
	tab := &tabState{
		filter:   store.Filter{Window: "24h"},
		notify:   make(chan struct{}, 1),
		lastSeen: now,
	}
	s.tabs[key] = tab
	return tab
}

func (s *Server) pruneIdleLocked(now time.Time) {
	for k, tab := range s.tabs {
		tab.mu.Lock()
		expired := tab.cancelStream == nil && now.Sub(tab.lastSeen) > tabIdleTTL
		tab.mu.Unlock()
		if expired {
			delete(s.tabs, k)
		}
	}
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	sid := s.ensureSessionCookie(w, r)
	tabID := newRandomHex(12)
	f := filterFromQuery(r)
	tab := s.getOrCreateTab(sid + ":" + tabID)
	tab.mu.Lock()
	tab.filter = f
	tab.lastSeen = s.now()
	tab.mu.Unlock()

	view, err := s.store.QueryDashboard(r.Context(), f, s.now())
	if err != nil {
		slog.Error("query dashboard failed", "err", err)
		http.Error(w, "failed to query stats", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if err := Page(tabID, view).Render(r.Context(), w); err != nil {
		slog.Debug("render index failed", "err", err)
	}
}

func (s *Server) handleDatastarJS(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	_, _ = w.Write(datastarJS)
}

// handleStream is the sole CQRS read/render SSE connection per (cookie, tabId).
// Uses streaming compression (Brotli/Zstd/Gzip) for tiny Fat Morph diffs over the wire
// and cancels any superseded stream for the same tab immediately on reconnect/reload.
func (s *Server) handleStream(w http.ResponseWriter, r *http.Request) {
	key := s.readTabKey(r)
	tab := s.getOrCreateTab(key)

	streamCtx, cancel := context.WithCancel(r.Context())
	defer cancel()

	tab.mu.Lock()
	if tab.cancelStream != nil {
		tab.cancelStream()
	}
	tab.streamSeq++
	mySeq := tab.streamSeq
	tab.cancelStream = cancel
	tab.lastSeen = s.now()
	tab.mu.Unlock()

	defer func() {
		tab.mu.Lock()
		if tab.streamSeq == mySeq {
			tab.cancelStream = nil
			tab.lastSeen = s.now()
		}
		tab.mu.Unlock()
	}()

	sse := datastar.NewSSE(w, r.WithContext(streamCtx), datastar.WithCompression())

	render := func() bool {
		view, err := s.store.QueryDashboard(streamCtx, tab.getFilter(), s.now())
		if err != nil {
			if streamCtx.Err() == nil {
				slog.Error("stream query failed", "err", err)
			}
			return false
		}
		if err := sse.PatchElementTempl(DashboardMain(view)); err != nil {
			return false
		}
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
		case <-tab.notify:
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

// handleFilterCommand mutates server-side filter state for (cookie, tabId),
// wakes the tab's SSE stream, and ALWAYS returns 204 No Content.
func (s *Server) handleFilterCommand(w http.ResponseWriter, r *http.Request) {
	key := s.readTabKey(r)
	tab := s.getOrCreateTab(key)

	q := r.URL.Query()
	tab.mu.Lock()
	if q.Has("app") {
		tab.filter.App = q.Get("app")
	}
	if q.Has("window") {
		win, _, _ := store.NormalizeWindow(q.Get("window"))
		tab.filter.Window = win
	}
	if q.Get("toggleBots") == "1" {
		tab.filter.HideBots = !tab.filter.HideBots
	}
	tab.lastSeen = s.now()
	tab.mu.Unlock()

	tab.wake()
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

func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_, _ = w.Write([]byte(`{"status":"ok"}` + "\n"))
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

func newRandomHex(nBytes int) string {
	b := make([]byte, nBytes)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func isValidToken(s string) bool {
	if len(s) == 0 || len(s) > 64 {
		return false
	}
	for i := range len(s) {
		c := s[i]
		ok := (c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '-' || c == '_'
		if !ok {
			return false
		}
	}
	return true
}
