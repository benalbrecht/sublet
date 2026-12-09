package build

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/benalbrecht/sublet/internal/backend"
)

// ValidateImageEnv inspects an image's Config.Env via `podman image inspect` and
// rejects any valueless entry (lacking `=`, such as bare keys or `*`).
// In Podman/OCI runtimes, valueless Config.Env entries inherit the matching
// variable from Podman's own host environment (CVE-2026-57231).
func ValidateImageEnv(ctx context.Context, b backend.Backend, runner backend.Runner, image string) error {
	if err := ValidateImageRef(image); err != nil {
		return err
	}
	if runner == nil {
		runner = backend.ExecRunner{}
	}
	res, err := runner.Run(ctx, backend.Cmd{
		Name: "podman",
		Args: []string{"image", "inspect", "--format", "{{json .Config.Env}}", "--", image},
		Env:  b.Systemd().Env,
	})
	if err != nil {
		return fmt.Errorf("inspect image env for %q: %w", image, err)
	}
	raw := strings.TrimSpace(res.Stdout)
	if raw == "" || raw == "null" || raw == "[]" {
		return nil
	}
	var env []string
	if err := json.Unmarshal([]byte(raw), &env); err != nil {
		return fmt.Errorf("parse image env for %q: %w", image, err)
	}
	for _, entry := range env {
		if !strings.Contains(entry, "=") {
			return fmt.Errorf("image %q has valueless Config.Env entry %q (disallowed for host env isolation)", image, entry)
		}
	}
	return nil
}
