package egress

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/benalbrecht/sublet/internal/atomicfile"
)

const (
	defaultDialTimeout    = 10 * time.Second
	defaultMaxTotalConns  = 1024
	defaultMaxConnsPerApp = 128
	initialAcceptBackoff  = 5 * time.Millisecond
	maxAcceptBackoff      = 1 * time.Second
)

// ErrDaemonNotRunning is returned by Reload when the daemon is not in the running state.
var ErrDaemonNotRunning = errors.New("egress daemon is not running")

type daemonState uint8

const (
	stateInit daemonState = iota
	stateStarting
	stateRunning
	stateStopping
	stateStopped
)

// policySnapshot is an immutable compiled lookup table swapped atomically on reload.
type policySnapshot struct {
	// digest is the canonical SHA-256 hex digest of the normalized Config.
	digest string
	// sniRoutes maps app -> lowercase SNI -> upstream target (host:port) and service name.
	sniRoutes map[string]map[string]routeTarget
	// tcpRoutes maps sockDir ("tcp-<svc>") -> app -> upstream target.
	tcpRoutes map[string]map[string]routeTarget
	// neededDirs maps preserved socket subdirectory ("sni" or "tcp-<svc>") -> socket filename.
	neededDirs map[string]string
}

type routeTarget struct {
	service string
	spec    TargetSpec
}

func compilePolicy(cfg *Config) *policySnapshot {
	snap := &policySnapshot{
		digest:     cfg.PolicyDigest(),
		sniRoutes:  make(map[string]map[string]routeTarget),
		tcpRoutes:  make(map[string]map[string]routeTarget),
		neededDirs: make(map[string]string),
	}
	if cfg == nil {
		return snap
	}
	for _, svc := range cfg.ResolvedServices() {
		dirName := svc.SocketDirName()
		snap.neededDirs[dirName] = svc.SocketFileName()
		rt := routeTarget{service: svc.Name, spec: svc.TargetSpec}
		if svc.IsTLS() {
			for _, app := range svc.AllowApps {
				m := snap.sniRoutes[app]
				if m == nil {
					m = make(map[string]routeTarget)
					snap.sniRoutes[app] = m
				}
				for _, sni := range svc.SNI {
					m[sni] = rt
				}
			}
		} else {
			m := snap.tcpRoutes[dirName]
			if m == nil {
				m = make(map[string]routeTarget)
				snap.tcpRoutes[dirName] = m
			}
			for _, app := range svc.AllowApps {
				m[app] = rt
			}
		}
	}
	return snap
}

func (s *policySnapshot) allowsSession(sess *activeSession) bool {
	if s == nil || sess.app == "" {
		return false
	}
	if sess.sockDir == SNISocketDirName {
		if sess.sni == "" {
			return false
		}
		rt, ok := s.sniRoutes[sess.app][sess.sni]
		return ok && rt.service == sess.service && rt.spec.Raw == sess.target
	}
	rt, ok := s.tcpRoutes[sess.sockDir][sess.app]
	return ok && rt.service == sess.service && rt.spec.Raw == sess.target
}

type activeListener struct {
	dirName  string
	fileName string
	ln       *net.UnixListener
}

type activeSession struct {
	sockDir  string
	app      string
	service  string
	sni      string
	target   string
	client   net.Conn
	upstream net.Conn
}

// Daemon runs the host-side sublet-egress UDS bridge with SO_PEERCRED and TLS SNI enforcement.
// Its lifecycle follows an explicit state machine (Init -> Starting -> Running -> Stopping -> Stopped)
// with serialized control transitions, preserved per-socket directory mounts, two-phase atomic reload,
// per-app/global connection budgets, and active-session revocation on reload.
type Daemon struct {
	ConfigPath     string
	SocketDir      string
	ResolveUID     func(uid uint32) (app string, ok bool)
	RefreshUID     func() error
	PeerUIDFunc    func(conn *net.UnixConn) (uint32, error)
	DialContext    func(ctx context.Context, network, addr string) (net.Conn, error)
	DialTimeout    time.Duration
	SNITimeout     time.Duration
	MaxTotalConns  int
	MaxConnsPerApp int
	NotifyFunc     func(state string) error
	Logger         *slog.Logger

	policy atomic.Pointer[policySnapshot]

	// controlMu serializes Start, Reload, and Shutdown so lifecycle transitions never race.
	controlMu sync.Mutex

	mu            sync.Mutex
	state         daemonState
	listeners     map[string]*activeListener
	sessions      map[*activeSession]struct{}
	appConnCounts map[string]int
	wg            sync.WaitGroup
}

