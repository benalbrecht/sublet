package ingest

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/benalbrecht/sublet/stats/internal/store"
)

// RootlessCgroupSlicePath returns the systemd --user app.slice cgroup v2 directory for runtimeUID.
func RootlessCgroupSlicePath(runtimeUID int) string {
	return fmt.Sprintf("/sys/fs/cgroup/user.slice/user-%d.slice/user@%d.service/app.slice", runtimeUID, runtimeUID)
}

// PollCgroups reads memory.current, memory.events (oom_kill), and cpu.stat (usage_usec)
// for all Sublet app-*.service units under cgroupSliceDir.
func PollCgroups(cgroupSliceDir string, now time.Time) []store.CgroupSampleRow {
	if cgroupSliceDir == "" {
		return nil
	}
	entries, err := os.ReadDir(cgroupSliceDir)
	if err != nil {
		return nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}

	var rows []store.CgroupSampleRow
	for _, ent := range entries {
		if !ent.IsDir() {
			continue
		}
		svc := ent.Name()
		app := extractAppFromUnit(svc)
		if app == "" {
			continue
		}
		unitDir := filepath.Join(cgroupSliceDir, svc)
		memBytes := readSingleInt64(filepath.Join(unitDir, "memory.current"))
		cpuUsec := readKeyedInt64(filepath.Join(unitDir, "cpu.stat"), "usage_usec")
		oomKills := readKeyedInt64(filepath.Join(unitDir, "memory.events"), "oom_kill")

		rows = append(rows, store.CgroupSampleRow{
			Timestamp:    now,
			App:          app,
			Service:      svc,
			MemoryBytes:  memBytes,
			CPUUsageUsec: cpuUsec,
			OOMKills:     oomKills,
		})
	}
	return rows
}

func extractAppFromUnit(unitName string) string {
	rest, ok := strings.CutPrefix(unitName, "app-")
	if !ok {
		return ""
	}
	rest, ok = strings.CutSuffix(rest, ".service")
	if !ok {
		return ""
	}
	for _, marker := range []string{"-web-blue", "-web-green", "-addon-", "-worker-", "-cron-"} {
		if idx := strings.LastIndex(rest, marker); idx > 0 {
			return rest[:idx]
		}
	}
	return ""
}

func readSingleInt64(path string) int64 {
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	n, err := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
	if err != nil {
		return 0
	}
	return n
}

func readKeyedInt64(path, key string) int64 {
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	for line := range strings.SplitSeq(string(raw), "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), " ")
		if ok && k == key {
			n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
			if err == nil {
				return n
			}
		}
	}
	return 0
}
