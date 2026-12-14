//go:build unix && !darwin

package auth

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

func (c *UnlockClient) unlockPlatform(ctx context.Context, tokenBytes []byte, normOwner string, wait bool, timeout time.Duration) error {
	if !wait {
		return c.ValidateAndStore(ctx, tokenBytes, normOwner)
	}
	return c.unlockWait(ctx, tokenBytes, normOwner, timeout)
}

type ackReadResult struct {
	n   int
	b   byte
	err error
}

func (c *UnlockClient) buildWaitWorkerArgs(normOwner string, timeout time.Duration) []string {
	if len(c.WorkerArgs) > 0 {
		args := make([]string, len(c.WorkerArgs))
		copy(args, c.WorkerArgs)
		return args
	}
	args := []string{"unlock", "--wait-worker", "--timeout", timeout.String(), "--pat-dir", c.patDir()}
	if normOwner != "" {
		args = append(args, "--owner", normOwner)
	}
	if ghURL := strings.TrimSpace(c.GitHubBaseURL); ghURL != "" {
		args = append(args, "--github-url", ghURL)
	}
	return args
}

func (c *UnlockClient) unlockWait(ctx context.Context, tokenBytes []byte, normOwner string, timeout time.Duration) error {
	exe := c.WorkerExe
	if exe == "" {
		var err error
		exe, err = os.Executable()
		if err != nil {
			return fmt.Errorf("resolve executable for unlock --wait: %w", err)
		}
	}

	args := c.buildWaitWorkerArgs(normOwner, timeout)

	tokR, tokW, err := os.Pipe()
	if err != nil {
		return fmt.Errorf("create token pipe: %w", err)
	}
	ackR, ackW, err := os.Pipe()
	if err != nil {
		_ = tokR.Close()
		_ = tokW.Close()
		return fmt.Errorf("create ack pipe: %w", err)
	}

	cmd := exec.Command(exe, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.ExtraFiles = []*os.File{tokR, ackW}
	cmd.Stderr = c.logWriter()

	if err := cmd.Start(); err != nil {
		_ = tokR.Close()
		_ = tokW.Close()
		_ = ackR.Close()
		_ = ackW.Close()
		scrubBytes(tokenBytes)
		startErr := fmt.Errorf("start unlock --wait worker: %w", err)
		c.logRedactedError(startErr)
		return startErr
	}

	// Close child-owned pipe ends in the parent immediately.
	_ = tokR.Close()
	_ = ackW.Close()

	_, writeErr := tokW.Write(tokenBytes)
	closeErr := tokW.Close()
	scrubBytes(tokenBytes)
	if writeErr != nil || closeErr != nil {
		_ = ackR.Close()
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		_ = cmd.Wait()
		pipeErr := errors.New("deliver token to unlock --wait worker: pipe write failed")
		c.logRedactedError(pipeErr)
		return pipeErr
	}

	ch := make(chan ackReadResult, 1)
	go func() {
		var buf [1]byte
		n, rErr := ackR.Read(buf[:])
		ch <- ackReadResult{n: n, b: buf[0], err: rErr}
	}()

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case res := <-ch:
		_ = ackR.Close()
		if res.err == nil && res.n == 1 && res.b == ackOK {
			go func() {
				_ = cmd.Wait()
			}()
			return nil
		}
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		_ = cmd.Wait()
		ackErr := errors.New("unlock --wait worker failed before acknowledging")
		c.logRedactedError(ackErr)
		return ackErr
	case <-timer.C:
		_ = ackR.Close()
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		_ = cmd.Wait()
		<-ch
		timeoutErr := fmt.Errorf("unlock --wait timed out after %s", timeout)
		c.logRedactedError(timeoutErr)
		return timeoutErr
	case <-ctx.Done():
		_ = ackR.Close()
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		_ = cmd.Wait()
		<-ch
		cancelErr := fmt.Errorf("unlock --wait cancelled: %w", ctx.Err())
		c.logRedactedError(cancelErr)
		return cancelErr
	}
}

// RunWaitWorker runs inside the detached child process spawned by unlock --wait.
// It reads the PAT from fd 3, retries readiness/validation until timeout, stores
// the PAT in PATStore, scrubs memory, and writes a 1-byte ACK on fd 4.
func (c *UnlockClient) RunWaitWorker(ctx context.Context, opts UnlockOptions) error {
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = DefaultUnlockTimeout
	}

	tokR := os.NewFile(3, "token-pipe")
	ackW := os.NewFile(4, "ack-pipe")
	if tokR == nil || ackW == nil {
		if tokR != nil {
			_ = tokR.Close()
		}
		if ackW != nil {
			_ = ackW.Close()
		}
		return errors.New("unlock wait worker requires fd 3 and fd 4 pipes")
	}
	defer ackW.Close()

	tokenBytes, err := readTokenFromStdin(tokR)
	_ = tokR.Close()
	if err != nil {
		_, _ = ackW.Write([]byte{ackFail})
		c.logRedactedError(err)
		return err
	}
	defer scrubBytes(tokenBytes)

	deadline := time.Now().Add(timeout)
	interval := c.retryInterval()
	var lastErr error

	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			break
		}

		attemptCtx, cancel := context.WithDeadline(ctx, deadline)
		err := c.ValidateAndStore(attemptCtx, tokenBytes, opts.Owner)
		cancel()
		if err == nil {
			scrubBytes(tokenBytes)
			if _, wErr := ackW.Write([]byte{ackOK}); wErr != nil {
				return fmt.Errorf("write unlock ACK: %w", wErr)
			}
			return nil
		}

		lastErr = err
		if isPermanentUnlockError(err) {
			scrubBytes(tokenBytes)
			_, _ = ackW.Write([]byte{ackFail})
			c.logRedactedError(err)
			return err
		}

		if ctx.Err() != nil {
			lastErr = ctx.Err()
			break
		}

		remaining = time.Until(deadline)
		if remaining <= 0 {
			break
		}
		waitDur := interval
		if remaining < waitDur {
			waitDur = remaining
		}
		timer := time.NewTimer(waitDur)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			lastErr = ctx.Err()
			scrubBytes(tokenBytes)
			_, _ = ackW.Write([]byte{ackFail})
			cancelErr := fmt.Errorf("unlock wait worker cancelled: %w", lastErr)
			c.logRedactedError(cancelErr)
			return cancelErr
		}
	}

	scrubBytes(tokenBytes)
	_, _ = ackW.Write([]byte{ackFail})
	if lastErr == nil {
		lastErr = context.DeadlineExceeded
	}
	timeoutErr := fmt.Errorf("unlock wait worker timed out after %s: %w", timeout, lastErr)
	c.logRedactedError(timeoutErr)
	return timeoutErr
}
