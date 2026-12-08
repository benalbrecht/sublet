package manifest

import (
	"fmt"
	"path"
	"slices"
	"strings"
	"testing"

	"github.com/benalbrecht/sublet/internal/validate"
)

func FuzzParse(f *testing.F) {
	f.Add([]byte("app = \"demo\"\n[[routes]]\nport = 8080\ndomains = [\"demo.example.com\"]\n"))
	f.Add([]byte("app = \"demo\"\n[build]\nimage = \"alpine:3\"\n[[routes]]\nport = 3000\ndomains = [\"a.example.com\"]\nmax_body_size = \"50MiB\"\n[web]\nvolumes = [\"data:/data:uid=1000,gid=1000\"]\nfiles = [\"./Caddyfile:/etc/caddy/Caddyfile\"]\n"))
	f.Add([]byte("app = \"../evil\"\n[[routes]]\nport = 8080\ndomains = [\"a.example.com\"]\n"))
	f.Add([]byte(""))
	f.Add([]byte("[web]\ncommand = \"/app --flag 'unterminated\"\n"))

	f.Fuzz(func(t *testing.T, raw []byte) {
		m, err := Parse(raw)
		if err != nil {
			if m != nil {
				t.Fatalf("Parse returned non-nil Manifest alongside error %v", err)
			}
			return
		}
		if m == nil {
			t.Fatal("Parse returned nil Manifest with nil error")
		}
		if err := validate.AppName(m.App); err != nil {
			t.Fatalf("accepted invalid app name %q: %v", m.App, err)
		}
		if len(m.Routes) == 0 || len(m.Routes) > MaxRoutes {
			t.Fatalf("accepted invalid routes count %d", len(m.Routes))
		}
		for i, r := range m.Routes {
			if r.Port < 1 || r.Port > 65535 {
				t.Fatalf("accepted invalid route[%d] port %d", i, r.Port)
			}
			if len(r.Domains) == 0 {
				t.Fatalf("accepted route[%d] with no domains", i)
			}
			for _, d := range r.Domains {
				if err := validate.Domain(d); err != nil {
					t.Fatalf("accepted invalid domain %q: %v", d, err)
				}
			}
			if r.MaxBodySize != "" {
				sz, err := ParseByteSize(r.MaxBodySize)
				if err != nil || sz <= 0 {
					t.Fatalf("accepted manifest with invalid max_body_size %q: sz=%d err=%v", r.MaxBodySize, sz, err)
				}
			}
		}
		if hc := m.EffectiveHealthcheckPort(); hc < 1 || hc > 65535 {
			t.Fatalf("accepted invalid effective healthcheck port %d", hc)
		}
		for _, v := range m.AllUniqueVolumes() {
			if err := validate.VolumeName(v.Name); err != nil {
				t.Fatalf("accepted invalid volume name %q: %v", v.Name, err)
			}
			if err := validate.ContainerPath(v.Target); err != nil {
				t.Fatalf("accepted invalid volume target %q: %v", v.Target, err)
			}
		}
		for _, src := range m.AllUniqueFileSources() {
			if err := validate.RelativePath(src); err != nil {
				t.Fatalf("accepted invalid file source %q: %v", src, err)
			}
		}
	})
}

func FuzzParseVolume(f *testing.F) {
	for _, s := range []string{
		"data:/var/lib/data",
		"uploads:/app/uploads:uid=1000,gid=1000",
		"uploads:/app/uploads:uid=0,gid=65535",
		"./local:/data",
		"../escape:/data",
		"~/home:/data",
		"/abs:/data",
		"data:/data:uid=-1",
		"data:/data:uid=65536",
		"data:/data:ro",
		"data",
		"",
	} {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, spec string) {
		vm, err := ParseVolume(spec)
		if err != nil {
			if vm != (VolumeMount{}) {
				t.Fatalf("ParseVolume(%q) returned non-zero %+v alongside error %v", spec, vm, err)
			}
			return
		}
		if err := validate.NoControlChars(spec); err != nil {
			t.Fatalf("ParseVolume(%q) accepted control chars: %v", spec, err)
		}
		if err := validate.VolumeName(vm.Name); err != nil {
			t.Fatalf("ParseVolume(%q) produced invalid volume name %q: %v", spec, vm.Name, err)
		}
		if err := validate.ContainerPath(vm.Target); err != nil {
			t.Fatalf("ParseVolume(%q) produced invalid target %q: %v", spec, vm.Target, err)
		}
		if strings.HasPrefix(vm.Name, ".") || strings.HasPrefix(vm.Name, "~") || strings.Contains(vm.Name, "/") {
			t.Fatalf("ParseVolume(%q) accepted bind-like source %q", spec, vm.Name)
		}
		if vm.UID != nil && (*vm.UID < 0 || *vm.UID > 65535) {
			t.Fatalf("ParseVolume(%q) produced out-of-range UID %d", spec, *vm.UID)
		}
		if vm.GID != nil && (*vm.GID < 0 || *vm.GID > 65535) {
			t.Fatalf("ParseVolume(%q) produced out-of-range GID %d", spec, *vm.GID)
		}

		// Canonical round-trip check.
		var opts []string
		if vm.UID != nil {
			opts = append(opts, fmt.Sprintf("uid=%d", *vm.UID))
		}
		if vm.GID != nil {
			opts = append(opts, fmt.Sprintf("gid=%d", *vm.GID))
		}
		canonical := vm.Name + ":" + vm.Target
		if len(opts) > 0 {
			canonical += ":" + strings.Join(opts, ",")
		}
		rt, err := ParseVolume(canonical)
		if err != nil {
			t.Fatalf("ParseVolume(%q) canonical round-trip %q failed: %v", spec, canonical, err)
		}
		if rt.Name != vm.Name || rt.Target != vm.Target || !intPtrEqual(rt.UID, vm.UID) || !intPtrEqual(rt.GID, vm.GID) {
			t.Fatalf("ParseVolume(%q) round-trip mismatch: got %+v, want %+v", spec, rt, vm)
		}
	})
}

