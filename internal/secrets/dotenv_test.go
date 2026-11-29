package secrets

import (
	"strings"
	"testing"
)

func TestParseDotEnv(t *testing.T) {
	input := `
# comment line
API_KEY=plain-value
export	DB_URL="postgres://user:pass@db:5432/app?sslmode=disable"
JWT_SECRET='quoted=with=equals'
EMPTY_VAL=
API_KEY=override-value
`
	entries, err := ParseDotEnv(strings.NewReader(input))
	if err != nil {
		t.Fatalf("ParseDotEnv failed: %v", err)
	}
	if len(entries) != 4 {
		t.Fatalf("got %d entries, want 4 (duplicate collapsed)", len(entries))
	}
	want := []struct {
		key string
		val string
	}{
		{"API_KEY", "override-value"},
		{"DB_URL", "postgres://user:pass@db:5432/app?sslmode=disable"},
		{"JWT_SECRET", "quoted=with=equals"},
		{"EMPTY_VAL", ""},
	}
	for i := range want {
		if entries[i].Key != want[i].key || entries[i].Value.Reveal() != want[i].val {
			t.Errorf("entries[%d] = (%q, %q), want (%q, %q)", i, entries[i].Key, entries[i].Value.Reveal(), want[i].key, want[i].val)
		}
	}

	// Ensure errors never leak secret values.
	_, err = ParseDotEnv(strings.NewReader("BAD-KEY=super-secret-value\n"))
	if err == nil {
		t.Fatal("expected error for invalid env key")
	}
	if strings.Contains(err.Error(), "super-secret-value") {
		t.Fatalf("error leaked secret value: %v", err)
	}
}
