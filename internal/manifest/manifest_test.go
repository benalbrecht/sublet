package manifest

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestParseMinimalAndDefaults(t *testing.T) {
	raw := `
app = "hello"
domains = ["hello.app.example.com"]

[web]
port = 8080
volumes = ["data:/data:uid=1000,gid=1000"]
`
	m, err := Parse([]byte(raw))
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	if m.EffectiveStrategy() != StrategyBlueGreen {
		t.Fatalf("expected blue-green default, got %q", m.EffectiveStrategy())
	}
	if m.Web.Healthcheck != "/" {
		t.Fatalf("expected default healthcheck '/', got %q", m.Web.Healthcheck)
	}
	if m.Build.Dockerfile != "Dockerfile" {
		t.Fatalf("expected default Dockerfile, got %q", m.Build.Dockerfile)
	}
	if m.DeployTimeoutDuration() != 30*time.Second || m.DrainTimeoutDuration() != 30*time.Second {
		t.Fatalf("unexpected default timeouts: %v / %v", m.DeployTimeoutDuration(), m.DrainTimeoutDuration())
	}
	if m.IsMultiContainer() {
		t.Fatalf("expected single-container app")
	}
	// A web-only app with a release hook stays single-container (no dedicated Podman network needed).
	mRelOnly, err := Parse([]byte("app = \"relonly\"\ndomains = [\"r.example.com\"]\n[deploy]\nrelease = \"/app migrate\"\n[web]\nport = 8080\n"))
	if err != nil {
		t.Fatalf("Parse release-only manifest failed: %v", err)
	}
	if mRelOnly.IsMultiContainer() {
		t.Fatalf("expected web+release app without addons/workers/cron to stay single-container")
	}
	if len(m.Web.ParsedVolumes) != 1 {
		t.Fatalf("expected 1 volume, got %d", len(m.Web.ParsedVolumes))
	}
	v := m.Web.ParsedVolumes[0]
	if v.Name != "data" || v.Target != "/data" || v.UID == nil || *v.UID != 1000 || v.GID == nil || *v.GID != 1000 {
		t.Fatalf("unexpected volume mount: %+v", v)
	}
}

func TestParseMultiContainer(t *testing.T) {
	raw := `
app = "myapp"
domains = ["myapp.app.example.com"]

[env]
NODE_ENV = "production"
REDIS_URL = "redis://redis:6379"

[deploy]
release = "npm run db:migrate"
strategy = "blue-green"
deploy_timeout = "45s"
drain_timeout = "15s"

[resources]
memory = "1G"
cpu = "200%"

[web]
port = 3000
healthcheck = "/healthz"
volumes = ["uploads:/app/uploads"]

[workers.default]
command = "npm run worker"
volumes = ["uploads:/app/uploads"]

[cron.cleanup]
on_calendar = "*-*-* 03:00:00"
command = "npm run cleanup"

[addons.redis]
image = "docker.io/library/redis:7-alpine"
volumes = ["redis-data:/data"]

[ingress]
max_body_size = "100MB"
internal_egress = true
`
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "sublet.toml"), []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	m, err := Load(root, "sublet.toml")
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if !m.IsMultiContainer() {
		t.Fatalf("expected multi-container app")
	}
	if !m.Ingress.InternalEgress {
		t.Fatalf("expected ingress.internal_egress = true")
	}
	if m.DeployTimeoutDuration() != 45*time.Second {
		t.Fatalf("unexpected deploy timeout: %v", m.DeployTimeoutDuration())
	}
	vols := m.AllUniqueVolumes()
	if len(vols) != 2 || vols[0].Name != "redis-data" || vols[1].Name != "uploads" {
		t.Fatalf("unexpected unique volumes: %+v", vols)
	}
	sz, err := ParseByteSize(m.Ingress.MaxBodySize)
	if err != nil || sz != 100*(1<<20) {
		t.Fatalf("unexpected max_body_size: %d, %v", sz, err)
	}
}

