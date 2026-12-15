//go:build windows

package auth

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

func (c *UnlockClient) unlockPlatform(ctx context.Context, tokenBytes []byte, normOwner string, wait bool, timeout time.Duration) error {
	args := buildWSLUnlockArgs(c.WSLBinary, normOwner, wait, timeout, c.GitHubBaseURL)
	wslCmd := c.WSLCommand
	if wslCmd == "" {
		wslCmd = "wsl.exe"
	}

	cmd := exec.CommandContext(ctx, wslCmd, args...)
	cmd.Stdin = bytes.NewReader(tokenBytes)
	cmd.Stderr = c.logWriter()

	if err := cmd.Run(); err != nil {
		wslErr := fmt.Errorf("wsl unlock failed: %w", err)
		c.logRedactedError(wslErr)
		return wslErr
	}
	return nil
}

func buildWSLUnlockArgs(wslBinary, normOwner string, wait bool, timeout time.Duration, githubBaseURL string) []string {
	if wslBinary == "" {
		wslBinary = "ci-runners"
	}
	args := []string{"--exec", wslBinary, "unlock", "--stdin"}
	if normOwner != "" {
		args = append(args, "--owner", normOwner)
	}
	if wait {
		args = append(args, "--wait")
	}
	if timeout > 0 {
		args = append(args, "--timeout", timeout.String())
	}
	if ghURL := strings.TrimSpace(githubBaseURL); ghURL != "" {
		args = append(args, "--github-url", ghURL)
	}
	return args
}
