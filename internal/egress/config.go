package egress

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/benalbrecht/sublet/internal/state"
	"github.com/benalbrecht/sublet/internal/validate"
)

const (
	// DefaultConfigPath is the root-owned (0640 root:sublet-egress) host egress policy file.
	DefaultConfigPath = "/etc/sublet/egress.toml"
	// DefaultSocketDir holds host-side per-socket UDS subdirectories for sublet-egress (mode 0711).
	DefaultSocketDir = "/run/sublet-egress"
	// PolicyDigestFileName is the file under DefaultSocketDir containing the SHA-256 hex digest
	// of the normalized egress.toml currently enforced by sublet-egress.
	PolicyDigestFileName = "policy.sha256"
	// DefaultUIDMapDir holds uidmap.json written by state.Store and read by sublet-egress (2750).
	DefaultUIDMapDir = "/var/lib/sublet/egress"
	// UIDMapFileName is the JSON filename inside DefaultUIDMapDir mapping app -> uid_offset.
	UIDMapFileName = "uidmap.json"
	// SNISocketDirName is the preserved subdirectory under DefaultSocketDir holding sni.sock.
	SNISocketDirName = "sni"
	// SNISocketName is the multiplexed UDS listener filename for TLS SNI-routed services.
	SNISocketName = "sni.sock"
	// TCPSocketPrefix prefixes preserved per-service UDS subdirectories for non-TLS raw TCP services.
	TCPSocketPrefix = "tcp-"
	// TCPSocketFileName is the UDS listener filename inside each tcp-<service>/ subdirectory.
	TCPSocketFileName = "tcp.sock"
	// DefaultRootfsDir is the packaged read-only empty rootfs directory for egress sidecars.
	DefaultRootfsDir = "/usr/lib/sublet/egress-rootfs"
	// DefaultSubletBin is the host path to the static sublet binary bind-mounted into sidecars.
	DefaultSubletBin = "/usr/bin/sublet"
	// ContainerSocketDir is the mount point inside egress sidecar containers for host UDS dirs.
	ContainerSocketDir = "/run/egress"
	// DefaultInternalEntryPointName is Traefik's dedicated loopback-only internal egress entrypoint.
	DefaultInternalEntryPointName = "sublet-internal"
	// DefaultInternalEntryPointAddr is the default loopback address for DefaultInternalEntryPointName
	// (strictly below state.MinAppPort = 18002 to avoid app port collisions).
	DefaultInternalEntryPointAddr = "127.0.0.1:17443"

	traefikAdminAPIPort = 18000
)

var (
	singleLabelAliasRe = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)
	metadataIPv6       = netip.MustParseAddr("fd00:ec2::254")
	zeroNetIPv4        = netip.MustParsePrefix("0.0.0.0/8")
	cgnatIPv4          = netip.MustParsePrefix("100.64.0.0/10")
	ulaIPv6            = netip.MustParsePrefix("fc00::/7")
	rfc1918Prefixes    = []netip.Prefix{
		netip.MustParsePrefix("10.0.0.0/8"),
		netip.MustParsePrefix("172.16.0.0/12"),
		netip.MustParsePrefix("192.168.0.0/16"),
	}
)

// TargetSpec is a validated, typed egress upstream target parsed from ServiceConfig.Target.
// Static IP literals are dialed directly with zero DNS lookup; hostname targets enforce
// connect-time IP checks via net.Dialer.Control to prevent DNS rebinding.
type TargetSpec struct {
	Raw             string
	IsStatic        bool
	AddrPort        netip.AddrPort
	Host            string
	Port            uint16
	AllowPrivateDNS bool
}

// DialAddr returns the canonical host:port string passed to net.Dialer.
func (t TargetSpec) DialAddr() string {
	if t.IsStatic {
		return t.AddrPort.String()
	}
	return net.JoinHostPort(t.Host, strconv.Itoa(int(t.Port)))
}

// Config represents the host-managed /etc/sublet/egress.toml allowlist file.
type Config struct {
	Services map[string]ServiceConfig `toml:"services"`
}

// ServiceConfig declares one operator-approved internal egress service.
type ServiceConfig struct {
	Target          string   `toml:"target"`
	SNI             []string `toml:"sni"`
	Alias           string   `toml:"alias"`
	Port            int      `toml:"port"`
	AllowApps       []string `toml:"allow_apps"`
	AllowPrivateDNS bool     `toml:"allow_private_dns"`
}

