package backend

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
)

type recordingRunner struct {
	cmds []Cmd
	err  error
}

func (r *recordingRunner) Run(_ context.Context, cmd Cmd) (Result, error) {
	r.cmds = append(r.cmds, cmd)
	return Result{}, r.err
}

func TestRootlessBackend(t *testing.T) {
	rec := &recordingRunner{}
	b := NewRootless(RootlessConfig{
		RuntimeUID: 1002,
		HomeDir:    "/home/sublet-runtime",
		Runner:     rec,
	})

	if b.Mode() != "rootless" {
		t.Fatalf("Mode = %q, want rootless", b.Mode())
	}

	sd := b.Systemd()
	if !sd.UserMode {
		t.Fatal("expected UserMode=true")
	}
	if sd.UnitDir != "/home/sublet-runtime/.config/containers/systemd" {
		t.Fatalf("unexpected UnitDir: %q", sd.UnitDir)
	}
	if sd.TimerDir() != "/home/sublet-runtime/.config/systemd/user" {
		t.Fatalf("unexpected TimerDir: %q", sd.TimerDir())
	}
	for _, want := range []string{
		"XDG_RUNTIME_DIR=/run/user/1002",
		"HOME=/home/sublet-runtime",
		"XDG_CONFIG_HOME=/home/sublet-runtime/.config",
		"XDG_DATA_HOME=/home/sublet-runtime/.local/share",
	} {
		if !slices.Contains(sd.Env, want) {
			t.Fatalf("missing %s in %v", want, sd.Env)
		}
	}
	if !slices.Contains(sd.Env, "DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/1002/bus") {
		t.Fatalf("missing DBUS_SESSION_BUS_ADDRESS in %v", sd.Env)
	}

	// Verify SystemctlCmd and JournalctlCmd for UserMode=true and UserMode=false.
	if c := sd.SystemctlCmd("daemon-reload"); c.Name != "systemctl" || !slices.Equal(c.Args, []string{"--user", "daemon-reload"}) {
		t.Fatalf("unexpected user SystemctlCmd: %+v", c)
	}
	if c := sd.JournalctlCmd("-u", "foo"); c.Name != "journalctl" || !slices.Equal(c.Args, []string{"--user", "-u", "foo"}) {
		t.Fatalf("unexpected user JournalctlCmd: %+v", c)
	}
	sysTarget := SystemdTarget{UserMode: false}
	if c := sysTarget.SystemctlCmd("daemon-reload"); !slices.Equal(c.Args, []string{"daemon-reload"}) {
		t.Fatalf("unexpected system SystemctlCmd: %+v", c)
	}
	if c := sysTarget.JournalctlCmd("-u", "foo"); !slices.Equal(c.Args, []string{"-u", "foo"}) {
		t.Fatalf("unexpected system JournalctlCmd: %+v", c)
	}

	if got := b.UIDOffsetForApp(0); got != 0 {
		t.Fatalf("app 0 offset = %d, want 0", got)
	}
	if got := b.UIDOffsetForApp(-3); got != 0 {
		t.Fatalf("app -3 offset = %d, want 0", got)
	}
	if got := b.UIDOffsetForApp(1); got != 1 {
		t.Fatalf("app 1 offset = %d, want 1", got)
	}
	if got := b.UIDOffsetForApp(2); got != 65537 {
		t.Fatalf("app 2 offset = %d, want 65537", got)
	}

	if got := b.NetworkDirectives("hello", false); !slices.Equal(got, []string{"Network=pasta:--no-map-gw"}) {
		t.Fatalf("single-container network = %v", got)
	}
	if got := b.NetworkDirectives("myapp", true); !slices.Equal(got, []string{"Network=app_myapp_net.network"}) {
		t.Fatalf("multi-container network = %v", got)
	}
	if exists, err := b.NetworkExists(t.Context(), "myapp"); err != nil || !exists {
		t.Fatalf("NetworkExists = (%v, %v), want (true, nil)", exists, err)
	}
	rec.cmds = nil

	if err := b.ChownVolume(t.Context(), "/var/lib/sublet/apps/hello/volumes/data", 1000, 1000, 1); err != nil {
		t.Fatalf("ChownVolume failed: %v", err)
	}
	if len(rec.cmds) != 2 {
		t.Fatalf("expected 2 podman unshare commands, got %d", len(rec.cmds))
	}
	if !slices.Equal(rec.cmds[0].Args, []string{"unshare", "chown", "1001:1001", "--", "/var/lib/sublet/apps/hello/volumes/data"}) {
		t.Fatalf("unexpected chown args: %v", rec.cmds[0].Args)
	}
	if !slices.Equal(rec.cmds[1].Args, []string{"unshare", "chmod", "0700", "--", "/var/lib/sublet/apps/hello/volumes/data"}) {
		t.Fatalf("unexpected chmod args: %v", rec.cmds[1].Args)
	}

	// ChownVolume rejects invalid inputs and propagates runner errors.
	if err := b.ChownVolume(t.Context(), "", 0, 0, 1); err == nil {
		t.Fatal("expected error for empty hostPath")
	}
	if err := b.ChownVolume(t.Context(), "/tmp/x", 0, 0, 0); err == nil {
		t.Fatal("expected error for uidOffset < 1")
	}
	if err := b.ChownVolume(t.Context(), "/tmp/x", -1, 0, 1); err == nil {
		t.Fatal("expected error for negative uid")
	}
	if err := b.ChownVolume(t.Context(), "/tmp/x", 0, UIDSliceSize, 1); err == nil {
		t.Fatal("expected error for out-of-range gid")
	}
	rec.err = errors.New("boom")
	if err := b.ChownVolume(t.Context(), "/tmp/x", 0, 0, 1); err == nil {
		t.Fatal("expected runner error propagation")
	}

	buildArgs := b.BuildScopeArgs("", "")
	if !slices.Contains(buildArgs, "MemoryMax=2G") || !slices.Contains(buildArgs, "--layers") || !slices.Contains(buildArgs, "--network=pasta:--no-map-gw") {
		t.Fatalf("unexpected build args: %v", buildArgs)
	}
	if slices.Contains(buildArgs, "--uidmap") {
		t.Fatalf("native kernel overlayfs builds must not pass --uidmap: %v", buildArgs)
	}
}

