package clientcfg

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestValidateAddress(t *testing.T) {
	valid := []string{
		"paas.example.com",
		"prod",
		"my-server-01.internal",
		"192.0.2.60",
		"10.0.0.1",
		"2001:db8::1",
		"::1",
	}
	for _, addr := range valid {
		if err := ValidateAddress(addr); err != nil {
			t.Errorf("ValidateAddress(%q) unexpected error: %v", addr, err)
		}
	}

	invalid := []string{
		"",
		" ",
		" root@example.com",
		"user@paas.example.com",
		"paas.example.com:2222",
		"192.0.2.60:22",
		"-oProxyCommand=bad",
		"host name",
		"host\tname",
		"host\nname",
		"[2001:db8::1]:22",
		"fe80::1%eth0",
	}
	for _, addr := range invalid {
		if err := ValidateAddress(addr); err == nil {
			t.Errorf("ValidateAddress(%q) expected error, got nil", addr)
		}
	}
}

func TestResolvePrecedenceAndPortMatrix(t *testing.T) {
	xdgDir := t.TempDir()
	homeDir := t.TempDir()

	writeConfig := func(base, content string) {
		t.Helper()
		p := filepath.Join(base, "sublet", "config.toml")
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	writeConfig(xdgDir, `
default_host = "prod"

[hosts.prod]
address = "paas.example.com"
ssh_port = 2222

[hosts.staging]
address = "10.20.30.40"
`)

	envMap := func(m map[string]string) func(string) string {
		return func(k string) string { return m[k] }
	}
	homeFn := func() (string, error) { return homeDir, nil }

	// 1. SUBLET_NO_REMOTE=1 always forces local, overriding flag, env, and config.
	got, err := Resolve(envMap(map[string]string{
		"XDG_CONFIG_HOME":  xdgDir,
		"SUBLET_NO_REMOTE": "1",
		"SUBLET_HOST":      "prod",
	}), homeFn, new("staging"), 2200)
	if err != nil || got.Remote {
		t.Fatalf("SUBLET_NO_REMOTE=1: got=%+v err=%v, want local", got, err)
	}

	// 2. Explicit --host="" forces local, overriding SUBLET_HOST and default_host.
	got, err = Resolve(envMap(map[string]string{
		"XDG_CONFIG_HOME": xdgDir,
		"SUBLET_HOST":     "prod",
	}), homeFn, new(""), 0)
	if err != nil || got.Remote {
		t.Fatalf("--host=\"\": got=%+v err=%v, want local", got, err)
	}

	// 3. Explicit --host beats SUBLET_HOST and default_host; resolves alias + port.
	got, err = Resolve(envMap(map[string]string{
		"XDG_CONFIG_HOME": xdgDir,
		"SUBLET_HOST":     "prod",
	}), homeFn, new("staging"), 0)
	if err != nil || !got.Remote || got.Alias != "staging" || got.Address != "10.20.30.40" || got.Port != 0 || !got.ConfigExists {
		t.Fatalf("--host=staging: got=%+v err=%v", got, err)
	}
	if got.DisplayTarget() != "staging (10.20.30.40)" {
		t.Fatalf("DisplayTarget = %q", got.DisplayTarget())
	}

	// 4. --ssh-port overrides [hosts.prod].ssh_port.
	got, err = Resolve(envMap(map[string]string{
		"XDG_CONFIG_HOME": xdgDir,
	}), homeFn, new("prod"), 22022)
	if err != nil || !got.Remote || got.Address != "paas.example.com" || got.Port != 22022 {
		t.Fatalf("--ssh-port override: got=%+v err=%v", got, err)
	}

	// 5. SUBLET_HOST beats default_host and resolves alias; port from config.toml.
	got, err = Resolve(envMap(map[string]string{
		"XDG_CONFIG_HOME": xdgDir,
		"SUBLET_HOST":     "prod",
	}), homeFn, nil, 0)
	if err != nil || !got.Remote || got.Alias != "prod" || got.Address != "paas.example.com" || got.Port != 2222 {
		t.Fatalf("SUBLET_HOST=prod: got=%+v err=%v", got, err)
	}

	// 6. default_host used when flag and SUBLET_HOST are unset.
	got, err = Resolve(envMap(map[string]string{
		"XDG_CONFIG_HOME": xdgDir,
	}), homeFn, nil, 0)
	if err != nil || !got.Remote || got.Alias != "prod" || got.Address != "paas.example.com" || got.Port != 2222 {
		t.Fatalf("default_host: got=%+v err=%v", got, err)
	}

	// 7. Unknown alias falls back to verbatim hostname and keeps Alias == "" with ConfigExists == true.
	got, err = Resolve(envMap(map[string]string{
		"XDG_CONFIG_HOME": xdgDir,
	}), homeFn, new("direct.example.com"), 0)
	if err != nil || !got.Remote || got.Alias != "" || got.Input != "direct.example.com" || got.Address != "direct.example.com" || !got.ConfigExists {
		t.Fatalf("verbatim host: got=%+v err=%v", got, err)
	}
	if got.DisplayTarget() != "direct.example.com" {
		t.Fatalf("verbatim DisplayTarget = %q", got.DisplayTarget())
	}

	// 8. Missing config.toml is not an error; falls back to ~/.config when XDG_CONFIG_HOME unset.
	got, err = Resolve(envMap(map[string]string{}), homeFn, nil, 0)
	if err != nil || got.Remote || got.ConfigExists {
		t.Fatalf("missing config: got=%+v err=%v", got, err)
	}

	// Write ~/.config/sublet/config.toml to verify fallback path.
	writeConfig(filepath.Join(homeDir, ".config"), `
default_host = "box"
[hosts.box]
address = "box.internal"
`)
	got, err = Resolve(envMap(map[string]string{}), homeFn, nil, 0)
	if err != nil || !got.Remote || got.Address != "box.internal" || got.Port != 0 {
		t.Fatalf("~/.config fallback: got=%+v err=%v", got, err)
	}

	// 9. Malformed TOML and invalid address / unknown fields error cleanly.
	badXDG := t.TempDir()
	writeConfig(badXDG, `default_host = [unclosed`)
	if _, err := Resolve(envMap(map[string]string{"XDG_CONFIG_HOME": badXDG}), homeFn, nil, 0); err == nil {
		t.Fatal("expected malformed config.toml to fail")
	}

	badAddrXDG := t.TempDir()
	writeConfig(badAddrXDG, "[hosts.bad]\naddress = \"root@example.com\"\n")
	if _, err := Resolve(envMap(map[string]string{"XDG_CONFIG_HOME": badAddrXDG}), homeFn, nil, 0); err == nil || !strings.Contains(err.Error(), "user@") {
		t.Fatalf("expected user@host rejection, got %v", err)
	}

	badFieldXDG := t.TempDir()
	writeConfig(badFieldXDG, "typo_key = \"x\"\n")
	if _, err := Resolve(envMap(map[string]string{"XDG_CONFIG_HOME": badFieldXDG}), homeFn, nil, 0); err == nil || !strings.Contains(err.Error(), "unknown field") {
		t.Fatalf("expected unknown field rejection, got %v", err)
	}
}