// ResolvedService is a validated, normalized service entry with its map key name.
type ResolvedService struct {
	Name            string
	Target          string
	TargetSpec      TargetSpec
	SNI             []string // normalized lowercase FQDNs; empty means raw TCP
	Alias           string
	Port            int
	AllowApps       []string
	AllowPrivateDNS bool
}

// IsTLS reports whether the service enforces TLS ClientHello SNI matching.
func (s ResolvedService) IsTLS() bool { return len(s.SNI) > 0 }

// SocketDirName returns the preserved subdirectory name under DefaultSocketDir for this service.
func (s ResolvedService) SocketDirName() string {
	if s.IsTLS() {
		return SNISocketDirName
	}
	return TCPSocketPrefix + s.Name
}

// SocketFileName returns the UDS filename inside SocketDirName().
func (s ResolvedService) SocketFileName() string {
	if s.IsTLS() {
		return SNISocketName
	}
	return TCPSocketFileName
}

// SocketRelPath returns the relative POSIX path "<dir>/<file>" under DefaultSocketDir / ContainerSocketDir.
func (s ResolvedService) SocketRelPath() string {
	return s.SocketDirName() + "/" + s.SocketFileName()
}

// SidecarRoute maps a TCP listen port inside an app's private network to a relative UDS path under ContainerSocketDir.
type SidecarRoute struct {
	Port          int
	SocketRelPath string
}

// AppSidecarSpec is the deterministic set of aliases, preserved socket directories, and TCP->UDS routes
// required by one app's egress sidecar container.
type AppSidecarSpec struct {
	Aliases    []string
	SocketDirs []string
	Routes     []SidecarRoute
	Services   []ResolvedService
}

// LoadConfig reads, parses, and validates an egress.toml file.
// If the file does not exist, the returned error wraps os.ErrNotExist.
func LoadConfig(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read egress config %q: %w", path, err)
	}
	return ParseConfig(data)
}