func TestParseRejectsAdversarialManifests(t *testing.T) {
	cases := []struct {
		name string
		toml string
	}{
		{
			name: "path traversal app name",
			toml: "app = \"../etc\"\ndomains = [\"a.example.com\"]\n[web]\nport = 8080\n",
		},
		{
			name: "yaml injection domain",
			toml: "app = \"ok\"\ndomains = [\"a.example.com\\n  evil: true\"]\n[web]\nport = 8080\n",
		},
		{
			name: "volume traversal",
			toml: "app = \"ok\"\ndomains = [\"a.example.com\"]\n[web]\nport = 8080\nvolumes = [\"../other:/data\"]\n",
		},
		{
			name: "dockerfile escape",
			toml: "app = \"ok\"\ndomains = [\"a.example.com\"]\n[build]\ndockerfile = \"../../etc/passwd\"\n[web]\nport = 8080\n",
		},
		{
			name: "unknown top-level key",
			toml: "app = \"ok\"\ndomains = [\"a.example.com\"]\nbogus = true\n[web]\nport = 8080\n",
		},
		{
			name: "both dockerfile and image",
			toml: "app = \"ok\"\ndomains = [\"a.example.com\"]\n[build]\ndockerfile = \"Dockerfile\"\nimage = \"alpine:3\"\n[web]\nport = 8080\n",
		},
		{
			name: "conflicting strategies",
			toml: "app = \"ok\"\ndomains = [\"a.example.com\"]\n[deploy]\nstrategy = \"recreate\"\n[web]\nport = 8080\nstrategy = \"blue-green\"\n",
		},
		{
			name: "invalid deploy strategy masked by web strategy",
			toml: "app = \"ok\"\ndomains = [\"a.example.com\"]\n[deploy]\nstrategy = \"bogus\"\n[web]\nport = 8080\nstrategy = \"blue-green\"\n",
		},
		{
			name: "auto_rollback false on blue-green",
			toml: "app = \"ok\"\ndomains = [\"a.example.com\"]\n[deploy]\nstrategy = \"blue-green\"\nauto_rollback = false\n[web]\nport = 8080\n",
		},
		{
			name: "invalid memory limit",
			toml: "app = \"ok\"\ndomains = [\"a.example.com\"]\n[resources]\nmemory = \"lots\"\n[web]\nport = 8080\n",
		},
		{
			name: "invalid cpu quota",
			toml: "app = \"ok\"\ndomains = [\"a.example.com\"]\n[resources]\ncpu = \"200\"\n[web]\nport = 8080\n",
		},
		{
			name: "image with spaces",
			toml: "app = \"ok\"\ndomains = [\"a.example.com\"]\n[build]\nimage = \"alpine:3 --privileged\"\n[web]\nport = 8080\n",
		},
		{
			name: "byte size overflow",
			toml: "app = \"ok\"\ndomains = [\"a.example.com\"]\n[web]\nport = 8080\n[ingress]\nmax_body_size = \"999999999999GB\"\n",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Parse([]byte(tc.toml)); err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
		})
	}
}

func TestAutoRollbackDefaultAndOverride(t *testing.T) {
	mDefault, err := Parse([]byte("app = \"ok\"\ndomains = [\"a.example.com\"]\n[deploy]\nstrategy = \"recreate\"\n[web]\nport = 8080\n"))
	if err != nil || !mDefault.EffectiveAutoRollback() {
		t.Fatalf("expected default auto_rollback=true, got (%v, %v)", mDefault, err)
	}
	mOff, err := Parse([]byte("app = \"ok\"\ndomains = [\"a.example.com\"]\n[deploy]\nstrategy = \"recreate\"\nauto_rollback = false\n[web]\nport = 8080\n"))
	if err != nil || mOff.EffectiveAutoRollback() {
		t.Fatalf("expected auto_rollback=false, got (%v, %v)", mOff, err)
	}
}

