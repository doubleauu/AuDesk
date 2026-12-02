//go:build !windows

package transport

import (
	"errors"
	"syscall"
)

func isMessageTooLong(err error) bool {
	return errors.Is(err, syscall.EMSGSIZE)
}
