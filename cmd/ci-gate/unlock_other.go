//go:build !unix || darwin

package main

import (
	"context"
	"errors"

	"github.com/hanzhad/docker-ci-gate/internal/auth"
)

func runUnlockWaitWorker(context.Context, *auth.UnlockClient, auth.UnlockOptions) error {
	return errors.New("--wait-worker is only supported on unix")
}
