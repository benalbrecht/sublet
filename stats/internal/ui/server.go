package ui

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/starfederation/datastar-go/datastar"

	"github.com/benalbrecht/sublet/stats/internal/store"
)

//go:embed assets/datastar.js
var datastarJS []byte

// fontAssets holds the self-hosted IBM Plex latin subsets (SIL OFL 1.1, see assets/fonts/OFL.txt)
// so the loopback-only dashboard never fetches third-party font CDNs.
//
//go:embed assets/fonts/*.woff2
var fontAssets embed.FS

const (
	sessionCookieName = "sublet_stats_sid"
	sessionIdleTTL    = 10 * time.Minute
	maxTabSessions    = 1024

	pageOverview = "overview"
	pageApp      = "app"
	pageDeploys  = "deploys"
	pageEvents   = "events"
	pageO11y     = "o11y"
)

// viewSignals is the closed lowercase signal group synced between browser and server.
type viewSignals struct {
	Page     string `json:"page"`
	App      string `json:"app"`
	Window   string `json:"window"`
	HideBots bool   `json:"hide_bots"`
	Result   string `json:"result"`
	Level    string `json:"level"`
}

type clientSignals struct {
	TabID string      `json:"tabId"`
	View  viewSignals `json:"view"`
}

func navLinkClass(target, active string) string {
	if target == active {
		return "active"
	}
	return ""
}

func boolBtnClass(active bool) string {
	if active {
		return "win-btn toggle active"
	}
	return "win-btn toggle"
}

func feedInitAction(feedURL string) string {
	return fmt.Sprintf("@post(%s, {'retry': 'always', 'requestCancellation': $_controller})", strconv.Quote(feedURL))
}

func setViewSignalAction(field, val string) string {
	return fmt.Sprintf("$view.%s = %s; @post('/filter')", field, strconv.Quote(val))
}

func fmtFooterTime(v any) string {
	if t, ok := v.(time.Time); ok {
		return t.UTC().Format("2006-01-02 15:04:05 UTC")
	}
	return ""
}

func fmtFooterWindow(start, end any) string {
	s, ok1 := start.(time.Time)
	e, ok2 := end.(time.Time)
	if !ok1 || !ok2 {
		return ""
	}
	return s.UTC().Format("15:04") + "–" + e.UTC().Format("15:04 UTC")
}

// tabSession holds all view state for one browser tab keyed by (cookieSID, tabID).
type tabSession struct {
	mu             sync.Mutex
	state          viewSignals
	ssrHash        [sha256.Size]byte
	hasSSR         bool
	lastURL        string
	notify         chan struct{}
	activeCancel   context.CancelFunc
	activeStreamID uint64
	lastSeen       time.Time
}

func (s *tabSession) getState() viewSignals {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state
}

func (s *tabSession) initialRenderMeta() ([sha256.Size]byte, bool, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ssrHash, s.hasSSR, s.lastURL
}

func (s *tabSession) wake() {
	select {
	case s.notify <- struct{}{}:
	default:
	}
}

func (s *tabSession) attachStream(cancel context.CancelFunc, now time.Time) uint64 {
	s.mu.Lock()
	prev := s.activeCancel
	s.activeStreamID++
	streamID := s.activeStreamID
	s.activeCancel = cancel
	s.lastSeen = now
	s.mu.Unlock()
	if prev != nil {
		prev()
	}
	return streamID
}

func (s *tabSession) detachStream(streamID uint64, now time.Time) {
	s.mu.Lock()
	if s.activeStreamID == streamID {
		s.activeCancel = nil
	}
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

func (p *sessionPool) seed(key string, state viewSignals, ssrHash [sha256.Size]byte, canonicalURL string, now time.Time) (*tabSession, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if sess, ok := p.tabs[key]; ok {
		sess.mu.Lock()
		sess.state = state
		sess.ssrHash = ssrHash
		sess.hasSSR = true
		sess.lastURL = canonicalURL
		sess.lastSeen = now
		sess.mu.Unlock()
		return sess, true
	}
	if !p.admitLocked(now) {
		return nil, false
	}
	sess := &tabSession{
		state:    state,
		ssrHash:  ssrHash,
		hasSSR:   true,
		lastURL:  canonicalURL,
		notify:   make(chan struct{}, 1),
		lastSeen: now,
	}
	p.tabs[key] = sess
	return sess, true
}

func (p *sessionPool) getOrCreate(key string, initial viewSignals, canonicalURL string, now time.Time) (*tabSession, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if sess, ok := p.tabs[key]; ok {
		return sess, true
	}
	if !p.admitLocked(now) {
		return nil, false
	}
	sess := &tabSession{
		state:    initial,
		lastURL:  canonicalURL,
		notify:   make(chan struct{}, 1),
		lastSeen: now,
	}
	p.tabs[key] = sess
	return sess, true
}

func (p *sessionPool) notifyAll() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, sess := range p.tabs {
		sess.wake()
	}
}

