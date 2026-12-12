//go:build unix

package control

import (
	"errors"
	"syscall"
)

func isStaleUnixSocketErr(err error) bool {
	return errors.Is(err, syscall.ECONNREFUSED)
}
