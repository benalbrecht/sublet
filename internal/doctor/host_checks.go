package doctor

import (
	"cmp"
	"context"
	"crypto/x509"
	"encoding/base64"
	"encoding/json/v2"
	"encoding/pem"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
	"gopkg.in/yaml.v3"

	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/egress"
	"github.com/benalbrecht/sublet/internal/subid"
	"github.com/benalbrecht/sublet/internal/validate"
)

const (
	diskFailFreeBytes  = 512 << 20 // 512 MiB
	diskWarnFreeBytes  = 2 << 30   // 2 GiB
	diskFailFreeInodes = 1024
	certWarnWindow     = 14 * 24 * time.Hour
)

func (d *Doctor) checkOSSupport() CheckResult {
	raw, err := d.ReadFile("/etc/os-release")
	if err != nil {
		return CheckResult{
			Name:    "os-support",
			Status:  StatusWarn,
			Message: "cannot read /etc/os-release (untested OS)",
			Hint:    "Sublet is verified on Debian 13 (trixie), Debian Sid, and Ubuntu 26.04+",
		}
	}
	id, verID, codename, pretty := parseOSRelease(string(raw))
	if isSupportedOS(id, verID, codename) {
		return CheckResult{
			Name:    "os-support",
			Status:  StatusOK,
			Message: cmp.Or(pretty, id+" "+verID) + " (supported)",
		}
	}
	return CheckResult{
		Name:    "os-support",
		Status:  StatusWarn,
		Message: fmt.Sprintf("%s is outside the tested support matrix", cmp.Or(pretty, id+" "+verID)),
		Hint:    "Sublet is verified on Debian 13 (trixie), Debian Sid, and Ubuntu 26.04+ with podman >= 5.4 and cgroup v2",
	}
}

func parseOSRelease(raw string) (id, versionID, codename, pretty string) {
	for line := range strings.SplitSeq(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		v = strings.Trim(v, `"'`)
		switch k {
		case "ID":
			id = strings.ToLower(v)
		case "VERSION_ID":
			versionID = v
		case "VERSION_CODENAME":
			codename = strings.ToLower(v)
		case "PRETTY_NAME":
			pretty = v
		}
	}
	return id, versionID, codename, pretty
}

func isSupportedOS(id, versionID, codename string) bool {
	switch id {
	case "debian":
		if codename == "trixie" || codename == "forky" || codename == "sid" {
			return true
		}
		major, _, _ := strings.Cut(versionID, ".")
		n, err := strconv.Atoi(major)
		return err == nil && n >= 13
	case "ubuntu":
		major, _, _ := strings.Cut(versionID, ".")
		n, err := strconv.Atoi(major)
		return err == nil && n >= 26
	default:
		return false
	}
}

func (d *Doctor) checkAppArmorUserns() CheckResult {
	var warnings []string

	if raw, err := d.ReadFile("/proc/sys/user/max_user_namespaces"); err == nil {
		n, parseErr := strconv.Atoi(strings.TrimSpace(string(raw)))
		if parseErr == nil && n <= 0 {
			return CheckResult{
				Name:    "apparmor-userns",
				Status:  StatusFail,
				Message: fmt.Sprintf("user.max_user_namespaces=%d (unprivileged user namespaces disabled)", n),
				Hint:    "set `user.max_user_namespaces = 28633` in /etc/sysctl.d/99-sublet.conf and run `sudo sysctl --system`",
			}
		}
		if parseErr == nil && n < 1000 {
			warnings = append(warnings, fmt.Sprintf("user.max_user_namespaces=%d is low", n))
		}
	}

	if raw, err := d.ReadFile("/proc/sys/kernel/apparmor_restrict_unprivileged_userns"); err == nil {
		if strings.TrimSpace(string(raw)) == "1" {
			_, podmanProfErr := d.Stat("/etc/apparmor.d/podman")
			_, pastaProfErr := d.Stat("/etc/apparmor.d/usr.bin.pasta")
			_, sigDropInErr := d.Stat("/etc/apparmor.d/abstractions/base.d/sublet-podman-signal")
			switch {
			case podmanProfErr != nil:
				warnings = append(warnings, "kernel.apparmor_restrict_unprivileged_userns=1 without /etc/apparmor.d/podman (verify with `sudo sublet doctor --probe`)")
			case pastaProfErr == nil && sigDropInErr != nil:
				warnings = append(warnings, "AppArmor /etc/apparmor.d/usr.bin.pasta is present without /etc/apparmor.d/abstractions/base.d/sublet-podman-signal (podman SIGTERM to pasta may be denied during teardown)")
			}
			if len(warnings) == 0 {
				return CheckResult{
					Name:    "apparmor-userns",
					Status:  StatusOK,
					Message: "unprivileged user namespaces restricted by AppArmor with podman/pasta profiles active",
				}
			}
		}
	}

	if len(warnings) > 0 {
		return CheckResult{
			Name:    "apparmor-userns",
			Status:  StatusWarn,
			Message: strings.Join(warnings, "; "),
			Hint:    "verify `podman unshare true` via `sudo sublet doctor --probe`; keep userns=1 and install targeted AppArmor profiles (reinstall `sublet` for /etc/apparmor.d/abstractions/base.d/sublet-podman-signal) rather than disabling AppArmor globally",
		}
	}
	return CheckResult{
		Name:    "apparmor-userns",
		Status:  StatusOK,
		Message: "unprivileged user namespaces permitted",
	}
}

