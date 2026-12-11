package main

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/benalbrecht/sublet/internal/tlsconfig"
)

type tlsCmd struct {
	ACME     tlsACMECmd     `cmd:"" help:"Enable Let's Encrypt or custom ACME TLS on Traefik (requires root)."`
	Wildcard tlsWildcardCmd `cmd:"" help:"Install a wildcard PEM certificate and private key on Traefik (requires root)."`
	Disable  tlsDisableCmd  `cmd:"" help:"Disable ACME and managed wildcard TLS, restoring self-signed defaults (requires root)."`
	Status   tlsStatusCmd   `cmd:"" help:"Show active Traefik TLS mode, challenge, and certificate status."`
}

type tlsACMECmd struct {
	Email        string   `name:"email" help:"ACME account contact email (optional; recommended for notices)."`
	Challenge    string   `name:"challenge" default:"http" enum:"http,tls,dns" help:"ACME challenge type: http, tls, or dns."`
	DNSProvider  string   `name:"dns-provider" help:"DNS-01 provider name (required when --challenge=dns)."`
	DNSResolvers []string `name:"dns-resolvers" help:"Optional DNS resolvers for DNS-01 propagation checks (repeatable)."`
	EnvFile      string   `name:"env-file" help:"Path to KEY=VALUE env file (or '-' for stdin) written to /etc/sublet/traefik.env (0600 root:root)."`
	Staging      bool     `name:"staging" help:"Use Let's Encrypt staging CA and separate acme-staging.json storage."`
	CAServer     string   `name:"ca-server" help:"Custom ACME directory URL (e.g. Pebble, Step-CA, ZeroSSL)."`
	Redirect     bool     `name:"redirect" help:"Enable automatic HTTP (:80) -> HTTPS (:443) redirect."`
	NoRedirect   bool     `name:"no-redirect" help:"Disable automatic HTTP (:80) -> HTTPS (:443) redirect."`
	DryRun       bool     `name:"dry-run" help:"Print patched traefik.yml without modifying files or restarting Traefik."`
}

type tlsWildcardCmd struct {
	Cert     string `name:"cert" required:"" help:"Path to PEM certificate (or fullchain) file."`
	Key      string `name:"key" required:"" help:"Path to PEM private key file."`
	Redirect bool   `name:"redirect" help:"Enable automatic HTTP (:80) -> HTTPS (:443) redirect."`
	DryRun   bool   `name:"dry-run" help:"Print patched traefik.yml without modifying files or restarting Traefik."`
}

type tlsDisableCmd struct {
	DryRun bool `name:"dry-run" help:"Print patched traefik.yml without modifying files or restarting Traefik."`
}

type tlsStatusCmd struct {
	JSON bool `name:"json" help:"Emit TLS status as JSON."`
}

func (c *cli) effectiveEUID() int {
	if c.geteuid != nil {
		return c.geteuid()
	}
	return os.Geteuid()
}

func (c *cli) newTLSManager() *tlsconfig.Manager {
	if c.tlsManager != nil {
		return c.tlsManager()
	}
	baseDir := c.defaultBaseDir()
	return &tlsconfig.Manager{
		ConfigPath:      cmp.Or(c.getenv("SUBLET_TRAEFIK_CONFIG"), tlsconfig.DefaultConfigPath),
		EnvPath:         cmp.Or(c.getenv("SUBLET_TRAEFIK_ENV"), tlsconfig.DefaultEnvPath),
		CertsDir:        filepath.Join(baseDir, "traefik", "certs"),
		InternalTLSPath: filepath.Join(baseDir, "traefik", "apps.d", "_internal", "tls.yml"),
		Runner:          c.runner,
		HTTPClient:      c.httpClient,
	}
}

func (c *cli) requireRootForTLS(subcmd string, dryRun bool) error {
	if dryRun {
		return nil
	}
	if c.effectiveEUID() != 0 {
		return fmt.Errorf("`sublet tls %s` requires root (re-run with sudo, or pass --dry-run to preview)", subcmd)
	}
	return nil
}

func (cmd *tlsACMECmd) Execute(ctx context.Context, c *cli) error {
	if cmd.Redirect && cmd.NoRedirect {
		return fmt.Errorf("--redirect and --no-redirect are mutually exclusive")
	}
	if err := c.requireRootForTLS("acme", cmd.DryRun); err != nil {
		return err
	}

	var envData []byte
	if cmd.EnvFile != "" {
		var err error
		if cmd.EnvFile == "-" {
			envData, err = io.ReadAll(io.LimitReader(c.stdin, (4<<20)+1))
		} else {
			envData, err = os.ReadFile(cmd.EnvFile)
		}
		if err != nil {
			return fmt.Errorf("read --env-file: %w", err)
		}
	}

	redirectHTTP := cmd.Redirect
	if cmd.Challenge == "http" && !cmd.NoRedirect {
		redirectHTTP = true
	}

	mgr := c.newTLSManager()
	res, err := mgr.ApplyACME(ctx, tlsconfig.ACMEOptions{
		Email:        cmd.Email,
		Challenge:    cmd.Challenge,
		DNSProvider:  cmd.DNSProvider,
		DNSResolvers: cmd.DNSResolvers,
		Staging:      cmd.Staging,
		CAServer:     cmd.CAServer,
		RedirectHTTP: redirectHTTP,
		EnvData:      envData,
		DryRun:       cmd.DryRun,
	})
	if err != nil {
		return err
	}
	if cmd.DryRun {
		_, _ = io.WriteString(c.stdout, res.PatchedYAML)
		return nil
	}
	modeDesc := fmt.Sprintf("ACME (%s challenge)", cmd.Challenge)
	if cmd.Staging {
		modeDesc += " [staging]"
	} else if cmd.CAServer != "" {
		modeDesc += " [custom CA]"
	}
	fmt.Fprintf(c.stdout, "TLS configured: %s (storage: %s)\n", modeDesc, res.StoragePath)
	for _, note := range res.Notes {
		fmt.Fprintf(c.stderr, "note: %s\n", note)
	}
	return nil
}

