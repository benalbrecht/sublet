//go:build linux && podman && soak

package soak_test

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

func envInt(key string, def int) int {
	if raw := strings.TrimSpace(os.Getenv(key)); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n >= 0 {
			return n
		}
	}
	return def
}

func envDuration(key string, def time.Duration) time.Duration {
	if raw := strings.TrimSpace(os.Getenv(key)); raw != "" {
		if d, err := time.ParseDuration(raw); err == nil && d > 0 {
			return d
		}
	}
	return def
}

func envSeed() int64 {
	if raw := strings.TrimSpace(os.Getenv("SOAK_SEED")); raw != "" {
		if n, err := strconv.ParseInt(raw, 10, 64); err == nil {
			return n
		}
	}
	return time.Now().UTC().UnixNano()
}

type manifestOpts struct {
	App             string
	ExtraDomains    []string
	Version         string
	Strategy        string // "blue-green" or "recreate"
	AutoRollback         bool
	WithAPIKeySecret     bool // adds API_KEY = "${secret:API_KEY}" to [env]
	WithVolume           bool
	WithFiles            bool
	WithWorker           bool
	WithCron             bool
	WithCronVolume       bool
	WithO11y             bool
	WithAddonImg         string // non-empty adds [addons.cache] running `/app addon`
	WithAddonSecretEnv   bool   // adds ADDON_TOKEN = "${secret:API_KEY}" to [addons.cache] env
	WithAddonHealthcheck bool   // adds healthcheck = ["addon-ready"] to [addons.cache]
	FailAddonHealth      bool   // overrides addon healthcheck to ["addon-fail"]
	AddonBootDelay       string // optional ADDON_BOOT_DELAY env var on [addons.cache]
	FailHealth           bool
	ReleaseHook          string // "", "release-ok", "release-fail"
	DeployTimeout        string // overrides default deploy_timeout ("20s" or "3s" when FailHealth/FailAddonHealth)
	ResourcesMemory string // non-empty renders [resources] memory = ...
	BootDelay       string // non-empty sets BOOT_DELAY env var
	ExitOnBoot      bool   // sets EXIT_ON_BOOT = "1"
	AllocMB         int    // >0 sets ALLOC_MB env var
	IgnoreSIGTERM   bool   // sets IGNORE_SIGTERM = "1"
}

