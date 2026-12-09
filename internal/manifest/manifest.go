package manifest

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/benalbrecht/sublet/internal/validate"
)

var (
	memoryLimitRe = regexp.MustCompile(`^(?:infinity|(100|[1-9][0-9]?)%|([1-9][0-9]*)(?:([KMGTPE])i?B?|B)?)$`)
	cpuQuotaRe    = regexp.MustCompile(`^[1-9][0-9]*(?:\.[0-9]+)?%$`)
)

// Strategy selects how traffic transitions during a deploy.
type Strategy string

const (
	StrategyBlueGreen Strategy = "blue-green"
	StrategyRecreate  Strategy = "recreate"
)

const (
	// MaxRoutes caps the number of [[routes]] entries per manifest.
	MaxRoutes = 8
)

// Manifest represents an application's sublet.toml file.
type Manifest struct {
	App        string                  `toml:"app"`
	Build      BuildConfig             `toml:"build"`
	Env        map[string]string       `toml:"env"`
	SecretRefs map[string]string       `toml:"-"`
	Deploy     DeployConfig            `toml:"deploy"`
	Resources  ResourceConfig          `toml:"resources"`
	Web        WebConfig               `toml:"web"`
	Routes     []RouteConfig           `toml:"routes"`
	Workers    map[string]WorkerConfig `toml:"workers"`
	Cron       map[string]CronConfig   `toml:"cron"`
	Addons     map[string]AddonConfig  `toml:"addons"`
	Telemetry  TelemetryConfig         `toml:"telemetry"`
}

// RouteVisibility controls which Traefik entrypoints expose a [[routes]] entry.
type RouteVisibility string

const (
	VisibilityPublic   RouteVisibility = "public"
	VisibilityInternal RouteVisibility = "internal"
	VisibilityBoth     RouteVisibility = "both"
)

// RouteConfig defines one HTTP(S) ingress route exposed behind Traefik.
type RouteConfig struct {
	Port        int             `toml:"port"`
	Domains     []string        `toml:"domains"`
	MaxBodySize string          `toml:"max_body_size"`
	Visibility  RouteVisibility `toml:"visibility"`
}

type BuildConfig struct {
	Dockerfile string `toml:"dockerfile"`
	Target     string `toml:"target"`
	Image      string `toml:"image"`
}

type DeployConfig struct {
	Release              Command       `toml:"release"`
	ReleaseEntrypoint    Entrypoint    `toml:"release_entrypoint"`
	ReleaseVolumes       []string      `toml:"release_volumes"`
	ParsedReleaseVolumes []VolumeMount `toml:"-"`
	Strategy             Strategy      `toml:"strategy"`
	StrategyExplicit     bool          `toml:"-"`
	AutoRollback         *bool         `toml:"auto_rollback"`
	DeployTimeout        string        `toml:"deploy_timeout"`
	DrainTimeout         string        `toml:"drain_timeout"`
}

type ResourceConfig struct {
	Memory string `toml:"memory"`
	CPU    string `toml:"cpu"`
}

type WebConfig struct {
	Healthcheck              string            `toml:"healthcheck"`
	HealthcheckPort          int               `toml:"healthcheck_port"`
	HealthcheckAllowRedirect *bool             `toml:"healthcheck_allow_redirect"`
	Strategy                 Strategy          `toml:"strategy"`
	Entrypoint               Entrypoint        `toml:"entrypoint"`
	Command                  Command           `toml:"command"`
	Env                      map[string]string `toml:"env"`
	SecretRefs               map[string]string `toml:"-"`
	ReadOnly                 bool              `toml:"read_only"`
	CapDrop                  []string          `toml:"cap_drop"`
	Volumes                  []string          `toml:"volumes"`
	ParsedVolumes            []VolumeMount     `toml:"-"`
	Files                    []string          `toml:"files"`
	ParsedFiles              []FileMount       `toml:"-"`
}

// HealthcheckAllowsRedirect reports whether 3xx HTTP responses count as healthy
// during readiness and diagnostic probes. Defaults to true unless explicitly set to false.
func (w WebConfig) HealthcheckAllowsRedirect() bool {
	return w.HealthcheckAllowRedirect == nil || *w.HealthcheckAllowRedirect
}

type WorkerConfig struct {
	Entrypoint    Entrypoint        `toml:"entrypoint"`
	Command       Command           `toml:"command"`
	Env           map[string]string `toml:"env"`
	SecretRefs    map[string]string `toml:"-"`
	ReadOnly      bool              `toml:"read_only"`
	CapDrop       []string          `toml:"cap_drop"`
	Volumes       []string          `toml:"volumes"`
	ParsedVolumes []VolumeMount     `toml:"-"`
	Files         []string          `toml:"files"`
	ParsedFiles   []FileMount       `toml:"-"`
}

type CronConfig struct {
	OnCalendar    string            `toml:"on_calendar"`
	Schedule      string            `toml:"schedule"`
	Entrypoint    Entrypoint        `toml:"entrypoint"`
	Command       Command           `toml:"command"`
	Env           map[string]string `toml:"env"`
	SecretRefs    map[string]string `toml:"-"`
	ReadOnly      bool              `toml:"read_only"`
	CapDrop       []string          `toml:"cap_drop"`
	Volumes       []string          `toml:"volumes"`
	ParsedVolumes []VolumeMount     `toml:"-"`
	Files         []string          `toml:"files"`
	ParsedFiles   []FileMount       `toml:"-"`
}

type AddonConfig struct {
	Image         string            `toml:"image"`
	Entrypoint    Entrypoint        `toml:"entrypoint"`
	Command       Command           `toml:"command"`
	Healthcheck   Command           `toml:"healthcheck"`
	Env           map[string]string `toml:"env"`
	SecretRefs    map[string]string `toml:"-"`
	ReadOnly      bool              `toml:"read_only"`
	CapDrop       []string          `toml:"cap_drop"`
	Volumes       []string          `toml:"volumes"`
	ParsedVolumes []VolumeMount     `toml:"-"`
	Files         []string          `toml:"files"`
	ParsedFiles   []FileMount       `toml:"-"`
}

