//go:build unix && !darwin

package main

import (
	"context"
	"errors"
	"syscall"

	"github.com/hanzhad/self-hosted-ci-runners/internal/auth"
)

func isPipeFD(fd int) bool {
	var st syscall.Stat_t
	if err := syscall.Fstat(fd, &st); err != nil {
		return false
	}
	return uint32(st.Mode)&syscall.S_IFMT == syscall.S_IFIFO
}

func runUnlockWaitWorker(ctx context.Context, client *auth.UnlockClient, opts auth.UnlockOptions) error {
	if !isPipeFD(3) || !isPipeFD(4) {
		return errors.New("unlock wait worker requires fd 3 and fd 4 pipes")
	}
	return client.RunWaitWorker(ctx, opts)
}
