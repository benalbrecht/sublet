package secrets

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/state"
)

type fakeSecretRunner struct {
	existing map[string]string
	removed  []string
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

func TestVersionedSecretsLifecycle(t *testing.T) {
	fr := &fakeSecretRunner{existing: map[string]string{
		"otherapp_TOKEN_11111111": "untouched",
	}}
	b := backend.NewRootless(backend.RootlessConfig{RuntimeUID: 1001, HomeDir: "/home/sublet-runtime", Runner: fr})
	mgr := NewManager(b, fr)
	meta := &state.Meta{App: "myapp", ActiveSecrets: map[string]string{}, SecretUpdated: map[string]string{}}

	v1, prev, err := mgr.Set(t.Context(), meta, "API_KEY", "super-secret-v1")
	if err != nil || prev != "" {
		t.Fatalf("Set v1 failed: v1=%q prev=%q err=%v", v1, prev, err)
	}
	v2, prev, err := mgr.Set(t.Context(), meta, "API_KEY", "super-secret-v2")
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
}
