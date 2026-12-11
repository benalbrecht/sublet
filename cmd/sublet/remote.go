package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"reflect"
	"strings"

	"github.com/alecthomas/kong"

	"github.com/benalbrecht/sublet/internal/clientcfg"
	"github.com/benalbrecht/sublet/internal/secrets"
	"github.com/benalbrecht/sublet/internal/sshclient"
	"github.com/benalbrecht/sublet/internal/validate"
)

const (
	cliProtocol        = 2
	defaultBuilderUser = "sublet-builder"
	defaultRuntimeUser = "sublet-runtime"
)

// exitCodeError carries a remote or container child exit status so runMain()
// propagates it without printing a duplicate `sublet: exit status N` line.
type exitCodeError struct {
	code int
}

func (e exitCodeError) Error() string {
	return fmt.Sprintf("exit status %d", e.code)
}

func (e exitCodeError) ExitCode() int {
	return e.code
}

// targetBannerCommands is the exact set of 13 mutating remote commands that
// emit a target banner on stderr (never stdout).
var targetBannerCommands = map[string]bool{
	"deploy":          true,
	"redeploy":        true,
	"rollback":        true,
	"stop":            true,
	"start":           true,
	"maintenance":     true,
	"rm":              true,
	"secret set":      true,
	"secret unset":    true,
	"secret import":   true,
	"egress apply":    true,
	"registry login":  true,
	"registry logout": true,
}

var specializedRemoteCommands = map[string]bool{
	"deploy":          true,
	"registry login":  true,
	"registry logout": true,
	"doctor":          true,
}

var localOnlyHostCommands = map[string]bool{
	"tls acme":     true,
	"tls wildcard": true,
	"tls disable":  true,
}

func kongCommandPath(kctx *kong.Context) string {
	var parts []string
	for _, p := range kctx.Path {
		if p.Command != nil {
			parts = append(parts, p.Command.Name)
		}
	}
	return strings.Join(parts, " ")
}

func kongJSONFlagTrue(kctx *kong.Context) bool {
	for _, p := range kctx.Path {
		if p.Flag != nil && p.Flag.Name == "json" && p.Flag.Set && p.Flag.Target.Kind() == reflect.Bool {
			return p.Flag.Target.Bool()
		}
	}
	return false
}

func formatSSHReachError(target clientcfg.ResolvedTarget, sshDest string) error {
	if target.ConfigExists && target.Alias == "" && target.Input != "" {
		return fmt.Errorf("cannot reach host %s (no [hosts.%s] in config.toml; tried it as a hostname)", sshDest, target.Input)
	}
	return fmt.Errorf("cannot reach host %s", sshDest)
}

func mapSSHError(err error, target clientcfg.ResolvedTarget, sshDest string) error {
	if err == nil {
		return nil
	}
	if code, ok := sshclient.ExitCode(err); ok && code == 255 {
		return formatSSHReachError(target, sshDest)
	}
	return err
}

func (c *cli) printTargetBanner(cmdPath string, target clientcfg.ResolvedTarget) {
	if targetBannerCommands[cmdPath] {
		fmt.Fprintf(c.stderr, "sublet: target %s\n", target.DisplayTarget())
	}
}

func (c *cli) forwardRemote(ctx context.Context, kctx *kong.Context, cmdPath string, target clientcfg.ResolvedTarget) error {
	jsonMode := kongJSONFlagTrue(kctx)
	fail := func(err error) error {
		if jsonMode {
			return writeJSONError(c, err)
		}
		return err
	}

	rtTarget, err := sshclient.Target(defaultRuntimeUser, target.Address)
	if err != nil {
		return fail(err)
	}

	spec, err := c.buildRemoteForwardSpec(kctx, cmdPath)
	if err != nil {
		return fail(err)
	}
	if !jsonMode {
		c.printTargetBanner(cmdPath, target)
	}

	remoteArgs := append(sshclient.ProtocolPrefix(cliProtocol), "sublet")
	if spec.exitOnStdinEOF {
		remoteArgs = append(remoteArgs, "--exit-on-stdin-eof")
	}
	remoteArgs = append(remoteArgs, spec.args...)

	stdin := spec.stdin
	if spec.exitOnStdinEOF {
		pr, pw, pipeErr := os.Pipe()
		if pipeErr != nil {
			return fail(fmt.Errorf("create ssh stdin pipe: %w", pipeErr))
		}
		defer func() { _ = pr.Close() }()
		defer func() { _ = pw.Close() }()
		stopClose := context.AfterFunc(ctx, func() { _ = pw.Close() })
		defer stopClose()
		stdin = pr
	}

	client := &sshclient.Client{Port: target.Port}
	client.PruneStaleControlSockets(ctx)
	sshCmd, err := client.Command(rtTarget, sshclient.ExecOptions{
		AllocateTTY: spec.allocateTTY,
		Stdin:       stdin,
	}, remoteArgs...)
	if err != nil {
		return fail(err)
	}

	if err := c.passthrough(ctx, sshCmd); err != nil {
		if code, ok := sshclient.ExitCode(err); ok {
			if code == 255 {
				return fail(formatSSHReachError(target, rtTarget))
			}
			return exitCodeError{code: code}
		}
		return fail(err)
	}
	return nil
}

