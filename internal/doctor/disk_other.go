//go:build !unix

package doctor

// DiskUsage reports free and total space/inodes for a filesystem path.
type DiskUsage struct {
	FreeBytes   uint64
	TotalBytes  uint64
	FreeInodes  uint64
	TotalInodes uint64
}

func defaultDiskStat(_ string) (DiskUsage, error) {
	return DiskUsage{}, nil
}
