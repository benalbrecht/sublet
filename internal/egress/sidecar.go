package egress

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// SidecarBinding pairs a local TCP listen port inside the app's network with a mounted UDS path.
type SidecarBinding struct {
	Port       int
	SocketPath string
}

// ParseSidecarBinding parses "<port>=<socket_path>" CLI route specifications.
func ParseSidecarBinding(spec string) (SidecarBinding, error) {
	portStr, sockPath, ok := strings.Cut(spec, "=")
	if !ok {
		return SidecarBinding{}, fmt.Errorf("invalid route %q: expected <port>=<socket_path>", spec)
	}
	port, err := strconv.Atoi(strings.TrimSpace(portStr))
	if err != nil || port < 1 || port > 65535 {
		return SidecarBinding{}, fmt.Errorf("invalid route %q: port must be 1..65535", spec)
	}
	sockPath = strings.TrimSpace(sockPath)
	if sockPath == "" || !strings.HasPrefix(sockPath, "/") {
		return SidecarBinding{}, fmt.Errorf("invalid route %q: socket path must be absolute", spec)
	}
	return SidecarBinding{Port: port, SocketPath: sockPath}, nil
}

// RunSidecar listens on each configured TCP port inside the app's private network and
// forwards accepted streams over the corresponding bind-mounted host Unix socket.
func RunSidecar(ctx context.Context, bindings []SidecarBinding, logger *slog.Logger) error {
	if len(bindings) == 0 {
		return fmt.Errorf("egress sidecar requires at least one route binding")
	}
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(os.Stderr, nil))
	}

	listeners := make([]net.Listener, 0, len(bindings))
	var (
		mu      sync.Mutex
		closing bool
		conns   = make(map[net.Conn]struct{})
		wg      sync.WaitGroup
	)
	track := func(c net.Conn) bool {
		mu.Lock()
		defer mu.Unlock()
		if closing {
			return false
		}
		conns[c] = struct{}{}
		return true
	}
	untrack := func(c net.Conn) {
		mu.Lock()
		delete(conns, c)
		mu.Unlock()
	}
	dialer := &net.Dialer{Timeout: defaultDialTimeout}
	lc := &net.ListenConfig{}

	for _, b := range bindings {
		ln, err := lc.Listen(ctx, "tcp", fmt.Sprintf(":%d", b.Port))
		if err != nil {
			for _, prev := range listeners {
				_ = prev.Close()
			}
			return fmt.Errorf("listen tcp :%d: %w", b.Port, err)
		}
		listeners = append(listeners, ln)
	}

	for i, b := range bindings {
		ln := listeners[i]
		wg.Go(func() {
			backoff := initialAcceptBackoff
			for {
				conn, err := ln.Accept()
				if err != nil {
					if errors.Is(err, net.ErrClosed) {
						return
					}
					logger.Warn("sidecar accept error", "port", b.Port, "err", err, "backoff", backoff)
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

				if !track(conn) {
					_ = conn.Close()
					continue
				}
				wg.Go(func() {
					defer func() {
						untrack(conn)
						_ = conn.Close()
					}()
					dialCtx, cancel := context.WithTimeout(ctx, defaultDialTimeout)
					defer cancel()
					upstream, err := dialer.DialContext(dialCtx, "unix", b.SocketPath)
					if err != nil {
						logger.Warn("sidecar unix dial error", "port", b.Port, "socket", b.SocketPath, "err", err)
						return
					}
					if !track(upstream) {
						_ = upstream.Close()
						return
					}
					defer func() {
						untrack(upstream)
						_ = upstream.Close()
					}()
					spliceConns(conn, upstream)
				})
			}
		})
	}

	<-ctx.Done()
	mu.Lock()
	closing = true
	toClose := make([]net.Conn, 0, len(conns))
	for c := range conns {
		toClose = append(toClose, c)
	}
	mu.Unlock()

	for _, ln := range listeners {
		_ = ln.Close()
	}
	for _, c := range toClose {
		_ = c.Close()
	}
	wg.Wait()
	return nil
}
