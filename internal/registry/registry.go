package registry

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/benalbrecht/sublet/internal/backend"
)

var (
	registryRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.:/_-]{0,252}$`)
	usernameRe = regexp.MustCompile(`^[A-Za-z0-9._@+-]{1,128}$`)
)

// ValidateRegistry validates a container registry hostname (e.g. "ghcr.io", "registry.example.com:5000").
func ValidateRegistry(reg string) error {
	reg = strings.TrimSpace(reg)
	if !registryRe.MatchString(reg) || strings.Contains(reg, "..") {
		return fmt.Errorf("invalid registry %q", reg)
	}
	return nil
}

// ValidateUsername validates a registry login username.
func ValidateUsername(user string) error {
	user = strings.TrimSpace(user)
	if !usernameRe.MatchString(user) || strings.HasPrefix(user, "-") {
		return fmt.Errorf("invalid registry username %q", user)
	}
	return nil
}

// Login authenticates Podman against registry using --password-stdin so credentials
// never appear in process arguments, logs, or errors.
func Login(ctx context.Context, b backend.Backend, runner backend.Runner, registry, username, password string) error {
	if err := ValidateRegistry(registry); err != nil {
		return err
	}
	if err := ValidateUsername(username); err != nil {
		return err
	}
	if password == "" {
		return fmt.Errorf("registry password is empty")
	}
	if runner == nil {
		runner = backend.ExecRunner{}
	}
	if _, err := runner.Run(ctx, backend.Cmd{
		Name:  "podman",
		Args:  []string{"login", "--username", username, "--password-stdin", registry},
		Env:   b.Systemd().Env,
		Stdin: strings.NewReader(password),
	}); err != nil {
		// Never wrap raw password in errors.
		return fmt.Errorf("podman login to %s as %s failed: %s", registry, username, sanitizeErr(err, password))
	}
	return nil
}

// Logout removes stored Podman credentials for registry.
func Logout(ctx context.Context, b backend.Backend, runner backend.Runner, registry string) error {
	if err := ValidateRegistry(registry); err != nil {
		return err
	}
	if runner == nil {
		runner = backend.ExecRunner{}
	}
	if _, err := runner.Run(ctx, backend.Cmd{
		Name: "podman",
		Args: []string{"logout", registry},
		Env:  b.Systemd().Env,
	}); err != nil {
		return fmt.Errorf("podman logout %s failed: %w", registry, err)
	}
	return nil
}

func sanitizeErr(err error, secret string) string {
	msg := err.Error()
	if secret != "" {
		msg = strings.ReplaceAll(msg, secret, "[REDACTED]")
	}
	return msg
}
