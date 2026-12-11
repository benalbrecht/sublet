package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"

	"github.com/benalbrecht/sublet/internal/atomicfile"
	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/manifest"
	"github.com/benalbrecht/sublet/internal/registry"
	"github.com/benalbrecht/sublet/internal/secrets"
	"github.com/benalbrecht/sublet/internal/sshclient"
	"github.com/benalbrecht/sublet/internal/state"
	"github.com/benalbrecht/sublet/internal/validate"
)

const stagingHintFmt = "Staged; run 'sublet redeploy -a %s' (or 'sublet deploy') to apply."

type secretCmd struct {
	Set    secretSetCmd    `cmd:"" help:"Set one or more versioned secrets (KEY=VALUE or --stdin KEY)."`
	Unset  secretUnsetCmd  `cmd:"" help:"Remove one or more secrets from an app."`
	Ls     secretLsCmd     `cmd:"" help:"List configured secret keys without revealing values."`
	Import secretImportCmd `cmd:"" help:"Import KEY=VALUE secrets from stdin (.env or JSON format)."`
}

type secretSetCmd struct {
	App   string   `name:"app" short:"a" help:"App name (inferred from sublet.toml when omitted)."`
	Stdin bool     `name:"stdin" help:"Read single secret value from stdin (with: secret set --stdin [-a <app>] <KEY>)."`
	JSON  bool     `name:"json" help:"Emit machine-readable disposition as JSON (key names and version tokens only, never secret values)."`
	Items []string `arg:"" optional:"" name:"items" help:"KEY=VALUE pairs, or single KEY when --stdin is set."`
}

type secretSetResult struct {
	App                 string            `json:"app"`
	MetaAllocations     int               `json:"meta_allocations,omitzero"`
	PurgingRejected     bool              `json:"purging_rejected,omitzero"`
	MetaSaved           bool              `json:"meta_saved,omitzero"`
	DurabilityUncertain bool              `json:"durability_uncertain,omitzero"`
	Keys                []string          `json:"keys,omitempty"`
	Tokens              map[string]string `json:"tokens,omitempty"`
	Error               string            `json:"error,omitempty"`
}

func (cmd *secretSetCmd) Execute(ctx context.Context, c *cli) error {
	fail := func(err error) error {
		if cmd.JSON {
			return writeJSONError(c, err)
		}
		return err
	}
	app, err := c.resolveApp(cmd.App)
	if err != nil {
		return fail(err)
	}
	entries, err := parseSecretSetEntries(cmd.Items, cmd.Stdin, c.stdin)
	if err != nil {
		return fail(err)
	}
	store, err := c.openStore(c.defaultBaseDir())
	if err != nil {
		return fail(err)
	}
	defer store.Close()

	b, err := c.backendFactory()
	if err != nil {
		return fail(err)
	}
	mgr := secrets.NewManager(b, c.runner)
	res, err := c.applySecretEntries(ctx, store, b, mgr, app, entries, true, !cmd.JSON)
	if cmd.JSON {
		if err != nil && res.Error == "" {
			res.Error = err.Error()
		}
		return writeJSONErrorValue(c, res, err)
	}
	return err
}

type secretUnsetCmd struct {
	App  string   `name:"app" short:"a" help:"App name (inferred from sublet.toml when omitted)."`
	JSON bool     `name:"json" help:"Emit machine-readable disposition as JSON (key names only, never secret values)."`
	Keys []string `arg:"" name:"keys" help:"Secret keys to unset."`
}

type secretUnsetResult struct {
	App             string   `json:"app"`
	Keys            []string `json:"keys,omitempty"`
	MetaSaved       bool     `json:"meta_saved,omitzero"`
	PurgingRejected bool     `json:"purging_rejected,omitzero"`
	Error           string   `json:"error,omitempty"`
}

