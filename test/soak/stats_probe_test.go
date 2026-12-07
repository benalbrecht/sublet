package soak_test

import (
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestPollStatsIngestion(t *testing.T) {
	t.Parallel()

	t.Run("polls_until_deploy_and_otlp_ingested", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/api/stats" {
				http.NotFound(w, r)
				return
			}
			n := calls.Add(1)
			var snap statsAPISnapshot
			if n >= 2 {
				snap.Summary.DeployCount = 2
			}
			if n >= 3 {
				snap.Summary.OTLPSpans = 5
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.MarshalWrite(w, snap)
		}))
		defer srv.Close()

		got, err := pollStatsIngestion(t.Context(), srv.URL, true, 3*time.Second)
		if err != nil {
			t.Fatalf("pollStatsIngestion failed: %v", err)
		}
		if got.DeployCount != 2 || got.OTLPSpans != 5 || calls.Load() != 3 {
			t.Fatalf("unexpected summary=%+v calls=%d", got, calls.Load())
		}
	})

	t.Run("rejects_negative_rollups_immediately", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			calls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"summary":{"deploy_count":1,"otlp_spans":-1}}`))
		}))
		defer srv.Close()

		_, err := pollStatsIngestion(t.Context(), srv.URL, false, 2*time.Second)
		if err == nil || !strings.Contains(err.Error(), "negative rollup") {
			t.Fatalf("expected negative rollup error, got %v", err)
		}
		if calls.Load() != 1 {
			t.Fatalf("expected immediate failure on negative rollup, got %d polls", calls.Load())
		}
	})

	t.Run("times_out_when_otlp_missing", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"summary":{"deploy_count":3,"otlp_spans":0}}`))
		}))
		defer srv.Close()

		_, err := pollStatsIngestion(t.Context(), srv.URL, true, 350*time.Millisecond)
		if err == nil || !strings.Contains(err.Error(), "want_otlp=true") {
			t.Fatalf("expected timeout error with want_otlp=true, got %v", err)
		}
	})
}

func TestVerifyStatsSSERoundtrip(t *testing.T) {
	t.Parallel()

	t.Run("succeeds_and_closes_stream_cleanly", func(t *testing.T) {
		var (
			mu         sync.Mutex
			notifyCh   = make(chan string, 2)
			seenTabID  string
			streamDone = make(chan struct{})
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/":
				http.SetCookie(w, &http.Cookie{Name: statsSessionCookieName, Value: "sid-test-1234", Path: "/"})
				_, _ = w.Write([]byte("<html>ok</html>"))
			case "/_feed":
				defer close(streamDone)
				c, err := r.Cookie(statsSessionCookieName)
				if err != nil || c.Value != "sid-test-1234" {
					http.Error(w, "bad cookie", http.StatusBadRequest)
					return
				}
				var sigs statsClientSignals
				if err := json.UnmarshalRead(r.Body, &sigs); err != nil || sigs.TabID == "" || sigs.View.Page != "overview" {
					http.Error(w, "bad signals", http.StatusBadRequest)
					return
				}
				mu.Lock()
				seenTabID = sigs.TabID
				mu.Unlock()

				w.Header().Set("Content-Type", "text/event-stream")
				fl, _ := w.(http.Flusher)
				fmt.Fprintf(w, "event: datastar-patch-elements\ndata: elements <main id=\"dashboard\">in last %s</main>\n\n", sigs.View.Window)
				if fl != nil {
					fl.Flush()
				}
				for {
					select {
					case <-r.Context().Done():
						return
					case win := <-notifyCh:
						// Simulate a concurrent non-matching notify frame before the filter frame.
						fmt.Fprintf(w, "event: datastar-patch-elements\ndata: elements <main id=\"dashboard\">in last 24h</main>\n\n")
						fmt.Fprintf(w, "event: datastar-patch-elements\ndata: elements <main id=\"dashboard\">in last %s</main>\n\n", win)
						if fl != nil {
							fl.Flush()
						}
					}
				}
			case "/filter":
				c, err := r.Cookie(statsSessionCookieName)
				if err != nil || c.Value != "sid-test-1234" {
					http.Error(w, "bad cookie", http.StatusBadRequest)
					return
				}
				var sigs statsClientSignals
				if err := json.UnmarshalRead(r.Body, &sigs); err != nil {
					http.Error(w, "bad json", http.StatusBadRequest)
					return
				}
				mu.Lock()
				wantTab := seenTabID
				mu.Unlock()
				if sigs.TabID != wantTab || sigs.View.Page != "overview" || sigs.View.Window != "1h" {
					http.Error(w, "unexpected filter payload", http.StatusBadRequest)
					return
				}
				notifyCh <- sigs.View.Window
				w.WriteHeader(http.StatusNoContent)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		if err := verifyStatsSSERoundtrip(t.Context(), srv.URL, 3*time.Second); err != nil {
			t.Fatalf("verifyStatsSSERoundtrip failed: %v", err)
		}
		select {
		case <-streamDone:
		case <-time.After(2 * time.Second):
			t.Fatal("expected SSE handler context to cancel cleanly after verifyStatsSSERoundtrip returned")
		}
	})

	t.Run("fails_on_missing_session_cookie", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("<html>no cookie</html>"))
		}))
		defer srv.Close()

		err := verifyStatsSSERoundtrip(t.Context(), srv.URL, 2*time.Second)
		if err == nil || !strings.Contains(err.Error(), statsSessionCookieName) {
			t.Fatalf("expected missing cookie error, got %v", err)
		}
	})
}