// TelemetryConfig enables the managed UDS-bridged O11y sidecar on app_<app>_net.
type TelemetryConfig struct {
	OTLP            bool   `toml:"otlp"`
	MetricsPath     string `toml:"metrics_path"`
	MetricsPort     int    `toml:"metrics_port"`
	MetricsInterval string `toml:"metrics_interval"`
}

const (
	DefaultMetricsInterval = 30 * time.Second
	MinMetricsInterval     = 10 * time.Second
	MaxMetricsInterval     = 5 * time.Minute
	O11yNetworkAlias       = "otel"
)

// VolumeMount is a parsed "<name>:<container_path>[:uid=U,gid=G]" specification.
type VolumeMount struct {
	Name   string
	Target string
	UID    *int
	GID    *int
}

// Load reads and validates a manifest file from a sandboxed *os.Root.
func Load(root *os.Root, name string) (*Manifest, error) {
	data, err := root.ReadFile(name)
	if err != nil {
		return nil, fmt.Errorf("read manifest %q: %w", name, err)
	}
	return Parse(data)
}

// Parse decodes, normalizes defaults, and strictly validates raw TOML bytes.
func Parse(data []byte) (*Manifest, error) {
	var m Manifest
	md, err := toml.Decode(string(data), &m)
	if err != nil {
		return nil, fmt.Errorf("parse sublet.toml: %w", err)
	}
	if undecoded := md.Undecoded(); len(undecoded) > 0 {
		for _, key := range undecoded {
			if len(key) > 0 && key[len(key)-1] == "secret_env" {
				return nil, fmt.Errorf("%s has been removed; reference secrets in env instead, e.g. env = { TARGET = \"${secret:KEY}\" }", key.String())
			}
		}
		return nil, fmt.Errorf("unknown field(s) in sublet.toml: %v", undecoded)
	}
	if err := m.applyDefaultsAndValidate(); err != nil {
		return nil, err
	}
	return &m, nil
}

// ParseAppName leniently extracts and validates only the top-level `app` key from
// raw sublet.toml bytes, ignoring unknown fields and other manifest validation errors
// so operational commands (logs, rollback, diagnose) still work while a manifest is
// being edited.
func ParseAppName(data []byte) (string, error) {
	var doc struct {
		App string `toml:"app"`
	}
	if _, err := toml.Decode(string(data), &doc); err != nil {
		return "", fmt.Errorf("parse sublet.toml: %w", err)
	}
	if doc.App == "" {
		return "", fmt.Errorf("sublet.toml does not set an 'app' name")
	}
	if err := validate.AppName(doc.App); err != nil {
		return "", err
	}
	return doc.App, nil
}

func (m *Manifest) applyDefaultsAndValidate() error {
	var errs []error
	record := func(err error) {
		if err != nil {
			errs = append(errs, err)
		}
	}
	record(m.validateIdentity())
	record(m.validateRoutes())
	record(m.validateBuild())
	plainEnv, secretRefs, envErr := parseEnvAndSecrets("env", m.Env)
	if envErr != nil {
		errs = append(errs, envErr)
	} else {
		m.Env = plainEnv
		m.SecretRefs = secretRefs
	}
	record(m.validateDeploy())
	record(m.validateResources())
	record(m.validateWeb())
	record(m.validateWorkers())
	record(m.validateCron())
	record(m.validateAddons())
	if len(errs) == 0 {
		record(m.validateVolumeConflicts())
		if n := len(m.AllUniqueFileSources()); n > MaxFilesPerRelease {
			record(fmt.Errorf("files: at most %d distinct source files allowed per release (got %d)", MaxFilesPerRelease, n))
		}
	}
	record(m.validateTelemetry())
	return errors.Join(errs...)
}

func (m *Manifest) validateIdentity() error {
	return validate.AppName(m.App)
}

func (m *Manifest) validateRoutes() error {
	if len(m.Routes) == 0 {
		return fmt.Errorf("routes: at least one [[routes]] entry is required")
	}
	if len(m.Routes) > MaxRoutes {
		return fmt.Errorf("routes: at most %d routes allowed (got %d)", MaxRoutes, len(m.Routes))
	}
	seenDomains := make(map[string]struct{}, len(m.Routes))
	for i, r := range m.Routes {
		if r.Port < 1 || r.Port > 65535 {
			return fmt.Errorf("routes[%d].port: must be between 1 and 65535, got %d", i, r.Port)
		}
		if len(r.Domains) == 0 {
			return fmt.Errorf("routes[%d].domains: at least one domain is required", i)
		}
		for _, d := range r.Domains {
			if err := validate.Domain(d); err != nil {
				return fmt.Errorf("routes[%d].domains: %w", i, err)
			}
			if _, dup := seenDomains[d]; dup {
				return fmt.Errorf("duplicate domain %q", d)
			}
			seenDomains[d] = struct{}{}
		}
		if r.MaxBodySize != "" {
			if _, err := ParseByteSize(r.MaxBodySize); err != nil {
				return fmt.Errorf("routes[%d].max_body_size: %w", i, err)
			}
		}
		switch r.Visibility {
		case "", VisibilityPublic:
			m.Routes[i].Visibility = VisibilityPublic
		case VisibilityInternal, VisibilityBoth:
		default:
			return fmt.Errorf("routes[%d].visibility: unsupported value %q (must be \"public\", \"internal\", or \"both\")", i, r.Visibility)
		}
	}
	return nil
}