func (cmd *secretUnsetCmd) Execute(_ context.Context, c *cli) error {
	fail := func(err error) error {
		if cmd.JSON {
			return writeJSONError(c, err)
		}
		return err
	}
	app, err := c.resolveApp(cmd.App)
	if err != nil {
		return fail(err)
	}
	store, err := c.openStore(c.defaultBaseDir())
	if err != nil {
		return fail(err)
	}
	defer store.Close()

	b, err := c.backendFactory()
	if err != nil {
		return fail(err)
	}
	mgr := secrets.NewManager(b, c.runner)
	err = store.WithExistingApp(app, func(tx *state.AppTx) error {
		meta := tx.Meta()
		for _, k := range cmd.Keys {
			if _, uErr := mgr.Unset(meta, k); uErr != nil {
				return uErr
			}
		}
		return tx.SaveMeta(meta)
	})
	if cmd.JSON {
		res := secretUnsetResult{
			App:       app,
			Keys:      cmd.Keys,
			MetaSaved: err == nil,
		}
		if err != nil {
			res.Keys = nil
			res.Error = err.Error()
			if errors.Is(err, state.ErrAppPurging) {
				res.PurgingRejected = true
			}
		}
		return writeJSONErrorValue(c, res, err)
	}
	if err != nil {
		return err
	}
	for _, k := range cmd.Keys {
		fmt.Fprintf(c.stdout, "Unset %s\n", k)
	}
	fmt.Fprintf(c.stdout, stagingHintFmt+"\n", app)
	return nil
}

type secretLsCmd struct {
	App  string `name:"app" short:"a" help:"App name (inferred from sublet.toml when omitted)."`
	JSON bool   `name:"json" help:"Emit secret key metadata as JSON (never secret values)."`
}

type secretListEntry struct {
	Key       string           `json:"key"`
	State     secrets.KeyState `json:"state"`
	UpdatedAt string           `json:"updated_at,omitempty"`
}

func (cmd *secretLsCmd) Execute(_ context.Context, c *cli) error {
	fail := func(err error) error {
		if cmd.JSON {
			return writeJSONError(c, err)
		}
		return err
	}
	app, err := c.resolveApp(cmd.App)
	if err != nil {
		return fail(err)
	}
	store, err := c.openStore(c.defaultBaseDir())
	if err != nil {
		return fail(err)
	}
	defer store.Close()

	meta, err := store.LoadMeta(app)
	if err != nil {
		return fail(err)
	}
	var (
		deployed    map[string]string
		refKeys     []string
		hasManifest bool
	)
	if meta.ActiveReleaseID != "" {
		snap, rawManifest, relErr := store.LoadRelease(app, meta.ActiveReleaseID)
		if relErr != nil {
			return fail(fmt.Errorf("load active release %q: %w", meta.ActiveReleaseID, relErr))
		}
		deployed = snap.DeployedSecrets
		if len(rawManifest) > 0 {
			if m, pErr := manifest.Parse(rawManifest); pErr == nil {
				refKeys = m.ReferencedSecrets()
				hasManifest = true
			}
		}
	}
	items := secrets.StatusListWithRefs(meta, deployed, refKeys, hasManifest)
	if cmd.JSON {
		out := make([]secretListEntry, 0, len(items))
		for _, it := range items {
			out = append(out, secretListEntry{
				Key:       it.Key,
				State:     it.State,
				UpdatedAt: it.UpdatedAt,
			})
		}
		return writeJSONValue(c, out)
	}
	if len(items) == 0 {
		fmt.Fprintln(c.stdout, "No secrets configured.")
		return nil
	}
	fmt.Fprintf(c.stdout, "%-24s %-18s %s\n", "KEY", "STATE", "UPDATED")
	for _, it := range items {
		fmt.Fprintf(c.stdout, "%-24s %-18s %s\n", it.Key, it.State, cmp.Or(it.UpdatedAt, "-"))
	}
	return nil
}

type secretImportCmd struct {
	App    string `name:"app" short:"a" help:"App name (inferred from sublet.toml when omitted)."`
	Format string `name:"format" default:"dotenv" enum:"dotenv,json" help:"Input format: dotenv or json."`
	JSON   bool   `name:"json" help:"Emit machine-readable disposition as JSON (key names and version tokens only, never secret values)."`
}

func (cmd *secretImportCmd) Execute(ctx context.Context, c *cli) error {
	fail := func(err error) error {
		if cmd.JSON {
			return writeJSONError(c, err)
		}
		return err
	}
	app, err := c.resolveApp(cmd.App)
	if err != nil {
		return fail(err)
	}
	var entries []secrets.Entry
	switch cmd.Format {
	case "json":
		entries, err = secrets.ParseJSON(c.stdin)
	default:
		entries, err = secrets.ParseDotEnv(c.stdin)
	}
	if err != nil {
		return fail(err)
	}
	if len(entries) == 0 {
		if cmd.JSON {
			return writeJSONValue(c, secretSetResult{App: app})
		}
		fmt.Fprintln(c.stdout, "No secrets found on stdin.")
		return nil
	}
	store, err := c.openStore(c.defaultBaseDir())
	if err != nil {
		return fail(err)
	}
	defer store.Close()

	b, err := c.backendFactory()
	if err != nil {
		return fail(err)
	}
	mgr := secrets.NewManager(b, c.runner)
	res, err := c.applySecretEntries(ctx, store, b, mgr, app, entries, true, !cmd.JSON)
	if cmd.JSON {
		if err != nil && res.Error == "" {
			res.Error = err.Error()
		}
		return writeJSONErrorValue(c, res, err)
	}
	return err
}

