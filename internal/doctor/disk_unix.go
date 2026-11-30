//go:build unix

package doctor

import (
	"fmt"
	"syscall"
)

// DiskUsage reports free and total space/inodes for a filesystem path.
type DiskUsage struct {
	FreeBytes   uint64
	TotalBytes  uint64
	FreeInodes  uint64
	TotalInodes uint64
}

func defaultDiskStat(path string) (DiskUsage, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return DiskUsage{}, fmt.Errorf("statfs %q: %w", path, err)
	}
	if st.Bsize <= 0 {
		return DiskUsage{}, fmt.Errorf("statfs %q returned non-positive block size %d", path, st.Bsize)
	}
	bsize := uint64(st.Bsize)
	return DiskUsage{
		FreeBytes:   st.Bavail * bsize,
		TotalBytes:  st.Blocks * bsize,
		FreeInodes:  st.Ffree,
		TotalInodes: st.Files,
	}, nil
}
