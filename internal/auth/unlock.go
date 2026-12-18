package auth

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/hanzhad/self-hosted-ci-runners/internal/forge"
)

const (
	// DefaultUnlockTimeout bounds --wait readiness and validation retries.
	DefaultUnlockTimeout = 300 * time.Second
	// DefaultPATDir is the default tmpfs directory for owner PAT files.
	DefaultPATDir = "/run/ci-runners/pat.d"

	defaultRetryInterval = 1 * time.Second
	maxStdinTokenBytes   = 16 * 1024
	maxWrappedStdinBytes = 64 * 1024
	maxWrapStderrBytes   = 4096

	ackOK   byte = 1
	ackFail byte = 0
)

var errPermanentUnlock = errors.New("permanent unlock error")

// UnlockClient validates forge credentials via stdin and stores them in PATStore.
type UnlockClient struct {
	PATDir        string
	GitHubBaseURL string
	Validator     forge.CredentialValidator
	TmpfsChecker  TmpfsChecker
	WorkerExe     string
	WorkerArgs    []string
	RetryInterval time.Duration
	WSLCommand    string
	WSLBinary     string
	LimaCommand   string
	LimaInstance  string
	LimaBinary    string
	WrapCommand   string
	WrapRunner    func(ctx context.Context, exe string, args []string, stdin []byte) ([]byte, error)
	LogWriter     io.Writer
}

// UnlockOptions configures one unlock invocation.
type UnlockOptions struct {
	Owner   string
	Wait    bool
	Timeout time.Duration
	Unwrap  bool
	Stdin   io.Reader
}

// Unlock reads a credential strictly from stdin, optionally unwraps it via PIN_VAULT_WRAP,
// validates it with the configured forge.CredentialValidator, and stores it in PATStore.
func (c *UnlockClient) Unlock(ctx context.Context, opts UnlockOptions) error {
	var normOwner string
	if opts.Owner != "" {
		var err error
		normOwner, err = NormalizeOwner(opts.Owner)
		if err != nil {
			return fmt.Errorf("%w: %v", errPermanentUnlock, err)
		}
	}

	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = DefaultUnlockTimeout
	}

	stdin := opts.Stdin
	if stdin == nil {
		stdin = os.Stdin
	}

	var tokenBytes []byte
	var err error
	if opts.Unwrap {
		tokenBytes, err = c.unwrapTokenFromStdin(ctx, stdin)
	} else {
		tokenBytes, err = readTokenFromStdin(stdin)
	}
	if err != nil {
		return err
	}
	defer scrubBytes(tokenBytes)

	return c.unlockPlatform(ctx, tokenBytes, normOwner, opts.Wait, timeout)
}

func (c *UnlockClient) unwrapTokenFromStdin(ctx context.Context, r io.Reader) ([]byte, error) {
	rawInput, err := readRawStdin(r, maxWrappedStdinBytes)
	if err != nil {
		return nil, err
	}
	defer scrubBytes(rawInput)

	exe, err := c.resolveWrapCommand()
	if err != nil {
		return nil, err
	}

	runner := c.WrapRunner
	if runner == nil {
		runner = runWrapCommand
	}

	unwrapped, err := runner(ctx, exe, []string{"unwrap"}, rawInput)
	scrubBytes(rawInput)
	if err != nil {
		scrubBytes(unwrapped)
		wrapErr := fmt.Errorf("unwrap stdin token: %w", err)
		c.logRedactedError(wrapErr)
		return nil, wrapErr
	}
	defer scrubBytes(unwrapped)

	return readTokenFromStdin(bytes.NewReader(unwrapped))
}

