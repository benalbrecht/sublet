package tlsconfig

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/benalbrecht/sublet/internal/secrets"
)

// ValidateKeyPair verifies that certPEM and keyPEM form a valid, matching, non-expired X.509 key pair
// and returns the parsed leaf certificate. Never includes key material in returned errors.
func ValidateKeyPair(certPEM, keyPEM []byte, now time.Time) (*x509.Certificate, error) {
	if len(bytes.TrimSpace(certPEM)) == 0 {
		return nil, errors.New("certificate PEM is empty")
	}
	if len(bytes.TrimSpace(keyPEM)) == 0 {
		return nil, errors.New("private key PEM is empty")
	}
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, fmt.Errorf("invalid certificate/key pair: %w", err)
	}
	if len(pair.Certificate) == 0 {
		return nil, errors.New("certificate PEM contains no certificates")
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return nil, fmt.Errorf("parse leaf certificate: %w", err)
	}
	if now.IsZero() {
		now = time.Now()
	}
	if now.After(leaf.NotAfter) {
		return nil, fmt.Errorf("certificate expired on %s", leaf.NotAfter.UTC().Format(time.RFC3339))
	}
	if now.Before(leaf.NotBefore) {
		return nil, fmt.Errorf("certificate is not valid until %s", leaf.NotBefore.UTC().Format(time.RFC3339))
	}
	return leaf, nil
}

// ParseEnvFile parses and validates KEY=VALUE entries using secrets.ParseDotEnv
// (which scrubs errors so secret values never leak) and formats them as systemd
// EnvironmentFile-compatible lines for /etc/sublet/traefik.env.
// Values containing newlines or NUL/CR control characters are rejected because
// systemd EnvironmentFile cannot round-trip multiline values verbatim.
func ParseEnvFile(raw []byte) ([]byte, error) {
	entries, err := secrets.ParseDotEnv(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	if len(entries) == 0 {
		return nil, errors.New("env file contains no KEY=VALUE entries")
	}
	var out strings.Builder
	for _, e := range entries {
		val := e.Value.Reveal()
		if strings.ContainsAny(val, "\r\n\x00") {
			return nil, fmt.Errorf("env key %q contains a newline or control character unsupported by systemd EnvironmentFile (pass a file path variable instead)", e.Key)
		}
		out.WriteString(e.Key)
		out.WriteByte('=')
		if needsSystemdEnvQuoting(val) {
			out.WriteString(quoteSystemdEnvValue(val))
		} else {
			out.WriteString(val)
		}
		out.WriteByte('\n')
	}
	return []byte(out.String()), nil
}

func needsSystemdEnvQuoting(s string) bool {
	return strings.ContainsAny(s, " \t\"'\\#;")
}

func quoteSystemdEnvValue(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 2)
	b.WriteByte('"')
	for i := range len(s) {
		switch s[i] {
		case '\\', '"':
			b.WriteByte('\\')
			b.WriteByte(s[i])
		default:
			b.WriteByte(s[i])
		}
	}
	b.WriteByte('"')
	return b.String()
}

// RenderInternalTLSYAML renders the managed apps.d/_internal/tls.yml dynamic Traefik config.
func RenderInternalTLSYAML(certPath, keyPath string) []byte {
	return fmt.Appendf(nil, `%s
tls:
  stores:
    default:
      defaultCertificate:
        certFile: %s
        keyFile: %s
  certificates:
    - certFile: %s
      keyFile: %s
`, ManagedHeader, certPath, keyPath, certPath, keyPath)
}

// IsManagedInternalTLS reports whether raw carries the ManagedHeader marker.
func IsManagedInternalTLS(raw []byte) bool {
	firstLine, _, _ := strings.Cut(string(raw), "\n")
	return strings.TrimSpace(firstLine) == ManagedHeader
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