func (d *Doctor) checkFirewallConflicts(ctx context.Context) CheckResult {
	conflicts := []string{"firewalld.service", "docker.service"}
	var active []string
	for _, svc := range conflicts {
		if d.serviceIsActive(ctx, svc) {
			active = append(active, svc)
		}
	}
	ufwNFTConflict := d.ufwEnabledInConf() && (d.serviceIsActive(ctx, "nftables.service") || d.serviceIsEnabled(ctx, "nftables.service"))
	if ufwNFTConflict {
		msg := "ufw is enabled alongside nftables.service (Debian/Ubuntu /etc/nftables.conf runs `flush ruleset` and can silently wipe UFW rules on boot, reload, or stop)"
		if len(active) > 0 {
			msg += "; also active: " + strings.Join(active, ", ")
		}
		return CheckResult{
			Name:    "firewall-conflicts",
			Status:  StatusWarn,
			Message: msg,
			Hint:    "run `sudo systemctl disable --now nftables.service && sudo ufw reload && sudo systemctl restart sublet-nftables.service` so `sublet-nftables.service` coexists cleanly with UFW",
		}
	}
	if len(active) > 0 {
		return CheckResult{
			Name:    "firewall-conflicts",
			Status:  StatusWarn,
			Message: "potentially conflicting firewall/container daemon active: " + strings.Join(active, ", "),
			Hint:    "ensure `sublet-nftables.service` stays enabled and verify `inet sublet_egress` survives firewall reloads",
		}
	}
	return CheckResult{
		Name:    "firewall-conflicts",
		Status:  StatusOK,
		Message: "no conflicting firewalld/docker or ufw+nftables.service combinations active",
	}
}

func (d *Doctor) serviceIsActive(ctx context.Context, svc string) bool {
	res, err := d.Runner.Run(ctx, backend.Cmd{Name: "systemctl", Args: []string{"is-active", svc}})
	return err == nil && strings.TrimSpace(res.Stdout) == "active"
}

func (d *Doctor) serviceIsEnabled(ctx context.Context, svc string) bool {
	res, err := d.Runner.Run(ctx, backend.Cmd{Name: "systemctl", Args: []string{"is-enabled", svc}})
	return err == nil && strings.TrimSpace(res.Stdout) == "enabled"
}

func (d *Doctor) ufwEnabledInConf() bool {
	raw, err := d.ReadFile("/etc/ufw/ufw.conf")
	if err != nil {
		return false
	}
	for line := range strings.SplitSeq(string(raw), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		k, v, ok := strings.Cut(trimmed, "=")
		if !ok {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(k), "ENABLED") {
			return strings.EqualFold(strings.Trim(strings.TrimSpace(v), `"'`), "yes")
		}
	}
	return false
}

