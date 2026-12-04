package traefik

import (
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/benalbrecht/sublet/internal/atomicfile"
	"github.com/benalbrecht/sublet/internal/state"
	"github.com/benalbrecht/sublet/internal/validate"
)

const (
	// DefaultAPIAddr is the loopback-only Traefik entryPoint exposing read-only app router status.
	DefaultAPIAddr = "127.0.0.1:18000"
	// DefaultAPIURL is the base URL for querying Traefik's loopback router status endpoint.
	DefaultAPIURL = "http://" + DefaultAPIAddr
	// InternalEntryPoint is the loopback-only Traefik entryPoint (127.0.0.1:17443) for
	// apps that opt in via [ingress] internal_egress = true.
	InternalEntryPoint = "sublet-internal"
	// DefaultRouterPriority assigns a uniform low priority to every app router so a
	// multi-host `Host(...) || Host(...)` rule never outranks another app's router,
	// while operator-managed routers in apps.d/_internal/*.yml (default rule-length
	// priority > 1) retain natural precedence.
	DefaultRouterPriority = 1
)

// EntryPointsForIngress returns the Traefik entrypoints for an app route.
func EntryPointsForIngress(internalEgress bool) []string {
	if internalEgress {
		return []string{"websecure", InternalEntryPoint}
	}
	return []string{"websecure"}
}

// RouteConfig defines the dynamic Traefik v3 file-provider route for one app.
type RouteConfig struct {
	App          string
	Slot         state.Slot // optional SlotBlue or SlotGreen (appends -<slot> to Traefik service name for access log breakdown)
	Domains      []string
	UpstreamPort int
	EntryPoints  []string // defaults to ["websecure"]
	Retry        bool     // attach retry middleware (recommended for recreate strategy)
	MaxBodyBytes int64    // attach buffering middleware when > 0
	Maintenance  bool     // serve 503 Service Unavailable without stopping containers
	TLS          bool     // enable TLS on router (defaults to true)
}

// Writer manages atomic 0640 route YAML files under /var/lib/sublet/traefik/apps.d via *os.Root.
type Writer struct {
	dir  string
	root *os.Root
	// OnRemoveBarrier is a test-only void callback invoked around route deletion in
	// RemoveApp when testing.Testing() is true.
	OnRemoveBarrier func(stage string, app string)
}

// Open opens (creating if necessary) the Traefik apps.d directory under an *os.Root.
func Open(appsDir string) (*Writer, error) {
	if err := os.MkdirAll(appsDir, 0o750); err != nil {
		return nil, fmt.Errorf("mkdir traefik apps.d %q: %w", appsDir, err)
	}
	root, err := os.OpenRoot(appsDir)
	if err != nil {
		return nil, fmt.Errorf("open traefik apps.d %q: %w", appsDir, err)
	}
	return &Writer{dir: appsDir, root: root}, nil
}

// Close closes the underlying *os.Root.
func (w *Writer) Close() error {
	if w.root == nil {
		return nil
	}
	return w.root.Close()
}

type dynamicConfig struct {
	HTTP httpConfig  `yaml:"http"`
	TLS  *tlsSection `yaml:"tls,omitempty"`
}

type tlsSection struct {
	Options map[string]tlsOptionConfig `yaml:"options,omitempty"`
}

type tlsOptionConfig struct {
	MinVersion string `yaml:"minVersion,omitempty"`
}

type httpConfig struct {
	Routers     map[string]routerConfig     `yaml:"routers"`
	Services    map[string]serviceConfig    `yaml:"services"`
	Middlewares map[string]middlewareConfig `yaml:"middlewares,omitempty"`
}

type routerConfig struct {
	Rule        string     `yaml:"rule"`
	Priority    int        `yaml:"priority,omitempty"`
	EntryPoints []string   `yaml:"entryPoints"`
	Service     string     `yaml:"service"`
	Middlewares []string   `yaml:"middlewares,omitempty"`
	TLS         *tlsConfig `yaml:"tls,omitempty"`
}

type tlsConfig struct {
	Options string `yaml:"options,omitempty"`
}

type serviceConfig struct {
	LoadBalancer loadBalancerConfig `yaml:"loadBalancer"`
}

