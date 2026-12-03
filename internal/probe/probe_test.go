package probe_test

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/benalbrecht/sublet/internal/probe"
)

func TestLoopbackProbeRedirectPolicyAndPinning(t *testing.T) {
	var redirectTargetHits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		redirectTargetHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()

	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redir" {
			http.Redirect(w, r, target.URL, http.StatusFound)
			return
		}
		w.WriteHeader(status)
	}))
	defer srv.Close()

	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil {
		t.Fatal(err)
	}

	c := probe.NewLoopbackClient(port, nil, true)
	code, _, ok, err := probe.HTTPOnce(t.Context(), c, probe.LoopbackURL(port, "/health"), true)
	if err != nil || !ok || code != http.StatusOK {
		t.Fatalf("200 probe = (code=%d ok=%v err=%v), want 200/true/nil", code, ok, err)
	}

	status = http.StatusNoContent
	if code, _, ok, err := probe.HTTPOnce(t.Context(), c, probe.LoopbackURL(port, "/health"), false); err != nil || !ok || code != http.StatusNoContent {
		t.Fatalf("204 probe = (code=%d ok=%v err=%v), want 204/true/nil", code, ok, err)
	}

	status = http.StatusServiceUnavailable
	if code, _, ok, err := probe.HTTPOnce(t.Context(), c, probe.LoopbackURL(port, "/health"), true); err == nil || ok || code != http.StatusServiceUnavailable || !strings.Contains(err.Error(), "GET /health returned HTTP 503") {
		t.Fatalf("503 probe = (code=%d ok=%v err=%v), want 503/false with status diagnostic", code, ok, err)
	}

	injected := &http.Client{}
	cInjected := probe.NewLoopbackClient(port, injected, false)

	// Default policy (allowRedirect=true): 3xx is healthy without following the redirect.
	code, _, ok, err = probe.HTTPOnce(t.Context(), cInjected, srv.URL+"/redir", true)
	if err != nil || !ok || code != http.StatusFound {
		t.Fatalf("302 probe (allowRedirect=true) = (code=%d ok=%v err=%v), want 302/true/nil", code, ok, err)
	}

	// Strict policy (allowRedirect=false): 3xx fails with Location header and actionable hint.
	code, _, ok, err = probe.HTTPOnce(t.Context(), cInjected, srv.URL+"/redir", false)
	if err == nil || ok || code != http.StatusFound {
		t.Fatalf("302 probe (allowRedirect=false) = (code=%d ok=%v err=%v), want 302/false/error", code, ok, err)
	}
	wantDiag := "GET /redir returned 302 -> " + target.URL + "; set [web] healthcheck or remove healthcheck_allow_redirect = false"
	if err.Error() != wantDiag {
		t.Fatalf("302 error = %q, want %q", err.Error(), wantDiag)
	}
	if redirectTargetHits.Load() != 0 {
		t.Fatalf("redirect target was contacted %d times (expected 0)", redirectTargetHits.Load())
	}
	if injected.CheckRedirect != nil {
		t.Fatal("NewLoopbackClient mutated caller's injected *http.Client")
	}

	status = http.StatusOK
	code, _, ok, err = probe.HTTPOnce(t.Context(), c, "http://169.254.169.254:80/health", true)
	if err != nil || !ok || code != http.StatusOK {
		t.Fatalf("pinned loopback dialer did not pin to 127.0.0.1:%d: code=%d ok=%v err=%v", port, code, ok, err)
	}
}
