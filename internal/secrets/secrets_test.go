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

type fakeSecretRunner struct {
	existing  map[string]string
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
	case "create":
		b, _ := io.ReadAll(cmd.Stdin)
		if f.createErr != nil {
			return backend.Result{}, fmt.Errorf("%w: %s", f.createErr, string(b))
		}
		f.existing[cmd.Args[2]] = string(b)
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

func TestVersionedSecretsLifecycle(t *testing.T) {
	fr := &fakeSecretRunner{existing: map[string]string{
		"otherapp_TOKEN_11111111": "untouched",
	}}
	b := backend.NewRootless(backend.RootlessConfig{RuntimeUID: 1001, HomeDir: "/home/sublet-runtime", Runner: fr})
	mgr := NewManager(b, fr)
	meta := &state.Meta{App: "myapp", ActiveSecrets: map[string]string{}, SecretUpdated: map[string]string{}}

	v1, prev, err := mgr.Set(t.Context(), meta, "API_KEY", NewSecretValue("super-secret-v1"))
	if err != nil || prev != "" {
		t.Fatalf("Set v1 failed: v1=%q prev=%q err=%v", v1, prev, err)
	}
	// Setting the same value is idempotent and repairs if secret was removed from Podman.
	delete(fr.existing, v1)
	v1Again, prev, err := mgr.Set(t.Context(), meta, "API_KEY", NewSecretValue("super-secret-v1"))
	if err != nil || prev != "" || v1Again != v1 {
		t.Fatalf("idempotent Set failed: v1=%q prev=%q err=%v", v1Again, prev, err)
	}
	if _, ok := fr.existing[v1]; !ok {
		t.Fatal("expected idempotent Set to repair missing podman secret")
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
	if _, ok := fr.existing["otherapp_TOKEN_11111111"]; !ok {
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
