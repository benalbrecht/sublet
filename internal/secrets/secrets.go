package secrets

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/state"
	"github.com/benalbrecht/sublet/internal/validate"
)

// DigestLabel is the Podman secret label storing the full domain-separated SHA-256
// hex digest of (app, key, value) so existing secrets are verified before reuse.
const DigestLabel = "sublet.digest"

// SecretValue wraps a sensitive secret value so fmt, slog, and JSON marshaling
// automatically redact it instead of accidentally leaking plaintext.
type SecretValue struct {
	raw string
}

// NewSecretValue wraps raw in a redacted SecretValue.
func NewSecretValue(raw string) SecretValue {
	return SecretValue{raw: raw}
}

// Reveal returns the underlying secret value. Call only at the stdin sink or hash site.
func (s SecretValue) Reveal() string { return s.raw }

// IsEmpty reports whether the underlying secret value is empty.
func (s SecretValue) IsEmpty() bool { return s.raw == "" }

func (SecretValue) String() string       { return "[REDACTED]" }
func (SecretValue) GoString() string     { return "[REDACTED]" }
func (SecretValue) LogValue() slog.Value { return slog.StringValue("[REDACTED]") }
func (SecretValue) MarshalJSON() ([]byte, error) {
	return nil, errors.New("refusing to marshal SecretValue to JSON")
}

// Metadata describes a stored secret without ever carrying its value.
type Metadata struct {
	Key        string
	SecretName string
	UpdatedAt  string
}

// KeyState describes a secret key's staged-vs-deployed state relative to an app's active release.
type KeyState string

const (
	StateDeployed      KeyState = "deployed"
	StateStaged        KeyState = "staged"
	StateStagedUnused  KeyState = "staged (unused)"
	StateStagedUpdated KeyState = "staged (updated)"
	StateStagedRemoved KeyState = "staged (removed)"
)

