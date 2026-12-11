package tlsconfig

import (
	"bytes"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/benalbrecht/sublet/internal/egress"
)

const (
	// DefaultConfigPath is the default path to Traefik's static YAML configuration.
	DefaultConfigPath = "/etc/sublet/traefik.yml"
	// DefaultEnvPath is the default path to the root-only Traefik environment file.
	DefaultEnvPath = "/etc/sublet/traefik.env"
	// DefaultCertsDir is the writable Traefik certificates directory inside the systemd sandbox.
	DefaultCertsDir = "/var/lib/sublet/traefik/certs"
	// DefaultInternalTLSPath is the managed dynamic TLS config under apps.d/_internal/.
	DefaultInternalTLSPath = "/var/lib/sublet/traefik/apps.d/_internal/tls.yml"
	// ManagedHeader identifies files written and owned by `sublet tls`.
	ManagedHeader = "# Managed by sublet tls"
	// LetsEncryptStagingCA is the Let's Encrypt ACME v2 staging directory URL.
	LetsEncryptStagingCA = "https://acme-staging-v02.api.letsencrypt.org/directory"
	// ACMEProdStorage is the filename for production ACME storage inside DefaultCertsDir.
	ACMEProdStorage = "acme.json"
	// ACMEStagingStorage is the filename for staging ACME storage inside DefaultCertsDir.
	ACMEStagingStorage = "acme-staging.json"
	// WildcardCertFile is the installed filename for wildcard certificates inside DefaultCertsDir.
	WildcardCertFile = "wildcard.crt"
	// WildcardKeyFile is the installed filename for wildcard private keys inside DefaultCertsDir.
	WildcardKeyFile = "wildcard.key"
	// TraefikServiceName is the systemd unit for Sublet's Traefik ingress.
	TraefikServiceName = "sublet-traefik.service"
	// DefaultResolverName is the certificatesResolvers key managed by `sublet tls acme`.
	DefaultResolverName = "letsencrypt"
)

// ACMEOptions configures `PatchACME` and `Manager.ApplyACME`.
type ACMEOptions struct {
	Email        string
	Challenge    string   // "http" (default), "tls", or "dns"
	DNSProvider  string   // required when Challenge == "dns"
	DNSResolvers []string // optional DNS resolvers for dnsChallenge
	Staging      bool
	CAServer     string // optional custom ACME directory URL (mutually exclusive with Staging)
	StoragePath  string // resolved path to acme.json or acme-staging.json
	RedirectHTTP bool   // whether to configure web -> websecure HTTPS redirect
	EnvData      []byte // optional KEY=VALUE env file contents for /etc/sublet/traefik.env
	DryRun       bool
}

// ValidateStaticConfig verifies that raw contains Sublet's required Traefik static config invariants:
// api, entryPoints (websecure, sublet-internal, sublet-api), providers.file, and JSON accessLog
// keeping User-Agent and Referer headers. Key matching is case-insensitive to match Traefik v3.
func ValidateStaticConfig(raw []byte) error {
	var doc yaml.Node
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return fmt.Errorf("parse traefik static config: %w", err)
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		return errors.New("traefik static config root must be a YAML mapping")
	}
	root := doc.Content[0]
	if mapLookup(root, "api") == nil {
		return errors.New("traefik static config missing required top-level `api` section")
	}
	eps := mapLookup(root, "entryPoints")
	if mapLookup(eps, "websecure") == nil {
		return errors.New("traefik static config missing required entryPoints.websecure")
	}
	if mapLookup(eps, egress.DefaultInternalEntryPointName) == nil {
		return fmt.Errorf("traefik static config missing required entryPoints.%s", egress.DefaultInternalEntryPointName)
	}
	if mapLookup(eps, "sublet-api") == nil {
		return errors.New("traefik static config missing required entryPoints.sublet-api")
	}
	fileProv := mapLookup(mapLookup(root, "providers"), "file")
	dirNode := mapLookup(fileProv, "directory")
	if dirNode == nil || strings.TrimSpace(dirNode.Value) == "" {
		return errors.New("traefik static config missing required providers.file.directory")
	}
	accessLog := mapLookup(root, "accessLog")
	fmtNode := mapLookup(accessLog, "format")
	if fmtNode == nil || !strings.EqualFold(strings.TrimSpace(fmtNode.Value), "json") {
		return errors.New("traefik static config missing required JSON accessLog")
	}
	for _, hdr := range []string{"User-Agent", "Referer"} {
		if !accessLogNodeKeepsHeader(accessLog, hdr) {
			return fmt.Errorf("traefik static config accessLog must keep %s header", hdr)
		}
	}
	return nil
}

