package traefik

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/benalbrecht/sublet/internal/state"
	"github.com/benalbrecht/sublet/internal/validate"
)

type strictDynamicConfig struct {
	HTTP *strictHTTPConfig `yaml:"http"`
	TLS  *strictTLSSection `yaml:"tls"`
}

type strictTLSSection struct {
	Options map[string]strictTLSOptionConfig `yaml:"options"`
}

type strictTLSOptionConfig struct {
	MinVersion string `yaml:"minVersion"`
}

type strictHTTPConfig struct {
	Routers     map[string]strictRouterConfig     `yaml:"routers"`
	Services    map[string]strictServiceConfig    `yaml:"services"`
	Middlewares map[string]strictMiddlewareConfig `yaml:"middlewares"`
}

type strictRouterConfig struct {
	Rule        string           `yaml:"rule"`
	Priority    int              `yaml:"priority"`
	EntryPoints []string         `yaml:"entryPoints"`
	Service     string           `yaml:"service"`
	Middlewares []string         `yaml:"middlewares"`
	TLS         *strictTLSConfig `yaml:"tls"`
}

type strictTLSConfig struct {
	Options string `yaml:"options"`
}

type strictServiceConfig struct {
	LoadBalancer *strictLoadBalancerConfig `yaml:"loadBalancer"`
}

type strictLoadBalancerConfig struct {
	Servers *[]strictServerConfig `yaml:"servers"`
}

type strictServerConfig struct {
	URL string `yaml:"url"`
}

type strictMiddlewareConfig struct {
	Retry     *strictRetryMiddleware     `yaml:"retry"`
	Buffering *strictBufferingMiddleware `yaml:"buffering"`
}

type strictRetryMiddleware struct {
	Attempts        int    `yaml:"attempts"`
	InitialInterval string `yaml:"initialInterval"`
}

type strictBufferingMiddleware struct {
	MaxRequestBodyBytes int64 `yaml:"maxRequestBodyBytes"`
}

// ValidateRenderedYAML performs independent, fail-closed pre-publication validation
// of rendered Traefik dynamic route YAML against cfg before it replaces the on-disk file.
func ValidateRenderedYAML(cfg RouteConfig, raw []byte) error {
	eps, err := validateRouteConfig(cfg)
	if err != nil {
		return err
	}
	doc, err := decodeStrictRouteYAML(raw)
	if err != nil {
		return err
	}
	if doc.HTTP == nil {
		return fmt.Errorf("traefik validate (%s): missing http section", cfg.App)
	}

	routerName := "app-" + cfg.App
	svcName := expectedTraefikServiceName(cfg)

	router, err := lookupSingleRouter(cfg.App, routerName, doc.HTTP.Routers)
	if err != nil {
		return err
	}
	svc, err := lookupSingleService(cfg.App, svcName, doc.HTTP.Services)
	if err != nil {
		return err
	}
	if router.Service != svcName {
		return fmt.Errorf("traefik validate (%s): router %s service reference mismatch", cfg.App, routerName)
	}
	if err := validateRouterRuleAndPriority(cfg, routerName, router); err != nil {
		return err
	}
	if err := validateEntryPointsAndTLS(cfg, routerName, eps, router, doc.TLS); err != nil {
		return err
	}
	if err := validateServiceLoadBalancer(cfg, svcName, svc); err != nil {
		return err
	}
	return validateMiddlewares(cfg, routerName, router, doc.HTTP.Middlewares)
}

func validateRouteConfig(cfg RouteConfig) ([]string, error) {
	if err := validate.AppName(cfg.App); err != nil {
		return nil, fmt.Errorf("traefik validate: %w", err)
	}
	if len(cfg.Domains) == 0 {
		return nil, fmt.Errorf("traefik validate (%s): at least one domain is required", cfg.App)
	}
	for _, d := range cfg.Domains {
		if err := validate.Domain(d); err != nil {
			return nil, fmt.Errorf("traefik validate (%s): %w", cfg.App, err)
		}
	}
	switch cfg.Slot {
	case "", state.SlotBlue, state.SlotGreen:
	default:
		return nil, fmt.Errorf("traefik validate (%s): invalid slot %q", cfg.App, cfg.Slot)
	}
	if !cfg.Maintenance && (cfg.UpstreamPort < 1 || cfg.UpstreamPort > 65535) {
		return nil, fmt.Errorf("traefik validate (%s): invalid upstream port %d", cfg.App, cfg.UpstreamPort)
	}
	eps := cfg.EntryPoints
	if len(eps) == 0 {
		eps = []string{"websecure"}
	}
	for _, ep := range eps {
		if ep == "" || validate.NoControlChars(ep) != nil {
			return nil, fmt.Errorf("traefik validate (%s): invalid entrypoint", cfg.App)
		}
	}
	return eps, nil
}

