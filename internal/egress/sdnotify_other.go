//go:build !linux

package egress

import "time"

func monotonicUsec() int64 {
	return time.Now().UnixMicro()
}
