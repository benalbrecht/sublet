package tlsconfig

import (
	"cmp"
	"crypto/x509"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

const certWarnWindow = 14 * 24 * time.Hour

// StatusReport summarizes the host's active Traefik TLS configuration and readable certificates.
type StatusReport struct {
	Mode               string     `json:"mode"`
	Challenge          string     `json:"challenge,omitempty"`
	DNSProvider        string     `json:"dns_provider,omitempty"`
	Staging            bool       `json:"staging,omitzero"`
	CAServer           string     `json:"ca_server,omitempty"`
	Email              string     `json:"email,omitempty"`
	RedirectHTTP       bool       `json:"redirect_http"`
	StoragePath        string     `json:"storage_path,omitempty"`
	StorageReadable    *bool      `json:"storage_readable,omitempty"`
	StorageNote        string     `json:"storage_note,omitempty"`
	EnvFilePresent     *bool      `json:"env_file_present,omitempty"`
	EnvFileNote        string     `json:"env_file_note,omitempty"`
	InternalTLSManaged bool       `json:"internal_tls_managed,omitzero"`
	Certificates       []CertInfo `json:"certificates,omitempty"`
}

// CertInfo describes one certificate discovered from ACME storage or PEM files.
type CertInfo struct {
	Source       string    `json:"source"` // "acme" or "file"
	Path         string    `json:"path"`
	Domain       string    `json:"domain"`
	SANs         []string  `json:"sans,omitempty"`
	Issuer       string    `json:"issuer,omitempty"`
	NotAfter     time.Time `json:"not_after"`
	Expired      bool      `json:"expired,omitzero"`
	ExpiringSoon bool      `json:"expiring_soon,omitzero"`
}

// Status inspects Traefik's static config, _internal/tls.yml, certs dir, and ACME storage
// in a strictly read-only, privilege-aware manner (EACCES on 0600 files degrades cleanly).
func (m *Manager) Status() (*StatusReport, error) {
	raw, err := os.ReadFile(m.configPath())
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", m.configPath(), err)
	}
	var cfg staticConfigCheck
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("parse %s: %w", m.configPath(), err)
	}

	rep := &StatusReport{
		Mode:         "self-signed",
		RedirectHTTP: hasWebRedirect(&cfg),
	}

	if intRaw, err := os.ReadFile(m.internalTLSPath()); err == nil {
		rep.InternalTLSManaged = IsManagedInternalTLS(intRaw)
		rep.Mode = "wildcard"
	} else if errors.Is(err, os.ErrPermission) {
		rep.Mode = "wildcard"
	}

	if ws, ok := cfg.EntryPoints["websecure"]; ok && ws.HTTP != nil && ws.HTTP.TLS != nil {
		if resName := strings.TrimSpace(ws.HTTP.TLS.CertResolver); resName != "" {
			if res, exists := cfg.Resolvers[resName]; exists && res.ACME != nil {
				m.populateACMEStatus(rep, res.ACME)
			}
		}
	}

	m.inspectCertFiles(rep)
	return rep, nil
}

func isLetsEncryptStagingCA(caServer string) bool {
	ca := strings.TrimSpace(caServer)
	if ca == "" {
		return false
	}
	if strings.EqualFold(ca, LetsEncryptStagingCA) {
		return true
	}
	lower := strings.ToLower(ca)
	return strings.Contains(lower, "acme-staging") && strings.Contains(lower, "letsencrypt")
}

func hasWebRedirect(cfg *staticConfigCheck) bool {
	web, ok := cfg.EntryPoints["web"]
	if !ok || web.HTTP == nil || web.HTTP.Redirections == nil || web.HTTP.Redirections.EntryPoint == nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(web.HTTP.Redirections.EntryPoint.To), "websecure")
}

func (m *Manager) populateACMEStatus(rep *StatusReport, acme *staticACMECheck) {
	rep.Mode = "acme"
	rep.Email = strings.TrimSpace(acme.Email)
	rep.CAServer = strings.TrimSpace(acme.CAServer)
	rep.Staging = isLetsEncryptStagingCA(rep.CAServer)
	rep.StoragePath = strings.TrimSpace(acme.Storage)

	switch {
	case acme.DNSChallenge != nil:
		rep.Challenge = "dns"
		rep.DNSProvider = strings.TrimSpace(acme.DNSChallenge.Provider)
		m.inspectEnvFileStatus(rep)
	case acme.TLSChallenge != nil:
		rep.Challenge = "tls"
	case acme.HTTPChallenge != nil:
		rep.Challenge = "http"
	}

	if rep.StoragePath != "" {
		m.inspectACMEStorage(rep, rep.StoragePath)
	}
}

