package ingest

import (
	"encoding/json/v2"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func FuzzParseTraefikAccessLine(f *testing.F) {
	f.Add(`{"StartUTC":"2026-11-29T17:00:00Z","RouterName":"app-my-app@file","ServiceName":"app-my-app-green@file","DownstreamStatus":200,"Duration":15500000,"RequestMethod":"GET","RequestPath":"/callback?code=secret","ClientHost":"203.0.113.42","request_User-Agent":"Mozilla/5.0","request_Referer":"https://example.com/p?q=1"}`)
	f.Add(`{}`)
	f.Add(`not json`)
	f.Add(``)

	hasher := &DailyHasher{}
	f.Fuzz(func(t *testing.T, line string) {
		row, ok := ParseTraefikAccessLine(line, hasher)
		if !ok {
			return
		}
		if row.App == "" {
			t.Fatalf("ParseTraefikAccessLine(%q) accepted empty App", line)
		}
		if strings.Contains(row.Path, "?") {
			t.Fatalf("ParseTraefikAccessLine(%q) failed to strip query string: %q", line, row.Path)
		}
	})
}

func FuzzParseK8sLogLine(f *testing.F) {
	f.Add(`2026-11-29T17:01:00.123456Z stdout F {"event":"signup","level":"info","msg":"created user","plan":"pro"}`)
	f.Add(`2026-11-29T17:01:01.000000Z stderr F panic: nil pointer dereference`)
	f.Add(`2026-11-29T17:01:01.000000Z stdout P partial line`)
	f.Add("2026-11-29T17:01:00.123456Z stdout F \xff")
	f.Add(`hello stdout F world`)
	f.Add(`garbage`)
	f.Add(``)

	f.Fuzz(func(t *testing.T, line string) {
		row, ok := ParseK8sLogLine("demo", "web-blue", line)
		if !ok {
			return
		}
		if row.App != "demo" {
			t.Fatalf("ParseK8sLogLine(%q) changed App to %q", line, row.App)
		}
		if !utf8.ValidString(row.Message) {
			t.Fatalf("ParseK8sLogLine(%q) produced invalid UTF-8 message", line)
		}
		prefix, _, found := strings.Cut(line, " ")
		ts, tsOK := parseLogTimestamp(prefix)
		if !found || !tsOK || !row.Timestamp.Equal(ts) {
			t.Fatalf("ParseK8sLogLine(%q) timestamp = %s, want parsed prefix %q", line, row.Timestamp.Format(time.RFC3339Nano), prefix)
		}
	})
}

func FuzzParseDeployLine(f *testing.F) {
	f.Add(`{"ts":"2026-11-29T17:00:00Z","event":"deploy","app":"demo","git_sha":"abc1234","result":"success","duration_ms":1234}`)
	f.Add(`{}`)
	f.Add(`not json`)
	f.Add(``)

	f.Fuzz(func(t *testing.T, line string) {
		row, ok := ParseDeployLine(line)
		if !ok {
			return
		}
		if row.App == "" {
			t.Fatalf("ParseDeployLine(%q) accepted empty App", line)
		}
		var want struct {
			Event  string `json:"event"`
			App    string `json:"app"`
			GitSHA string `json:"git_sha"`
			Result string `json:"result"`
		}
		if err := json.Unmarshal([]byte(line), &want); err != nil || want.App != row.App || want.GitSHA != row.GitSHA || want.Result != row.Result || want.Event != row.Event {
			t.Fatalf("ParseDeployLine(%q) = {app:%q git_sha:%q result:%q event:%q}, decoded %+v (err=%v)", line, row.App, row.GitSHA, row.Result, row.Event, want, err)
		}
	})
}
