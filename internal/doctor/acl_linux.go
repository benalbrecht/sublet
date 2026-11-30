//go:build linux

package doctor

import (
	"errors"

	"golang.org/x/sys/unix"
)

func defaultHasDefaultACL(path string) (bool, error) {
	sz, err := unix.Getxattr(path, "system.posix_acl_default", nil)
	if err == nil {
		return sz > 0, nil
	}
	if errors.Is(err, unix.ENODATA) || errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.EOPNOTSUPP) || errors.Is(err, unix.ENOENT) {
		return false, nil
	}
	return false, err
}
