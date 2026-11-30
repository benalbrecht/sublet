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
		mu    sync.Mutex
		conns = make(map[net.Conn]struct{})
		wg    sync.WaitGroup
	)
	track := func(c net.Conn) {
		mu.Lock()
		conns[c] = struct{}{}
		mu.Unlock()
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
		binding := b
		listener := ln
		wg.Go(func() {
			for {
				conn, err := listener.Accept()
				if err != nil {
					if errors.Is(err, net.ErrClosed) {
						return
					}
					logger.Warn("sidecar accept error", "port", binding.Port, "err", err)
					continue
				}
				wg.Go(func() {
					track(conn)
					defer func() {
						untrack(conn)
						_ = conn.Close()
					}()
					dialCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
					defer cancel()
					upstream, err := dialer.DialContext(dialCtx, "unix", binding.SocketPath)
					if err != nil {
						logger.Warn("sidecar unix dial error", "port", binding.Port, "socket", binding.SocketPath, "err", err)
						return
					}
					track(upstream)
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
	for _, ln := range listeners {
		_ = ln.Close()
	}
	mu.Lock()
	for c := range conns {
		_ = c.Close()
	}
	mu.Unlock()
	wg.Wait()
	return nil
}
