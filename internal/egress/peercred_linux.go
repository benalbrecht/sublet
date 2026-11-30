//go:build linux

package egress

import (
	"fmt"
	"net"
	"syscall"
)

// PeerUID returns the kernel-verified host UID of the process connected to conn via SO_PEERCRED.
func PeerUID(conn *net.UnixConn) (uint32, error) {
	raw, err := conn.SyscallConn()
	if err != nil {
		return 0, fmt.Errorf("unix syscall conn: %w", err)
	}
	var uid uint32
	var sockErr error
	if err := raw.Control(func(fd uintptr) {
		ucred, err := syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
		if err != nil {
			sockErr = err
			return
		}
		uid = ucred.Uid
	}); err != nil {
		return 0, fmt.Errorf("control fd: %w", err)
	}
	if sockErr != nil {
		return 0, fmt.Errorf("getsockopt SO_PEERCRED: %w", sockErr)
	}
	return uid, nil
}
