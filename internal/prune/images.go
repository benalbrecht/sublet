package prune

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"strings"

	"github.com/benalbrecht/sublet/internal/backend"
)

type runtimeImageClass int

const (
	runtimeImageSkip runtimeImageClass = iota
	runtimeImageSublet
	runtimeImageRemote
)

type runtimeImage struct {
	Ref         string
	Class       runtimeImageClass
	Digest      string
	RepoDigests []string
	Created     int64
}

type imageKeepSet struct {
	refs    map[string]struct{}
	digests map[string]struct{}
}

func newImageKeepSet() *imageKeepSet {
	return &imageKeepSet{
		refs:    make(map[string]struct{}),
		digests: make(map[string]struct{}),
	}
}

func (k *imageKeepSet) Add(ref string) {
	canonical, digest := canonicalizeImageRef(ref)
	if canonical == "" {
		return
	}
	k.refs[canonical] = struct{}{}
	if digest != "" {
		k.digests[digest] = struct{}{}
		k.digests[canonical] = struct{}{}
	}
}

func (k *imageKeepSet) Matches(img runtimeImage) bool {
	if canonical, _ := canonicalizeImageRef(img.Ref); canonical != "" {
		if _, ok := k.refs[canonical]; ok {
			return true
		}
	}
	if len(k.digests) == 0 {
		return false
	}
	if img.Digest != "" {
		if _, ok := k.digests[img.Digest]; ok {
			return true
		}
	}
	for _, rd := range img.RepoDigests {
		canonical, digest := canonicalizeImageRef(rd)
		if canonical != "" {
			if _, ok := k.digests[canonical]; ok {
				return true
			}
		}
		if digest != "" {
			if _, ok := k.digests[digest]; ok {
				return true
			}
		}
	}
	return false
}

func classifyRuntimeImage(ref string) runtimeImageClass {
	if strings.HasPrefix(ref, subletRepoPrefix) {
		return runtimeImageSublet
	}
	if strings.HasPrefix(ref, "localhost/") {
		return runtimeImageSkip
	}
	return runtimeImageRemote
}

// canonicalizeImageRef normalizes an OCI image reference to match Podman's canonical form:
//   - lowercases registry and repository segments while preserving tag/digest case
//   - normalizes Docker Hub aliases (index.docker.io/, registry-1.docker.io/ -> docker.io/)
//   - expands single-segment repos and docker.io/<single-segment> to docker.io/library/<name>
//   - prefixes registry-less two+ segment repos with docker.io/
//   - strips :tag from tag+digest refs (repo:tag@sha256:... -> repo@sha256:...)
//   - appends :latest when neither :tag nor @digest is present
func canonicalizeImageRef(ref string) (canonical, digest string) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return "", ""
	}
	beforeAt, afterAt, hasDigest := strings.Cut(ref, "@")
	var repo, tag string
	if hasDigest {
		digest = afterAt
		repo = stripImageTag(beforeAt)
	} else {
		repo, tag = splitImageTag(ref)
		if tag == "" {
			tag = "latest"
		}
	}
	repo = normalizeImageRepo(repo)
	if repo == "" {
		return "", digest
	}
	if hasDigest {
		return repo + "@" + digest, digest
	}
	return repo + ":" + tag, ""
}

func stripImageTag(ref string) string {
	repo, _ := splitImageTag(ref)
	return repo
}

func splitImageTag(ref string) (repo, tag string) {
	lastSlash := strings.LastIndexByte(ref, '/')
	lastColon := strings.LastIndexByte(ref, ':')
	if lastColon > lastSlash {
		return ref[:lastColon], ref[lastColon+1:]
	}
	return ref, ""
}

func normalizeImageRepo(repo string) string {
	repo = strings.ToLower(strings.TrimSpace(repo))
	if repo == "" {
		return ""
	}
	first, rest, hasSlash := strings.Cut(repo, "/")
	if !hasSlash {
		return "docker.io/library/" + repo
	}
	if first == "index.docker.io" || first == "registry-1.docker.io" {
		first = "docker.io"
	}
	if first == "docker.io" {
		if !strings.Contains(rest, "/") {
			return "docker.io/library/" + rest
		}
		return "docker.io/" + rest
	}
	if !strings.ContainsAny(first, ".:") && first != "localhost" {
		return "docker.io/" + repo
	}
	return first + "/" + rest
}

func listRuntimePruneImages(ctx context.Context, b backend.Backend, runner backend.Runner) ([]runtimeImage, error) {
	res, err := runner.Run(ctx, backend.Cmd{
		Name: "podman",
		Args: []string{"images", "--format", "json"},
		Env:  b.Systemd().Env,
	})
	if err != nil {
		return nil, fmt.Errorf("list podman images: %w", err)
	}
	raw := strings.TrimSpace(res.Stdout)
	if raw == "" || raw == "null" {
		return nil, nil
	}
	var entries []podmanImageJSON
	if err := json.Unmarshal([]byte(raw), &entries); err != nil {
		return nil, fmt.Errorf("decode podman images json: %w", err)
	}
	var out []runtimeImage
	for _, ent := range entries {
		for _, ref := range ent.Names {
			if ref == "" || strings.HasSuffix(ref, ":<none>") || ref == "<none>:<none>" {
				continue
			}
			class := classifyRuntimeImage(ref)
			if class == runtimeImageSkip {
				continue
			}
			out = append(out, runtimeImage{
				Ref:         ref,
				Class:       class,
				Digest:      ent.Digest,
				RepoDigests: ent.RepoDigests,
				Created:     ent.Created,
			})
		}
	}
	return out, nil
}
