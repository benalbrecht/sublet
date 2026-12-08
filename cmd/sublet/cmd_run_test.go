package main

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/benalbrecht/sublet/internal/backend"
)

func TestRunServiceCLIAndRemoteForwarding(t *testing.T) {
	ctx := t.Context()

	// 1. parseRunArgs allows omitted -- <cmd> for cron:<name> and worker:<name>,
	//    rejects omitted -- <cmd> for web/default, and rejects --entrypoint "" without -- <cmd>.
	if _, _, err := parseRunArgs("cron:backup", nil, nil); err != nil {
		t.Fatalf("parseRunArgs cron:backup omitted cmd failed: %v", err)
	}
	if _, _, err := parseRunArgs("worker:queue", nil, nil); err != nil {
		t.Fatalf("parseRunArgs worker:queue omitted cmd failed: %v", err)
	}
	if _, _, err := parseRunArgs("", nil, nil); err == nil {
		t.Fatal("expected error for default web with omitted cmd")
	}
	if _, _, err := parseRunArgs("web", nil, nil); err == nil {
		t.Fatal("expected error for web with omitted cmd")
	}
	emptyEP := ""
	if _, _, err := parseRunArgs("cron:backup", &emptyEP, nil); err == nil {
		t.Fatal("expected error for cron:backup with --entrypoint \"\" and no cmd")
	}
	if _, _, err := parseRunArgs("addon:db", nil, []string{"--", "id"}); err == nil {
		t.Fatal("expected error for invalid service selector addon:db")
	}

	// 2. Remote forwarding preserves --service and allows omitted -- <cmd> for cron:<name>.
	c, _, _, _, _ := newTestCLI(t)
	var forwarded []backend.Cmd
	c.passthrough = func(_ context.Context, cmd backend.Cmd) error {
		forwarded = append(forwarded, cmd)
		return nil
	}
	if err := c.run(ctx, []string{"run", "--host", "prod.example.com", "-a", "myapp", "--service", "cron:backup"}); err != nil {
		t.Fatalf("remote sublet run --service cron:backup failed: %v", err)
	}
	if len(forwarded) != 1 {
		t.Fatalf("expected 1 forwarded SSH command, got %d", len(forwarded))
	}
	joined := strings.Join(forwarded[0].Args, " ")
	if !strings.Contains(joined, "--service") || !strings.Contains(joined, "cron:backup") || !slices.Contains(forwarded[0].Args, "sublet-runtime@prod.example.com") {
		t.Fatalf("expected --service cron:backup forwarded to sublet-runtime@prod.example.com, got %v", forwarded[0].Args)
	}
}
