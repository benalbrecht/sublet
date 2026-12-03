package secrets

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/backend/backendtest"
	"github.com/benalbrecht/sublet/internal/state"
)

func TestSecretValueRedaction(t *testing.T) {
	sv := NewSecretValue("top-secret-token")
	if sv.String() != "[REDACTED]" || fmt.Sprintf("%v", sv) != "[REDACTED]" || fmt.Sprintf("%#v", sv) != "[REDACTED]" {
		t.Fatalf("SecretValue leaked in fmt: %q / %#v", sv.String(), sv)
	}
	if sv.LogValue().String() != "[REDACTED]" {
		t.Fatalf("SecretValue leaked in slog: %q", sv.LogValue().String())
	}
	if _, err := json.Marshal(sv); err == nil {
		t.Fatal("expected JSON marshal of SecretValue to fail")
	}
	if sv.Reveal() != "top-secret-token" {
		t.Fatalf("Reveal returned wrong value")
	}
}

func TestVersionedNameDomainSeparated16Hex(t *testing.T) {
	sv := NewSecretValue("shared-secret-value")
	n1, err := VersionedName("app-a", "API_KEY", sv)
	if err != nil {
		t.Fatal(err)
	}
	n2, err := VersionedName("app-b", "API_KEY", sv)
	if err != nil {
		t.Fatal(err)
	}
	n3, err := VersionedName("app-a", "OTHER_KEY", sv)
	if err != nil {
		t.Fatal(err)
	}

	s1 := strings.TrimPrefix(n1, "app-a_API_KEY_")
	s2 := strings.TrimPrefix(n2, "app-b_API_KEY_")
	s3 := strings.TrimPrefix(n3, "app-a_OTHER_KEY_")
	if len(s1) != 16 || len(s2) != 16 || len(s3) != 16 {
		t.Fatalf("expected 16-hex suffix, got %q / %q / %q", s1, s2, s3)
	}
	if s1 == s2 || s1 == s3 || s2 == s3 {
		t.Fatalf("expected domain-separated digests to differ across (app, key): %q / %q / %q", s1, s2, s3)
	}
}

func TestVersionedSecretsLifecycleAndStrictDigestVerification(t *testing.T) {
	fr := backendtest.NewRunner()
	fr.SeedSecret("otherapp_TOKEN_1111111111111111", "untouched", nil)
	b := backend.NewRootless(backend.RootlessConfig{RuntimeUID: 1001, HomeDir: "/home/sublet-runtime", Runner: fr})
	mgr := NewManager(b, fr)
	meta := &state.Meta{App: "myapp", ActiveSecrets: map[string]string{}, SecretUpdated: map[string]string{}}

	v1, prev, err := mgr.Set(t.Context(), meta, "API_KEY", NewSecretValue("super-secret-v1"))
	if err != nil || prev != "" {
		t.Fatalf("Set v1 failed: v1=%q prev=%q err=%v", v1, prev, err)
	}
	if sec, ok := fr.GetSecret(v1); !ok || sec.Labels[DigestLabel] == "" {
		t.Fatalf("expected %s label on created secret %q", DigestLabel, v1)
	}

	// Idempotent Set against existing secret verifies sublet.digest label and succeeds.
	v1Hit, prev, err := mgr.Set(t.Context(), meta, "API_KEY", NewSecretValue("super-secret-v1"))
	if err != nil || prev != "" || v1Hit != v1 {
		t.Fatalf("idempotent Set on existing labeled secret failed: v1=%q prev=%q err=%v", v1Hit, prev, err)
	}

	// Fail closed if existing secret is missing sublet.digest label (no unlabeled fallback).
	fr.SeedSecret(v1, "super-secret-v1", nil)
	if _, _, err := mgr.Set(t.Context(), meta, "API_KEY", NewSecretValue("super-secret-v1")); err == nil {
		t.Fatal("expected Set to fail closed when existing secret lacks sublet.digest label")
	}

	// Fail closed if existing secret has mismatched sublet.digest label (collision or tampering).
	fr.SeedSecret(v1, "tampered", map[string]string{DigestLabel: strings.Repeat("0", 64)})
	if _, _, err := mgr.Set(t.Context(), meta, "API_KEY", NewSecretValue("super-secret-v1")); err == nil || strings.Contains(err.Error(), "super-secret-v1") {
		t.Fatalf("expected redacted digest-mismatch error, got: %v", err)
	}

	// Setting the same value repairs cleanly when the secret was deleted from Podman.
	fr.DeleteSecret(v1)
	v1Again, prev, err := mgr.Set(t.Context(), meta, "API_KEY", NewSecretValue("super-secret-v1"))
	if err != nil || prev != "" || v1Again != v1 {
		t.Fatalf("repair Set failed: v1=%q prev=%q err=%v", v1Again, prev, err)
	}
	if !fr.HasSecret(v1) {
		t.Fatal("expected repair Set to recreate missing podman secret")
	}

	v2, prev, err := mgr.Set(t.Context(), meta, "API_KEY", NewSecretValue("super-secret-v2"))
	if err != nil || prev != v1 || v2 == v1 {
		t.Fatalf("Set v2 failed: v2=%q prev=%q err=%v", v2, prev, err)
	}

	// List must never expose secret values.
	listed := mgr.List(meta)
	if len(listed) != 1 || listed[0].Key != "API_KEY" || listed[0].SecretName != v2 {
		t.Fatalf("unexpected List output: %+v", listed)
	}

	// PruneUnused removes v1 while keeping v2 and otherapp's secret.
	pruned, err := mgr.PruneUnused(t.Context(), meta)
	if err != nil {
		t.Fatalf("PruneUnused failed: %v", err)
	}
	if !slices.Equal(pruned, []string{v1}) {
		t.Fatalf("expected pruned=[%s], got %v", v1, pruned)
	}
	if !fr.HasSecret("otherapp_TOKEN_1111111111111111") {
		t.Fatal("otherapp secret was unexpectedly removed")
	}

	// Unset removes key from meta and returns previous secret name.
	if _, err := mgr.Unset(meta, "BAD-KEY"); err == nil {
		t.Fatal("expected Unset error for invalid key")
	}
	unsetPrev, err := mgr.Unset(meta, "API_KEY")
	if err != nil || unsetPrev != v2 || len(meta.ActiveSecrets) != 0 {
		t.Fatalf("Unset failed: prev=%q err=%v active=%v", unsetPrev, err, meta.ActiveSecrets)
	}

	// Error redaction when podman secret create echoes raw value.
	fr.SecretCreateErr = errors.New("podman error")
	_, _, err = mgr.Set(t.Context(), meta, "NEW_KEY", NewSecretValue("do-not-leak-me"))
	if err == nil || strings.Contains(err.Error(), "do-not-leak-me") {
		t.Fatalf("expected redacted error, got %v", err)
	}
}

