package secrets

import (
	"bytes"
	"encoding/json/v2"
	"fmt"
	"io"
	"maps"
	"slices"
	"unicode/utf8"

	"github.com/joho/godotenv"

	"github.com/benalbrecht/sublet/internal/validate"
)

const maxDotEnvBytes = 4 << 20 // 4 MiB cap on stdin secret payload

// Entry represents a parsed key/value pair from a .env or JSON secret stream.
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
	if !utf8.Valid(raw) {
		return nil, fmt.Errorf("invalid .env encoding: input must be valid UTF-8 (details redacted to protect secrets)")
	}

	parsed, err := godotenv.Parse(bytes.NewReader(raw))
	if err != nil {
		// Never return godotenv's raw parse error directly because it can echo
		// slices of the offending line containing secret values.
		return nil, fmt.Errorf("invalid .env syntax (details redacted to protect secrets)")
	}

	return sortedValidatedEntries(parsed)
}

// FormatJSON encodes secret entries as a lossless UTF-8 JSON object for stdin transport
// (used when forwarding `secret set KEY=VALUE` over SSH so secret values never appear in argv
// and arbitrary values with quotes, backslashes, $VAR, or CR/LF round-trip identically).
func FormatJSON(entries []Entry) ([]byte, error) {
	m := make(map[string]string, len(entries))
	for _, e := range entries {
		if err := validate.EnvKey(e.Key); err != nil {
			return nil, fmt.Errorf("invalid secret key: %w", err)
		}
		m[e.Key] = e.Value.Reveal()
	}
	out, err := json.Marshal(m)
	if err != nil {
		return nil, fmt.Errorf("encode secret payload (details redacted to protect secrets)")
	}
	return out, nil
}

// ParseJSON parses a JSON object of {"KEY": "VALUE"} secret entries from r.
// Errors are scrubbed so secret values never appear in error messages.
func ParseJSON(r io.Reader) ([]Entry, error) {
	raw, err := io.ReadAll(io.LimitReader(r, maxDotEnvBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read secret json: %w", err)
	}
	if len(raw) > maxDotEnvBytes {
		return nil, fmt.Errorf("secret json input exceeds %d byte limit", maxDotEnvBytes)
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, nil
	}
	var parsed map[string]string
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("invalid secret json syntax (details redacted to protect secrets)")
	}
	return sortedValidatedEntries(parsed)
}

func sortedValidatedEntries(parsed map[string]string) ([]Entry, error) {
	entries := make([]Entry, 0, len(parsed))
	for _, key := range slices.Sorted(maps.Keys(parsed)) {
		if err := validate.EnvKey(key); err != nil {
			return nil, fmt.Errorf("invalid secret key: %w", err)
		}
		entries = append(entries, Entry{
			Key:   key,
			Value: NewSecretValue(parsed[key]),
		})
	}
	return entries, nil
}
