package tlsconfig

import (
	"cmp"
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/benalbrecht/sublet/internal/atomicfile"
	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/flock"
	"github.com/benalbrecht/sublet/internal/traefik"
)

var tlsTmpSeq atomic.Uint64

// WildcardOptions configures Manager.ApplyWildcard.
type WildcardOptions struct {
	CertPEM      []byte
	KeyPEM       []byte
	RedirectHTTP bool
	DryRun       bool
}

// DisableOptions configures Manager.ApplyDisable.
type DisableOptions struct {
	DryRun bool
}

// ApplyResult summarizes a completed (or dry-run) TLS mutation.
type ApplyResult struct {
	Mode        string
	PatchedYAML string
	StoragePath string
	CertSubject string
	CertSANs    []string
	CertExpiry  time.Time
	Notes       []string
}

// Manager performs safe, transactional mutations and read-only status inspection of
// Traefik's static config, env file, certs directory, and managed _internal/tls.yml.
type Manager struct {
	ConfigPath      string
	EnvPath         string
	CertsDir        string
	InternalTLSPath string
	TraefikAPIURL   string
	ServiceName     string
	IngressUser     string
	Runner          backend.Runner
	HTTPClient      *http.Client
	LookupUser      func(name string) (uid, gid int, err error)
	Chown           func(path string, uid, gid int) error
	Now             func() time.Time
	HealthTimeout   time.Duration
	PollInterval    time.Duration
}

func (m *Manager) configPath() string      { return cmp.Or(m.ConfigPath, DefaultConfigPath) }
func (m *Manager) envPath() string         { return cmp.Or(m.EnvPath, DefaultEnvPath) }
func (m *Manager) certsDir() string        { return cmp.Or(m.CertsDir, DefaultCertsDir) }
func (m *Manager) internalTLSPath() string { return cmp.Or(m.InternalTLSPath, DefaultInternalTLSPath) }
func (m *Manager) apiURL() string          { return cmp.Or(m.TraefikAPIURL, traefik.DefaultAPIURL) }
func (m *Manager) serviceName() string     { return cmp.Or(m.ServiceName, TraefikServiceName) }
func (m *Manager) ingressUser() string     { return cmp.Or(m.IngressUser, "sublet-ingress") }

func (m *Manager) now() time.Time {
	if m.Now != nil {
		return m.Now()
	}
	return time.Now()
}

func (m *Manager) lookupUser(name string) (int, int, error) {
	if m.LookupUser != nil {
		return m.LookupUser(name)
	}
	u, err := user.Lookup(name)
	if err != nil {
		return 0, 0, fmt.Errorf("lookup user %q: %w", name, err)
	}
	uid, err := strconv.Atoi(u.Uid)
	if err != nil {
		return 0, 0, fmt.Errorf("parse uid for %q: %w", name, err)
	}
	gid, err := strconv.Atoi(u.Gid)
	if err != nil {
		return 0, 0, fmt.Errorf("parse gid for %q: %w", name, err)
	}
	return uid, gid, nil
}

func (m *Manager) fchown(f *os.File, logicalPath string, uid, gid int) error {
	if m.Chown != nil {
		return m.Chown(logicalPath, uid, gid)
	}
	return f.Chown(uid, gid)
}

func (m *Manager) httpClient() *http.Client {
	if m.HTTPClient != nil {
		return m.HTTPClient
	}
	return &http.Client{Timeout: 2 * time.Second}
}

type fileSnapshot struct {
	path     string
	mode     os.FileMode
	uid      int
	gid      int
	existed  bool
	data     []byte
	modified bool
}

type configSnapshot struct {
	configBytes []byte
	files       []*fileSnapshot
}

func (m *Manager) snapshotFile(path string, mode os.FileMode, uid, gid int) (*fileSnapshot, error) {
	fs := &fileSnapshot{path: path, mode: mode, uid: uid, gid: gid}
	root, rel, err := m.openAnchoredRoot(path, false)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fs, nil
		}
		return nil, err
	}
	defer func() { _ = root.Close() }()

	fi, err := root.Lstat(rel)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fs, nil
		}
		return nil, fmt.Errorf("lstat %s: %w", path, err)
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("refusing to read non-regular file %s (mode %s)", path, fi.Mode())
	}
	f, err := root.OpenFile(rel, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	defer func() { _ = f.Close() }()

	raw, err := io.ReadAll(f)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	fs.existed = true
	fs.data = raw
	return fs, nil
}

