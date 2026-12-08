package validate

import (
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

var (
	appNameRe     = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
	serviceNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,47}$`)
	volumeNameRe  = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)
	envKeyRe      = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)
	domainLabelRe = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)
	releaseIDRe   = regexp.MustCompile(`^[0-9]{1,12}$`)
	sha256HexRe   = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// AppName validates an app identifier used in filenames, Quadlet unit names, and paths.
func AppName(s string) error {
	if !appNameRe.MatchString(s) {
		return fmt.Errorf("invalid app name %q: must match %s", s, appNameRe.String())
	}
	return nil
}

// ReleaseID validates a numeric release snapshot directory name under apps/<app>/releases/.
func ReleaseID(s string) error {
	if !releaseIDRe.MatchString(s) {
		return fmt.Errorf("invalid release id %q: must match %s", s, releaseIDRe.String())
	}
	return nil
}

// ServiceName validates a worker, addon, or cron identifier.
func ServiceName(s string) error {
	if !serviceNameRe.MatchString(s) {
		return fmt.Errorf("invalid service name %q: must match %s", s, serviceNameRe.String())
	}
	return nil
}

// VolumeName validates a host-side volume directory name under /var/lib/sublet/apps/<app>/volumes/.
func VolumeName(s string) error {
	if !volumeNameRe.MatchString(s) {
		return fmt.Errorf("invalid volume name %q: must match %s", s, volumeNameRe.String())
	}
	return nil
}

// EnvKey validates an environment variable or secret key name.
func EnvKey(s string) error {
	if !envKeyRe.MatchString(s) {
		return fmt.Errorf("invalid env/secret key %q: must match %s", s, envKeyRe.String())
	}
	return nil
}

// Domain validates a DNS hostname for Traefik routing (strictly lowercase ASCII labels).
func Domain(s string) error {
	if s == "" || len(s) > 253 {
		return fmt.Errorf("invalid domain %q: length must be 1..253", s)
	}
	if err := NoControlChars(s); err != nil {
		return fmt.Errorf("invalid domain %q: %w", s, err)
	}
	lower := strings.ToLower(s)
	if lower != s {
		return fmt.Errorf("invalid domain %q: must be lowercase", s)
	}
	if !strings.Contains(s, ".") {
		return fmt.Errorf("invalid domain %q: must contain at least one dot", s)
	}
	for label := range strings.SplitSeq(s, ".") {
		if !domainLabelRe.MatchString(label) {
			return fmt.Errorf("invalid domain %q: bad label %q", s, label)
		}
	}
	return nil
}

// NormalizeDomains returns a lowercased, trimmed, deduplicated, sorted copy of domains.
func NormalizeDomains(domains []string) []string {
	if len(domains) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(domains))
	out := make([]string, 0, len(domains))
	for _, raw := range domains {
		d := strings.ToLower(strings.TrimSpace(raw))
		if d == "" {
			continue
		}
		if _, dup := seen[d]; dup {
			continue
		}
		seen[d] = struct{}{}
		out = append(out, d)
	}
	slices.Sort(out)
	return out
}

// ContainerPath validates an absolute mount target inside a container.
func ContainerPath(s string) error {
	if s == "" || !strings.HasPrefix(s, "/") {
		return fmt.Errorf("invalid container path %q: must be absolute", s)
	}
	if err := NoControlChars(s); err != nil {
		return fmt.Errorf("invalid container path %q: %w", s, err)
	}
	if strings.Contains(s, ":") {
		return fmt.Errorf("invalid container path %q: must not contain ':'", s)
	}
	for seg := range strings.SplitSeq(s, "/") {
		if seg == ".." {
			return fmt.Errorf("invalid container path %q: must not contain '..'", s)
		}
	}
	if path.Clean(s) == "/" {
		return fmt.Errorf("invalid container path %q: cannot mount over '/'", s)
	}
	return nil
}

// MountFileTarget validates an absolute container file mount target for manifest `files`.
// It rejects Compose-style trailing :ro/:rw suffixes with an actionable hint, plus any
// commas, colons, whitespace, '=', quotes, control characters, '..' segments, or trailing '/'.
func MountFileTarget(s string) error {
	if err := NoControlChars(s); err != nil {
		return fmt.Errorf("invalid file mount target %q: %w", s, err)
	}
	if strings.HasSuffix(s, ":ro") {
		return fmt.Errorf("invalid file mount target %q: files are always read-only; omit :ro", s)
	}
	if strings.HasSuffix(s, ":rw") {
		return fmt.Errorf("invalid file mount target %q: files are always read-only; omit :rw (use a named volume for writable storage)", s)
	}
	if s == "" || !strings.HasPrefix(s, "/") {
		return fmt.Errorf("invalid file mount target %q: must be an absolute path", s)
	}
	if strings.HasSuffix(s, "/") {
		return fmt.Errorf("invalid file mount target %q: must be a file path, not a directory (trailing '/')", s)
	}
	if strings.ContainsAny(s, ",:=\"'") {
		return fmt.Errorf("invalid file mount target %q: must not contain ',', ':', '=', or quotes", s)
	}
	for _, r := range s {
		if unicode.IsSpace(r) {
			return fmt.Errorf("invalid file mount target %q: must not contain whitespace", s)
		}
	}
	for seg := range strings.SplitSeq(s, "/") {
		if seg == ".." {
			return fmt.Errorf("invalid file mount target %q: must not contain '..'", s)
		}
	}
	if path.Clean(s) == "/" {
		return fmt.Errorf("invalid file mount target %q: cannot mount over '/'", s)
	}
	return nil
}

// IsSHA256Hex reports whether s is a lowercase 64-character hexadecimal SHA-256 digest.
func IsSHA256Hex(s string) bool {
	return sha256HexRe.MatchString(s)
}

// RelativePath validates a safe relative file path inside an app repository (e.g. Dockerfile).
func RelativePath(s string) error {
	if err := NoControlChars(s); err != nil {
		return fmt.Errorf("invalid relative path %q: %w", s, err)
	}
	if s == "." || strings.Contains(s, `\`) || !fs.ValidPath(s) {
		return fmt.Errorf("invalid relative path %q: must be a clean relative POSIX path", s)
	}
	return nil
}

// NoControlChars rejects NUL bytes, CR/LF newlines, and ASCII control characters
// to prevent Quadlet INI and Traefik YAML injection.
func NoControlChars(s string) error {
	for i := range len(s) {
		b := s[i]
		if b < 0x20 || b == 0x7f {
			return fmt.Errorf("contains disallowed control character 0x%02x", b)
		}
	}
	return nil
}

// TruncateUTF8 truncates s to at most maxBytes without splitting a multi-byte UTF-8 rune.
func TruncateUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	// Walk backwards from maxBytes until we land on a valid rune start boundary.
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

var disallowedImageTransports = []string{
	"dir:",
	"oci:",
	"oci-archive:",
	"docker-archive:",
	"docker-daemon:",
	"containers-storage:",
	"ostree:",
	"sif:",
	"tarball:",
	"file:",
}

// ImageRef checks that an OCI image reference is safe and does not use a Podman/containers-image
// transport prefix (such as dir:, oci-archive:, containers-storage:, or scheme://).
func ImageRef(ref string) error {
	if ref == "" || strings.HasPrefix(ref, "-") || strings.ContainsAny(ref, " \t\\") || NoControlChars(ref) != nil {
		return fmt.Errorf("invalid image reference %q", ref)
	}
	lower := strings.ToLower(ref)
	if strings.Contains(lower, "://") {
		return fmt.Errorf("invalid image reference %q: URL/transport schemes are not allowed", ref)
	}
	for _, prefix := range disallowedImageTransports {
		if strings.HasPrefix(lower, prefix) {
			return fmt.Errorf("invalid image reference %q: Podman transport prefix %q is not allowed", ref, prefix)
		}
	}
	return nil
}

// ManifestImageRef validates an image reference declared in sublet.toml (build.image or addons.*.image).
// In addition to rejecting Podman transport prefixes, it forbids internal localhost/sublet-* build tags.
func ManifestImageRef(ref string) error {
	if err := ImageRef(ref); err != nil {
		return err
	}
	if strings.HasPrefix(strings.ToLower(ref), "localhost/sublet-") {
		return fmt.Errorf("invalid image reference %q: internal localhost/sublet-* build tags are not allowed in sublet.toml", ref)
	}
	return nil
}

// ImageRefForApp validates an image reference passed to deploy for app, forbidding Podman transport
// prefixes and cross-app localhost/sublet-* references.
func ImageRefForApp(ref, app string) error {
	if err := ImageRef(ref); err != nil {
		return err
	}
	lower := strings.ToLower(ref)
	if strings.HasPrefix(lower, "localhost/sublet-") {
		wantPrefix := "localhost/sublet-" + strings.ToLower(app) + ":"
		if !strings.HasPrefix(lower, wantPrefix) {
			return fmt.Errorf("invalid image reference %q: cross-app localhost/sublet-* reference is not allowed for app %q", ref, app)
		}
	}
	return nil
}
