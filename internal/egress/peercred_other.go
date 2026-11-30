//go:build !linux

package egress

import (
	"errors"
	"net"
)

var errPeerCredUnsupported = errors.New("SO_PEERCRED is only supported on Linux")

// PeerUID is unsupported on non-Linux hosts (tests inject a stub PeerUIDFunc).
func PeerUID(*net.UnixConn) (uint32, error) {
	return 0, errPeerCredUnsupported
}
