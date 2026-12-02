//go:build windows

package transport

import (
	"errors"
	"syscall"
)

const wsaEMsgSize = syscall.Errno(10040)

// isMessageTooLong detects Windows WSAEMSGSIZE when an oversized UDP datagram
// exceeds the receive buffer so the caller can drop it instead of aborting QUIC (#27).
func isMessageTooLong(err error) bool {
	return errors.Is(err, wsaEMsgSize)
}