func (d *Doctor) checkDiskSpace() CheckResult {
	paths := []string{
		d.BaseDir,
		filepath.Join(d.BaseDir, "oci-stage"),
		d.HomeDirOf(d.RuntimeUser),
		d.HomeDirOf(d.BuilderUser),
	}
	seen := make(map[string]struct{}, len(paths))
	var fails, warns []string

	for _, p := range paths {
		clean := filepath.Clean(p)
		if _, dup := seen[clean]; dup {
			continue
		}
		seen[clean] = struct{}{}
		u, err := d.DiskStat(clean)
		if err != nil || (u.TotalBytes == 0 && u.TotalInodes == 0) {
			continue
		}
		if u.TotalBytes > 0 {
			pctFree := (u.FreeBytes * 100) / u.TotalBytes
			if u.FreeBytes < diskFailFreeBytes || pctFree < 5 {
				fails = append(fails, fmt.Sprintf("%s (%d MiB / %d%% free)", clean, u.FreeBytes>>20, pctFree))
				continue
			}
			if u.FreeBytes < diskWarnFreeBytes || pctFree < 15 {
				warns = append(warns, fmt.Sprintf("%s (%d MiB / %d%% free)", clean, u.FreeBytes>>20, pctFree))
			}
		}
		if u.TotalInodes > 0 && u.FreeInodes < diskFailFreeInodes {
			fails = append(fails, fmt.Sprintf("%s (%d free inodes)", clean, u.FreeInodes))
		}
	}

	if len(fails) > 0 {
		return CheckResult{
			Name:    "disk-space",
			Status:  StatusFail,
			Message: "critically low disk/inode headroom: " + strings.Join(fails, "; "),
			Hint:    "run `sublet _prune` as sublet-builder and sublet-runtime or expand storage before deploying",
		}
	}
	if len(warns) > 0 {
		return CheckResult{
			Name:    "disk-space",
			Status:  StatusWarn,
			Message: "low disk headroom: " + strings.Join(warns, "; "),
			Hint:    "monitor storage usage and confirm daily sublet-prune timers are active",
		}
	}
	return CheckResult{
		Name:    "disk-space",
		Status:  StatusOK,
		Message: "adequate disk and inode headroom on /var/lib/sublet and home directories",
	}
}

func (d *Doctor) checkUpgradeDrift() CheckResult {
	var fails, warns, notes []string

	d.checkTraefikDrift(&fails, &warns, &notes)
	d.checkEgressGroupDrift(&warns)
	d.checkAllocSubIDDrift(&fails)

	if len(fails) > 0 {
		return CheckResult{
			Name:    "upgrade-drift",
			Status:  StatusFail,
			Message: strings.Join(fails, "; "),
			Hint:    "resolve configuration drift before deploying (see `docs/HOST_SETUP.md` or run `sudo sublet doctor --fix` for safe repairs)",
		}
	}
	if len(warns) > 0 {
		return CheckResult{
			Name:    "upgrade-drift",
			Status:  StatusWarn,
			Message: strings.Join(warns, "; "),
			Hint:    "update config|noreplace files to match current Sublet defaults or run `sudo sublet doctor --fix`",
		}
	}
	msg := "no upgrade conffile, group, TLS cert, or subuid drift detected"
	if len(notes) > 0 {
		msg += " (" + strings.Join(notes, "; ") + ")"
	}
	return CheckResult{
		Name:    "upgrade-drift",
		Status:  StatusOK,
		Message: msg,
	}
}

