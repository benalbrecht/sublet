package diagnose

import (
	"context"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"testing"
	"time"

	"github.com/benalbrecht/sublet/internal/manifest"
	"github.com/benalbrecht/sublet/internal/state"
)

func TestClassifyCertificateAndBuildTLSHop(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	cases := []struct {
		name      string
		domain    string
		cert      *x509.Certificate
		wantClass string
		wantSAN   bool
		wantExp   bool
		wantOK    bool
	}{
		{
			name:   "traefik default cert",
			domain: "app.example.com",
			cert: &x509.Certificate{
				Subject:  pkix.Name{CommonName: "TRAEFIK DEFAULT CERT"},
				Issuer:   pkix.Name{CommonName: "TRAEFIK DEFAULT CERT"},
				DNSNames: []string{"deadbeef.traefik.default"},
				NotAfter: now.Add(365 * 24 * time.Hour),
			},
			wantClass: "TRAEFIK DEFAULT CERT",
			wantSAN:   false,
			wantExp:   false,
			wantOK:    false,
		},
		{
			name:   "lets encrypt staging",
			domain: "app.example.com",
			cert: &x509.Certificate{
				Subject:  pkix.Name{CommonName: "app.example.com"},
				Issuer:   pkix.Name{CommonName: "(STAGING) Artificial Apricot R3", Organization: []string{"(STAGING) Let's Encrypt"}},
				DNSNames: []string{"app.example.com"},
				NotAfter: now.Add(90 * 24 * time.Hour),
			},
			wantClass: "Let's Encrypt Staging",
			wantSAN:   true,
			wantExp:   false,
			wantOK:    true,
		},
		{
			name:   "lets encrypt production",
			domain: "app.example.com",
			cert: &x509.Certificate{
				Subject:  pkix.Name{CommonName: "app.example.com"},
				Issuer:   pkix.Name{CommonName: "R10", Organization: []string{"Let's Encrypt"}},
				DNSNames: []string{"app.example.com"},
				NotAfter: now.Add(90 * 24 * time.Hour),
			},
			wantClass: "Let's Encrypt Production",
			wantSAN:   true,
			wantExp:   false,
			wantOK:    true,
		},
		{
			name:   "custom wildcard matching",
			domain: "api.example.com",
			cert: &x509.Certificate{
				Subject:  pkix.Name{CommonName: "*.example.com"},
				Issuer:   pkix.Name{CommonName: "Internal Root CA"},
				DNSNames: []string{"*.example.com"},
				NotAfter: now.Add(30 * 24 * time.Hour),
			},
			wantClass: "custom/wildcard",
			wantSAN:   true,
			wantExp:   false,
			wantOK:    true,
		},
		{
			name:   "custom staging CA not misclassified as LE staging",
			domain: "api.example.com",
			cert: &x509.Certificate{
				Subject:  pkix.Name{CommonName: "*.example.com"},
				Issuer:   pkix.Name{CommonName: "Acme Corp Staging Internal CA"},
				DNSNames: []string{"*.example.com"},
				NotAfter: now.Add(30 * 24 * time.Hour),
			},
			wantClass: "custom/wildcard",
			wantSAN:   true,
			wantExp:   false,
			wantOK:    true,
		},
		{
			name:   "san mismatch",
			domain: "other.example.net",
			cert: &x509.Certificate{
				Subject:  pkix.Name{CommonName: "*.example.com"},
				Issuer:   pkix.Name{CommonName: "Internal Root CA"},
				DNSNames: []string{"*.example.com"},
				NotAfter: now.Add(30 * 24 * time.Hour),
			},
			wantClass: "custom/wildcard",
			wantSAN:   false,
			wantExp:   false,
			wantOK:    false,
		},
		{
			name:   "expired cert",
			domain: "app.example.com",
			cert: &x509.Certificate{
				Subject:  pkix.Name{CommonName: "app.example.com"},
				Issuer:   pkix.Name{CommonName: "R10", Organization: []string{"Let's Encrypt"}},
				DNSNames: []string{"app.example.com"},
				NotAfter: now.Add(-time.Hour),
			},
			wantClass: "Let's Encrypt Production",
			wantSAN:   true,
			wantExp:   true,
			wantOK:    false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hop := buildTLSHop(tc.domain, tc.cert, now)
			if hop.Classification != tc.wantClass {
				t.Errorf("classification=%q want %q", hop.Classification, tc.wantClass)
			}
			if hop.SANMatch != tc.wantSAN {
				t.Errorf("san_match=%v want %v", hop.SANMatch, tc.wantSAN)
			}
			if hop.Expired != tc.wantExp {
				t.Errorf("expired=%v want %v", hop.Expired, tc.wantExp)
			}
			if hop.OK != tc.wantOK {
				t.Errorf("ok=%v want %v (msg=%q)", hop.OK, tc.wantOK, hop.Message)
			}
		})
	}
}

func TestCheckTLSSkipsInternalAndHandlesErrors(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	var probed []string
	d := &Diagnoser{
		Now: func() time.Time { return now },
		TLSProbeFunc: func(_ context.Context, domain string) (*x509.Certificate, error) {
			probed = append(probed, domain)
			if domain == "fail.example.com" {
				return nil, errors.New("connection refused")
			}
			return &x509.Certificate{
				Subject:  pkix.Name{CommonName: domain},
				Issuer:   pkix.Name{CommonName: "Pebble Intermediate CA"},
				DNSNames: []string{domain},
				NotAfter: now.Add(24 * time.Hour),
			}, nil
		},
	}
	meta := &state.Meta{App: "demo", Status: state.StatusRunning}
	m := &manifest.Manifest{
		Routes: []manifest.RouteConfig{
			{Domains: []string{"pub.example.com"}, Visibility: manifest.VisibilityPublic},
			{Domains: []string{"int.internal"}, Visibility: manifest.VisibilityInternal},
			{Domains: []string{"fail.example.com"}, Visibility: manifest.VisibilityBoth},
		},
	}
	hops := d.checkTLS(t.Context(), meta, m)
	if len(probed) != 2 || probed[0] != "pub.example.com" || probed[1] != "fail.example.com" {
		t.Fatalf("expected only public/both domains probed, got %v", probed)
	}
	if len(hops) != 2 || !hops[0].OK || hops[1].OK {
		t.Fatalf("unexpected TLS hops: %+v", hops)
	}
}
