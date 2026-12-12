//go:build windows

package auth

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
)

// UnlockViaWSL delegates unlock on Windows to WSL2 via wsl.exe --exec,
// streaming the PAT strictly over stdin.
func UnlockViaWSL(ctx context.Context, distro, remoteBin, owner string, wait bool, token []byte) error {
	if len(strings.TrimSpace(string(token))) == 0 {
		return errors.New("empty token")
	}
	if remoteBin == "" {
		remoteBin = "ci-gate"
	}
	args := []string{}
	if distro != "" {
		args = append(args, "-d", distro)
	}
	args = append(args, "--exec", remoteBin, "unlock", "--stdin")
	if wait {
		args = append(args, "--wait")
	}
	if owner != "" {
		if err := ValidateOwner(owner); err != nil {
			return err
		}
		args = append(args, "--owner", owner)
	}

	cmd := exec.CommandContext(ctx, "wsl.exe", args...)
	cmd.Stdin = bytes.NewReader(token)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("wsl unlock failed: %w", err)
	}
	return nil
}