func TestExecRunner(t *testing.T) {
	var r ExecRunner
	res, err := r.Run(t.Context(), Cmd{
		Name:  "sh",
		Args:  []string{"-c", "cat; echo err >&2"},
		Env:   []string{"SUBLET_TEST_VAR=1"},
		Dir:   t.TempDir(),
		Stdin: strings.NewReader("hello"),
	})
	if err != nil {
		t.Fatalf("ExecRunner.Run failed: %v", err)
	}
	if res.Stdout != "hello" || strings.TrimSpace(res.Stderr) != "err" {
		t.Fatalf("unexpected result: %+v", res)
	}

	if _, err := r.Run(t.Context(), Cmd{Name: "sh", Args: []string{"-c", "echo fail >&2; exit 2"}}); err == nil || !strings.Contains(err.Error(), "fail") {
		t.Fatalf("expected stderr in error, got %v", err)
	}
}

func TestPurgeVolumeDir(t *testing.T) {
	rec := &recordingRunner{}
	b := NewRootless(RootlessConfig{RuntimeUID: 1002, HomeDir: "/home/sublet-runtime", Runner: rec})

	for _, bad := range []string{"", "/", "relative/path"} {
		if err := b.PurgeVolumeDir(t.Context(), bad); err == nil {
			t.Fatalf("expected error for invalid path %q", bad)
		}
	}
	if err := b.PurgeVolumeDir(t.Context(), "/var/lib/sublet/apps/myapp/volumes"); err != nil {
		t.Fatalf("PurgeVolumeDir failed: %v", err)
	}
	if len(rec.cmds) != 1 || rec.cmds[0].Name != "podman" || !slices.Equal(rec.cmds[0].Args, []string{"unshare", "rm", "-rf", "--", "/var/lib/sublet/apps/myapp/volumes"}) {
		t.Fatalf("unexpected PurgeVolumeDir cmd: %+v", rec.cmds)
	}
}

