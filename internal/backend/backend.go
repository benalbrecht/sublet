package backend

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"io"
	"os/exec"
	"strings"
)

// ServiceUnsetEnvironment lists non-essential systemd --user manager variables
// stripped from Quadlet [Service] units and transient systemd-run containers
// so rootless Podman only sees the minimal environment it requires (HOME,
// XDG_RUNTIME_DIR, DBUS_SESSION_BUS_ADDRESS, PATH).
const ServiceUnsetEnvironment = "SSH_AUTH_SOCK GPG_AGENT_INFO USER LOGNAME SHELL LANG XDG_CONFIG_HOME XDG_DATA_HOME"

// Cmd describes an external command invocation executed via Runner.
type Cmd struct {
	Name  string
	Args  []string
	Env   []string
	Dir   string
	Stdin io.Reader
}

// RedactedArgs returns a copy of c.Args with `-e KEY=VAL`, `-eKEY=VAL`,
// `--env KEY=VAL`, and `--env=KEY=VAL` values masked as `KEY=[REDACTED]`
// across the full slice (including after `--` in `systemd-run ... -- podman run`).
func (c Cmd) RedactedArgs() []string {
	out := make([]string, 0, len(c.Args))
	for i := 0; i < len(c.Args); i++ {
		arg := c.Args[i]
		switch {
		case arg == "-e" || arg == "--env":
			out = append(out, arg)
			if i+1 < len(c.Args) {
				i++
				out = append(out, redactEnvPair(c.Args[i]))
			}
		case strings.HasPrefix(arg, "--env="):
			out = append(out, "--env="+redactEnvPair(strings.TrimPrefix(arg, "--env=")))
		case strings.HasPrefix(arg, "-e") && len(arg) > 2:
			rest := strings.TrimPrefix(arg, "-e")
			if k, _, ok := strings.Cut(rest, "="); ok {
				out = append(out, "-e"+k+"=[REDACTED]")
			} else {
				out = append(out, arg)
			}
		default:
			out = append(out, arg)
		}
	}
	return out
}

func redactEnvPair(s string) string {
	if k, _, ok := strings.Cut(s, "="); ok {
		return k + "=[REDACTED]"
	}
	return s
}

// Result holds captured command output.
type Result struct {
	Stdout string
	Stderr string
}

// Runner abstracts command execution so Tier 1 tests can verify orchestration
// without Podman or systemd installed.
type Runner interface {
	Run(ctx context.Context, cmd Cmd) (Result, error)
}

// ExecRunner executes synchronous commands against the local OS.
//
// Invariant: commands executed through ExecRunner must not be expected to outlive
// Run(). On context cancellation, the entire child process group is killed; on
// Linux, PR_SET_PDEATHSIG(SIGKILL) also terminates the direct child if the parent
// sublet process is killed with SIGKILL.
type ExecRunner struct{}

func (ExecRunner) Run(ctx context.Context, c Cmd) (Result, error) {
	cmd := exec.CommandContext(ctx, c.Name, c.Args...)
	if len(c.Env) > 0 {
		cmd.Env = append(cmd.Environ(), c.Env...)
	}
	if c.Dir != "" {
		cmd.Dir = c.Dir
	}
	if c.Stdin != nil {
		cmd.Stdin = c.Stdin
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := runManagedCmd(cmd)
	res := Result{Stdout: stdout.String(), Stderr: stderr.String()}
	if err != nil {
		baseErr := fmt.Errorf("%s %v failed: %w (stderr: %s)", c.Name, c.RedactedArgs(), err, res.Stderr)
		return res, ClassifyError(c, res, baseErr)
	}
	return res, nil
}

// SystemdTarget captures mode-specific systemd invocation details.
type SystemdTarget struct {
	UserMode   bool
	UnitDir    string // Quadlet unit files (.container, .network)
	SystemdDir string // Native systemd unit files (.timer); falls back to UnitDir when empty
	Env        []string
}

// TimerDir returns the directory where native systemd .timer units are installed.
func (t SystemdTarget) TimerDir() string {
	return cmp.Or(t.SystemdDir, t.UnitDir)
}

// SystemctlCmd constructs a systemctl command for this target.
func (t SystemdTarget) SystemctlCmd(args ...string) Cmd {
	full := make([]string, 0, len(args)+1)
	if t.UserMode {
		full = append(full, "--user")
	}
	full = append(full, args...)
	return Cmd{Name: "systemctl", Args: full, Env: t.Env}
}

// JournalctlCmd constructs a journalctl command for this target.
func (t SystemdTarget) JournalctlCmd(args ...string) Cmd {
	full := make([]string, 0, len(args)+1)
	if t.UserMode {
		full = append(full, "--user")
	}
	full = append(full, args...)
	return Cmd{Name: "journalctl", Args: full, Env: t.Env}
}

// VolumeBind specifies a single host-to-container bind mount for one-off containers.
type VolumeBind struct {
	HostPath      string
	ContainerPath string
	ReadOnly      bool
}

// OneOffRunSpec configures an isolated one-off container execution (used for both
// `deploy.release` hooks and `sublet run` commands).
type OneOffRunSpec struct {
	App            string
	ContainerName  string   // optional --name <name>
	SystemdUnit    string   // when non-empty, wraps execution in a transient systemd-run unit
	EntrypointSet  bool     // when true, emits --entrypoint (empty Entrypoint slice clears via "")
	Entrypoint     []string // optional ENTRYPOINT override (multi-arg encoded as JSON array)
	MultiContainer bool
	UIDOffset      int
	Image          string
	CmdArgs        []string
	Env            map[string]string
	Secrets        map[string]string // env key -> versioned podman secret name
	Volumes        []VolumeBind
	Interactive    bool
	MemLimit       string
	CPUQuota       string
}

// Backend isolates the runtime differences between Rootless (v0.1 default)
// and Rootful (v0.3 opt-in) modes.
type Backend interface {
	Mode() string
	Systemd() SystemdTarget
	Preflight(ctx context.Context) error
	ValidateQuadlets(ctx context.Context, units map[string]string, expectedServices []string) error
	UIDOffsetForApp(appID int) int
	ChownVolume(ctx context.Context, hostPath string, appUID, appGID, uidOffset int) error
	PurgeVolumeDir(ctx context.Context, hostPath string) error
	NetworkExists(ctx context.Context, app string) (bool, error)
	RemoveNetwork(ctx context.Context, app string) error
	HealNetworkDNS(ctx context.Context) error
	DisplacedAppUnits(ctx context.Context, app string) ([]string, error)
	NetworkDirectives(app string, multiContainer bool) []string
	ValidateNetworkDirectives(app string, multiContainer bool, networks []string) error
	OneOffRunCmd(spec OneOffRunSpec) Cmd
	ExecContainerCmd(unitBase string, interactive bool, cmdArgs []string) Cmd
	ForceRemoveContainerCmd(ctrName string) Cmd
	ListAppContainersCmd(app string) Cmd
	ListAppNetworksCmd() Cmd
	InspectContainerLabelCmd(ctrName, labelKey string) Cmd
	BuildScopeArgs(memLimit, cpuQuota string) []string
}