func accessLogNodeKeepsHeader(accessLog *yaml.Node, name string) bool {
	headers := mapLookup(mapLookup(accessLog, "fields"), "headers")
	if headers == nil || headers.Kind != yaml.MappingNode {
		return true
	}
	if names := mapLookup(headers, "names"); names != nil && names.Kind == yaml.MappingNode {
		if val := mapLookup(names, name); val != nil {
			return strings.EqualFold(strings.TrimSpace(val.Value), "keep")
		}
	}
	def := mapLookup(headers, "defaultMode")
	return def != nil && strings.EqualFold(strings.TrimSpace(def.Value), "keep")
}

type staticConfigCheck struct {
	EntryPoints map[string]staticEPCheck  `yaml:"entryPoints"`
	Resolvers   map[string]staticResCheck `yaml:"certificatesResolvers"`
}

type staticEPCheck struct {
	Address string            `yaml:"address"`
	HTTP    *staticEPHTTPNode `yaml:"http"`
}

type staticEPHTTPNode struct {
	TLS          *staticEPTLSNode          `yaml:"tls"`
	Redirections *staticEPRedirectionsNode `yaml:"redirections"`
}

type staticEPTLSNode struct {
	CertResolver string `yaml:"certResolver"`
}

type staticEPRedirectionsNode struct {
	EntryPoint *staticEPRedirectTarget `yaml:"entryPoint"`
}

type staticEPRedirectTarget struct {
	To     string `yaml:"to"`
	Scheme string `yaml:"scheme"`
}

type staticResCheck struct {
	ACME *staticACMECheck `yaml:"acme"`
}

type staticACMECheck struct {
	Email         string         `yaml:"email"`
	CAServer      string         `yaml:"caServer"`
	Storage       string         `yaml:"storage"`
	HTTPChallenge map[string]any `yaml:"httpChallenge"`
	TLSChallenge  map[string]any `yaml:"tlsChallenge"`
	DNSChallenge  *struct {
		Provider  string   `yaml:"provider"`
		Resolvers []string `yaml:"resolvers"`
	} `yaml:"dnsChallenge"`
}

// ValidateACMEOptions checks ACMEOptions for logical consistency before patching.
func ValidateACMEOptions(opts ACMEOptions) error {
	ch := normalizeChallenge(opts.Challenge)
	switch ch {
	case "http", "tls", "dns":
	default:
		return fmt.Errorf("unsupported ACME challenge %q (expected http, tls, or dns)", opts.Challenge)
	}
	if ch == "dns" && strings.TrimSpace(opts.DNSProvider) == "" {
		return errors.New("--dns-provider is required when --challenge=dns")
	}
	if ch != "dns" && strings.TrimSpace(opts.DNSProvider) != "" {
		return errors.New("--dns-provider is only valid with --challenge=dns")
	}
	if ch != "dns" && len(opts.DNSResolvers) > 0 {
		return errors.New("--dns-resolvers is only valid with --challenge=dns")
	}
	if opts.Staging && strings.TrimSpace(opts.CAServer) != "" {
		return errors.New("--staging and --ca-server are mutually exclusive")
	}
	if ca := strings.TrimSpace(opts.CAServer); ca != "" {
		u, err := url.Parse(ca)
		if err != nil || u.Scheme != "https" || u.Host == "" {
			return fmt.Errorf("invalid --ca-server URL %q (expected https://...)", opts.CAServer)
		}
	}
	if strings.TrimSpace(opts.StoragePath) == "" {
		return errors.New("ACME storage path is required")
	}
	return nil
}