type remoteForwardSpec struct {
	args           []string
	stdin          io.Reader
	allocateTTY    bool
	exitOnStdinEOF bool
}

func localOnlyFlags(extra ...string) map[string]bool {
	skip := map[string]bool{
		"host":              true,
		"ssh-port":          true,
		"chdir":             true,
		"exit-on-stdin-eof": true,
		"version":           true,
		"help":              true,
		"app":               true,
	}
	for _, k := range extra {
		skip[k] = true
	}
	return skip
}

func (c *cli) buildRemoteForwardSpec(kctx *kong.Context, cmdPath string) (remoteForwardSpec, error) {
	selected := kctx.Selected()
	if selected == nil {
		return remoteForwardSpec{}, fmt.Errorf("no command selected")
	}
	cmd, ok := resolveCommand(selected.Target)
	if !ok {
		return remoteForwardSpec{}, fmt.Errorf("internal error: command %q does not implement Execute", cmdPath)
	}

	// Special case: `secret set` with KEY=VALUE pairs converts to stdin JSON and runs
	// `secret import --format json` remotely so secret values never appear in SSH argv.
	if setCmd, isSet := cmd.(*secretSetCmd); isSet && !setCmd.Stdin {
		return c.buildSecretSetForwardSpec(kctx, setCmd)
	}

	args := strings.Fields(cmdPath)
	args = append(args, collectSetFlags(kctx, localOnlyFlags())...)

	spec := remoteForwardSpec{args: args}
	if err := c.applyCommandForwardDetails(cmd, &spec); err != nil {
		return remoteForwardSpec{}, err
	}
	return spec, nil
}

func (c *cli) buildSecretSetForwardSpec(kctx *kong.Context, setCmd *secretSetCmd) (remoteForwardSpec, error) {
	app, err := c.resolveApp(setCmd.App)
	if err != nil {
		return remoteForwardSpec{}, err
	}
	entries, err := parseSecretSetEntries(setCmd.Items, false, nil)
	if err != nil {
		return remoteForwardSpec{}, err
	}
	payload, err := secrets.FormatJSON(entries)
	if err != nil {
		return remoteForwardSpec{}, err
	}

	args := []string{"secret", "import", "--format=json", "-a", app}
	args = append(args, collectSetFlags(kctx, localOnlyFlags("stdin"))...)
	return remoteForwardSpec{
		args:  args,
		stdin: bytes.NewReader(payload),
	}, nil
}

func (c *cli) applyCommandForwardDetails(cmd command, spec *remoteForwardSpec) error {
	switch typed := cmd.(type) {
	case *statusCmd:
		app := typed.App
		if app == "" && c.chdir != "" {
			var err error
			app, err = c.resolveApp("")
			if err != nil {
				return err
			}
		}
		return appendOptionalAppFlag(app, spec, true)
	case *historyCmd:
		app, err := c.resolveHistoryApp(typed.App, typed.All)
		if err != nil {
			return err
		}
		return appendOptionalAppFlag(app, spec, true)
	case *egressLsCmd:
		spec.exitOnStdinEOF = true
		return nil
	case *tlsStatusCmd:
		spec.exitOnStdinEOF = true
		return nil
	case *mcpCmd:
		spec.stdin = c.stdin
		return nil
	case *redeployCmd:
		return c.appendResolvedApp(typed.App, spec, true)
	case *rollbackCmd:
		return c.appendResolvedApp(typed.App, spec, true)
	case *stopCmd:
		return c.appendResolvedApp(typed.App, spec, true)
	case *startCmd:
		return c.appendResolvedApp(typed.App, spec, true)
	case *logsCmd:
		if typed.Lines < 0 {
			return fmt.Errorf("--lines must be >= 0 (got %d)", typed.Lines)
		}
		return c.appendResolvedApp(typed.App, spec, true)
	case *releasesCmd:
		return c.appendResolvedApp(typed.App, spec, true)
	case *diagnoseCmd:
		return c.appendResolvedApp(typed.App, spec, true)
	case *secretLsCmd:
		return c.appendResolvedApp(typed.App, spec, true)
	case *secretImportCmd:
		spec.stdin = c.stdin
		return c.appendResolvedApp(typed.App, spec, false)
	case *secretSetCmd: // --stdin path
		if len(typed.Items) != 1 {
			return fmt.Errorf("usage: sublet secret set --stdin [-a <app>] <KEY>")
		}
		if err := validate.EnvKey(typed.Items[0]); err != nil {
			return err
		}
		if err := c.appendResolvedApp(typed.App, spec, false); err != nil {
			return err
		}
		spec.args = append(spec.args, typed.Items[0])
		spec.stdin = c.stdin
		return nil
	case *secretUnsetCmd:
		if err := c.appendResolvedApp(typed.App, spec, true); err != nil {
			return err
		}
		spec.args = append(spec.args, typed.Keys...)
		return nil
	case *maintenanceCmd:
		if typed.State != "on" && typed.State != "off" {
			return fmt.Errorf("invalid maintenance state %q: expected on or off", typed.State)
		}
		if err := c.appendResolvedApp(typed.App, spec, true); err != nil {
			return err
		}
		spec.args = append(spec.args, typed.State)
		return nil
	case *rmCmd:
		if err := validate.AppName(typed.App); err != nil {
			return err
		}
		if typed.PurgeData && !typed.Yes {
			if err := confirmPurgeData(c, c.defaultBaseDir(), typed.App); err != nil {
				return err
			}
			spec.args = append(spec.args, "--yes")
		}
		spec.args = append(spec.args, typed.App)
		spec.exitOnStdinEOF = true
		return nil
	case *egressApplyCmd:
		return c.applyEgressForwardDetails(typed, spec)
	case *execCmd:
		return c.applyExecForwardDetails(typed, spec)
	case *runCmd:
		return c.applyRunForwardDetails(typed, spec)
	default:
		return fmt.Errorf("internal error: command %T does not support remote forwarding", cmd)
	}
}

