package soak_test

import (
	"strings"
	"testing"
)

func TestValidateReleasesJSON(t *testing.T) {
	validJSON := `[
		{"id":"4","active":true,"created_at":"2026-12-07T10:03:00Z","image":"localhost/sublet-soak-h:v2","git_sha":"h4","secret_keys":["API_KEY"]},
		{"id":"3","active":false,"created_at":"2026-12-07T10:02:00Z","image":"localhost/sublet-soak-h:v1","git_sha":"h3","secret_keys":[]},
		{"id":"2","active":false,"created_at":"2026-12-07T10:01:00Z","image":"localhost/sublet-soak-h:v2","git_sha":"h2","secret_keys":["API_KEY"]}
	]`
	expected := []expectedReleaseSummary{
		{GitSHA: "h1", HasAPIKey: false}, // aged out beyond retention=3
		{GitSHA: "h2", HasAPIKey: true},
		{GitSHA: "h3", HasAPIKey: false},
		{GitSHA: "h4", HasAPIKey: true},
	}

	entries, err := validateReleasesJSON([]byte(validJSON), "soak-h", "4", 3, expected, true)
	if err != nil {
		t.Fatalf("expected valid releases JSON to pass: %v", err)
	}
	if len(entries) != 3 {
		t.Fatalf("len(entries) = %d, want 3", len(entries))
	}

	// Non-exact mode (Chaos) ignores expected slice.
	if _, err := validateReleasesJSON([]byte(validJSON), "soak-h", "4", 3, nil, false); err != nil {
		t.Fatalf("expected non-exact mode to pass: %v", err)
	}
}

func TestValidateReleasesJSONRejections(t *testing.T) {
	cases := []struct {
		name      string
		raw       string
		activeID  string
		maxRetain int
		expected  []expectedReleaseSummary
		exact     bool
		wantErr   string
	}{
		{
			name:      "not newest first",
			raw:       `[{"id":"2","active":false,"created_at":"2026-12-07T10:01:00Z","image":"img","git_sha":"h2","secret_keys":[]},{"id":"3","active":true,"created_at":"2026-12-07T10:02:00Z","image":"img","git_sha":"h3","secret_keys":[]}]`,
			activeID:  "3",
			maxRetain: 3,
			wantErr:   "newest-first",
		},
		{
			name:      "exceeds retention cap",
			raw:       `[{"id":"4","active":true,"created_at":"2026-12-07T10:04:00Z","image":"img","secret_keys":[]},{"id":"3","active":false,"created_at":"2026-12-07T10:03:00Z","image":"img","secret_keys":[]},{"id":"2","active":false,"created_at":"2026-12-07T10:02:00Z","image":"img","secret_keys":[]},{"id":"1","active":false,"created_at":"2026-12-07T10:01:00Z","image":"img","secret_keys":[]}]`,
			activeID:  "4",
			maxRetain: 3,
			wantErr:   "retention cap",
		},
		{
			name:      "active id mismatch",
			raw:       `[{"id":"2","active":true,"created_at":"2026-12-07T10:02:00Z","image":"img","secret_keys":[]}]`,
			activeID:  "3",
			maxRetain: 3,
			wantErr:   "active release mismatch",
		},
		{
			name:      "versioned secret name leaked",
			raw:       `[{"id":"2","active":true,"created_at":"2026-12-07T10:02:00Z","image":"img","secret_keys":["soak-h_API_KEY_deadbeef"]}]`,
			activeID:  "2",
			maxRetain: 3,
			wantErr:   "unsafe secret key",
		},
		{
			name:      "plaintext sentinel leaked",
			raw:       `[{"id":"2","active":true,"created_at":"2026-12-07T10:02:00Z","image":"img","git_sha":"SOAK_SENTINEL_1","secret_keys":[]}]`,
			activeID:  "2",
			maxRetain: 3,
			wantErr:   "leaked plaintext sentinel",
		},
		{
			name:      "exact git sha mismatch",
			raw:       `[{"id":"2","active":true,"created_at":"2026-12-07T10:02:00Z","image":"img","git_sha":"wrong","secret_keys":[]}]`,
			activeID:  "2",
			maxRetain: 3,
			expected:  []expectedReleaseSummary{{GitSHA: "h2", HasAPIKey: false}},
			exact:     true,
			wantErr:   "git_sha mismatch",
		},
		{
			name:      "exact api key mismatch",
			raw:       `[{"id":"2","active":true,"created_at":"2026-12-07T10:02:00Z","image":"img","git_sha":"h2","secret_keys":[]}]`,
			activeID:  "2",
			maxRetain: 3,
			expected:  []expectedReleaseSummary{{GitSHA: "h2", HasAPIKey: true}},
			exact:     true,
			wantErr:   "API_KEY presence mismatch",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := validateReleasesJSON([]byte(tc.raw), "soak-h", tc.activeID, tc.maxRetain, tc.expected, tc.exact)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("got err=%v, want substring %q", err, tc.wantErr)
			}
		})
	}
}
