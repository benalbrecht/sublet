package backendtest

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/benalbrecht/sublet/internal/backend"
)

// Secret models an in-memory Podman secret with its raw value and labels.
type Secret struct {
	Value  string
	Labels map[string]string
}

type secretInspectEntry struct {
	Spec struct {
		Labels map[string]string `json:"Labels"`
	} `json:"Spec"`
}

// Runner is a concurrency-safe fake backend.Runner with an in-memory Podman
// secret store (supporting create --label, exists, inspect JSON, ls, rm) and
// optional Before/Handle hooks for per-test fault injection and custom outputs.
type Runner struct {
	mu sync.Mutex

	Cmds           []backend.Cmd
	Secrets        map[string]Secret
	RemovedSecrets []string

	// Before, if set, runs before command handling; returning non-nil fails the call.
	Before func(cmd backend.Cmd) error
	// Handle, if set, overrides built-in behavior when it returns handled=true.
	Handle func(cmd backend.Cmd) (res backend.Result, handled bool, err error)
	// SecretCreateErr, if set, causes `podman secret create` to fail with an error
	// echoing stdin (useful for testing secret redaction).
	SecretCreateErr error

	systemd *systemdModel
}

// NewRunner creates an initialized Runner ready for concurrent use.
func NewRunner() *Runner {
	return &Runner{
		Secrets: map[string]Secret{},
	}
}

// DescribeCmd returns a concise human-readable command line for test assertions.
func DescribeCmd(cmd backend.Cmd) string {
	if len(cmd.Args) == 0 {
		return cmd.Name
	}
	return cmd.Name + " " + strings.Join(cmd.Args, " ")
}

// SeedSecret inserts or replaces an in-memory secret.
func (r *Runner) SeedSecret(name, value string, labels map[string]string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.Secrets == nil {
		r.Secrets = map[string]Secret{}
	}
	var lblCopy map[string]string
	if labels != nil {
		lblCopy = maps.Clone(labels)
	}
	r.Secrets[name] = Secret{Value: value, Labels: lblCopy}
}

// HasSecret reports whether name exists in the in-memory secret store.
func (r *Runner) HasSecret(name string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.Secrets[name]
	return ok
}

// GetSecret returns a copy of the stored secret if present.
func (r *Runner) GetSecret(name string) (Secret, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s, ok := r.Secrets[name]
	if !ok {
		return Secret{}, false
	}
	if s.Labels != nil {
		s.Labels = maps.Clone(s.Labels)
	}
	return s, true
}

// DeleteSecret removes name from the in-memory secret store without recording an rm command.
func (r *Runner) DeleteSecret(name string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.Secrets, name)
}

// SecretNames returns all stored secret names in sorted order.
func (r *Runner) SecretNames() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Sorted(maps.Keys(r.Secrets))
}

// SnapshotCmds returns a copy of all recorded commands.
func (r *Runner) SnapshotCmds() []backend.Cmd {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.Cmds)
}

// DescribedCmds returns DescribeCmd for every recorded command.
func (r *Runner) DescribedCmds() []string {
	cmds := r.SnapshotCmds()
	out := make([]string, len(cmds))
	for i, c := range cmds {
		out[i] = DescribeCmd(c)
	}
	return out
}

// ResetCmds clears the recorded command history.
func (r *Runner) ResetCmds() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.Cmds = nil
}

// Run records cmd, invokes Before/Handle hooks, and handles `podman secret` subcommands.
func (r *Runner) Run(_ context.Context, cmd backend.Cmd) (backend.Result, error) {
	r.mu.Lock()
	r.Cmds = append(r.Cmds, cmd)
	before := r.Before
	handle := r.Handle
	r.mu.Unlock()

	if before != nil {
		if err := before(cmd); err != nil {
			return backend.Result{}, err
		}
	}
	if handle != nil {
		if res, handled, err := handle(cmd); handled {
			return res, err
		}
	}
	if cmd.Name == "podman" && len(cmd.Args) >= 2 && cmd.Args[0] == "secret" {
		return r.handlePodmanSecret(cmd)
	}
	if res, handled, err := r.handleSystemdOrPodman(cmd); handled {
		return res, err
	}
	return backend.Result{}, nil
}

func (r *Runner) handlePodmanSecret(cmd backend.Cmd) (backend.Result, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.Secrets == nil {
		r.Secrets = map[string]Secret{}
	}
	switch cmd.Args[1] {
	case "exists":
		if len(cmd.Args) < 3 {
			return backend.Result{}, errors.New("missing secret name")
		}
		if _, ok := r.Secrets[cmd.Args[2]]; ok {
			return backend.Result{}, nil
		}
		return backend.Result{}, errors.New("secret not found")
	case "inspect":
		return r.handleSecretInspectLocked(cmd.Args)
	case "create":
		return r.handleSecretCreateLocked(cmd)
	case "ls":
		names := slices.Sorted(maps.Keys(r.Secrets))
		return backend.Result{Stdout: strings.Join(names, "\n") + "\n"}, nil
	case "rm":
		if len(cmd.Args) >= 3 {
			delete(r.Secrets, cmd.Args[2])
			r.RemovedSecrets = append(r.RemovedSecrets, cmd.Args[2])
		}
		return backend.Result{}, nil
	default:
		return backend.Result{}, fmt.Errorf("unknown podman secret subcommand %q", cmd.Args[1])
	}
}

func (r *Runner) handleSecretInspectLocked(args []string) (backend.Result, error) {
	if len(args) < 3 {
		return backend.Result{}, errors.New("missing secret name")
	}
	entry, ok := r.Secrets[args[2]]
	if !ok {
		return backend.Result{}, errors.New("secret not found")
	}
	payload, err := json.Marshal([]secretInspectEntry{{
		Spec: struct {
			Labels map[string]string `json:"Labels"`
		}{Labels: entry.Labels},
	}})
	if err != nil {
		return backend.Result{}, err
	}
	return backend.Result{Stdout: string(payload)}, nil
}

func (r *Runner) handleSecretCreateLocked(cmd backend.Cmd) (backend.Result, error) {
	var raw []byte
	if cmd.Stdin != nil {
		raw, _ = io.ReadAll(cmd.Stdin)
	}
	if r.SecretCreateErr != nil {
		return backend.Result{}, fmt.Errorf("%w: %s", r.SecretCreateErr, string(raw))
	}
	labels := map[string]string{}
	var name string
	for i := 2; i < len(cmd.Args); i++ {
		if cmd.Args[i] == "--label" && i+1 < len(cmd.Args) {
			i++
			if k, v, ok := strings.Cut(cmd.Args[i], "="); ok {
				labels[k] = v
			}
			continue
		}
		if cmd.Args[i] != "-" && name == "" {
			name = cmd.Args[i]
		}
	}
	r.Secrets[name] = Secret{Value: string(raw), Labels: labels}
	return backend.Result{}, nil
}