func TestParseMemoryLimitNormalization(t *testing.T) {
	valid := map[string]string{
		"512M":     "512M",
		"512MB":    "512M",
		"512MiB":   "512M",
		"2GiB":     "2G",
		"2GB":      "2G",
		"1048576":  "1048576",
		"1024B":    "1024B",
		"50%":      "50%",
		"100%":     "100%",
		"infinity": "infinity",
	}
	for in, want := range valid {
		got, err := ParseMemoryLimit(in)
		if err != nil || got != want {
			t.Errorf("ParseMemoryLimit(%q) = (%q, %v), want (%q, nil)", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "0%", "101%", "0M", "lots", "512M\nExecStart=/bin/sh"} {
		if got, err := ParseMemoryLimit(bad); err == nil {
			t.Errorf("ParseMemoryLimit(%q) unexpectedly succeeded with %q", bad, got)
		}
	}
	m, err := Parse([]byte("app = \"ok\"\ndomains = [\"a.example.com\"]\n[resources]\nmemory = \"2GiB\"\n[web]\nport = 8080\n"))
	if err != nil || m.Resources.Memory != "2G" {
		t.Fatalf("expected manifest memory normalized to 2G, got (%+v, %v)", m, err)
	}
}

func TestCommandShellAndExecForms(t *testing.T) {
	m, err := Parse([]byte(`
app = "cmdapp"
domains = ["cmd.example.com"]
[deploy]
release = ["/app", "migrate", "--strict"]
[web]
port = 8080
command = "node server.js && echo done"
[workers.bg]
command = ["/app", "worker"]
[cron.tick]
on_calendar = "hourly"
command = "echo tick"
`))
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	if got := m.Deploy.Release.ExecArgv(); len(got) != 3 || got[0] != "/app" || got[1] != "migrate" || got[2] != "--strict" {
		t.Fatalf("unexpected release argv: %v", got)
	}
	if got := m.Web.Command.ExecArgv(); len(got) != 3 || got[0] != "/bin/sh" || got[1] != "-c" || got[2] != "node server.js && echo done" {
		t.Fatalf("unexpected web shell argv: %v", got)
	}
	if got := m.Workers["bg"].Command.ExecArgv(); len(got) != 2 || got[0] != "/app" || got[1] != "worker" {
		t.Fatalf("unexpected worker argv: %v", got)
	}
	if got := m.Cron["tick"].Command.ExecArgv(); len(got) != 3 || got[0] != "/bin/sh" || got[2] != "echo tick" {
		t.Fatalf("unexpected cron shell argv: %v", got)
	}

	// Reject empty array, non-string array element, empty executable, and control characters.
	badManifests := []string{
		"app = \"x\"\ndomains = [\"x.example.com\"]\n[deploy]\nrelease = []\n[web]\nport = 8080\n",
		"app = \"x\"\ndomains = [\"x.example.com\"]\n[deploy]\nrelease = [123]\n[web]\nport = 8080\n",
		"app = \"x\"\ndomains = [\"x.example.com\"]\n[deploy]\nrelease = [\"\", \"arg\"]\n[web]\nport = 8080\n",
		"app = \"x\"\ndomains = [\"x.example.com\"]\n[workers.w]\ncommand = [\"/app\", \"bad\\nline\"]\n[web]\nport = 8080\n",
	}
	for i, raw := range badManifests {
		if _, err := Parse([]byte(raw)); err == nil {
			t.Errorf("case %d unexpectedly succeeded:\n%s", i, raw)
		}
	}
}

func TestParseTelemetryConfig(t *testing.T) {
	m, err := Parse([]byte(`
app = "obs"
domains = ["obs.example.com"]

[web]
port = 8080

[telemetry]
otlp = true
metrics_path = "/metrics"
`))
	if err != nil {
		t.Fatalf("Parse valid telemetry: %v", err)
	}
	if !m.HasTelemetry() || !m.IsMultiContainer() {
		t.Fatalf("expected HasTelemetry && IsMultiContainer, got %v/%v", m.HasTelemetry(), m.IsMultiContainer())
	}
	if m.MetricsIntervalDuration() != DefaultMetricsInterval {
		t.Fatalf("MetricsIntervalDuration = %v, want %v", m.MetricsIntervalDuration(), DefaultMetricsInterval)
	}

	mCustom, err := Parse([]byte(`
app = "obs2"
domains = ["obs2.example.com"]
[web]
port = 8080
[telemetry]
metrics_path = "/internal/metrics"
metrics_interval = "15s"
`))
	if err != nil {
		t.Fatalf("Parse metrics-only telemetry: %v", err)
	}
	if !mCustom.HasTelemetry() || mCustom.MetricsIntervalDuration() != 15*time.Second {
		t.Fatalf("unexpected custom telemetry: %+v", mCustom.Telemetry)
	}

	bad := []string{
		// Addon named "otel" conflicts with reserved telemetry alias.
		"app = \"x\"\ndomains = [\"x.example.com\"]\n[web]\nport = 8080\n[addons.otel]\nimage = \"alpine:3\"\n[telemetry]\notlp = true\n",
		// Addon named "web" conflicts with reserved web alias when metrics_path is enabled.
		"app = \"x\"\ndomains = [\"x.example.com\"]\n[web]\nport = 8080\n[addons.web]\nimage = \"alpine:3\"\n[telemetry]\nmetrics_path = \"/metrics\"\n",
		// metrics_path must start with '/'.
		"app = \"x\"\ndomains = [\"x.example.com\"]\n[web]\nport = 8080\n[telemetry]\nmetrics_path = \"metrics\"\n",
		// metrics_path rejects query/whitespace.
		"app = \"x\"\ndomains = [\"x.example.com\"]\n[web]\nport = 8080\n[telemetry]\nmetrics_path = \"/metrics?foo=1\"\n",
		// metrics_interval below 10s.
		"app = \"x\"\ndomains = [\"x.example.com\"]\n[web]\nport = 8080\n[telemetry]\nmetrics_path = \"/metrics\"\nmetrics_interval = \"5s\"\n",
		// metrics_interval above 5m.
		"app = \"x\"\ndomains = [\"x.example.com\"]\n[web]\nport = 8080\n[telemetry]\nmetrics_path = \"/metrics\"\nmetrics_interval = \"10m\"\n",
		// metrics_interval without metrics_path.
		"app = \"x\"\ndomains = [\"x.example.com\"]\n[web]\nport = 8080\n[telemetry]\notlp = true\nmetrics_interval = \"30s\"\n",
	}
	for i, raw := range bad {
		if _, err := Parse([]byte(raw)); err == nil {
			t.Errorf("bad telemetry case %d unexpectedly succeeded:\n%s", i, raw)
		}
	}
}