func decodeStrictRouteYAML(raw []byte) (*strictDynamicConfig, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, fmt.Errorf("traefik validate: empty YAML document")
	}
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)

	var doc strictDynamicConfig
	if err := dec.Decode(&doc); err != nil {
		return nil, sanitizeYAMLDecodeError(err)
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		if err == nil {
			return nil, fmt.Errorf("traefik validate: multiple YAML documents are forbidden")
		}
		return nil, sanitizeYAMLDecodeError(err)
	}
	return &doc, nil
}

// sanitizeYAMLDecodeError omits raw scalar values from yaml.v3 decode/type errors so
// secret or unexpected values can never leak into logs or CLI output.
func sanitizeYAMLDecodeError(err error) error {
	if typeErr, ok := errors.AsType[*yaml.TypeError](err); ok {
		return fmt.Errorf("traefik validate: YAML schema/type mismatch (%d field error(s))", len(typeErr.Errors))
	}
	return fmt.Errorf("traefik validate: malformed YAML syntax")
}

func expectedTraefikServiceName(cfg RouteConfig) string {
	if cfg.Maintenance {
		return "app-" + cfg.App + "-maint"
	}
	if cfg.Slot != "" {
		return "app-" + cfg.App + "-" + string(cfg.Slot)
	}
	return "app-" + cfg.App
}

func lookupSingleRouter(app, wantName string, routers map[string]strictRouterConfig) (strictRouterConfig, error) {
	if len(routers) != 1 {
		return strictRouterConfig{}, fmt.Errorf("traefik validate (%s): expected exactly 1 router, got %d", app, len(routers))
	}
	r, ok := routers[wantName]
	if !ok {
		return strictRouterConfig{}, fmt.Errorf("traefik validate (%s): missing expected router %s", app, wantName)
	}
	return r, nil
}

func lookupSingleService(app, wantName string, services map[string]strictServiceConfig) (strictServiceConfig, error) {
	if len(services) != 1 {
		return strictServiceConfig{}, fmt.Errorf("traefik validate (%s): expected exactly 1 service, got %d", app, len(services))
	}
	s, ok := services[wantName]
	if !ok {
		return strictServiceConfig{}, fmt.Errorf("traefik validate (%s): missing expected service %s", app, wantName)
	}
	return s, nil
}

func validateRouterRuleAndPriority(cfg RouteConfig, routerName string, router strictRouterConfig) error {
	if router.Priority != DefaultRouterPriority {
		return fmt.Errorf("traefik validate (%s): router %s priority must be %d, got %d", cfg.App, routerName, DefaultRouterPriority, router.Priority)
	}
	domains, err := parseStrictHostRule(router.Rule)
	if err != nil {
		return fmt.Errorf("traefik validate (%s): router %s rule: %w", cfg.App, routerName, err)
	}
	if !slices.Equal(domains, cfg.Domains) {
		return fmt.Errorf("traefik validate (%s): router %s host domains mismatch", cfg.App, routerName)
	}
	return nil
}

func parseStrictHostRule(rule string) ([]string, error) {
	if rule == "" {
		return nil, fmt.Errorf("empty rule")
	}
	parts := strings.Split(rule, " || ")
	domains := make([]string, len(parts))
	for i, part := range parts {
		inner, ok := strings.CutPrefix(part, "Host(`")
		if !ok {
			return nil, fmt.Errorf("unsupported matcher clause")
		}
		domain, ok := strings.CutSuffix(inner, "`)")
		if !ok || domain == "" || strings.Contains(domain, "`") {
			return nil, fmt.Errorf("malformed Host clause")
		}
		domains[i] = domain
	}
	return domains, nil
}

