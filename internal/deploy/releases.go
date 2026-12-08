package deploy

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"time"

	"github.com/benalbrecht/sublet/internal/state"
	"github.com/benalbrecht/sublet/internal/validate"
)

// ReleaseSummary is the redacted, machine-readable release record shared
// between `sublet releases --json` and MCP `sublet_releases`.
type ReleaseSummary struct {
	ID         string   `json:"id"`
	Active     bool     `json:"active"`
	CreatedAt  string   `json:"created_at"`
	Image      string   `json:"image"`
	GitSHA     string   `json:"git_sha,omitempty"`
	SecretKeys []string `json:"secret_keys"`
}

// ListReleaseSummaries returns retained release snapshots for app newest-first with
// sorted deployed secret key names only (never values or versioned secret refs).
func ListReleaseSummaries(store *state.Store, app string) ([]ReleaseSummary, error) {
	if err := validate.AppName(app); err != nil {
		return nil, err
	}
	meta, rels, err := store.ListReleasesWithMeta(app)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("app %q not found", app)
		}
		return nil, err
	}
	entries := make([]ReleaseSummary, 0, len(rels))
	for _, r := range rels {
		keys := slices.Sorted(maps.Keys(r.DeployedSecrets))
		if keys == nil {
			keys = []string{}
		}
		created := "-"
		if !r.CreatedAt.IsZero() {
			created = r.CreatedAt.UTC().Format(time.RFC3339)
		}
		entries = append(entries, ReleaseSummary{
			ID:         r.ID,
			Active:     r.ID == meta.ActiveReleaseID,
			CreatedAt:  created,
			Image:      cmp.Or(r.Image, "-"),
			GitSHA:     r.GitSHA,
			SecretKeys: keys,
		})
	}
	return entries, nil
}
