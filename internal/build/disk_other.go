//go:build !unix

package build

// DiskUsage holds filesystem space and inode headroom for a host path.
type DiskUsage struct {
	FreeBytes   uint64
	TotalBytes  uint64
	FreeInodes  uint64
	TotalInodes uint64
}

func defaultDiskStat(_ string) (DiskUsage, error) {
	return DiskUsage{}, nil
}