func (m *Manifest) validateBuild() error {
	if m.Build.Dockerfile != "" && m.Build.Image != "" {
		return fmt.Errorf("build: specify either dockerfile or image, not both")
	}
	if m.Build.Image != "" {
		return validateImageRef("build.image", m.Build.Image)
	}
	m.Build.Dockerfile = cmp.Or(m.Build.Dockerfile, "Dockerfile")
	if err := validate.RelativePath(m.Build.Dockerfile); err != nil {
		return fmt.Errorf("build.dockerfile: %w", err)
	}
	if m.Build.Target != "" {
		if err := validate.ServiceName(m.Build.Target); err != nil {
			return fmt.Errorf("build.target: %w", err)
		}
	}
	return nil
}

func (m *Manifest) validateDeploy() error {
	m.Deploy.DeployTimeout = cmp.Or(m.Deploy.DeployTimeout, "30s")
	if d, err := time.ParseDuration(m.Deploy.DeployTimeout); err != nil || d <= 0 {
		return fmt.Errorf("deploy.deploy_timeout %q: must be a positive duration", m.Deploy.DeployTimeout)
	}
	m.Deploy.DrainTimeout = cmp.Or(m.Deploy.DrainTimeout, "30s")
	if d, err := time.ParseDuration(m.Deploy.DrainTimeout); err != nil || d <= 0 {
		return fmt.Errorf("deploy.drain_timeout %q: must be a positive duration", m.Deploy.DrainTimeout)
	}
	if m.Deploy.Strategy != "" && m.Deploy.Strategy != StrategyBlueGreen && m.Deploy.Strategy != StrategyRecreate {
		return fmt.Errorf("invalid deploy.strategy %q: must be %q or %q", m.Deploy.Strategy, StrategyBlueGreen, StrategyRecreate)
	}
	if m.Web.Strategy != "" && m.Web.Strategy != StrategyBlueGreen && m.Web.Strategy != StrategyRecreate {
		return fmt.Errorf("invalid web.strategy %q: must be %q or %q", m.Web.Strategy, StrategyBlueGreen, StrategyRecreate)
	}
	if m.Deploy.Strategy != "" && m.Web.Strategy != "" && m.Deploy.Strategy != m.Web.Strategy {
		return fmt.Errorf("conflicting strategies: deploy.strategy=%q and web.strategy=%q", m.Deploy.Strategy, m.Web.Strategy)
	}
	m.Deploy.StrategyExplicit = m.Deploy.Strategy != "" || m.Web.Strategy != ""
	strat := cmp.Or(m.Web.Strategy, m.Deploy.Strategy, m.defaultStrategy())
	m.Deploy.Strategy = strat
	m.Web.Strategy = strat
	if m.Deploy.AutoRollback != nil && !*m.Deploy.AutoRollback && strat == StrategyBlueGreen {
		return fmt.Errorf("deploy.auto_rollback=false is only applicable to %q strategy (blue-green never stops the live slot before cutover)", StrategyRecreate)
	}
	if len(m.Deploy.ReleaseVolumes) > 0 {
		vols, err := parseVolumes(m.Deploy.ReleaseVolumes)
		if err != nil {
			return fmt.Errorf("deploy.release_volumes: %w", err)
		}
		m.Deploy.ParsedReleaseVolumes = vols
	}
	return nil
}

func (m *Manifest) validateResources() error {
	if m.Resources.Memory != "" {
		norm, err := ParseMemoryLimit(m.Resources.Memory)
		if err != nil {
			return fmt.Errorf("resources.memory: %w", err)
		}
		m.Resources.Memory = norm
	}
	if m.Resources.CPU != "" {
		norm, err := ParseCPUQuota(m.Resources.CPU)
		if err != nil {
			return fmt.Errorf("resources.cpu: %w", err)
		}
		m.Resources.CPU = norm
	}
	return nil
}

func (m *Manifest) validateWeb() error {
	if m.Web.HealthcheckPort != 0 {
		if m.Web.HealthcheckPort < 1 || m.Web.HealthcheckPort > 65535 {
			return fmt.Errorf("web.healthcheck_port: must be between 1 and 65535, got %d", m.Web.HealthcheckPort)
		}
	} else if len(m.uniqueRoutePorts()) != 1 {
		return fmt.Errorf("web.healthcheck_port: required when routes expose multiple container ports")
	}
	m.Web.Healthcheck = cmp.Or(m.Web.Healthcheck, "/")
	if !strings.HasPrefix(m.Web.Healthcheck, "/") {
		return fmt.Errorf("web.healthcheck %q: must start with '/'", m.Web.Healthcheck)
	}
	if err := validate.NoControlChars(m.Web.Healthcheck); err != nil {
		return fmt.Errorf("web.healthcheck: %w", err)
	}
	plainEnv, secretRefs, err := parseEnvAndSecrets("web.env", m.Web.Env)
	if err != nil {
		return err
	}
	m.Web.Env = plainEnv
	m.Web.SecretRefs = secretRefs
	caps, err := validateCapDrop("web.cap_drop", m.Web.CapDrop)
	if err != nil {
		return err
	}
	m.Web.CapDrop = caps
	vols, err := parseVolumes(m.Web.Volumes)
	if err != nil {
		return fmt.Errorf("web.volumes: %w", err)
	}
	m.Web.ParsedVolumes = vols
	files, err := parseRoleFiles(m.Web.Files, vols)
	if err != nil {
		return fmt.Errorf("web.files: %w", err)
	}
	m.Web.ParsedFiles = files
	return nil
}

func (m *Manifest) validateWorkers() error {
	for _, name := range slices.Sorted(maps.Keys(m.Workers)) {
		if err := validate.ServiceName(name); err != nil {
			return fmt.Errorf("workers.%s: %w", name, err)
		}
		w := m.Workers[name]
		if w.Command.IsZero() && (!w.Entrypoint.IsSet() || w.Entrypoint.IsCleared()) {
			return fmt.Errorf("workers.%s.command: required (or set a non-empty entrypoint)", name)
		}
		plainEnv, secretRefs, err := parseEnvAndSecrets("workers."+name+".env", w.Env)
		if err != nil {
			return err
		}
		w.Env = plainEnv
		w.SecretRefs = secretRefs
		caps, err := validateCapDrop("workers."+name+".cap_drop", w.CapDrop)
		if err != nil {
			return err
		}
		w.CapDrop = caps
		vols, err := parseVolumes(w.Volumes)
		if err != nil {
			return fmt.Errorf("workers.%s.volumes: %w", name, err)
		}
		w.ParsedVolumes = vols
		files, err := parseRoleFiles(w.Files, vols)
		if err != nil {
			return fmt.Errorf("workers.%s.files: %w", name, err)
		}
		w.ParsedFiles = files
		m.Workers[name] = w
	}
	return nil
}

