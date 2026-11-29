package secrets

import (
	"strings"
	"testing"
)

func TestParseDotEnv(t *testing.T) {
	input := `
# comment line
API_KEY=plain-value
export DB_URL="postgres://user:pass@db:5432/app?sslmode=disable"
JWT_SECRET='quoted=with=equals'
EMPTY_VAL=
`
	entries, err := ParseDotEnv(strings.NewReader(input))
	if err != nil {
		t.Fatalf("ParseDotEnv failed: %v", err)
	}
	if len(entries) != 4 {
		t.Fatalf("got %d entries, want 4", len(entries))
	}
	want := []Entry{
		{Key: "API_KEY", Value: "plain-value"},
		{Key: "DB_URL", Value: "postgres://user:pass@db:5432/app?sslmode=disable"},
		{Key: "JWT_SECRET", Value: "quoted=with=equals"},
		{Key: "EMPTY_VAL", Value: ""},
	}
	for i := range want {
		if entries[i] != want[i] {
			t.Errorf("entries[%d] = %+v, want %+v", i, entries[i], want[i])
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
