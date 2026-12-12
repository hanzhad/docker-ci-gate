//go:build unix

package main

import (
	"context"

	"github.com/hanzhad/docker-ci-gate/internal/auth"
)

func runUnlockWaitWorker(ctx context.Context, client *auth.UnlockClient, opts auth.UnlockOptions) error {
	return client.RunWaitWorker(ctx, opts)
}