func (d *Daemon) initDefaultsLocked() {
	d.ConfigPath = cmp.Or(d.ConfigPath, DefaultConfigPath)
	d.SocketDir = cmp.Or(d.SocketDir, DefaultSocketDir)
	if d.PeerUIDFunc == nil {
		d.PeerUIDFunc = PeerUID
	}
	d.DialTimeout = cmp.Or(d.DialTimeout, defaultDialTimeout)
	d.SNITimeout = cmp.Or(d.SNITimeout, defaultSNITimeout)
	d.MaxTotalConns = cmp.Or(d.MaxTotalConns, defaultMaxTotalConns)
	d.MaxConnsPerApp = cmp.Or(d.MaxConnsPerApp, defaultMaxConnsPerApp)
	if d.NotifyFunc == nil {
		d.NotifyFunc = sdNotify
	}
	if d.Logger == nil {
		d.Logger = slog.New(slog.NewTextHandler(os.Stderr, nil))
	}
	if d.listeners == nil {
		d.listeners = make(map[string]*activeListener)
	}
	if d.sessions == nil {
		d.sessions = make(map[*activeSession]struct{})
	}
	if d.appConnCounts == nil {
		d.appConnCounts = make(map[string]int)
	}
}

func (d *Daemon) notify(msg string) {
	if d.NotifyFunc != nil {
		if err := d.NotifyFunc(msg); err != nil {
			d.Logger.Warn("sd_notify failed", "err", err)
		}
	}
}

// Start loads the initial config, opens all required UDS listeners inside preserved
// per-socket subdirectories, and notifies systemd READY=1 once listening.
func (d *Daemon) Start(ctx context.Context) error {
	d.controlMu.Lock()
	defer d.controlMu.Unlock()

	d.mu.Lock()
	if d.state != stateInit {
		st := d.state
		d.mu.Unlock()
		return fmt.Errorf("egress daemon cannot start from state %d", st)
	}
	d.initDefaultsLocked()
	d.state = stateStarting
	d.mu.Unlock()

	if d.ResolveUID == nil {
		d.setState(stateStopped)
		return fmt.Errorf("egress daemon: ResolveUID is required")
	}
	//nolint:gosec // 0711 prevents directory listing while allowing bind-mounted container UID slices to traverse to sockets gated by SO_PEERCRED.
	if err := os.MkdirAll(d.SocketDir, 0o711); err != nil {
		d.setState(stateStopped)
		return fmt.Errorf("mkdir socket dir %q: %w", d.SocketDir, err)
	}

	cfg, err := loadConfigOrEmpty(d.ConfigPath)
	if err != nil {
		d.setState(stateStopped)
		return err
	}
	if d.RefreshUID != nil {
		_ = d.RefreshUID()
	}

	snap := compilePolicy(cfg)
	if err := d.applyPolicyTwoPhase(ctx, snap, true); err != nil {
		d.setState(stateStopped)
		return err
	}

	d.setState(stateRunning)
	d.Logger.Info("egress policy loaded", "services", len(cfg.Services), "sockets", len(snap.neededDirs))
	d.notify(fmt.Sprintf("READY=1\nSTATUS=serving %d service(s) across %d socket(s)", len(cfg.Services), len(snap.neededDirs)))
	return nil
}

// Run starts the daemon and blocks until ctx is canceled, then shuts down cleanly.
func (d *Daemon) Run(ctx context.Context) error {
	return d.RunWithReload(ctx, nil)
}

// RunWithReload starts the daemon, then serializes reload signals and shutdown in one
// control loop so SIGHUP can never race Start or Shutdown.
func (d *Daemon) RunWithReload(ctx context.Context, reloadCh <-chan os.Signal) error {
	if err := d.Start(ctx); err != nil {
		return err
	}
	for {
		select {
		case <-ctx.Done():
			d.Shutdown()
			return nil
		case _, ok := <-reloadCh:
			if !ok {
				reloadCh = nil
				continue
			}
			if err := d.Reload(ctx); err != nil {
				d.Logger.Error("egress reload failed (keeping previous policy)", "err", err)
			}
		}
	}
}

