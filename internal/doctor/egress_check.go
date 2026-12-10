package doctor

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/netip"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"gopkg.in/yaml.v3"

	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/egress"
)

func defaultFileOwner(fi fs.FileInfo) (uid, gid uint32, ok bool) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, false
	}
	return st.Uid, st.Gid, true
}

func defaultLookupGroupGID(name string) (uint32, error) {
	grp, err := user.LookupGroup(name)
	if err != nil {
		return 0, err
	}
	gid, err := strconv.ParseUint(grp.Gid, 10, 32)
	if err != nil {
		return 0, err
	}
	return uint32(gid), nil
}

func defaultLocalAddrs() ([]netip.Addr, error) {
	ifAddrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil, err
	}
	out := make([]netip.Addr, 0, len(ifAddrs))
	for _, a := range ifAddrs {
		var ip net.IP
		switch v := a.(type) {
		case *net.IPNet:
			ip = v.IP
		case *net.IPAddr:
			ip = v.IP
		}
		if addr, ok := netip.AddrFromSlice(ip); ok {
			out = append(out, addr.Unmap())
		}
	}
	return out, nil
}

type traefikAccessLogConfig struct {
	Format string `yaml:"format"`
	Fields *struct {
		Headers *struct {
			DefaultMode string            `yaml:"defaultMode"`
			Names       map[string]string `yaml:"names"`
		} `yaml:"headers"`
	} `yaml:"fields"`
}

func (a *traefikAccessLogConfig) keepsHeader(name string) bool {
	if a == nil || a.Fields == nil || a.Fields.Headers == nil {
		return false
	}
	for k, v := range a.Fields.Headers.Names {
		if strings.EqualFold(k, name) {
			return strings.EqualFold(strings.TrimSpace(v), "keep")
		}
	}
	return strings.EqualFold(strings.TrimSpace(a.Fields.Headers.DefaultMode), "keep")
}

type traefikEntryPointConfig struct {
	Address string `yaml:"address"`
	HTTP    *struct {
		TLS *struct {
			CertResolver string `yaml:"certResolver"`
		} `yaml:"tls"`
	} `yaml:"http"`
}

type traefikACMEConfig struct {
	Storage      string `yaml:"storage"`
	DNSChallenge *struct {
		Provider string `yaml:"provider"`
	} `yaml:"dnsChallenge"`
}

type traefikCertResolverConfig struct {
	ACME *traefikACMEConfig `yaml:"acme"`
}

type traefikStaticConfig struct {
	EntryPoints           map[string]traefikEntryPointConfig   `yaml:"entryPoints"`
	CertificatesResolvers map[string]traefikCertResolverConfig `yaml:"certificatesResolvers"`
	AccessLog             *traefikAccessLogConfig              `yaml:"accessLog"`
}

type traefikEntryPointSummary struct {
	configFound   bool
	websecurePort int
	hasInternal   bool
	internalPort  int
}

func (d *Doctor) loadTraefikEntryPoints() traefikEntryPointSummary {
	out := traefikEntryPointSummary{websecurePort: 443}
	path := cmp.Or(d.TraefikConfigPath, "/etc/sublet/traefik.yml")
	raw, err := d.ReadFile(path)
	if err != nil {
		return out
	}
	var cfg traefikStaticConfig
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		return out
	}
	out.configFound = true
	if ep, ok := cfg.EntryPoints["websecure"]; ok {
		if p, ok := parseEntryPointPort(ep.Address); ok {
			out.websecurePort = p
		}
	}
	if ep, ok := cfg.EntryPoints[egress.DefaultInternalEntryPointName]; ok {
		if p, ok := parseEntryPointPort(ep.Address); ok {
			out.hasInternal = true
			out.internalPort = p
		}
	}
	return out
}

func parseEntryPointPort(addr string) (int, bool) {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return 0, false
	}
	_, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return 0, false
	}
	p, err := strconv.Atoi(portStr)
	if err != nil || p < 1 || p > 65535 {
		return 0, false
	}
	return p, true
}

func (d *Doctor) isLocalHost(host string, localIPs []netip.Addr) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	addr = addr.Unmap()
	if addr.IsLoopback() || addr.IsUnspecified() {
		return true
	}
	return slices.Contains(localIPs, addr)
}

