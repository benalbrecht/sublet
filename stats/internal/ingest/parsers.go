package ingest

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/benalbrecht/sublet/stats/internal/store"
)

const (
	maxLogBodyLen           = 4096
	maxParsedJSONBytes      = 64 * 1024
	maxSerializedAttrsBytes = 8 * 1024
	maxSaltDays             = 7
)

// DailyHasher hashes client IPs with a daily-rotating random salt persisted in DuckDB
// so raw IP addresses are never stored while daily unique visitors remain accurate across
// restarts and out-of-order log lines straddling UTC midnight.
type DailyHasher struct {
	mu    sync.Mutex
	salts map[string][16]byte
	dirty bool
}

// NewDailyHasher constructs a DailyHasher pre-populated with persisted UTC-day salts.
func NewDailyHasher(initial map[string][16]byte) *DailyHasher {
	h := &DailyHasher{
		salts: make(map[string][16]byte, len(initial)),
	}
	maps.Copy(h.salts, initial)
	h.pruneLocked()
	return h
}

func (h *DailyHasher) pruneLocked() {
	if len(h.salts) <= maxSaltDays {
		return
	}
	days := make([]string, 0, len(h.salts))
	for d := range h.salts {
		days = append(days, d)
	}
	slices.Sort(days)
	for _, old := range days[:len(days)-maxSaltDays] {
		delete(h.salts, old)
	}
}

// Hash returns a 16-char hex visitor identifier scoped to the UTC calendar day of ts.
func (h *DailyHasher) Hash(ip string, ts time.Time) string {
	if ip == "" {
		return ""
	}
	day := ts.UTC().Format("2006-01-02")
	h.mu.Lock()
	if h.salts == nil {
		h.salts = make(map[string][16]byte)
	}
	salt, ok := h.salts[day]
	if !ok {
		_, _ = rand.Read(salt[:])
		h.salts[day] = salt
		h.dirty = true
		h.pruneLocked()
	}
	h.mu.Unlock()

	mac := sha256.New()
	mac.Write(salt[:])
	mac.Write([]byte{':'})
	mac.Write([]byte(ip))
	sum := mac.Sum(nil)
	return hex.EncodeToString(sum[:8])
}

// PendingSalts returns the active UTC-day salts whenever at least one new salt has
// been generated since the last MarkPersisted call.
func (h *DailyHasher) PendingSalts() []store.DailySalt {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.dirty || len(h.salts) == 0 {
		return nil
	}
	days := make([]string, 0, len(h.salts))
	for d := range h.salts {
		days = append(days, d)
	}
	slices.Sort(days)
	out := make([]store.DailySalt, 0, len(days))
	for _, d := range days {
		out = append(out, store.DailySalt{Day: d, Salt: h.salts[d]})
	}
	return out
}

// MarkPersisted clears the dirty flag after PendingSalts has been durably committed.
func (h *DailyHasher) MarkPersisted() {
	if h == nil {
		return
	}
	h.mu.Lock()
	h.dirty = false
	h.mu.Unlock()
}

type traefikAccessLog struct {
	StartUTC         string `json:"StartUTC"`
	Time             string `json:"time"`
	RouterName       string `json:"RouterName"`
	ServiceName      string `json:"ServiceName"`
	DownstreamStatus int32  `json:"DownstreamStatus"`
	Duration         int64  `json:"Duration"` // nanoseconds
	RequestMethod    string `json:"RequestMethod"`
	RequestPath      string `json:"RequestPath"`
	ClientHost       string `json:"ClientHost"`
	RequestUserAgent string `json:"request_User-Agent"`
	RequestReferer   string `json:"request_Referer"`
}