// ParseConfig decodes, normalizes, and strictly validates raw egress.toml bytes.
func ParseConfig(data []byte) (*Config, error) {
	var cfg Config
	md, err := toml.Decode(string(data), &cfg)
	if err != nil {
		return nil, fmt.Errorf("parse egress.toml: %w", err)
	}
	if undecoded := md.Undecoded(); len(undecoded) > 0 {
		return nil, fmt.Errorf("unknown field(s) in egress.toml: %v", undecoded)
	}
	if err := cfg.normalizeAndValidate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

func (c *Config) normalizeAndValidate() error {
	if len(c.Services) == 0 {
		return nil
	}

	// Track per-app conflicts across services:
	// - same app cannot have two services claiming the same SNI
	// - same app cannot map the same listen port to two different UDS sockets
	type appSNI struct{ app, sni string }
	seenAppSNI := make(map[appSNI]string)
	type appPort struct {
		app  string
		port int
	}
	seenAppPortSock := make(map[appPort]string)

	for _, name := range slices.Sorted(maps.Keys(c.Services)) {
		svc, err := normalizeServiceConfig(name, c.Services[name])
		if err != nil {
			return err
		}
		c.Services[name] = svc

		sockRel := SNISocketDirName + "/" + SNISocketName
		if len(svc.SNI) == 0 {
			sockRel = TCPSocketPrefix + name + "/" + TCPSocketFileName
		}
		for _, app := range svc.AllowApps {
			for _, sni := range svc.SNI {
				key := appSNI{app: app, sni: sni}
				if prev, exists := seenAppSNI[key]; exists {
					return fmt.Errorf("app %q has conflicting services %q and %q for SNI %q", app, prev, name, sni)
				}
				seenAppSNI[key] = name
			}
			pk := appPort{app: app, port: svc.Port}
			if prevSock, exists := seenAppPortSock[pk]; exists && prevSock != sockRel {
				return fmt.Errorf("app %q has conflicting socket mappings on port %d (%q vs %q)", app, svc.Port, prevSock, sockRel)
			}
			seenAppPortSock[pk] = sockRel
		}
	}

	return nil
}

func normalizeServiceConfig(name string, svc ServiceConfig) (ServiceConfig, error) {
	if err := validate.ServiceName(name); err != nil {
		return ServiceConfig{}, fmt.Errorf("services.%s: %w", name, err)
	}
	svc.Target = strings.TrimSpace(svc.Target)
	spec, err := ParseTargetSpec(svc.Target, svc.AllowPrivateDNS)
	if err != nil {
		return ServiceConfig{}, fmt.Errorf("services.%s.target: %w", name, err)
	}
	svc.Target = spec.Raw
	if svc.Port < 1 || svc.Port > 65535 {
		return ServiceConfig{}, fmt.Errorf("services.%s.port: must be between 1 and 65535, got %d", name, svc.Port)
	}
	svc.Alias = strings.ToLower(strings.TrimSpace(svc.Alias))
	if err := validateAlias(svc.Alias); err != nil {
		return ServiceConfig{}, fmt.Errorf("services.%s.alias: %w", name, err)
	}

	normApps, err := normalizeUniqueStrings(svc.AllowApps, false, "app", validate.AppName)
	if err != nil {
		return ServiceConfig{}, fmt.Errorf("services.%s.allow_apps: %w", name, err)
	}
	if len(normApps) == 0 {
		return ServiceConfig{}, fmt.Errorf("services.%s.allow_apps: at least one app is required", name)
	}
	svc.AllowApps = normApps

	normSNI, err := normalizeUniqueStrings(svc.SNI, true, "SNI", validateSNI)
	if err != nil {
		return ServiceConfig{}, fmt.Errorf("services.%s.sni: %w", name, err)
	}
	svc.SNI = normSNI
	return svc, nil
}

func normalizeUniqueStrings(items []string, lower bool, kind string, check func(string) error) ([]string, error) {
	seen := make(map[string]struct{}, len(items))
	out := make([]string, 0, len(items))
	for _, item := range items {
		item = strings.TrimSpace(item)
		if lower {
			item = strings.ToLower(item)
		}
		if err := check(item); err != nil {
			return nil, err
		}
		if _, dup := seen[item]; dup {
			return nil, fmt.Errorf("duplicate %s %q", kind, item)
		}
		seen[item] = struct{}{}
		out = append(out, item)
	}
	slices.Sort(out)
	return out, nil
}

func isDeniedReservedPort(port uint16) bool {
	return port == traefikAdminAPIPort || (int(port) >= state.MinAppPort && int(port) <= state.MaxAppPort)
}

func checkCommonDeniedAddr(ap netip.AddrPort) error {
	addr := ap.Addr().Unmap()
	port := ap.Port()
	if addr.IsUnspecified() || (addr.Is4() && zeroNetIPv4.Contains(addr)) {
		return fmt.Errorf("unspecified address %s is disallowed", addr)
	}
	if addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() {
		return fmt.Errorf("link-local / cloud metadata address %s is disallowed", addr)
	}
	if addr == metadataIPv6 {
		return fmt.Errorf("cloud metadata address %s is disallowed", addr)
	}
	if port == traefikAdminAPIPort {
		return fmt.Errorf("traefik admin API port %d is disallowed", traefikAdminAPIPort)
	}
	if int(port) >= state.MinAppPort && int(port) <= state.MaxAppPort {
		return fmt.Errorf("app loopback port %d in [%d..%d] is disallowed", port, state.MinAppPort, state.MaxAppPort)
	}
	return nil
}

// checkStaticDialAddr validates an explicit root-configured IP literal target.
// Loopback and RFC1918 literals (e.g. 127.0.0.1:17443, 127.0.0.1:5432, 192.168.10.20:5432)
// are permitted while unspecified, link-local/IMDS, Traefik API, and app loopback ports are denied.
func checkStaticDialAddr(ap netip.AddrPort) error {
	return checkCommonDeniedAddr(ap)
}

// checkHostnameDialAddr validates an IP resolved from a hostname target at connect(2) time.
// Loopback, unspecified, link-local/IMDS, Traefik API, and app loopback ports are ALWAYS denied;
// RFC1918, CGNAT (100.64.0.0/10), and IPv6 ULA (fc00::/7) are denied unless allowPrivateDNS is true.
func checkHostnameDialAddr(ap netip.AddrPort, allowPrivateDNS bool) error {
	if err := checkCommonDeniedAddr(ap); err != nil {
		return err
	}
	addr := ap.Addr().Unmap()
	if addr.IsLoopback() {
		return fmt.Errorf("hostname resolved to loopback address %s (disallowed)", addr)
	}
	if !allowPrivateDNS {
		for _, pfx := range rfc1918Prefixes {
			if pfx.Contains(addr) {
				return fmt.Errorf("hostname resolved to private RFC1918 address %s (set allow_private_dns = true to permit)", addr)
			}
		}
		if addr.Is4() && cgnatIPv4.Contains(addr) {
			return fmt.Errorf("hostname resolved to CGNAT address %s (set allow_private_dns = true to permit)", addr)
		}
		if addr.Is6() && ulaIPv6.Contains(addr) {
			return fmt.Errorf("hostname resolved to IPv6 ULA address %s (set allow_private_dns = true to permit)", addr)
		}
	}
	return nil
}

// ParseTargetSpec parses and validates a ServiceConfig.Target into a typed TargetSpec.
func ParseTargetSpec(target string, allowPrivateDNS bool) (TargetSpec, error) {
	if target == "" {
		return TargetSpec{}, fmt.Errorf("required (host:port)")
	}
	if err := validate.NoControlChars(target); err != nil {
		return TargetSpec{}, err
	}
	host, portStr, err := net.SplitHostPort(target)
	if err != nil {
		return TargetSpec{}, fmt.Errorf("invalid target %q: %w", target, err)
	}
	if host == "" || strings.TrimSpace(host) != host {
		return TargetSpec{}, fmt.Errorf("invalid target %q: empty or padded host", target)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		return TargetSpec{}, fmt.Errorf("invalid target %q: port must be 1..65535", target)
	}
	uport := uint16(port)
	if addr, err := netip.ParseAddr(host); err == nil {
		ap := netip.AddrPortFrom(addr.Unmap(), uport)
		if err := checkStaticDialAddr(ap); err != nil {
			return TargetSpec{}, fmt.Errorf("invalid target %q: %w", target, err)
		}
		return TargetSpec{
			Raw:             ap.String(),
			IsStatic:        true,
			AddrPort:        ap,
			Port:            uport,
			AllowPrivateDNS: allowPrivateDNS,
		}, nil
	}
	lowerHost := strings.ToLower(host)
	if isDeniedReservedPort(uport) {
		if uport == traefikAdminAPIPort {
			return TargetSpec{}, fmt.Errorf("invalid target %q: traefik admin API port %d is disallowed", target, traefikAdminAPIPort)
		}
		return TargetSpec{}, fmt.Errorf("invalid target %q: app loopback port %d in [%d..%d] is disallowed", target, uport, state.MinAppPort, state.MaxAppPort)
	}
	if err := validateAlias(lowerHost); err != nil {
		return TargetSpec{}, fmt.Errorf("invalid target %q: %w", target, err)
	}
	return TargetSpec{
		Raw:             net.JoinHostPort(lowerHost, strconv.Itoa(port)),
		IsStatic:        false,
		Host:            lowerHost,
		Port:            uport,
		AllowPrivateDNS: allowPrivateDNS,
	}, nil
}

func validateSNI(s string) error {
	if s == "" {
		return fmt.Errorf("empty SNI hostname")
	}
	if strings.HasSuffix(s, ".") {
		return fmt.Errorf("invalid SNI %q: trailing dot disallowed", s)
	}
	if _, err := netip.ParseAddr(s); err == nil {
		return fmt.Errorf("invalid SNI %q: IP literals are not valid TLS SNI hostnames", s)
	}
	return validate.Domain(s)
}

func validateAlias(s string) error {
	if s == "" {
		return fmt.Errorf("required")
	}
	if err := validate.NoControlChars(s); err != nil {
		return err
	}
	if _, err := netip.ParseAddr(s); err == nil {
		return fmt.Errorf("invalid alias %q: IP literals are not allowed", s)
	}
	if strings.Contains(s, ".") {
		return validate.Domain(s)
	}
	if !singleLabelAliasRe.MatchString(s) {
		return fmt.Errorf("invalid alias %q: must be a lowercase DNS hostname", s)
	}
	return nil
}

// ResolvedServices returns all configured services sorted by service name.
func (c *Config) ResolvedServices() []ResolvedService {
	if c == nil || len(c.Services) == 0 {
		return nil
	}
	out := make([]ResolvedService, 0, len(c.Services))
	for _, name := range slices.Sorted(maps.Keys(c.Services)) {
		s := c.Services[name]
		spec, _ := ParseTargetSpec(s.Target, s.AllowPrivateDNS)
		out = append(out, ResolvedService{
			Name:            name,
			Target:          s.Target,
			TargetSpec:      spec,
			SNI:             slices.Clone(s.SNI),
			Alias:           s.Alias,
			Port:            s.Port,
			AllowApps:       slices.Clone(s.AllowApps),
			AllowPrivateDNS: s.AllowPrivateDNS,
		})
	}
	return out
}

// SpecForApp builds the deterministic sidecar spec (aliases, preserved socket dirs, routes) for app.
// Returns nil when app has no authorized egress services.
func (c *Config) SpecForApp(app string) *AppSidecarSpec {
	if c == nil || len(c.Services) == 0 {
		return nil
	}
	var svcs []ResolvedService
	aliasSet := make(map[string]struct{})
	socketDirSet := make(map[string]struct{})
	routeByPort := make(map[int]string)

	for _, svc := range c.ResolvedServices() {
		if !slices.Contains(svc.AllowApps, app) {
			continue
		}
		svcs = append(svcs, svc)
		aliasSet[svc.Alias] = struct{}{}
		socketDirSet[svc.SocketDirName()] = struct{}{}
		routeByPort[svc.Port] = svc.SocketRelPath()
	}
	if len(svcs) == 0 {
		return nil
	}

	routes := make([]SidecarRoute, 0, len(routeByPort))
	for _, port := range slices.Sorted(maps.Keys(routeByPort)) {
		routes = append(routes, SidecarRoute{Port: port, SocketRelPath: routeByPort[port]})
	}
	slices.SortFunc(routes, func(a, b SidecarRoute) int {
		return cmp.Compare(a.Port, b.Port)
	})

	return &AppSidecarSpec{
		Aliases:    slices.Sorted(maps.Keys(aliasSet)),
		SocketDirs: slices.Sorted(maps.Keys(socketDirSet)),
		Routes:     routes,
		Services:   svcs,
	}
}

// PolicyDigest returns a deterministic SHA-256 hex digest of the normalized egress policy.
// Formatting/comment differences in egress.toml produce the same digest; any semantic change
// to services, targets, SNI lists, aliases, ports, allow_apps, or allow_private_dns changes it.
func (c *Config) PolicyDigest() string {
	h := sha256.New()
	writeField := func(s string) {
		_, _ = fmt.Fprintf(h, "%d:%s\n", len(s), s)
	}
	svcs := c.ResolvedServices()
	_, _ = fmt.Fprintf(h, "v1:%d\n", len(svcs))
	for _, s := range svcs {
		writeField(s.Name)
		writeField(s.Target)
		writeField(s.Alias)
		_, _ = fmt.Fprintf(h, "port=%d;private_dns=%t\n", s.Port, s.AllowPrivateDNS)
		_, _ = fmt.Fprintf(h, "sni=%d\n", len(s.SNI))
		for _, sni := range s.SNI {
			writeField(sni)
		}
		_, _ = fmt.Fprintf(h, "apps=%d\n", len(s.AllowApps))
		for _, app := range s.AllowApps {
			writeField(app)
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

// ReadPolicyDigest reads and validates the active policy SHA-256 hex digest written by
// sublet-egress under socketDir/policy.sha256.
// Uses direct path read rather than os.OpenRoot because DefaultSocketDir is mode 0711
// (traverse-only, non-listable) for unprivileged callers like sublet-runtime.
func ReadPolicyDigest(socketDir string) (string, error) {
	dir := cmp.Or(socketDir, DefaultSocketDir)
	p := filepath.Join(dir, PolicyDigestFileName)
	raw, err := os.ReadFile(p)
	if err != nil {
		return "", fmt.Errorf("read %s: %w", p, err)
	}
	digest := strings.TrimSpace(string(raw))
	if len(digest) != 64 {
		return "", fmt.Errorf("invalid egress policy digest length in %s (%d)", p, len(digest))
	}
	if _, err := hex.DecodeString(digest); err != nil {
		return "", fmt.Errorf("invalid egress policy digest in %s: %w", p, err)
	}
	return strings.ToLower(digest), nil
}
