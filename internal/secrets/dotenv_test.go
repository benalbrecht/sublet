package secrets

import (
	"strings"
	"testing"
)

func TestParseDotEnv(t *testing.T) {
	input := `
# comment line
API_KEY=plain-value # inline comment
export	DB_URL="postgres://user:pass@db:5432/app?sslmode=disable"
JWT_SECRET='quoted=with=equals'
EMPTY_VAL=
ESCAPED="line1\n\"quoted\" end"
PEM_KEY="-----BEGIN KEY-----
abc123
-----END KEY-----"
API_KEY=override-value
`
	entries, err := ParseDotEnv(strings.NewReader(input))
	if err != nil {
		t.Fatalf("ParseDotEnv failed: %v", err)
	}
	want := []struct {
		key string
		val string
	}{
		{"API_KEY", "override-value"},
		{"DB_URL", "postgres://user:pass@db:5432/app?sslmode=disable"},
		{"EMPTY_VAL", ""},
		{"ESCAPED", "line1\n\"quoted\" end"},
		{"JWT_SECRET", "quoted=with=equals"},
		{"PEM_KEY", "-----BEGIN KEY-----\nabc123\n-----END KEY-----"},
	}
	if len(entries) != len(want) {
		t.Fatalf("got %d entries, want %d (duplicate collapsed)", len(entries), len(want))
	}
	for i := range want {
		if entries[i].Key != want[i].key || entries[i].Value.Reveal() != want[i].val {
			t.Errorf("entries[%d] = (%q, %q), want (%q, %q)", i, entries[i].Key, entries[i].Value.Reveal(), want[i].key, want[i].val)
		}
	}

	// Ensure invalid key errors never leak secret values.
	_, err = ParseDotEnv(strings.NewReader("BAD-KEY=super-secret-value\n"))
	if err == nil {
		t.Fatal("expected error for invalid env key")
	}
	if strings.Contains(err.Error(), "super-secret-value") {
		t.Fatalf("error leaked secret value: %v", err)
	}

	// Ensure syntax errors from godotenv never leak secret values.
	_, err = ParseDotEnv(strings.NewReader("NOT_A_PAIR_super-secret-syntax-leak\n"))
	if err == nil {
		t.Fatal("expected error for invalid .env syntax")
	}
	if strings.Contains(err.Error(), "super-secret-syntax-leak") {
		t.Fatalf("syntax error leaked secret value: %v", err)
	}
}