// ParseTraefikAccessLine parses one Traefik v3 JSON access log line into a PII-safe HTTPRequestRow.
func ParseTraefikAccessLine(line string, hasher *DailyHasher) (store.HTTPRequestRow, bool) {
	var raw traefikAccessLog
	if err := json.Unmarshal([]byte(line), &raw); err != nil {
		return store.HTTPRequestRow{}, false
	}
	app, slot := parseTraefikAppAndSlot(raw.ServiceName, raw.RouterName)
	if app == "" {
		return store.HTTPRequestRow{}, false
	}

	ts := parseTimestamp(raw.StartUTC, raw.Time)
	cleanPath := stripQuery(raw.RequestPath)
	cleanRef := cleanReferrer(raw.RequestReferer)

	var visitor string
	if hasher != nil {
		visitor = hasher.Hash(raw.ClientHost, ts)
	}

	return store.HTTPRequestRow{
		Timestamp:   ts,
		App:         app,
		Slot:        slot,
		Status:      raw.DownstreamStatus,
		DurationMS:  float64(raw.Duration) / 1e6,
		Method:      raw.RequestMethod,
		Path:        cleanPath,
		Referrer:    cleanRef,
		UAClass:     classifyUA(raw.RequestUserAgent),
		VisitorHash: visitor,
	}, true
}

// parseTraefikAppAndSlot uses RouterName ("app-<app>_<i>@file") as the canonical app identity
// so apps ending in "-blue"/"-green" are never misparsed when no slot suffix is attached.
func parseTraefikAppAndSlot(serviceName, routerName string) (app, slot string) {
	svc, _, _ := strings.Cut(serviceName, "@")
	rtr, _, _ := strings.Cut(routerName, "@")

	if rtrBase, ok := strings.CutPrefix(rtr, "app-"); ok && rtrBase != "" {
		appName, _, _ := strings.Cut(rtrBase, "_")
		svcBase := strings.TrimSuffix(rtrBase, "-internal")
		switch svc {
		case "app-" + svcBase + "-blue":
			return appName, "blue"
		case "app-" + svcBase + "-green":
			return appName, "green"
		default:
			return appName, ""
		}
	}
	if rest, ok := strings.CutPrefix(svc, "app-"); ok && rest != "" {
		if base, ok := strings.CutSuffix(rest, "-blue"); ok && base != "" {
			appName, _, _ := strings.Cut(base, "_")
			return appName, "blue"
		}
		if base, ok := strings.CutSuffix(rest, "-green"); ok && base != "" {
			appName, _, _ := strings.Cut(base, "_")
			return appName, "green"
		}
		appName, _, _ := strings.Cut(rest, "_")
		return appName, ""
	}
	return "", ""
}

func stripQuery(reqPath string) string {
	if reqPath == "" {
		return "/"
	}
	p, _, _ := strings.Cut(reqPath, "?")
	p, _, _ = strings.Cut(p, "#")
	if p == "" {
		return "/"
	}
	return truncateUTF8(p, 256)
}

func cleanReferrer(ref string) string {
	if ref == "" {
		return ""
	}
	u, err := url.Parse(ref)
	if err != nil || u.Host == "" {
		return ""
	}
	return u.Host
}

var botIndicators = []string{
	"bot", "spider", "crawl", "slurp", "curl/", "wget/",
	"python-requests", "go-http-client", "httpie", "headless",
	"uptime", "healthcheck", "monitoring", "bingpreview",
	"facebookexternalhit", "discordbot", "slackbot", "semrush",
	"ahrefs", "bytespider", "gptbot", "claudebot",
}

func classifyUA(ua string) string {
	lower := strings.ToLower(strings.TrimSpace(ua))
	if lower == "" {
		return "unknown"
	}
	for _, needle := range botIndicators {
		if strings.Contains(lower, needle) {
			return "bot"
		}
	}
	return "human"
}

type deployJSONLine struct {
	Timestamp     time.Time `json:"ts"`
	Event         string    `json:"event"`
	App           string    `json:"app"`
	Image         string    `json:"image"`
	GitSHA        string    `json:"git_sha"`
	Strategy      string    `json:"strategy"`
	SlotFrom      string    `json:"slot_from"`
	SlotTo        string    `json:"slot_to"`
	Result        string    `json:"result"`
	ErrorStage    string    `json:"error_stage"`
	DurationMS    int64     `json:"duration_ms"`
	HealthcheckMS int64     `json:"healthcheck_ms"`
	DrainMS       int64     `json:"drain_ms"`
}

