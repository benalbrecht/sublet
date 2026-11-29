package ingest

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/benalbrecht/sublet/stats/internal/store"
)

const (
	maxLogBodyLen = 4096
	maxSaltDays   = 7
)

// DailyHasher hashes client IPs with a daily-rotating in-memory random salt so raw IP
// addresses are never persisted to DuckDB while daily unique visitors remain accurate,
// even when out-of-order log lines straddle UTC midnight.
type DailyHasher struct {
	mu    sync.Mutex
	salts map[string][16]byte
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
		if len(h.salts) > maxSaltDays {
			days := make([]string, 0, len(h.salts))
			for d := range h.salts {
				days = append(days, d)
			}
			slices.Sort(days)
			for _, old := range days[:len(days)-maxSaltDays] {
				delete(h.salts, old)
			}
		}
	}
	h.mu.Unlock()

	mac := sha256.New()
	mac.Write(salt[:])
	mac.Write([]byte{':'})
	mac.Write([]byte(ip))
	sum := mac.Sum(nil)
	return hex.EncodeToString(sum[:8])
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

// parseTraefikAppAndSlot uses RouterName ("app-<app>@file") as the canonical app identity
// so apps ending in "-blue"/"-green" are never misparsed when no slot suffix is attached.
func parseTraefikAppAndSlot(serviceName, routerName string) (app, slot string) {
	svc, _, _ := strings.Cut(serviceName, "@")
	rtr, _, _ := strings.Cut(routerName, "@")

	if rtrApp, ok := strings.CutPrefix(rtr, "app-"); ok && rtrApp != "" {
		switch svc {
		case "app-" + rtrApp + "-blue":
			return rtrApp, "blue"
		case "app-" + rtrApp + "-green":
			return rtrApp, "green"
		default:
			return rtrApp, ""
		}
	}
	if rest, ok := strings.CutPrefix(svc, "app-"); ok && rest != "" {
		if base, ok := strings.CutSuffix(rest, "-blue"); ok && base != "" {
			return base, "blue"
		}
		if base, ok := strings.CutSuffix(rest, "-green"); ok && base != "" {
			return base, "green"
		}
		return rest, ""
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
		return "bot"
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

// ParseK8sLogLine parses one Podman k8s-file CRI log line:
// "<RFC3339Nano> <stdout|stderr> <F|P> <body>".
// If body is JSON, extracts wide-event fields (event, level, msg/message) while preserving full JSON in Attrs.
func ParseK8sLogLine(app, role, line string) (store.AppEventRow, bool) {
	if strings.TrimSpace(line) == "" {
		return store.AppEventRow{}, false
	}
	tsStr, rest, ok := strings.Cut(line, " ")
	if !ok {
		return store.AppEventRow{}, false
	}
	stream, rest, ok := strings.Cut(rest, " ")
	if !ok {
		return store.AppEventRow{}, false
	}
	_, body, ok := strings.Cut(rest, " ")
	if !ok {
		return store.AppEventRow{}, false
	}
	body = strings.TrimSpace(body)
	if body == "" {
		return store.AppEventRow{}, false
	}
	body = truncateUTF8(body, maxLogBodyLen)

	ts := parseTimestamp(tsStr, "")
	row := store.AppEventRow{
		Timestamp: ts,
		App:       app,
		Role:      role,
		Stream:    stream,
		Level:     "info",
		Message:   body,
		Attrs:     "{}",
	}
	if stream == "stderr" {
		row.Level = "error"
	}

	if strings.HasPrefix(body, "{") && strings.HasSuffix(body, "}") {
		var obj map[string]any
		if err := json.Unmarshal([]byte(body), &obj); err == nil {
			row.Attrs = body
			if ev, ok := obj["event"].(string); ok {
				row.Event = ev
			}
			if lvl, ok := obj["level"].(string); ok && lvl != "" {
				row.Level = strings.ToLower(lvl)
			}
			switch {
			case obj["message"] != nil:
				row.Message = fmt.Sprint(obj["message"])
			case obj["msg"] != nil:
				row.Message = fmt.Sprint(obj["msg"])
			case row.Event != "":
				row.Message = row.Event
			}
		}
	}
	return row, true
}

func parseTimestamp(primary, fallback string) time.Time {
	for _, s := range []string{primary, fallback} {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
			return t.UTC()
		}
		if t, err := time.Parse(time.RFC3339, s); err == nil {
			return t.UTC()
		}
	}
	return time.Now().UTC()
}

func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}