// Shutdown closes all active UDS listeners and sessions, waits for all handlers to exit,
// and transitions the daemon to stateStopped. Preserved per-socket subdirectories remain
// on disk so already-running sidecar directory mounts survive daemon restarts.
func (d *Daemon) Shutdown() {
	d.controlMu.Lock()
	defer d.controlMu.Unlock()

	d.mu.Lock()
	if d.state == stateInit || d.state == stateStopped {
		d.state = stateStopped
		d.mu.Unlock()
		return
	}
	d.state = stateStopping
	listeners := d.listeners
	d.listeners = make(map[string]*activeListener)
	toClose, _ := d.collectSessionConnsLocked(nil)
	d.mu.Unlock()

	d.notify("STOPPING=1")
	for _, al := range listeners {
		_ = al.ln.Close()
		_ = os.Remove(filepath.Join(d.SocketDir, al.dirName, al.fileName))
	}
	_ = os.Remove(filepath.Join(d.SocketDir, PolicyDigestFileName))
	for _, c := range toClose {
		_ = c.Close()
	}
	d.wg.Wait()
	d.setState(stateStopped)
}

// Reload atomically re-reads ConfigPath, refreshes UID mappings, reconciles UDS listeners
// using a two-phase bind-then-swap sequence, and closes any active sessions whose access
// was revoked. If config parsing or socket binding fails, the previous policy and all
// existing listeners remain untouched.
func (d *Daemon) Reload(ctx context.Context) error {
	d.controlMu.Lock()
	defer d.controlMu.Unlock()

	d.mu.Lock()
	running := d.state == stateRunning
	d.mu.Unlock()
	if !running {
		return ErrDaemonNotRunning
	}

	d.notify(formatReloadingNotify())

	cfg, err := loadConfigOrEmpty(d.ConfigPath)
	if err != nil {
		d.notify("READY=1\nSTATUS=reload failed (keeping previous policy)")
		return err
	}
	if d.RefreshUID != nil {
		if rErr := d.RefreshUID(); rErr != nil {
			d.Logger.Warn("egress uidmap refresh warning during reload", "err", rErr)
		}
	}

	snap := compilePolicy(cfg)
	if err := d.applyPolicyTwoPhase(ctx, snap, false); err != nil {
		d.notify("READY=1\nSTATUS=reload failed (keeping previous policy)")
		return err
	}

	revoked := d.revokeDisallowedSessions(snap)
	d.Logger.Info("egress policy loaded", "services", len(cfg.Services), "sockets", len(snap.neededDirs), "revoked_sessions", revoked)
	d.notify(fmt.Sprintf("READY=1\nSTATUS=serving %d service(s) across %d socket(s)", len(cfg.Services), len(snap.neededDirs)))
	return nil
}

func loadConfigOrEmpty(path string) (*Config, error) {
	cfg, err := LoadConfig(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return &Config{}, nil
		}
		return nil, err
	}
	return cfg, nil
}

func (d *Daemon) setState(st daemonState) {
	d.mu.Lock()
	d.state = st
	d.mu.Unlock()
}