func (m *Manifest) validateCron() error {
	for _, name := range slices.Sorted(maps.Keys(m.Cron)) {
		if err := validate.ServiceName(name); err != nil {
			return fmt.Errorf("cron.%s: %w", name, err)
		}
		c := m.Cron[name]
		hasOnCal := strings.TrimSpace(c.OnCalendar) != ""
		hasSched := strings.TrimSpace(c.Schedule) != ""
		if hasOnCal && hasSched {
			return fmt.Errorf("cron.%s: specify either on_calendar or schedule, not both", name)
		}
		if !hasOnCal && !hasSched {
			return fmt.Errorf("cron.%s: either on_calendar or schedule is required", name)
		}
		if hasSched {
			if err := validate.NoControlChars(c.Schedule); err != nil {
				return fmt.Errorf("cron.%s.schedule: %w", name, err)
			}
			var err error
			c.OnCalendar, err = CronToOnCalendar(c.Schedule)
			if err != nil {
				return fmt.Errorf("cron.%s.schedule: %w", name, err)
			}
		} else if err := validate.NoControlChars(c.OnCalendar); err != nil {
			return fmt.Errorf("cron.%s.on_calendar: %w", name, err)
		}
		if c.Command.IsZero() && (!c.Entrypoint.IsSet() || c.Entrypoint.IsCleared()) {
			return fmt.Errorf("cron.%s.command: required (or set a non-empty entrypoint)", name)
		}
		plainEnv, secretRefs, err := parseEnvAndSecrets("cron."+name+".env", c.Env)
		if err != nil {
			return err
		}
		c.Env = plainEnv
		c.SecretRefs = secretRefs
		caps, err := validateCapDrop("cron."+name+".cap_drop", c.CapDrop)
		if err != nil {
			return err
		}
		c.CapDrop = caps
		vols, err := parseVolumes(c.Volumes)
		if err != nil {
			return fmt.Errorf("cron.%s.volumes: %w", name, err)
		}
		c.ParsedVolumes = vols
		files, err := parseRoleFiles(c.Files, vols)
		if err != nil {
			return fmt.Errorf("cron.%s.files: %w", name, err)
		}
		c.ParsedFiles = files
		m.Cron[name] = c
	}
	return nil
}

func (m *Manifest) validateAddons() error {
	for _, name := range slices.Sorted(maps.Keys(m.Addons)) {
		if err := validate.ServiceName(name); err != nil {
			return fmt.Errorf("addons.%s: %w", name, err)
		}
		a := m.Addons[name]
		if strings.TrimSpace(a.Image) == "" {
			return fmt.Errorf("addons.%s.image: required", name)
		}
		if err := validateImageRef("addons."+name+".image", a.Image); err != nil {
			return err
		}
		plainEnv, secretRefs, err := parseEnvAndSecrets("addons."+name+".env", a.Env)
		if err != nil {
			return err
		}
		a.Env = plainEnv
		a.SecretRefs = secretRefs
		caps, err := validateCapDrop("addons."+name+".cap_drop", a.CapDrop)
		if err != nil {
			return err
		}
		a.CapDrop = caps
		vols, err := parseVolumes(a.Volumes)
		if err != nil {
			return fmt.Errorf("addons.%s.volumes: %w", name, err)
		}
		a.ParsedVolumes = vols
		files, err := parseRoleFiles(a.Files, vols)
		if err != nil {
			return fmt.Errorf("addons.%s.files: %w", name, err)
		}
		a.ParsedFiles = files
		m.Addons[name] = a
	}
	return nil
}

func (m *Manifest) validateTelemetry() error {
	if !m.HasTelemetry() {
		if m.Telemetry.MetricsInterval != "" {
			return fmt.Errorf("telemetry.metrics_interval requires telemetry.metrics_path")
		}
		if m.Telemetry.MetricsPort != 0 {
			return fmt.Errorf("telemetry.metrics_port requires telemetry.metrics_path")
		}
		return nil
	}
	if _, conflict := m.Addons[O11yNetworkAlias]; conflict {
		return fmt.Errorf("addons.%s conflicts with reserved telemetry sidecar network alias %q", O11yNetworkAlias, O11yNetworkAlias)
	}
	if m.Telemetry.MetricsPath != "" {
		if _, conflict := m.Addons["web"]; conflict {
			return fmt.Errorf("addons.web conflicts with reserved web network alias used by telemetry.metrics_path")
		}
		if err := validate.NoControlChars(m.Telemetry.MetricsPath); err != nil {
			return fmt.Errorf("telemetry.metrics_path: %w", err)
		}
		if !strings.HasPrefix(m.Telemetry.MetricsPath, "/") || strings.ContainsAny(m.Telemetry.MetricsPath, " \t?#") {
			return fmt.Errorf("telemetry.metrics_path %q: must start with '/' and contain no whitespace, '?', or '#'", m.Telemetry.MetricsPath)
		}
		if m.Telemetry.MetricsPort != 0 {
			if m.Telemetry.MetricsPort < 1 || m.Telemetry.MetricsPort > 65535 {
				return fmt.Errorf("telemetry.metrics_port: must be between 1 and 65535, got %d", m.Telemetry.MetricsPort)
			}
		} else if len(m.uniqueRoutePorts()) != 1 {
			return fmt.Errorf("telemetry.metrics_port: required when routes expose multiple container ports")
		}
		m.Telemetry.MetricsInterval = cmp.Or(m.Telemetry.MetricsInterval, DefaultMetricsInterval.String())
		d, err := time.ParseDuration(m.Telemetry.MetricsInterval)
		if err != nil || d < MinMetricsInterval || d > MaxMetricsInterval {
			return fmt.Errorf("telemetry.metrics_interval %q: must be between %s and %s", m.Telemetry.MetricsInterval, MinMetricsInterval, MaxMetricsInterval)
		}
	} else {
		if m.Telemetry.MetricsInterval != "" {
			return fmt.Errorf("telemetry.metrics_interval requires telemetry.metrics_path")
		}
		if m.Telemetry.MetricsPort != 0 {
			return fmt.Errorf("telemetry.metrics_port requires telemetry.metrics_path")
		}
	}
	return nil
}