func normalizeChallenge(ch string) string {
	ch = strings.ToLower(strings.TrimSpace(ch))
	if ch == "" {
		return "http"
	}
	return ch
}

// PatchACME patches raw traefik.yml to enable ACME on entryPoints.websecure and
// certificatesResolvers.letsencrypt while preserving unrelated settings and comments.
func PatchACME(raw []byte, opts ACMEOptions) ([]byte, error) {
	if err := ValidateACMEOptions(opts); err != nil {
		return nil, err
	}
	doc, root, err := parseAndValidateDoc(raw)
	if err != nil {
		return nil, err
	}

	eps := mapEnsureMapping(root, "entryPoints")
	if opts.RedirectHTTP {
		setWebRedirect(eps)
	} else {
		clearWebRedirect(eps)
	}

	ws := mapEnsureMapping(eps, "websecure")
	wsHTTP := mapEnsureMapping(ws, "http")
	wsTLS := mapEnsureMapping(wsHTTP, "tls")
	wsTLS.Style = 0
	mapSetScalar(wsTLS, "certResolver", DefaultResolverName)

	resolvers := mapEnsureMapping(root, "certificatesResolvers")
	le := mapEnsureMapping(resolvers, DefaultResolverName)
	acmeNode := buildACMENode(opts)
	mapSetNode(le, "acme", acmeNode)

	return encodeAndValidate(doc)
}

// PatchWildcard patches raw traefik.yml for wildcard certificate mode: strips
// certificatesResolvers.letsencrypt and websecure.http.tls.certResolver while keeping
// entryPoints.websecure.http.tls: {} and optionally configuring web -> websecure redirect.
func PatchWildcard(raw []byte, redirectHTTP bool) ([]byte, error) {
	doc, root, err := parseAndValidateDoc(raw)
	if err != nil {
		return nil, err
	}

	eps := mapEnsureMapping(root, "entryPoints")
	if redirectHTTP {
		setWebRedirect(eps)
	} else {
		clearWebRedirect(eps)
	}

	clearACMEFromDoc(root, eps)
	return encodeAndValidate(doc)
}

// PatchDisable patches raw traefik.yml to disable ACME and HTTP->HTTPS redirection,
// restoring entryPoints.websecure.http.tls: {} while preserving unrelated settings and comments.
func PatchDisable(raw []byte) ([]byte, error) {
	return PatchWildcard(raw, false)
}

func parseAndValidateDoc(raw []byte) (*yaml.Node, *yaml.Node, error) {
	if err := ValidateStaticConfig(raw); err != nil {
		return nil, nil, err
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return nil, nil, fmt.Errorf("parse traefik YAML document: %w", err)
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		return nil, nil, errors.New("traefik static config root must be a YAML mapping")
	}
	return &doc, doc.Content[0], nil
}

func encodeAndValidate(doc *yaml.Node) ([]byte, error) {
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(doc); err != nil {
		_ = enc.Close()
		return nil, fmt.Errorf("encode patched traefik config: %w", err)
	}
	if err := enc.Close(); err != nil {
		return nil, fmt.Errorf("finalize patched traefik config: %w", err)
	}
	out := buf.Bytes()
	if err := ValidateStaticConfig(out); err != nil {
		return nil, fmt.Errorf("patched traefik config failed invariant check: %w", err)
	}
	return out, nil
}

