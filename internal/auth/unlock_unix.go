//go:build unix

package auth

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

// SpawnUnlockWorker launches a Setsid-detached worker passing the PAT via
// ExtraFiles (fd 3) and waits for a synchronous ACK on fd 4.
func SpawnUnlockWorker(exePath string, args []string, token []byte, waitTimeout time.Duration) error {
	if len(strings.TrimSpace(string(token))) == 0 {
		return errors.New("empty token")
	}
	patR, patW, err := os.Pipe()
	if err != nil {
		return fmt.Errorf("create pat pipe: %w", err)
	}
	ackR, ackW, err := os.Pipe()
	if err != nil {
		_ = patR.Close()
		_ = patW.Close()
		return fmt.Errorf("create ack pipe: %w", err)
	}

	cmd := exec.Command(exePath, args...)
	cmd.ExtraFiles = []*os.File{patR, ackW}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Stderr = os.Stderr

	if err := cmd.Start(); err != nil {
		_ = patR.Close()
		_ = patW.Close()
		_ = ackR.Close()
		_ = ackW.Close()
		return fmt.Errorf("start unlock worker: %w", err)
	}
	_ = patR.Close()
	_ = ackW.Close()

	_, writeErr := patW.Write(token)
	_ = patW.Close()
	if writeErr != nil {
		_ = ackR.Close()
		return fmt.Errorf("stream pat to worker: %w", writeErr)
	}

	if waitTimeout <= 0 {
		waitTimeout = 10 * time.Second
	}
	type ackResult struct {
		line string
		err  error
	}
	ch := make(chan ackResult, 1)
	go func() {
		defer ackR.Close()
		r := bufio.NewReader(ackR)
		line, err := r.ReadString('\n')
		ch <- ackResult{line: strings.TrimSpace(line), err: err}
	}()

	select {
	case res := <-ch:
		if res.err != nil && !errors.Is(res.err, io.EOF) {
			return fmt.Errorf("read worker ack: %w", res.err)
		}
		if res.line == "OK" {
			return nil
		}
		if strings.HasPrefix(res.line, "ERR:") {
			return errors.New(strings.TrimPrefix(res.line, "ERR:"))
		}
		return fmt.Errorf("unexpected unlock worker ack: %q", res.line)
	case <-time.After(waitTimeout):
		return errors.New("timed out waiting for unlock worker ack")
	}
}

// ReadUnlockFDs reads the PAT from fd 3 and returns an ack sender bound to fd 4.
func ReadUnlockFDs(patFD, ackFD uintptr) (string, func(error) error, error) {
	patFile := os.NewFile(patFD, "pat-fd")
	ackFile := os.NewFile(ackFD, "ack-fd")
	if patFile == nil || ackFile == nil {
		return "", nil, errors.New("missing unlock file descriptors")
	}
	defer patFile.Close()

	raw, err := io.ReadAll(io.LimitReader(patFile, 16<<10))
	if err != nil {
		_ = ackFile.Close()
		return "", nil, err
	}
	sendAck := func(ackErr error) error {
		defer ackFile.Close()
		if ackErr != nil {
			_, werr := fmt.Fprintf(ackFile, "ERR:%s\n", strings.ReplaceAll(ackErr.Error(), "\n", " "))
			return werr
		}
		_, werr := io.WriteString(ackFile, "OK\n")
		return werr
	}
	return strings.TrimSpace(string(raw)), sendAck, nil
}