func (d *Doctor) checkTraefikDrift(fails, warns, notes *[]string) {
	traefikPath := cmp.Or(d.TraefikConfigPath, "/etc/sublet/traefik.yml")
	raw, err := d.ReadFile(traefikPath)
	if err != nil {
		return
	}
	var cfg traefikStaticConfig
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		*fails = append(*fails, fmt.Sprintf("invalid %s: %v", traefikPath, err))
		return
	}
	if ep, ok := cfg.EntryPoints["websecure"]; ok {
		if ep.HTTP == nil || ep.HTTP.TLS == nil {
			*fails = append(*fails, traefikPath+" entryPoints.websecure missing http.tls (public routers inherit entrypoint TLS; add `http: { tls: {} }` under entryPoints.websecure)")
		}
	}
	if _, ok := cfg.EntryPoints["sublet-api"]; !ok {
		*warns = append(*warns, traefikPath+" missing entryPoints.sublet-api (127.0.0.1:18000)")
	}
	if _, ok := cfg.EntryPoints[egress.DefaultInternalEntryPointName]; !ok {
		*warns = append(*warns, traefikPath+" missing entryPoints."+egress.DefaultInternalEntryPointName)
	}
	if cfg.AccessLog != nil && strings.EqualFold(strings.TrimSpace(cfg.AccessLog.Format), "json") {
		var missing []string
		for _, hdr := range []string{"User-Agent", "Referer"} {
			if !cfg.AccessLog.keepsHeader(hdr) {
				missing = append(missing, hdr)
			}
		}
		if len(missing) > 0 {
			hints := make([]string, 0, len(missing))
			for _, hdr := range missing {
				hints = append(hints, fmt.Sprintf("accessLog.fields.headers.names.%s: keep", hdr))
			}
			*warns = append(*warns, fmt.Sprintf("%s JSON accessLog drops %s header(s) (set %s for sublet-stats bot/referrer analytics)",
				traefikPath, strings.Join(missing, ", "), strings.Join(hints, " and ")))
		}
	}
	apiRoute := filepath.Join(d.BaseDir, "traefik", "apps.d", "_internal", "api.yml")
	if _, err := d.Stat(apiRoute); err != nil {
		*warns = append(*warns, "missing "+apiRoute+" (Traefik cutover confirmation API route)")
	}

	d.checkTLSCertExpiry(fails, warns)
	d.checkTraefikACME(&cfg, fails, warns, notes)
}

func (d *Doctor) checkTraefikACME(cfg *traefikStaticConfig, fails, warns, notes *[]string) {
	if len(cfg.CertificatesResolvers) == 0 {
		return
	}
	certsDir := filepath.Clean(filepath.Join(d.BaseDir, "traefik", "certs"))
	certsPrefix := certsDir + string(filepath.Separator)
	checkedEnv := false

	for _, name := range slices.Sorted(maps.Keys(cfg.CertificatesResolvers)) {
		acme := cfg.CertificatesResolvers[name].ACME
		if acme == nil {
			continue
		}
		storage := filepath.Clean(strings.TrimSpace(acme.Storage))
		if acme.Storage == "" || !strings.HasPrefix(storage, certsPrefix) {
			*fails = append(*fails, fmt.Sprintf("ACME resolver %q storage %q must be inside %s (ReadWritePaths of sublet-traefik.service)", name, acme.Storage, certsDir))
		} else {
			d.checkACMEStorageFile(name, storage, fails, warns, notes)
		}
		if acme.DNSChallenge != nil && !checkedEnv {
			checkedEnv = true
			d.checkTraefikEnvFile(fails, notes)
		}
	}
}

func (d *Doctor) checkACMEStorageFile(resolverName, storagePath string, fails, warns, notes *[]string) {
	fi, err := d.Stat(storagePath)
	if err != nil {
		if errors.Is(err, os.ErrPermission) && d.CurrentUID() != 0 {
			*notes = append(*notes, fmt.Sprintf("%s unavailable (requires root)", storagePath))
			return
		}
		*fails = append(*fails, fmt.Sprintf("ACME resolver %q storage %s unavailable: %v", resolverName, storagePath, err))
		return
	}
	if fi.Mode().Perm() != 0o600 {
		*fails = append(*fails, fmt.Sprintf("ACME storage %s has mode %04o (Traefik requires 0600)", storagePath, fi.Mode().Perm()))
	}
	if wantUID, err := d.LookupUID("sublet-ingress"); err == nil {
		if uid, _, ok := d.FileOwner(fi); ok && uid != wantUID {
			*fails = append(*fails, fmt.Sprintf("ACME storage %s is owned by UID %d (must be owned by sublet-ingress UID %d)", storagePath, uid, wantUID))
		}
	}
	raw, err := d.ReadFile(storagePath)
	if err != nil {
		if errors.Is(err, os.ErrPermission) && d.CurrentUID() != 0 {
			*notes = append(*notes, fmt.Sprintf("%s contents unavailable (requires root)", storagePath))
			return
		}
		*warns = append(*warns, fmt.Sprintf("cannot read ACME storage %s: %v", storagePath, err))
		return
	}
	d.checkACMECertExpiry(storagePath, raw, fails, warns)
}

