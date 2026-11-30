package egress

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"time"
)

const (
	maxClientHelloBytes = 16 << 10 // 16 KiB cap prevents slowloris / memory exhaustion
	defaultSNITimeout   = 5 * time.Second
)

var errPeekDone = errors.New("sni peek complete")

// PeekClientHelloSNI reads and buffers a TLS ClientHello from conn, returning the
// normalized lowercase SNI hostname and the exact buffered bytes to replay to upstream.
// Go's crypto/tls Server parser enforces RFC 6066 strictly (rejecting trailing dots,
// duplicate host_name entries, and malformed extensions) and returns the verbatim
// wire server_name; non-TLS traffic, missing/invalid SNI, whitespace, IP literals,
// oversized hellos, or timeouts all fail closed.
func PeekClientHelloSNI(ctx context.Context, conn net.Conn, timeout time.Duration) (sni string, replay []byte, err error) {
	if timeout <= 0 {
		timeout = defaultSNITimeout
	}
	if err := conn.SetReadDeadline(time.Now().Add(timeout)); err != nil {
		return "", nil, fmt.Errorf("set SNI read deadline: %w", err)
	}
	defer func() {
		_ = conn.SetReadDeadline(time.Time{})
	}()

	pc := &peekConn{
		Conn: conn,
		r:    io.LimitReader(conn, maxClientHelloBytes),
	}

	var captured string
	tlsConn := tls.Server(pc, &tls.Config{
		GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			captured = hello.ServerName
			return nil, errPeekDone
		},
	})

	err = tlsConn.HandshakeContext(ctx)
	if !errors.Is(err, errPeekDone) {
		if err == nil {
			return "", nil, fmt.Errorf("unexpected TLS handshake completion without SNI capture")
		}
		return "", nil, fmt.Errorf("read TLS ClientHello: %w", err)
	}

	if captured == "" {
		return "", nil, fmt.Errorf("missing TLS SNI extension")
	}
	if strings.TrimSpace(captured) != captured {
		return "", nil, fmt.Errorf("invalid SNI %q: whitespace disallowed", captured)
	}
	sni = strings.ToLower(captured)
	if err := validateSNI(sni); err != nil {
		return "", nil, err
	}
	return sni, pc.buf.Bytes(), nil
}

// peekConn records bytes read from the underlying net.Conn (up to the LimitReader cap)
// while rejecting any writes during the aborted TLS handshake.
type peekConn struct {
	net.Conn
	r   io.Reader
	buf bytes.Buffer
}

func (p *peekConn) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	if n > 0 {
		p.buf.Write(b[:n])
	}
	return n, err
}

func (p *peekConn) Write([]byte) (int, error) {
	return 0, io.ErrClosedPipe
}
