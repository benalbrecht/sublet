package secrets

import (
	"bytes"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestSecretJSONRoundTripEdgeCases(t *testing.T) {
	cases := []struct {
		name    string
		entries []Entry
	}{
		{
			name: "special chars, quotes, newlines, CR, trailing backslashes, dollar vars, spaces, empty",
			entries: []Entry{
				{Key: "EMPTY", Value: NewSecretValue("")},
				{Key: "SPACES", Value: NewSecretValue("  leading and trailing  ")},
				{Key: "NEWLINES", Value: NewSecretValue("line1\nline2\r\nline3\r")},
				{Key: "QUOTES", Value: NewSecretValue(`'single' and "double" and \"escaped\"`)},
				{Key: "HASH_EQ", Value: NewSecretValue("a=b # not a comment")},
				{Key: "DOLLAR_VAR", Value: NewSecretValue(`$HOME ${PATH} \$ESCAPED $$`)},
				{Key: "TRAILING_BS", Value: NewSecretValue(`ends-with-backslash\`)},
				{Key: "DOUBLE_BS", Value: NewSecretValue(`double\\`)},
				{Key: "PEM_KEY", Value: NewSecretValue("-----BEGIN KEY-----\nABC+/=\n-----END KEY-----\n")},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			encoded, err := FormatJSON(tc.entries)
			if err != nil {
				t.Fatalf("FormatJSON: %v", err)
			}
			got, err := ParseJSON(bytes.NewReader(encoded))
			if err != nil {
				t.Fatalf("ParseJSON: %v", err)
			}
			wantByKey := make(map[string]string, len(tc.entries))
			for _, e := range tc.entries {
				wantByKey[e.Key] = e.Value.Reveal()
			}
			if len(got) != len(wantByKey) {
				t.Fatalf("len(got) = %d, want %d", len(got), len(wantByKey))
			}
			for _, e := range got {
				if want := wantByKey[e.Key]; e.Value.Reveal() != want {
					t.Errorf("key %s round-trip mismatch: got %q, want %q", e.Key, e.Value.Reveal(), want)
				}
			}
		})
	}

	// Malformed JSON error must never echo secret values.
	const canary = "SUPER_SECRET_CANARY_VALUE"
	if _, err := ParseJSON(strings.NewReader(`{"API_KEY": "` + canary)); err == nil {
		t.Fatal("expected parse error for truncated JSON")
	} else if strings.Contains(err.Error(), canary) {
		t.Fatalf("ParseJSON leaked secret value in error: %v", err)
	}
}

func FuzzSecretJSONRoundTrip(f *testing.F) {
	f.Add("KEY_A", "simple")
	f.Add("KEY_B", "line1\nline2\r\n")
	f.Add("KEY_C", `"'\$VAR\`)
	f.Add("KEY_D", "  # = : ")
	f.Add("KEY_E", "")

	f.Fuzz(func(t *testing.T, key, val string) {
		if !utf8.ValidString(val) {
			t.Skip()
		}
		entries := []Entry{{Key: "FUZZ_KEY", Value: NewSecretValue(val)}}
		if key != "" {
			// Also exercise valid key pass-through when key happens to be valid.
			if encoded, err := FormatJSON([]Entry{{Key: key, Value: NewSecretValue(val)}}); err == nil {
				got, err := ParseJSON(bytes.NewReader(encoded))
				if err != nil {
					t.Fatalf("ParseJSON failed for valid FormatJSON output: %v", err)
				}
				if len(got) != 1 || got[0].Key != key || got[0].Value.Reveal() != val {
					t.Fatalf("round-trip mismatch for key=%q val=%q: got=%+v", key, val, got)
				}
			}
		}
		encoded, err := FormatJSON(entries)
		if err != nil {
			t.Fatalf("FormatJSON: %v", err)
		}
		got, err := ParseJSON(bytes.NewReader(encoded))
		if err != nil {
			t.Fatalf("ParseJSON: %v", err)
		}
		if len(got) != 1 || got[0].Key != "FUZZ_KEY" || got[0].Value.Reveal() != val {
			t.Fatalf("round-trip mismatch for val=%q: got=%q", val, got[0].Value.Reveal())
		}
	})
}