func (m *Manager) acquireLock(ctx context.Context) (func(), error) {
	dir := filepath.Dir(m.configPath())
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, fmt.Errorf("mkdir %s: %w", dir, err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", dir, err)
	}
	h, err := flock.AcquireExclusive(ctx, root, ".tls.lock")
	if err != nil {
		_ = root.Close()
		return nil, fmt.Errorf("lock %s/.tls.lock: %w", dir, err)
	}
	return func() {
		_ = h.Unlock()
		_ = root.Close()
	}, nil
}

// ApplyACME configures Let's Encrypt / custom ACME TLS on Traefik.
func (m *Manager) ApplyACME(ctx context.Context, opts ACMEOptions) (ApplyResult, error) {
	if opts.StoragePath == "" {
		name := ACMEProdStorage
		if opts.Staging {
			name = ACMEStagingStorage
		}
		opts.StoragePath = filepath.Join(m.certsDir(), name)
	}
	if err := ValidateACMEOptions(opts); err != nil {
		return ApplyResult{}, err
	}
	if err := m.validateStoragePath(opts.StoragePath); err != nil {
		return ApplyResult{}, err
	}
	var envNormalized []byte
	if opts.EnvData != nil {
		var err error
		envNormalized, err = ParseEnvFile(opts.EnvData)
		if err != nil {
			return ApplyResult{}, err
		}
	}

	if !opts.DryRun {
		unlock, err := m.acquireLock(ctx)
		if err != nil {
			return ApplyResult{}, err
		}
		defer unlock()
	}

	cfgSnap, err := m.snapshotFile(m.configPath(), 0o644, 0, 0)
	if err != nil {
		return ApplyResult{}, err
	}
	if !cfgSnap.existed {
		return ApplyResult{}, fmt.Errorf("read %s: %w", m.configPath(), os.ErrNotExist)
	}
	cfgRaw := cfgSnap.data
	patched, err := PatchACME(cfgRaw, opts)
	if err != nil {
		return ApplyResult{}, err
	}

	res := ApplyResult{
		Mode:        "acme",
		PatchedYAML: string(patched),
		StoragePath: opts.StoragePath,
	}
	if opts.DryRun {
		return res, nil
	}

	ingressUID, ingressGID, err := m.lookupUser(m.ingressUser())
	if err != nil {
		return ApplyResult{}, err
	}

	internalSnap, err := m.snapshotFile(m.internalTLSPath(), 0o640, 0, ingressGID)
	if err != nil {
		return ApplyResult{}, err
	}
	envSnap, err := m.snapshotFile(m.envPath(), 0o600, 0, 0)
	if err != nil {
		return ApplyResult{}, err
	}
	snap := configSnapshot{configBytes: cfgRaw, files: []*fileSnapshot{internalSnap, envSnap}}

	if err := m.ensureACMEStorage(opts.StoragePath, ingressUID, ingressGID); err != nil {
		return ApplyResult{}, err
	}
	if envNormalized != nil {
		if err := m.writeFileAtomic(m.envPath(), envNormalized, 0o600, 0, 0); err != nil {
			return ApplyResult{}, fmt.Errorf("write %s: %w", m.envPath(), err)
		}
		envSnap.modified = true
	} else if normalizeChallenge(opts.Challenge) == "dns" && !envSnap.existed {
		res.Notes = append(res.Notes, fmt.Sprintf("DNS-01 provider credentials not yet configured: create %s (0600 root:root) or pass --env-file", m.envPath()))
	}

	if err := m.maybeRemoveManagedInternal(internalSnap, &res.Notes); err != nil {
		_ = m.rollback(ctx, snap)
		return ApplyResult{}, err
	}
	if err := m.writeAndRestartWithRollback(ctx, patched, snap); err != nil {
		return ApplyResult{}, err
	}
	return res, nil
}

