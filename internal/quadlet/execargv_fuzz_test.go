package quadlet

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
)

func FuzzParseExecArgv(f *testing.F) {
	seeds := []string{
		``,
		`   `,
		`localhost/img:v1 --cmd-arg "hello world"`,
		`localhost/img:v1 --cmd-arg "hello\x20world"`,
		`localhost/img:v1 --cmd-arg "hello\sworld"`,
		`localhost/img:v1 --cmd-arg "hello\040world"`,
		`localhost/img:v1 --cmd-arg hello\x20world`,
		`--entrypoint "[\"/app\",\"--ep-flag\"]"`,
		`cmd "" ''`,
		`"\\path" "\"q\"" '\'`,
		`'hello\x20world'`,
		`"hello\u0020\U0001F600world"`,
		`"hello`,
		`'hello`,
		`echo\`,
		`"hello\x2`,
		`"hello\x00"`,
		`"hello\000"`,
		`"hello\377"`,
		`"hello\400"`,
		`"hello\uD800"`,
		`"hello\U00110000"`,
		`"foo\q"`,
	}
	for _, s := range seeds {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, raw string) {
		got, err := ParseExecArgv(raw)
		if err != nil {
			if got != nil {
				t.Fatalf("ParseExecArgv(%q) returned partial argv %#v alongside error %v", raw, got, err)
			}
			return
		}

		// Idempotence / re-encoding oracle: formatting parsed argv must parse back identically.
		reencoded := formatQuadletExec(got)
		roundTrip, err := ParseExecArgv(reencoded)
		if err != nil {
			t.Fatalf("ParseExecArgv(formatQuadletExec(%#v)) = %q failed: %v", got, reencoded, err)
		}
		if !slices.Equal(roundTrip, got) {
			t.Fatalf("round-trip mismatch:\n raw:       %q\n parsed:    %#v\n reencoded: %q\n reparsed:  %#v", raw, got, reencoded, roundTrip)
		}

		// Unterminated quote appended after valid argv must fail with no partial argv.
		for _, bad := range []string{reencoded + ` "unterminated`, reencoded + ` 'unterminated`} {
			partial, uerr := ParseExecArgv(bad)
			if uerr == nil {
				t.Fatalf("ParseExecArgv(%q) succeeded with %#v, want unterminated quote error", bad, partial)
			}
			if partial != nil {
				t.Fatalf("ParseExecArgv(%q) returned partial argv %#v alongside error %v", bad, partial, uerr)
			}
		}
	})
}

func FuzzParseExecArgvRoundTrip(f *testing.F) {
	f.Add("/app", "--flag", "hello world")
	f.Add("", `a\b`, `"quoted" 'single'`)
	f.Add("tab\there", "nl\ncr\r", "\a\b\f\v")
	f.Add("unicode-✓-🚀", `["/app","--ep"]`, "systemd-%N")

	f.Fuzz(func(t *testing.T, a, b, c string) {
		args := []string{a, b, c}

		// 1. Quadlet formatter round-trip.
		rendered := formatQuadletExec(args)
		got, err := ParseExecArgv(rendered)
		if err != nil {
			t.Fatalf("ParseExecArgv(formatQuadletExec(%#v)) = %q failed: %v", args, rendered, err)
		}
		if !slices.Equal(got, args) {
			t.Fatalf("formatQuadletExec round-trip mismatch:\n want: %#v\n wire: %q\n got:  %#v", args, rendered, got)
		}

		// 2. Systemd C-escape subset round-trip (valid UTF-8 without NUL bytes).
		if !canEncodeSystemdEscapes(args) {
			return
		}
		escaped := encodeSystemdEscapeSubset(args)
		gotEsc, err := ParseExecArgv(escaped)
		if err != nil {
			t.Fatalf("ParseExecArgv(encodeSystemdEscapeSubset(%#v)) = %q failed: %v", args, escaped, err)
		}
		if !slices.Equal(gotEsc, args) {
			t.Fatalf("C-escape subset round-trip mismatch:\n want: %#v\n wire: %q\n got:  %#v", args, escaped, gotEsc)
		}
	})
}

func canEncodeSystemdEscapes(args []string) bool {
	for _, s := range args {
		if !utf8.ValidString(s) || strings.ContainsRune(s, 0) {
			return false
		}
	}
	return true
}

// encodeSystemdEscapeSubset exercises every escape family tokenizeSystemdExec
// accepts (single-char escapes, \s, \xNN, 3-digit octal, \uNNNN, \UNNNNNNNN).
func encodeSystemdEscapeSubset(args []string) string {
	parts := make([]string, len(args))
	for i, s := range args {
		var b strings.Builder
		b.WriteByte('"')
		for idx, r := range s {
			writeSubsetRune(&b, r, idx)
		}
		b.WriteByte('"')
		parts[i] = b.String()
	}
	return strings.Join(parts, " ")
}

func writeSubsetRune(b *strings.Builder, r rune, idx int) {
	switch r {
	case '\a':
		b.WriteString(`\a`)
	case '\b':
		b.WriteString(`\b`)
	case '\f':
		b.WriteString(`\f`)
	case '\n':
		b.WriteString(`\n`)
	case '\r':
		b.WriteString(`\r`)
	case '\t':
		b.WriteString(`\t`)
	case '\v':
		b.WriteString(`\v`)
	case '\\':
		b.WriteString(`\\`)
	case '"':
		b.WriteString(`\"`)
	case '\'':
		b.WriteString(`\'`)
	case ' ':
		switch idx % 3 {
		case 0:
			b.WriteString(`\s`)
		case 1:
			b.WriteString(`\x20`)
		default:
			b.WriteString(`\040`)
		}
	default:
		switch {
		case r < 0x80 && idx%4 == 0:
			fmt.Fprintf(b, `\x%02x`, r)
		case r < 0x80 && idx%4 == 1:
			fmt.Fprintf(b, `\%03o`, r)
		case r <= 0xFFFF && r >= 0x80:
			fmt.Fprintf(b, `\u%04x`, r)
		case r > 0xFFFF:
			fmt.Fprintf(b, `\U%08x`, r)
		default:
			b.WriteRune(r)
		}
	}
}
