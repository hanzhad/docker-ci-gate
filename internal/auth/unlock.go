package auth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const (
	// DefaultUnlockTimeout bounds --wait readiness and validation retries.
	DefaultUnlockTimeout = 300 * time.Second
	// DefaultGitHubAPIURL is the default GitHub REST API base URL.
	DefaultGitHubAPIURL = "https://api.github.com"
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

// UnlockClient validates GitHub PATs via stdin and stores them in PATStore.
type UnlockClient struct {
	PATDir        string
	GitHubBaseURL string
	HTTPClient    *http.Client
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

type githubUserResponse struct {
	Login string `json:"login"`
}

// Unlock reads a PAT strictly from stdin, optionally unwraps it via PIN_VAULT_WRAP,
// validates it against GitHub GET /user, and stores it in PATStore.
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

// ValidateAndStore validates tokenBytes against GET /user and writes the token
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

	login, expiry, err := c.validateTokenWithGitHub(ctx, trimmed)
	if err != nil {
		return err
	}

	targetOwner := normExplicit
	if targetOwner == "" {
		if login == "" {
			return fmt.Errorf("%w: github /user response missing login", errPermanentUnlock)
		}
		var normErr error
		targetOwner, normErr = NormalizeOwner(login)
		if normErr != nil {
			return fmt.Errorf("%w: github login %q: %v", errPermanentUnlock, login, normErr)
		}
	}

	var storeOpts []PATStoreOption
	if c.TmpfsChecker != nil {
		storeOpts = append(storeOpts, WithTmpfsChecker(c.TmpfsChecker))
	}
	store := NewPATStore(c.patDir(), storeOpts...)
	return store.Set(targetOwner, string(trimmed), expiry)
}

func (c *UnlockClient) validateTokenWithGitHub(ctx context.Context, tokenBytes []byte) (string, string, error) {
	baseURL := strings.TrimRight(c.GitHubBaseURL, "/")
	if baseURL == "" {
		baseURL = DefaultGitHubAPIURL
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/user", nil)
	if err != nil {
		return "", "", fmt.Errorf("build github /user request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+string(tokenBytes))
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "self-hosted-ci-runners")

	client := c.httpClient()
	resp, err := client.Do(req)
	if err != nil {
		return "", "", fmt.Errorf("request github /user: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusUnauthorized {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64*1024))
		return "", "", fmt.Errorf("%w: github /user returned HTTP %d", errPermanentUnlock, resp.StatusCode)
	}
	if resp.StatusCode == http.StatusForbidden {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64*1024))
		if isRateLimitForbidden(resp.Header) {
			return "", "", fmt.Errorf("github /user rate limited (HTTP 403)")
		}
		return "", "", fmt.Errorf("%w: github /user returned HTTP %d", errPermanentUnlock, resp.StatusCode)
	}
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64*1024))
		return "", "", fmt.Errorf("%w: github /user redirect blocked (HTTP %d)", errPermanentUnlock, resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64*1024))
		return "", "", fmt.Errorf("github /user returned HTTP %d", resp.StatusCode)
	}

	var user githubUserResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1024*1024)).Decode(&user); err != nil {
		return "", "", fmt.Errorf("decode github /user response: %w", err)
	}

	expiry := parseTokenExpiration(resp.Header.Get("GitHub-Authentication-Token-Expiration"))
	return user.Login, expiry, nil
}

func (c *UnlockClient) httpClient() *http.Client {
	if c.HTTPClient != nil {
		clone := *c.HTTPClient
		clone.CheckRedirect = func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}
		return &clone
	}
	return &http.Client{
		Timeout: 15 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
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

func isRateLimitForbidden(h http.Header) bool {
	if strings.TrimSpace(h.Get("Retry-After")) != "" {
		return true
	}
	return strings.TrimSpace(h.Get("X-RateLimit-Remaining")) == "0"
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
	return errors.Is(err, errPermanentUnlock)
}
