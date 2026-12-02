package validate

import "testing"

func TestAppName(t *testing.T) {
	valid := []string{"a", "hello", "my-app-1", "app0"}
	for _, s := range valid {
		if err := AppName(s); err != nil {
			t.Errorf("AppName(%q) unexpected error: %v", s, err)
		}
	}
	invalid := []string{"", "-bad", "Upper", "../etc", "a/b", "a_b", "bad\nname", "a\x00b"}
	for _, s := range invalid {
		if err := AppName(s); err == nil {
			t.Errorf("AppName(%q) expected error, got nil", s)
		}
	}
}

func TestDomain(t *testing.T) {
	valid := []string{"hello.app.example.com", "a.b", "sub-1.example.com"}
	for _, s := range valid {
		if err := Domain(s); err != nil {
			t.Errorf("Domain(%q) unexpected error: %v", s, err)
		}
	}
	invalid := []string{"", "localhost", "Evil.com", "foo.com\n  bar: baz", "foo..bar", "-a.com", "a.com`id`"}
	for _, s := range invalid {
		if err := Domain(s); err == nil {
			t.Errorf("Domain(%q) expected error, got nil", s)
		}
	}
}

func TestPathsAndKeys(t *testing.T) {
	if err := VolumeName("redis-data_1"); err != nil {
		t.Fatalf("VolumeName valid failed: %v", err)
	}
	if err := VolumeName("../other"); err == nil {
		t.Fatalf("VolumeName traversal should fail")
	}
	if err := ContainerPath("/app/uploads"); err != nil {
		t.Fatalf("ContainerPath valid failed: %v", err)
	}
	for _, bad := range []string{"", "relative/path", "/", "/app/../etc", "/data:ro", "/data\nfoo"} {
		if err := ContainerPath(bad); err == nil {
			t.Errorf("ContainerPath(%q) expected error", bad)
		}
	}
	if err := RelativePath("docker/Dockerfile.prod"); err != nil {
		t.Fatalf("RelativePath valid failed: %v", err)
	}
	for _, bad := range []string{"", "/etc/passwd", "../secret", "a/../../b", `a\b`} {
		if err := RelativePath(bad); err == nil {
			t.Errorf("RelativePath(%q) expected error", bad)
		}
	}
	if err := EnvKey("DATABASE_URL"); err != nil {
		t.Fatalf("EnvKey valid failed: %v", err)
	}
	for _, bad := range []string{"", "1ABC", "FOO-BAR", "FOO=BAR", "FOO\nBAR"} {
		if err := EnvKey(bad); err == nil {
			t.Errorf("EnvKey(%q) expected error", bad)
		}
	}
	if err := ServiceName("worker-1_a"); err != nil {
		t.Fatalf("ServiceName valid failed: %v", err)
	}
	if err := ServiceName("../bad"); err == nil {
		t.Fatal("ServiceName invalid should fail")
	}
	for _, good := range []string{"000001", "1", "123456789012"} {
		if err := ReleaseID(good); err != nil {
			t.Errorf("ReleaseID(%q) unexpected error: %v", good, err)
		}
	}
	for _, bad := range []string{"", "../000001", "000001\nfoo", "abc", "000001/../../etc", "1234567890123"} {
		if err := ReleaseID(bad); err == nil {
			t.Errorf("ReleaseID(%q) expected error", bad)
		}
	}
	if got := TruncateUTF8("hello🚀world", 7); got != "hello" {
		t.Fatalf("TruncateUTF8 split multi-byte rune: got %q, want %q", got, "hello")
	}
	if got := TruncateUTF8("hello🚀world", 9); got != "hello🚀" {
		t.Fatalf("TruncateUTF8 = %q, want %q", got, "hello🚀")
	}
}