// applyPolicyTwoPhase binds all newly required sockets FIRST (rolling back only newly
// opened sockets on error), stores snap BEFORE starting acceptLoops, and only then
// closes and removes obsolete listeners.
func (d *Daemon) applyPolicyTwoPhase(ctx context.Context, snap *policySnapshot, startup bool) error {
	d.mu.Lock()
	existing := maps.Clone(d.listeners)
	d.mu.Unlock()

	var toOpen []string
	for dirName := range snap.neededDirs {
		if _, ok := existing[dirName]; !ok {
			toOpen = append(toOpen, dirName)
		}
	}
	slices.Sort(toOpen)

	// Phase A: Open all newly needed sockets before touching existing listeners or policy.
	opened := make([]*activeListener, 0, len(toOpen))
	rollbackOpened := func() {
		for _, al := range opened {
			_ = al.ln.Close()
			_ = os.Remove(filepath.Join(d.SocketDir, al.dirName, al.fileName))
		}
	}
	for _, dirName := range toOpen {
		fileName := snap.neededDirs[dirName]
		subDir := filepath.Join(d.SocketDir, dirName)
		//nolint:gosec // 0711 prevents directory listing while allowing bind-mounted container UID slices to traverse to sockets gated by SO_PEERCRED.
		if err := os.MkdirAll(subDir, 0o711); err != nil {
			rollbackOpened()
			return fmt.Errorf("mkdir socket subdir %q: %w", subDir, err)
		}
		//nolint:gosec // enforce 0711 even if subdir pre-existed with a different umask.
		if err := os.Chmod(subDir, 0o711); err != nil {
			rollbackOpened()
			return fmt.Errorf("chmod socket subdir %q: %w", subDir, err)
		}
		sockPath := filepath.Join(subDir, fileName)
		_ = os.Remove(sockPath)
		ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: sockPath, Net: "unix"})
		if err != nil {
			rollbackOpened()
			return fmt.Errorf("listen unix %q: %w", sockPath, err)
		}
		// UnlinkOnClose(false) because Shutdown/reconcile removes explicitly without racing restarts.
		ln.SetUnlinkOnClose(false)
		// 0666 inside 0711 directory: any container UID slice can connect, and every
		// connection is kernel-verified via SO_PEERCRED before forwarding a single byte.
		//nolint:gosec // intentional: UDS access control is enforced via mount namespace + kernel SO_PEERCRED UID slice check.
		if err := os.Chmod(sockPath, 0o666); err != nil {
			_ = ln.Close()
			_ = os.Remove(sockPath)
			rollbackOpened()
			return fmt.Errorf("chmod unix socket %q: %w", sockPath, err)
		}
		opened = append(opened, &activeListener{
			dirName:  dirName,
			fileName: fileName,
			ln:       ln,
		})
	}

	// Phase B: Commit policy snapshot BEFORE spawning accept loops so no accepted connection
	// can observe nil or stale policy.
	d.policy.Store(snap)

	var toClose []*activeListener
	d.mu.Lock()
	if d.state >= stateStopping {
		d.mu.Unlock()
		rollbackOpened()
		return ErrDaemonNotRunning
	}
	for _, al := range opened {
		d.listeners[al.dirName] = al
		d.wg.Go(func() {
			d.acceptLoop(ctx, al.dirName, al.ln)
		})
	}
	for dirName, al := range d.listeners {
		if _, keep := snap.neededDirs[dirName]; !keep {
			toClose = append(toClose, al)
			delete(d.listeners, dirName)
		}
	}
	d.mu.Unlock()

	// Phase C: Close obsolete listeners and prune stale socket files/dirs on disk.
	for _, al := range toClose {
		_ = al.ln.Close()
		_ = os.Remove(filepath.Join(d.SocketDir, al.dirName, al.fileName))
		if al.dirName != SNISocketDirName {
			_ = os.Remove(filepath.Join(d.SocketDir, al.dirName))
		}
	}
	if startup || len(toClose) > 0 {
		d.pruneStaleDiskSockets(snap)
	}
	if err := d.writePolicyDigest(snap.digest); err != nil {
		d.Logger.Warn("failed to write egress policy digest", "err", err)
	}
	return nil
}

