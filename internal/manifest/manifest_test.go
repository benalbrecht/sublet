package manifest

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestParseMinimalAndDefaults(t *testing.T) {
	raw := `
app = "hello"

[[routes]]
port = 8080
domains = ["hello.app.example.com"]

[web]
volumes = ["data:/data:uid=1000,gid=1000"]
`
	m, err := Parse([]byte(raw))
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	if m.EffectiveStrategy() != StrategyRecreate {
		t.Fatalf("expected recreate default when web.volumes is set, got %q", m.EffectiveStrategy())
	}
	if m.Deploy.StrategyExplicit {
		t.Fatal("expected StrategyExplicit=false when strategy is omitted")
	}
	if m.Web.Healthcheck != "/" {
		t.Fatalf("expected default healthcheck '/', got %q", m.Web.Healthcheck)
	}
	if m.EffectiveHealthcheckPort() != 8080 {
		t.Fatalf("expected default healthcheck port 8080, got %d", m.EffectiveHealthcheckPort())
	}
	if p, ok := m.DefaultEnvPort(); !ok || p != 8080 {
		t.Fatalf("DefaultEnvPort = (%d, %v), want (8080, true)", p, ok)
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
	mRelOnly, err := Parse([]byte("app = \"relonly\"\n[deploy]\nrelease = \"/app migrate\"\n[[routes]]\nport = 8080\ndomains = [\"r.example.com\"]\n"))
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
healthcheck = "/healthz"
volumes = ["uploads:/app/uploads"]

[[routes]]
port = 3000
domains = ["myapp.app.example.com"]
max_body_size = "100MB"
visibility = "both"

[workers.default]
command = "npm run worker"
volumes = ["uploads:/app/uploads"]

[cron.cleanup]
on_calendar = "*-*-* 03:00:00"
command = "npm run cleanup"

[addons.redis]
image = "docker.io/library/redis:7-alpine"
volumes = ["redis-data:/data"]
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
	if len(m.Routes) != 1 || m.Routes[0].Visibility != VisibilityBoth {
		t.Fatalf("expected routes[0].visibility = %q, got %q", VisibilityBoth, m.Routes[0].Visibility)
	}
	if m.DeployTimeoutDuration() != 45*time.Second {
		t.Fatalf("unexpected deploy timeout: %v", m.DeployTimeoutDuration())
	}
	vols := m.AllUniqueVolumes()
	if len(vols) != 2 || vols[0].Name != "redis-data" || vols[1].Name != "uploads" {
		t.Fatalf("unexpected unique volumes: %+v", vols)
	}
	sz, err := ParseByteSize(m.Routes[0].MaxBodySize)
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
			toml: "app = \"../etc\"\n[[routes]]\nport = 8080\ndomains = [\"a.example.com\"]\n",
		},
		{
			name: "yaml injection domain",
			toml: "app = \"ok\"\n[[routes]]\nport = 8080\ndomains = [\"a.example.com\\n  evil: true\"]\n",
		},
		{
			name: "volume traversal",
			toml: "app = \"ok\"\n[[routes]]\nport = 8080\ndomains = [\"a.example.com\"]\n[web]\nvolumes = [\"../other:/data\"]\n",
		},
		{
			name: "dockerfile escape",
			toml: "app = \"ok\"\n[build]\ndockerfile = \"../../etc/passwd\"\n[[routes]]\nport = 8080\ndomains = [\"a.example.com\"]\n",
		},
		{
			name: "unknown top-level key",
			toml: "app = \"ok\"\nbogus = true\n[[routes]]\nport = 8080\ndomains = [\"a.example.com\"]\n",
		},
		{
			name: "both dockerfile and image",
			toml: "app = \"ok\"\n[build]\ndockerfile = \"Dockerfile\"\nimage = \"alpine:3\"\n[[routes]]\nport = 8080\ndomains = [\"a.example.com\"]\n",
		},
		{
			name: "conflicting strategies",
			toml: "app = \"ok\"\n[deploy]\nstrategy = \"recreate\"\n[web]\nstrategy = \"blue-green\"\n[[routes]]\nport = 8080\ndomains = [\"a.example.com\"]\n",
		},
		{
			name: "invalid deploy strategy masked by web strategy",
			toml: "app = \"ok\"\n[deploy]\nstrategy = \"bogus\"\n[web]\nstrategy = \"blue-green\"\n[[routes]]\nport = 8080\ndomains = [\"a.example.com\"]\n",
		},
		{
			name: "auto_rollback false on blue-green",
			toml: "app = \"ok\"\n[deploy]\nstrategy = \"blue-green\"\nauto_rollback = false\n[[routes]]\nport = 8080\ndomains = [\"a.example.com\"]\n",
		},
		{
			name: "invalid memory limit",
			toml: "app = \"ok\"\n[resources]\nmemory = \"lots\"\n[[routes]]\nport = 8080\ndomains = [\"a.example.com\"]\n",
		},
		{
			name: "invalid cpu quota",
			toml: "app = \"ok\"\n[resources]\ncpu = \"200\"\n[[routes]]\nport = 8080\ndomains = [\"a.example.com\"]\n",
		},
		{
			name: "image with spaces",
			toml: "app = \"ok\"\n[build]\nimage = \"alpine:3 --privileged\"\n[[routes]]\nport = 8080\ndomains = [\"a.example.com\"]\n",
		},
		{
			name: "byte size overflow",
			toml: "app = \"ok\"\n[[routes]]\nport = 8080\ndomains = [\"a.example.com\"]\nmax_body_size = \"999999999999GB\"\n",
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
	mDefault, err := Parse([]byte("app = \"ok\"\n[deploy]\nstrategy = \"recreate\"\n[[routes]]\nport = 8080\ndomains = [\"a.example.com\"]\n"))
	if err != nil || !mDefault.EffectiveAutoRollback() {
		t.Fatalf("expected default auto_rollback=true, got (%v, %v)", mDefault, err)
	}
	mOff, err := Parse([]byte("app = \"ok\"\n[deploy]\nstrategy = \"recreate\"\nauto_rollback = false\n[[routes]]\nport = 8080\ndomains = [\"a.example.com\"]\n"))
	if err != nil || mOff.EffectiveAutoRollback() {
		t.Fatalf("expected auto_rollback=false, got (%v, %v)", mOff, err)
	}
}

func TestVolumeAwareDefaultStrategy(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name         string
		toml         string
		wantStrategy Strategy
		wantExplicit bool
		wantErr      bool
	}{
		{
			name:         "stateless web defaults to blue-green",
			toml:         "app = \"ok\"\n[[routes]]\nport = 8080\ndomains = [\"a.example.com\"]\n",
			wantStrategy: StrategyBlueGreen,
			wantExplicit: false,
		},
		{
			name: "addon volume alone keeps blue-green default",
			toml: `app = "ok"
[[routes]]
port = 8080
domains = ["a.example.com"]
[addons.db]
image = "postgres:17"
volumes = ["pgdata:/var/lib/postgresql/data"]
`,
			wantStrategy: StrategyBlueGreen,
			wantExplicit: false,
		},
		{
			name: "worker volume alone keeps blue-green default",
			toml: `app = "ok"
[[routes]]
port = 8080
domains = ["a.example.com"]
[workers.bg]
command = "./worker"
volumes = ["scratch:/tmp/work"]
`,
			wantStrategy: StrategyBlueGreen,
			wantExplicit: false,
		},
		{
			name: "web volume defaults to recreate",
			toml: `app = "ok"
[[routes]]
port = 8080
domains = ["a.example.com"]
[web]
volumes = ["data:/data"]
`,
			wantStrategy: StrategyRecreate,
			wantExplicit: false,
		},
		{
			name: "deploy.release_volumes defaults to recreate",
			toml: `app = "ok"
[[routes]]
port = 8080
domains = ["a.example.com"]
[deploy]
release = "./migrate"
release_volumes = ["data:/data"]
`,
			wantStrategy: StrategyRecreate,
			wantExplicit: false,
		},
		{
			name: "omitted strategy with web volume allows auto_rollback=false",
			toml: `app = "ok"
[[routes]]
port = 8080
domains = ["a.example.com"]
[deploy]
auto_rollback = false
[web]
volumes = ["data:/data"]
`,
			wantStrategy: StrategyRecreate,
			wantExplicit: false,
		},
		{
			name: "omitted strategy without web volume rejects auto_rollback=false",
			toml: `app = "ok"
[[routes]]
port = 8080
domains = ["a.example.com"]
[deploy]
auto_rollback = false
`,
			wantErr: true,
		},
		{
			name: "explicit blue-green overrides web volume default",
			toml: `app = "ok"
[[routes]]
port = 8080
domains = ["a.example.com"]
[deploy]
strategy = "blue-green"
[web]
volumes = ["uploads:/uploads"]
`,
			wantStrategy: StrategyBlueGreen,
			wantExplicit: true,
		},
		{
			name: "explicit web.strategy recreate overrides stateless default",
			toml: `app = "ok"
[[routes]]
port = 8080
domains = ["a.example.com"]
[web]
strategy = "recreate"
`,
			wantStrategy: StrategyRecreate,
			wantExplicit: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			m, err := Parse([]byte(tc.toml))
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got strategy=%q", m.EffectiveStrategy())
				}
				return
			}
			if err != nil {
				t.Fatalf("Parse failed: %v", err)
			}
			if m.EffectiveStrategy() != tc.wantStrategy {
				t.Fatalf("EffectiveStrategy() = %q, want %q", m.EffectiveStrategy(), tc.wantStrategy)
			}
			if m.Deploy.StrategyExplicit != tc.wantExplicit {
				t.Fatalf("StrategyExplicit = %v, want %v", m.Deploy.StrategyExplicit, tc.wantExplicit)
			}
		})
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
	m, err := Parse([]byte("app = \"ok\"\n[resources]\nmemory = \"2GiB\"\n[[routes]]\nport = 8080\ndomains = [\"a.example.com\"]\n"))
	if err != nil || m.Resources.Memory != "2G" {
		t.Fatalf("expected manifest memory normalized to 2G, got (%+v, %v)", m, err)
	}
}

