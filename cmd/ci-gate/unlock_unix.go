//go:build unix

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
	"github.com/hanzhad/docker-ci-gate/internal/forge"
)

func runUnlock(args []string) error {
	fs := flag.NewFlagSet("unlock", flag.ContinueOnError)
	fromStdin := fs.Bool("stdin", false, "read PAT from stdin")
	wait := fs.Bool("wait", false, "wait for detached worker ack")
	owner := fs.String("owner", "", "GitHub owner/org (defaults to GET /user)")
	patDir := fs.String("pat-dir", "/run/gate/pat.d", "tmpfs PAT directory")
	apiBase := fs.String("api-base", "", "override GitHub API base URL")
	workerMode := fs.Bool("_worker", false, "internal detached unlock worker mode")
	if err := fs.Parse(args); err != nil {
		return err
	}

	if *workerMode {
		token, sendAck, err := auth.ReadUnlockFDs(3, 4)
		if err != nil {
			return err
		}
		storeErr := storeUnlockedPAT(*apiBase, *patDir, *owner, token)
		_ = sendAck(storeErr)
		return storeErr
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

	if *wait {
		exe, err := os.Executable()
		if err != nil {
			return fmt.Errorf("resolve executable: %w", err)
		}
		workerArgs := []string{"unlock", "--_worker", "--pat-dir", *patDir}
		if *owner != "" {
			workerArgs = append(workerArgs, "--owner", *owner)
		}
		if *apiBase != "" {
			workerArgs = append(workerArgs, "--api-base", *apiBase)
		}
		return auth.SpawnUnlockWorker(exe, workerArgs, []byte(token), 15*time.Second)
	}

	return storeUnlockedPAT(*apiBase, *patDir, *owner, token)
}

func storeUnlockedPAT(apiBase, patDir, requestedOwner, token string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	adapter := forge.NewGitHubAdapter(apiBase, nil, nil)
	resolvedOwner, err := auth.ResolveUnlockOwner(ctx, requestedOwner, token, adapter)
	if err != nil {
		return err
	}
	store := auth.NewPATStore(patDir)
	return store.WriteOwnerPAT(resolvedOwner, token)
}
