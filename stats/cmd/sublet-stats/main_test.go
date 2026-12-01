package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

func TestRunVersionAndValidation(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if err := run(t.Context(), []string{"--version"}, &stdout, &stderr); err != nil {
		t.Fatalf("--version failed: %v", err)
	}
	if !strings.Contains(stdout.String(), "sublet-stats") {
		t.Fatalf("unexpected version output: %q", stdout.String())
	}

	if err := run(t.Context(), []string{"--poll=0s"}, &stdout, &stderr); err == nil {
		t.Fatal("expected error for --poll=0s")
	}
	if err := run(t.Context(), []string{"--cgroup-poll=-1s"}, &stdout, &stderr); err == nil {
		t.Fatal("expected error for negative --cgroup-poll")
	}

	if got := resolveCgroupDir("/custom/cg", -1); got != "/custom/cg" {
		t.Fatalf("resolveCgroupDir explicit = %q", got)
	}
	if got := resolveCgroupDir("", 1005); !strings.Contains(got, "user-1005.slice") {
		t.Fatalf("resolveCgroupDir uid = %q", got)
	}

	t.Setenv("SUBLET_TEST_INT", "42")
	if got := envInt("SUBLET_TEST_INT", 7); got != 42 {
		t.Fatalf("envInt = %d, want 42", got)
	}
	t.Setenv("SUBLET_TEST_INT", "notanint")
	if got := envInt("SUBLET_TEST_INT", 7); got != 7 {
		t.Fatalf("envInt fallback = %d, want 7", got)
	}

	// Clean startup + immediate cancel closes DuckDB cleanly without error.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := run(ctx, []string{
		"--listen=127.0.0.1:0",
		"--db=:memory:",
		"--archive-dir=",
		"--telemetry-dir=" + t.TempDir(),
	}, &stdout, &stderr); err != nil {
		t.Fatalf("run with canceled ctx failed: %v", err)
	}
}
func TestIsLoopbackListenAddrAndNonLoopbackWarning(t *testing.T) {
	for _, addr := range []string{"127.0.0.1:9090", "[::1]:9090", "localhost:9090", "LOCALHOST:8080"} {
		if !isLoopbackListenAddr(addr) {
			t.Errorf("isLoopbackListenAddr(%q) = false, want true", addr)
		}
	}
	for _, addr := range []string{"0.0.0.0:9090", ":9090", "[::]:9090", "192.168.1.50:9090", "bad-addr"} {
		if isLoopbackListenAddr(addr) {
			t.Errorf("isLoopbackListenAddr(%q) = true, want false", addr)
		}
	}

	var stdout, stderr bytes.Buffer
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := run(ctx, []string{
		"--listen=0.0.0.0:0",
		"--db=:memory:",
		"--archive-dir=",
		"--telemetry-dir=" + t.TempDir(),
	}, &stdout, &stderr); err != nil {
		t.Fatalf("run non-loopback with canceled ctx failed: %v", err)
	}
	if !strings.Contains(stderr.String(), "non-loopback") {
		t.Fatalf("expected non-loopback warning in stderr, got: %s", stderr.String())
	}
}
