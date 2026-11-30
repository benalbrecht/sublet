package manifest

import (
	"fmt"
	"slices"
	"strings"

	"github.com/benalbrecht/sublet/internal/validate"
)

// Command represents a container command in either shell form (TOML string)
// or exec/argv form (TOML string array), matching Dockerfile/Compose conventions:
//   - String ("npm run worker && ..."): runs via ["/bin/sh", "-c", "<string>"]
//   - Array  (["/app", "worker"]):      runs directly without /bin/sh (works on FROM scratch / distroless)
type Command struct {
	Shell string
	Argv  []string
}

// UnmarshalTOML decodes either a TOML string (shell form) or an array of strings (exec form).
func (c *Command) UnmarshalTOML(v any) error {
	switch raw := v.(type) {
	case string:
		s := strings.TrimSpace(raw)
		if err := validate.NoControlChars(s); err != nil {
			return fmt.Errorf("invalid command: %w", err)
		}
		c.Shell = s
		c.Argv = nil
		return nil
	case []any:
		if len(raw) == 0 {
			return fmt.Errorf("command array must not be empty")
		}
		argv := make([]string, len(raw))
		for i, elem := range raw {
			s, ok := elem.(string)
			if !ok {
				return fmt.Errorf("command array element %d must be a string (got %T)", i, elem)
			}
			if err := validate.NoControlChars(s); err != nil {
				return fmt.Errorf("command array element %d: %w", i, err)
			}
			argv[i] = s
		}
		if strings.TrimSpace(argv[0]) == "" {
			return fmt.Errorf("command array executable (element 0) must not be empty")
		}
		c.Shell = ""
		c.Argv = argv
		return nil
	default:
		return fmt.Errorf("command must be a string (shell form) or array of strings (exec form), got %T", v)
	}
}

// IsZero reports whether the command is unset.
func (c Command) IsZero() bool {
	return c.Shell == "" && len(c.Argv) == 0
}

// ExecArgv returns the full argv slice to execute directly (overriding image ENTRYPOINT).
func (c Command) ExecArgv() []string {
	if len(c.Argv) > 0 {
		return slices.Clone(c.Argv)
	}
	if c.Shell != "" {
		return []string{"/bin/sh", "-c", c.Shell}
	}
	return nil
}

// String returns a human-readable summary of the command.
func (c Command) String() string {
	if len(c.Argv) > 0 {
		return strings.Join(c.Argv, " ")
	}
	return c.Shell
}
