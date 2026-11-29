package ui

import (
	"crypto/rand"
	_ "embed"
	"encoding/hex"
	"encoding/json/v2"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/starfederation/datastar-go/datastar"

	"github.com/benalbrecht/sublet/stats/internal/store"
)

//go:embed assets/datastar.js
var datastarJS []byte

type clientSignals struct {
	ClientID string `json:"clientId"`
	App      string `json:"app"`
	Window   string `json:"window"`
	HideBots bool   `json:"hideBots"`
}

func (c clientSignals) toFilter() store.Filter {
	win, _, _ := store.NormalizeWindow(c.Window)
	return store.Filter{
		App:      c.App,
		Window:   win,
		HideBots: c.HideBots,
	}
}

func initialSignals(clientID string, f store.Filter) string {
	b, err := json.Marshal(clientSignals{
		ClientID: clientID,
		App:      f.App,
		Window:   f.Window,
		HideBots: f.HideBots,
	})
	if err != nil {
		return `{"clientId":"","app":"","window":"24h","hideBots":false}`
	}
	return string(b)
}

func boolBtnClass(active bool) string {
	if active {
		return "win-btn active"
	}
	return "win-btn"
}

type subscriber struct {
	mu     sync.Mutex
	filter store.Filter
	notify chan struct{}
}

func (s *subscriber) getFilter() store.Filter {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.filter
}

func (s *subscriber) setFilter(f store.Filter) {
	s.mu.Lock()
	s.filter = f
	s.mu.Unlock()
}

// Server serves the templ + Datastar Fat Morph dashboard and JSON stats API.
type Server struct {
	store *store.Store
	now   func() time.Time
	mux   *http.ServeMux

	mu   sync.Mutex
	subs map[string]*subscriber
}

// NewServer constructs the UI HTTP server backed by s.
func NewServer(s *store.Store) *Server {
	srv := &Server{
		store: s,
		now:   time.Now,
		mux:   http.NewServeMux(),
		subs:  map[string]*subscriber{},
	}
	srv.mux.HandleFunc("GET /{$}", srv.handleIndex)
	srv.mux.HandleFunc("GET /assets/datastar.js", srv.handleDatastarJS)
	srv.mux.HandleFunc("GET /stream", srv.handleStream)
	srv.mux.HandleFunc("POST /filter", srv.handleFilter)
	srv.mux.HandleFunc("GET /api/stats", srv.handleAPIStats)
	srv.mux.HandleFunc("GET /healthz", srv.handleHealthz)
	return srv
}

// ServeHTTP implements http.Handler.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mux.ServeHTTP(w, r)
}

// Notify wakes all active SSE streams so they push a fresh Fat Morph frame.
func (s *Server) Notify() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, sub := range s.subs {
		select {
		case sub.notify <- struct{}{}:
		default:
		}
	}
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	f := filterFromQuery(r)
	view, err := s.store.QueryDashboard(r.Context(), f, s.now())
	if err != nil {
		slog.Error("query dashboard failed", "err", err)
		http.Error(w, "failed to query stats", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if err := Page(newClientID(), view).Render(r.Context(), w); err != nil {
		slog.Debug("render index failed", "err", err)
	}
}

func (s *Server) handleDatastarJS(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	_, _ = w.Write(datastarJS)
}

func (s *Server) handleStream(w http.ResponseWriter, r *http.Request) {
	var sig clientSignals
	_ = datastar.ReadSignals(r, &sig)
	if sig.ClientID == "" {
		sig.ClientID = newClientID()
	}
	sub := &subscriber{
		filter: sig.toFilter(),
		notify: make(chan struct{}, 1),
	}

	s.mu.Lock()
	s.subs[sig.ClientID] = sub
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		if cur, ok := s.subs[sig.ClientID]; ok && cur == sub {
			delete(s.subs, sig.ClientID)
		}
		s.mu.Unlock()
	}()

	sse := datastar.NewSSE(w, r)

	render := func() bool {
		view, err := s.store.QueryDashboard(r.Context(), sub.getFilter(), s.now())
		if err != nil {
			slog.Error("stream query failed", "err", err)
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
		case <-r.Context().Done():
			return
		case <-sub.notify:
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

func (s *Server) handleFilter(w http.ResponseWriter, r *http.Request) {
	var sig clientSignals
	if err := datastar.ReadSignals(r, &sig); err != nil {
		http.Error(w, "invalid signals", http.StatusBadRequest)
		return
	}
	f := sig.toFilter()

	if sig.ClientID != "" {
		s.mu.Lock()
		if sub, ok := s.subs[sig.ClientID]; ok {
			sub.setFilter(f)
		}
		s.mu.Unlock()
	}

	view, err := s.store.QueryDashboard(r.Context(), f, s.now())
	if err != nil {
		slog.Error("filter query failed", "err", err)
		http.Error(w, "failed to query stats", http.StatusInternalServerError)
		return
	}

	sse := datastar.NewSSE(w, r)
	if err := sse.PatchElementTempl(DashboardMain(view)); err != nil {
		slog.Debug("filter patch failed", "err", err)
	}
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

func newClientID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}