func (m *Manager) inspectEnvFileStatus(rep *StatusReport) {
	_, err := os.Stat(m.envPath())
	switch {
	case err == nil:
		rep.EnvFilePresent = new(true)
	case errors.Is(err, os.ErrPermission):
		rep.EnvFileNote = "requires root"
	case errors.Is(err, os.ErrNotExist):
		rep.EnvFilePresent = new(false)
		rep.EnvFileNote = "missing"
	default:
		rep.EnvFileNote = err.Error()
	}
}

func (m *Manager) inspectACMEStorage(rep *StatusReport, storagePath string) {
	raw, err := os.ReadFile(storagePath)
	if err != nil {
		rep.StorageReadable = new(false)
		switch {
		case errors.Is(err, os.ErrPermission):
			rep.StorageNote = "requires root"
		case errors.Is(err, os.ErrNotExist):
			rep.StorageNote = "not yet created"
		default:
			rep.StorageNote = err.Error()
		}
		return
	}
	rep.StorageReadable = new(true)
	if len(strings.TrimSpace(string(raw))) == 0 {
		return
	}
	certs, err := ParseACMEStorageCerts(storagePath, raw, m.now())
	if err != nil {
		rep.StorageNote = err.Error()
		return
	}
	rep.Certificates = append(rep.Certificates, certs...)
}

func (m *Manager) inspectCertFiles(rep *StatusReport) {
	entries, err := os.ReadDir(m.certsDir())
	if err != nil {
		return
	}
	now := m.now()
	for _, ent := range entries {
		if ent.IsDir() {
			continue
		}
		name := ent.Name()
		if !strings.HasSuffix(name, ".crt") && !strings.HasSuffix(name, ".pem") {
			continue
		}
		p := filepath.Join(m.certsDir(), name)
		raw, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		cert := parseFirstPEMCert(raw)
		if cert == nil {
			continue
		}
		rep.Certificates = append(rep.Certificates, certInfoFromX509("file", p, certPrimaryName(cert), cert, now))
	}
}

// ParseACMEStorageCerts parses Traefik's acme*.json certificate entries without ever returning key material.
func ParseACMEStorageCerts(storagePath string, raw []byte, now time.Time) ([]CertInfo, error) {
	if now.IsZero() {
		now = time.Now()
	}
	var store map[string]struct {
		Certificates []struct {
			Domain struct {
				Main string   `json:"main"`
				SANs []string `json:"sans"`
			} `json:"domain"`
			Certificate string `json:"certificate"`
		} `json:"Certificates"`
	}
	if err := json.Unmarshal(raw, &store); err != nil {
		return nil, fmt.Errorf("parse ACME storage: %w", err)
	}
	var out []CertInfo
	for _, resolver := range slices.Sorted(maps.Keys(store)) {
		for _, entry := range store[resolver].Certificates {
			if entry.Certificate == "" {
				continue
			}
			pemBytes, err := base64.StdEncoding.DecodeString(entry.Certificate)
			if err != nil {
				continue
			}
			cert := parseFirstPEMCert(pemBytes)
			if cert == nil {
				continue
			}
			domain := cmp.Or(entry.Domain.Main, certPrimaryName(cert))
			out = append(out, certInfoFromX509("acme", storagePath, domain, cert, now))
		}
	}
	return out, nil
}

func certInfoFromX509(source, path, domain string, cert *x509.Certificate, now time.Time) CertInfo {
	expired := now.After(cert.NotAfter)
	expiringSoon := !expired && cert.NotAfter.Sub(now) < certWarnWindow
	issuer := cmp.Or(cert.Issuer.CommonName, strings.Join(cert.Issuer.Organization, ", "))
	return CertInfo{
		Source:       source,
		Path:         path,
		Domain:       domain,
		SANs:         slices.Clone(cert.DNSNames),
		Issuer:       issuer,
		NotAfter:     cert.NotAfter.UTC(),
		Expired:      expired,
		ExpiringSoon: expiringSoon,
	}
}
