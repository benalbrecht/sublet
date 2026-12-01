package backendtest

import (
	"strings"
	"testing"

	"github.com/benalbrecht/sublet/internal/backend"
)

func TestRunnerSecretStoreLifecycle(t *testing.T) {
	r := NewRunner()
	ctx := t.Context()

	if _, err := r.Run(ctx, backend.Cmd{Name: "podman", Args: []string{"secret", "exists", "app_K_1"}}); err == nil {
		t.Fatal("expected exists on missing secret to fail")
	}

	if _, err := r.Run(ctx, backend.Cmd{
		Name:  "podman",
		Args:  []string{"secret", "create", "--label", "sublet.digest=abc123", "app_K_1", "-"},
		Stdin: strings.NewReader("val-1"),
	}); err != nil {
		t.Fatalf("create failed: %v", err)
	}

	if !r.HasSecret("app_K_1") {
		t.Fatal("expected HasSecret true")
	}
	if _, err := r.Run(ctx, backend.Cmd{Name: "podman", Args: []string{"secret", "exists", "app_K_1"}}); err != nil {
		t.Fatalf("exists failed: %v", err)
	}
	res, err := r.Run(ctx, backend.Cmd{Name: "podman", Args: []string{"secret", "inspect", "app_K_1"}})
	if err != nil || !strings.Contains(res.Stdout, `"sublet.digest":"abc123"`) {
		t.Fatalf("inspect = (%q, %v)", res.Stdout, err)
	}
	if _, err := r.Run(ctx, backend.Cmd{Name: "podman", Args: []string{"secret", "rm", "app_K_1"}}); err != nil {
		t.Fatalf("rm failed: %v", err)
	}
	if r.HasSecret("app_K_1") {
		t.Fatal("expected secret removed")
	}
}