func renderManifest(o manifestOpts) string {
	var b strings.Builder
	fmt.Fprintf(&b, "app = %q\n", o.App)
	doms := make([]string, 0, 1+len(o.ExtraDomains))
	doms = append(doms, fmt.Sprintf("%q", o.App+".sublet.test"))
	for _, d := range o.ExtraDomains {
		if strings.TrimSpace(d) != "" {
			doms = append(doms, fmt.Sprintf("%q", d))
		}
	}
	fmt.Fprintf(&b, "\n[[routes]]\nport = 3000\ndomains = [%s]\n\n", strings.Join(doms, ", "))
	fmt.Fprintf(&b, "[env]\nAPP_VER = %q\n", o.Version)
	if o.WithAPIKeySecret {
		fmt.Fprintf(&b, "API_KEY = \"${secret:API_KEY}\"\n")
	}
	if o.FailHealth {
		fmt.Fprintf(&b, "FAIL_HEALTH = \"1\"\n")
	}
	if o.BootDelay != "" {
		fmt.Fprintf(&b, "BOOT_DELAY = %q\n", o.BootDelay)
	}
	if o.ExitOnBoot {
		fmt.Fprintf(&b, "EXIT_ON_BOOT = \"1\"\n")
	}
	if o.AllocMB > 0 {
		fmt.Fprintf(&b, "ALLOC_MB = \"%d\"\n", o.AllocMB)
	}
	if o.IgnoreSIGTERM {
		fmt.Fprintf(&b, "IGNORE_SIGTERM = \"1\"\n")
	}
	fmt.Fprintf(&b, "\n[deploy]\nstrategy = %q\n", o.Strategy)
	if o.Strategy == "recreate" && !o.AutoRollback {
		fmt.Fprintf(&b, "auto_rollback = false\n")
	}
	switch {
	case o.DeployTimeout != "":
		fmt.Fprintf(&b, "deploy_timeout = %q\n", o.DeployTimeout)
	case o.FailHealth || o.FailAddonHealth:
		// Short timeout so intentional healthcheck failure steps finish quickly.
		fmt.Fprintf(&b, "deploy_timeout = \"3s\"\n")
	default:
		fmt.Fprintf(&b, "deploy_timeout = \"20s\"\n")
	}
	fmt.Fprintf(&b, "drain_timeout = \"5s\"\n")
	if o.ReleaseHook != "" {
		// Use exec/argv array form so FROM scratch images work without /bin/sh.
		parts := strings.Fields(o.ReleaseHook)
		quoted := make([]string, len(parts))
		for i, p := range parts {
			quoted[i] = fmt.Sprintf("%q", p)
		}
		fmt.Fprintf(&b, "release = [%s]\n", strings.Join(quoted, ", "))
	}
	if o.ResourcesMemory != "" {
		fmt.Fprintf(&b, "\n[resources]\nmemory = %q\n", o.ResourcesMemory)
	}
	fmt.Fprintf(&b, "\n[web]\nhealthcheck = \"/healthz\"\n")
	if o.WithVolume {
		fmt.Fprintf(&b, "volumes = [\"data:/data\"]\n")
	}
	if o.WithFiles {
		fmt.Fprintf(&b, "files = [\"./web.conf:/etc/soak/web.conf\"]\n")
	}
	if o.WithWorker {
		fmt.Fprintf(&b, "\n[workers.bg]\ncommand = [\"worker\"]\n")
	}
	if o.WithCron {
		fmt.Fprintf(&b, "\n[cron.tick]\nschedule = \"0 0 * * *\"\ncommand = [\"cron-check\"]\n")
		if o.WithCronVolume {
			fmt.Fprintf(&b, "volumes = [\"crondata:/cron-data\"]\n")
		}
		if o.WithFiles {
			fmt.Fprintf(&b, "files = [\"cron.conf:/etc/soak/cron.conf\"]\n")
		}
	}
	if o.WithAddonImg != "" {
		writeAddonManifestSection(&b, o)
	}
	if o.WithO11y {
		fmt.Fprintf(&b, "\n[telemetry]\notlp = true\nmetrics_path = \"/metrics\"\nmetrics_interval = \"10s\"\n")
	}
	return b.String()
}

func writeAddonManifestSection(b *strings.Builder, o manifestOpts) {
	fmt.Fprintf(b, "\n[addons.cache]\nimage = %q\ncommand = \"addon\"\n", o.WithAddonImg)
	var addonEnv []string
	if o.AddonBootDelay != "" {
		addonEnv = append(addonEnv, fmt.Sprintf("ADDON_BOOT_DELAY = %q", o.AddonBootDelay))
	}
	if o.WithAddonSecretEnv {
		addonEnv = append(addonEnv, `ADDON_TOKEN = "${secret:API_KEY}"`)
	}
	if len(addonEnv) > 0 {
		fmt.Fprintf(b, "env = { %s }\n", strings.Join(addonEnv, ", "))
	}
	if o.WithFiles {
		fmt.Fprintf(b, "files = [\"addon.conf:/etc/soak/addon.conf\"]\n")
	}
	switch {
	case o.FailAddonHealth:
		fmt.Fprintf(b, "healthcheck = [\"/app\", \"addon-fail\"]\n")
	case o.WithAddonHealthcheck:
		fmt.Fprintf(b, "healthcheck = [\"/app\", \"addon-ready\"]\n")
	}
}

func soakFilesFor(o manifestOpts) map[string][]byte {
	if !o.WithFiles {
		return nil
	}
	files := map[string][]byte{
		"web.conf": []byte(fmt.Sprintf("web-%s-%s\n", o.App, o.Version)),
	}
	if o.WithAddonImg != "" {
		files["addon.conf"] = []byte(fmt.Sprintf("addon-%s-%s\n", o.App, o.Version))
	}
	if o.WithCron {
		files["cron.conf"] = []byte(fmt.Sprintf("cron-%s-%s\n", o.App, o.Version))
	}
	return files
}