type loadBalancerConfig struct {
	Servers []serverConfig `yaml:"servers"`
}

type serverConfig struct {
	URL string `yaml:"url"`
}

type middlewareConfig struct {
	Retry     *retryMiddleware     `yaml:"retry,omitempty"`
	Buffering *bufferingMiddleware `yaml:"buffering,omitempty"`
}

type retryMiddleware struct {
	Attempts        int    `yaml:"attempts"`
	InitialInterval string `yaml:"initialInterval"`
}

type bufferingMiddleware struct {
	MaxRequestBodyBytes int64 `yaml:"maxRequestBodyBytes"`
}

// ServiceName returns the canonical Traefik HTTP service name for app, slot, and maintenance mode.
func ServiceName(app string, slot state.Slot, maintenance bool) string {
	if maintenance {
		return "app-" + app + "-maint"
	}
	if slot == state.SlotBlue || slot == state.SlotGreen {
		return "app-" + app + "-" + string(slot)
	}
	return "app-" + app
}

// HostRule renders the canonical Traefik Host(...) router rule for domains.
func HostRule(domains []string) string {
	hostClauses := make([]string, 0, len(domains))
	for _, d := range domains {
		hostClauses = append(hostClauses, fmt.Sprintf("Host(`%s`)", d))
	}
	return strings.Join(hostClauses, " || ")
}

// RenderYAML renders the Traefik v3 dynamic configuration YAML for a single app.
func RenderYAML(cfg RouteConfig) ([]byte, error) {
	if err := validate.AppName(cfg.App); err != nil {
		return nil, err
	}
	if len(cfg.Domains) == 0 {
		return nil, fmt.Errorf("traefik route for %q requires at least one domain", cfg.App)
	}
	for _, d := range cfg.Domains {
		if err := validate.Domain(d); err != nil {
			return nil, err
		}
	}
	if !cfg.Maintenance && (cfg.UpstreamPort < 1 || cfg.UpstreamPort > 65535) {
		return nil, fmt.Errorf("invalid upstream port %d", cfg.UpstreamPort)
	}

	eps := cfg.EntryPoints
	if len(eps) == 0 {
		eps = []string{"websecure"}
	}
	for _, ep := range eps {
		if ep == "" || validate.NoControlChars(ep) != nil {
			return nil, fmt.Errorf("invalid entrypoint %q", ep)
		}
	}

	switch cfg.Slot {
	case "", state.SlotBlue, state.SlotGreen:
	default:
		return nil, fmt.Errorf("invalid traefik slot %q", cfg.Slot)
	}
	svcName := ServiceName(cfg.App, cfg.Slot, cfg.Maintenance)
	routerName := "app-" + cfg.App

	middlewares := map[string]middlewareConfig{}
	var attached []string
	if cfg.Retry && !cfg.Maintenance {
		mwName := "app-" + cfg.App + "-retry"
		middlewares[mwName] = middlewareConfig{
			Retry: &retryMiddleware{Attempts: 10, InitialInterval: "200ms"},
		}
		attached = append(attached, mwName)
	}
	if cfg.MaxBodyBytes > 0 {
		mwName := "app-" + cfg.App + "-body"
		middlewares[mwName] = middlewareConfig{
			Buffering: &bufferingMiddleware{MaxRequestBodyBytes: cfg.MaxBodyBytes},
		}
		attached = append(attached, mwName)
	}

	// An empty server list causes Traefik v3 to return 503 Service Unavailable immediately
	// without stopping running containers.
	servers := []serverConfig{}
	if !cfg.Maintenance {
		servers = append(servers, serverConfig{
			URL: fmt.Sprintf("http://127.0.0.1:%d", cfg.UpstreamPort),
		})
	}

	rc := routerConfig{
		Rule:        HostRule(cfg.Domains),
		Priority:    DefaultRouterPriority,
		EntryPoints: eps,
		Service:     svcName,
		Middlewares: attached,
	}
	var tlsSec *tlsSection
	if cfg.TLS {
		if slices.Contains(eps, InternalEntryPoint) {
			// Assign a dedicated per-app tls.options name so Traefik v3's built-in snicheck
			// enforces SNI/Host parity across internal_egress apps with HTTP 421 Misdirected Request.
			optName := "app-" + cfg.App
			rc.TLS = &tlsConfig{Options: optName}
			tlsSec = &tlsSection{
				Options: map[string]tlsOptionConfig{
					optName: {MinVersion: "VersionTLS12"},
				},
			}
		} else {
			rc.TLS = &tlsConfig{}
		}
	}

	doc := dynamicConfig{
		HTTP: httpConfig{
			Routers: map[string]routerConfig{routerName: rc},
			Services: map[string]serviceConfig{
				svcName: {LoadBalancer: loadBalancerConfig{Servers: servers}},
			},
		},
		TLS: tlsSec,
	}
	if len(middlewares) > 0 {
		doc.HTTP.Middlewares = middlewares
	}
	return yaml.Marshal(doc)
}

