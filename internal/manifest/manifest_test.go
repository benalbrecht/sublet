package manifest

import (
	"os"
	"path/filepath"
	"strings"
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

func TestCommandAndEntrypointComposeSemantics(t *testing.T) {
	m, err := Parse([]byte(`
app = "cmdapp"
domains = ["cmd.example.com"]
[deploy]
release = ["/app", "migrate", "--strict"]
release_entrypoint = ""
release_volumes = ["mig:/mig"]
[web]
port = 8080
command = "node 'server main.js' --flag"
entrypoint = "/usr/bin/env"
volumes = ["data:/data"]
[workers.bg]
command = ["/app", "worker"]
[workers.ep_only]
entrypoint = ["/app", "serve-bg"]
[cron.tick]
schedule = "0 * * * *"
command = "echo \"hello world\""
[addons.cache]
image = "docker.io/library/redis:7-alpine"
command = "redis-server --appendonly yes"
entrypoint = []
`))
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	if got := m.Deploy.Release.Args(); len(got) != 3 || got[0] != "/app" || got[1] != "migrate" || got[2] != "--strict" {
		t.Fatalf("unexpected release argv: %v", got)
	}
	if !m.Deploy.ReleaseEntrypoint.IsCleared() {
		t.Fatalf("expected release_entrypoint cleared, got %+v", m.Deploy.ReleaseEntrypoint)
	}
	if vols := m.EffectiveReleaseVolumes(); len(vols) != 1 || vols[0].Name != "mig" {
		t.Fatalf("expected release_volumes override [mig], got %+v", vols)
	}
	if got := m.Web.Command.Args(); len(got) != 3 || got[0] != "node" || got[1] != "server main.js" || got[2] != "--flag" {
		t.Fatalf("unexpected web word-split argv: %v", got)
	}
	if !m.Web.Entrypoint.IsSet() || m.Web.Entrypoint.IsCleared() || len(m.Web.Entrypoint.Args()) != 1 || m.Web.Entrypoint.Args()[0] != "/usr/bin/env" {
		t.Fatalf("unexpected web entrypoint: %+v", m.Web.Entrypoint)
	}
	if got := m.Workers["bg"].Command.Args(); len(got) != 2 || got[0] != "/app" || got[1] != "worker" {
		t.Fatalf("unexpected worker argv: %v", got)
	}
	if m.Workers["bg"].Entrypoint.IsSet() {
		t.Fatalf("expected omitted worker entrypoint to remain unset, got %+v", m.Workers["bg"].Entrypoint)
	}
	if got := m.Workers["ep_only"].Entrypoint.Args(); len(got) != 2 || got[0] != "/app" || got[1] != "serve-bg" {
		t.Fatalf("unexpected ep_only worker entrypoint: %v", got)
	}
	if got := m.Cron["tick"].Command.Args(); len(got) != 2 || got[0] != "echo" || got[1] != "hello world" {
		t.Fatalf("unexpected cron word-split argv: %v", got)
	}
	if got := m.Addons["cache"].Command.Args(); len(got) != 3 || got[0] != "redis-server" || got[1] != "--appendonly" || got[2] != "yes" {
		t.Fatalf("unexpected addon command argv: %v", got)
	}
	if !m.Addons["cache"].Entrypoint.IsCleared() {
		t.Fatalf("expected addon entrypoint=[] to clear, got %+v", m.Addons["cache"].Entrypoint)
	}

	// Empty release_volumes = [] explicitly mounts zero volumes rather than falling back to web.volumes.
	mEmptyRelVols, err := Parse([]byte(`
app = "cmdapp"
domains = ["cmd.example.com"]
[deploy]
release = "migrate"
release_volumes = []
[web]
port = 8080
volumes = ["data:/data"]
`))
	if err != nil {
		t.Fatalf("Parse empty release_volumes: %v", err)
	}
	if got := mEmptyRelVols.EffectiveReleaseVolumes(); len(got) != 0 {
		t.Fatalf("expected explicit release_volumes=[] to mount 0 volumes, got %+v", got)
	}

	// Reject empty array, non-string array element, empty executable, unterminated quotes, and control characters.
	badManifests := []string{
		"app = \"x\"\ndomains = [\"x.example.com\"]\n[deploy]\nrelease = []\n[web]\nport = 8080\n",
		"app = \"x\"\ndomains = [\"x.example.com\"]\n[deploy]\nrelease = [123]\n[web]\nport = 8080\n",
		"app = \"x\"\ndomains = [\"x.example.com\"]\n[deploy]\nrelease = [\"\", \"arg\"]\n[web]\nport = 8080\n",
		"app = \"x\"\ndomains = [\"x.example.com\"]\n[workers.w]\ncommand = [\"/app\", \"bad\\nline\"]\n[web]\nport = 8080\n",
		"app = \"x\"\ndomains = [\"x.example.com\"]\n[web]\nport = 8080\ncommand = \"echo 'unterminated\"\n",
		"app = \"x\"\ndomains = [\"x.example.com\"]\n[web]\nport = 8080\nentrypoint = \"echo \\\"unterminated\"\n",
		"app = \"x\"\ndomains = [\"x.example.com\"]\n[workers.w]\nentrypoint = \"\"\n[web]\nport = 8080\n",
	}
	for i, raw := range badManifests {
		if _, err := Parse([]byte(raw)); err == nil {
			t.Errorf("case %d unexpectedly succeeded:\n%s", i, raw)
		}
	}
}

func TestSplitCommandArgs(t *testing.T) {
	cases := []struct {
		name    string
		in      string
		want    []string
		wantErr bool
	}{
		{name: "empty", in: "   \t ", want: nil},
		{name: "simple", in: "node server.js --port 3000", want: []string{"node", "server.js", "--port", "3000"}},
		{name: "hash literal", in: "echo #not-a-comment", want: []string{"echo", "#not-a-comment"}},
		{name: "dollar literal", in: `sh -c "echo $PORT"`, want: []string{"sh", "-c", "echo $PORT"}},
		{name: "empty quoted tokens", in: `cmd "" '' arg`, want: []string{"cmd", "", "", "arg"}},
		{name: "unquoted backslash", in: `echo foo\ bar a\b`, want: []string{"echo", "foo bar", "ab"}},
		{name: "posix double-quote escapes", in: "grep -E \"a\\b\" \"a\\\"b\\\\c\\$d\\`e\"", want: []string{"grep", "-E", `a\b`, "a\"b\\c$d`e"}},
		{name: "single quote literal", in: `echo 'a\b "c" $PORT'`, want: []string{"echo", `a\b "c" $PORT`}},
		{name: "adjacent concat", in: `--flag="hello world" 'a'"b"c`, want: []string{"--flag=hello world", "abc"}},
		{name: "unterminated single", in: "echo 'oops", wantErr: true},
		{name: "unterminated double", in: `echo "oops`, wantErr: true},
		{name: "trailing backslash", in: `echo oops\`, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := SplitCommandArgs(tc.in)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error for %q, got %#v", tc.in, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("SplitCommandArgs(%q): %v", tc.in, err)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("SplitCommandArgs(%q) = %#v, want %#v", tc.in, got, tc.want)
			}
			for i := range tc.want {
				if got[i] != tc.want[i] {
					t.Fatalf("SplitCommandArgs(%q)[%d] = %q, want %q", tc.in, i, got[i], tc.want[i])
				}
			}
		})
	}
}

func TestVolumeOwnershipConflictValidation(t *testing.T) {
	// Conflicting uid between web and worker must fail validation.
	if _, err := Parse([]byte(`
app = "volc"
domains = ["volc.example.com"]
[web]
port = 8080
volumes = ["shared:/data:uid=1000,gid=1000"]
[workers.bg]
command = "work"
volumes = ["shared:/data:uid=2000,gid=1000"]
`)); err == nil || !strings.Contains(err.Error(), "conflicting uid") {
		t.Fatalf("expected conflicting uid error, got: %v", err)
	}

	// Conflicting gid between web and deploy.release_volumes must fail validation.
	if _, err := Parse([]byte(`
app = "volc"
domains = ["volc.example.com"]
[deploy]
release = "migrate"
release_volumes = ["shared:/data:gid=2000"]
[web]
port = 8080
volumes = ["shared:/data:gid=1000"]
`)); err == nil || !strings.Contains(err.Error(), "conflicting gid") {
		t.Fatalf("expected conflicting gid error, got: %v", err)
	}

	// Conflicting addon images for an addon-only volume must fail validation.
	if _, err := Parse([]byte(`
app = "volc"
domains = ["volc.example.com"]
[web]
port = 8080
[addons.a]
image = "docker.io/library/redis:7-alpine"
volumes = ["cache:/data"]
[addons.b]
image = "docker.io/library/postgres:16-alpine"
volumes = ["cache:/data"]
`)); err == nil || !strings.Contains(err.Error(), "conflicting addon images") {
		t.Fatalf("expected conflicting addon images error, got: %v", err)
	}

	// Matching explicit uid/gid across consumers must succeed.
	if _, err := Parse([]byte(`
app = "volc"
domains = ["volc.example.com"]
[web]
port = 8080
volumes = ["shared:/data:uid=1000,gid=1000"]
[workers.bg]
command = "work"
volumes = ["shared:/mnt/data:uid=1000"]
`)); err != nil {
		t.Fatalf("expected matching uid/gid to succeed, got: %v", err)
	}
}

func TestManifestRejectsDisallowedImageRefs(t *testing.T) {
	badImages := []string{
		"dir:/tmp/evil",
		"oci-archive:/tmp/evil.tar",
		"containers-storage:localhost/sublet-other:v1",
		"docker://ghcr.io/org/app:v1",
		"localhost/sublet-other:v1",
		"localhost/sublet-demo:v1",
	}
	for _, img := range badImages {
		raw := "app = \"demo\"\ndomains = [\"demo.example.com\"]\n[build]\nimage = \"" + img + "\"\n[web]\nport = 8080\n"
		if _, err := Parse([]byte(raw)); err == nil {
			t.Errorf("expected build.image=%q to be rejected", img)
		}
		addonRaw := "app = \"demo\"\ndomains = [\"demo.example.com\"]\n[web]\nport = 8080\n[addons.db]\nimage = \"" + img + "\"\n"
		if _, err := Parse([]byte(addonRaw)); err == nil {
			t.Errorf("expected addons.db.image=%q to be rejected", img)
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

func TestHealthcheckAllowRedirectDefaultAndToggle(t *testing.T) {
	base := "app = \"demo\"\ndomains = [\"demo.example.com\"]\n[web]\nport = 8080\n"
	m, err := Parse([]byte(base))
	if err != nil {
		t.Fatalf("Parse default failed: %v", err)
	}
	if !m.Web.HealthcheckAllowsRedirect() {
		t.Fatal("HealthcheckAllowsRedirect() = false, want true by default")
	}

	strict, err := Parse([]byte(base + "healthcheck_allow_redirect = false\n"))
	if err != nil {
		t.Fatalf("Parse strict failed: %v", err)
	}
	if strict.Web.HealthcheckAllowsRedirect() {
		t.Fatal("HealthcheckAllowsRedirect() = true, want false when explicitly disabled")
	}

	explicitTrue, err := Parse([]byte(base + "healthcheck_allow_redirect = true\n"))
	if err != nil {
		t.Fatalf("Parse explicit true failed: %v", err)
	}
	if !explicitTrue.Web.HealthcheckAllowsRedirect() {
		t.Fatal("HealthcheckAllowsRedirect() = false, want true when explicitly enabled")
	}
}

func TestActionableValidationErrors(t *testing.T) {
	t.Run("host bind mounts", func(t *testing.T) {
		for _, spec := range []string{
			"./config:/etc/app",
			"/etc/caddy/Caddyfile:/etc/caddy/Caddyfile",
			"~/data:/data",
			"sub/dir:/data",
			"../other:/data",
		} {
			_, err := ParseVolume(spec)
			if err == nil {
				t.Fatalf("ParseVolume(%q) succeeded, want error", spec)
			}
			if !strings.Contains(err.Error(), "host bind mounts are not supported") ||
				!strings.Contains(err.Error(), "use a named volume (<name>:<container_path>[:uid=U,gid=G])") {
				t.Errorf("ParseVolume(%q) error = %q, want host bind mount hint", spec, err.Error())
			}
		}
	})

	t.Run("empty entrypoint array vs command array", func(t *testing.T) {
		_, err := Parse([]byte("app = \"demo\"\ndomains = [\"demo.example.com\"]\n[web]\nport = 8080\nentrypoint = [\"\"]\n"))
		if err == nil {
			t.Fatal("expected error for entrypoint = [\"\"]")
		}
		if !strings.Contains(err.Error(), "entrypoint = []") || !strings.Contains(err.Error(), "entrypoint = \"\"") {
			t.Errorf("entrypoint = [\"\"] error = %q, want entrypoint clear hint", err.Error())
		}

		_, err = Parse([]byte("app = \"demo\"\ndomains = [\"demo.example.com\"]\n[web]\nport = 8080\ncommand = [\"\"]\n"))
		if err == nil {
			t.Fatal("expected error for command = [\"\"]")
		}
		if strings.Contains(err.Error(), "entrypoint = []") || strings.Contains(err.Error(), "[]") {
			t.Errorf("command = [\"\"] error = %q, should not suggest []", err.Error())
		}
	})

	t.Run("multiline env values", func(t *testing.T) {
		cases := []struct {
			name string
			toml string
		}{
			{
				name: "app env LF",
				toml: "app = \"demo\"\ndomains = [\"demo.example.com\"]\n[env]\nKEY = \"line1\\nline2\"\n[web]\nport = 8080\n",
			},
			{
				name: "app env CR",
				toml: "app = \"demo\"\ndomains = [\"demo.example.com\"]\n[env]\nKEY = \"line1\\rline2\"\n[web]\nport = 8080\n",
			},
			{
				name: "addon env LF",
				toml: "app = \"demo\"\ndomains = [\"demo.example.com\"]\n[web]\nport = 8080\n[addons.db]\nimage = \"postgres:16\"\n[addons.db.env]\nCONF = \"a\\nb\"\n",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				_, err := Parse([]byte(tc.toml))
				if err == nil {
					t.Fatal("expected error for multiline env value")
				}
				if !strings.Contains(err.Error(), "multiline environment values") {
					t.Errorf("error = %q, want multiline environment values message", err.Error())
				}
			})
		}
	})
}

func TestParseAddonSecretEnv(t *testing.T) {
	// Valid: same-name, remapped, and sharing a secret key with app [env] are allowed.
	m, err := Parse([]byte(`
app = "demo"
domains = ["demo.example.com"]
[env]
SHARED = "app-val"
[web]
port = 8080
[addons.db]
image = "docker.io/library/postgres:16-alpine"
env = { POSTGRES_USER = "app" }
secret_env = { POSTGRES_PASSWORD = "DB_PASSWORD", OTHER = "SHARED" }
`))
	if err != nil {
		t.Fatalf("Parse valid addon secret_env: %v", err)
	}
	if got := m.Addons["db"].SecretEnv["POSTGRES_PASSWORD"]; got != "DB_PASSWORD" {
		t.Fatalf("SecretEnv[POSTGRES_PASSWORD] = %q, want DB_PASSWORD", got)
	}

	cases := []struct {
		name    string
		toml    string
		wantSub string
	}{
		{
			name:    "invalid target key",
			toml:    "app = \"demo\"\ndomains = [\"demo.example.com\"]\n[web]\nport = 8080\n[addons.db]\nimage = \"postgres:16\"\nsecret_env = { \"bad-key\" = \"DB_PASSWORD\" }\n",
			wantSub: "addons.db.secret_env.bad-key",
		},
		{
			name:    "invalid source secret key",
			toml:    "app = \"demo\"\ndomains = [\"demo.example.com\"]\n[web]\nport = 8080\n[addons.db]\nimage = \"postgres:16\"\nsecret_env = { POSTGRES_PASSWORD = \"bad-secret\" }\n",
			wantSub: "addons.db.secret_env.POSTGRES_PASSWORD",
		},
		{
			name:    "collision with addon.env",
			toml:    "app = \"demo\"\ndomains = [\"demo.example.com\"]\n[web]\nport = 8080\n[addons.db]\nimage = \"postgres:16\"\nenv = { POSTGRES_PASSWORD = \"plain\" }\nsecret_env = { POSTGRES_PASSWORD = \"DB_PASSWORD\" }\n",
			wantSub: "conflicts with addons.db.env.POSTGRES_PASSWORD",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse([]byte(tc.toml))
			if err == nil {
				t.Fatal("expected error, got nil")
			}
			if !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tc.wantSub)
			}
		})
	}
}

func TestParseAddonHealthcheck(t *testing.T) {
	t.Parallel()

	mArr, err := Parse([]byte(`
app = "demo"
domains = ["demo.example.com"]
[web]
port = 8080
[addons.db]
image = "docker.io/library/postgres:16-alpine"
healthcheck = ["pg_isready", "-h", "127.0.0.1", "-U", "postgres"]
`))
	if err != nil {
		t.Fatalf("Parse array healthcheck: %v", err)
	}
	want := []string{"pg_isready", "-h", "127.0.0.1", "-U", "postgres"}
	if got := mArr.Addons["db"].Healthcheck.Args(); strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("array healthcheck = %v, want %v", got, want)
	}

	mStr, err := Parse([]byte(`
app = "demo"
domains = ["demo.example.com"]
[web]
port = 8080
[addons.db]
image = "docker.io/library/postgres:16-alpine"
healthcheck = "pg_isready -h 127.0.0.1 -U postgres"
`))
	if err != nil {
		t.Fatalf("Parse string healthcheck: %v", err)
	}
	if got := mStr.Addons["db"].Healthcheck.Args(); strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("string healthcheck = %v, want %v", got, want)
	}

	if _, err := Parse([]byte("app = \"demo\"\ndomains = [\"demo.example.com\"]\n[web]\nport = 8080\n[addons.db]\nimage = \"postgres:16\"\nhealthcheck = [\"\"]\n")); err == nil || strings.Contains(err.Error(), "entrypoint") {
		t.Fatalf("expected non-entrypoint error for healthcheck = [\"\"], got: %v", err)
	}
	if _, err := Parse([]byte("app = \"demo\"\ndomains = [\"demo.example.com\"]\n[web]\nport = 8080\n[addons.db]\nimage = \"postgres:16\"\nhealthcheck = [\"pg_isready\", \"bad\\narg\"]\n")); err == nil {
		t.Fatal("expected control-char rejection in addon healthcheck")
	}
}

func TestParseByteSize(t *testing.T) {
	t.Parallel()
	valid := []struct {
		in   string
		want int64
	}{
		{"1", 1},
		{"512B", 512},
		{"10K", 10 << 10},
		{"10KB", 10 << 10},
		{"10KiB", 10 << 10},
		{"10M", 10 << 20},
		{"10MB", 10 << 20},
		{"10MiB", 10 << 20},
		{"1G", 1 << 30},
		{"1GB", 1 << 30},
		{"1GiB", 1 << 30},
		{" 50 MiB ", 50 << 20},
	}
	for _, tc := range valid {
		got, err := ParseByteSize(tc.in)
		if err != nil {
			t.Fatalf("ParseByteSize(%q): %v", tc.in, err)
		}
		if got != tc.want {
			t.Fatalf("ParseByteSize(%q) = %d, want %d", tc.in, got, tc.want)
		}
	}

	invalid := []string{
		"",
		"   ",
		"0",
		"0B",
		"-10MB",
		"999999999999GB",
		"9223372036854775808", // MaxInt64 + 1
		"10MB\n",
		"1.5MB",
		"abc",
	}
	for _, in := range invalid {
		if got, err := ParseByteSize(in); err == nil {
			t.Fatalf("ParseByteSize(%q) = %d, want error", in, got)
		}
	}
}
