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
	normEPs, err := validateRouteConfig(cfg)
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
	if len(doc.HTTP.Routers) != len(cfg.Routes) {
		return fmt.Errorf("traefik validate (%s): expected %d router(s), got %d", cfg.App, len(cfg.Routes), len(doc.HTTP.Routers))
	}
	if len(doc.HTTP.Services) != len(cfg.Routes) {
		return fmt.Errorf("traefik validate (%s): expected %d service(s), got %d", cfg.App, len(cfg.Routes), len(doc.HTTP.Services))
	}

	anyInternal := false
	for i, r := range cfg.Routes {
		eps := normEPs[i]
		if slices.Contains(eps, InternalEntryPoint) {
			anyInternal = true
		}
		if err := validateOneRouteEntry(cfg, i, r, eps, doc.HTTP); err != nil {
			return err
		}
	}
	if err := validateDocTLS(cfg, anyInternal, doc.TLS); err != nil {
		return err
	}
	return validateAllMiddlewares(cfg, doc.HTTP.Middlewares)
}

func validateRouteConfig(cfg RouteConfig) ([][]string, error) {
	if err := validate.AppName(cfg.App); err != nil {
		return nil, fmt.Errorf("traefik validate: %w", err)
	}
	switch cfg.Slot {
	case "", state.SlotBlue, state.SlotGreen:
	default:
		return nil, fmt.Errorf("traefik validate (%s): invalid slot %q", cfg.App, cfg.Slot)
	}
	if len(cfg.Routes) == 0 {
		return nil, fmt.Errorf("traefik validate (%s): at least one route is required", cfg.App)
	}
	seenDomains := make(map[string]struct{}, len(cfg.Routes))
	normEPs := make([][]string, len(cfg.Routes))
	for i, r := range cfg.Routes {
		if len(r.Domains) == 0 {
			return nil, fmt.Errorf("traefik validate (%s): route %d requires at least one domain", cfg.App, i)
		}
		for _, d := range r.Domains {
			if err := validate.Domain(d); err != nil {
				return nil, fmt.Errorf("traefik validate (%s): %w", cfg.App, err)
			}
			if _, dup := seenDomains[d]; dup {
				return nil, fmt.Errorf("traefik validate (%s): duplicate domain %q", cfg.App, d)
			}
			seenDomains[d] = struct{}{}
		}
		if !cfg.Maintenance && (r.UpstreamPort < 1 || r.UpstreamPort > 65535) {
			return nil, fmt.Errorf("traefik validate (%s): route %d invalid upstream port %d", cfg.App, i, r.UpstreamPort)
		}
		eps := r.EntryPoints
		if len(eps) == 0 {
			eps = []string{"websecure"}
		}
		for _, ep := range eps {
			if ep == "" || validate.NoControlChars(ep) != nil {
				return nil, fmt.Errorf("traefik validate (%s): route %d invalid entrypoint", cfg.App, i)
			}
		}
		normEPs[i] = eps
	}
	return normEPs, nil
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

func validateOneRouteEntry(cfg RouteConfig, idx int, r Route, eps []string, httpSec *strictHTTPConfig) error {
	routerName := RouterName(cfg.App, idx)
	svcName := ServiceName(cfg.App, idx, cfg.Slot, cfg.Maintenance)

	router, ok := httpSec.Routers[routerName]
	if !ok {
		return fmt.Errorf("traefik validate (%s): missing expected router %s", cfg.App, routerName)
	}
	svc, ok := httpSec.Services[svcName]
	if !ok {
		return fmt.Errorf("traefik validate (%s): missing expected service %s", cfg.App, svcName)
	}
	if router.Service != svcName {
		return fmt.Errorf("traefik validate (%s): router %s service reference mismatch", cfg.App, routerName)
	}
	if err := validateRouterRuleAndPriority(cfg.App, routerName, r.Domains, router); err != nil {
		return err
	}
	if err := validateRouterEntryPointsAndTLS(cfg, routerName, eps, router); err != nil {
		return err
	}
	if err := validateServiceLoadBalancer(cfg, svcName, r.UpstreamPort, svc); err != nil {
		return err
	}
	return validateRouterMiddlewareRefs(cfg, idx, r, routerName, router)
}

func validateRouterRuleAndPriority(app, routerName string, wantDomains []string, router strictRouterConfig) error {
	if router.Priority != DefaultRouterPriority {
		return fmt.Errorf("traefik validate (%s): router %s priority must be %d, got %d", app, routerName, DefaultRouterPriority, router.Priority)
	}
	domains, err := parseStrictHostRule(router.Rule)
	if err != nil {
		return fmt.Errorf("traefik validate (%s): router %s rule: %w", app, routerName, err)
	}
	if !slices.Equal(domains, wantDomains) {
		return fmt.Errorf("traefik validate (%s): router %s host domains mismatch", app, routerName)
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

func validateRouterEntryPointsAndTLS(cfg RouteConfig, routerName string, eps []string, router strictRouterConfig) error {
	if !slices.Equal(router.EntryPoints, eps) {
		return fmt.Errorf("traefik validate (%s): router %s entryPoints mismatch", cfg.App, routerName)
	}
	if !cfg.TLS {
		if router.TLS != nil {
			return fmt.Errorf("traefik validate (%s): router %s unexpected TLS config when TLS=false", cfg.App, routerName)
		}
		return nil
	}
	if router.TLS == nil {
		return fmt.Errorf("traefik validate (%s): router %s missing tls section", cfg.App, routerName)
	}
	if !slices.Contains(eps, InternalEntryPoint) {
		if router.TLS.Options != "" {
			return fmt.Errorf("traefik validate (%s): router %s unexpected tls.options on public route", cfg.App, routerName)
		}
		return nil
	}
	optName := "app-" + cfg.App
	if router.TLS.Options != optName {
		return fmt.Errorf("traefik validate (%s): router %s tls.options must be %s", cfg.App, routerName, optName)
	}
	return nil
}

func validateDocTLS(cfg RouteConfig, anyInternal bool, docTLS *strictTLSSection) error {
	if !cfg.TLS || !anyInternal {
		if docTLS != nil {
			return fmt.Errorf("traefik validate (%s): unexpected top-level tls section", cfg.App)
		}
		return nil
	}
	optName := "app-" + cfg.App
	if docTLS == nil || len(docTLS.Options) != 1 {
		return fmt.Errorf("traefik validate (%s): tls.options must define exactly 1 option (%s)", cfg.App, optName)
	}
	opt, ok := docTLS.Options[optName]
	if !ok || opt.MinVersion != "VersionTLS12" {
		return fmt.Errorf("traefik validate (%s): tls.options[%s] must set minVersion=VersionTLS12", cfg.App, optName)
	}
	return nil
}

func validateServiceLoadBalancer(cfg RouteConfig, svcName string, upstreamPort int, svc strictServiceConfig) error {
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
	wantURL := fmt.Sprintf("http://127.0.0.1:%d", upstreamPort)
	if servers[0].URL != wantURL {
		return fmt.Errorf("traefik validate (%s): service %s upstream server URL mismatch", cfg.App, svcName)
	}
	return nil
}

func validateRouterMiddlewareRefs(cfg RouteConfig, idx int, r Route, routerName string, router strictRouterConfig) error {
	var wantAttached []string
	if cfg.Retry && !cfg.Maintenance {
		wantAttached = append(wantAttached, RetryMiddlewareName(cfg.App))
	}
	if r.MaxBodyBytes > 0 {
		wantAttached = append(wantAttached, BodyMiddlewareName(cfg.App, idx))
	}
	if !slices.Equal(router.Middlewares, wantAttached) {
		return fmt.Errorf("traefik validate (%s): router %s middlewares mismatch", cfg.App, routerName)
	}
	return nil
}

func validateAllMiddlewares(cfg RouteConfig, mws map[string]strictMiddlewareConfig) error {
	wantRetry := cfg.Retry && !cfg.Maintenance
	expectedCount := 0
	if wantRetry {
		expectedCount++
		retryName := RetryMiddlewareName(cfg.App)
		mw, ok := mws[retryName]
		if !ok || mw.Retry == nil || mw.Buffering != nil || mw.Retry.Attempts != 10 || mw.Retry.InitialInterval != "200ms" {
			return fmt.Errorf("traefik validate (%s): middleware %s definition mismatch", cfg.App, retryName)
		}
	}
	for i, r := range cfg.Routes {
		if r.MaxBodyBytes <= 0 {
			continue
		}
		expectedCount++
		bodyName := BodyMiddlewareName(cfg.App, i)
		mw, ok := mws[bodyName]
		if !ok || mw.Buffering == nil || mw.Retry != nil || mw.Buffering.MaxRequestBodyBytes != r.MaxBodyBytes {
			return fmt.Errorf("traefik validate (%s): middleware %s definition mismatch", cfg.App, bodyName)
		}
	}
	if len(mws) != expectedCount {
		return fmt.Errorf("traefik validate (%s): expected %d middleware definitions, got %d", cfg.App, expectedCount, len(mws))
	}
	return nil
}