func TestCommandAndEntrypointComposeSemantics(t *testing.T) {
	m, err := Parse([]byte(`
app = "cmdapp"
[deploy]
release = ["/app", "migrate", "--strict"]
release_entrypoint = ""
release_volumes = ["mig:/mig"]
[[routes]]
port = 8080
domains = ["cmd.example.com"]
[web]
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
[deploy]
release = "migrate"
release_volumes = []
[[routes]]
port = 8080
domains = ["cmd.example.com"]
[web]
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
		"app = \"x\"\n[deploy]\nrelease = []\n[[routes]]\nport = 8080\ndomains = [\"x.example.com\"]\n",
		"app = \"x\"\n[deploy]\nrelease = [123]\n[[routes]]\nport = 8080\ndomains = [\"x.example.com\"]\n",
		"app = \"x\"\n[deploy]\nrelease = [\"\", \"arg\"]\n[[routes]]\nport = 8080\ndomains = [\"x.example.com\"]\n",
		"app = \"x\"\n[workers.w]\ncommand = [\"/app\", \"bad\\nline\"]\n[[routes]]\nport = 8080\ndomains = [\"x.example.com\"]\n",
		"app = \"x\"\n[[routes]]\nport = 8080\ndomains = [\"x.example.com\"]\n[web]\ncommand = \"echo 'unterminated\"\n",
		"app = \"x\"\n[[routes]]\nport = 8080\ndomains = [\"x.example.com\"]\n[web]\nentrypoint = \"echo \\\"unterminated\"\n",
		"app = \"x\"\n[workers.w]\nentrypoint = \"\"\n[[routes]]\nport = 8080\ndomains = [\"x.example.com\"]\n",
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
[[routes]]
port = 8080
domains = ["volc.example.com"]
[web]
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
[deploy]
release = "migrate"
release_volumes = ["shared:/data:gid=2000"]
[[routes]]
port = 8080
domains = ["volc.example.com"]
[web]
volumes = ["shared:/data:gid=1000"]
`)); err == nil || !strings.Contains(err.Error(), "conflicting gid") {
		t.Fatalf("expected conflicting gid error, got: %v", err)
	}

	// Conflicting addon images for an addon-only volume must fail validation.
	if _, err := Parse([]byte(`
app = "volc"
[[routes]]
port = 8080
domains = ["volc.example.com"]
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
[[routes]]
port = 8080
domains = ["volc.example.com"]
[web]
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
		raw := "app = \"demo\"\n[build]\nimage = \"" + img + "\"\n[[routes]]\nport = 8080\ndomains = [\"demo.example.com\"]\n"
		if _, err := Parse([]byte(raw)); err == nil {
			t.Errorf("expected build.image=%q to be rejected", img)
		}
		addonRaw := "app = \"demo\"\n[[routes]]\nport = 8080\ndomains = [\"demo.example.com\"]\n[addons.db]\nimage = \"" + img + "\"\n"
		if _, err := Parse([]byte(addonRaw)); err == nil {
			t.Errorf("expected addons.db.image=%q to be rejected", img)
		}
	}
}

func TestParseTelemetryConfig(t *testing.T) {
	m, err := Parse([]byte(`
app = "obs"

[[routes]]
port = 8080
domains = ["obs.example.com"]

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
	if m.EffectiveMetricsPort() != 8080 {
		t.Fatalf("EffectiveMetricsPort = %d, want 8080", m.EffectiveMetricsPort())
	}

	mCustom, err := Parse([]byte(`
app = "obs2"
[[routes]]
port = 8080
domains = ["obs2.example.com"]
[telemetry]
metrics_path = "/internal/metrics"
metrics_port = 9000
metrics_interval = "15s"
`))
	if err != nil {
		t.Fatalf("Parse metrics-only telemetry: %v", err)
	}
	if !mCustom.HasTelemetry() || mCustom.MetricsIntervalDuration() != 15*time.Second || mCustom.EffectiveMetricsPort() != 9000 {
		t.Fatalf("unexpected custom telemetry: %+v", mCustom.Telemetry)
	}

	bad := []string{
		// Addon named "otel" conflicts with reserved telemetry alias.
		"app = \"x\"\n[[routes]]\nport = 8080\ndomains = [\"x.example.com\"]\n[addons.otel]\nimage = \"alpine:3\"\n[telemetry]\notlp = true\n",
		// Addon named "web" conflicts with reserved web alias when metrics_path is enabled.
		"app = \"x\"\n[[routes]]\nport = 8080\ndomains = [\"x.example.com\"]\n[addons.web]\nimage = \"alpine:3\"\n[telemetry]\nmetrics_path = \"/metrics\"\n",
		// metrics_path must start with '/'.
		"app = \"x\"\n[[routes]]\nport = 8080\ndomains = [\"x.example.com\"]\n[telemetry]\nmetrics_path = \"metrics\"\n",
		// metrics_path rejects query/whitespace.
		"app = \"x\"\n[[routes]]\nport = 8080\ndomains = [\"x.example.com\"]\n[telemetry]\nmetrics_path = \"/metrics?foo=1\"\n",
		// metrics_interval below 10s.
		"app = \"x\"\n[[routes]]\nport = 8080\ndomains = [\"x.example.com\"]\n[telemetry]\nmetrics_path = \"/metrics\"\nmetrics_interval = \"5s\"\n",
		// metrics_interval above 5m.
		"app = \"x\"\n[[routes]]\nport = 8080\ndomains = [\"x.example.com\"]\n[telemetry]\nmetrics_path = \"/metrics\"\nmetrics_interval = \"10m\"\n",
		// metrics_interval without metrics_path.
		"app = \"x\"\n[[routes]]\nport = 8080\ndomains = [\"x.example.com\"]\n[telemetry]\notlp = true\nmetrics_interval = \"30s\"\n",
		// metrics_port without metrics_path.
		"app = \"x\"\n[[routes]]\nport = 8080\ndomains = [\"x.example.com\"]\n[telemetry]\notlp = true\nmetrics_port = 9000\n",
		// metrics_port out of range.
		"app = \"x\"\n[[routes]]\nport = 8080\ndomains = [\"x.example.com\"]\n[telemetry]\nmetrics_path = \"/metrics\"\nmetrics_port = 70000\n",
	}
	for i, raw := range bad {
		if _, err := Parse([]byte(raw)); err == nil {
			t.Errorf("bad telemetry case %d unexpectedly succeeded:\n%s", i, raw)
		}
	}
}

func TestHealthcheckAllowRedirectDefaultAndToggle(t *testing.T) {
	base := "app = \"demo\"\n[[routes]]\nport = 8080\ndomains = [\"demo.example.com\"]\n[web]\n"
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
		_, err := Parse([]byte("app = \"demo\"\n[[routes]]\nport = 8080\ndomains = [\"demo.example.com\"]\n[web]\nentrypoint = [\"\"]\n"))
		if err == nil {
			t.Fatal("expected error for entrypoint = [\"\"]")
		}
		if !strings.Contains(err.Error(), "entrypoint = []") || !strings.Contains(err.Error(), "entrypoint = \"\"") {
			t.Errorf("entrypoint = [\"\"] error = %q, want entrypoint clear hint", err.Error())
		}

		_, err = Parse([]byte("app = \"demo\"\n[[routes]]\nport = 8080\ndomains = [\"demo.example.com\"]\n[web]\ncommand = [\"\"]\n"))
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
				toml: "app = \"demo\"\n[env]\nKEY = \"line1\\nline2\"\n[[routes]]\nport = 8080\ndomains = [\"demo.example.com\"]\n",
			},
			{
				name: "app env CR",
				toml: "app = \"demo\"\n[env]\nKEY = \"line1\\rline2\"\n[[routes]]\nport = 8080\ndomains = [\"demo.example.com\"]\n",
			},
			{
				name: "addon env LF",
				toml: "app = \"demo\"\n[[routes]]\nport = 8080\ndomains = [\"demo.example.com\"]\n[addons.db]\nimage = \"postgres:16\"\n[addons.db.env]\nCONF = \"a\\nb\"\n",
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

func TestParseDeclarativeSecretsAndHardening(t *testing.T) {
	// Valid: ${secret:KEY} in top-level [env], per-role env overrides, and [addons.*].env,
	// plus read_only and cap_drop normalization.
	m, err := Parse([]byte(`
app = "demo"
[env]
SHARED = "app-val"
API_KEY = "${secret:API_KEY}"
[[routes]]
port = 8080
domains = ["demo.example.com"]
[web]
read_only = true
cap_drop = ["cap_net_raw", "all", "NET_RAW"]
env = { WEB_ONLY = "${secret:WEB_SECRET}" }
[workers.bg]
command = "work"
env = { API_KEY = "plain-override" }
[addons.db]
image = "docker.io/library/postgres:16-alpine"
read_only = true
cap_drop = ["ALL"]
env = { POSTGRES_USER = "app", POSTGRES_PASSWORD = "${secret:DB_PASSWORD}", OTHER = "${secret:SHARED}" }
`))
	if err != nil {
		t.Fatalf("Parse valid declarative secrets & hardening: %v", err)
	}
	if _, leaked := m.Env["API_KEY"]; leaked {
		t.Fatalf("secret ref must be stripped from plain m.Env: %v", m.Env)
	}
	if got := m.Addons["db"].SecretRefs["POSTGRES_PASSWORD"]; got != "DB_PASSWORD" {
		t.Fatalf("Addons[db].SecretRefs[POSTGRES_PASSWORD] = %q, want DB_PASSWORD", got)
	}
	if !m.Web.ReadOnly || !slices.Equal(m.Web.CapDrop, []string{"ALL", "NET_RAW"}) {
		t.Fatalf("web hardening = read_only:%v cap_drop:%v", m.Web.ReadOnly, m.Web.CapDrop)
	}
	// Role env merge: worker overrides top-level secret API_KEY with plain value.
	wkPlain, wkSec := m.RoleEnvAndSecrets("worker", "bg")
	if wkPlain["API_KEY"] != "plain-override" || wkSec["API_KEY"] != "" {
		t.Fatalf("worker env merge failed: plain=%v sec=%v", wkPlain, wkSec)
	}
	// Addon does NOT inherit top-level [env].
	dbPlain, dbSec := m.RoleEnvAndSecrets("addon", "db")
	if _, inherited := dbPlain["SHARED"]; inherited || dbSec["API_KEY"] != "" {
		t.Fatalf("addon unexpectedly inherited top-level env/secrets: plain=%v sec=%v", dbPlain, dbSec)
	}

	cases := []struct {
		name    string
		toml    string
		wantSub string
	}{
		{
			name:    "legacy secret_env hard migration error",
			toml:    "app = \"demo\"\n[[routes]]\nport = 8080\ndomains = [\"demo.example.com\"]\n[addons.db]\nimage = \"postgres:16\"\nsecret_env = { POSTGRES_PASSWORD = \"DB_PASSWORD\" }\n",
			wantSub: "addons.db.secret_env has been removed",
		},
		{
			name:    "partial secret interpolation rejected",
			toml:    "app = \"demo\"\n[env]\nDATABASE_URL = \"postgres://${secret:PASS}@db\"\n[[routes]]\nport = 8080\ndomains = [\"demo.example.com\"]\n",
			wantSub: "partial interpolation is not supported",
		},
		{
			name:    "invalid secret key inside ref",
			toml:    "app = \"demo\"\n[[routes]]\nport = 8080\ndomains = [\"demo.example.com\"]\n[addons.db]\nimage = \"postgres:16\"\nenv = { POSTGRES_PASSWORD = \"${secret:bad-secret}\" }\n",
			wantSub: "addons.db.env.POSTGRES_PASSWORD",
		},
		{
			name:    "unsupported cap_drop rejected",
			toml:    "app = \"demo\"\n[[routes]]\nport = 8080\ndomains = [\"demo.example.com\"]\n[web]\ncap_drop = [\"SYS_ADMIN\"]\n",
			wantSub: "unsupported capability",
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

	// Aggregated validation errors report multiple independent section errors together.
	_, aggErr := Parse([]byte(`
app = "multi"
[[routes]]
port = 8080
domains = ["a.example.com"]
[[routes]]
port = 9001
domains = ["b.example.com"]
[telemetry]
metrics_path = "/metrics"
`))
	if aggErr == nil || !strings.Contains(aggErr.Error(), "web.healthcheck_port") || !strings.Contains(aggErr.Error(), "telemetry.metrics_port") {
		t.Fatalf("expected aggregated errors for both healthcheck_port and metrics_port, got: %v", aggErr)
	}
}

func TestParseAddonHealthcheck(t *testing.T) {
	t.Parallel()

	mArr, err := Parse([]byte(`
app = "demo"
[[routes]]
port = 8080
domains = ["demo.example.com"]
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
[[routes]]
port = 8080
domains = ["demo.example.com"]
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

	if _, err := Parse([]byte("app = \"demo\"\n[[routes]]\nport = 8080\ndomains = [\"demo.example.com\"]\n[addons.db]\nimage = \"postgres:16\"\nhealthcheck = [\"\"]\n")); err == nil || strings.Contains(err.Error(), "entrypoint") {
		t.Fatalf("expected non-entrypoint error for healthcheck = [\"\"], got: %v", err)
	}
	if _, err := Parse([]byte("app = \"demo\"\n[[routes]]\nport = 8080\ndomains = [\"demo.example.com\"]\n[addons.db]\nimage = \"postgres:16\"\nhealthcheck = [\"pg_isready\", \"bad\\narg\"]\n")); err == nil {
		t.Fatal("expected control-char rejection in addon healthcheck")
	}
}

func TestParseMultiPortRoutesAndManagementPorts(t *testing.T) {
	t.Parallel()

	// Part 1: separate healthcheck_port + metrics_port (Keycloak-style).
	kc, err := Parse([]byte(`
app = "keycloak"

[web]
healthcheck = "/health/ready"
healthcheck_port = 9000

[[routes]]
port = 8080
domains = ["sso.example.com"]

[telemetry]
otlp = true
metrics_path = "/metrics"
metrics_port = 9000
`))
	if err != nil {
		t.Fatalf("Parse keycloak manifest: %v", err)
	}
	if kc.EffectiveHealthcheckPort() != 9000 || kc.EffectiveMetricsPort() != 9000 {
		t.Fatalf("effective ports = (hc=%d, metrics=%d), want (9000, 9000)", kc.EffectiveHealthcheckPort(), kc.EffectiveMetricsPort())
	}
	if !slices.Equal(kc.ContainerPorts(), []int{8080, 9000}) {
		t.Fatalf("ContainerPorts = %v, want [8080 9000]", kc.ContainerPorts())
	}
	if p, ok := kc.DefaultEnvPort(); !ok || p != 8080 {
		t.Fatalf("DefaultEnvPort = (%d, %v), want (8080, true)", p, ok)
	}

	// Part 2: multiple public HTTP routes (MinIO-style).
	minio, err := Parse([]byte(`
app = "minio"

[web]
healthcheck = "/minio/health/live"
healthcheck_port = 9000

[[routes]]
port = 9000
domains = ["s3.example.com"]
visibility = "internal"

[[routes]]
port = 9001
domains = ["console.example.com"]
max_body_size = "10MB"
`))
	if err != nil {
		t.Fatalf("Parse minio manifest: %v", err)
	}
	if minio.Routes[0].Visibility != VisibilityInternal {
		t.Fatalf("Routes[0].Visibility = %q, want %q", minio.Routes[0].Visibility, VisibilityInternal)
	}
	if minio.Routes[1].Visibility != VisibilityPublic {
		t.Fatalf("Routes[1].Visibility = %q, want %q (normalized default)", minio.Routes[1].Visibility, VisibilityPublic)
	}
	if _, err := Parse([]byte("app = \"badvis\"\n[[routes]]\nport = 8080\ndomains = [\"a.example.com\"]\nvisibility = \"private\"\n")); err == nil {
		t.Fatalf("expected error for invalid route visibility")
	}
	if !slices.Equal(minio.AllDomains(), []string{"console.example.com", "s3.example.com"}) {
		t.Fatalf("AllDomains = %v, want [console.example.com s3.example.com]", minio.AllDomains())
	}
	if !slices.Equal(minio.ContainerPorts(), []int{9000, 9001}) {
		t.Fatalf("ContainerPorts = %v, want [9000 9001]", minio.ContainerPorts())
	}
	if _, ok := minio.DefaultEnvPort(); ok {
		t.Fatalf("expected DefaultEnvPort=false for multi-port routes")
	}

	// Two routes sharing one container port still have 1 unique route port.
	shared, err := Parse([]byte(`
app = "shared"
[[routes]]
port = 8080
domains = ["a.example.com"]
[[routes]]
port = 8080
domains = ["b.example.com"]
max_body_size = "5MB"
`))
	if err != nil {
		t.Fatalf("Parse shared-port routes: %v", err)
	}
	if shared.EffectiveHealthcheckPort() != 8080 {
		t.Fatalf("shared EffectiveHealthcheckPort = %d, want 8080", shared.EffectiveHealthcheckPort())
	}
	if !slices.Equal(shared.ContainerPorts(), []int{8080}) {
		t.Fatalf("shared ContainerPorts = %v, want [8080]", shared.ContainerPorts())
	}

	// Validation errors.
	badCases := []struct {
		name string
		toml string
	}{
		{"no routes", "app = \"a\"\n"},
		{"route missing domains", "app = \"a\"\n[[routes]]\nport = 8080\n"},
		{"route missing port", "app = \"a\"\n[[routes]]\ndomains = [\"a.example.com\"]\n"},
		{"duplicate domain across routes", "app = \"a\"\n[web]\nhealthcheck_port = 8080\n[[routes]]\nport = 8080\ndomains = [\"a.example.com\"]\n[[routes]]\nport = 8081\ndomains = [\"a.example.com\"]\n"},
		{"multi-port missing healthcheck_port", "app = \"a\"\n[[routes]]\nport = 9000\ndomains = [\"a.example.com\"]\n[[routes]]\nport = 9001\ndomains = [\"b.example.com\"]\n"},
		{"multi-port missing metrics_port", "app = \"a\"\n[web]\nhealthcheck_port = 9000\n[[routes]]\nport = 9000\ndomains = [\"a.example.com\"]\n[[routes]]\nport = 9001\ndomains = [\"b.example.com\"]\n[telemetry]\nmetrics_path = \"/metrics\"\n"},
		{"invalid healthcheck_port", "app = \"a\"\n[web]\nhealthcheck_port = 70000\n[[routes]]\nport = 8080\ndomains = [\"a.example.com\"]\n"},
		{"too many routes", "app = \"a\"\n[web]\nhealthcheck_port = 8080\n" + strings.Repeat("[[routes]]\nport = 8080\ndomains = [\"x.example.com\"]\n", MaxRoutes+1)},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Parse([]byte(tc.toml)); err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
		})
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
