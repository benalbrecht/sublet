package build

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/benalbrecht/sublet/internal/backend"
)

type envInspectRunner struct {
	stdout string
	err    error
}

func (r envInspectRunner) Run(_ context.Context, cmd backend.Cmd) (backend.Result, error) {
	if cmd.Name == "podman" && len(cmd.Args) >= 2 && cmd.Args[0] == "image" && cmd.Args[1] == "inspect" {
		if r.err != nil {
			return backend.Result{}, r.err
		}
		return backend.Result{Stdout: r.stdout}, nil
	}
	return backend.Result{}, errors.New("unexpected command")
}

func TestValidateImageEnv(t *testing.T) {
	b := backend.NewRootless(backend.RootlessConfig{RuntimeUID: 1002, HomeDir: t.TempDir()})

	t.Run("accepts key=value and empty value", func(t *testing.T) {
		r := envInspectRunner{stdout: `["PATH=/usr/bin","EMPTY="]` + "\n"}
		if err := ValidateImageEnv(t.Context(), b, r, "localhost/app:v1"); err != nil {
			t.Fatalf("ValidateImageEnv: %v", err)
		}
	})

	t.Run("accepts null or empty list", func(t *testing.T) {
		for _, raw := range []string{"null\n", "[]\n", ""} {
			r := envInspectRunner{stdout: raw}
			if err := ValidateImageEnv(t.Context(), b, r, "localhost/app:v1"); err != nil {
				t.Fatalf("ValidateImageEnv(%q): %v", raw, err)
			}
		}
	})

	t.Run("rejects bare key and wildcard", func(t *testing.T) {
		for _, raw := range []string{
			`["PATH=/usr/bin","SUBLET_ENV_PROBE"]`,
			`["*"]`,
			`[""]`,
		} {
			r := envInspectRunner{stdout: raw}
			err := ValidateImageEnv(t.Context(), b, r, "localhost/app:v1")
			if err == nil || !strings.Contains(err.Error(), "valueless Config.Env entry") {
				t.Fatalf("ValidateImageEnv(%s) = %v, want valueless Config.Env entry error", raw, err)
			}
		}
	})

	t.Run("rejects invalid ref, inspect error, and malformed json", func(t *testing.T) {
		if err := ValidateImageEnv(t.Context(), b, envInspectRunner{}, "-bad"); err == nil {
			t.Fatal("expected error for invalid image ref")
		}
		if err := ValidateImageEnv(t.Context(), b, envInspectRunner{err: errors.New("boom")}, "localhost/app:v1"); err == nil {
			t.Fatal("expected error when inspect fails")
		}
		if err := ValidateImageEnv(t.Context(), b, envInspectRunner{stdout: "{not-json"}, "localhost/app:v1"); err == nil {
			t.Fatal("expected error for malformed json")
		}
	})
}