// Server serves the multi-page templ + Datastar Fat Morph CQRS dashboard and JSON stats API.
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
	srv.mux.HandleFunc("GET /{$}", srv.handlePage(pageOverview))
	srv.mux.HandleFunc("POST /_feed", srv.handleFeed(pageOverview))
	srv.mux.HandleFunc("GET /apps/{app}", srv.handlePage(pageApp))
	srv.mux.HandleFunc("POST /apps/{app}/_feed", srv.handleFeed(pageApp))
	srv.mux.HandleFunc("GET /deploys", srv.handlePage(pageDeploys))
	srv.mux.HandleFunc("POST /deploys/_feed", srv.handleFeed(pageDeploys))
	srv.mux.HandleFunc("GET /events", srv.handlePage(pageEvents))
	srv.mux.HandleFunc("POST /events/_feed", srv.handleFeed(pageEvents))
	srv.mux.HandleFunc("GET /o11y", srv.handlePage(pageO11y))
	srv.mux.HandleFunc("POST /o11y/_feed", srv.handleFeed(pageO11y))
	srv.mux.HandleFunc("POST /filter", srv.handleFilterCommand)
	srv.mux.HandleFunc("GET /assets/datastar.js", srv.handleDatastarJS)
	srv.mux.HandleFunc("GET /assets/fonts/{name}", srv.handleFont)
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

func (s *Server) readClientSignals(r *http.Request) (string, clientSignals, bool) {
	c, err := r.Cookie(sessionCookieName)
	if err != nil || !isValidToken(c.Value) {
		return "", clientSignals{}, false
	}
	var sigs clientSignals
	if err := datastar.ReadSignals(r, &sigs); err != nil {
		return "", clientSignals{}, false
	}
	if !isValidTabID(sigs.TabID) {
		return "", clientSignals{}, false
	}
	return c.Value + ":" + sigs.TabID, sigs, true
}

func (s *Server) handlePage(page string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		pathApp := r.PathValue("app")
		if page == pageApp && pathApp == "" {
			http.NotFound(w, r)
			return
		}
		state := stateFromQuery(page, pathApp, r.URL.Query())
		now := s.now()

		var mainBuf bytes.Buffer
		if err := s.renderMain(r.Context(), state, now, &mainBuf); err != nil {
			slog.Error("render page main failed", "page", page, "err", err)
			http.Error(w, "failed to query stats", http.StatusInternalServerError)
			return
		}

		sid := s.ensureSessionCookie(w, r)
		tabID := newRandomToken()
		ssrHash := sha256.Sum256(mainBuf.Bytes())
		canonURL := canonicalPageURL(state).String()
		_, _ = s.sessions.seed(sid+":"+tabID, state, ssrHash, canonURL, now)

		sigBytes, _ := json.Marshal(clientSignals{TabID: tabID, View: state})
		meta := PageMeta{
			Title:       pageTitle(state),
			ActiveNav:   page,
			AppName:     pathApp,
			FeedURL:     feedURLForState(state),
			SignalsJSON: string(sigBytes),
		}

		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		//nolint:contextcheck // templ components accept ctx in Render(), not in their constructor
		if err := LayoutPage(meta, mainBuf.String()).Render(r.Context(), w); err != nil {
			slog.Debug("render page layout failed", "page", page, "err", err)
		}
	}
}