func (d *Doctor) checkACMECertExpiry(storagePath string, raw []byte, fails, warns *[]string) {
	if len(strings.TrimSpace(string(raw))) == 0 {
		return
	}
	var store map[string]struct {
		Certificates []struct {
			Domain struct {
				Main string `json:"main"`
			} `json:"domain"`
			Certificate string `json:"certificate"`
		} `json:"Certificates"`
	}
	if err := json.Unmarshal(raw, &store); err != nil {
		*warns = append(*warns, fmt.Sprintf("cannot parse ACME storage %s: %v", storagePath, err))
		return
	}
	now := d.Now()
	for _, resolver := range slices.Sorted(maps.Keys(store)) {
		for _, entry := range store[resolver].Certificates {
			if entry.Certificate == "" {
				continue
			}
			pemBytes, err := base64.StdEncoding.DecodeString(entry.Certificate)
			if err != nil {
				continue
			}
			cert := parseFirstPEMCert(pemBytes)
			if cert == nil {
				continue
			}
			label := cmp.Or(entry.Domain.Main, storagePath)
			if now.After(cert.NotAfter) {
				*fails = append(*fails, fmt.Sprintf("ACME certificate %s (%s) expired on %s", label, storagePath, cert.NotAfter.UTC().Format(time.RFC3339)))
			} else if cert.NotAfter.Sub(now) < certWarnWindow {
				*warns = append(*warns, fmt.Sprintf("ACME certificate %s (%s) expires within 14d (%s)", label, storagePath, cert.NotAfter.UTC().Format(time.RFC3339)))
			}
		}
	}
}

func (d *Doctor) checkTraefikEnvFile(fails, notes *[]string) {
	const envPath = "/etc/sublet/traefik.env"
	fi, err := d.Stat(envPath)
	if err != nil {
		if errors.Is(err, os.ErrPermission) && d.CurrentUID() != 0 {
			*notes = append(*notes, fmt.Sprintf("%s unavailable (requires root)", envPath))
			return
		}
		*fails = append(*fails, fmt.Sprintf("DNS-01 challenge configured but %s is missing or unreadable: %v", envPath, err))
		return
	}
	if fi.Mode().Perm() != 0o600 {
		*fails = append(*fails, fmt.Sprintf("%s has mode %04o (must be 0600 root:root)", envPath, fi.Mode().Perm()))
	}
	if uid, gid, ok := d.FileOwner(fi); ok && (uid != 0 || gid != 0) {
		*fails = append(*fails, fmt.Sprintf("%s is owned by %d:%d (must be 0:0 root:root)", envPath, uid, gid))
	}
}

func (d *Doctor) checkTLSCertExpiry(fails, warns *[]string) {
	certsDir := filepath.Join(d.BaseDir, "traefik", "certs")
	entries, err := d.ReadDir(certsDir)
	if err != nil {
		return
	}
	now := d.Now()
	for _, ent := range entries {
		if ent.IsDir() {
			continue
		}
		name := ent.Name()
		if !strings.HasSuffix(name, ".crt") && !strings.HasSuffix(name, ".pem") {
			continue
		}
		p := filepath.Join(certsDir, name)
		raw, err := d.ReadFile(p)
		if err != nil {
			continue
		}
		cert := parseFirstPEMCert(raw)
		if cert == nil {
			continue
		}
		if now.After(cert.NotAfter) {
			*fails = append(*fails, fmt.Sprintf("TLS certificate %s expired on %s", p, cert.NotAfter.UTC().Format(time.RFC3339)))
		} else if cert.NotAfter.Sub(now) < certWarnWindow {
			*warns = append(*warns, fmt.Sprintf("TLS certificate %s expires within 14d (%s)", p, cert.NotAfter.UTC().Format(time.RFC3339)))
		}
	}
}

func parseFirstPEMCert(raw []byte) *x509.Certificate {
	rest := raw
	for len(rest) > 0 {
		var blk *pem.Block
		blk, rest = pem.Decode(rest)
		if blk == nil {
			return nil
		}
		if blk.Type != "CERTIFICATE" {
			continue
		}
		if cert, err := x509.ParseCertificate(blk.Bytes); err == nil {
			return cert
		}
	}
	return nil
}