func TestRemoveNetwork(t *testing.T) {
	rec := &recordingRunner{}
	b := NewRootless(RootlessConfig{RuntimeUID: 1002, HomeDir: "/home/sublet-runtime", Runner: rec})

	if err := b.RemoveNetwork(t.Context(), "../bad"); err == nil {
		t.Fatal("expected error for invalid app name")
	}

	// When network exists, RemoveNetwork runs `podman network rm -f -- app_myapp_net`.
	if err := b.RemoveNetwork(t.Context(), "myapp"); err != nil {
		t.Fatalf("RemoveNetwork failed: %v", err)
	}
	if len(rec.cmds) != 2 ||
		!slices.Equal(rec.cmds[0].Args, []string{"network", "exists", "app_myapp_net"}) ||
		!slices.Equal(rec.cmds[1].Args, []string{"network", "rm", "-f", "--", "app_myapp_net"}) {
		t.Fatalf("unexpected RemoveNetwork cmds: %+v", rec.cmds)
	}

	// When `podman network exists` returns non-zero (network absent), RemoveNetwork is a clean no-op.
	rec.cmds = nil
	rec.err = errors.New("not found")
	if err := b.RemoveNetwork(t.Context(), "myapp"); err != nil {
		t.Fatalf("expected no-op when network absent, got: %v", err)
	}
	if len(rec.cmds) != 1 {
		t.Fatalf("expected only exists check when network absent, got %+v", rec.cmds)
	}
}

func TestOneOffExecAndForceRemoveCmds(t *testing.T) {
	b := NewRootless(RootlessConfig{RuntimeUID: 1002, HomeDir: "/home/sublet-runtime"})

	// Direct interactive one-off run (`sublet run`).
	direct := b.OneOffRunCmd(OneOffRunSpec{
		App:         "solo",
		UIDOffset:   1,
		Image:       "localhost/sublet-solo:v1",
		Interactive: true,
		Env:         map[string]string{"APP_ENV": "prod", "TOKEN": "s3cr3t"},
		Secrets:     map[string]string{"DB_URL": "solo_DB_URL_deadbeef"},
		Volumes:     []VolumeBind{{HostPath: "/var/lib/sublet/apps/solo/volumes/data", ContainerPath: "/data"}},
		CmdArgs:     []string{"sh"},
	})
	if direct.Name != "podman" {
		t.Fatalf("direct Name = %q, want podman", direct.Name)
	}
	joinedDirect := strings.Join(direct.Args, " ")
	for _, want := range []string{
		"run --rm -it",
		"--uidmap 0:1:65536",
		"--gidmap 0:1:65536",
		"--network pasta:--no-map-gw",
		"-e APP_ENV=prod",
		"-e TOKEN=s3cr3t",
		"--secret solo_DB_URL_deadbeef,type=env,target=DB_URL",
		"-v /var/lib/sublet/apps/solo/volumes/data:/data",
		"localhost/sublet-solo:v1 sh",
	} {
		if !strings.Contains(joinedDirect, want) {
			t.Errorf("direct OneOffRunCmd missing %q: %v", want, direct.Args)
		}
	}

	// Systemd-wrapped release hook (`deploy.release`) on a multi-container app with cleared entrypoint.
	hook := b.OneOffRunCmd(OneOffRunSpec{
		App:            "api",
		ContainerName:  "app_api_release_1234",
		SystemdUnit:    "app_api_release_1234",
		EntrypointSet:  true,
		MultiContainer: true,
		UIDOffset:      65537,
		Image:          "localhost/sublet-api:v2",
		MemLimit:       "512M",
		CPUQuota:       "100%",
		Env:            map[string]string{"API_KEY": "super-secret-val"},
		CmdArgs:        []string{"sh", "-c", "./migrate"},
	})
	if hook.Name != "systemd-run" {
		t.Fatalf("hook Name = %q, want systemd-run", hook.Name)
	}
	joinedHook := strings.Join(hook.Args, " ")
	for _, want := range []string{
		"--unit app_api_release_1234",
		"Requires=app_api_net-network.service",
		"After=app_api_net-network.service",
		"MemoryMax=512M",
		"CPUQuota=100%",
		"-p UnsetEnvironment=" + ServiceUnsetEnvironment,
		"-- podman run --rm --name app_api_release_1234 --entrypoint ",
		"--network app_api_net",
	} {
		if !strings.Contains(joinedHook, want) {
			t.Errorf("hook OneOffRunCmd missing %q: %v", want, hook.Args)
		}
	}

	// RedactedArgs masks all env forms including after `--` in systemd-run.
	redacted := strings.Join(hook.RedactedArgs(), " ")
	if strings.Contains(redacted, "super-secret-val") || !strings.Contains(redacted, "API_KEY=[REDACTED]") {
		t.Fatalf("RedactedArgs failed to mask systemd-run env value: %s", redacted)
	}

	execCmd := b.ExecContainerCmd("app_api_web-blue", true, []string{"sh"})
	if execCmd.Name != "podman" || !slices.Equal(execCmd.Args, []string{"exec", "-it", "systemd-app_api_web-blue", "sh"}) {
		t.Fatalf("unexpected ExecContainerCmd: %+v", execCmd)
	}
	rmCmd := b.ForceRemoveContainerCmd("app_api_release_1234")
	if rmCmd.Name != "podman" || !slices.Equal(rmCmd.Args, []string{"rm", "-f", "--ignore", "--", "app_api_release_1234"}) {
		t.Fatalf("unexpected ForceRemoveContainerCmd: %+v", rmCmd)
	}
}

