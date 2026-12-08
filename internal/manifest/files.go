package manifest

import (
	"fmt"
	"io"
	"maps"
	"os"
	"path"
	"slices"
	"strings"

	"github.com/benalbrecht/sublet/internal/validate"
)

const (
	// MaxFilesPerRelease is the maximum number of distinct source files declared across all roles in a manifest.
	MaxFilesPerRelease = 16
	// MaxFileSizeBytes is the maximum byte size of any single config file in `files`.
	MaxFileSizeBytes = 64 << 10 // 64 KiB
	// MaxTotalFilePayloadBytes is the maximum combined byte size of all distinct config files in a release.
	MaxTotalFilePayloadBytes = 256 << 10 // 256 KiB
)

// FileMount is a parsed "<rel_source_path>:<abs_container_path>" specification.
type FileMount struct {
	Source string
	Target string
}

// ParseFile parses "<rel_source_path>:<abs_container_path>".
// Leading "./" on the source path is stripped for Compose ergonomics.
func ParseFile(spec string) (FileMount, error) {
	if err := validate.NoControlChars(spec); err != nil {
		return FileMount{}, err
	}
	src, target, ok := strings.Cut(spec, ":")
	if !ok {
		return FileMount{}, fmt.Errorf("invalid file mount %q: expected <rel_path>:<container_path>", spec)
	}
	src = strings.TrimPrefix(src, "./")
	if err := validate.RelativePath(src); err != nil {
		return FileMount{}, fmt.Errorf("file mount %q source: %w", spec, err)
	}
	if err := validate.MountFileTarget(target); err != nil {
		return FileMount{}, err
	}
	return FileMount{
		Source: src,
		Target: path.Clean(target),
	}, nil
}

func parseRoleFiles(specs []string, volumes []VolumeMount) ([]FileMount, error) {
	if len(specs) == 0 {
		return nil, nil
	}
	out := make([]FileMount, 0, len(specs))
	for _, s := range specs {
		fm, err := ParseFile(s)
		if err != nil {
			return nil, err
		}
		for _, prev := range out {
			if pathsOverlap(prev.Target, fm.Target) {
				return nil, fmt.Errorf("file mount target %q conflicts with file mount target %q", fm.Target, prev.Target)
			}
		}
		for _, vm := range volumes {
			vt := path.Clean(vm.Target)
			if pathsOverlap(vt, fm.Target) {
				return nil, fmt.Errorf("file mount target %q conflicts with volume target %q", fm.Target, vm.Target)
			}
		}
		out = append(out, fm)
	}
	return out, nil
}

func pathsOverlap(a, b string) bool {
	return a == b || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
}

// AllUniqueFileSources returns the sorted list of distinct normalized source paths
// declared in `files` across web, workers, cron, and addons.
func (m *Manifest) AllUniqueFileSources() []string {
	seen := make(map[string]struct{})
	collect := func(fms []FileMount) {
		for _, fm := range fms {
			seen[fm.Source] = struct{}{}
		}
	}
	collect(m.Web.ParsedFiles)
	for _, k := range slices.Sorted(maps.Keys(m.Workers)) {
		collect(m.Workers[k].ParsedFiles)
	}
	for _, k := range slices.Sorted(maps.Keys(m.Cron)) {
		collect(m.Cron[k].ParsedFiles)
	}
	for _, k := range slices.Sorted(maps.Keys(m.Addons)) {
		collect(m.Addons[k].ParsedFiles)
	}
	if len(seen) == 0 {
		return nil
	}
	return slices.Sorted(maps.Keys(seen))
}

// HasFiles reports whether the manifest declares any `files` mounts across any role.
func (m *Manifest) HasFiles() bool {
	return len(m.AllUniqueFileSources()) > 0
}