func validateEntryPointsAndTLS(cfg RouteConfig, routerName string, eps []string, router strictRouterConfig, docTLS *strictTLSSection) error {
	if !slices.Equal(router.EntryPoints, eps) {
		return fmt.Errorf("traefik validate (%s): router %s entryPoints mismatch", cfg.App, routerName)
	}
	if !cfg.TLS {
		if router.TLS != nil || docTLS != nil {
			return fmt.Errorf("traefik validate (%s): router %s unexpected TLS config when TLS=false", cfg.App, routerName)
		}
		return nil
	}
	if router.TLS == nil {
		return fmt.Errorf("traefik validate (%s): router %s missing tls section", cfg.App, routerName)
	}
	if !slices.Contains(eps, InternalEntryPoint) {
		if router.TLS.Options != "" || docTLS != nil {
			return fmt.Errorf("traefik validate (%s): router %s unexpected tls.options on public route", cfg.App, routerName)
		}
		return nil
	}
	optName := "app-" + cfg.App
	if router.TLS.Options != optName {
		return fmt.Errorf("traefik validate (%s): router %s tls.options must be %s", cfg.App, routerName, optName)
	}
	if docTLS == nil || len(docTLS.Options) != 1 {
		return fmt.Errorf("traefik validate (%s): tls.options must define exactly 1 option (%s)", cfg.App, optName)
	}
	opt, ok := docTLS.Options[optName]
	if !ok || opt.MinVersion != "VersionTLS12" {
		return fmt.Errorf("traefik validate (%s): tls.options[%s] must set minVersion=VersionTLS12", cfg.App, optName)
	}
	return nil
}

func validateServiceLoadBalancer(cfg RouteConfig, svcName string, svc strictServiceConfig) error {
	if svc.LoadBalancer == nil || svc.LoadBalancer.Servers == nil {
		return fmt.Errorf("traefik validate (%s): service %s missing loadBalancer.servers", cfg.App, svcName)
	}
	servers := *svc.LoadBalancer.Servers
	if cfg.Maintenance {
		if len(servers) != 0 {
			return fmt.Errorf("traefik validate (%s): maintenance service %s must have empty servers list", cfg.App, svcName)
		}
		return nil
	}
	if len(servers) != 1 {
		return fmt.Errorf("traefik validate (%s): service %s expected 1 server, got %d", cfg.App, svcName, len(servers))
	}
	wantURL := fmt.Sprintf("http://127.0.0.1:%d", cfg.UpstreamPort)
	if servers[0].URL != wantURL {
		return fmt.Errorf("traefik validate (%s): service %s upstream server URL mismatch", cfg.App, svcName)
	}
	return nil
}

func validateMiddlewares(cfg RouteConfig, routerName string, router strictRouterConfig, mws map[string]strictMiddlewareConfig) error {
	wantRetry := cfg.Retry && !cfg.Maintenance
	wantBody := cfg.MaxBodyBytes > 0
	retryName := "app-" + cfg.App + "-retry"
	bodyName := "app-" + cfg.App + "-body"

	var wantAttached []string
	if wantRetry {
		wantAttached = append(wantAttached, retryName)
	}
	if wantBody {
		wantAttached = append(wantAttached, bodyName)
	}
	if !slices.Equal(router.Middlewares, wantAttached) {
		return fmt.Errorf("traefik validate (%s): router %s middlewares mismatch", cfg.App, routerName)
	}
	if len(mws) != len(wantAttached) {
		return fmt.Errorf("traefik validate (%s): expected %d middleware definitions, got %d", cfg.App, len(wantAttached), len(mws))
	}
	if wantRetry {
		mw, ok := mws[retryName]
		if !ok || mw.Retry == nil || mw.Buffering != nil || mw.Retry.Attempts != 10 || mw.Retry.InitialInterval != "200ms" {
			return fmt.Errorf("traefik validate (%s): middleware %s definition mismatch", cfg.App, retryName)
		}
	}
	if wantBody {
		mw, ok := mws[bodyName]
		if !ok || mw.Buffering == nil || mw.Retry != nil || mw.Buffering.MaxRequestBodyBytes != cfg.MaxBodyBytes {
			return fmt.Errorf("traefik validate (%s): middleware %s definition mismatch", cfg.App, bodyName)
		}
	}
	return nil
}
