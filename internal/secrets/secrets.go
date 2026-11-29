package secrets

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/state"
	"github.com/benalbrecht/sublet/internal/validate"
)

// Metadata describes a stored secret without ever carrying its value.
type Metadata struct {
	Key        string
	SecretName string
	UpdatedAt  string
}

// Manager manages immutable, versioned podman secrets for apps.
type Manager struct {
	runner  backend.Runner
	backend backend.Backend
}

// NewManager creates a secret manager.
func NewManager(b backend.Backend, r backend.Runner) *Manager {
	if r == nil {
		r = backend.ExecRunner{}
	}
	return &Manager{backend: b, runner: r}
}

// VersionedName computes the deterministic content-addressed podman secret name
// "<app>_<KEY>_<8-char-sha256>" so blue/green cutovers never mutate running containers.
func VersionedName(app, key, value string) (string, error) {
	if err := validate.AppName(app); err != nil {
		return "", err
	}
	if err := validate.EnvKey(key); err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(value))
	short := hex.EncodeToString(sum[:4])
	return fmt.Sprintf("%s_%s_%s", app, key, short), nil
}

// Set creates the immutable versioned podman secret and updates meta.ActiveSecrets.
// It returns the previous secret name (if any) so callers can prune it after draining old slots.
func (m *Manager) Set(ctx context.Context, meta *state.Meta, key, value string) (newName, prevName string, err error) {
	newName, err = VersionedName(meta.App, key, value)
	if err != nil {
		return "", "", err
	}
	prevName = meta.ActiveSecrets[key]
	if prevName == newName {
		return newName, "", nil
	}

	env := m.backend.Systemd().Env
	// Create the immutable versioned secret (ignore already-exists if rolling back to a known hash).
	if _, existsErr := m.runner.Run(ctx, backend.Cmd{
		Name: "podman",
		Args: []string{"secret", "exists", newName},
		Env:  env,
	}); existsErr != nil {
		if _, err := m.runner.Run(ctx, backend.Cmd{
			Name:  "podman",
			Args:  []string{"secret", "create", newName, "-"},
			Env:   env,
			Stdin: strings.NewReader(value),
		}); err != nil {
			return "", "", fmt.Errorf("create podman secret %q: %w", newName, err)
		}
	}

	if meta.ActiveSecrets == nil {
		meta.ActiveSecrets = map[string]string{}
	}
	if meta.SecretUpdated == nil {
		meta.SecretUpdated = map[string]string{}
	}
	meta.ActiveSecrets[key] = newName
	meta.SecretUpdated[key] = time.Now().UTC().Format(time.RFC3339)
	return newName, prevName, nil
}

// Unset removes key from meta.ActiveSecrets and returns the old versioned secret name for post-drain pruning.
func (m *Manager) Unset(meta *state.Meta, key string) (prevName string, err error) {
	if err := validate.EnvKey(key); err != nil {
		return "", err
	}
	prevName = meta.ActiveSecrets[key]
	delete(meta.ActiveSecrets, key)
	delete(meta.SecretUpdated, key)
	return prevName, nil
}

// List returns key names and update timestamps only — never secret values.
func (m *Manager) List(meta *state.Meta) []Metadata {
	out := make([]Metadata, 0, len(meta.ActiveSecrets))
	for _, k := range slices.Sorted(maps.Keys(meta.ActiveSecrets)) {
		out = append(out, Metadata{
			Key:        k,
			SecretName: meta.ActiveSecrets[k],
			UpdatedAt:  meta.SecretUpdated[k],
		})
	}
	return out
}

// PruneUnused deletes any podman secret belonging to meta.App that is not referenced
// in meta.ActiveSecrets. Safe to invoke after draining old blue/green slots.
func (m *Manager) PruneUnused(ctx context.Context, meta *state.Meta) ([]string, error) {
	if err := validate.AppName(meta.App); err != nil {
		return nil, err
	}
	env := m.backend.Systemd().Env
	res, err := m.runner.Run(ctx, backend.Cmd{
		Name: "podman",
		Args: []string{"secret", "ls", "--format", "{{.Name}}"},
		Env:  env,
	})
	if err != nil {
		return nil, fmt.Errorf("list podman secrets: %w", err)
	}
	activeSet := make(map[string]struct{}, len(meta.ActiveSecrets))
	for _, name := range meta.ActiveSecrets {
		activeSet[name] = struct{}{}
	}

	prefix := meta.App + "_"
	var pruned []string
	for line := range strings.SplitSeq(strings.TrimSpace(res.Stdout), "\n") {
		name := strings.TrimSpace(line)
		if name == "" || !strings.HasPrefix(name, prefix) {
			continue
		}
		if _, keep := activeSet[name]; keep {
			continue
		}
		if _, err := m.runner.Run(ctx, backend.Cmd{
			Name: "podman",
			Args: []string{"secret", "rm", name},
			Env:  env,
		}); err != nil {
			return pruned, fmt.Errorf("remove obsolete secret %q: %w", name, err)
		}
		pruned = append(pruned, name)
	}
	return pruned, nil
}