func TestRedactedArgsFormsAndExecRunnerRedaction(t *testing.T) {
	c := Cmd{
		Name: "systemd-run",
		Args: []string{
			"--user", "--", "podman", "run",
			"-e", "A=secret1",
			"-eB=secret2",
			"--env", "C=sec=ret3",
			"--env=D=secret4",
			"-e", "PASSTHROUGH_KEY",
			"-extra",
			"img",
		},
	}
	got := c.RedactedArgs()
	want := []string{
		"--user", "--", "podman", "run",
		"-e", "A=[REDACTED]",
		"-eB=[REDACTED]",
		"--env", "C=[REDACTED]",
		"--env=D=[REDACTED]",
		"-e", "PASSTHROUGH_KEY",
		"-extra",
		"img",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("RedactedArgs = %v, want %v", got, want)
	}

	// ExecRunner must never leak `-e` values in returned error strings.
	var r ExecRunner
	_, err := r.Run(t.Context(), Cmd{
		Name: "sh",
		Args: []string{"-c", "exit 3", "-e", "DB_PASS=never-leak-this"},
	})
	if err == nil {
		t.Fatal("expected error from sh exit 3")
	}
	if strings.Contains(err.Error(), "never-leak-this") {
		t.Fatalf("ExecRunner leaked env value in error: %v", err)
	}
	if !strings.Contains(err.Error(), "DB_PASS=[REDACTED]") {
		t.Fatalf("expected redacted placeholder in error: %v", err)
	}
}

