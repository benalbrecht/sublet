package manifest

import (
	"fmt"
	"slices"
	"strings"
	"unicode"

	"github.com/benalbrecht/sublet/internal/validate"
)

// Command represents a container CMD override in Compose/Docker semantics:
//   - String ("/app/server --port 8080"): word-split into argv (no implicit /bin/sh -c)
//   - Array  (["/app", "worker"]):        exact argv slice
//
// Command replaces image CMD (Quadlet Exec=) and preserves image ENTRYPOINT unless
// an explicit Entrypoint override is also provided.
type Command struct {
	Argv []string
}

// Entrypoint represents an optional container ENTRYPOINT override in Compose/Docker semantics:
//   - Omitted (Set=false):               preserves image ENTRYPOINT
//   - Empty string "" or empty array []: clears image ENTRYPOINT (Set=true, Clear=true)
//   - Non-empty string or array:         replaces image ENTRYPOINT with the parsed argv
type Entrypoint struct {
	Set   bool
	Clear bool
	Argv  []string
}

// UnmarshalTOML decodes either a TOML string (word-split into argv) or a non-empty array of strings.
func (c *Command) UnmarshalTOML(v any) error {
	switch raw := v.(type) {
	case string:
		if err := validate.NoControlChars(raw); err != nil {
			return fmt.Errorf("invalid command: %w", err)
		}
		s := strings.TrimSpace(raw)
		if s == "" {
			c.Argv = nil
			return nil
		}
		argv, err := SplitCommandArgs(s)
		if err != nil {
			return fmt.Errorf("invalid command: %w", err)
		}
		c.Argv = argv
		return nil
	case []any:
		argv, err := parseStringArgv("command", raw, false)
		if err != nil {
			return err
		}
		c.Argv = argv
		return nil
	default:
		return fmt.Errorf("command must be a string or array of strings, got %T", v)
	}
}

// IsZero reports whether the command is unset.
func (c Command) IsZero() bool {
	return len(c.Argv) == 0
}

// Args returns a copy of the parsed command argv slice.
func (c Command) Args() []string {
	return slices.Clone(c.Argv)
}

// String returns a human-readable summary of the command.
func (c Command) String() string {
	return strings.Join(c.Argv, " ")
}

// UnmarshalTOML decodes an optional entrypoint as a string ("" clears, non-empty word-splits)
// or array of strings ([] clears, non-empty sets exact argv).
func (e *Entrypoint) UnmarshalTOML(v any) error {
	switch raw := v.(type) {
	case string:
		ep, err := ParseEntrypointString(raw)
		if err != nil {
			return err
		}
		*e = ep
		return nil
	case []any:
		if len(raw) == 0 {
			*e = Entrypoint{Set: true, Clear: true}
			return nil
		}
		argv, err := parseStringArgv("entrypoint", raw, false)
		if err != nil {
			return err
		}
		*e = Entrypoint{Set: true, Argv: argv}
		return nil
	default:
		return fmt.Errorf("entrypoint must be a string or array of strings, got %T", v)
	}
}

// ParseEntrypointString parses an explicit entrypoint flag/TOML string value.
// An empty or whitespace-only string clears the image ENTRYPOINT.
func ParseEntrypointString(raw string) (Entrypoint, error) {
	if err := validate.NoControlChars(raw); err != nil {
		return Entrypoint{}, fmt.Errorf("invalid entrypoint: %w", err)
	}
	s := strings.TrimSpace(raw)
	if s == "" {
		return Entrypoint{Set: true, Clear: true}, nil
	}
	argv, err := SplitCommandArgs(s)
	if err != nil {
		return Entrypoint{}, fmt.Errorf("invalid entrypoint: %w", err)
	}
	return Entrypoint{Set: true, Argv: argv}, nil
}

// IsSet reports whether entrypoint was explicitly configured (including cleared via "").
func (e Entrypoint) IsSet() bool { return e.Set }

// IsCleared reports whether entrypoint was explicitly cleared via "" or [].
func (e Entrypoint) IsCleared() bool { return e.Set && e.Clear }

// Args returns a copy of the parsed entrypoint argv slice (nil when unset or cleared).
func (e Entrypoint) Args() []string { return slices.Clone(e.Argv) }

func parseStringArgv(field string, raw []any, allowEmpty bool) ([]string, error) {
	if len(raw) == 0 {
		if allowEmpty {
			return nil, nil
		}
		return nil, fmt.Errorf("%s array must not be empty", field)
	}
	argv := make([]string, len(raw))
	for i, elem := range raw {
		s, ok := elem.(string)
		if !ok {
			return nil, fmt.Errorf("%s array element %d must be a string (got %T)", field, i, elem)
		}
		if err := validate.NoControlChars(s); err != nil {
			return nil, fmt.Errorf("%s array element %d: %w", field, i, err)
		}
		argv[i] = s
	}
	if strings.TrimSpace(argv[0]) == "" {
		if field == "entrypoint" {
			return nil, fmt.Errorf("%s array executable (element 0) must not be empty; to clear the image ENTRYPOINT, use entrypoint = [] or entrypoint = \"\"", field)
		}
		return nil, fmt.Errorf("%s array executable (element 0) must not be empty", field)
	}
	return argv, nil
}

// SplitCommandArgs splits a Compose-style command string into argv tokens using
// POSIX shell quoting rules ('...', "...", and backslash escapes) without invoking a shell.
func SplitCommandArgs(s string) ([]string, error) {
	var (
		args     []string
		cur      strings.Builder
		hasToken bool
		inSingle bool
		inDouble bool
		escaped  bool
	)
	flush := func() {
		if hasToken {
			args = append(args, cur.String())
			cur.Reset()
			hasToken = false
		}
	}
	for _, r := range s {
		switch {
		case escaped:
			// POSIX double-quote rule: backslash only escapes $, `, ", and \ inside "...".
			if inDouble && r != '"' && r != '\\' && r != '$' && r != '`' {
				cur.WriteByte('\\')
			}
			cur.WriteRune(r)
			hasToken = true
			escaped = false
		case inSingle:
			if r == '\'' {
				inSingle = false
			} else {
				cur.WriteRune(r)
			}
		case inDouble:
			switch r {
			case '"':
				inDouble = false
			case '\\':
				escaped = true
			default:
				cur.WriteRune(r)
			}
		case r == '\\':
			escaped = true
			hasToken = true
		case r == '\'':
			inSingle = true
			hasToken = true
		case r == '"':
			inDouble = true
			hasToken = true
		case unicode.IsSpace(r):
			flush()
		default:
			cur.WriteRune(r)
			hasToken = true
		}
	}
	if escaped {
		return nil, fmt.Errorf("unterminated backslash escape")
	}
	if inSingle {
		return nil, fmt.Errorf("unterminated single quote")
	}
	if inDouble {
		return nil, fmt.Errorf("unterminated double quote")
	}
	flush()
	return args, nil
}
