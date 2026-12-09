package prune

import "testing"

func TestCanonicalizeImageRef(t *testing.T) {
	t.Parallel()
	cases := []struct {
		in         string
		wantCanon  string
		wantDigest string
	}{
		{"postgres:17", "docker.io/library/postgres:17", ""},
		{"nginx", "docker.io/library/nginx:latest", ""},
		{"docker.io/postgres:17", "docker.io/library/postgres:17", ""},
		{"index.docker.io/postgres:17", "docker.io/library/postgres:17", ""},
		{"registry-1.docker.io/postgres:17", "docker.io/library/postgres:17", ""},
		{"index.docker.io/library/postgres:17", "docker.io/library/postgres:17", ""},
		{"myorg/app:v1", "docker.io/myorg/app:v1", ""},
		{"myorg/app", "docker.io/myorg/app:latest", ""},
		{"GHCR.IO/MyOrg/App:V1", "ghcr.io/myorg/app:V1", ""},
		{"ghcr.io/org/app", "ghcr.io/org/app:latest", ""},
		{"ghcr.io/org/app@sha256:abcdef0123", "ghcr.io/org/app@sha256:abcdef0123", "sha256:abcdef0123"},
		{"ghcr.io/org/app:v1@sha256:abcdef0123", "ghcr.io/org/app@sha256:abcdef0123", "sha256:abcdef0123"},
		{"localhost/sublet-api:abc123", "localhost/sublet-api:abc123", ""},
		{"localhost:5000/org/app:v1", "localhost:5000/org/app:v1", ""},
		{"localhost:5000/org/app", "localhost:5000/org/app:latest", ""},
		{"localhost:5000/org/app:v1@sha256:1234", "localhost:5000/org/app@sha256:1234", "sha256:1234"},
		{"", "", ""},
	}
	for _, tc := range cases {
		gotCanon, gotDigest := canonicalizeImageRef(tc.in)
		if gotCanon != tc.wantCanon || gotDigest != tc.wantDigest {
			t.Errorf("canonicalizeImageRef(%q) = (%q, %q), want (%q, %q)", tc.in, gotCanon, gotDigest, tc.wantCanon, tc.wantDigest)
		}
	}
}

func TestClassifyRuntimeImage(t *testing.T) {
	t.Parallel()
	cases := []struct {
		ref  string
		want runtimeImageClass
	}{
		{"localhost/sublet-myapp:abc123", runtimeImageSublet},
		{"localhost/soak-fixture:v1", runtimeImageSkip},
		{"localhost:5000/org/app:v1", runtimeImageRemote},
		{"docker.io/library/postgres:17", runtimeImageRemote},
		{"ghcr.io/org/app@sha256:abc", runtimeImageRemote},
	}
	for _, tc := range cases {
		if got := classifyRuntimeImage(tc.ref); got != tc.want {
			t.Errorf("classifyRuntimeImage(%q) = %v, want %v", tc.ref, got, tc.want)
		}
	}
}

func TestImageKeepSetMatches(t *testing.T) {
	t.Parallel()
	ks := newImageKeepSet()
	ks.Add("postgres:17")
	ks.Add("ghcr.io/org/app:v1@sha256:deadbeef")
	ks.Add("localhost/sublet-web:v1")

	if !ks.Matches(runtimeImage{Ref: "docker.io/library/postgres:17"}) {
		t.Fatal("expected short-name postgres:17 to match docker.io/library/postgres:17")
	}
	if !ks.Matches(runtimeImage{Ref: "ghcr.io/org/app@sha256:deadbeef", Digest: "sha256:deadbeef"}) {
		t.Fatal("expected tag+digest protected ref to match digest-only image")
	}
	if !ks.Matches(runtimeImage{Ref: "ghcr.io/org/app:v2", RepoDigests: []string{"ghcr.io/org/app@sha256:deadbeef"}}) {
		t.Fatal("expected RepoDigests match for protected digest")
	}
	if ks.Matches(runtimeImage{Ref: "docker.io/library/postgres:16"}) {
		t.Fatal("did not expect postgres:16 to match protected keep-set")
	}
	if ks.Matches(runtimeImage{Ref: "localhost/sublet-web:v2"}) {
		t.Fatal("did not expect localhost/sublet-web:v2 to match protected keep-set")
	}
}