// ApplyWildcard validates and installs a wildcard PEM cert/key pair and switches Traefik to wildcard mode.
func (m *Manager) ApplyWildcard(ctx context.Context, opts WildcardOptions) (ApplyResult, error) {
	leaf, err := ValidateKeyPair(opts.CertPEM, opts.KeyPEM, m.now())
	if err != nil {
		return ApplyResult{}, err
	}
	if !opts.DryRun {
		unlock, err := m.acquireLock(ctx)
		if err != nil {
			return ApplyResult{}, err
		}
		defer unlock()
	}

	cfgSnap, err := m.snapshotFile(m.configPath(), 0o644, 0, 0)
	if err != nil {
		return ApplyResult{}, err
	}
	if !cfgSnap.existed {
		return ApplyResult{}, fmt.Errorf("read %s: %w", m.configPath(), os.ErrNotExist)
	}
	cfgRaw := cfgSnap.data
	patched, err := PatchWildcard(cfgRaw, opts.RedirectHTTP)
	if err != nil {
		return ApplyResult{}, err
	}

	res := ApplyResult{
		Mode:        "wildcard",
		PatchedYAML: string(patched),
		CertSubject: certPrimaryName(leaf),
		CertSANs:    leaf.DNSNames,
		CertExpiry:  leaf.NotAfter.UTC(),
	}
	if opts.DryRun {
		return res, nil
	}

	ingressUID, ingressGID, err := m.lookupUser(m.ingressUser())
	if err != nil {
		return ApplyResult{}, err
	}
	internalSnap, err := m.snapshotFile(m.internalTLSPath(), 0o640, 0, ingressGID)
	if err != nil {
		return ApplyResult{}, err
	}
	if internalSnap.existed && !IsManagedInternalTLS(internalSnap.data) {
		return ApplyResult{}, fmt.Errorf("refusing to overwrite operator-managed %s (missing %q header); remove or migrate it manually first", m.internalTLSPath(), ManagedHeader)
	}

	certPath := filepath.Join(m.certsDir(), WildcardCertFile)
	keyPath := filepath.Join(m.certsDir(), WildcardKeyFile)
	certSnap, err := m.snapshotFile(certPath, 0o644, ingressUID, ingressGID)
	if err != nil {
		return ApplyResult{}, err
	}
	keySnap, err := m.snapshotFile(keyPath, 0o600, ingressUID, ingressGID)
	if err != nil {
		return ApplyResult{}, err
	}
	snap := configSnapshot{configBytes: cfgRaw, files: []*fileSnapshot{certSnap, keySnap, internalSnap}}

	if err := m.writeFileAtomic(certPath, opts.CertPEM, 0o644, ingressUID, ingressGID); err != nil {
		return ApplyResult{}, fmt.Errorf("install wildcard cert %s: %w", certPath, err)
	}
	certSnap.modified = true
	if err := m.writeFileAtomic(keyPath, opts.KeyPEM, 0o600, ingressUID, ingressGID); err != nil {
		_ = m.rollback(ctx, snap)
		return ApplyResult{}, fmt.Errorf("install wildcard key %s: %w", keyPath, err)
	}
	keySnap.modified = true

	internalYAML := RenderInternalTLSYAML(certPath, keyPath)
	if err := m.writeFileAtomic(m.internalTLSPath(), internalYAML, 0o640, 0, ingressGID); err != nil {
		_ = m.rollback(ctx, snap)
		return ApplyResult{}, fmt.Errorf("write %s: %w", m.internalTLSPath(), err)
	}
	internalSnap.modified = true

	if err := m.writeAndRestartWithRollback(ctx, patched, snap); err != nil {
		return ApplyResult{}, err
	}
	return res, nil
}

// ApplyDisable strips ACME config and HTTP->HTTPS redirect and removes managed _internal/tls.yml,
// leaving acme*.json and traefik.env untouched on disk.
func (m *Manager) ApplyDisable(ctx context.Context, opts DisableOptions) (ApplyResult, error) {
	if !opts.DryRun {
		unlock, err := m.acquireLock(ctx)
		if err != nil {
			return ApplyResult{}, err
		}
		defer unlock()
	}

	cfgSnap, err := m.snapshotFile(m.configPath(), 0o644, 0, 0)
	if err != nil {
		return ApplyResult{}, err
	}
	if !cfgSnap.existed {
		return ApplyResult{}, fmt.Errorf("read %s: %w", m.configPath(), os.ErrNotExist)
	}
	cfgRaw := cfgSnap.data
	patched, err := PatchDisable(cfgRaw)
	if err != nil {
		return ApplyResult{}, err
	}

	res := ApplyResult{
		Mode:        "self-signed",
		PatchedYAML: string(patched),
	}
	if opts.DryRun {
		return res, nil
	}

	_, ingressGID, err := m.lookupUser(m.ingressUser())
	if err != nil {
		return ApplyResult{}, err
	}
	internalSnap, err := m.snapshotFile(m.internalTLSPath(), 0o640, 0, ingressGID)
	if err != nil {
		return ApplyResult{}, err
	}
	snap := configSnapshot{configBytes: cfgRaw, files: []*fileSnapshot{internalSnap}}

	if err := m.maybeRemoveManagedInternal(internalSnap, &res.Notes); err != nil {
		return ApplyResult{}, err
	}
	if err := m.writeAndRestartWithRollback(ctx, patched, snap); err != nil {
		return ApplyResult{}, err
	}
	return res, nil
}