func (s *Server) handleFeed(page string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		pathApp := r.PathValue("app")
		if page == pageApp && pathApp == "" {
			http.NotFound(w, r)
			return
		}
		key, sigs, ok := s.readClientSignals(r)
		if !ok {
			http.Error(w, "missing or invalid session/tab identity", http.StatusBadRequest)
			return
		}

		fallbackState := reconstructFeedState(page, pathApp, sigs.View, r.URL.Query())
		fallbackURL := canonicalPageURL(fallbackState).String()
		sess, admitted := s.sessions.getOrCreate(key, fallbackState, fallbackURL, s.now())
		if !admitted {
			http.Error(w, "too many active dashboard sessions", http.StatusServiceUnavailable)
			return
		}

		streamCtx, cancel := context.WithCancel(r.Context())
		defer cancel()

		streamID := sess.attachStream(cancel, s.now())
		defer func() {
			sess.detachStream(streamID, s.now())
		}()

		sse := datastar.NewSSE(w, r.WithContext(streamCtx))
		lastHash, hasSent, lastURL := sess.initialRenderMeta()
		var renderBuf bytes.Buffer

		push := func() bool {
			state := sess.getState()
			renderBuf.Reset()
			if err := s.renderMain(streamCtx, state, s.now(), &renderBuf); err != nil {
				slog.Error("feed query failed", "page", page, "err", err)
				return false
			}
			sum := sha256.Sum256(renderBuf.Bytes())
			if !hasSent || sum != lastHash {
				if err := sse.PatchElements(renderBuf.String()); err != nil {
					return false
				}
				lastHash = sum
				hasSent = true
			}
			u := canonicalPageURL(state)
			if curURL := u.String(); curURL != lastURL {
				if err := sse.ReplaceURL(*u); err != nil {
					return false
				}
				lastURL = curURL
			}
			return true
		}

		if !push() {
			return
		}

		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()

		for {
			select {
			case <-streamCtx.Done():
				return
			case <-sess.notify:
				if !push() {
					return
				}
			case <-ticker.C:
				if !push() {
					return
				}
			}
		}
	}
}

// handleFilterCommand mutates server-side tab state from the whole $view signal group,
// wakes the tab's SSE feed, and always returns 204 No Content.
func (s *Server) handleFilterCommand(w http.ResponseWriter, r *http.Request) {
	key, sigs, ok := s.readClientSignals(r)
	if !ok {
		http.Error(w, "missing or invalid session/tab identity", http.StatusBadRequest)
		return
	}
	page, valid := normalizePageName(sigs.View.Page)
	if !valid {
		http.Error(w, "invalid view page", http.StatusBadRequest)
		return
	}
	if page == pageApp && sigs.View.App == "" {
		http.Error(w, "missing app for app view", http.StatusBadRequest)
		return
	}
	nextState := normalizeViewState(page, sigs.View.App, sigs.View)
	canonURL := canonicalPageURL(nextState).String()

	now := s.now()
	sess, admitted := s.sessions.getOrCreate(key, nextState, canonURL, now)
	if !admitted {
		http.Error(w, "too many active dashboard sessions", http.StatusServiceUnavailable)
		return
	}

	sess.mu.Lock()
	// On /apps/{app}, preserve the session's locked path app if already seeded.
	if sess.state.Page == pageApp && sess.state.App != "" {
		nextState.Page = pageApp
		nextState.App = sess.state.App
	}
	sess.state = nextState
	sess.lastSeen = now
	sess.mu.Unlock()

	sess.wake()
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) renderMain(ctx context.Context, state viewSignals, now time.Time, buf *bytes.Buffer) error {
	switch state.Page {
	case pageOverview:
		view, err := s.store.QueryDashboard(ctx, store.Filter{
			App:      state.App,
			Window:   state.Window,
			HideBots: state.HideBots,
		}, now)
		if err != nil {
			return err
		}
		//nolint:contextcheck // templ components accept ctx in Render(), not in their constructor
		return OverviewMain(view).Render(ctx, buf)
	case pageApp:
		view, err := s.store.QueryDashboard(ctx, store.Filter{
			App:      state.App,
			Window:   state.Window,
			HideBots: state.HideBots,
		}, now)
		if err != nil {
			return err
		}
		//nolint:contextcheck // templ components accept ctx in Render(), not in their constructor
		return AppDetailMain(state.App, view).Render(ctx, buf)
	case pageDeploys:
		view, err := s.store.QueryDeploysPage(ctx, store.DeploysFilter{
			App:    state.App,
			Result: state.Result,
			Window: state.Window,
		}, now)
		if err != nil {
			return err
		}
		//nolint:contextcheck // templ components accept ctx in Render(), not in their constructor
		return DeploysPageMain(view).Render(ctx, buf)
	case pageEvents:
		view, err := s.store.QueryEventsPage(ctx, store.EventsFilter{
			App:    state.App,
			Level:  state.Level,
			Window: state.Window,
		}, now)
		if err != nil {
			return err
		}
		//nolint:contextcheck // templ components accept ctx in Render(), not in their constructor
		return EventsPageMain(view).Render(ctx, buf)
	case pageO11y:
		view, err := s.store.QueryO11yPage(ctx, store.O11yFilter{
			App:    state.App,
			Window: state.Window,
		}, now)
		if err != nil {
			return err
		}
		//nolint:contextcheck // templ components accept ctx in Render(), not in their constructor
		return O11yPageMain(view).Render(ctx, buf)
	default:
		return fmt.Errorf("unknown page %q", state.Page)
	}
}