func parseSecretSetEntries(args []string, fromStdin bool, stdin io.Reader) ([]secrets.Entry, error) {
	if fromStdin {
		if len(args) != 1 {
			return nil, fmt.Errorf("usage: sublet secret set --stdin [-a <app>] <KEY>")
		}
		key := args[0]
		if err := validate.EnvKey(key); err != nil {
			return nil, err
		}
		const maxStdinSecretBytes = 1 << 20
		raw, err := io.ReadAll(io.LimitReader(stdin, maxStdinSecretBytes+1))
		if err != nil {
			return nil, fmt.Errorf("read secret from stdin: %w", err)
		}
		if len(raw) > maxStdinSecretBytes {
			return nil, fmt.Errorf("secret input exceeds %d byte limit", maxStdinSecretBytes)
		}
		if !utf8.Valid(raw) {
			return nil, fmt.Errorf("invalid secret value for %s: input must be valid UTF-8 (details redacted to protect secrets)", key)
		}
		val := strings.TrimSuffix(strings.TrimSuffix(string(raw), "\n"), "\r")
		return []secrets.Entry{{Key: key, Value: secrets.NewSecretValue(val)}}, nil
	}
	if len(args) < 1 {
		return nil, fmt.Errorf("usage: sublet secret set [-a <app>] KEY=VALUE [KEY2=VALUE2...]")
	}
	entries := make([]secrets.Entry, 0, len(args))
	for i, pair := range args {
		k, v, ok := strings.Cut(pair, "=")
		if !ok {
			return nil, fmt.Errorf("invalid secret argument at position %d: expected KEY=VALUE", i+1)
		}
		if err := validate.EnvKey(k); err != nil {
			return nil, err
		}
		if !utf8.ValidString(v) {
			return nil, fmt.Errorf("invalid secret value for %s: input must be valid UTF-8 (details redacted to protect secrets)", k)
		}
		entries = append(entries, secrets.Entry{Key: k, Value: secrets.NewSecretValue(v)})
	}
	return entries, nil
}

func (c *cli) applySecretEntries(ctx context.Context, store *state.Store, b backend.Backend, mgr *secrets.Manager, app string, entries []secrets.Entry, printDeployHint, emitText bool) (secretSetResult, error) {
	res := secretSetResult{App: app}
	allocations, err := store.WithEnsuredAppTracked(app, b.UIDOffsetForApp, func(tx *state.AppTx) error {
		meta := tx.Meta()
		dirty := false
		tokens := make(map[string]string, len(entries))
		keys := make([]string, 0, len(entries))
		for _, e := range entries {
			verName, _, err := mgr.Set(ctx, meta, e.Key, e.Value)
			if err != nil {
				if dirty {
					saveErr := tx.SaveMeta(meta)
					if saveErr == nil || errors.Is(saveErr, atomicfile.ErrDirSync) {
						res.MetaSaved = true
						res.DurabilityUncertain = errors.Is(saveErr, atomicfile.ErrDirSync)
						res.Keys = keys
						res.Tokens = tokens
					}
					if saveErr != nil {
						return errors.Join(err, fmt.Errorf("persist partial secrets: %w", saveErr))
					}
				}
				return err
			}
			dirty = true
			keys = append(keys, e.Key)
			tokens[e.Key] = verName
		}
		if err := tx.SaveMeta(meta); err != nil {
			if errors.Is(err, atomicfile.ErrDirSync) {
				res.MetaSaved = true
				res.DurabilityUncertain = true
				res.Keys = keys
				res.Tokens = tokens
			}
			return err
		}
		res.MetaSaved = true
		res.Keys = keys
		res.Tokens = tokens
		return nil
	})
	res.MetaAllocations = allocations
	if errors.Is(err, state.ErrAppPurging) {
		res.PurgingRejected = true
	}
	if emitText && res.MetaSaved {
		for _, k := range res.Keys {
			fmt.Fprintf(c.stdout, "Set %s\n", k)
		}
		if printDeployHint && len(res.Keys) > 0 {
			fmt.Fprintf(c.stdout, stagingHintFmt+"\n", app)
		}
	}
	return res, err
}

