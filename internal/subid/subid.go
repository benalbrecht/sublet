package subid

import (
	"strconv"
	"strings"
)

// Range represents one valid entry in /etc/subuid or /etc/subgid ("user:start:count").
type Range struct {
	User  string
	Start int
	Count int
}

// Parse parses /etc/subuid or /etc/subgid contents into valid subordinate ID ranges.
func Parse(raw string) []Range {
	var out []Range
	for line := range strings.SplitSeq(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.Split(line, ":")
		if len(parts) != 3 {
			continue
		}
		start, err1 := strconv.Atoi(strings.TrimSpace(parts[1]))
		count, err2 := strconv.Atoi(strings.TrimSpace(parts[2]))
		if err1 != nil || err2 != nil || start < 0 || count <= 0 {
			continue
		}
		out = append(out, Range{
			User:  strings.TrimSpace(parts[0]),
			Start: start,
			Count: count,
		})
	}
	return out
}