func TestNetworkExistsFailClosed(t *testing.T) {
	t.Run("storage_lock_error_propagates", func(t *testing.T) {
		rec := &recordingRunner{err: errors.New("exit status 125: storage lock timeout")}
		b := NewRootless(RootlessConfig{RuntimeUID: 1002, HomeDir: "/home/sublet-runtime", Runner: rec})
		exists, err := b.NetworkExists(t.Context(), "myapp")
		if err == nil || exists {
			t.Fatalf("NetworkExists = (%v, %v), want (false, error)", exists, err)
		}
	})

	t.Run("nonzero_stderr_fails_closed", func(t *testing.T) {
		runner := RunnerFunc(func(_ context.Context, _ Cmd) (Result, error) {
			return Result{Stderr: "Error: database is locked\n"}, errors.New("exit status 1")
		})
		b := NewRootless(RootlessConfig{RuntimeUID: 1002, HomeDir: "/home/sublet-runtime", Runner: runner})
		exists, err := b.NetworkExists(t.Context(), "myapp")
		if err == nil || exists {
			t.Fatalf("NetworkExists = (%v, %v), want (false, error)", exists, err)
		}
	})

	t.Run("clean_exit_1_reports_absent", func(t *testing.T) {
		rec := &recordingRunner{err: errors.New("exit status 1")}
		b := NewRootless(RootlessConfig{RuntimeUID: 1002, HomeDir: "/home/sublet-runtime", Runner: rec})
		exists, err := b.NetworkExists(t.Context(), "myapp")
		if err != nil || exists {
			t.Fatalf("NetworkExists = (%v, %v), want (false, nil)", exists, err)
		}
	})
}

type RunnerFunc func(context.Context, Cmd) (Result, error)

func (f RunnerFunc) Run(ctx context.Context, cmd Cmd) (Result, error) { return f(ctx, cmd) }

func TestRootlessValidateNetworkDirectives(t *testing.T) {
	b := NewRootless(RootlessConfig{RuntimeUID: 1002, HomeDir: "/home/sublet-runtime"})

	if err := b.ValidateNetworkDirectives("hello", false, []string{"pasta:--no-map-gw"}); err != nil {
		t.Fatalf("valid single-container rejected: %v", err)
	}
	if err := b.ValidateNetworkDirectives("myapp", true, []string{"app_myapp_net.network"}); err != nil {
		t.Fatalf("valid multi-container rejected: %v", err)
	}

	cases := []struct {
		name     string
		app      string
		multi    bool
		networks []string
	}{
		{name: "invalid_app_name", app: "bad_app", multi: false, networks: []string{"pasta:--no-map-gw"}},
		{name: "empty_single", app: "hello", multi: false, networks: nil},
		{name: "empty_multi", app: "myapp", multi: true, networks: []string{}},
		{name: "blank_value", app: "hello", multi: false, networks: []string{""}},
		{name: "duplicate_single", app: "hello", multi: false, networks: []string{"pasta:--no-map-gw", "pasta:--no-map-gw"}},
		{name: "duplicate_multi", app: "myapp", multi: true, networks: []string{"app_myapp_net.network", "app_myapp_net.network"}},
		{name: "extra_pasta_flag", app: "hello", multi: false, networks: []string{"pasta:--no-map-gw,--dns=1.1.1.1"}},
		{name: "pasta_without_no_map_gw", app: "hello", multi: false, networks: []string{"pasta"}},
		{name: "wrong_order_extra", app: "myapp", multi: true, networks: []string{"pasta:--no-map-gw", "app_myapp_net.network"}},
		{name: "single_with_multi_net", app: "hello", multi: false, networks: []string{"app_hello_net.network"}},
		{name: "multi_with_pasta", app: "myapp", multi: true, networks: []string{"pasta:--no-map-gw"}},
		{name: "cross_app_network", app: "myapp", multi: true, networks: []string{"app_other_net.network"}},
		{name: "host_network", app: "hello", multi: false, networks: []string{"host"}},
		{name: "container_network", app: "hello", multi: false, networks: []string{"container:other"}},
		{name: "ns_network", app: "myapp", multi: true, networks: []string{"ns:/proc/1/ns/net"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := b.ValidateNetworkDirectives(tc.app, tc.multi, tc.networks); err == nil {
				t.Fatalf("ValidateNetworkDirectives(%q, %v, %v) = nil, want error", tc.app, tc.multi, tc.networks)
			}
		})
	}
}
