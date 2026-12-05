package quadlet

import (
	"fmt"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf16"
)

// ParseExecArgv splits a systemd Exec= or ExecStart= value into argv.
// Quoting and C escapes follow systemd: a quoted space, "\s", "\x20", and
// "\040" are the same argument. Podman 5.4 leaves the space literal; Podman
// 5.6+ writes \x20 inside the quotes. Specifier expansion (%%) is not applied.
func ParseExecArgv(s string) ([]string, error) {
	return tokenizeSystemdExec(s)
}

// tokenizeSystemdExec splits a systemd command value into argv tokens.
// Double quotes and unquoted text decode C escapes. Single quotes are literal
// through the closing quote, including backslashes. Empty "" tokens are kept.
func tokenizeSystemdExec(s string) ([]string, error) {
	var (
		args     []string
		cur      strings.Builder
		hasToken bool
		quote    byte
	)
	flush := func() {
		if hasToken {
			args = append(args, cur.String())
			cur.Reset()
			hasToken = false
		}
	}
	for i := 0; i < len(s); {
		c := s[i]
		switch {
		case quote == '\'':
			if c == '\'' {
				quote = 0
			} else {
				cur.WriteByte(c)
			}
			i++
		case c == '\\':
			next, err := writeSystemdEscape(&cur, s, i)
			if err != nil {
				return nil, err
			}
			hasToken = true
			i = next
		case quote == '"':
			if c == '"' {
				quote = 0
			} else {
				cur.WriteByte(c)
			}
			i++
		case c == '"' || c == '\'':
			quote = c
			hasToken = true
			i++
		case c == ' ' || c == '\t':
			flush()
			i++
		default:
			cur.WriteByte(c)
			hasToken = true
			i++
		}
	}
	if quote != 0 {
		return nil, fmt.Errorf("unterminated quote or escape")
	}
	flush()
	return args, nil
}

func writeSystemdEscape(dst *strings.Builder, s string, i int) (int, error) {
	if i+1 >= len(s) {
		return 0, fmt.Errorf("trailing backslash")
	}
	if b, ok := systemdSingleCharEscape(s[i+1]); ok {
		dst.WriteByte(b)
		return i + 2, nil
	}
	switch s[i+1] {
	case 'x':
		b, next, err := decodeHexByte(s, i+2)
		if err != nil {
			return 0, err
		}
		dst.WriteByte(b)
		return next, nil
	case 'u', 'U':
		digits := 4
		if s[i+1] == 'U' {
			digits = 8
		}
		r, next, err := decodeHexRune(s, i+2, digits)
		if err != nil {
			return 0, err
		}
		dst.WriteRune(r)
		return next, nil
	default:
		if s[i+1] < '0' || s[i+1] > '7' {
			return 0, fmt.Errorf("unknown systemd escape \\%c", s[i+1])
		}
		b, next, err := decodeOctalByte(s, i+1)
		if err != nil {
			return 0, err
		}
		dst.WriteByte(b)
		return next, nil
	}
}

func systemdSingleCharEscape(c byte) (byte, bool) {
	switch c {
	case 'a':
		return '\a', true
	case 'b':
		return '\b', true
	case 'f':
		return '\f', true
	case 'n':
		return '\n', true
	case 'r':
		return '\r', true
	case 't':
		return '\t', true
	case 'v':
		return '\v', true
	case '\\':
		return '\\', true
	case '"':
		return '"', true
	case '\'':
		return '\'', true
	case 's':
		return ' ', true
	default:
		return 0, false
	}
}

func decodeHexByte(s string, i int) (byte, int, error) {
	if i+2 > len(s) {
		return 0, 0, fmt.Errorf("truncated \\x escape")
	}
	v, err := strconv.ParseUint(s[i:i+2], 16, 8)
	if err != nil || v == 0 {
		return 0, 0, fmt.Errorf("invalid \\x escape")
	}
	return byte(v), i + 2, nil
}

func decodeOctalByte(s string, i int) (byte, int, error) {
	if i+3 > len(s) {
		return 0, 0, fmt.Errorf("truncated octal escape")
	}
	var v int
	for _, c := range s[i : i+3] {
		if c < '0' || c > '7' {
			return 0, 0, fmt.Errorf("invalid octal escape")
		}
		v = v<<3 | int(c-'0')
	}
	if v == 0 || v > 255 {
		return 0, 0, fmt.Errorf("invalid octal escape")
	}
	return byte(v), i + 3, nil
}

func decodeHexRune(s string, i, digits int) (rune, int, error) {
	if i+digits > len(s) {
		return 0, 0, fmt.Errorf("truncated unicode escape")
	}
	v, err := strconv.ParseUint(s[i:i+digits], 16, 32)
	if err != nil || v == 0 || v > unicode.MaxRune || utf16.IsSurrogate(rune(v)) {
		return 0, 0, fmt.Errorf("invalid unicode escape")
	}
	return rune(v), i + digits, nil
}