func (m *Manager) maybeRemoveManagedInternal(internalSnap *fileSnapshot, notes *[]string) error {
	if !internalSnap.existed {
		return nil
	}
	if IsManagedInternalTLS(internalSnap.data) {
		if err := m.removeFileInRoot(m.internalTLSPath()); err != nil {
			return fmt.Errorf("remove managed %s: %w", m.internalTLSPath(), err)
		}
		internalSnap.modified = true
		return nil
	}
	*notes = append(*notes, fmt.Sprintf("left operator-managed %s intact (missing %q header)", m.internalTLSPath(), ManagedHeader))
	return nil
}

func (m *Manager) validateStoragePath(storagePath string) error {
	certsDir := filepath.Clean(m.certsDir())
	clean := filepath.Clean(strings.TrimSpace(storagePath))
	if filepath.Dir(clean) != certsDir {
		return fmt.Errorf("ACME storage %q must be directly inside %s", storagePath, certsDir)
	}
	return nil
}

func (m *Manager) writeAndRestartWithRollback(ctx context.Context, patched []byte, snap configSnapshot) error {
	if err := m.writeFileAtomic(m.configPath(), patched, 0o644, 0, 0); err != nil {
		_ = m.rollback(ctx, snap)
		return fmt.Errorf("write %s: %w", m.configPath(), err)
	}
	if err := m.restartAndVerify(ctx); err != nil {
		rbErr := m.rollback(ctx, snap)
		if rbErr != nil {
			return fmt.Errorf("%w (rollback failed: %w)", err, rbErr)
		}
		return fmt.Errorf("%w (rolled back %s)", err, m.configPath())
	}
	return nil
}

func (m *Manager) rollback(ctx context.Context, snap configSnapshot) error {
	var errs []error
	if err := m.writeFileAtomic(m.configPath(), snap.configBytes, 0o644, 0, 0); err != nil {
		errs = append(errs, fmt.Errorf("restore %s: %w", m.configPath(), err))
	}
	for _, fs := range snap.files {
		if !fs.modified {
			continue
		}
		if fs.existed {
			if err := m.writeFileAtomic(fs.path, fs.data, fs.mode, fs.uid, fs.gid); err != nil {
				errs = append(errs, fmt.Errorf("restore %s: %w", fs.path, err))
			}
		} else if err := m.removeFileInRoot(fs.path); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, fmt.Errorf("remove %s: %w", fs.path, err))
		}
	}
	if m.Runner != nil {
		// Detach cancellation with a bounded timeout so Ctrl-C during health verification
		// cannot abort the rollback restart and leave Traefik running a stale config.
		rbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		if _, err := m.Runner.Run(rbCtx, backend.Cmd{Name: "systemctl", Args: []string{"restart", m.serviceName()}}); err != nil {
			errs = append(errs, fmt.Errorf("restart %s after rollback: %w", m.serviceName(), err))
		}
	}
	return errors.Join(errs...)
}

func (m *Manager) restartAndVerify(ctx context.Context) error {
	if m.Runner == nil {
		return errors.New("systemd runner not configured")
	}
	if _, err := m.Runner.Run(ctx, backend.Cmd{Name: "systemctl", Args: []string{"restart", m.serviceName()}}); err != nil {
		return fmt.Errorf("restart %s: %w", m.serviceName(), err)
	}

	timeout := cmp.Or(m.HealthTimeout, 10*time.Second)
	poll := cmp.Or(m.PollInterval, 100*time.Millisecond)
	deadline := time.Now().Add(timeout)

	var lastErr error
	for {
		if err := m.checkServiceActive(ctx); err != nil {
			lastErr = err
		} else if err := m.checkLoopbackAPI(ctx); err != nil {
			lastErr = err
		} else {
			return nil
		}
		if !time.Now().Before(deadline) {
			return fmt.Errorf("%s failed health check after restart: %w", m.serviceName(), lastErr)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(poll):
		}
	}
}