// ParseDeployLine parses one canonical deploys.jsonl line.
func ParseDeployLine(line string) (store.DeployRow, bool) {
	var raw deployJSONLine
	if err := json.Unmarshal([]byte(line), &raw); err != nil || raw.App == "" {
		return store.DeployRow{}, false
	}
	ts := raw.Timestamp.UTC()
	if ts.IsZero() {
		ts = time.Now().UTC()
	}
	return store.DeployRow{
		Timestamp:     ts,
		Event:         raw.Event,
		App:           raw.App,
		Image:         raw.Image,
		GitSHA:        raw.GitSHA,
		Strategy:      raw.Strategy,
		SlotFrom:      raw.SlotFrom,
		SlotTo:        raw.SlotTo,
		Result:        raw.Result,
		ErrorStage:    raw.ErrorStage,
		DurationMS:    raw.DurationMS,
		HealthcheckMS: raw.HealthcheckMS,
		DrainMS:       raw.DrainMS,
	}, true
}

// K8sAssembler reassembles Podman k8s-file CRI partial ("P") log chunks into complete
// logical lines before JSON parsing, capped at maxParsedJSONBytes to bound memory use.
type K8sAssembler struct {
	active bool
	ts     time.Time
	stream string
	buf    strings.Builder
}

// Clone returns an independent copy of the in-progress partial buffer so callers can
// speculatively assemble a batch and discard state if persistence rolls back.
func (a *K8sAssembler) Clone() *K8sAssembler {
	if a == nil || !a.active {
		return &K8sAssembler{}
	}
	cp := &K8sAssembler{
		active: a.active,
		ts:     a.ts,
		stream: a.stream,
	}
	cp.buf.WriteString(a.buf.String())
	return cp
}

// HasPending reports whether an unterminated CRI "P" chunk is currently buffered.
func (a *K8sAssembler) HasPending() bool {
	return a != nil && a.active
}

// Push consumes one raw k8s-file CRI line and returns zero, one, or two completed AppEventRows
// (two only if a stream switch flushes a prior partial line before emitting an "F" line).
func (a *K8sAssembler) Push(app, role, line string) []store.AppEventRow {
	ts, stream, tag, body, ok := splitK8sCRILine(line)
	if !ok {
		return nil
	}

	var out []store.AppEventRow
	if tag == "P" {
		if a.active && a.stream != stream {
			if row, valid := buildAppEventRow(app, role, a.ts, a.stream, a.buf.String()); valid {
				out = append(out, row)
			}
			a.reset()
		}
		if !a.active {
			a.active = true
			a.ts = ts
			a.stream = stream
		}
		a.appendBounded(body)
		return out
	}

	if a.active {
		if a.stream == stream {
			a.appendBounded(body)
			if row, valid := buildAppEventRow(app, role, a.ts, a.stream, a.buf.String()); valid {
				out = append(out, row)
			}
			a.reset()
			return out
		}
		if row, valid := buildAppEventRow(app, role, a.ts, a.stream, a.buf.String()); valid {
			out = append(out, row)
		}
		a.reset()
	}

	if row, valid := buildAppEventRow(app, role, ts, stream, body); valid {
		out = append(out, row)
	}
	return out
}

func (a *K8sAssembler) appendBounded(s string) {
	remaining := maxParsedJSONBytes - a.buf.Len()
	if remaining <= 0 || s == "" {
		return
	}
	a.buf.WriteString(truncateUTF8(s, remaining))
}

func (a *K8sAssembler) reset() {
	a.active = false
	a.ts = time.Time{}
	a.stream = ""
	a.buf.Reset()
}

func splitK8sCRILine(line string) (ts time.Time, stream, tag, body string, ok bool) {
	if strings.TrimSpace(line) == "" {
		return time.Time{}, "", "", "", false
	}
	tsStr, rest, ok := strings.Cut(line, " ")
	if !ok {
		return time.Time{}, "", "", "", false
	}
	stream, rest, ok = strings.Cut(rest, " ")
	if !ok {
		return time.Time{}, "", "", "", false
	}
	tag, body, ok = strings.Cut(rest, " ")
	if !ok {
		return time.Time{}, "", "", "", false
	}
	if stream != "stdout" && stream != "stderr" {
		return time.Time{}, "", "", "", false
	}
	if tag != "F" && tag != "P" {
		return time.Time{}, "", "", "", false
	}
	ts, ok = parseLogTimestamp(tsStr)
	if !ok {
		return time.Time{}, "", "", "", false
	}
	return ts, stream, tag, body, true
}

