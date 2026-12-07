package clientcfg

import (
	"cmp"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/benalbrecht/sublet/internal/validate"
)

// Config represents $XDG_CONFIG_HOME/sublet/config.toml (fallback ~/.config/sublet/config.toml).
type Config struct {
	DefaultHost string                `toml:"default_host"`
	Hosts       map[string]HostConfig `toml:"hosts"`
	Exists      bool                  `toml:"-"`
	Path        string                `toml:"-"`
}

// HostConfig declares a named remote Sublet host entry under [hosts.<name>].
type HostConfig struct {
	Address string `toml:"address"`
	SSHPort int    `toml:"ssh_port"`
}

// ResolvedTarget is the final post-parse local/remote execution target.
type ResolvedTarget struct {
	Remote       bool
	Input        string // raw host input before alias resolution (flag, env, or default_host)
	Alias        string // matched [hosts.<name>] key, if any
	Address      string // bare hostname or IP address to connect to
	Port         int    // 0 means omit -p and defer to ~/.ssh/config
	ConfigExists bool
}

// DisplayTarget returns "alias (address)" when a config.toml alias resolved,
// or bare address when the target was supplied verbatim.
func (t ResolvedTarget) DisplayTarget() string {
	if t.Alias != "" && t.Alias != t.Address {
		return fmt.Sprintf("%s (%s)", t.Alias, t.Address)
	}
	return t.Address
}

var bareHostRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,252}$`)

// ValidateAddress verifies that addr is a bare hostname, FQDN, IPv4, or IPv6 address
// (rejecting user@host, host:port, leading '-', empty, whitespace, and control chars).
func ValidateAddress(addr string) error {
	if addr == "" {
		return fmt.Errorf("host address must not be empty")
	}
	if strings.TrimSpace(addr) != addr || strings.ContainsAny(addr, " \t\r\n") {
		return fmt.Errorf("invalid host address %q: whitespace is not allowed", addr)
	}
	if err := validate.NoControlChars(addr); err != nil {
		return fmt.Errorf("invalid host address %q: %w", addr, err)
	}
	if strings.HasPrefix(addr, "-") {
		return fmt.Errorf("invalid host address %q: must not start with '-'", addr)
	}
	if strings.Contains(addr, "@") {
		return fmt.Errorf("invalid host address %q: omit user@ prefix (Sublet fixes the SSH account automatically)", addr)
	}
	// Bare IPv4 or IPv6 literal (e.g. 192.0.2.10 or 2001:db8::1). Reject zone IDs or brackets.
	if ip, err := netip.ParseAddr(addr); err == nil && ip.Zone() == "" {
		return nil
	}
	if strings.Contains(addr, ":") {
		return fmt.Errorf("invalid host address %q: omit :port (use ssh_port or --ssh-port instead)", addr)
	}
	if !bareHostRe.MatchString(addr) {
		return fmt.Errorf("invalid host address %q: must be a bare hostname, FQDN, or IP address", addr)
	}
	return nil
}

// ConfigPath returns the path to config.toml using XDG_CONFIG_HOME or ~/.config.
func ConfigPath(getenv func(string) string, homeDir func() (string, error)) (string, error) {
	if xdg := strings.TrimSpace(getenv("XDG_CONFIG_HOME")); xdg != "" {
		return filepath.Join(xdg, "sublet", "config.toml"), nil
	}
	home, err := homeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home directory for sublet config: %w", err)
	}
	return filepath.Join(home, ".config", "sublet", "config.toml"), nil
}

// Load reads and validates config.toml. A missing file is not an error and returns Exists=false.
func Load(getenv func(string) string, homeDir func() (string, error)) (Config, error) {
	p, err := ConfigPath(getenv, homeDir)
	if err != nil {
		return Config{}, err
	}
	root, err := os.OpenRoot(filepath.Dir(p))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Config{Path: p}, nil
		}
		return Config{}, fmt.Errorf("open config dir for %s: %w", p, err)
	}
	defer func() { _ = root.Close() }()

	raw, err := root.ReadFile(filepath.Base(p))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Config{Path: p}, nil
		}
		return Config{}, fmt.Errorf("read %s: %w", p, err)
	}
	cfg, err := Parse(raw)
	if err != nil {
		return Config{}, fmt.Errorf("%s: %w", p, err)
	}
	cfg.Exists = true
	cfg.Path = p
	return cfg, nil
}

// Parse decodes and strictly validates raw config.toml bytes.
func Parse(raw []byte) (Config, error) {
	var cfg Config
	md, err := toml.Decode(string(raw), &cfg)
	if err != nil {
		return Config{}, fmt.Errorf("parse config.toml: %w", err)
	}
	if undecoded := md.Undecoded(); len(undecoded) > 0 {
		return Config{}, fmt.Errorf("unknown field(s) in config.toml: %v", undecoded)
	}
	cfg.DefaultHost = strings.TrimSpace(cfg.DefaultHost)
	for name, hc := range cfg.Hosts {
		if strings.TrimSpace(name) == "" {
			return Config{}, fmt.Errorf("hosts entry name must not be empty")
		}
		if err := ValidateAddress(hc.Address); err != nil {
			return Config{}, fmt.Errorf("hosts.%s.address: %w", name, err)
		}
		if hc.SSHPort < 0 || hc.SSHPort > 65535 {
			return Config{}, fmt.Errorf("hosts.%s.ssh_port: must be between 0 and 65535 (got %d)", name, hc.SSHPort)
		}
	}
	return cfg, nil
}

// Resolve computes the final target using the normative precedence order:
//  1. SUBLET_NO_REMOTE=1 -> local
//  2. Explicit --host="" -> local
//  3. Explicit --host=<val> -> alias lookup in config.toml, else verbatim
//  4. SUBLET_HOST env -> alias lookup in config.toml, else verbatim
//  5. config.toml default_host -> alias lookup in config.toml, else verbatim
//
// Port precedence: --ssh-port > [hosts.<name>].ssh_port > 0 (defer to ~/.ssh/config).
func Resolve(getenv func(string) string, homeDir func() (string, error), flagHost *string, flagPort int) (ResolvedTarget, error) {
	if flagPort < 0 || flagPort > 65535 {
		return ResolvedTarget{}, fmt.Errorf("invalid --ssh-port %d: must be between 0 and 65535", flagPort)
	}
	if getenv("SUBLET_NO_REMOTE") == "1" {
		return ResolvedTarget{Remote: false}, nil
	}
	if flagHost != nil && *flagHost == "" {
		return ResolvedTarget{Remote: false}, nil
	}

	cfg, err := Load(getenv, homeDir)
	if err != nil {
		return ResolvedTarget{}, err
	}

	var rawHost string
	switch {
	case flagHost != nil:
		rawHost = strings.TrimSpace(*flagHost)
	default:
		rawHost = cmp.Or(strings.TrimSpace(getenv("SUBLET_HOST")), cfg.DefaultHost)
	}
	if rawHost == "" {
		return ResolvedTarget{Remote: false, ConfigExists: cfg.Exists}, nil
	}

	res := ResolvedTarget{
		Remote:       true,
		Input:        rawHost,
		ConfigExists: cfg.Exists,
	}
	if hc, ok := cfg.Hosts[rawHost]; ok {
		res.Alias = rawHost
		res.Address = hc.Address
		res.Port = cmp.Or(flagPort, hc.SSHPort)
		return res, nil
	}
	if err := ValidateAddress(rawHost); err != nil {
		return ResolvedTarget{}, err
	}
	res.Address = rawHost
	res.Port = flagPort
	return res, nil
}
