//go:build darwin

package auth

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

func (c *UnlockClient) unlockPlatform(ctx context.Context, tokenBytes []byte, normOwner string, wait bool, timeout time.Duration) error {
	args := BuildLimaUnlockArgs(c.LimaInstance, c.LimaBinary, normOwner, wait, timeout, c.GitHubBaseURL)
	limaCmd := strings.TrimSpace(c.LimaCommand)
	if limaCmd == "" {
		limaCmd = "limactl"
	}

	cmd := exec.CommandContext(ctx, limaCmd, args...)
	cmd.Stdin = bytes.NewReader(tokenBytes)
	cmd.Stderr = c.logWriter()

	if err := cmd.Run(); err != nil {
		limaErr := fmt.Errorf("limactl unlock failed: %w", err)
		c.logRedactedError(limaErr)
		return limaErr
	}
	return nil
}

// RunWaitWorker returns an error on darwin because unlock forwards to the Lima guest.
func (c *UnlockClient) RunWaitWorker(context.Context, UnlockOptions) error {
	return errors.New("--wait-worker is only supported on non-darwin unix")
}