func (cmd *tlsWildcardCmd) Execute(ctx context.Context, c *cli) error {
	if err := c.requireRootForTLS("wildcard", cmd.DryRun); err != nil {
		return err
	}
	certPEM, err := os.ReadFile(cmd.Cert)
	if err != nil {
		return fmt.Errorf("read --cert %s: %w", cmd.Cert, err)
	}
	keyPEM, err := os.ReadFile(cmd.Key)
	if err != nil {
		return fmt.Errorf("read --key %s: %w", cmd.Key, err)
	}

	mgr := c.newTLSManager()
	res, err := mgr.ApplyWildcard(ctx, tlsconfig.WildcardOptions{
		CertPEM:      certPEM,
		KeyPEM:       keyPEM,
		RedirectHTTP: cmd.Redirect,
		DryRun:       cmd.DryRun,
	})
	if err != nil {
		return err
	}
	if cmd.DryRun {
		_, _ = io.WriteString(c.stdout, res.PatchedYAML)
		return nil
	}
	fmt.Fprintf(c.stdout, "TLS configured: wildcard (%s, expires %s)\n", res.CertSubject, res.CertExpiry.Format(time.RFC3339))
	return nil
}

func (cmd *tlsDisableCmd) Execute(ctx context.Context, c *cli) error {
	if err := c.requireRootForTLS("disable", cmd.DryRun); err != nil {
		return err
	}
	mgr := c.newTLSManager()
	res, err := mgr.ApplyDisable(ctx, tlsconfig.DisableOptions{DryRun: cmd.DryRun})
	if err != nil {
		return err
	}
	if cmd.DryRun {
		_, _ = io.WriteString(c.stdout, res.PatchedYAML)
		return nil
	}
	fmt.Fprintln(c.stdout, "TLS disabled: Traefik restored to self-signed default (acme*.json and traefik.env left untouched)")
	for _, note := range res.Notes {
		fmt.Fprintf(c.stderr, "note: %s\n", note)
	}
	return nil
}

func (cmd *tlsStatusCmd) Execute(_ context.Context, c *cli) error {
	fail := func(err error) error {
		if cmd.JSON {
			return writeJSONError(c, err)
		}
		return err
	}
	rep, err := c.newTLSManager().Status()
	if err != nil {
		return fail(err)
	}
	if cmd.JSON {
		return writeJSONValue(c, rep)
	}
	printTLSStatus(c.stdout, rep)
	return nil
}

func printTLSStatus(w io.Writer, rep *tlsconfig.StatusReport) {
	fmt.Fprintf(w, "Mode:          %s\n", rep.Mode)
	if rep.Challenge != "" {
		ch := rep.Challenge
		if rep.DNSProvider != "" {
			ch += " (provider=" + rep.DNSProvider + ")"
		}
		fmt.Fprintf(w, "Challenge:     %s\n", ch)
	}
	if rep.Email != "" {
		fmt.Fprintf(w, "Email:         %s\n", rep.Email)
	}
	if rep.CAServer != "" {
		label := rep.CAServer
		if rep.Staging {
			label += " (staging)"
		}
		fmt.Fprintf(w, "CA server:     %s\n", label)
	} else if rep.Mode == "acme" {
		fmt.Fprintln(w, "CA server:     Let's Encrypt production")
	}
	fmt.Fprintf(w, "HTTP redirect: %t\n", rep.RedirectHTTP)
	if rep.StoragePath != "" {
		extra := ""
		if rep.StorageReadable != nil && !*rep.StorageReadable && rep.StorageNote != "" {
			extra = " (" + rep.StorageNote + ")"
		}
		fmt.Fprintf(w, "ACME storage:  %s%s\n", rep.StoragePath, extra)
	}
	if rep.EnvFileNote != "" {
		fmt.Fprintf(w, "Env file:      %s (%s)\n", tlsconfig.DefaultEnvPath, rep.EnvFileNote)
	} else if rep.EnvFilePresent != nil && *rep.EnvFilePresent {
		fmt.Fprintf(w, "Env file:      %s (present)\n", tlsconfig.DefaultEnvPath)
	}
	if len(rep.Certificates) > 0 {
		fmt.Fprintln(w, "Certificates:")
		for _, cert := range rep.Certificates {
			state := "valid"
			switch {
			case cert.Expired:
				state = "EXPIRED"
			case cert.ExpiringSoon:
				state = "EXPIRING SOON"
			}
			sans := ""
			if len(cert.SANs) > 0 {
				sans = " [" + strings.Join(cert.SANs, ", ") + "]"
			}
			fmt.Fprintf(w, "  - %s%s (%s, issuer=%s, expires=%s, %s)\n",
				cert.Domain, sans, cert.Source, cmp.Or(cert.Issuer, "unknown"), cert.NotAfter.Format(time.RFC3339), state)
		}
	}
}
