//go:build !unix

package egress

import "io/fs"

func fileInode(fs.FileInfo) (uint64, bool) {
	return 0, false
}