// LoadFiles reads and validates all distinct `files` declared by m from root.
// It rejects symlinks at any path component (including intermediate directories),
// non-regular files (FIFOs, devices, directories), files exceeding MaxFileSizeBytes,
// and total payloads exceeding MaxTotalFilePayloadBytes.
func LoadFiles(root *os.Root, m *Manifest) (map[string][]byte, error) {
	sources := m.AllUniqueFileSources()
	if len(sources) == 0 {
		return nil, nil
	}
	if len(sources) > MaxFilesPerRelease {
		return nil, fmt.Errorf("files: at most %d distinct source files allowed per release (got %d)", MaxFilesPerRelease, len(sources))
	}
	out := make(map[string][]byte, len(sources))
	total := 0
	for _, src := range sources {
		data, err := readRegularFileNoSymlinks(root, src)
		if err != nil {
			return nil, err
		}
		total += len(data)
		if total > MaxTotalFilePayloadBytes {
			return nil, fmt.Errorf("files: total payload exceeds %d KiB limit", MaxTotalFilePayloadBytes>>10)
		}
		out[src] = data
	}
	return out, nil
}

func readRegularFileNoSymlinks(root *os.Root, src string) ([]byte, error) {
	if err := validate.RelativePath(src); err != nil {
		return nil, fmt.Errorf("files %q: %w", src, err)
	}
	parts := strings.Split(src, "/")
	for i := range len(parts) {
		prefix := strings.Join(parts[:i+1], "/")
		fi, err := root.Lstat(prefix)
		if err != nil {
			return nil, fmt.Errorf("files %q: %w", src, err)
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("files %q: symlinks are not allowed (%q)", src, prefix)
		}
		if i < len(parts)-1 && !fi.IsDir() {
			return nil, fmt.Errorf("files %q: %q is not a directory", src, prefix)
		}
		if i == len(parts)-1 && !fi.Mode().IsRegular() {
			return nil, fmt.Errorf("files %q: must be a regular file", src)
		}
	}
	f, err := root.Open(src)
	if err != nil {
		return nil, fmt.Errorf("files %q: %w", src, err)
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("files %q: %w", src, err)
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("files %q: must be a regular file", src)
	}
	data, err := io.ReadAll(io.LimitReader(f, MaxFileSizeBytes+1))
	if err != nil {
		return nil, fmt.Errorf("files %q: %w", src, err)
	}
	if len(data) > MaxFileSizeBytes {
		return nil, fmt.Errorf("files %q: exceeds %d KiB max file size", src, MaxFileSizeBytes>>10)
	}
	return data, nil
}

// ValidateFilePayloads verifies that a decoded file map (e.g. from --bundle-stdin)
// exactly matches the distinct source paths declared in m and obeys all count and byte caps.
func ValidateFilePayloads(m *Manifest, files map[string][]byte) error {
	expected := m.AllUniqueFileSources()
	if len(expected) > MaxFilesPerRelease {
		return fmt.Errorf("files: at most %d distinct source files allowed per release (got %d)", MaxFilesPerRelease, len(expected))
	}
	if len(files) > MaxFilesPerRelease {
		return fmt.Errorf("files: at most %d distinct source files allowed per release (got %d)", MaxFilesPerRelease, len(files))
	}
	wantSet := make(map[string]struct{}, len(expected))
	for _, src := range expected {
		wantSet[src] = struct{}{}
	}
	for k := range files {
		if err := validate.RelativePath(k); err != nil {
			return fmt.Errorf("files %q: %w", k, err)
		}
		if _, ok := wantSet[k]; !ok {
			return fmt.Errorf("files: unexpected undeclared file %q", k)
		}
	}
	total := 0
	for _, src := range expected {
		data, ok := files[src]
		if !ok {
			return fmt.Errorf("files: missing required file %q", src)
		}
		if len(data) > MaxFileSizeBytes {
			return fmt.Errorf("files %q: exceeds %d KiB max file size", src, MaxFileSizeBytes>>10)
		}
		total += len(data)
		if total > MaxTotalFilePayloadBytes {
			return fmt.Errorf("files: total payload exceeds %d KiB limit", MaxTotalFilePayloadBytes>>10)
		}
	}
	return nil
}
