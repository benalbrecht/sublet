package doctor

import (
	"cmp"
	"context"
	"fmt"
	"strings"

	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/o11y"
)

func (d *Doctor) checkO11y(ctx context.Context) CheckResult {
	sockPath := cmp.Or(d.O11ySocketPath, o11y.DefaultSocketPath)
	res, err := d.Runner.Run(ctx, backend.Cmd{Name: "systemctl", Args: []string{"is-active", "sublet-stats.service"}})
	statsActive := err == nil && strings.TrimSpace(res.Stdout) == "active"

	if _, statErr := d.Stat(sockPath); statErr == nil {
		if statsActive {
			return CheckResult{
				Name:    "o11y-collector",
				Status:  StatusOK,
				Message: fmt.Sprintf("sublet-stats.service active and listening on %s", sockPath),
			}
		}
		return CheckResult{
			Name:    "o11y-collector",
			Status:  StatusWarn,
			Message: fmt.Sprintf("%s exists but sublet-stats.service is not active", sockPath),
			Hint:    "run `sudo systemctl enable --now sublet-stats.service`",
		}
	}

	if statsActive {
		return CheckResult{
			Name:    "o11y-collector",
			Status:  StatusWarn,
			Message: fmt.Sprintf("sublet-stats.service is active but %s is not present (O11y UDS disabled or upgrading)", sockPath),
			Hint:    "ensure sublet-stats.service binds /run/sublet-o11y and --o11y-sock is enabled",
		}
	}

	return CheckResult{
		Name:    "o11y-collector",
		Status:  StatusOK,
		Message: "sublet-stats.service not active (optional [telemetry] O11y sidecar unavailable)",
	}
}
