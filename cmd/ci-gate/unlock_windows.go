//go:build windows

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/hanzhad/docker-ci-gate/internal/auth"
)

func runUnlock(args []string) error {
	fs := flag.NewFlagSet("unlock", flag.ContinueOnError)
	fromStdin := fs.Bool("stdin", false, "read PAT from stdin")
	wait := fs.Bool("wait", false, "wait for WSL unlock worker ack")
	owner := fs.String("owner", "", "GitHub owner/org (defaults to GET /user)")
	distro := fs.String("wsl-distro", "", "optional WSL distro name")
	remoteBin := fs.String("wsl-bin", "ci-gate", "remote ci-gate path inside WSL")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if !*fromStdin {
		return errors.New("unlock requires --stdin")
	}
	raw, err := io.ReadAll(io.LimitReader(os.Stdin, 16<<10))
	if err != nil {
		return fmt.Errorf("read PAT from stdin: %w", err)
	}
	token := strings.TrimSpace(string(raw))
	if token == "" {
		return errors.New("empty PAT on stdin")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return auth.UnlockViaWSL(ctx, *distro, *remoteBin, *owner, *wait, []byte(token))
}