func (m *Manager) checkServiceActive(ctx context.Context) error {
	res, err := m.Runner.Run(ctx, backend.Cmd{Name: "systemctl", Args: []string{"is-active", m.serviceName()}})
	if err != nil || strings.TrimSpace(res.Stdout) != "active" {
		return fmt.Errorf("systemctl is-active %s returned %q (%w)", m.serviceName(), strings.TrimSpace(res.Stdout), err)
	}
	return nil
}

func (m *Manager) checkLoopbackAPI(ctx context.Context) error {
	api := strings.TrimSpace(m.apiURL())
	if api == "" || strings.EqualFold(api, "off") {
		return nil
	}
	endpoint := strings.TrimRight(api, "/") + "/api/http/routers/app-_sublet-health@file"
	reqCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, endpoint, nil) // #nosec G704 -- loopback Traefik API URL
	if err != nil {
		return fmt.Errorf("build traefik API probe request: %w", err)
	}
	resp, err := m.httpClient().Do(req) // #nosec G704 -- loopback Traefik API URL
	if err != nil {
		return fmt.Errorf("traefik loopback API unreachable at %s: %w", api, err)
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		return nil
	}
	if resp.StatusCode == http.StatusNotFound && strings.Contains(strings.ToLower(string(body)), "router not found") {
		return nil
	}
	return fmt.Errorf("traefik loopback API not ready (HTTP %d)", resp.StatusCode)
}

// openAnchoredRoot anchors filesystem confinement at a trusted root-owned directory
// (e.g. /var/lib/sublet/traefik above runtime-owned apps.d and ingress-owned certs, or
// /etc/sublet) and verifies that no intermediate directory component is a symlink.
func (m *Manager) openAnchoredRoot(path string, createDirs bool) (*os.Root, string, error) {
	cleanPath := filepath.Clean(path)
	traefikAnchor := filepath.Dir(filepath.Clean(m.certsDir()))
	anchor := filepath.Dir(cleanPath)
	rel := filepath.Base(cleanPath)
	if r, err := filepath.Rel(traefikAnchor, cleanPath); err == nil && r != "." && !strings.HasPrefix(r, ".."+string(filepath.Separator)) && r != ".." {
		anchor = traefikAnchor
		rel = r
	}
	if createDirs {
		if err := os.MkdirAll(anchor, 0o750); err != nil {
			return nil, "", fmt.Errorf("mkdir %s: %w", anchor, err)
		}
	}
	root, err := os.OpenRoot(anchor)
	if err != nil {
		return nil, "", fmt.Errorf("open root %s: %w", anchor, err)
	}

	dirRel := filepath.Dir(rel)
	if dirRel != "." && dirRel != "" {
		if err := ensureNoSymlinkDirs(root, dirRel, createDirs); err != nil {
			_ = root.Close()
			return nil, "", err
		}
	}
	return root, rel, nil
}

func ensureNoSymlinkDirs(root *os.Root, dirRel string, createDirs bool) error {
	parts := strings.Split(filepath.ToSlash(dirRel), "/")
	prefix := ""
	for _, part := range parts {
		if part == "" || part == "." {
			continue
		}
		if prefix == "" {
			prefix = part
		} else {
			prefix = filepath.Join(prefix, part)
		}
		fi, err := root.Lstat(prefix)
		if err == nil {
			if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
				return fmt.Errorf("refusing to traverse non-directory or symlink %q under %s", prefix, root.Name())
			}
			continue
		}
		if errors.Is(err, os.ErrNotExist) {
			if !createDirs {
				return err
			}
			if mkErr := root.Mkdir(prefix, 0o755); mkErr != nil { // #nosec G301 -- intermediate dirs like apps.d/_internal must be traversable by sublet-ingress; files inside carry 0600/0640 permissions
				return fmt.Errorf("mkdir %q under %s: %w", prefix, root.Name(), mkErr)
			}
			continue
		}
		return fmt.Errorf("lstat %q under %s: %w", prefix, root.Name(), err)
	}
	return nil
}