// KeyStatus pairs a secret key's metadata with its staged-vs-deployed state.
type KeyStatus struct {
	Key        string
	SecretName string
	UpdatedAt  string
	State      KeyState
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

// secretDigest computes the domain-separated SHA-256 digest of (app, key, value)
// so neither meta.toml nor `podman secret ls` exposes an unsalted cross-app value oracle.
func secretDigest(app, key string, value SecretValue) [32]byte {
	h := sha256.New()
	h.Write([]byte(app))
	h.Write([]byte{0})
	h.Write([]byte(key))
	h.Write([]byte{0})
	h.Write([]byte(value.Reveal()))
	var sum [32]byte
	h.Sum(sum[:0])
	return sum
}

// VersionedName computes the deterministic, domain-separated content-addressed podman secret name
// "<app>_<KEY>_<16-hex-sha256>" so blue/green cutovers never mutate running containers.
func VersionedName(app, key string, value SecretValue) (string, error) {
	if err := validate.AppName(app); err != nil {
		return "", err
	}
	if err := validate.EnvKey(key); err != nil {
		return "", err
	}
	sum := secretDigest(app, key, value)
	short := hex.EncodeToString(sum[:8])
	return fmt.Sprintf("%s_%s_%s", app, key, short), nil
}

// Set creates the immutable versioned podman secret and updates meta.ActiveSecrets.
// It returns the previous secret name (if any) so callers can prune it after draining old slots.
func (m *Manager) Set(ctx context.Context, meta *state.Meta, key string, value SecretValue) (newName, prevName string, err error) {
	newName, err = VersionedName(meta.App, key, value)
	if err != nil {
		return "", "", err
	}
	sum := secretDigest(meta.App, key, value)
	wantDigest := hex.EncodeToString(sum[:])
	prevName = meta.ActiveSecrets[key]
	env := m.backend.Systemd().Env

	// Always verify the secret exists in Podman (repairs if manually deleted while still in meta.toml),
	// and fail closed if an existing secret lacks a matching sublet.digest label.
	if _, existsErr := m.runner.Run(ctx, backend.Cmd{
		Name: "podman",
		Args: []string{"secret", "exists", newName},
		Env:  env,
	}); existsErr == nil {
		if err := m.verifyExistingDigest(ctx, env, newName, wantDigest); err != nil {
			return "", "", err
		}
	} else {
		if _, err := m.runner.Run(ctx, backend.Cmd{
			Name:  "podman",
			Args:  []string{"secret", "create", "--label", DigestLabel + "=" + wantDigest, newName, "-"},
			Env:   env,
			Stdin: strings.NewReader(value.Reveal()),
		}); err != nil {
			return "", "", fmt.Errorf("create podman secret %q: %s", newName, sanitizeErr(err, value))
		}
	}

	if prevName == newName {
		return newName, "", nil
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

type secretInspectEntry struct {
	Spec struct {
		Labels map[string]string `json:"Labels"`
	} `json:"Spec"`
}

func (m *Manager) verifyExistingDigest(ctx context.Context, env []string, name, wantDigest string) error {
	res, err := m.runner.Run(ctx, backend.Cmd{
		Name: "podman",
		Args: []string{"secret", "inspect", name},
		Env:  env,
	})
	if err != nil {
		return fmt.Errorf("inspect existing podman secret %q: %w", name, err)
	}
	var entries []secretInspectEntry
	if err := json.Unmarshal([]byte(res.Stdout), &entries); err != nil {
		return fmt.Errorf("parse podman secret inspect for %q: %w", name, err)
	}
	if len(entries) != 1 {
		return fmt.Errorf("unexpected podman secret inspect result count (%d) for %q", len(entries), name)
	}
	got := entries[0].Spec.Labels[DigestLabel]
	if got == "" {
		return fmt.Errorf("existing podman secret %q is missing required %s label", name, DigestLabel)
	}
	if subtle.ConstantTimeCompare([]byte(got), []byte(wantDigest)) != 1 {
		return fmt.Errorf("existing podman secret %q failed %s verification", name, DigestLabel)
	}
	return nil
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

// FilterMap returns a new map containing only entries from src whose keys appear in allowKeys.
func FilterMap(src map[string]string, allowKeys []string) map[string]string {
	if len(src) == 0 || len(allowKeys) == 0 {
		return nil
	}
	out := make(map[string]string, len(allowKeys))
	for _, k := range allowKeys {
		if v, ok := src[k]; ok {
			out[k] = v
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// StatusList compares meta.ActiveSecrets against deployedSecrets (from the active release)
// without manifest reference filtering (all active-only keys report StateStaged).
func StatusList(meta *state.Meta, deployedSecrets map[string]string) []KeyStatus {
	return StatusListWithRefs(meta, deployedSecrets, nil, false)
}

// StatusListWithRefs compares meta.ActiveSecrets against deployedSecrets and, when hasManifest
// is true, labels active keys not referenced by the active manifest as StateStagedUnused.
func StatusListWithRefs(meta *state.Meta, deployedSecrets map[string]string, referencedKeys []string, hasManifest bool) []KeyStatus {
	refSet := make(map[string]struct{}, len(referencedKeys))
	for _, k := range referencedKeys {
		refSet[k] = struct{}{}
	}
	keys := make(map[string]struct{}, len(meta.ActiveSecrets)+len(deployedSecrets))
	for k := range meta.ActiveSecrets {
		keys[k] = struct{}{}
	}
	for k := range deployedSecrets {
		keys[k] = struct{}{}
	}
	out := make([]KeyStatus, 0, len(keys))
	for _, k := range slices.Sorted(maps.Keys(keys)) {
		activeName, inActive := meta.ActiveSecrets[k]
		deployedName, inDeployed := deployedSecrets[k]
		var st KeyState
		switch {
		case inActive && !inDeployed:
			if hasManifest {
				if _, used := refSet[k]; !used {
					st = StateStagedUnused
				} else {
					st = StateStaged
				}
			} else {
				st = StateStaged
			}
		case !inActive && inDeployed:
			st = StateStagedRemoved
		case activeName != deployedName:
			st = StateStagedUpdated
		default:
			st = StateDeployed
		}
		out = append(out, KeyStatus{
			Key:        k,
			SecretName: activeName,
			UpdatedAt:  meta.SecretUpdated[k],
			State:      st,
		})
	}
	return out
}

// DiffKeys returns the sorted secret key names whose versioned secret name differs
// between activeSecrets and deployedSecrets (added, updated, or removed).
func DiffKeys(activeSecrets, deployedSecrets map[string]string) []string {
	var diff []string
	seen := make(map[string]struct{}, len(activeSecrets)+len(deployedSecrets))
	for k, v := range activeSecrets {
		seen[k] = struct{}{}
		if deployedSecrets[k] != v {
			diff = append(diff, k)
		}
	}
	for k, v := range deployedSecrets {
		if _, ok := seen[k]; ok {
			continue
		}
		if activeSecrets[k] != v {
			diff = append(diff, k)
		}
	}
	slices.Sort(diff)
	return diff
}

// HasAppSecrets reports whether Podman currently holds any secret belonging to app (<app>_*).
func (m *Manager) HasAppSecrets(ctx context.Context, app string) (bool, error) {
	if err := validate.AppName(app); err != nil {
		return false, err
	}
	env := m.backend.Systemd().Env
	res, err := m.runner.Run(ctx, backend.Cmd{
		Name: "podman",
		Args: []string{"secret", "ls", "--format", "{{.Name}}"},
		Env:  env,
	})
	if err != nil {
		return false, err
	}
	prefix := app + "_"
	for line := range strings.SplitSeq(res.Stdout, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), prefix) {
			return true, nil
		}
	}
	return false, nil
}

// PruneUnused deletes any podman secret belonging to meta.App that is not referenced
// in meta.ActiveSecrets or extraKeep (e.g. secret versions still referenced by on-disk
// Quadlet units between `sublet secret set` and the next `sublet deploy`).
func (m *Manager) PruneUnused(ctx context.Context, meta *state.Meta, extraKeep ...string) ([]string, error) {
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
	activeSet := make(map[string]struct{}, len(meta.ActiveSecrets)+len(extraKeep))
	for _, name := range meta.ActiveSecrets {
		activeSet[name] = struct{}{}
	}
	for _, name := range extraKeep {
		if name != "" {
			activeSet[name] = struct{}{}
		}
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

func sanitizeErr(err error, secret SecretValue) string {
	msg := err.Error()
	if raw := secret.Reveal(); raw != "" {
		msg = strings.ReplaceAll(msg, raw, "[REDACTED]")
	}
	return msg
}