type registryCmd struct {
	Login  registryLoginCmd  `cmd:"" help:"Log in to an OCI registry (reads password from stdin)."`
	Logout registryLogoutCmd `cmd:"" help:"Log out of an OCI registry."`
}

type registryLoginCmd struct {
	Username string `name:"username" help:"Registry username (required for login)."`
	Registry string `arg:"" name:"registry" help:"OCI registry hostname."`
}

const maxRegistryPasswordBytes = 64 << 10 // 64 KiB

func (cmd *registryLoginCmd) Execute(ctx context.Context, c *cli) error {
	reg, err := registry.ParseRegistry(cmd.Registry)
	if err != nil {
		return err
	}
	if cmd.Username == "" {
		return fmt.Errorf("--username is required (pipe password on stdin)")
	}
	userName, err := registry.ParseUsername(cmd.Username)
	if err != nil {
		return err
	}
	pwBytes, err := io.ReadAll(io.LimitReader(c.stdin, maxRegistryPasswordBytes+1))
	if err != nil {
		return fmt.Errorf("read registry password from stdin: %w", err)
	}
	if len(pwBytes) > maxRegistryPasswordBytes {
		return fmt.Errorf("registry password exceeds maximum size (%d bytes)", maxRegistryPasswordBytes)
	}
	password := secrets.NewSecretValue(strings.TrimRight(string(pwBytes), "\r\n"))
	if password.IsEmpty() {
		return fmt.Errorf("registry password must be provided via stdin (e.g. echo \"$TOKEN\" | sublet registry login --username USER %s)", reg)
	}
	if c.remoteTarget.Remote {
		c.printTargetBanner("registry login", c.remoteTarget)
		if err := c.runRegistryRemote(ctx, "login",
			func() io.Reader { return strings.NewReader(password.Reveal() + "\n") },
			"sublet", "registry", "login", "--username", string(userName), string(reg),
		); err != nil {
			return err
		}
		fmt.Fprintf(c.stdout, "Logged in to %s on %s (builder + runtime)\n", reg, c.remoteTarget.DisplayTarget())
		return nil
	}
	b, err := c.backendFactory()
	if err != nil {
		return err
	}
	if err := registry.Login(ctx, b, c.runner, string(reg), string(userName), password); err != nil {
		return err
	}
	fmt.Fprintf(c.stdout, "Logged in to %s as %s\n", reg, userName)
	return nil
}

type registryLogoutCmd struct {
	Registry string `arg:"" name:"registry" help:"OCI registry hostname."`
}

func (cmd *registryLogoutCmd) Execute(ctx context.Context, c *cli) error {
	reg, err := registry.ParseRegistry(cmd.Registry)
	if err != nil {
		return err
	}
	if c.remoteTarget.Remote {
		c.printTargetBanner("registry logout", c.remoteTarget)
		if err := c.runRegistryRemote(ctx, "logout", nil,
			"sublet", "registry", "logout", string(reg),
		); err != nil {
			return err
		}
		fmt.Fprintf(c.stdout, "Logged out of %s on %s (builder + runtime)\n", reg, c.remoteTarget.DisplayTarget())
		return nil
	}
	b, err := c.backendFactory()
	if err != nil {
		return err
	}
	if err := registry.Logout(ctx, b, c.runner, string(reg)); err != nil {
		return err
	}
	fmt.Fprintf(c.stdout, "Logged out of %s\n", reg)
	return nil
}

func (c *cli) runRegistryRemote(ctx context.Context, op string, stdinPayload func() io.Reader, remoteArgs ...string) error {
	client := c.sshFactory(c.remoteTarget.Port)
	prefixed := append(sshclient.ProtocolPrefix(cliProtocol), remoteArgs...)
	for _, u := range []string{defaultBuilderUser, defaultRuntimeUser} {
		target, err := sshclient.Target(u, c.remoteTarget.Address)
		if err != nil {
			return err
		}
		var stdin io.Reader
		if stdinPayload != nil {
			stdin = stdinPayload()
		}
		if _, err := client.Run(ctx, target, stdin, prefixed...); err != nil {
			if code, ok := sshclient.ExitCode(err); ok && code == 255 {
				return formatSSHReachError(c.remoteTarget, target)
			}
			return fmt.Errorf("remote registry %s for %s: %w", op, u, err)
		}
	}
	return nil
}
