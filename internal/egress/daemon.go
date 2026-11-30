package egress

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const defaultDialTimeout = 10 * time.Second

// policySnapshot is an immutable compiled lookup table swapped atomically on SIGHUP reload.
type policySnapshot struct {
	// sniRoutes maps app -> lowercase SNI -> upstream target (host:port) and service name.
	sniRoutes map[string]map[string]routeTarget
	// tcpRoutes maps socketName -> app -> upstream target.
	tcpRoutes map[string]map[string]routeTarget
	// neededSockets is the set of socket filenames that should be listening.
	neededSockets map[string]bool
}

type routeTarget struct {
	service string
	target  string
}

func compilePolicy(cfg *Config) *policySnapshot {
	snap := &policySnapshot{
		sniRoutes:     make(map[string]map[string]routeTarget),
		tcpRoutes:     make(map[string]map[string]routeTarget),
		neededSockets: make(map[string]bool),
	}
	if cfg == nil {
		return snap
	}
	for _, svc := range cfg.ResolvedServices() {
		sock := svc.SocketName()
		snap.neededSockets[sock] = true
		rt := routeTarget{service: svc.Name, target: svc.Target}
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
			m := snap.tcpRoutes[sock]
			if m == nil {
				m = make(map[string]routeTarget)
				snap.tcpRoutes[sock] = m
			}
			for _, app := range svc.AllowApps {
				m[app] = rt
			}
		}
	}
	return snap
}

// Daemon runs the host-side sublet-egress UDS bridge with SO_PEERCRED and TLS SNI enforcement.
type Daemon struct {
	ConfigPath  string
	SocketDir   string
	ResolveUID  func(uid uint32) (app string, ok bool)
	PeerUIDFunc func(conn *net.UnixConn) (uint32, error)
	DialContext func(ctx context.Context, network, addr string) (net.Conn, error)
	DialTimeout time.Duration
	SNITimeout  time.Duration
	Logger      *slog.Logger

	policy atomic.Pointer[policySnapshot]

	mu        sync.Mutex
	listeners map[string]*net.UnixListener
	conns     map[net.Conn]struct{}
	wg        sync.WaitGroup
}

func (d *Daemon) initDefaults() {
	d.ConfigPath = cmp.Or(d.ConfigPath, DefaultConfigPath)
	d.SocketDir = cmp.Or(d.SocketDir, DefaultSocketDir)
	if d.PeerUIDFunc == nil {
		d.PeerUIDFunc = PeerUID
	}
	if d.DialContext == nil {
		dialer := &net.Dialer{Timeout: cmp.Or(d.DialTimeout, defaultDialTimeout)}
		d.DialContext = dialer.DialContext
	}
	d.DialTimeout = cmp.Or(d.DialTimeout, defaultDialTimeout)
	d.SNITimeout = cmp.Or(d.SNITimeout, defaultSNITimeout)
	if d.Logger == nil {
		d.Logger = slog.New(slog.NewTextHandler(os.Stderr, nil))
	}
	if d.listeners == nil {
		d.listeners = make(map[string]*net.UnixListener)
	}
	if d.conns == nil {
		d.conns = make(map[net.Conn]struct{})
	}
}

func (d *Daemon) trackConn(c net.Conn) {
	d.mu.Lock()
	d.conns[c] = struct{}{}
	d.mu.Unlock()
}

func (d *Daemon) untrackConn(c net.Conn) {
	d.mu.Lock()
	delete(d.conns, c)
	d.mu.Unlock()
}

// Start loads the initial config and opens all required UDS listeners, returning once ready.
// Call Wait or cancel ctx to shut down cleanly.
func (d *Daemon) Start(ctx context.Context) error {
	d.initDefaults()
	if d.ResolveUID == nil {
		return fmt.Errorf("egress daemon: ResolveUID is required")
	}
	//nolint:gosec // 0711 prevents directory listing while allowing bind-mounted container UID slices to traverse to sockets gated by SO_PEERCRED.
	if err := os.MkdirAll(d.SocketDir, 0o711); err != nil {
		return fmt.Errorf("mkdir socket dir %q: %w", d.SocketDir, err)
	}

	if err := d.Reload(ctx); err != nil {
		return err
	}
	return nil
}

// Run starts the daemon and blocks until ctx is canceled, then closes all listeners and drains.
func (d *Daemon) Run(ctx context.Context) error {
	if err := d.Start(ctx); err != nil {
		return err
	}
	<-ctx.Done()
	d.Shutdown()
	return nil
}

// Shutdown closes all active UDS listeners and active connections, then waits for handlers to exit.
func (d *Daemon) Shutdown() {
	d.mu.Lock()
	for name, ln := range d.listeners {
		_ = ln.Close()
		_ = os.Remove(filepath.Join(d.SocketDir, name))
		delete(d.listeners, name)
	}
	for c := range d.conns {
		_ = c.Close()
	}
	d.mu.Unlock()
	d.wg.Wait()
}

