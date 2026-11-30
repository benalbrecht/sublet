package subid

import (
	"math"
	"os"
	"strconv"
	"strings"
)

const (
	// DefaultSubUIDPath is the standard Linux subordinate UID map path.
	DefaultSubUIDPath = "/etc/subuid"
	// DefaultSubGIDPath is the standard Linux subordinate GID map path.
	DefaultSubGIDPath = "/etc/subgid"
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

// FindSingle returns the unique subordinate ID range for user in raw, or false if missing/ambiguous.
func FindSingle(raw, user string) (Range, bool) {
	var found Range
	count := 0
	for _, r := range Parse(raw) {
		if r.User == user {
			found = r
			count++
		}
	}
	return found, count == 1
}

// LookupUserStarts reads /etc/subuid and /etc/subgid and returns the unique start offsets for user.
func LookupUserStarts(user string) (uidStart, gidStart int, ok bool) {
	return LookupUserStartsFrom(DefaultSubUIDPath, DefaultSubGIDPath, user)
}

// LookupUserStartsFrom reads custom subuid/subgid file paths and returns the unique start offsets for user.
func LookupUserStartsFrom(subuidPath, subgidPath, user string) (uidStart, gidStart int, ok bool) {
	uidRaw, err := os.ReadFile(subuidPath)
	if err != nil {
		return 0, 0, false
	}
	gidRaw, err := os.ReadFile(subgidPath)
	if err != nil {
		return 0, 0, false
	}
	ur, uok := FindSingle(string(uidRaw), user)
	gr, gok := FindSingle(string(gidRaw), user)
	if !uok || !gok {
		return 0, 0, false
	}
	return ur.Start, gr.Start, true
}

// HostID maps a container UID/GID within a 1-based rootless intermediate UID slice
// to its actual host kernel UID/GID. In rootless Podman (`podman unshare`), intermediate
// ID 1 maps to subidStart + 0, so hostID = subidStart + (uidOffset - 1) + containerID.
func HostID(subidStart, uidOffset, containerID int) (uint32, bool) {
	if subidStart < 0 || uidOffset < 1 || containerID < 0 {
		return 0, false
	}
	v := uint64(subidStart) + uint64(uidOffset-1) + uint64(containerID)
	if v > math.MaxUint32 {
		return 0, false
	}
	return uint32(v), true
}