func (c *UnlockClient) resolveWrapCommand() (string, error) {
	raw := strings.TrimSpace(c.WrapCommand)
	if raw == "" {
		raw = strings.TrimSpace(os.Getenv("PIN_VAULT_WRAP"))
	}
	if raw == "" {
		return "", fmt.Errorf("%w: PIN_VAULT_WRAP is not set", errPermanentUnlock)
	}

	resolved := raw
	hasSep := strings.ContainsRune(raw, filepath.Separator) || strings.ContainsRune(raw, '/') || strings.ContainsRune(raw, '\\')
	if !hasSep {
		var err error
		resolved, err = exec.LookPath(raw)
		if err != nil {
			return "", fmt.Errorf("%w: locate wrap command %q: %v", errPermanentUnlock, raw, err)
		}
	}

	info, err := os.Stat(resolved)
	if err != nil {
		return "", fmt.Errorf("%w: stat wrap command %q: %v", errPermanentUnlock, resolved, err)
	}
	if info.IsDir() {
		return "", fmt.Errorf("%w: wrap command %q is a directory", errPermanentUnlock, resolved)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o111 == 0 {
		return "", fmt.Errorf("%w: wrap command %q is not executable", errPermanentUnlock, resolved)
	}
	return resolved, nil
}

type limitedBuffer struct {
	buf   bytes.Buffer
	limit int
}

func (w *limitedBuffer) Write(p []byte) (int, error) {
	if w.limit > 0 && w.buf.Len() < w.limit {
		remain := w.limit - w.buf.Len()
		if len(p) > remain {
			_, _ = w.buf.Write(p[:remain])
		} else {
			_, _ = w.buf.Write(p)
		}
	}
	return len(p), nil
}

func runWrapCommand(ctx context.Context, exe string, args []string, stdin []byte) ([]byte, error) {
	cmd := exec.CommandContext(ctx, exe, args...)
	cmd.Stdin = bytes.NewReader(stdin)
	stdout := &limitedBuffer{limit: maxStdinTokenBytes + 1}
	stderr := &limitedBuffer{limit: maxWrapStderrBytes}
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	if err := cmd.Run(); err != nil {
		scrubBytes(stdout.buf.Bytes())
		msg := strings.TrimSpace(stderr.buf.String())
		if msg != "" {
			return nil, fmt.Errorf("%w: %s", err, msg)
		}
		return nil, err
	}

	out := make([]byte, stdout.buf.Len())
	copy(out, stdout.buf.Bytes())
	scrubBytes(stdout.buf.Bytes())
	return out, nil
}

// ValidateAndStore validates tokenBytes via c.Validator and writes the token
// and expiry metadata into PATStore.
func (c *UnlockClient) ValidateAndStore(ctx context.Context, tokenBytes []byte, explicitOwner string) error {
	trimmed := bytes.TrimSpace(tokenBytes)
	if len(trimmed) == 0 {
		return fmt.Errorf("%w: token must not be empty", errPermanentUnlock)
	}
	for _, b := range trimmed {
		if b <= 0x20 || b == 0x7f {
			return fmt.Errorf("%w: token contains invalid whitespace or control character", errPermanentUnlock)
		}
	}

	var normExplicit string
	if explicitOwner != "" {
		var err error
		normExplicit, err = NormalizeOwner(explicitOwner)
		if err != nil {
			return fmt.Errorf("%w: %v", errPermanentUnlock, err)
		}
	}

	if c.Validator == nil {
		return fmt.Errorf("%w: credential validator is not configured", errPermanentUnlock)
	}

	login, rawExpiry, err := c.Validator.Validate(ctx, trimmed)
	if err != nil {
		return err
	}

	targetOwner := normExplicit
	if targetOwner == "" {
		if login == "" {
			return fmt.Errorf("%w: forge validator response missing login", errPermanentUnlock)
		}
		var normErr error
		targetOwner, normErr = NormalizeOwner(login)
		if normErr != nil {
			return fmt.Errorf("%w: forge login %q: %v", errPermanentUnlock, login, normErr)
		}
	}

	var storeOpts []PATStoreOption
	if c.TmpfsChecker != nil {
		storeOpts = append(storeOpts, WithTmpfsChecker(c.TmpfsChecker))
	}
	store := NewPATStore(c.patDir(), storeOpts...)
	return store.Set(targetOwner, string(trimmed), parseTokenExpiration(rawExpiry))
}

func (c *UnlockClient) patDir() string {
	if c.PATDir != "" {
		return c.PATDir
	}
	return DefaultPATDir
}

func (c *UnlockClient) logWriter() io.Writer {
	if c.LogWriter != nil {
		return c.LogWriter
	}
	return os.Stderr
}

func (c *UnlockClient) retryInterval() time.Duration {
	if c.RetryInterval > 0 {
		return c.RetryInterval
	}
	return defaultRetryInterval
}

func (c *UnlockClient) logRedactedError(err error) {
	if err == nil {
		return
	}
	_, _ = fmt.Fprintf(c.logWriter(), "unlock error: %v\n", err)
}

func readRawStdin(r io.Reader, maxBytes int) ([]byte, error) {
	if maxBytes <= 0 {
		return nil, fmt.Errorf("%w: invalid stdin byte limit", errPermanentUnlock)
	}
	raw, err := io.ReadAll(io.LimitReader(r, int64(maxBytes)+1))
	if err != nil {
		scrubBytes(raw)
		return nil, fmt.Errorf("read wrapped payload from stdin: %w", err)
	}
	if len(raw) > maxBytes {
		scrubBytes(raw)
		return nil, fmt.Errorf("%w: wrapped payload exceeds %d bytes", errPermanentUnlock, maxBytes)
	}
	if len(raw) == 0 {
		return nil, fmt.Errorf("%w: empty wrapped payload on stdin", errPermanentUnlock)
	}
	return raw, nil
}

func readTokenFromStdin(r io.Reader) ([]byte, error) {
	raw, err := io.ReadAll(io.LimitReader(r, maxStdinTokenBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read token from stdin: %w", err)
	}
	defer scrubBytes(raw)

	if len(raw) > maxStdinTokenBytes {
		return nil, fmt.Errorf("%w: stdin token exceeds %d bytes", errPermanentUnlock, maxStdinTokenBytes)
	}

	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("%w: empty token on stdin", errPermanentUnlock)
	}

	out := make([]byte, len(trimmed))
	copy(out, trimmed)
	return out, nil
}

func scrubBytes(b []byte) {
	for i := range b {
		b[i] = 0
	}
}

func parseTokenExpiration(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "unknown"
	}

	layouts := []string{
		time.RFC3339,
		"2006-01-02 15:04:05 MST",
		"2006-01-02 15:04:05 -0700 MST",
		"2006-01-02 15:04:05 -0700",
		"2006-01-02",
	}
	for _, layout := range layouts {
		if parsed, err := time.Parse(layout, trimmed); err == nil {
			return parsed.UTC().Format("2006-01-02")
		}
	}
	return "unknown"
}

func isPermanentUnlockError(err error) bool {
	return errors.Is(err, errPermanentUnlock) || errors.Is(err, forge.ErrPermanentAuth)
}
