package secrets

import (
	"bytes"
	"fmt"
	"io"
	"maps"
	"slices"

	"github.com/joho/godotenv"

	"github.com/benalbrecht/sublet/internal/validate"
)

const maxDotEnvBytes = 4 << 20 // 4 MiB cap on stdin .env payload

// Entry represents a parsed key/value pair from a .env stream.
type Entry struct {
	Key   string
	Value SecretValue
}

// ParseDotEnv parses KEY=VALUE entries from r using standard .env syntax (supporting
// comments, inline # comments, optional "export " prefixes, single/double quotes,
// escape sequences, and multiline quoted values such as PEM keys).
// Duplicate keys are collapsed (last value wins) and returned sorted by key.
// Errors are scrubbed so secret values never appear in error messages.
func ParseDotEnv(r io.Reader) ([]Entry, error) {
	raw, err := io.ReadAll(io.LimitReader(r, maxDotEnvBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read .env: %w", err)
	}
	if len(raw) > maxDotEnvBytes {
		return nil, fmt.Errorf(".env input exceeds %d byte limit", maxDotEnvBytes)
	}

	parsed, err := godotenv.Parse(bytes.NewReader(raw))
	if err != nil {
		// Never return godotenv's raw parse error directly because it can echo
		// slices of the offending line containing secret values.
		return nil, fmt.Errorf("invalid .env syntax (details redacted to protect secrets)")
	}

	entries := make([]Entry, 0, len(parsed))
	for _, key := range slices.Sorted(maps.Keys(parsed)) {
		if err := validate.EnvKey(key); err != nil {
			return nil, fmt.Errorf("invalid .env key: %w", err)
		}
		entries = append(entries, Entry{
			Key:   key,
			Value: NewSecretValue(parsed[key]),
		})
	}
	return entries, nil
}
