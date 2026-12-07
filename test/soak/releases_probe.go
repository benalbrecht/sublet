package soak_test

import (
	"encoding/json/v2"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

type releaseJSONEntry struct {
	ID         string   `json:"id"`
	Active     bool     `json:"active"`
	CreatedAt  string   `json:"created_at"`
	Image      string   `json:"image"`
	GitSHA     string   `json:"git_sha,omitempty"`
	SecretKeys []string `json:"secret_keys"`
}

type expectedReleaseSummary struct {
	GitSHA    string
	HasAPIKey bool
}

// validateReleasesJSON validates `sublet releases --json <app>` output for structural
// invariants, secret-key-only hygiene, and (when exact is true) parity against the
// newest maxRetained entries of expected (oldest-to-newest).
func validateReleasesJSON(raw []byte, app, activeReleaseID string, maxRetained int, expected []expectedReleaseSummary, exact bool) ([]releaseJSONEntry, error) {
	if strings.Contains(string(raw), "SOAK_SENTINEL_") {
		return nil, fmt.Errorf("releases JSON leaked plaintext sentinel value for %s", app)
	}
	var entries []releaseJSONEntry
	if err := json.Unmarshal(raw, &entries); err != nil {
		return nil, fmt.Errorf("unmarshal releases JSON for %s: %w", app, err)
	}
	if maxRetained > 0 && len(entries) > maxRetained {
		return nil, fmt.Errorf("releases count %d exceeds retention cap %d for %s", len(entries), maxRetained, app)
	}
	if err := validateReleaseEntriesStructure(entries, app, activeReleaseID); err != nil {
		return nil, err
	}
	if exact {
		if err := validateReleaseEntriesExact(entries, app, maxRetained, expected); err != nil {
			return nil, err
		}
	}
	return entries, nil
}

func validateReleaseEntriesStructure(entries []releaseJSONEntry, app, activeReleaseID string) error {
	activeCount := 0
	prevID := -1
	for i, e := range entries {
		idNum, err := validateSingleReleaseEntry(e, app, i)
		if err != nil {
			return err
		}
		if prevID >= 0 && idNum >= prevID {
			return fmt.Errorf("releases for %s not strictly newest-first at index %d (%s after %d)", app, i, e.ID, prevID)
		}
		prevID = idNum
		if e.Active {
			activeCount++
			if activeReleaseID != "" && e.ID != activeReleaseID {
				return fmt.Errorf("active release mismatch for %s: got %q want %q", app, e.ID, activeReleaseID)
			}
		}
	}
	if activeReleaseID != "" && activeCount != 1 {
		return fmt.Errorf("expected exactly 1 active release (%q) for %s, got %d (total=%d)", activeReleaseID, app, activeCount, len(entries))
	}
	return nil
}

func validateSingleReleaseEntry(e releaseJSONEntry, app string, idx int) (int, error) {
	idNum, err := strconv.Atoi(e.ID)
	if err != nil || idNum <= 0 {
		return 0, fmt.Errorf("release[%d] for %s has invalid numeric id %q", idx, app, e.ID)
	}
	if strings.TrimSpace(e.Image) == "" || e.Image == "-" {
		return 0, fmt.Errorf("release %s for %s has empty image %q", e.ID, app, e.Image)
	}
	if _, err := time.Parse(time.RFC3339, e.CreatedAt); err != nil {
		return 0, fmt.Errorf("release %s for %s has invalid created_at %q: %w", e.ID, app, e.CreatedAt, err)
	}
	versionedPrefix := app + "_"
	for _, key := range e.SecretKeys {
		if key == "" || strings.Contains(key, "=") || strings.Contains(key, "SOAK_SENTINEL_") || strings.HasPrefix(key, versionedPrefix) {
			return 0, fmt.Errorf("release %s for %s has unsafe secret key entry %q", e.ID, app, key)
		}
	}
	return idNum, nil
}

func validateReleaseEntriesExact(entries []releaseJSONEntry, app string, maxRetained int, expected []expectedReleaseSummary) error {
	wantLen := len(expected)
	if maxRetained > 0 && wantLen > maxRetained {
		wantLen = maxRetained
	}
	if len(entries) != wantLen {
		return fmt.Errorf("exact releases count mismatch for %s: got %d want %d", app, len(entries), wantLen)
	}
	for i, got := range entries {
		want := expected[len(expected)-1-i]
		if got.GitSHA != want.GitSHA {
			return fmt.Errorf("release[%d] (%s) git_sha mismatch for %s: got %q want %q", i, got.ID, app, got.GitSHA, want.GitSHA)
		}
		gotHasAPIKey := slices.Contains(got.SecretKeys, "API_KEY")
		if gotHasAPIKey != want.HasAPIKey {
			return fmt.Errorf("release[%d] (%s) API_KEY presence mismatch for %s: got %v (%v) want %v",
				i, got.ID, app, gotHasAPIKey, got.SecretKeys, want.HasAPIKey)
		}
		wantKeyCount := 0
		if want.HasAPIKey {
			wantKeyCount = 1
		}
		if len(got.SecretKeys) != wantKeyCount {
			return fmt.Errorf("release[%d] (%s) unexpected secret_keys for %s: got %v want count %d",
				i, got.ID, app, got.SecretKeys, wantKeyCount)
		}
	}
	return nil
}