func buildACMENode(opts ACMEOptions) *yaml.Node {
	n := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	if email := strings.TrimSpace(opts.Email); email != "" {
		mapSetScalar(n, "email", email)
	}
	if opts.Staging {
		mapSetScalar(n, "caServer", LetsEncryptStagingCA)
	} else if ca := strings.TrimSpace(opts.CAServer); ca != "" {
		mapSetScalar(n, "caServer", ca)
	}
	mapSetScalar(n, "storage", strings.TrimSpace(opts.StoragePath))

	switch normalizeChallenge(opts.Challenge) {
	case "http":
		httpCh := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		mapSetScalar(httpCh, "entryPoint", "web")
		mapSetNode(n, "httpChallenge", httpCh)
	case "tls":
		tlsCh := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map", Style: yaml.FlowStyle}
		mapSetNode(n, "tlsChallenge", tlsCh)
	case "dns":
		dnsCh := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		mapSetScalar(dnsCh, "provider", strings.TrimSpace(opts.DNSProvider))
		if len(opts.DNSResolvers) > 0 {
			seq := &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
			for _, r := range opts.DNSResolvers {
				if trimmed := strings.TrimSpace(r); trimmed != "" {
					seq.Content = append(seq.Content, scalarNode(trimmed))
				}
			}
			if len(seq.Content) > 0 {
				mapSetNode(dnsCh, "resolvers", seq)
			}
		}
		mapSetNode(n, "dnsChallenge", dnsCh)
	}
	return n
}

func setWebRedirect(eps *yaml.Node) {
	web := mapEnsureMapping(eps, "web")
	if mapLookup(web, "address") == nil {
		mapSetScalar(web, "address", ":80")
	}
	webHTTP := mapEnsureMapping(web, "http")
	redirs := mapEnsureMapping(webHTTP, "redirections")
	ep := mapEnsureMapping(redirs, "entryPoint")
	mapSetScalar(ep, "to", "websecure")
	mapSetScalar(ep, "scheme", "https")
}

func clearWebRedirect(eps *yaml.Node) {
	web := mapLookup(eps, "web")
	if web == nil || web.Kind != yaml.MappingNode {
		return
	}
	webHTTP := mapLookup(web, "http")
	if webHTTP == nil || webHTTP.Kind != yaml.MappingNode {
		return
	}
	mapDelete(webHTTP, "redirections")
	if len(webHTTP.Content) == 0 {
		mapDelete(web, "http")
	}
}

func clearACMEFromDoc(root, eps *yaml.Node) {
	ws := mapEnsureMapping(eps, "websecure")
	wsHTTP := mapEnsureMapping(ws, "http")
	wsTLS := mapEnsureMapping(wsHTTP, "tls")
	mapDelete(wsTLS, "certResolver")
	if len(wsTLS.Content) == 0 {
		wsTLS.Style = yaml.FlowStyle
	}

	if resolvers := mapLookup(root, "certificatesResolvers"); resolvers != nil && resolvers.Kind == yaml.MappingNode {
		mapDelete(resolvers, DefaultResolverName)
		if len(resolvers.Content) == 0 {
			mapDelete(root, "certificatesResolvers")
		}
	}
}

func scalarNode(val string) *yaml.Node {
	return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: val}
}

func mapLookup(m *yaml.Node, key string) *yaml.Node {
	if m == nil || m.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if strings.EqualFold(m.Content[i].Value, key) {
			return m.Content[i+1]
		}
	}
	return nil
}

func mapEnsureMapping(m *yaml.Node, key string) *yaml.Node {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if strings.EqualFold(m.Content[i].Value, key) {
			if m.Content[i+1].Kind != yaml.MappingNode {
				m.Content[i+1] = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
			}
			return m.Content[i+1]
		}
	}
	v := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	m.Content = append(m.Content, scalarNode(key), v)
	return v
}

func mapSetScalar(m *yaml.Node, key, val string) {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if strings.EqualFold(m.Content[i].Value, key) {
			m.Content[i+1] = scalarNode(val)
			return
		}
	}
	m.Content = append(m.Content, scalarNode(key), scalarNode(val))
}

func mapSetNode(m *yaml.Node, key string, val *yaml.Node) {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if strings.EqualFold(m.Content[i].Value, key) {
			m.Content[i+1] = val
			return
		}
	}
	m.Content = append(m.Content, scalarNode(key), val)
}

func mapDelete(m *yaml.Node, key string) {
	if m == nil || m.Kind != yaml.MappingNode {
		return
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if strings.EqualFold(m.Content[i].Value, key) {
			m.Content = append(m.Content[:i], m.Content[i+2:]...)
			return
		}
	}
}