// checkEgress performs strictly local checks on /etc/sublet/egress.toml and sublet-egress.service.
// It never dials remote LAN hosts.
func (d *Doctor) checkEgress(ctx context.Context) CheckResult {
	cfgPath := cmp.Or(d.EgressConfigPath, egress.DefaultConfigPath)
	egGroup := cmp.Or(d.EgressGroup, "sublet-egress")

	fi, err := d.Stat(cfgPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return CheckResult{
				Name:    "egress-allowlist",
				Status:  StatusOK,
				Message: "no " + cfgPath + " configured (all LAN egress blocked)",
			}
		}
		return CheckResult{
			Name:    "egress-allowlist",
			Status:  StatusFail,
			Message: fmt.Sprintf("cannot stat %s: %v", cfgPath, err),
		}
	}

	if res, failed := d.checkEgressFileMode(cfgPath, egGroup, fi); failed {
		return res
	}

	raw, err := d.ReadFile(cfgPath)
	if err != nil {
		if errors.Is(err, os.ErrPermission) {
			return CheckResult{
				Name:    "egress-allowlist",
				Status:  StatusFail,
				Message: fmt.Sprintf("cannot inspect %s (mode %04o; run as root)", cfgPath, fi.Mode().Perm()),
				Hint:    "run `sudo sublet doctor` to validate " + cfgPath,
			}
		}
		return CheckResult{
			Name:    "egress-allowlist",
			Status:  StatusFail,
			Message: fmt.Sprintf("cannot read %s: %v", cfgPath, err),
		}
	}

	cfg, err := egress.ParseConfig(raw)
	if err != nil {
		return CheckResult{
			Name:    "egress-allowlist",
			Status:  StatusFail,
			Message: fmt.Sprintf("invalid %s: %v", cfgPath, err),
		}
	}

	if len(cfg.Services) == 0 {
		if warnRes, warned := d.checkEgressDaemonHealth(ctx, cfgPath, cfg); warned {
			return warnRes
		}
		return CheckResult{
			Name:    "egress-allowlist",
			Status:  StatusOK,
			Message: cfgPath + " valid (0 services configured)",
		}
	}

	res, err := d.Runner.Run(ctx, backend.Cmd{Name: "systemctl", Args: []string{"is-active", "sublet-egress.service"}})
	if err != nil || strings.TrimSpace(res.Stdout) != "active" {
		return CheckResult{
			Name:    "egress-allowlist",
			Status:  StatusFail,
			Message: fmt.Sprintf("sublet-egress.service is not active (%d service(s) configured in %s)", len(cfg.Services), cfgPath),
			Hint:    "run `sudo systemctl enable --now sublet-egress.service`",
		}
	}

	if checkRes, failed := d.checkEgressTraefikTargets(cfg); failed {
		return checkRes
	}
	if warnRes, warned := d.checkEgressDaemonHealth(ctx, cfgPath, cfg); warned {
		return warnRes
	}

	return CheckResult{
		Name:    "egress-allowlist",
		Status:  StatusOK,
		Message: fmt.Sprintf("sublet-egress.service active (%d service(s) configured)", len(cfg.Services)),
	}
}

func (d *Doctor) checkEgressDaemonHealth(ctx context.Context, cfgPath string, cfg *egress.Config) (CheckResult, bool) {
	if warnRes, warned := d.checkEgressDaemonBinary(ctx); warned {
		return warnRes, true
	}
	return d.checkEgressPolicyDigest(cfgPath, cfg)
}

func (d *Doctor) checkEgressDaemonBinary(ctx context.Context) (CheckResult, bool) {
	if d.Runner == nil || d.Readlink == nil {
		return CheckResult{}, false
	}
	res, err := d.Runner.Run(ctx, backend.Cmd{Name: "systemctl", Args: []string{"show", "--property=MainPID", "--value", "sublet-egress.service"}})
	if err != nil {
		return CheckResult{}, false
	}
	pid, err := strconv.Atoi(strings.TrimSpace(res.Stdout))
	if err != nil || pid <= 0 {
		return CheckResult{}, false
	}
	target, err := d.Readlink(fmt.Sprintf("/proc/%d/exe", pid))
	if err != nil || !strings.HasSuffix(target, " (deleted)") {
		return CheckResult{}, false
	}
	return CheckResult{
		Name:    "egress-allowlist",
		Status:  StatusWarn,
		Message: fmt.Sprintf("sublet-egress.service (pid %d) is running an outdated binary after package upgrade", pid),
		Hint:    "run `sudo systemctl restart sublet-egress.service` during a maintenance window (note: drops in-flight egress connections)",
	}, true
}

func (d *Doctor) checkEgressPolicyDigest(cfgPath string, cfg *egress.Config) (CheckResult, bool) {
	if d.ReadFile == nil {
		return CheckResult{}, false
	}
	sockDir := cmp.Or(d.EgressSocketDir, egress.DefaultSocketDir)
	raw, err := d.ReadFile(filepath.Join(sockDir, egress.PolicyDigestFileName))
	if err != nil {
		return CheckResult{}, false
	}
	daemonDigest := strings.ToLower(strings.TrimSpace(string(raw)))
	wantDigest := cfg.PolicyDigest()
	if daemonDigest != "" && daemonDigest != wantDigest {
		return CheckResult{
			Name:    "egress-allowlist",
			Status:  StatusWarn,
			Message: fmt.Sprintf("sublet-egress.service policy is out of date with %s", cfgPath),
			Hint:    "run `sudo systemctl reload sublet-egress.service` (and `sublet egress apply --all` if routes/aliases changed)",
		}, true
	}
	return CheckResult{}, false
}

