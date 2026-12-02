//go:build !linux

package o11y

import (
	"net"
	"os"
)

func peerUID(_ net.Conn) (uint32, error) {
	return uint32(os.Geteuid()), nil //nolint:gosec // G115: non-Linux test fallback
}
