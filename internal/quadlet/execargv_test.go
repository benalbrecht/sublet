package quadlet

import (
	"slices"
	"strings"
	"testing"
)

func TestParseExecArgv(t *testing.T) {
	t.Parallel()
	wantHello := []string{"localhost/img:v1", "--cmd-arg", "hello world"}
	cases := []struct {
		name    string
		in      string
		want    []string
		wantErr string
	}{
		{name: "quoted space", in: `localhost/img:v1 --cmd-arg "hello world"`, want: wantHello},
		{name: "podman hex space", in: `localhost/img:v1 --cmd-arg "hello\x20world"`, want: wantHello},
		{name: "systemd space escape", in: `localhost/img:v1 --cmd-arg "hello\sworld"`, want: wantHello},
		{name: "octal space", in: `localhost/img:v1 --cmd-arg "hello\040world"`, want: wantHello},
		{name: "unquoted hex space", in: `localhost/img:v1 --cmd-arg hello\x20world`, want: wantHello},
		{
			name: "entrypoint json",
			in:   `--entrypoint "[\"/app\",\"--ep-flag\"]"`,
			want: []string{"--entrypoint", `["/app","--ep-flag"]`},
		},
		{name: "empty token", in: `cmd ""`, want: []string{"cmd", ""}},
		{name: "escaped backslash", in: `"\\path"`, want: []string{`\path`}},
		{name: "escaped quote", in: `"\"q\""`, want: []string{`"q"`}},
		{name: "single quotes are literal", in: `'hello\x20world'`, want: []string{`hello\x20world`}},
		{name: "specifier left in place", in: `--name systemd-%N`, want: []string{"--name", "systemd-%N"}},
		{name: "unicode space", in: `"hello\u0020world"`, want: []string{"hello world"}},
		{name: "unterminated quote", in: `"hello`, wantErr: "unterminated"},
		{name: "trailing backslash", in: `echo\`, wantErr: "trailing backslash"},
		{name: "truncated hex", in: `"hello\x2`, wantErr: "truncated"},
		{name: "non-hex digit", in: `"hello\x2"`, wantErr: "invalid"},
		{name: "unknown escape", in: `"foo\q"`, wantErr: "unknown systemd escape"},
		{name: "nul hex", in: `"\x00"`, wantErr: "invalid"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := ParseExecArgv(tc.in)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("ParseExecArgv(%q) error = %v, want substring %q", tc.in, err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseExecArgv(%q): %v", tc.in, err)
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("ParseExecArgv(%q) = %#v, want %#v", tc.in, got, tc.want)
			}
		})
	}
}

func TestParseExecArgvPodmanGeneratedExecStart(t *testing.T) {
	t.Parallel()
	const common = `/usr/bin/podman run --name systemd-%N --replace --rm --cgroups=split --pull never ` +
		`--entrypoint "[\"/app\",\"--ep-flag\"]" --security-opt=no-new-privileges ` +
		`--uidmap 0:327681:65536 --gidmap 0:327681:65536 --publish 127.0.0.1:18012:3000 ` +
		`--env PORT=3000 localhost/sublet-t2gen:v1 --cmd-arg `
	for _, command := range []string{`"hello world"`, `"hello\x20world"`} {
		args, err := ParseExecArgv(common + command)
		if err != nil {
			t.Fatalf("ParseExecArgv(%s): %v", command, err)
		}
		for _, seq := range [][]string{
			{"--uidmap", "0:327681:65536"},
			{"--gidmap", "0:327681:65536"},
			{"--publish", "127.0.0.1:18012:3000"},
			{"--security-opt=no-new-privileges"},
			{"--entrypoint", `["/app","--ep-flag"]`},
			{"localhost/sublet-t2gen:v1", "--cmd-arg", "hello world"},
			{"--name", "systemd-%N"},
		} {
			if !argvHas(args, seq...) {
				t.Fatalf("argv missing %q from %s\nargv: %#v", seq, command, args)
			}
		}
	}
}

func argvHas(args []string, seq ...string) bool {
	if len(seq) == 0 || len(seq) > len(args) {
		return false
	}
	for i := range len(args) - len(seq) + 1 {
		if slices.Equal(args[i:i+len(seq)], seq) {
			return true
		}
	}
	return false
}

func TestFormatQuadletExecSpaceRoundTrip(t *testing.T) {
	t.Parallel()
	rendered := formatQuadletExec([]string{"--cmd-arg", "hello world"})
	want := []string{"--cmd-arg", "hello world"}
	for _, in := range []string{rendered, strings.ReplaceAll(rendered, "hello world", `hello\x20world`)} {
		got, err := ParseExecArgv(in)
		if err != nil {
			t.Fatalf("ParseExecArgv(%q): %v", in, err)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("ParseExecArgv(%q) = %#v, want %#v", in, got, want)
		}
	}
}