func (d *Daemon) writePolicyDigest(digest string) error {
	root, err := os.OpenRoot(d.SocketDir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	//nolint:gosec // G306: policy.sha256 contains only a SHA-256 hex digest and must be readable by sublet-runtime inside the 0711 socket dir.
	return atomicfile.Write(root, PolicyDigestFileName, []byte(digest+"\n"), 0o644)
}

func (d *Daemon) pruneStaleDiskSockets(snap *policySnapshot) {
	entries, err := os.ReadDir(d.SocketDir)
	if err != nil {
		return
	}
	for _, ent := range entries {
		name := ent.Name()
		if !ent.IsDir() {
			continue
		}
		if _, needed := snap.neededDirs[name]; needed {
			continue
		}
		if name == SNISocketDirName {
			// Keep preserved sni/ directory intact; only remove stale socket file inside it.
			_ = os.Remove(filepath.Join(d.SocketDir, name, SNISocketName))
			continue
		}
		if strings.HasPrefix(name, TCPSocketPrefix) {
			_ = os.Remove(filepath.Join(d.SocketDir, name, TCPSocketFileName))
			_ = os.Remove(filepath.Join(d.SocketDir, name))
		}
	}
}

// collectSessionConnsLocked snapshots net.Conn handles strictly while holding d.mu so
// callers never read mutable *activeSession fields (like s.upstream) across a lock boundary.
func (d *Daemon) collectSessionConnsLocked(match func(*activeSession) bool) (conns []net.Conn, matched int) {
	conns = make([]net.Conn, 0, len(d.sessions)*2)
	for s := range d.sessions {
		if match != nil && !match(s) {
			continue
		}
		matched++
		if s.client != nil {
			conns = append(conns, s.client)
		}
		if s.upstream != nil {
			conns = append(conns, s.upstream)
		}
	}
	return conns, matched
}

func (d *Daemon) revokeDisallowedSessions(snap *policySnapshot) int {
	d.mu.Lock()
	toClose, revokedCount := d.collectSessionConnsLocked(func(s *activeSession) bool {
		if s.service != "" {
			return !snap.allowsSession(s)
		}
		// Pre-route session (e.g. peeking TLS ClientHello): close immediately if the app
		// no longer has any authorized route on this socket directory.
		if s.sockDir == SNISocketDirName {
			return len(snap.sniRoutes[s.app]) == 0
		}
		_, ok := snap.tcpRoutes[s.sockDir][s.app]
		return !ok
	})
	d.mu.Unlock()

	for _, c := range toClose {
		_ = c.Close()
	}
	return revokedCount
}

// admitSession atomically charges both MaxTotalConns and appConnCounts[app] and registers
// the client socket in d.sessions BEFORE spawning a handler goroutine or reading TLS ClientHello.
func (d *Daemon) admitSession(sockDir, app string, conn net.Conn) (*activeSession, bool, string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.state >= stateStopping {
		return nil, false, "stopping"
	}
	if len(d.sessions) >= d.MaxTotalConns {
		return nil, false, "total_conn_limit"
	}
	if d.appConnCounts[app] >= d.MaxConnsPerApp {
		return nil, false, "app_conn_limit"
	}
	s := &activeSession{sockDir: sockDir, app: app, client: conn}
	d.sessions[s] = struct{}{}
	d.appConnCounts[app]++
	return s, true, ""
}

func (d *Daemon) bindSessionRoute(s *activeSession, service, sni, target string) (bool, string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.state >= stateStopping {
		return false, "stopping"
	}
	s.service = service
	s.sni = sni
	s.target = target
	return true, ""
}

func (d *Daemon) attachUpstream(s *activeSession, upstream net.Conn) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.state >= stateStopping {
		return false
	}
	// Re-check policy in case Reload revoked access while DialContext was in flight.
	if snap := d.policy.Load(); !snap.allowsSession(s) {
		return false
	}
	s.upstream = upstream
	return true
}

func (d *Daemon) unregisterSession(s *activeSession) {
	d.mu.Lock()
	if s.app != "" {
		if d.appConnCounts[s.app] > 1 {
			d.appConnCounts[s.app]--
		} else {
			delete(d.appConnCounts, s.app)
		}
	}
	delete(d.sessions, s)
	d.mu.Unlock()
}

func (d *Daemon) dialUpstream(ctx context.Context, spec TargetSpec) (net.Conn, error) {
	if d.DialContext != nil {
		return d.DialContext(ctx, "tcp", spec.DialAddr())
	}
	dialer := &net.Dialer{
		Timeout: d.DialTimeout,
		Control: makeDialControl(spec),
	}
	return dialer.DialContext(ctx, "tcp", spec.DialAddr())
}

func makeDialControl(spec TargetSpec) func(network, address string, c syscall.RawConn) error {
	return func(_, address string, _ syscall.RawConn) error {
		ap, err := netip.ParseAddrPort(address)
		if err != nil {
			return fmt.Errorf("egress dial control: invalid address %q: %w", address, err)
		}
		if spec.IsStatic {
			return checkStaticDialAddr(ap)
		}
		return checkHostnameDialAddr(ap, spec.AllowPrivateDNS)
	}
}