func intPtrEqual(a, b *int) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func FuzzParseFile(f *testing.F) {
	for _, s := range []string{
		"Caddyfile:/etc/caddy/Caddyfile",
		"./config/app.yml:/etc/app/app.yml",
		"../secret:/etc/secret",
		"/etc/passwd:/tmp/passwd",
		"a.txt:/etc/a.txt:ro",
		"a.txt:/",
		"",
	} {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, spec string) {
		fm, err := ParseFile(spec)
		if err != nil {
			if fm != (FileMount{}) {
				t.Fatalf("ParseFile(%q) returned non-zero %+v alongside error %v", spec, fm, err)
			}
			return
		}
		if err := validate.NoControlChars(spec); err != nil {
			t.Fatalf("ParseFile(%q) accepted control chars: %v", spec, err)
		}
		if err := validate.RelativePath(fm.Source); err != nil {
			t.Fatalf("ParseFile(%q) produced invalid relative source %q: %v", spec, fm.Source, err)
		}
		if err := validate.MountFileTarget(fm.Target); err != nil {
			t.Fatalf("ParseFile(%q) produced invalid target %q: %v", spec, fm.Target, err)
		}
		if fm.Target != path.Clean(fm.Target) {
			t.Fatalf("ParseFile(%q) produced uncleaned target %q", spec, fm.Target)
		}
		rt, err := ParseFile(fm.Source + ":" + fm.Target)
		if err != nil || rt != fm {
			t.Fatalf("ParseFile(%q) round-trip failed: rt=%+v want=%+v err=%v", spec, rt, fm, err)
		}
	})
}

func FuzzParseByteSize(f *testing.F) {
	for _, s := range []string{
		"1",
		"100B",
		"10KB",
		"10KiB",
		"100MB",
		"100MiB",
		"1GB",
		"1GiB",
		"1.5MB",
		"0",
		"0B",
		"-10MB",
		"999999999999GB",
		"9223372036854775807",
		"9223372036854775808",
		"18446744073709551615",
		"NaN",
		"Inf",
		"",
		"10MB\n",
	} {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, s string) {
		n, err := ParseByteSize(s)
		if err != nil {
			if n != 0 {
				t.Fatalf("ParseByteSize(%q) returned non-zero %d alongside error %v", s, n, err)
			}
			return
		}
		if n <= 0 {
			t.Fatalf("ParseByteSize(%q) returned non-positive size %d", s, n)
		}
		if err := validate.NoControlChars(s); err != nil {
			t.Fatalf("ParseByteSize(%q) accepted control chars: %v", s, err)
		}
	})
}

func FuzzParseEntrypointString(f *testing.F) {
	for _, s := range []string{
		"",
		"   ",
		"/bin/sh",
		`/app/server --port 8080 --msg "hello world"`,
		`/app --quoted 'single\literal' --escaped "a\"b\\c"`,
		`/app --bad "unterminated`,
		`/app --bad 'unterminated`,
		`/app --trailing\`,
		"/app\x00evil",
		"/app\nevil",
	} {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, raw string) {
		ep, err := ParseEntrypointString(raw)
		if err != nil {
			if ep.Set || ep.Clear || ep.Argv != nil {
				t.Fatalf("ParseEntrypointString(%q) returned non-zero %+v alongside error %v", raw, ep, err)
			}
		} else {
			if err := validate.NoControlChars(raw); err != nil {
				t.Fatalf("ParseEntrypointString(%q) accepted control chars: %v", raw, err)
			}
			if !ep.Set {
				t.Fatalf("ParseEntrypointString(%q) returned Set=false", raw)
			}
			trimmedEmpty := strings.TrimSpace(raw) == ""
			if ep.IsCleared() != trimmedEmpty {
				t.Fatalf("ParseEntrypointString(%q) IsCleared()=%v, want %v", raw, ep.IsCleared(), trimmedEmpty)
			}
			if !ep.IsCleared() && len(ep.Argv) == 0 {
				t.Fatalf("ParseEntrypointString(%q) returned non-cleared empty Argv", raw)
			}
		}

		// Direct SplitCommandArgs invariants: error => nil argv, and appending
		// an unterminated quote to valid input must error with nil argv.
		argv, splitErr := SplitCommandArgs(raw)
		if splitErr != nil {
			if argv != nil {
				t.Fatalf("SplitCommandArgs(%q) returned partial argv %#v alongside error %v", raw, argv, splitErr)
			}
			return
		}
		if err == nil && !ep.IsCleared() && !slices.Equal(argv, ep.Argv) {
			t.Fatalf("SplitCommandArgs(%q)=%#v != ParseEntrypointString.Argv=%#v", raw, argv, ep.Argv)
		}
		if partial, uerr := SplitCommandArgs(raw + ` "unterminated`); uerr == nil || partial != nil {
			t.Fatalf("SplitCommandArgs with unterminated quote: argv=%#v err=%v", partial, uerr)
		}
	})
}
