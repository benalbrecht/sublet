package secrets

import (
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/benalbrecht/sublet/internal/validate"
)

func FuzzParseDotEnv(f *testing.F) {
	f.Add("API_KEY", "\n")
	f.Add("API_KEY", "literal-value")
	f.Add("BAD-KEY", "\n")
	f.Add("export DB_URL", " # comment\n")
	f.Add("QUOTED", "\"\nNEXT=1\n")
	f.Add("SINGLE", "'\n")
	f.Add("UNCLOSED=\"", "\n")
	f.Add("NOT_A_PAIR_", "")
	f.Add("", "\n")
	f.Add("A=1\nBAD-KEY", "\n")

	const canary = "SUBLET_SECRET_CANARY_9f8e7d6c5b4a"

	f.Fuzz(func(t *testing.T, prefix, suffix string) {
		// Canary sits on the value side. Errors must not echo it. A bare
		// KEY=canary line must store that exact value.
		if !strings.Contains(prefix, canary) && !strings.Contains(suffix, canary) {
			if validate.EnvKey(prefix) == nil && (suffix == "" || suffix == "\n") {
				for _, input := range []string{
					prefix + "=" + canary + suffix,
					prefix + "=\"" + canary + "\"" + suffix,
				} {
					assertDotEnvValue(t, input, prefix, canary)
				}
			}
			for _, input := range []string{
				prefix + "=" + canary + suffix,
				prefix + "=\"" + canary + "\"" + suffix,
			} {
				entries, err := ParseDotEnv(strings.NewReader(input))
				if err != nil {
					if entries != nil {
						t.Fatalf("ParseDotEnv returned non-nil entries alongside error: %v", err)
					}
					if strings.Contains(err.Error(), canary) {
						t.Fatalf("ParseDotEnv leaked canary secret in error: %v", err)
					}
					continue
				}
				assertValidDotEnvEntries(t, entries)
			}
		}

		// Literal KEY=value round-trip. godotenv trims, comments, and expands
		// anything outside this set, so only unambiguous values are compared.
		if validate.EnvKey(prefix) == nil && literalDotEnvValue(suffix) {
			assertDotEnvValue(t, prefix+"="+suffix+"\n", prefix, suffix)
		}

		entries, err := ParseDotEnv(strings.NewReader(prefix + suffix))
		if err != nil {
			if entries != nil {
				t.Fatalf("ParseDotEnv returned non-nil entries alongside error: %v", err)
			}
			return
		}
		assertValidDotEnvEntries(t, entries)
	})
}

func assertDotEnvValue(t *testing.T, input, key, want string) {
	t.Helper()
	entries, err := ParseDotEnv(strings.NewReader(input))
	if err != nil {
		t.Fatalf("ParseDotEnv(%q): %v", input, err)
	}
	if len(entries) != 1 || entries[0].Key != key || entries[0].Value.Reveal() != want {
		got := ""
		if len(entries) == 1 {
			got = entries[0].Key + "=" + entries[0].Value.Reveal()
		}
		t.Fatalf("ParseDotEnv(%q) = %q, want %s=%s", input, got, key, want)
	}
	if got := entries[0].Value.String(); got != "[REDACTED]" {
		t.Fatalf("SecretValue.String() = %q, want [REDACTED]", got)
	}
}

// literalDotEnvValue reports whether s survives unquoted .env parsing unchanged.
// Spaces are trimmed, '#' starts a comment, and '$' expands.
func literalDotEnvValue(s string) bool {
	if s == "" || !utf8.ValidString(s) || validate.NoControlChars(s) != nil {
		return false
	}
	return !strings.ContainsAny(s, " \t#$\"'\\")
}

func assertValidDotEnvEntries(t *testing.T, entries []Entry) {
	t.Helper()
	keys := make([]string, len(entries))
	for i, e := range entries {
		if err := validate.EnvKey(e.Key); err != nil {
			t.Fatalf("ParseDotEnv accepted invalid key %q: %v", e.Key, err)
		}
		if e.Value.String() != "[REDACTED]" {
			t.Fatalf("SecretValue.String() = %q, want [REDACTED]", e.Value.String())
		}
		keys[i] = e.Key
	}
	if !slices.IsSorted(keys) {
		t.Fatalf("ParseDotEnv returned unsorted keys: %v", keys)
	}
	for i := 1; i < len(keys); i++ {
		if keys[i] == keys[i-1] {
			t.Fatalf("ParseDotEnv returned duplicate key %q", keys[i])
		}
	}
}