func (d *Daemon) acceptLoop(ctx context.Context, sockDir string, ln *net.UnixListener) {
	backoff := initialAcceptBackoff
	for {
		conn, err := ln.AcceptUnix()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			d.Logger.Warn("egress accept error", "socket_dir", sockDir, "err", err, "backoff", backoff)
			timer := time.NewTimer(backoff)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			backoff = min(backoff*2, maxAcceptBackoff)
			continue
		}
		backoff = initialAcceptBackoff

		// Synchronous SO_PEERCRED + UID slice resolution before goroutine spawn or ClientHello peek.
		uid, err := d.PeerUIDFunc(conn)
		if err != nil {
			d.Logger.Warn("egress denied", "socket_dir", sockDir, "reason", "peercred_error", "err", err)
			_ = conn.Close()
			continue
		}
		app, ok := d.ResolveUID(uid)
		if !ok {
			d.Logger.Warn("egress denied", "socket_dir", sockDir, "uid", uid, "reason", "unknown_uid")
			_ = conn.Close()
			continue
		}

		sess, ok, reason := d.admitSession(sockDir, app, conn)
		if !ok {
			if reason != "stopping" {
				d.Logger.Warn("egress denied", "socket_dir", sockDir, "app", app, "uid", uid, "reason", reason)
			}
			_ = conn.Close()
			continue
		}
		d.wg.Go(func() {
			defer func() {
				d.unregisterSession(sess)
				_ = conn.Close()
			}()
			d.handleConn(ctx, sess, conn, uid)
		})
	}
}

func (d *Daemon) handleConn(ctx context.Context, sess *activeSession, conn *net.UnixConn, uid uint32) {
	sockDir := sess.sockDir
	app := sess.app

	snap := d.policy.Load()
	if snap == nil {
		d.Logger.Warn("egress denied", "socket_dir", sockDir, "app", app, "uid", uid, "reason", "no_policy")
		return
	}

	var rt routeTarget
	var replay []byte
	var sni string
	var ok bool

	if sockDir == SNISocketDirName {
		var peekErr error
		sni, replay, peekErr = PeekClientHelloSNI(ctx, conn, d.SNITimeout)
		if peekErr != nil {
			d.Logger.Warn("egress denied", "socket_dir", sockDir, "app", app, "uid", uid, "reason", "bad_tls", "err", peekErr)
			return
		}
		// Reload latest snapshot after potentially blocking on ClientHello read.
		snap = d.policy.Load()
		if snap == nil {
			d.Logger.Warn("egress denied", "socket_dir", sockDir, "app", app, "uid", uid, "reason", "no_policy")
			return
		}
		rt, ok = snap.sniRoutes[app][sni]
		if !ok {
			d.Logger.Warn("egress denied", "socket_dir", sockDir, "app", app, "uid", uid, "sni", sni, "reason", "sni_not_allowed")
			return
		}
	} else {
		rt, ok = snap.tcpRoutes[sockDir][app]
		if !ok {
			d.Logger.Warn("egress denied", "socket_dir", sockDir, "app", app, "uid", uid, "reason", "app_not_allowed")
			return
		}
	}

	if ok, reason := d.bindSessionRoute(sess, rt.service, sni, rt.spec.Raw); !ok {
		if reason != "stopping" {
			d.Logger.Warn("egress denied", "socket_dir", sockDir, "app", app, "uid", uid, "service", rt.service, "reason", reason)
		}
		return
	}

	dialCtx, cancel := context.WithTimeout(ctx, d.DialTimeout)
	defer cancel()

	upstream, err := d.dialUpstream(dialCtx, rt.spec)
	if err != nil {
		d.Logger.Warn("egress upstream dial failed", "app", app, "service", rt.service, "sni", sni, "target", rt.spec.Raw, "err", err)
		return
	}
	if !d.attachUpstream(sess, upstream) {
		_ = upstream.Close()
		return
	}
	defer func() { _ = upstream.Close() }()

	if len(replay) > 0 {
		_ = upstream.SetWriteDeadline(time.Now().Add(d.DialTimeout))
		if _, err := upstream.Write(replay); err != nil {
			d.Logger.Warn("egress replay write failed", "app", app, "service", rt.service, "sni", sni, "err", err)
			return
		}
		_ = upstream.SetWriteDeadline(time.Time{})
	}

	spliceConns(conn, upstream)
}

type closeWriter interface {
	CloseWrite() error
}

func closeWrite(c net.Conn) {
	if cw, ok := c.(closeWriter); ok {
		_ = cw.CloseWrite()
		return
	}
	_ = c.Close()
}

func spliceConns(a, b net.Conn) {
	var wg sync.WaitGroup
	wg.Go(func() {
		_, _ = io.Copy(b, a)
		closeWrite(b)
	})
	wg.Go(func() {
		_, _ = io.Copy(a, b)
		closeWrite(a)
	})
	wg.Wait()
}