func (d *Doctor) checkEgressGroupDrift(warns *[]string) {
	cfgPath := cmp.Or(d.EgressConfigPath, egress.DefaultConfigPath)
	if _, err := d.Stat(cfgPath); err != nil {
		return
	}
	egGroup := cmp.Or(d.EgressGroup, "sublet-egress")
	groups, err := d.UserGroups(d.RuntimeUser)
	if err != nil {
		return
	}
	if !slices.Contains(groups, egGroup) {
		*warns = append(*warns, fmt.Sprintf("%s is not in group %s (cannot read %s)", d.RuntimeUser, egGroup, cfgPath))
	}
}

func (d *Doctor) checkAllocSubIDDrift(fails *[]string) {
	allocPath := filepath.Join(d.BaseDir, "apps", ".alloc.state")
	raw, err := d.ReadFile(allocPath)
	if errors.Is(err, os.ErrNotExist) {
		entries, listErr := d.ReadDir(filepath.Dir(allocPath))
		if listErr == nil && slices.ContainsFunc(entries, func(entry os.DirEntry) bool {
			return entry.IsDir() && validate.AppName(entry.Name()) == nil
		}) {
			*fails = append(*fails, "missing "+allocPath+" with existing app directories")
		}
		return
	}
	if err != nil {
		if !errors.Is(err, os.ErrPermission) || d.CurrentUID() == 0 {
			*fails = append(*fails, fmt.Sprintf("cannot read %s: %v", allocPath, err))
		}
		return
	}
	var st struct {
		SubUIDStart int `toml:"subuid_start"`
		SubGIDStart int `toml:"subgid_start"`
	}
	if err := toml.Unmarshal(raw, &st); err != nil || st.SubUIDStart <= 0 || st.SubGIDStart <= 0 {
		*fails = append(*fails, fmt.Sprintf("invalid %s: positive subuid_start and subgid_start are required", allocPath))
		return
	}
	uidRaw, err1 := d.ReadFile(subid.DefaultSubUIDPath)
	gidRaw, err2 := d.ReadFile(subid.DefaultSubGIDPath)
	if err1 != nil || err2 != nil {
		return
	}
	ur, uok := subid.FindSingle(string(uidRaw), d.RuntimeUser)
	gr, gok := subid.FindSingle(string(gidRaw), d.RuntimeUser)
	if uok && gok && (ur.Start != st.SubUIDStart || gr.Start != st.SubGIDStart) {
		*fails = append(*fails, fmt.Sprintf(
			"/etc/subuid or /etc/subgid start offset drifted for %s (recorded %d:%d in .alloc.state, current %d:%d)",
			d.RuntimeUser, st.SubUIDStart, st.SubGIDStart, ur.Start, gr.Start,
		))
	}
}

func (d *Doctor) checkStoragePOSIXACL() CheckResult {
	home := d.HomeDirOf(d.RuntimeUser)
	paths := []string{
		home,
		filepath.Join(home, ".local", "share", "containers", "storage"),
	}
	var flagged, unreadable []string
	for _, p := range paths {
		hasACL, err := d.HasDefaultACL(p)
		if err != nil {
			unreadable = append(unreadable, fmt.Sprintf("%s (%v)", p, err))
			continue
		}
		if hasACL {
			flagged = append(flagged, p)
		}
	}
	if len(flagged) > 0 {
		return CheckResult{
			Name:    "runtime-storage-acl",
			Status:  StatusFail,
			Message: fmt.Sprintf("POSIX default ACL detected on %s (causes fuse-overlayfs mkdir EINVAL inside rootless user namespaces)", strings.Join(flagged, ", ")),
			Hint:    fmt.Sprintf("strip inherited default ACLs with `sudo setfacl -b -R %s`", home),
		}
	}
	if len(unreadable) > 0 {
		return CheckResult{
			Name:    "runtime-storage-acl",
			Status:  StatusFail,
			Message: "cannot inspect POSIX default ACLs on " + strings.Join(unreadable, ", "),
			Hint:    "run `sudo sublet doctor` to verify runtime storage paths have no inherited default ACLs",
		}
	}
	return CheckResult{
		Name:    "runtime-storage-acl",
		Status:  StatusOK,
		Message: "no POSIX default ACLs on runtime storage paths",
	}
}
