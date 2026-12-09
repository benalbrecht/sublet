package main

import (
	"strings"
	"testing"
)

func TestHelpOutputHidesInternalTerms(t *testing.T) {
	ctx := t.Context()
	forbidden := []string{
		"_build",
		"_server",
		"_prune",
		"_egress-daemon",
		"_egress-sidecar",
		"_o11y-sidecar",
		"_nftables-sync",
		"_egress-probe",
		"_heal-dns",
		"_rejoin-net",
		"_reconcile",
		"Pull=never",
		"sidecar",
	}

	commands := [][]string{
		{"--help"},
		{"init", "--help"},
		{"deploy", "--help"},
		{"redeploy", "--help"},
		{"rollback", "--help"},
		{"stop", "--help"},
		{"start", "--help"},
		{"maintenance", "--help"},
		{"rm", "--help"},
		{"status", "--help"},
		{"logs", "--help"},
		{"history", "--help"},
		{"releases", "--help"},
		{"diagnose", "--help"},
		{"exec", "--help"},
		{"run", "--help"},
		{"secret", "--help"},
		{"secret", "set", "--help"},
		{"secret", "unset", "--help"},
		{"secret", "ls", "--help"},
		{"secret", "import", "--help"},
		{"registry", "--help"},
		{"registry", "login", "--help"},
		{"registry", "logout", "--help"},
		{"egress", "--help"},
		{"egress", "ls", "--help"},
		{"egress", "apply", "--help"},
		{"doctor", "--help"},
		{"manifest", "--help"},
		{"mcp", "--help"},
	}

	for _, args := range commands {
		t.Run(strings.Join(args, "_"), func(t *testing.T) {
			c, _, _, stdout, stderr := newTestCLI(t)
			if err := c.run(ctx, args); err != nil {
				t.Fatalf("sublet %v failed: %v\nstderr:\n%s", args, err, stderr.String())
			}
			out := stdout.String() + stderr.String()
			if strings.TrimSpace(out) == "" {
				t.Fatalf("sublet %v produced empty help output", args)
			}
			for _, term := range forbidden {
				if strings.Contains(out, term) {
					t.Errorf("sublet %v help leaked internal term %q:\n%s", args, term, out)
				}
			}
		})
	}
}

func TestHelpIncludesExpectedGuidance(t *testing.T) {
	ctx := t.Context()
	cases := []struct {
		args  []string
		wants []string
	}{
		{
			args: []string{"mcp", "--help"},
			wants: []string{
				"sublet_status", "sublet_history", "sublet_logs", "sublet_releases",
				"sublet_secret_ls", "sublet_diagnose", "sublet_doctor", "sublet_rollback",
				"sublet_redeploy", "sublet_start", "sublet_stop", "sublet_maintenance",
				"SUBLET_HOST",
			},
		},
		{
			args:  []string{"rm", "--help"},
			wants: []string{"deploys.jsonl", "sublet history"},
		},
		{
			args:  []string{"status", "--help"},
			wants: []string{"app-<name>_<idx>"},
		},
		{
			args:  []string{"diagnose", "--help"},
			wants: []string{"app-<name>_<idx>"},
		},
	}

	for _, tc := range cases {
		t.Run(strings.Join(tc.args, "_"), func(t *testing.T) {
			c, _, _, stdout, stderr := newTestCLI(t)
			if err := c.run(ctx, tc.args); err != nil {
				t.Fatalf("sublet %v failed: %v\nstderr:\n%s", tc.args, err, stderr.String())
			}
			out := stdout.String() + stderr.String()
			for _, want := range tc.wants {
				if !strings.Contains(out, want) {
					t.Errorf("sublet %v help missing %q:\n%s", tc.args, want, out)
				}
			}
		})
	}
}