const secretRefPrefix = "${secret:"

var allowedDropCapabilities = map[string]struct{}{
	"ALL":              {},
	"AUDIT_WRITE":      {},
	"CHOWN":            {},
	"DAC_OVERRIDE":     {},
	"FOWNER":           {},
	"FSETID":           {},
	"KILL":             {},
	"MKNOD":            {},
	"NET_BIND_SERVICE": {},
	"NET_RAW":          {},
	"SETFCAP":          {},
	"SETGID":           {},
	"SETPCAP":          {},
	"SETUID":           {},
	"SYS_CHROOT":       {},
}

func validateCapDrop(prefix string, caps []string) ([]string, error) {
	if len(caps) == 0 {
		return nil, nil
	}
	seen := make(map[string]struct{}, len(caps))
	out := make([]string, 0, len(caps))
	for _, raw := range caps {
		norm := strings.ToUpper(strings.TrimSpace(raw))
		norm = strings.TrimPrefix(norm, "CAP_")
		if _, ok := allowedDropCapabilities[norm]; !ok {
			return nil, fmt.Errorf("%s: unsupported capability %q", prefix, raw)
		}
		if _, dup := seen[norm]; dup {
			continue
		}
		seen[norm] = struct{}{}
		out = append(out, norm)
	}
	slices.Sort(out)
	return out, nil
}

func parseEnvAndSecrets(prefix string, raw map[string]string) (plain, secretRefs map[string]string, err error) {
	if len(raw) == 0 {
		return nil, nil, nil
	}
	for _, k := range slices.Sorted(maps.Keys(raw)) {
		if err := validate.EnvKey(k); err != nil {
			return nil, nil, fmt.Errorf("%s.%s: %w", prefix, k, err)
		}
		v := raw[k]
		if strings.ContainsAny(v, "\r\n") {
			return nil, nil, fmt.Errorf("%s.%s value: multiline environment values (containing newlines) are not supported in sublet.toml", prefix, k)
		}
		if err := validate.NoControlChars(v); err != nil {
			return nil, nil, fmt.Errorf("%s.%s value: %w", prefix, k, err)
		}
		if strings.Contains(v, secretRefPrefix) {
			if !strings.HasPrefix(v, secretRefPrefix) || !strings.HasSuffix(v, "}") {
				return nil, nil, fmt.Errorf("%s.%s: secret references must be exact \"${secret:KEY}\" values (partial interpolation is not supported)", prefix, k)
			}
			secKey := v[len(secretRefPrefix) : len(v)-1]
			if err := validate.EnvKey(secKey); err != nil {
				return nil, nil, fmt.Errorf("%s.%s secret key %q: %w", prefix, k, secKey, err)
			}
			if secretRefs == nil {
				secretRefs = make(map[string]string)
			}
			secretRefs[k] = secKey
			continue
		}
		if plain == nil {
			plain = make(map[string]string)
		}
		plain[k] = v
	}
	return plain, secretRefs, nil
}

// RoleEnvAndSecrets returns the effective plain environment variables and secret references
// (target env var -> secret key) for a container role ("web", "worker", "cron", or "addon").
// Web, workers, and cron inherit top-level [env] with per-role env overlaid (role wins per key);
// addons receive only [addons.<name>].env.
func (m *Manifest) RoleEnvAndSecrets(role, name string) (plainEnv, secretRefs map[string]string) {
	if role == "addon" {
		a := m.Addons[name]
		return maps.Clone(a.Env), maps.Clone(a.SecretRefs)
	}
	plainEnv = maps.Clone(m.Env)
	secretRefs = maps.Clone(m.SecretRefs)
	var rolePlain, roleSec map[string]string
	switch role {
	case "web":
		rolePlain, roleSec = m.Web.Env, m.Web.SecretRefs
	case "worker":
		wk := m.Workers[name]
		rolePlain, roleSec = wk.Env, wk.SecretRefs
	case "cron":
		c := m.Cron[name]
		rolePlain, roleSec = c.Env, c.SecretRefs
	}
	for k, v := range rolePlain {
		if plainEnv == nil {
			plainEnv = make(map[string]string)
		}
		plainEnv[k] = v
		delete(secretRefs, k)
	}
	for k, secKey := range roleSec {
		if secretRefs == nil {
			secretRefs = make(map[string]string)
		}
		secretRefs[k] = secKey
		delete(plainEnv, k)
	}
	return plainEnv, secretRefs
}

// ReferencedSecrets returns the sorted unique secret key names referenced via ${secret:KEY}
// anywhere in the manifest ([env] and all per-role env maps).
func (m *Manifest) ReferencedSecrets() []string {
	seen := make(map[string]struct{})
	addRefs := func(refs map[string]string) {
		for _, secKey := range refs {
			seen[secKey] = struct{}{}
		}
	}
	addRefs(m.SecretRefs)
	addRefs(m.Web.SecretRefs)
	for _, wk := range m.Workers {
		addRefs(wk.SecretRefs)
	}
	for _, c := range m.Cron {
		addRefs(c.SecretRefs)
	}
	for _, a := range m.Addons {
		addRefs(a.SecretRefs)
	}
	if len(seen) == 0 {
		return nil
	}
	return slices.Sorted(maps.Keys(seen))
}

