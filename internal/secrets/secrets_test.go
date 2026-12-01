package secrets

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/state"
)

type storedSecret struct {
	value  string
	labels map[string]string
}

type fakeSecretRunner struct {
	existing  map[string]storedSecret
	removed   []string
	createErr error
}

func (f *fakeSecretRunner) Run(_ context.Context, cmd backend.Cmd) (backend.Result, error) {
	if cmd.Name != "podman" || len(cmd.Args) < 2 || cmd.Args[0] != "secret" {
		return backend.Result{}, errors.New("unexpected command")
	}
	switch cmd.Args[1] {
	case "exists":
		if _, ok := f.existing[cmd.Args[2]]; ok {
			return backend.Result{}, nil
		}
		return backend.Result{}, errors.New("not found")
	case "inspect":
		entry, ok := f.existing[cmd.Args[2]]
		if !ok {
			return backend.Result{}, errors.New("not found")
		}
		payload, err := json.Marshal([]secretInspectEntry{{
			Spec: struct {
				Labels map[string]string `json:"Labels"`
			}{Labels: entry.labels},
		}})
		if err != nil {
			return backend.Result{}, err
		}
		return backend.Result{Stdout: string(payload)}, nil
	case "create":
		b, _ := io.ReadAll(cmd.Stdin)
		if f.createErr != nil {
			return backend.Result{}, fmt.Errorf("%w: %s", f.createErr, string(b))
		}
		labels := map[string]string{}
		var name string
		for i := 2; i < len(cmd.Args); i++ {
			if cmd.Args[i] == "--label" && i+1 < len(cmd.Args) {
				i++
				if k, v, ok := strings.Cut(cmd.Args[i], "="); ok {
					labels[k] = v
				}
				continue
			}
			if cmd.Args[i] != "-" && name == "" {
				name = cmd.Args[i]
			}
		}
		f.existing[name] = storedSecret{value: string(b), labels: labels}
		return backend.Result{}, nil
	case "ls":
		var names []string
		for k := range f.existing {
			names = append(names, k)
		}
		slices.Sort(names)
		return backend.Result{Stdout: strings.Join(names, "\n") + "\n"}, nil
	case "rm":
		delete(f.existing, cmd.Args[2])
		f.removed = append(f.removed, cmd.Args[2])
		return backend.Result{}, nil
	}
	return backend.Result{}, errors.New("unknown subcommand")
}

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
	fr := &fakeSecretRunner{existing: map[string]storedSecret{
		"otherapp_TOKEN_1111111111111111": {value: "untouched"},
	}}
	b := backend.NewRootless(backend.RootlessConfig{RuntimeUID: 1001, HomeDir: "/home/sublet-runtime", Runner: fr})
	mgr := NewManager(b, fr)
	meta := &state.Meta{App: "myapp", ActiveSecrets: map[string]string{}, SecretUpdated: map[string]string{}}

	v1, prev, err := mgr.Set(t.Context(), meta, "API_KEY", NewSecretValue("super-secret-v1"))
	if err != nil || prev != "" {
		t.Fatalf("Set v1 failed: v1=%q prev=%q err=%v", v1, prev, err)
	}
	if fr.existing[v1].labels[DigestLabel] == "" {
		t.Fatalf("expected %s label on created secret %q", DigestLabel, v1)
	}

	// Idempotent Set against existing secret verifies sublet.digest label and succeeds.
	v1Hit, prev, err := mgr.Set(t.Context(), meta, "API_KEY", NewSecretValue("super-secret-v1"))
	if err != nil || prev != "" || v1Hit != v1 {
		t.Fatalf("idempotent Set on existing labeled secret failed: v1=%q prev=%q err=%v", v1Hit, prev, err)
	}

	// Fail closed if existing secret is missing sublet.digest label (no unlabeled fallback).
	fr.existing[v1] = storedSecret{value: "super-secret-v1", labels: nil}
	if _, _, err := mgr.Set(t.Context(), meta, "API_KEY", NewSecretValue("super-secret-v1")); err == nil {
		t.Fatal("expected Set to fail closed when existing secret lacks sublet.digest label")
	}

	// Fail closed if existing secret has mismatched sublet.digest label (collision or tampering).
	fr.existing[v1] = storedSecret{value: "tampered", labels: map[string]string{DigestLabel: strings.Repeat("0", 64)}}
	if _, _, err := mgr.Set(t.Context(), meta, "API_KEY", NewSecretValue("super-secret-v1")); err == nil || strings.Contains(err.Error(), "super-secret-v1") {
		t.Fatalf("expected redacted digest-mismatch error, got: %v", err)
	}

	// Setting the same value repairs cleanly when the secret was deleted from Podman.
	delete(fr.existing, v1)
	v1Again, prev, err := mgr.Set(t.Context(), meta, "API_KEY", NewSecretValue("super-secret-v1"))
	if err != nil || prev != "" || v1Again != v1 {
		t.Fatalf("repair Set failed: v1=%q prev=%q err=%v", v1Again, prev, err)
	}
	if _, ok := fr.existing[v1]; !ok {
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
	if _, ok := fr.existing["otherapp_TOKEN_1111111111111111"]; !ok {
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
	fr.createErr = errors.New("podman error")
	_, _, err = mgr.Set(t.Context(), meta, "NEW_KEY", NewSecretValue("do-not-leak-me"))
	if err == nil || strings.Contains(err.Error(), "do-not-leak-me") {
		t.Fatalf("expected redacted error, got %v", err)
	}
}
