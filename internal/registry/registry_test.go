package registry

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/secrets"
)

type fakeRegistryRunner struct {
	cmds      []backend.Cmd
	stdinSeen string
	err       error
}

func (f *fakeRegistryRunner) Run(_ context.Context, cmd backend.Cmd) (backend.Result, error) {
	f.cmds = append(f.cmds, cmd)
	if cmd.Stdin != nil {
		b, _ := io.ReadAll(cmd.Stdin)
		f.stdinSeen = string(b)
	}
	return backend.Result{}, f.err
}

func TestLoginUsesPasswordStdinAndRedactsErrors(t *testing.T) {
	b := backend.NewRootless(backend.RootlessConfig{RuntimeUID: 1001, HomeDir: t.TempDir()})
	fr := &fakeRegistryRunner{}
	pw := secrets.NewSecretValue("ghp_supersecret123")

	// Trims surrounding whitespace via ParseRegistry / ParseUsername before invoking podman.
	if err := Login(t.Context(), b, fr, " ghcr.io ", " octocat ", pw); err != nil {
		t.Fatalf("Login failed: %v", err)
	}
	if len(fr.cmds) != 1 {
		t.Fatalf("expected 1 cmd, got %d", len(fr.cmds))
	}
	joined := strings.Join(fr.cmds[0].Args, " ")
	if joined != "login --username octocat --password-stdin -- ghcr.io" {
		t.Fatalf("unexpected args: %q", joined)
	}
	if strings.Contains(joined, "ghp_supersecret123") {
		t.Fatal("password appeared in command args")
	}
	if fr.stdinSeen != "ghp_supersecret123" {
		t.Fatalf("password not passed on stdin")
	}

	// Verify secret redaction when runner returns an error echoing the token.
	fr.err = errors.New("auth rejected for ghp_supersecret123")
	err := Login(t.Context(), b, fr, "ghcr.io", "octocat", pw)
	if err == nil {
		t.Fatal("expected login error")
	}
	if strings.Contains(err.Error(), "ghp_supersecret123") {
		t.Fatalf("error leaked registry password: %v", err)
	}

	// Verify logout.
	fr.err = nil
	if err := Logout(t.Context(), b, fr, " ghcr.io "); err != nil {
		t.Fatalf("Logout failed: %v", err)
	}
	if got := strings.Join(fr.cmds[len(fr.cmds)-1].Args, " "); got != "logout -- ghcr.io" {
		t.Fatalf("unexpected logout args: %q", got)
	}

	// Reject bad registry / username / empty password.
	for _, bad := range []string{"-flag", "ghcr.io;rm -rf /", "", "../bad"} {
		if err := ValidateRegistry(bad); err == nil {
			t.Errorf("expected ValidateRegistry(%q) error", bad)
		}
	}
	if err := ValidateUsername("-bad"); err == nil {
		t.Error("expected ValidateUsername(-bad) error")
	}
	if err := Login(t.Context(), b, fr, "ghcr.io", "octocat", secrets.NewSecretValue("")); err == nil {
		t.Error("expected empty password error")
	}
}