// Reload atomically re-reads ConfigPath, updates the compiled policy, and reconciles UDS listeners.
// If the new config is invalid, the existing policy and listeners stay active.
func (d *Daemon) Reload(ctx context.Context) error {
	cfg, err := LoadConfig(d.ConfigPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			cfg = &Config{}
		} else {
			return err
		}
	}
	snap := compilePolicy(cfg)
	if err := d.reconcileListeners(ctx, snap); err != nil {
		return err
	}
	d.policy.Store(snap)
	d.Logger.Info("egress policy loaded", "services", len(cfg.Services), "sockets", len(snap.neededSockets))
	return nil
}

func (d *Daemon) reconcileListeners(ctx context.Context, snap *policySnapshot) error {
	d.mu.Lock()
	defer d.mu.Unlock()

	// Prune stale sockets on disk that are no longer needed and not owned by active listeners.
	if entries, err := os.ReadDir(d.SocketDir); err == nil {
		for _, ent := range entries {
			name := ent.Name()
			if !strings.HasSuffix(name, ".sock") {
				continue
			}
			if _, active := d.listeners[name]; !active && !snap.neededSockets[name] {
				_ = os.Remove(filepath.Join(d.SocketDir, name))
			}
		}
	}

	// Close listeners no longer required.
	for name, ln := range d.listeners {
		if !snap.neededSockets[name] {
			_ = ln.Close()
			_ = os.Remove(filepath.Join(d.SocketDir, name))
			delete(d.listeners, name)
		}
	}

	// Open any newly required sockets.
	var needed []string
	for name := range snap.neededSockets {
		if _, exists := d.listeners[name]; !exists {
			needed = append(needed, name)
		}
	}
	slices.Sort(needed)

	for _, name := range needed {
		sockPath := filepath.Join(d.SocketDir, name)
		_ = os.Remove(sockPath)
		ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: sockPath, Net: "unix"})
		if err != nil {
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
			return fmt.Errorf("chmod unix socket %q: %w", sockPath, err)
		}
		d.listeners[name] = ln
		sockName := name
		listener := ln
		d.wg.Go(func() {
			d.acceptLoop(ctx, sockName, listener)
		})
	}
	return nil
}

func (d *Daemon) acceptLoop(ctx context.Context, sockName string, ln *net.UnixListener) {
	for {
		conn, err := ln.AcceptUnix()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			d.Logger.Warn("egress accept error", "socket", sockName, "err", err)
			continue
		}
		d.wg.Go(func() {
			d.trackConn(conn)
			defer func() {
				d.untrackConn(conn)
				_ = conn.Close()
			}()
			d.handleConn(ctx, sockName, conn)
		})
	}
}

func (d *Daemon) handleConn(ctx context.Context, sockName string, conn *net.UnixConn) {
	uid, err := d.PeerUIDFunc(conn)
	if err != nil {
		d.Logger.Warn("egress denied", "socket", sockName, "reason", "peercred_error", "err", err)
		return
	}
	app, ok := d.ResolveUID(uid)
	if !ok {
		d.Logger.Warn("egress denied", "socket", sockName, "uid", uid, "reason", "unknown_uid")
		return
	}

	snap := d.policy.Load()
	if snap == nil {
		d.Logger.Warn("egress denied", "socket", sockName, "app", app, "uid", uid, "reason", "no_policy")
		return
	}

	var rt routeTarget
	var replay []byte
	var sni string

	if sockName == SNISocketName {
		var peekErr error
		sni, replay, peekErr = PeekClientHelloSNI(ctx, conn, d.SNITimeout)
		if peekErr != nil {
			d.Logger.Warn("egress denied", "socket", sockName, "app", app, "uid", uid, "reason", "bad_tls", "err", peekErr)
			return
		}
		appRoutes := snap.sniRoutes[app]
		rt, ok = appRoutes[sni]
		if !ok {
			d.Logger.Warn("egress denied", "socket", sockName, "app", app, "uid", uid, "sni", sni, "reason", "sni_not_allowed")
			return
		}
	} else {
		sockRoutes := snap.tcpRoutes[sockName]
		rt, ok = sockRoutes[app]
		if !ok {
			d.Logger.Warn("egress denied", "socket", sockName, "app", app, "uid", uid, "reason", "app_not_allowed")
			return
		}
	}

	dialCtx, cancel := context.WithTimeout(ctx, d.DialTimeout)
	defer cancel()

	upstream, err := d.DialContext(dialCtx, "tcp", rt.target)
	if err != nil {
		d.Logger.Warn("egress upstream dial failed", "app", app, "service", rt.service, "sni", sni, "target", rt.target, "err", err)
		return
	}
	d.trackConn(upstream)
	defer func() {
		d.untrackConn(upstream)
		_ = upstream.Close()
	}()

	if len(replay) > 0 {
		if err := writeAll(upstream, replay); err != nil {
			d.Logger.Warn("egress replay write failed", "app", app, "service", rt.service, "sni", sni, "err", err)
			return
		}
	}

	spliceConns(conn, upstream)
}

func writeAll(w io.Writer, data []byte) error {
	for len(data) > 0 {
		n, err := w.Write(data)
		if err != nil {
			return err
		}
		data = data[n:]
	}
	return nil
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