func appendOptionalAppFlag(app string, spec *remoteForwardSpec, exitOnEOF bool) error {
	if app != "" {
		if err := validate.AppName(app); err != nil {
			return err
		}
		spec.args = append(spec.args, "-a", app)
	}
	spec.exitOnStdinEOF = exitOnEOF
	return nil
}

func (c *cli) appendResolvedApp(explicit string, spec *remoteForwardSpec, exitOnEOF bool) error {
	app, err := c.resolveApp(explicit)
	if err != nil {
		return err
	}
	spec.args = append(spec.args, "-a", app)
	spec.exitOnStdinEOF = exitOnEOF
	return nil
}

func (c *cli) applyEgressForwardDetails(typed *egressApplyCmd, spec *remoteForwardSpec) error {
	if typed.All && len(typed.Apps) > 0 {
		return fmt.Errorf("cannot specify both --all and -a/--app")
	}
	if !typed.All {
		if len(typed.Apps) == 0 {
			app, err := c.resolveApp("")
			if err != nil {
				return err
			}
			spec.args = append(spec.args, "-a", app)
		} else {
			for _, app := range typed.Apps {
				if err := validate.AppName(app); err != nil {
					return err
				}
				spec.args = append(spec.args, "-a", app)
			}
		}
	}
	spec.exitOnStdinEOF = true
	return nil
}

func (c *cli) applyExecForwardDetails(typed *execCmd, spec *remoteForwardSpec) error {
	if _, _, err := parseExecArgs(typed.Args); err != nil {
		return err
	}
	if err := c.appendResolvedApp(typed.App, spec, false); err != nil {
		return err
	}
	spec.args = append(spec.args, typed.Args...)
	spec.stdin = c.stdin
	spec.allocateTTY = typed.Interactive && c.stdinIsTTY()
	return nil
}

func (c *cli) applyRunForwardDetails(typed *runCmd, spec *remoteForwardSpec) error {
	if _, _, err := parseRunArgs(typed.Service, typed.Entrypoint, typed.Args); err != nil {
		return err
	}
	if err := c.appendResolvedApp(typed.App, spec, false); err != nil {
		return err
	}
	spec.args = append(spec.args, typed.Args...)
	spec.stdin = c.stdin
	spec.allocateTTY = typed.Interactive && c.stdinIsTTY()
	return nil
}

// collectSetFlags reconstructs CLI flags strictly from flags explicitly set by the user (Flag.Set).
func collectSetFlags(kctx *kong.Context, skip map[string]bool) []string {
	var (
		out  []string
		seen = map[string]bool{}
	)
	for _, p := range kctx.Path {
		f := p.Flag
		if f == nil || !f.Set || skip[f.Name] || seen[f.Name] {
			continue
		}
		seen[f.Name] = true
		out = append(out, encodeFlagValue(f)...)
	}
	return out
}

func encodeFlagValue(f *kong.Flag) []string {
	v := f.Target
	if !v.IsValid() {
		return nil
	}
	if v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return nil
		}
		v = v.Elem()
	}
	switch v.Kind() {
	case reflect.Bool:
		if v.Bool() {
			return []string{"--" + f.Name}
		}
		return []string{"--" + f.Name + "=false"}
	case reflect.Slice:
		var out []string
		for i := range v.Len() {
			out = append(out, "--"+f.Name+"="+fmt.Sprint(v.Index(i).Interface()))
		}
		return out
	default:
		return []string{"--" + f.Name + "=" + fmt.Sprint(v.Interface())}
	}
}

func (c *cli) maybeAppendWorkstationHint(err error) error {
	if err == nil || c.effectiveGOOS() != "linux" || !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if strings.TrimSpace(c.getenv("SUBLET_DIR")) != "" {
		return err
	}
	statFn := c.statPath
	if statFn == nil {
		statFn = os.Stat
	}
	if _, statErr := statFn("/var/lib/sublet"); errors.Is(statErr, os.ErrNotExist) {
		return fmt.Errorf("%w\nhint: if this is a workstation, pass --host <host>, set SUBLET_HOST, or set default_host in ~/.config/sublet/config.toml", err)
	}
	return err
}
