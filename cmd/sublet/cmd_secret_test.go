package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/benalbrecht/sublet/internal/quadlet"
	"github.com/benalbrecht/sublet/internal/secrets"
	"github.com/benalbrecht/sublet/internal/state/statetest"
)

func TestSecretLifecycleAndRedaction(t *testing.T) {
	c, baseDir, runner, stdout, stderr := newTestCLI(t)
	ctx := context.Background()

	// Usage check includes import.
	if err := c.run(ctx, []string{"secret"}); err == nil || !strings.Contains(err.Error(), "import") {
		t.Fatalf("expected secret usage mentioning import, got %v", err)
	}

	const secretVal = "super-sensitive-api-key-999"
	if err := c.run(ctx, []string{"secret", "set", "-a", "myapp", "API_KEY=" + secretVal}); err != nil {
		t.Fatalf("secret set: %v", err)
	}
	if strings.Contains(stdout.String(), secretVal) || strings.Contains(stderr.String(), secretVal) {
		t.Fatalf("secret value leaked in output: stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
	const wantHint = "Staged; run 'sublet redeploy -a myapp' (or 'sublet deploy') to apply."
	if !strings.Contains(stdout.String(), wantHint) {
		t.Fatalf("secret set missing unified staging hint %q:\n%s", wantHint, stdout.String())
	}

	// Invalid pair rejected cleanly before mutating Podman.
	beforeCount := len(runner.SnapshotCmds())
	err := c.run(ctx, []string{"secret", "set", "-a", "myapp", "VALID=1", "MALFORMED_TOKEN"})
	if err == nil {
		t.Fatal("expected error for malformed secret arg")
	}
	if got := len(runner.SnapshotCmds()); got != beforeCount {
		t.Fatalf("expected no podman calls on validation error, got %d new calls", got-beforeCount)
	}

	// Set single secret via --stdin (value never appears in argv or output; single trailing newline stripped).
	stdout.Reset()
	stderr.Reset()
	const stdinSecretVal = "stdin-only-token-line1\nline2"
	c.stdin = strings.NewReader(stdinSecretVal + "\n")
	if err := c.run(ctx, []string{"secret", "set", "--stdin", "-a", "myapp", "STDIN_KEY"}); err != nil {
		t.Fatalf("secret set --stdin: %v", err)
	}
	if strings.Contains(stdout.String(), "stdin-only-token") || strings.Contains(stderr.String(), "stdin-only-token") {
		t.Fatalf("--stdin secret leaked in output: stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
	if !strings.Contains(stdout.String(), wantHint) {
		t.Fatalf("secret set --stdin missing unified staging hint %q:\n%s", wantHint, stdout.String())
	}
	// Verify stored secret name matches exact value with trailing newline stripped.
	wantStdinName, err := secrets.VersionedName("myapp", "STDIN_KEY", secrets.NewSecretValue(stdinSecretVal))
	if err != nil {
		t.Fatal(err)
	}
	stCheck, err := statetest.Open(baseDir)
	if err != nil {
		t.Fatal(err)
	}
	metaCheck, err := stCheck.LoadMeta("myapp")
	_ = stCheck.Close()
	if err != nil {
		t.Fatal(err)
	}
	if got := metaCheck.ActiveSecrets["STDIN_KEY"]; got != wantStdinName {
		t.Fatalf("STDIN_KEY active secret = %q, want %q", got, wantStdinName)
	}
	// --stdin with wrong arg count or non-set subcommand fails cleanly.
	if err := c.run(ctx, []string{"secret", "set", "--stdin", "-a", "myapp", "K1", "K2"}); err == nil {
		t.Fatal("expected error for --stdin with extra positional args")
	}
	if err := c.run(ctx, []string{"secret", "unset", "--stdin", "-a", "myapp", "STDIN_KEY"}); err == nil {
		t.Fatal("expected error for --stdin on secret unset")
	}

	// Import via stdin.
	stdout.Reset()
	c.stdin = strings.NewReader("# comment\nexport DB_URL=postgres://user:topsecret@host/db\n")
	if err := c.run(ctx, []string{"secret", "import", "-a", "myapp"}); err != nil {
		t.Fatalf("secret import: %v", err)
	}
	if strings.Contains(stdout.String(), "topsecret") {
		t.Fatalf("imported secret leaked in stdout: %q", stdout.String())
	}
	if !strings.Contains(stdout.String(), wantHint) {
		t.Fatalf("secret import missing unified staging hint %q:\n%s", wantHint, stdout.String())
	}

	// List shows keys only, never values.
	stdout.Reset()
	if err := c.run(ctx, []string{"secret", "ls", "-a", "myapp"}); err != nil {
		t.Fatalf("secret ls: %v", err)
	}
	if !strings.Contains(stdout.String(), "API_KEY") || !strings.Contains(stdout.String(), "DB_URL") {
		t.Fatalf("secret ls missing keys: %q", stdout.String())
	}
	if strings.Contains(stdout.String(), secretVal) || strings.Contains(stdout.String(), "topsecret") {
		t.Fatalf("secret ls leaked values: %q", stdout.String())
	}

	// Unset.
	stdout.Reset()
	if err := c.run(ctx, []string{"secret", "unset", "-a", "myapp", "API_KEY"}); err != nil {
		t.Fatalf("secret unset: %v", err)
	}
	if !strings.Contains(stdout.String(), "Unset API_KEY") || !strings.Contains(stdout.String(), wantHint) {
		t.Fatalf("unexpected unset output: %q", stdout.String())
	}
}

func TestPhase2SecretsVisibilityAndCodeOnlyRollbackBoundary(t *testing.T) {
	c, baseDir, runner, stdout, stderr := newTestCLI(t)
	ctx := t.Context()

	manifestDir := t.TempDir()
	manifestFile := filepath.Join(manifestDir, "sublet.toml")
	if err := os.WriteFile(manifestFile, []byte(`
app = "demo"
[env]
API_KEY = "${secret:API_KEY}"
KEEP = "${secret:KEEP}"
DROP_ME = "${secret:DROP_ME}"
[[routes]]
port = 3000
domains = ["demo.example.com"]
[web]
healthcheck = "/healthz"
`), 0o600); err != nil {
		t.Fatal(err)
	}

	secA, err := secrets.VersionedName("demo", "API_KEY", secrets.NewSecretValue("secret-val-A"))
	if err != nil {
		t.Fatal(err)
	}
	secB, err := secrets.VersionedName("demo", "API_KEY", secrets.NewSecretValue("secret-val-B"))
	if err != nil {
		t.Fatal(err)
	}
	secC, err := secrets.VersionedName("demo", "API_KEY", secrets.NewSecretValue("secret-val-C"))
	if err != nil {
		t.Fatal(err)
	}

	// Stage A and KEEP before first deploy -> secret ls shows staged, status shows pending.
	if err := c.run(ctx, []string{"secret", "set", "-a", "demo", "API_KEY=secret-val-A", "KEEP=keep-v1", "DROP_ME=drop-v1"}); err != nil {
		t.Fatalf("secret set A: %v", err)
	}
	stdout.Reset()
	if err := c.run(ctx, []string{"secret", "ls", "-a", "demo"}); err != nil {
		t.Fatalf("secret ls undeployed: %v", err)
	}
	if !strings.Contains(stdout.String(), "STATE") || !strings.Contains(stdout.String(), "staged") {
		t.Fatalf("expected staged state in undeployed secret ls:\n%s", stdout.String())
	}
	stdout.Reset()
	if err := c.run(ctx, []string{"status"}); err != nil {
		t.Fatalf("status undeployed: %v", err)
	}
	if !strings.Contains(stdout.String(), "SECRETS") || !strings.Contains(stdout.String(), "3 pending") {
		t.Fatalf("expected 3 pending secrets in undeployed status:\n%s", stdout.String())
	}

	// Deploy v1 and v2 with secret A deployed.
	if err := c.run(ctx, []string{"deploy", "--manifest", manifestFile, "--image", "ghcr.io/org/demo:v1", "-a", "demo"}); err != nil {
		t.Fatalf("deploy v1: %v", err)
	}
	if err := c.run(ctx, []string{"deploy", "--manifest", manifestFile, "--image", "ghcr.io/org/demo:v2", "-a", "demo"}); err != nil {
		t.Fatalf("deploy v2: %v", err)
	}

	// After deploy: secret ls shows deployed and status omits SECRETS column (0 pending).
	stdout.Reset()
	if err := c.run(ctx, []string{"secret", "ls", "-a", "demo"}); err != nil {
		t.Fatalf("secret ls after deploy: %v", err)
	}
	if strings.Contains(stdout.String(), "staged") || !strings.Contains(stdout.String(), "deployed") {
		t.Fatalf("expected all deployed in secret ls:\n%s", stdout.String())
	}
	stdout.Reset()
	if err := c.run(ctx, []string{"status"}); err != nil {
		t.Fatalf("status after deploy: %v", err)
	}
	if strings.Contains(stdout.String(), "SECRETS") || strings.Contains(stdout.String(), "pending") {
		t.Fatalf("expected no pending secrets hint after deploy:\n%s", stdout.String())
	}

	// Stage B (update API_KEY), add NEW_KEY, unset DROP_ME -> verify all 4 states in secret ls and 3 pending in status.
	if err := c.run(ctx, []string{"secret", "set", "-a", "demo", "API_KEY=secret-val-B", "NEW_KEY=new-v1"}); err != nil {
		t.Fatalf("secret set B: %v", err)
	}
	if err := c.run(ctx, []string{"secret", "unset", "-a", "demo", "DROP_ME"}); err != nil {
		t.Fatalf("secret unset DROP_ME: %v", err)
	}
	stdout.Reset()
	if err := c.run(ctx, []string{"secret", "ls", "-a", "demo"}); err != nil {
		t.Fatalf("secret ls mixed: %v", err)
	}
	lsOut := stdout.String()
	for _, want := range []string{"deployed", "staged (updated)", "staged (removed)", "staged (unused)", "NEW_KEY"} {
		if !strings.Contains(lsOut, want) {
			t.Fatalf("expected %q in secret ls output:\n%s", want, lsOut)
		}
	}
	stdout.Reset()
	if err := c.run(ctx, []string{"status"}); err != nil {
		t.Fatalf("status mixed: %v", err)
	}
	// API_KEY (updated) and DROP_ME (removed) are referenced by the active manifest (2 pending); NEW_KEY is staged (unused).
	if !strings.Contains(stdout.String(), "2 pending") {
		t.Fatalf("expected 2 pending in status output:\n%s", stdout.String())
	}

	// Unsetting a secret still referenced by the target release manifest must fail closed on rollback.
	if err := c.run(ctx, []string{"rollback", "-a", "demo"}); err == nil || !strings.Contains(err.Error(), "DROP_ME") {
		t.Fatalf("expected rollback to fail closed when referenced DROP_ME is unset, got: %v", err)
	}
	// Re-set DROP_ME so target release's referenced secrets are satisfied; rollback succeeds and warns on API_KEY + unreferenced NEW_KEY.
	if err := c.run(ctx, []string{"secret", "set", "-a", "demo", "DROP_ME=drop-v2"}); err != nil {
		t.Fatalf("re-set DROP_ME: %v", err)
	}
	stdout.Reset()
	stderr.Reset()
	if err := c.run(ctx, []string{"rollback", "-a", "demo"}); err != nil {
		t.Fatalf("rollback: %v", err)
	}
	warnOut := stderr.String()
	if !strings.Contains(warnOut, "warning:") || !strings.Contains(warnOut, "API_KEY") || !strings.Contains(warnOut, "DROP_ME") || !strings.Contains(warnOut, "NEW_KEY") {
		t.Fatalf("expected rollback secret warning naming API_KEY/DROP_ME/NEW_KEY, got stderr=%q", warnOut)
	}
	if strings.Contains(warnOut, "secret-val-B") || strings.Contains(stdout.String(), "secret-val-B") {
		t.Fatalf("secret value leaked during rollback: stdout=%q stderr=%q", stdout.String(), warnOut)
	}

	b, err := c.backendFactory()
	if err != nil {
		t.Fatal(err)
	}
	st, err := statetest.Open(baseDir)
	if err != nil {
		t.Fatal(err)
	}
	metaAfterRB, err := st.LoadMeta("demo")
	if err != nil {
		t.Fatal(err)
	}
	snapAfterRB, _, err := st.LoadRelease("demo", metaAfterRB.ActiveReleaseID)
	_ = st.Close()
	if err != nil {
		t.Fatal(err)
	}
	if snapAfterRB.Image != "ghcr.io/org/demo:v1" {
		t.Fatalf("rolled-back release image = %q, want ghcr.io/org/demo:v1", snapAfterRB.Image)
	}
	if snapAfterRB.DeployedSecrets["API_KEY"] != secB {
		t.Fatalf("rolled-back release deployed_secrets[API_KEY] = %q, want %q", snapAfterRB.DeployedSecrets["API_KEY"], secB)
	}
	unitAfterRB, err := quadlet.ReadTargetUnit(b.Systemd(), quadlet.WebUnitFile("demo", metaAfterRB.ActiveSlot))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(unitAfterRB), "Image=ghcr.io/org/demo:v1") || !strings.Contains(string(unitAfterRB), secB) {
		t.Fatalf("rolled-back unit should run v1 with secB (%s):\n%s", secB, unitAfterRB)
	}

	// (c) Stage C after rollback, then run _prune and boot reconcile:
	// rendered unit must stay on B, active_secrets must keep C, and neither B nor C may be deleted.
	if err := c.run(ctx, []string{"secret", "set", "-a", "demo", "API_KEY=secret-val-C"}); err != nil {
		t.Fatalf("secret set C: %v", err)
	}
	stdout.Reset()
	if err := c.run(ctx, []string{"_prune", "--role", "runtime"}); err != nil {
		t.Fatalf("_prune runtime: %v", err)
	}
	if !runner.HasSecret(secB) {
		t.Fatalf("deployed secret B (%s) was unexpectedly pruned", secB)
	}
	if !runner.HasSecret(secC) {
		t.Fatalf("staged secret C (%s) was unexpectedly pruned", secC)
	}
	if runner.HasSecret(secA) {
		t.Fatalf("historical secret A (%s) should have been pruned under code-only rollback", secA)
	}

	if err := c.run(ctx, []string{"_reconcile", "--phase", "prestart", "--app", "demo"}); err != nil {
		t.Fatalf("_reconcile prestart: %v", err)
	}
	unitAfterReconcile, err := quadlet.ReadTargetUnit(b.Systemd(), quadlet.WebUnitFile("demo", metaAfterRB.ActiveSlot))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(unitAfterReconcile), secB) || strings.Contains(string(unitAfterReconcile), secC) {
		t.Fatalf("boot reconcile must keep rendered unit on B (%s) and not activate staged C (%s):\n%s", secB, secC, unitAfterReconcile)
	}

	st2, err := statetest.Open(baseDir)
	if err != nil {
		t.Fatal(err)
	}
	metaAfterReconcile, err := st2.LoadMeta("demo")
	_ = st2.Close()
	if err != nil {
		t.Fatal(err)
	}
	if metaAfterReconcile.ActiveSecrets["API_KEY"] != secC {
		t.Fatalf("active_secrets[API_KEY] = %q, want staged C (%q)", metaAfterReconcile.ActiveSecrets["API_KEY"], secC)
	}

	// secret ls and status must reflect staged C vs deployed B.
	stdout.Reset()
	if err := c.run(ctx, []string{"secret", "ls", "-a", "demo"}); err != nil {
		t.Fatalf("secret ls after C: %v", err)
	}
	if !strings.Contains(stdout.String(), "staged (updated)") {
		t.Fatalf("expected API_KEY staged (updated) after setting C:\n%s", stdout.String())
	}
	stdout.Reset()
	if err := c.run(ctx, []string{"status"}); err != nil {
		t.Fatalf("status after C: %v", err)
	}
	if !strings.Contains(stdout.String(), "1 pending") {
		t.Fatalf("expected 1 pending secret in status after setting C:\n%s", stdout.String())
	}

	// Unreadable active release: secret ls must fail closed and status must report unknown (never "-" or omitted).
	activeRelPath := filepath.Join(baseDir, "apps", "demo", "releases", metaAfterReconcile.ActiveReleaseID, "release.json")
	if err := os.Remove(activeRelPath); err != nil {
		t.Fatalf("remove active release.json: %v", err)
	}
	stdout.Reset()
	if err := c.run(ctx, []string{"secret", "ls", "-a", "demo"}); err == nil {
		t.Fatalf("expected secret ls to fail closed when active release is unreadable, got stdout:\n%s", stdout.String())
	}
	stdout.Reset()
	if err := c.run(ctx, []string{"status"}); err != nil {
		t.Fatalf("status with unreadable release: %v", err)
	}
	if !strings.Contains(stdout.String(), "SECRETS") || !strings.Contains(stdout.String(), "unknown") {
		t.Fatalf("expected SECRETS=unknown in status when active release is unreadable:\n%s", stdout.String())
	}
}

func TestParseSecretSetEntriesRejectsInvalidUTF8(t *testing.T) {
	if _, err := parseSecretSetEntries([]string{"API_KEY=super-secret-utf8-canary\xb8val"}, false, nil); err == nil {
		t.Fatal("expected error for invalid UTF-8 in KEY=VALUE")
	} else if strings.Contains(err.Error(), "super-secret-utf8-canary") || strings.Contains(err.Error(), "\xb8") {
		t.Fatalf("KEY=VALUE utf-8 error leaked secret bytes: %v", err)
	}

	if _, err := parseSecretSetEntries([]string{"API_KEY"}, true, strings.NewReader("super-secret-utf8-canary\xb8val\n")); err == nil {
		t.Fatal("expected error for invalid UTF-8 in --stdin")
	} else if strings.Contains(err.Error(), "super-secret-utf8-canary") || strings.Contains(err.Error(), "\xb8") {
		t.Fatalf("--stdin utf-8 error leaked secret bytes: %v", err)
	}

	entries, err := parseSecretSetEntries([]string{"CEDILLA=¸"}, false, nil)
	if err != nil {
		t.Fatalf("valid UTF-8 KEY=VALUE failed: %v", err)
	}
	if len(entries) != 1 || entries[0].Value.Reveal() != "¸" {
		t.Fatalf("unexpected entries: %+v", entries)
	}
}