func (d *Doctor) checkEgressFileMode(cfgPath, egGroup string, fi os.FileInfo) (CheckResult, bool) {
	perm := fi.Mode().Perm()
	hint := fmt.Sprintf("run `sudo chown root:%s %s && sudo chmod 0640 %s`", egGroup, cfgPath, cfgPath)
	if perm&0o027 != 0 {
		return CheckResult{
			Name:    "egress-allowlist",
			Status:  StatusFail,
			Message: fmt.Sprintf("%s has mode %04o (must be 0640 or 0600; no group write or world access)", cfgPath, perm),
			Hint:    hint,
		}, true
	}

	uid, gid, ok := d.FileOwner(fi)
	if !ok {
		return CheckResult{}, false
	}
	if uid != 0 {
		return CheckResult{
			Name:    "egress-allowlist",
			Status:  StatusFail,
			Message: fmt.Sprintf("%s is owned by uid %d (must be owned by root)", cfgPath, uid),
			Hint:    hint,
		}, true
	}
	if perm&0o040 != 0 && gid != 0 {
		if wantGID, gErr := d.LookupGroupGID(egGroup); gErr == nil && gid != wantGID {
			return CheckResult{
				Name:    "egress-allowlist",
				Status:  StatusFail,
				Message: fmt.Sprintf("%s group gid %d does not match %s (%d) or root (0)", cfgPath, gid, egGroup, wantGID),
				Hint:    hint,
			}, true
		}
	}
	return CheckResult{}, false
}

// checkEgressTraefikTargets performs strictly local Traefik checks:
//  1. If any service targets the default internal egress port (17443) locally, verify
//     sublet-internal is actually declared in /etc/sublet/traefik.yml (catches upgraded
//     hosts where traefik.yml is config|noreplace).
//  2. Warn if any service targets local Traefik's general websecure entrypoint (:443)
//     instead of sublet-internal (127.0.0.1:17443).
func (d *Doctor) checkEgressTraefikTargets(cfg *egress.Config) (CheckResult, bool) {
	epSummary := d.loadTraefikEntryPoints()
	defaultInternalPort, _ := parseEntryPointPort(egress.DefaultInternalEntryPointAddr)
	localIPs, _ := d.LocalAddrs()
	var frontingWarnings []string
	var missingInternalTargets []string
	for _, svc := range cfg.ResolvedServices() {
		host, portStr, splitErr := net.SplitHostPort(svc.Target)
		if splitErr != nil {
			continue
		}
		port, convErr := strconv.Atoi(portStr)
		if convErr != nil || !d.isLocalHost(host, localIPs) {
			continue
		}
		if port == epSummary.websecurePort {
			frontingWarnings = append(frontingWarnings, fmt.Sprintf("%s (%s)", svc.Name, svc.Target))
		}
		if epSummary.configFound && !epSummary.hasInternal && port == defaultInternalPort {
			missingInternalTargets = append(missingInternalTargets, fmt.Sprintf("%s (%s)", svc.Name, svc.Target))
		}
	}
	if len(missingInternalTargets) > 0 {
		traefikPath := cmp.Or(d.TraefikConfigPath, "/etc/sublet/traefik.yml")
		return CheckResult{
			Name:    "egress-allowlist",
			Status:  StatusFail,
			Message: fmt.Sprintf("service(s) %s target %s, but %s is missing entryPoints.%s", strings.Join(missingInternalTargets, ", "), egress.DefaultInternalEntryPointAddr, traefikPath, egress.DefaultInternalEntryPointName),
			Hint:    fmt.Sprintf("add `%s: { address: %q }` under `entryPoints:` in %s and restart sublet-traefik.service", egress.DefaultInternalEntryPointName, egress.DefaultInternalEntryPointAddr, traefikPath),
		}, true
	}
	if len(frontingWarnings) > 0 {
		return CheckResult{
			Name:    "egress-allowlist",
			Status:  StatusWarn,
			Message: fmt.Sprintf("service(s) %s target local Traefik general :%d entrypoint (domain-fronting risk)", strings.Join(frontingWarnings, ", "), epSummary.websecurePort),
			Hint:    fmt.Sprintf("set `visibility = \"internal\"` (or `\"both\"`) on the target app's [[routes]] entry and point target at %s (%s)", egress.DefaultInternalEntryPointAddr, egress.DefaultInternalEntryPointName),
		}, true
	}
	return CheckResult{}, false
}
