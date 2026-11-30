package egress

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/binary"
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
// Non-TLS traffic, missing/invalid SNI, IP literals, trailing dots (checked against raw
// ClientHello wire bytes so crypto/tls normalization cannot hide them), oversized hellos,
// or timeouts fail closed.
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

	rawBytes := pc.buf.Bytes()
	rawSNI, ok := extractRawClientHelloSNI(rawBytes)
	if !ok {
		return "", nil, fmt.Errorf("missing or malformed raw TLS SNI extension")
	}
	if strings.TrimSpace(rawSNI) != rawSNI {
		return "", nil, fmt.Errorf("invalid SNI %q: whitespace disallowed", rawSNI)
	}
	sni = strings.ToLower(rawSNI)
	if err := validateSNI(sni); err != nil {
		return "", nil, err
	}
	if !strings.EqualFold(sni, captured) {
		return "", nil, fmt.Errorf("SNI mismatch between raw ClientHello (%q) and crypto/tls (%q)", rawSNI, captured)
	}
	return sni, rawBytes, nil
}

// extractRawClientHelloSNI parses the exact wire-level server_name (extension 0x0000)
// host_name bytes from one or more TLS Handshake records containing a ClientHello.
// This closes parser differentials where crypto/tls normalizes trailing dots before replay.
func extractRawClientHelloSNI(data []byte) (string, bool) {
	var handshake bytes.Buffer
	rem := data
	for len(rem) >= 5 {
		if rem[0] != 0x16 { // Handshake record
			break
		}
		recLen := int(binary.BigEndian.Uint16(rem[3:5]))
		if recLen == 0 || len(rem) < 5+recLen {
			break
		}
		handshake.Write(rem[5 : 5+recLen])
		rem = rem[5+recLen:]
		// Once we have the complete ClientHello handshake message, stop assembling records.
		if hb := handshake.Bytes(); len(hb) >= 4 {
			msgLen := int(hb[1])<<16 | int(hb[2])<<8 | int(hb[3])
			if len(hb) >= 4+msgLen {
				break
			}
		}
	}

	hb := handshake.Bytes()
	if len(hb) < 4 || hb[0] != 0x01 { // HandshakeType ClientHello
		return "", false
	}
	msgLen := int(hb[1])<<16 | int(hb[2])<<8 | int(hb[3])
	if len(hb) < 4+msgLen {
		return "", false
	}
	body := hb[4 : 4+msgLen]

	// Skip legacy_version (2) + random (32).
	if len(body) < 34 {
		return "", false
	}
	pos := 34

	// Skip legacy_session_id (1-byte length prefix).
	if pos+1 > len(body) {
		return "", false
	}
	sessLen := int(body[pos])
	pos += 1 + sessLen
	if pos+2 > len(body) {
		return "", false
	}

	// Skip cipher_suites (2-byte length prefix).
	csLen := int(binary.BigEndian.Uint16(body[pos : pos+2]))
	pos += 2 + csLen
	if pos+1 > len(body) {
		return "", false
	}

	// Skip legacy_compression_methods (1-byte length prefix).
	compLen := int(body[pos])
	pos += 1 + compLen
	if pos+2 > len(body) {
		return "", false
	}

	// Extensions vector (2-byte total length).
	extTotal := int(binary.BigEndian.Uint16(body[pos : pos+2]))
	pos += 2
	if pos+extTotal > len(body) {
		return "", false
	}
	exts := body[pos : pos+extTotal]

	for len(exts) >= 4 {
		extType := binary.BigEndian.Uint16(exts[0:2])
		extLen := int(binary.BigEndian.Uint16(exts[2:4]))
		exts = exts[4:]
		if len(exts) < extLen {
			return "", false
		}
		extData := exts[:extLen]
		exts = exts[extLen:]
		if extType != 0x0000 { // server_name
			continue
		}
		if len(extData) < 2 {
			return "", false
		}
		listLen := int(binary.BigEndian.Uint16(extData[0:2]))
		if len(extData) < 2+listLen {
			return "", false
		}
		list := extData[2 : 2+listLen]
		for len(list) >= 3 {
			nameType := list[0]
			nameLen := int(binary.BigEndian.Uint16(list[1:3]))
			list = list[3:]
			if len(list) < nameLen {
				return "", false
			}
			if nameType == 0x00 { // host_name
				return string(list[:nameLen]), true
			}
			list = list[nameLen:]
		}
		return "", false
	}
	return "", false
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
