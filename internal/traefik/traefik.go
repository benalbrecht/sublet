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
	// apps that opt in via [[routes]] visibility = "internal" or "both".
	InternalEntryPoint = "sublet-internal"
	// DefaultRouterPriority assigns a uniform low priority to every app router so a
	// multi-host `Host(...) || Host(...)` rule never outranks another app's router,
	// while operator-managed routers in apps.d/_internal/*.yml (default rule-length
	// priority > 1) retain natural precedence.
	DefaultRouterPriority = 1
)

// EntryPointsForVisibility returns the Traefik entrypoints for an app route visibility
// ("public" or "" -> ["websecure"], "internal" -> ["sublet-internal"],
// "both" -> ["websecure", "sublet-internal"]).
func EntryPointsForVisibility(visibility string) []string {
	switch visibility {
	case "internal":
		return []string{InternalEntryPoint}
	case "both":
		return []string{"websecure", InternalEntryPoint}
	default:
		return []string{"websecure"}
	}
}

// Route defines one HTTP(S) ingress route within an app's Traefik dynamic config.
type Route struct {
	Domains      []string
	UpstreamPort int
	EntryPoints  []string // defaults to ["websecure"]
	MaxBodyBytes int64    // attach buffering middleware when > 0
}

// RouteConfig defines the dynamic Traefik v3 file-provider routes for one app.
type RouteConfig struct {
	App         string
	Slot        state.Slot // optional SlotBlue or SlotGreen (appends -<slot> to Traefik service name for access log breakdown)
	Routes      []Route    // ordered routes rendered as app-<app>_0, app-<app>_1, ...
	Retry       bool       // attach shared retry middleware (recommended for recreate strategy)
	Maintenance bool       // serve 503 Service Unavailable across all routes without stopping containers
	TLS         bool       // enable TLS on routers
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

// RouterName returns the canonical Traefik HTTP router name for app and route index idx.
func RouterName(app string, idx int) string {
	return fmt.Sprintf("app-%s_%d", app, idx)
}

// InternalRouterName returns the canonical Traefik HTTP router name for the
// sublet-internal half of a visibility="both" route.
func InternalRouterName(app string, idx int) string {
	return RouterName(app, idx) + "-internal"
}

// ExpectedRouter describes one canonical Traefik HTTP router emitted for an app route.
type ExpectedRouter struct {
	Name        string
	RouteIndex  int
	Service     string
	Rule        string
	Domains     []string
	EntryPoints []string
	InternalTLS bool
}

// ExpectedRouters returns the canonical list of Traefik HTTP routers for cfg.
// Public routes emit one router on websecure (no router-level tls block so they
// inherit entryPoints.websecure.http.tls). Internal routes emit one router on
// sublet-internal with per-app tls.options. Routes binding both split into two
// routers sharing the same service so public traffic inherits websecure TLS/ACME
// while sublet-internal retains per-app snicheck (HTTP 421) without triggering ACME.
func ExpectedRouters(cfg RouteConfig) []ExpectedRouter {
	out := make([]ExpectedRouter, 0, len(cfg.Routes))
	for i, r := range cfg.Routes {
		eps := r.EntryPoints
		if len(eps) == 0 {
			eps = []string{"websecure"}
		}
		out = append(out, expectedRoutersForRoute(cfg, i, r, eps)...)
	}
	return out
}

func expectedRoutersForRoute(cfg RouteConfig, idx int, r Route, eps []string) []ExpectedRouter {
	baseName := RouterName(cfg.App, idx)
	svcName := ServiceName(cfg.App, idx, cfg.Slot, cfg.Maintenance)
	rule := HostRule(r.Domains)

	var pubEPs, intEPs []string
	for _, ep := range eps {
		if ep == InternalEntryPoint {
			intEPs = append(intEPs, ep)
		} else {
			pubEPs = append(pubEPs, ep)
		}
	}

	switch {
	case len(pubEPs) > 0 && len(intEPs) > 0:
		return []ExpectedRouter{
			{
				Name:        baseName,
				RouteIndex:  idx,
				Service:     svcName,
				Rule:        rule,
				Domains:     r.Domains,
				EntryPoints: pubEPs,
				InternalTLS: false,
			},
			{
				Name:        InternalRouterName(cfg.App, idx),
				RouteIndex:  idx,
				Service:     svcName,
				Rule:        rule,
				Domains:     r.Domains,
				EntryPoints: intEPs,
				InternalTLS: true,
			},
		}
	case len(intEPs) > 0:
		return []ExpectedRouter{
			{
				Name:        baseName,
				RouteIndex:  idx,
				Service:     svcName,
				Rule:        rule,
				Domains:     r.Domains,
				EntryPoints: intEPs,
				InternalTLS: true,
			},
		}
	default:
		return []ExpectedRouter{
			{
				Name:        baseName,
				RouteIndex:  idx,
				Service:     svcName,
				Rule:        rule,
				Domains:     r.Domains,
				EntryPoints: pubEPs,
				InternalTLS: false,
			},
		}
	}
}

// ServiceName returns the canonical Traefik HTTP service name for app, route index idx, slot, and maintenance mode.
func ServiceName(app string, idx int, slot state.Slot, maintenance bool) string {
	base := RouterName(app, idx)
	if maintenance {
		return base + "-maint"
	}
	if slot == state.SlotBlue || slot == state.SlotGreen {
		return base + "-" + string(slot)
	}
	return base
}

// RetryMiddlewareName returns the shared retry middleware name for app.
func RetryMiddlewareName(app string) string {
	return "app-" + app + "-retry"
}

// BodyMiddlewareName returns the buffering middleware name for app and route index idx.
func BodyMiddlewareName(app string, idx int) string {
	return RouterName(app, idx) + "-body"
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
	normEPs, err := validateRouteConfig(cfg)
	if err != nil {
		return nil, err
	}

	routers := make(map[string]routerConfig, len(cfg.Routes))
	services := make(map[string]serviceConfig, len(cfg.Routes))
	middlewares := map[string]middlewareConfig{}
	wantRetry := cfg.Retry && !cfg.Maintenance
	retryName := RetryMiddlewareName(cfg.App)
	if wantRetry {
		middlewares[retryName] = middlewareConfig{
			Retry: &retryMiddleware{Attempts: 10, InitialInterval: "200ms"},
		}
	}

	var tlsSec *tlsSection
	for i, r := range cfg.Routes {
		sName := ServiceName(cfg.App, i, cfg.Slot, cfg.Maintenance)
		eps := normEPs[i]

		var attached []string
		if wantRetry {
			attached = append(attached, retryName)
		}
		if r.MaxBodyBytes > 0 {
			bodyName := BodyMiddlewareName(cfg.App, i)
			middlewares[bodyName] = middlewareConfig{
				Buffering: &bufferingMiddleware{MaxRequestBodyBytes: r.MaxBodyBytes},
			}
			attached = append(attached, bodyName)
		}

		// An empty server list causes Traefik v3 to return 503 Service Unavailable immediately
		// without stopping running containers.
		servers := []serverConfig{}
		if !cfg.Maintenance {
			servers = append(servers, serverConfig{
				URL: fmt.Sprintf("http://127.0.0.1:%d", r.UpstreamPort),
			})
		}

		for _, er := range expectedRoutersForRoute(cfg, i, r, eps) {
			rc := routerConfig{
				Rule:        er.Rule,
				Priority:    DefaultRouterPriority,
				EntryPoints: er.EntryPoints,
				Service:     er.Service,
				Middlewares: attached,
			}
			if cfg.TLS && er.InternalTLS {
				// Assign a dedicated per-app tls.options name so Traefik v3's built-in snicheck
				// enforces SNI/Host parity across sublet-internal apps with HTTP 421 Misdirected Request.
				// Public websecure routers omit tls so they inherit entryPoints.websecure.http.tls
				// (including certResolver when ACME is enabled).
				optName := "app-" + cfg.App
				rc.TLS = &tlsConfig{Options: optName}
				if tlsSec == nil {
					tlsSec = &tlsSection{
						Options: map[string]tlsOptionConfig{
							optName: {MinVersion: "VersionTLS12"},
						},
					}
				}
			}
			routers[er.Name] = rc
		}
		services[sName] = serviceConfig{LoadBalancer: loadBalancerConfig{Servers: servers}}
	}

	doc := dynamicConfig{
		HTTP: httpConfig{
			Routers:  routers,
			Services: services,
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
