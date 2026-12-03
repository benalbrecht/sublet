package sshclient

import (
	"bytes"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

type dockerignoreRule struct {
	negated bool
	re      *regexp.Regexp
}

type dockerignoreMatcher struct {
	rules []dockerignoreRule
}

func parseDockerignore(raw []byte) (*dockerignoreMatcher, error) {
	m := &dockerignoreMatcher{}
	for rawLine := range strings.SplitSeq(string(raw), "\n") {
		line := strings.TrimSpace(strings.TrimSuffix(rawLine, "\r"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		negated := false
		if strings.HasPrefix(line, "!") {
			negated = true
			line = strings.TrimSpace(line[1:])
			if line == "" {
				continue
			}
		}
		cleaned := cleanDockerignorePattern(line)
		if cleaned == "" || cleaned == "." {
			continue
		}
		re, err := compileDockerignorePattern(cleaned)
		if err != nil {
			return nil, fmt.Errorf("invalid .dockerignore pattern %q: %w", rawLine, err)
		}
		m.rules = append(m.rules, dockerignoreRule{
			negated: negated,
			re:      re,
		})
	}
	return m, nil
}

func cleanDockerignorePattern(p string) string {
	p = strings.ReplaceAll(p, "\\", "/")
	p = strings.TrimPrefix(p, "/")
	p = strings.TrimSuffix(p, "/")
	if p == "" {
		return ""
	}
	cleaned := path.Clean(p)
	cleaned = strings.TrimPrefix(cleaned, "./")
	return cleaned
}

// compileDockerignorePattern converts a cleaned Docker .dockerignore glob into a regex
// matching the exact relative path (slash-separated). Supports '*', '?', '[...]', and '**'.
func compileDockerignorePattern(pattern string) (*regexp.Regexp, error) {
	var b strings.Builder
	b.WriteString("^")
	for i := 0; i < len(pattern); {
		switch pattern[i] {
		case '*':
			if i+1 < len(pattern) && pattern[i+1] == '*' {
				i += 2
				if i < len(pattern) && pattern[i] == '/' {
					i++
					// "**/" matches zero or more leading/intermediate path segments.
					b.WriteString("(?:.*/)?")
				} else {
					b.WriteString(".*")
				}
			} else {
				i++
				b.WriteString("[^/]*")
			}
		case '?':
			i++
			b.WriteString("[^/]")
		case '[':
			end := strings.IndexByte(pattern[i+1:], ']')
			if end < 0 {
				b.WriteString(`\[`)
				i++
			} else {
				cls := pattern[i : i+end+2]
				b.WriteString(cls)
				i += end + 2
			}
		default:
			b.WriteString(regexp.QuoteMeta(pattern[i : i+1]))
			i++
		}
	}
	b.WriteString("$")
	return regexp.Compile(b.String())
}

// Matches reports whether slash-separated relative path rel is excluded by the
// .dockerignore rules using Docker's last-match-wins semantics.
func (m *dockerignoreMatcher) Matches(rel string) bool {
	rel = strings.TrimPrefix(path.Clean(strings.ReplaceAll(rel, "\\", "/")), "./")
	if rel == "" || rel == "." {
		return false
	}
	prefixes := pathPrefixes(rel)
	excluded := false
	for _, r := range m.rules {
		if ruleMatchesAny(r.re, prefixes) {
			excluded = !r.negated
		}
	}
	return excluded
}

func pathPrefixes(rel string) []string {
	parts := strings.Split(rel, "/")
	out := make([]string, len(parts))
	for i := range parts {
		out[i] = strings.Join(parts[:i+1], "/")
	}
	return out
}

func ruleMatchesAny(re *regexp.Regexp, prefixes []string) bool {
	return slices.ContainsFunc(prefixes, re.MatchString)
}

// collectDockerignoreFiles walks localDir, skips .git/, evaluates .dockerignore
// with last-match-wins semantics, and returns NUL-delimited relative file paths
// suitable for `rsync --files-from=- --from0`.
func collectDockerignoreFiles(localDir, dockerignorePath string) ([]byte, error) {
	raw, err := os.ReadFile(dockerignorePath)
	if err != nil {
		return nil, fmt.Errorf("read .dockerignore: %w", err)
	}
	matcher, err := parseDockerignore(raw)
	if err != nil {
		return nil, err
	}

	var files []string
	walkErr := filepath.WalkDir(localDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(localDir, p)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		slashed := filepath.ToSlash(rel)
		if d.IsDir() {
			if slashed == ".git" {
				return filepath.SkipDir
			}
			// Do not prune excluded directories early because a later '!' rule can re-include descendants.
			return nil
		}
		if matcher.Matches(slashed) {
			return nil
		}
		files = append(files, slashed)
		return nil
	})
	if walkErr != nil {
		return nil, fmt.Errorf("walk %q for .dockerignore: %w", localDir, walkErr)
	}
	slices.Sort(files)

	var buf bytes.Buffer
	for _, f := range files {
		buf.WriteString(f)
		buf.WriteByte(0)
	}
	return buf.Bytes(), nil
}