// ParseK8sLogLine parses one complete Podman k8s-file CRI log line:
// "<RFC3339Nano> <stdout|stderr> <F|P> <body>".
// If body is JSON (up to 64 KiB), extracts wide-event fields (event, level, msg/message)
// BEFORE truncating Message to 4096 bytes and recursively redacts sensitive keys in Attrs.
func ParseK8sLogLine(app, role, line string) (store.AppEventRow, bool) {
	ts, stream, _, body, ok := splitK8sCRILine(line)
	if !ok {
		return store.AppEventRow{}, false
	}
	return buildAppEventRow(app, role, ts, stream, body)
}

func buildAppEventRow(app, role string, ts time.Time, stream, rawBody string) (store.AppEventRow, bool) {
	body := strings.TrimSpace(rawBody)
	if body == "" {
		return store.AppEventRow{}, false
	}

	row := store.AppEventRow{
		Timestamp: ts,
		App:       app,
		Role:      role,
		Stream:    stream,
		Level:     "info",
		Message:   truncateUTF8(body, maxLogBodyLen),
		Attrs:     "{}",
	}
	if stream == "stderr" {
		row.Level = "error"
	}

	if len(body) <= maxParsedJSONBytes && strings.HasPrefix(body, "{") && strings.HasSuffix(body, "}") {
		var obj map[string]any
		if err := json.Unmarshal([]byte(body), &obj); err == nil {
			redacted := redactJSONMap(obj)
			if ev, ok := redacted["event"].(string); ok {
				row.Event = ev
			}
			if lvl, ok := redacted["level"].(string); ok && lvl != "" {
				row.Level = strings.ToLower(lvl)
			}
			if enc, err := json.Marshal(redacted); err == nil {
				if len(enc) <= maxSerializedAttrsBytes {
					row.Attrs = string(enc)
				} else {
					row.Attrs = `{"_truncated":true}`
				}
				switch {
				case redacted["message"] != nil:
					row.Message = truncateUTF8(fmt.Sprint(redacted["message"]), maxLogBodyLen)
				case redacted["msg"] != nil:
					row.Message = truncateUTF8(fmt.Sprint(redacted["msg"]), maxLogBodyLen)
				case row.Event != "":
					row.Message = truncateUTF8(row.Event, maxLogBodyLen)
				default:
					row.Message = truncateUTF8(string(enc), maxLogBodyLen)
				}
			}
		}
	}
	return row, true
}

const redactedValue = "[REDACTED]"

func isSensitiveJSONKey(key string) bool {
	var b strings.Builder
	b.Grow(len(key))
	for i := range len(key) {
		c := key[i]
		if c == '_' || c == '-' {
			continue
		}
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		b.WriteByte(c)
	}
	norm := b.String()
	switch norm {
	case "password", "passwd", "secret", "token", "authorization",
		"apikey", "accesstoken", "refreshtoken", "idtoken",
		"clientsecret", "privatekey", "cookie", "setcookie",
		"databaseurl", "dburl", "connectionstring", "dsn",
		"credential", "credentials", "passphrase":
		return true
	}
	for _, needle := range []string{"password", "passwd", "secret", "apikey", "privatekey", "passphrase"} {
		if strings.Contains(norm, needle) {
			return true
		}
	}
	return strings.HasSuffix(norm, "token") ||
		strings.HasSuffix(norm, "databaseurl") ||
		strings.HasSuffix(norm, "dburl")
}

func redactJSONMap(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		if isSensitiveJSONKey(k) {
			out[k] = redactedValue
			continue
		}
		out[k] = redactJSONValue(v)
	}
	return out
}

func redactJSONValue(v any) any {
	switch tv := v.(type) {
	case map[string]any:
		return redactJSONMap(tv)
	case []any:
		out := make([]any, len(tv))
		for i, elem := range tv {
			out[i] = redactJSONValue(elem)
		}
		return out
	default:
		return v
	}
}

func parseTimestamp(primary, fallback string) time.Time {
	for _, s := range []string{primary, fallback} {
		if t, ok := parseLogTimestamp(s); ok {
			return t
		}
	}
	return time.Now().UTC()
}

func parseLogTimestamp(s string) (time.Time, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, false
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t.UTC(), true
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.UTC(), true
	}
	return time.Time{}, false
}

func truncateUTF8(s string, maxBytes int) string {
	if !utf8.ValidString(s) {
		s = strings.ToValidUTF8(s, "\uFFFD")
	}
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}
