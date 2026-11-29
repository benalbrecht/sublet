package secrets

import (
	"bufio"
	"fmt"
	"io"
	"strings"
	"unicode"

	"github.com/benalbrecht/sublet/internal/validate"
)

// Entry represents a parsed key/value pair from a .env stream.
type Entry struct {
	Key   string
	Value SecretValue
}

// ParseDotEnv parses KEY=VALUE lines from r (ignoring blank lines and # comments,
// accepting optional "export " prefixes and matching single/double quotes).
// Duplicate keys are collapsed (last value wins) to avoid creating orphaned secret versions.
// Errors never include secret values.
func ParseDotEnv(r io.Reader) ([]Entry, error) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 16*1024), 1024*1024)

	var entries []Entry
	indexByKey := map[string]int{}
	lineNo := 0
	for sc.Scan() {
		lineNo++
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if rest, ok := strings.CutPrefix(line, "export"); ok && len(rest) > 0 && unicode.IsSpace(rune(rest[0])) {
			line = strings.TrimSpace(rest)
		}
		key, val, ok := strings.Cut(line, "=")
		if !ok {
			return nil, fmt.Errorf(".env line %d: expected KEY=VALUE", lineNo)
		}
		key = strings.TrimSpace(key)
		if err := validate.EnvKey(key); err != nil {
			return nil, fmt.Errorf(".env line %d: %w", lineNo, err)
		}
		val = strings.TrimSpace(val)
		if len(val) >= 2 {
			if (val[0] == '"' && val[len(val)-1] == '"') || (val[0] == '\'' && val[len(val)-1] == '\'') {
				val = val[1 : len(val)-1]
			}
		}
		entry := Entry{Key: key, Value: NewSecretValue(val)}
		if idx, dup := indexByKey[key]; dup {
			entries[idx] = entry
		} else {
			indexByKey[key] = len(entries)
			entries = append(entries, entry)
		}
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("read .env: %w", err)
	}
	return entries, nil
}