func encodeDeployStdin(rawManifest string, files map[string][]byte) (string, []string, error) {
	if len(files) == 0 {
		return rawManifest, nil, nil
	}
	b, err := json.Marshal(struct {
		Manifest []byte            `json:"manifest"`
		Files    map[string][]byte `json:"files"`
	}{
		Manifest: []byte(rawManifest),
		Files:    files,
	})
	if err != nil {
		return "", nil, err
	}
	return string(b), []string{"--bundle-stdin"}, nil
}

func checkTraefikStatus(ctx context.Context, host string, wantStatus int) error {
	client := traefikHTTPClient(host)
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+host+"/", nil)
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("GET https://%s/ failed: %w", host, err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != wantStatus {
		return fmt.Errorf("GET https://%s/ returned status=%d, want %d", host, resp.StatusCode, wantStatus)
	}
	return nil
}

func checkTraefikBody(ctx context.Context, host, wantBody string) error {
	wantBody = strings.TrimSpace(wantBody)
	client := traefikHTTPClient(host)
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+host+"/", nil)
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("GET https://%s/ failed: %w", host, err)
	}
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()
	gotBody := strings.TrimSpace(string(b))
	if resp.StatusCode != http.StatusOK || (wantBody != "" && gotBody != wantBody) {
		return fmt.Errorf("GET https://%s/ returned status=%d body=%q, want status=200 body=%q", host, resp.StatusCode, gotBody, wantBody)
	}
	return nil
}

func waitTraefikStatus(ctx context.Context, host string, wantStatus int, timeout time.Duration) error {
	client := traefikHTTPClient(host)
	deadline := time.Now().Add(timeout)
	var lastStatus int
	var lastErr error
	for time.Now().Before(deadline) && ctx.Err() == nil {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+host+"/", nil)
		resp, err := client.Do(req)
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			lastStatus = resp.StatusCode
			if resp.StatusCode == wantStatus {
				return nil
			}
		} else {
			lastErr = err
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("timed out waiting for https://%s/ status=%d (last status=%d err=%v)", host, wantStatus, lastStatus, lastErr)
}

func waitTraefikBody(ctx context.Context, host, wantBody string, timeout time.Duration) error {
	wantBody = strings.TrimSpace(wantBody)
	client := traefikHTTPClient(host)
	deadline := time.Now().Add(timeout)
	var lastStatus int
	var lastBody string
	var lastErr error
	for time.Now().Before(deadline) && ctx.Err() == nil {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+host+"/", nil)
		resp, err := client.Do(req)
		if err == nil {
			b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			lastStatus = resp.StatusCode
			lastBody = strings.TrimSpace(string(b))
			if resp.StatusCode == http.StatusOK && (wantBody == "" || lastBody == wantBody) {
				return nil
			}
		} else {
			lastErr = err
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("timed out waiting for https://%s/ body=%q (last status=%d body=%q err=%v)",
		host, wantBody, lastStatus, lastBody, lastErr)
}

func fetchDirectBody(ctx context.Context, port int) (string, error) {
	client := &http.Client{Timeout: 2 * time.Second}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/", port), nil)
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("direct GET :%d/ returned HTTP %d", port, resp.StatusCode)
	}
	return strings.TrimSpace(string(b)), nil
}

func waitDirectHealth(ctx context.Context, port int, timeout time.Duration) error {
	client := &http.Client{Timeout: 2 * time.Second}
	url := fmt.Sprintf("http://127.0.0.1:%d/healthz", port)
	deadline := time.Now().Add(timeout)
	var lastStatus int
	var lastErr error
	for time.Now().Before(deadline) && ctx.Err() == nil {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		resp, err := client.Do(req)
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			lastStatus = resp.StatusCode
			if resp.StatusCode == http.StatusOK {
				return nil
			}
		} else {
			lastErr = err
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("timed out waiting for %s (last status=%d err=%v)", url, lastStatus, lastErr)
}

// ============================================================================
// Shared Shadow State Model (used by both Hegel and Chaos suites)
// ============================================================================
