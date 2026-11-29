package registry

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/secrets"
)

var (
	registryRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.:/_-]{0,252}$`)
	usernameRe = regexp.MustCompile(`^[A-Za-z0-9._@+-]{1,128}$`)
)

// Registry is a parsed, trimmed, validated OCI registry hostname/prefix.
type Registry string

// Username is a parsed, trimmed, validated OCI registry username.
type Username string

// ParseRegistry normalizes and validates a container registry hostname (e.g. "ghcr.io", "registry.example.com:5000").
func ParseRegistry(raw string) (Registry, error) {
	reg := strings.TrimSpace(raw)
	if !registryRe.MatchString(reg) || strings.Contains(reg, "..") {
		return "", fmt.Errorf("invalid registry %q", raw)
	}
	return Registry(reg), nil
}

// ValidateRegistry validates a container registry hostname.
func ValidateRegistry(reg string) error {
	_, err := ParseRegistry(reg)
	return err
}

// ParseUsername normalizes and validates a registry login username.
func ParseUsername(raw string) (Username, error) {
	user := strings.TrimSpace(raw)
	if !usernameRe.MatchString(user) || strings.HasPrefix(user, "-") {
		return "", fmt.Errorf("invalid registry username %q", raw)
	}
	return Username(user), nil
}

// ValidateUsername validates a registry login username.
func ValidateUsername(user string) error {
	_, err := ParseUsername(user)
	return err
}

// Login authenticates Podman against registry using --password-stdin so credentials
// never appear in process arguments, logs, or errors.
func Login(ctx context.Context, b backend.Backend, runner backend.Runner, rawRegistry, rawUsername string, password secrets.SecretValue) error {
	reg, err := ParseRegistry(rawRegistry)
	if err != nil {
		return err
	}
	user, err := ParseUsername(rawUsername)
	if err != nil {
		return err
	}
	if password.IsEmpty() {
		return fmt.Errorf("registry password is empty")
	}
	if runner == nil {
		runner = backend.ExecRunner{}
	}
	if _, err := runner.Run(ctx, backend.Cmd{
		Name:  "podman",
		Args:  []string{"login", "--username", string(user), "--password-stdin", "--", string(reg)},
		Env:   b.Systemd().Env,
		Stdin: strings.NewReader(password.Reveal()),
	}); err != nil {
		// Never wrap raw password in errors.
		return fmt.Errorf("podman login to %s as %s failed: %s", reg, user, sanitizeErr(err, password))
	}
	return nil
}

// Logout removes stored Podman credentials for registry.
func Logout(ctx context.Context, b backend.Backend, runner backend.Runner, rawRegistry string) error {
	reg, err := ParseRegistry(rawRegistry)
	if err != nil {
		return err
	}
	if runner == nil {
		runner = backend.ExecRunner{}
	}
	if _, err := runner.Run(ctx, backend.Cmd{
		Name: "podman",
		Args: []string{"logout", "--", string(reg)},
		Env:  b.Systemd().Env,
	}); err != nil {
		return fmt.Errorf("podman logout %s failed: %w", reg, err)
	}
	return nil
}

func sanitizeErr(err error, secret secrets.SecretValue) string {
	msg := err.Error()
	if raw := secret.Reveal(); raw != "" {
		msg = strings.ReplaceAll(msg, raw, "[REDACTED]")
	}
	return msg
}