// WriteApp atomically writes apps.d/<app>.yml with mode 0640 (readable by sublet-ingress group).
func (w *Writer) WriteApp(cfg RouteConfig) error {
	data, err := RenderYAML(cfg)
	if err != nil {
		return err
	}
	return w.writeValidatedApp(cfg, data)
}

func (w *Writer) writeValidatedApp(cfg RouteConfig, data []byte) error {
	if err := ValidateRenderedYAML(cfg, data); err != nil {
		return err
	}
	if err := atomicfile.Write(w.root, cfg.App+".yml", data, 0o640); err != nil {
		return err
	}
	_ = atomicfile.RemoveTempsFor(w.root, ".", cfg.App+".yml")
	return nil
}

// ReadRaw reads the current apps.d/<app>.yml bytes via *os.Root (for rollback snapshotting).
func (w *Writer) ReadRaw(app string) ([]byte, error) {
	if err := validate.AppName(app); err != nil {
		return nil, err
	}
	return w.root.ReadFile(app + ".yml")
}

var hostRuleRe = regexp.MustCompile("Host\\(`([^`]+)`\\)")

// ParseRouteDomains extracts normalized, sorted Host(...) domains from a Traefik dynamic YAML file.
func ParseRouteDomains(raw []byte) ([]string, error) {
	var doc dynamicConfig
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("parse traefik route yaml: %w", err)
	}
	seen := map[string]struct{}{}
	var out []string
	for _, router := range doc.HTTP.Routers {
		for _, m := range hostRuleRe.FindAllStringSubmatch(router.Rule, -1) {
			if len(m) < 2 {
				continue
			}
			d := strings.ToLower(strings.TrimSpace(m[1]))
			if d == "" {
				continue
			}
			if _, dup := seen[d]; dup {
				continue
			}
			seen[d] = struct{}{}
			out = append(out, d)
		}
	}
	slices.Sort(out)
	return out, nil
}

// ReadDomains reads and parses the Host(...) domains from apps.d/<app>.yml via *os.Root.
// It returns exists=false, err=nil only when the route file does not exist.
func (w *Writer) ReadDomains(app string) (domains []string, exists bool, err error) {
	raw, err := w.ReadRaw(app)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, err
	}
	domains, err = ParseRouteDomains(raw)
	if err != nil {
		return nil, true, err
	}
	return domains, true, nil
}

// WriteRaw atomically restores previously snapshotted apps.d/<app>.yml bytes.
func (w *Writer) WriteRaw(app string, data []byte) error {
	if err := validate.AppName(app); err != nil {
		return err
	}
	if err := atomicfile.Write(w.root, app+".yml", data, 0o640); err != nil {
		return err
	}
	_ = atomicfile.RemoveTempsFor(w.root, ".", app+".yml")
	return nil
}

// RemoveApp removes apps.d/<app>.yml and any orphaned atomic-write temp files for <app> (idempotent).
func (w *Writer) RemoveApp(app string) error {
	if err := validate.AppName(app); err != nil {
		return err
	}
	if testing.Testing() && w.OnRemoveBarrier != nil {
		w.OnRemoveBarrier("before_remove_route", app)
	}
	if err := w.root.Remove(app + ".yml"); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if testing.Testing() && w.OnRemoveBarrier != nil {
		w.OnRemoveBarrier("after_remove_route", app)
	}
	return atomicfile.RemoveTempsFor(w.root, ".", app+".yml")
}