func TestStatusListAndDiffKeys(t *testing.T) {
	meta := &state.Meta{
		App: "myapp",
		ActiveSecrets: map[string]string{
			"KEEP":    "myapp_KEEP_1111111111111111",
			"UPDATED": "myapp_UPDATED_2222222222222222",
			"ADDED":   "myapp_ADDED_3333333333333333",
		},
		SecretUpdated: map[string]string{
			"KEEP":    "2026-01-01T00:00:00Z",
			"UPDATED": "2026-01-02T00:00:00Z",
			"ADDED":   "2026-01-03T00:00:00Z",
		},
	}
	deployed := map[string]string{
		"KEEP":    "myapp_KEEP_1111111111111111",
		"UPDATED": "myapp_UPDATED_1111111111111111",
		"REMOVED": "myapp_REMOVED_4444444444444444",
	}

	got := StatusList(meta, deployed)
	want := []KeyStatus{
		{Key: "ADDED", SecretName: "myapp_ADDED_3333333333333333", UpdatedAt: "2026-01-03T00:00:00Z", State: StateStaged},
		{Key: "KEEP", SecretName: "myapp_KEEP_1111111111111111", UpdatedAt: "2026-01-01T00:00:00Z", State: StateDeployed},
		{Key: "REMOVED", SecretName: "", UpdatedAt: "", State: StateStagedRemoved},
		{Key: "UPDATED", SecretName: "myapp_UPDATED_2222222222222222", UpdatedAt: "2026-01-02T00:00:00Z", State: StateStagedUpdated},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("StatusList:\ngot  %+v\nwant %+v", got, want)
	}

	diff := DiffKeys(meta.ActiveSecrets, deployed)
	wantDiff := []string{"ADDED", "REMOVED", "UPDATED"}
	if !slices.Equal(diff, wantDiff) {
		t.Fatalf("DiffKeys = %v, want %v", diff, wantDiff)
	}

	// Undeployed app (nil deployedSecrets): every active key is staged.
	undeployed := StatusList(&state.Meta{
		App:           "myapp",
		ActiveSecrets: map[string]string{"A": "myapp_A_1"},
	}, nil)
	if len(undeployed) != 1 || undeployed[0].State != StateStaged {
		t.Fatalf("expected single staged key for undeployed app, got %+v", undeployed)
	}

	// All secrets unset while still deployed: still surfaces staged (removed).
	allRemoved := StatusList(&state.Meta{App: "myapp"}, map[string]string{"OLD": "myapp_OLD_1"})
	if len(allRemoved) != 1 || allRemoved[0].Key != "OLD" || allRemoved[0].State != StateStagedRemoved {
		t.Fatalf("expected staged (removed) key when all secrets unset, got %+v", allRemoved)
	}
}