func (s *Server) handleDatastarJS(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	_, _ = w.Write(datastarJS)
}

func (s *Server) handleFont(w http.ResponseWriter, r *http.Request) {
	var assetPath string
	switch r.PathValue("name") {
	case "plex-sans-var.woff2":
		assetPath = "assets/fonts/plex-sans-var.woff2"
	case "plex-mono-400.woff2":
		assetPath = "assets/fonts/plex-mono-400.woff2"
	case "plex-mono-500.woff2":
		assetPath = "assets/fonts/plex-mono-500.woff2"
	default:
		http.NotFound(w, r)
		return
	}
	data, err := fontAssets.ReadFile(assetPath)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "font/woff2")
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	_, _ = w.Write(data)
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

func normalizePageName(p string) (string, bool) {
	switch p {
	case pageOverview, pageApp, pageDeploys, pageEvents, pageO11y:
		return p, true
	default:
		return "", false
	}
}

func stateFromQuery(page, pathApp string, q url.Values) viewSignals {
	raw := viewSignals{
		Page:     page,
		App:      q.Get("app"),
		Window:   q.Get("window"),
		HideBots: q.Get("hideBots") == "true" || q.Get("hideBots") == "1",
		Result:   q.Get("result"),
		Level:    q.Get("level"),
	}
	return normalizeViewState(page, pathApp, raw)
}

func reconstructFeedState(page, pathApp string, sigView viewSignals, q url.Values) viewSignals {
	if sigView.Page == page {
		return normalizeViewState(page, pathApp, sigView)
	}
	return stateFromQuery(page, pathApp, q)
}

func normalizeViewState(page, pathApp string, v viewSignals) viewSignals {
	win, _, _ := store.NormalizeWindow(v.Window)
	out := viewSignals{
		Page:   page,
		Window: win,
	}
	switch page {
	case pageOverview:
		out.App = v.App
		out.HideBots = v.HideBots
	case pageApp:
		out.App = pathApp
		out.HideBots = v.HideBots
	case pageDeploys:
		out.App = v.App
		out.Result = store.NormalizeDeployResult(v.Result)
	case pageEvents:
		out.App = v.App
		out.Level = store.NormalizeEventLevel(v.Level)
	case pageO11y:
		out.App = v.App
	}
	return out
}

func canonicalPageURL(state viewSignals) *url.URL {
	u := &url.URL{}
	switch state.Page {
	case pageApp:
		u.Path = "/apps/" + url.PathEscape(state.App)
	case pageDeploys:
		u.Path = "/deploys"
	case pageEvents:
		u.Path = "/events"
	case pageO11y:
		u.Path = "/o11y"
	default:
		u.Path = "/"
	}
	q := url.Values{}
	if state.Page != pageApp && state.App != "" {
		q.Set("app", state.App)
	}
	if state.Window != "" && state.Window != "24h" {
		q.Set("window", state.Window)
	}
	if state.HideBots && (state.Page == pageOverview || state.Page == pageApp) {
		q.Set("hideBots", "1")
	}
	if state.Page == pageDeploys && state.Result != "" {
		q.Set("result", state.Result)
	}
	if state.Page == pageEvents && state.Level != "" {
		q.Set("level", state.Level)
	}
	u.RawQuery = q.Encode()
	return u
}

func feedURLForState(state viewSignals) string {
	u := canonicalPageURL(state)
	if u.Path == "/" {
		u.Path = "/_feed"
	} else {
		u.Path += "/_feed"
	}
	return u.String()
}

func pageTitle(state viewSignals) string {
	switch state.Page {
	case pageApp:
		return state.App + " · sublet-stats"
	case pageDeploys:
		return "Deploys · sublet-stats"
	case pageEvents:
		return "Events · sublet-stats"
	case pageO11y:
		return "O11y · sublet-stats"
	default:
		return "sublet-stats"
	}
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
