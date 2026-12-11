package diagnose

import (
	"cmp"
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"slices"
	"strings"
	"time"

	"github.com/benalbrecht/sublet/internal/manifest"
	"github.com/benalbrecht/sublet/internal/state"
)

const defaultLoopbackTLSAddr = "127.0.0.1:443"

// TLSHop reports the live leaf certificate observed via a loopback TLS handshake to
// 127.0.0.1:443 with SNI set to Domain.
type TLSHop struct {
	Domain         string    `json:"domain"`
	Classification string    `json:"classification,omitempty"`
	Issuer         string    `json:"issuer,omitempty"`
	Subject        string    `json:"subject,omitempty"`
	SANs           []string  `json:"sans,omitempty"`
	SANMatch       bool      `json:"san_match"`
	NotAfter       time.Time `json:"not_after,omitzero"`
	Expired        bool      `json:"expired,omitzero"`
	OK             bool      `json:"ok"`
	Message        string    `json:"message"`
}

func (d *Diagnoser) checkTLS(ctx context.Context, meta *state.Meta, m *manifest.Manifest) []TLSHop {
	if meta.Status != state.StatusRunning && meta.Status != state.StatusMaintenance {
		return nil
	}
	if m == nil || len(m.Routes) == 0 {
		return nil
	}
	// Skip live :443 probe in offline/unit-test environments when TraefikAPIURL is explicitly "off"
	// and no custom TLSProbeFunc was injected.
	if d.TLSProbeFunc == nil && strings.EqualFold(strings.TrimSpace(d.TraefikAPIURL), "off") {
		return nil
	}

	var domains []string
	seen := make(map[string]struct{})
	for _, r := range m.Routes {
		if r.Visibility == manifest.VisibilityInternal {
			continue
		}
		for _, dom := range r.Domains {
			dom = strings.TrimSpace(dom)
			if dom == "" {
				continue
			}
			key := strings.ToLower(dom)
			if _, ok := seen[key]; ok {
				continue
			}
			seen[key] = struct{}{}
			domains = append(domains, dom)
		}
	}
	if len(domains) == 0 {
		return nil
	}

	now := time.Now()
	if d.Now != nil {
		now = d.Now()
	}
	out := make([]TLSHop, 0, len(domains))
	for _, dom := range domains {
		out = append(out, d.probeDomainTLS(ctx, dom, now))
	}
	return out
}

func (d *Diagnoser) probeDomainTLS(ctx context.Context, domain string, now time.Time) TLSHop {
	var (
		cert *x509.Certificate
		err  error
	)
	if d.TLSProbeFunc != nil {
		cert, err = d.TLSProbeFunc(ctx, domain)
	} else {
		cert, err = dialLoopbackLeafCert(ctx, cmp.Or(d.TLSAddr, defaultLoopbackTLSAddr), domain)
	}
	if err != nil {
		return TLSHop{
			Domain:  domain,
			OK:      false,
			Message: fmt.Sprintf("TLS handshake failed: %v", err),
		}
	}
	if cert == nil {
		return TLSHop{
			Domain:  domain,
			OK:      false,
			Message: "peer presented no TLS certificate",
		}
	}
	return buildTLSHop(domain, cert, now)
}

func dialLoopbackLeafCert(ctx context.Context, addr, serverName string) (*x509.Certificate, error) {
	reqCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	dialer := &tls.Dialer{
		NetDialer: &net.Dialer{Timeout: 2 * time.Second},
		Config: &tls.Config{
			ServerName:         serverName,
			InsecureSkipVerify: true, // #nosec G402 -- diagnostic probe intentionally inspects self-signed/staging/expired certs on loopback
			MinVersion:         tls.VersionTLS12,
		},
	}
	conn, err := dialer.DialContext(reqCtx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	defer func() { _ = conn.Close() }()

	tlsConn, ok := conn.(*tls.Conn)
	if !ok {
		return nil, fmt.Errorf("unexpected connection type %T", conn)
	}
	certs := tlsConn.ConnectionState().PeerCertificates
	if len(certs) == 0 {
		return nil, nil
	}
	return certs[0], nil
}

// ClassifyCertificate classifies a leaf certificate served by Traefik.
func ClassifyCertificate(cert *x509.Certificate) string {
	if cert == nil {
		return ""
	}
	subjCN := strings.ToUpper(strings.TrimSpace(cert.Subject.CommonName))
	issCN := strings.TrimSpace(cert.Issuer.CommonName)
	issUpper := strings.ToUpper(issCN)
	orgJoined := strings.ToUpper(strings.Join(cert.Issuer.Organization, " "))

	if subjCN == "TRAEFIK DEFAULT CERT" || issUpper == "TRAEFIK DEFAULT CERT" {
		return "TRAEFIK DEFAULT CERT"
	}
	isLE := strings.Contains(issUpper, "LET'S ENCRYPT") || strings.Contains(orgJoined, "LET'S ENCRYPT") || strings.Contains(issUpper, "FAKE LE")
	if isLE {
		if strings.Contains(issUpper, "STAGING") || strings.Contains(orgJoined, "STAGING") || strings.Contains(issUpper, "FAKE LE") {
			return "Let's Encrypt Staging"
		}
		return "Let's Encrypt Production"
	}
	return "custom/wildcard"
}

func buildTLSHop(domain string, cert *x509.Certificate, now time.Time) TLSHop {
	classification := ClassifyCertificate(cert)
	issuer := cmp.Or(cert.Issuer.CommonName, strings.Join(cert.Issuer.Organization, ", "))
	sanMatch := cert.VerifyHostname(domain) == nil
	expired := now.After(cert.NotAfter)
	ok := classification != "TRAEFIK DEFAULT CERT" && sanMatch && !expired

	var notes []string
	notes = append(notes, classification)
	if issuer != "" && classification == "custom/wildcard" {
		notes = append(notes, "issuer="+issuer)
	}
	if sanMatch {
		notes = append(notes, "SAN match")
	} else {
		notes = append(notes, "SAN mismatch")
	}
	if expired {
		notes = append(notes, "EXPIRED "+cert.NotAfter.UTC().Format(time.RFC3339))
	} else {
		notes = append(notes, "expires "+cert.NotAfter.UTC().Format(time.RFC3339))
	}

	return TLSHop{
		Domain:         domain,
		Classification: classification,
		Issuer:         issuer,
		Subject:        cert.Subject.CommonName,
		SANs:           slices.Clone(cert.DNSNames),
		SANMatch:       sanMatch,
		NotAfter:       cert.NotAfter.UTC(),
		Expired:        expired,
		OK:             ok,
		Message:        strings.Join(notes, ", "),
	}
}