// ResolveRoleSecrets maps each target env var referenced as ${secret:KEY} by the given role
// to its versioned Podman secret name from activeSecrets, failing closed if any key is missing.
func (m *Manifest) ResolveRoleSecrets(role, name string, activeSecrets map[string]string) (map[string]string, error) {
	_, refs := m.RoleEnvAndSecrets(role, name)
	if len(refs) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(refs))
	var missing []string
	for _, target := range slices.Sorted(maps.Keys(refs)) {
		secKey := refs[target]
		verName, ok := activeSecrets[secKey]
		if !ok || strings.TrimSpace(verName) == "" {
			missing = append(missing, fmt.Sprintf("%s (for %s)", secKey, target))
			continue
		}
		out[target] = verName
	}
	if len(missing) > 0 {
		label := role
		if name != "" {
			label = role + ":" + name
		}
		return nil, fmt.Errorf("%s references unset secret(s): %s (set them with `sublet secret set` first)", label, strings.Join(missing, ", "))
	}
	return out, nil
}

// ValidateAllSecretRefs verifies that every ${secret:KEY} referenced anywhere in the manifest
// exists in activeSecrets.
func (m *Manifest) ValidateAllSecretRefs(activeSecrets map[string]string) error {
	var missing []string
	for _, secKey := range m.ReferencedSecrets() {
		if verName, ok := activeSecrets[secKey]; !ok || strings.TrimSpace(verName) == "" {
			missing = append(missing, secKey)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("manifest references unset secret(s): %s (set them with `sublet secret set` first)", strings.Join(missing, ", "))
	}
	return nil
}

// UnreferencedActiveSecrets returns sorted secret keys in activeSecrets that are not
// referenced by any ${secret:KEY} entry in the manifest.
func (m *Manifest) UnreferencedActiveSecrets(activeSecrets map[string]string) []string {
	if len(activeSecrets) == 0 {
		return nil
	}
	refs := make(map[string]struct{})
	for _, k := range m.ReferencedSecrets() {
		refs[k] = struct{}{}
	}
	var unused []string
	for _, k := range slices.Sorted(maps.Keys(activeSecrets)) {
		if _, used := refs[k]; !used {
			unused = append(unused, k)
		}
	}
	return unused
}

// ParseVolume parses "<name>:<target>[:uid=U,gid=G]".
func ParseVolume(spec string) (VolumeMount, error) {
	if err := validate.NoControlChars(spec); err != nil {
		return VolumeMount{}, err
	}
	name, rest, ok := strings.Cut(spec, ":")
	if !ok {
		return VolumeMount{}, fmt.Errorf("invalid volume %q: expected <name>:<container_path>[:options]", spec)
	}
	if strings.HasPrefix(name, ".") || strings.HasPrefix(name, "~") || strings.Contains(name, "/") {
		return VolumeMount{}, fmt.Errorf("host bind mounts are not supported (%q); use a named volume (<name>:<container_path>[:uid=U,gid=G]) or files (<rel_path>:<container_path>) for read-only config files", spec)
	}
	if err := validate.VolumeName(name); err != nil {
		return VolumeMount{}, err
	}
	target, opts, hasOpts := strings.Cut(rest, ":")
	if err := validate.ContainerPath(target); err != nil {
		return VolumeMount{}, err
	}
	vm := VolumeMount{Name: name, Target: target}
	if hasOpts {
		for kv := range strings.SplitSeq(opts, ",") {
			k, v, ok := strings.Cut(kv, "=")
			if !ok {
				return VolumeMount{}, fmt.Errorf("invalid volume option %q in %q", kv, spec)
			}
			n, err := strconv.Atoi(v)
			if err != nil || n < 0 || n > 65535 {
				return VolumeMount{}, fmt.Errorf("invalid %s=%q in %q: must be 0..65535", k, v, spec)
			}
			switch k {
			case "uid":
				vm.UID = new(n)
			case "gid":
				vm.GID = new(n)
			default:
				return VolumeMount{}, fmt.Errorf("unsupported volume option %q in %q", k, spec)
			}
		}
	}
	return vm, nil
}

func parseVolumes(specs []string) ([]VolumeMount, error) {
	out := make([]VolumeMount, 0, len(specs))
	seenTargets := make(map[string]struct{}, len(specs))
	for _, s := range specs {
		vm, err := ParseVolume(s)
		if err != nil {
			return nil, err
		}
		if _, dup := seenTargets[vm.Target]; dup {
			return nil, fmt.Errorf("duplicate volume target %q", vm.Target)
		}
		seenTargets[vm.Target] = struct{}{}
		out = append(out, vm)
	}
	return out, nil
}

// ParseByteSize parses a positive byte count. K/KB/KiB, M/MB/MiB, and G/GB/GiB
// are powers of 1024, the same bases systemd uses for K/M/G.
func ParseByteSize(s string) (int64, error) {
	if err := validate.NoControlChars(s); err != nil {
		return 0, fmt.Errorf("invalid byte size %q: %w", s, err)
	}
	raw := strings.ToUpper(strings.TrimSpace(s))
	if raw == "" {
		return 0, fmt.Errorf("empty byte size")
	}
	type unit struct {
		suffix string
		mult   int64
	}
	units := []unit{
		{"GIB", 1 << 30}, {"GB", 1 << 30}, {"G", 1 << 30},
		{"MIB", 1 << 20}, {"MB", 1 << 20}, {"M", 1 << 20},
		{"KIB", 1 << 10}, {"KB", 1 << 10}, {"K", 1 << 10},
		{"B", 1},
	}
	for _, u := range units {
		numStr, ok := strings.CutSuffix(raw, u.suffix)
		if !ok {
			continue
		}
		n, err := strconv.ParseInt(strings.TrimSpace(numStr), 10, 64)
		if err != nil || n <= 0 {
			return 0, fmt.Errorf("invalid byte size %q", s)
		}
		if n > math.MaxInt64/u.mult {
			return 0, fmt.Errorf("byte size %q overflows int64", s)
		}
		return n * u.mult, nil
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("invalid byte size %q", s)
	}
	return n, nil
}

// ParseMemoryLimit validates and normalizes a memory limit into systemd MemoryMax= syntax
// (e.g. "512MB"/"512MiB"/"512M" -> "512M", "2GiB" -> "2G", "50%", "infinity").
func ParseMemoryLimit(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if err := validate.NoControlChars(s); err != nil {
		return "", err
	}
	sub := memoryLimitRe.FindStringSubmatch(s)
	if sub == nil {
		return "", fmt.Errorf("%q: invalid systemd memory limit (e.g. 512M, 1G, 50%%, infinity)", raw)
	}
	if s == "infinity" || sub[1] != "" {
		return s, nil
	}
	if sub[3] != "" {
		return sub[2] + sub[3], nil
	}
	return s, nil
}

// ParseCPUQuota validates and normalizes a systemd CPUQuota value (e.g. "50%", "200%").
func ParseCPUQuota(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if err := validate.NoControlChars(s); err != nil {
		return "", err
	}
	if !cpuQuotaRe.MatchString(s) {
		return "", fmt.Errorf("%q: invalid systemd CPUQuota (e.g. 50%%, 200%%)", raw)
	}
	return s, nil
}

func validateImageRef(field, img string) error {
	if err := validate.ManifestImageRef(img); err != nil {
		return fmt.Errorf("%s: %w", field, err)
	}
	return nil
}

// HasTelemetry reports whether the app opted into the managed O11y sidecar.
func (m *Manifest) HasTelemetry() bool {
	return m.Telemetry.OTLP || m.Telemetry.MetricsPath != ""
}

// MetricsIntervalDuration returns the parsed metrics scrape interval (default 30s).
func (m *Manifest) MetricsIntervalDuration() time.Duration {
	d, err := time.ParseDuration(m.Telemetry.MetricsInterval)
	if err != nil || d < MinMetricsInterval || d > MaxMetricsInterval {
		return DefaultMetricsInterval
	}
	return d
}

// IsMultiContainer reports whether the app requires a dedicated Podman network.
func (m *Manifest) IsMultiContainer() bool {
	return len(m.Addons) > 0 || len(m.Workers) > 0 || len(m.Cron) > 0 || m.HasTelemetry()
}

func (m *Manifest) defaultStrategy() Strategy {
	if len(m.Web.Volumes) > 0 || len(m.Deploy.ReleaseVolumes) > 0 {
		return StrategyRecreate
	}
	return StrategyBlueGreen
}

// EffectiveStrategy returns the resolved deploy strategy (blue-green by default when no web
// or deploy.release volumes are mounted; recreate by default when web/release volumes are set).
func (m *Manifest) EffectiveStrategy() Strategy {
	return cmp.Or(m.Web.Strategy, m.Deploy.Strategy, m.defaultStrategy())
}

// EffectiveAutoRollback reports whether failed recreate deploys automatically restore the previous slot (default true).
func (m *Manifest) EffectiveAutoRollback() bool {
	if m.Deploy.AutoRollback == nil {
		return true
	}
	return *m.Deploy.AutoRollback
}

// DeployTimeoutDuration returns the parsed deploy timeout.
func (m *Manifest) DeployTimeoutDuration() time.Duration {
	d, err := time.ParseDuration(m.Deploy.DeployTimeout)
	if err != nil || d <= 0 {
		return 30 * time.Second
	}
	return d
}

// DrainTimeoutDuration returns the parsed drain timeout.
func (m *Manifest) DrainTimeoutDuration() time.Duration {
	d, err := time.ParseDuration(m.Deploy.DrainTimeout)
	if err != nil || d <= 0 {
		return 30 * time.Second
	}
	return d
}

// EffectiveReleaseVolumes returns the volumes mounted into deploy.release containers:
// deploy.release_volumes if explicitly specified (including an empty list), otherwise web.volumes.
func (m *Manifest) EffectiveReleaseVolumes() []VolumeMount {
	if m.Deploy.ReleaseVolumes != nil {
		return m.Deploy.ParsedReleaseVolumes
	}
	return m.Web.ParsedVolumes
}

func (m *Manifest) validateVolumeConflicts() error {
	type volOwner struct {
		uid         *int
		uidConsumer string
		gid         *int
		gidConsumer string
		usedByApp   bool
		addonImage  string
		addonName   string
	}
	owners := make(map[string]*volOwner)
	record := func(consumer string, vms []VolumeMount, isAddon bool, addonImage string) error {
		for _, vm := range vms {
			o := owners[vm.Name]
			if o == nil {
				o = &volOwner{}
				owners[vm.Name] = o
			}
			if vm.UID != nil {
				if o.uid != nil && *o.uid != *vm.UID {
					return fmt.Errorf("volume %q: conflicting uid %d (%s) vs %d (%s)", vm.Name, *o.uid, o.uidConsumer, *vm.UID, consumer)
				}
				o.uid = vm.UID
				o.uidConsumer = consumer
			}
			if vm.GID != nil {
				if o.gid != nil && *o.gid != *vm.GID {
					return fmt.Errorf("volume %q: conflicting gid %d (%s) vs %d (%s)", vm.Name, *o.gid, o.gidConsumer, *vm.GID, consumer)
				}
				o.gid = vm.GID
				o.gidConsumer = consumer
			}
			if !isAddon {
				o.usedByApp = true
			} else if !o.usedByApp {
				if o.addonImage != "" && o.addonImage != addonImage {
					return fmt.Errorf("volume %q: conflicting addon images %q (%s) vs %q (%s)", vm.Name, o.addonImage, o.addonName, addonImage, consumer)
				}
				o.addonImage = addonImage
				o.addonName = consumer
			}
		}
		return nil
	}
	if err := record("web", m.Web.ParsedVolumes, false, ""); err != nil {
		return err
	}
	if err := record("deploy.release_volumes", m.Deploy.ParsedReleaseVolumes, false, ""); err != nil {
		return err
	}
	for _, k := range slices.Sorted(maps.Keys(m.Workers)) {
		if err := record("workers."+k, m.Workers[k].ParsedVolumes, false, ""); err != nil {
			return err
		}
	}
	for _, k := range slices.Sorted(maps.Keys(m.Cron)) {
		if err := record("cron."+k, m.Cron[k].ParsedVolumes, false, ""); err != nil {
			return err
		}
	}
	for _, k := range slices.Sorted(maps.Keys(m.Addons)) {
		if err := record("addons."+k, m.Addons[k].ParsedVolumes, true, m.Addons[k].Image); err != nil {
			return err
		}
	}
	return nil
}

func (m *Manifest) uniqueRoutePorts() []int {
	if len(m.Routes) == 0 {
		return nil
	}
	out := make([]int, 0, len(m.Routes))
	for _, r := range m.Routes {
		if r.Port > 0 {
			out = append(out, r.Port)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// EffectiveHealthcheckPort returns the container port probed for web readiness.
// Uses web.healthcheck_port when set, or defaults to the sole unique route port.
func (m *Manifest) EffectiveHealthcheckPort() int {
	if m.Web.HealthcheckPort > 0 {
		return m.Web.HealthcheckPort
	}
	if ports := m.uniqueRoutePorts(); len(ports) == 1 {
		return ports[0]
	}
	return 0
}

// EffectiveMetricsPort returns the container port scraped by the managed O11y sidecar.
// Uses telemetry.metrics_port when set, or defaults to the sole unique route port.
func (m *Manifest) EffectiveMetricsPort() int {
	if m.Telemetry.MetricsPort > 0 {
		return m.Telemetry.MetricsPort
	}
	if ports := m.uniqueRoutePorts(); len(ports) == 1 {
		return ports[0]
	}
	return 0
}

// DefaultEnvPort returns the single routed container port for auto-injecting PORT=,
// or (0, false) when routes span multiple distinct container ports.
func (m *Manifest) DefaultEnvPort() (int, bool) {
	if ports := m.uniqueRoutePorts(); len(ports) == 1 {
		return ports[0], true
	}
	return 0, false
}

// ContainerPorts returns the sorted, deduplicated union of EffectiveHealthcheckPort()
// and all route container ports that must be published on loopback.
func (m *Manifest) ContainerPorts() []int {
	out := make([]int, 0, len(m.Routes)+1)
	if hc := m.EffectiveHealthcheckPort(); hc > 0 {
		out = append(out, hc)
	}
	for _, r := range m.Routes {
		if r.Port > 0 {
			out = append(out, r.Port)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// AllDomains returns a sorted, deduplicated slice of all domains declared across [[routes]].
func (m *Manifest) AllDomains() []string {
	var out []string
	for _, r := range m.Routes {
		out = append(out, r.Domains...)
	}
	if len(out) == 0 {
		return nil
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// AllUniqueVolumes returns all distinct host volume mounts referenced across web, deploy.release_volumes, workers, cron, and addons.
func (m *Manifest) AllUniqueVolumes() []VolumeMount {
	byName := make(map[string]VolumeMount)
	collect := func(vms []VolumeMount) {
		for _, vm := range vms {
			prev, exists := byName[vm.Name]
			if !exists {
				byName[vm.Name] = vm
				continue
			}
			if prev.UID == nil && vm.UID != nil {
				prev.UID = vm.UID
			}
			if prev.GID == nil && vm.GID != nil {
				prev.GID = vm.GID
			}
			byName[vm.Name] = prev
		}
	}
	collect(m.Web.ParsedVolumes)
	collect(m.Deploy.ParsedReleaseVolumes)
	for _, k := range slices.Sorted(maps.Keys(m.Workers)) {
		collect(m.Workers[k].ParsedVolumes)
	}
	for _, k := range slices.Sorted(maps.Keys(m.Cron)) {
		collect(m.Cron[k].ParsedVolumes)
	}
	for _, k := range slices.Sorted(maps.Keys(m.Addons)) {
		collect(m.Addons[k].ParsedVolumes)
	}
	out := make([]VolumeMount, 0, len(byName))
	for _, k := range slices.Sorted(maps.Keys(byName)) {
		out = append(out, byName[k])
	}
	return out
}

// AddonOnlyVolumeImages maps volume names used exclusively by addons (never web/deploy.release_volumes/workers/cron)
// to their owning addon's image so addon volumes resolve ownership against their addon image
// rather than inheriting the web image's UID/GID.
func (m *Manifest) AddonOnlyVolumeImages() map[string]string {
	appVols := make(map[string]struct{})
	for _, vm := range m.Web.ParsedVolumes {
		appVols[vm.Name] = struct{}{}
	}
	for _, vm := range m.Deploy.ParsedReleaseVolumes {
		appVols[vm.Name] = struct{}{}
	}
	for _, wk := range m.Workers {
		for _, vm := range wk.ParsedVolumes {
			appVols[vm.Name] = struct{}{}
		}
	}
	for _, c := range m.Cron {
		for _, vm := range c.ParsedVolumes {
			appVols[vm.Name] = struct{}{}
		}
	}
	addonVolImage := make(map[string]string)
	for _, name := range slices.Sorted(maps.Keys(m.Addons)) {
		addon := m.Addons[name]
		for _, vm := range addon.ParsedVolumes {
			if _, sharedWithApp := appVols[vm.Name]; sharedWithApp {
				continue
			}
			if _, seen := addonVolImage[vm.Name]; !seen {
				addonVolImage[vm.Name] = addon.Image
			}
		}
	}
	return addonVolImage
}