func (m *Manager) ensureACMEStorage(storagePath string, uid, gid int) error {
	root, rel, err := m.openAnchoredRoot(storagePath, true)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()

	if fi, lerr := root.Lstat(rel); lerr == nil {
		if !fi.Mode().IsRegular() {
			return fmt.Errorf("refusing to touch non-regular ACME storage %s (mode %s)", storagePath, fi.Mode())
		}
	} else if !errors.Is(lerr, os.ErrNotExist) {
		return fmt.Errorf("lstat %s: %w", storagePath, lerr)
	}

	f, err := root.OpenFile(rel, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return fmt.Errorf("open %s: %w", storagePath, err)
	}
	defer func() { _ = f.Close() }()

	if fi, serr := f.Stat(); serr != nil || !fi.Mode().IsRegular() {
		return fmt.Errorf("ACME storage %s is not a regular file", storagePath)
	}
	if err := f.Chmod(0o600); err != nil {
		return fmt.Errorf("chmod 0600 %s: %w", storagePath, err)
	}
	if err := m.fchown(f, storagePath, uid, gid); err != nil {
		return fmt.Errorf("chown %s: %w", storagePath, err)
	}
	if err := f.Sync(); err != nil {
		return fmt.Errorf("sync %s: %w", storagePath, err)
	}
	return atomicfile.SyncDir(root, filepath.Dir(rel))
}

// writeFileAtomic atomically writes data to path inside an anchored *os.Root, rejecting
// symlinks at any traversed component or target and applying chmod and fchown on the open
// temporary file descriptor BEFORE renaming.
func (m *Manager) writeFileAtomic(path string, data []byte, mode os.FileMode, uid, gid int) error {
	root, rel, err := m.openAnchoredRoot(path, true)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()

	if fi, lerr := root.Lstat(rel); lerr == nil {
		if !fi.Mode().IsRegular() {
			return fmt.Errorf("refusing to overwrite non-regular file %s (mode %s)", path, fi.Mode())
		}
	} else if !errors.Is(lerr, os.ErrNotExist) {
		return fmt.Errorf("lstat %s: %w", path, lerr)
	}

	dirRel := filepath.Dir(rel)
	tmpName := fmt.Sprintf(".%s.tmp.%d.%d", filepath.Base(rel), os.Getpid(), tlsTmpSeq.Add(1))
	tmpRel := tmpName
	if dirRel != "." && dirRel != "" {
		tmpRel = filepath.Join(dirRel, tmpName)
	}
	f, err := root.OpenFile(tmpRel, os.O_CREATE|os.O_WRONLY|os.O_EXCL, mode)
	if err != nil {
		return fmt.Errorf("create temp %q: %w", tmpRel, err)
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = root.Remove(tmpRel)
		}
	}()

	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return fmt.Errorf("write temp %q: %w", tmpRel, err)
	}
	if err := f.Chmod(mode); err != nil {
		_ = f.Close()
		return fmt.Errorf("chmod temp %q: %w", tmpRel, err)
	}
	if err := m.fchown(f, path, uid, gid); err != nil {
		_ = f.Close()
		return fmt.Errorf("chown temp %q: %w", tmpRel, err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("sync temp %q: %w", tmpRel, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close temp %q: %w", tmpRel, err)
	}
	if err := root.Rename(tmpRel, rel); err != nil {
		return fmt.Errorf("rename %q -> %q: %w", tmpRel, rel, err)
	}
	cleanup = false
	return atomicfile.SyncDir(root, dirRel)
}

func (m *Manager) removeFileInRoot(path string) error {
	root, rel, err := m.openAnchoredRoot(path, false)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	defer func() { _ = root.Close() }()

	if fi, lerr := root.Lstat(rel); lerr == nil {
		if !fi.Mode().IsRegular() {
			return fmt.Errorf("refusing to remove non-regular file %s (mode %s)", path, fi.Mode())
		}
	} else if errors.Is(lerr, os.ErrNotExist) {
		return nil
	} else {
		return fmt.Errorf("lstat %s: %w", path, lerr)
	}
	if err := root.Remove(rel); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return atomicfile.SyncDir(root, filepath.Dir(rel))
}

func certPrimaryName(cert *x509.Certificate) string {
	if cert == nil {
		return ""
	}
	if len(cert.DNSNames) > 0 {
		return cert.DNSNames[0]
	}
	return cert.Subject.CommonName
}
