//go:build unix && !darwin

package auth

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func TestPATStorePermissionAndSymlinkRejections(t *testing.T) {
	base := t.TempDir()
	patDir := filepath.Join(base, "pat.d")
	store := NewPATStore(patDir, WithTmpfsChecker(okTmpfs))

	if err := store.Set("alpha", "synthetic-pat-perm-0001", "2027-02-02"); err != nil {
		t.Fatalf("Set failed: %v", err)
	}

	// Wrong file mode on token file.
	tokenPath := filepath.Join(patDir, "alpha")
	if err := os.Chmod(tokenPath, 0o644); err != nil {
		t.Fatalf("Chmod failed: %v", err)
	}
	if _, err := store.GetToken("alpha"); !errors.Is(err, ErrBadPermissions) {
		t.Fatalf("GetToken with 0644 err = %v, want ErrBadPermissions", err)
	}
	if _, err := store.ListOwners(); !errors.Is(err, ErrBadPermissions) {
		t.Fatalf("ListOwners with 0644 token err = %v, want ErrBadPermissions", err)
	}
	_ = os.Chmod(tokenPath, 0o600)

	// Wrong file mode on expiry file.
	expiryPath := filepath.Join(patDir, "alpha.expiry")
	if err := os.Chmod(expiryPath, 0o644); err != nil {
		t.Fatalf("Chmod expiry failed: %v", err)
	}
	if _, err := store.ListOwners(); !errors.Is(err, ErrBadPermissions) {
		t.Fatalf("ListOwners with 0644 expiry err = %v, want ErrBadPermissions", err)
	}
	_ = os.Chmod(expiryPath, 0o600)

	// Wrong dir mode on pat.d.
	if err := os.Chmod(patDir, 0o755); err != nil {
		t.Fatalf("Chmod patDir failed: %v", err)
	}
	if _, err := store.GetToken("alpha"); !errors.Is(err, ErrBadPermissions) {
		t.Fatalf("GetToken with 0755 pat.d err = %v, want ErrBadPermissions", err)
	}
	if err := store.Set("alpha", "synthetic-pat-perm-0002", "unknown"); !errors.Is(err, ErrBadPermissions) {
		t.Fatalf("Set with 0755 pat.d err = %v, want ErrBadPermissions", err)
	}
	_ = os.Chmod(patDir, 0o700)

	// Symlink target token file rejected on both GetToken and Set.
	decoy := filepath.Join(base, "decoy")
	if err := os.WriteFile(decoy, []byte("decoy-token"), 0o600); err != nil {
		t.Fatalf("WriteFile decoy failed: %v", err)
	}
	symToken := filepath.Join(patDir, "beta")
	if err := os.Symlink(decoy, symToken); err != nil {
		t.Fatalf("Symlink token failed: %v", err)
	}
	if _, err := store.GetToken("beta"); !errors.Is(err, ErrSymlink) {
		t.Fatalf("GetToken symlink err = %v, want ErrSymlink", err)
	}
	if err := store.Set("beta", "synthetic-pat-perm-0003", "unknown"); !errors.Is(err, ErrSymlink) {
		t.Fatalf("Set over symlink err = %v, want ErrSymlink", err)
	}
	_ = os.Remove(symToken)

	// Symlink pat.d rejected.
	realDir := filepath.Join(base, "real-pat.d")
	if err := os.Mkdir(realDir, 0o700); err != nil {
		t.Fatalf("Mkdir real-pat.d failed: %v", err)
	}
	symPatDir := filepath.Join(base, "sym-pat.d")
	if err := os.Symlink(realDir, symPatDir); err != nil {
		t.Fatalf("Symlink pat.d failed: %v", err)
	}
	symStore := NewPATStore(symPatDir, WithTmpfsChecker(okTmpfs))
	if err := symStore.Set("alpha", "synthetic-pat-perm-0001", "unknown"); !errors.Is(err, ErrSymlink) {
		t.Fatalf("Set on symlink pat.d err = %v, want ErrSymlink", err)
	}
	if _, err := symStore.GetToken("alpha"); !errors.Is(err, ErrSymlink) {
		t.Fatalf("GetToken on symlink pat.d err = %v, want ErrSymlink", err)
	}

	// Symlink baseDir rejected.
	symBase := filepath.Join(base, "sym-base")
	if err := os.Symlink(base, symBase); err != nil {
		t.Fatalf("Symlink base failed: %v", err)
	}
	symBaseStore := NewPATStore(filepath.Join(symBase, "pat.d"), WithTmpfsChecker(okTmpfs))
	if err := symBaseStore.Set("alpha", "synthetic-pat-perm-0001", "unknown"); !errors.Is(err, ErrSymlink) {
		t.Fatalf("Set on symlink baseDir err = %v, want ErrSymlink", err)
	}
}

func TestAPITokenRejectsSymlinkAndBadPermissions(t *testing.T) {
	dir := t.TempDir()
	realToken := filepath.Join(dir, "real.token")
	if err := os.WriteFile(realToken, []byte(strings.Repeat("a", 64)), 0o600); err != nil {
		t.Fatalf("WriteFile failed: %v", err)
	}

	// Wrong permissions rejected.
	if err := os.Chmod(realToken, 0o644); err != nil {
		t.Fatalf("Chmod failed: %v", err)
	}
	if _, err := LoadAPIToken(realToken); !errors.Is(err, ErrBadPermissions) {
		t.Fatalf("LoadAPIToken with 0644 err = %v, want ErrBadPermissions", err)
	}
	_ = os.Chmod(realToken, 0o600)

	// Symlink token file rejected by both LoadAPIToken and LoadOrCreateAPIToken.
	symToken := filepath.Join(dir, "api.token")
	if err := os.Symlink(realToken, symToken); err != nil {
		t.Fatalf("Symlink failed: %v", err)
	}
	if _, err := LoadAPIToken(symToken); !errors.Is(err, ErrSymlink) {
		t.Fatalf("LoadAPIToken symlink err = %v, want ErrSymlink", err)
	}
	if _, err := LoadOrCreateAPIToken(symToken); !errors.Is(err, ErrSymlink) {
		t.Fatalf("LoadOrCreateAPIToken symlink err = %v, want ErrSymlink", err)
	}

	// Symlink parent dir rejected.
	symDir := filepath.Join(dir, "sym-state")
	if err := os.Symlink(dir, symDir); err != nil {
		t.Fatalf("Symlink dir failed: %v", err)
	}
	if _, err := LoadAPIToken(filepath.Join(symDir, "real.token")); !errors.Is(err, ErrSymlink) {
		t.Fatalf("LoadAPIToken symlink parent err = %v, want ErrSymlink", err)
	}
}

func TestUnlockWaitWorkerHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_UNLOCK_WAIT_WORKER") != "1" {
		return
	}

	// Verify detached session leader via Setsid: true.
	pgid, err := syscall.Getpgid(0)
	if err != nil {
		_, _ = os.Stderr.WriteString("getpgid failed\n")
		os.Exit(2)
	}
	if pgid != os.Getpid() {
		_, _ = os.Stderr.WriteString("worker is not process group leader\n")
		os.Exit(2)
	}
	if runtime.GOOS == "linux" {
		if statBytes, rErr := os.ReadFile("/proc/self/stat"); rErr == nil {
			statStr := string(statBytes)
			if closeParen := strings.LastIndexByte(statStr, ')'); closeParen >= 0 {
				fields := strings.Fields(statStr[closeParen+1:])
				// fields[0]=state, fields[1]=ppid, fields[2]=pgrp, fields[3]=session
				if len(fields) >= 4 {
					if sid, pErr := strconv.Atoi(fields[3]); pErr != nil || sid != os.Getpid() {
						_, _ = os.Stderr.WriteString("worker is not a new session leader\n")
						os.Exit(2)
					}
				}
			}
		}
	}

	// Verify token was NOT passed via args or environment.
	for _, arg := range os.Args {
		if strings.Contains(arg, "synthetic-pat") {
			_, _ = os.Stderr.WriteString("token leaked in args\n")
			os.Exit(2)
		}
	}
	for _, env := range os.Environ() {
		if strings.Contains(env, "synthetic-pat") {
			_, _ = os.Stderr.WriteString("token leaked in env\n")
			os.Exit(2)
		}
	}

	timeout, err := time.ParseDuration(os.Getenv("CI_RUNNERS_TEST_TIMEOUT"))
	if err != nil {
		timeout = 5 * time.Second
	}

	ghURL := os.Getenv("CI_RUNNERS_TEST_GITHUB_URL")
	client := &UnlockClient{
		PATDir:        os.Getenv("CI_RUNNERS_TEST_PAT_DIR"),
		GitHubBaseURL: ghURL,
		Validator:     testHTTPValidator(ghURL),
		TmpfsChecker:  okTmpfs,
		RetryInterval: 25 * time.Millisecond,
	}
	if err := client.RunWaitWorker(context.Background(), UnlockOptions{
		Owner:   os.Getenv("CI_RUNNERS_TEST_OWNER"),
		Timeout: timeout,
	}); err != nil {
		os.Exit(1)
	}
	os.Exit(0)
}

func TestUnlockWaitDetachedWorkerSuccessWithRetries(t *testing.T) {
	const secret = "synthetic-pat-wait-0001"
	var attempts atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/user" {
			http.NotFound(w, r)
			return
		}
		if attempts.Add(1) < 3 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("GitHub-Authentication-Token-Expiration", "2027-09-01 00:00:00 UTC")
		_, _ = io.WriteString(w, `{"login":"Wait-Owner"}`)
	}))
	defer srv.Close()

	patDir := filepath.Join(t.TempDir(), "pat.d")
	t.Setenv("GO_WANT_UNLOCK_WAIT_WORKER", "1")
	t.Setenv("CI_RUNNERS_TEST_PAT_DIR", patDir)
	t.Setenv("CI_RUNNERS_TEST_GITHUB_URL", srv.URL)
	t.Setenv("CI_RUNNERS_TEST_OWNER", "")
	t.Setenv("CI_RUNNERS_TEST_TIMEOUT", "5s")

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable failed: %v", err)
	}

	var logBuf bytes.Buffer
	client := &UnlockClient{
		PATDir:     patDir,
		WorkerExe:  exe,
		WorkerArgs: []string{"-test.run=^TestUnlockWaitWorkerHelperProcess$"},
		LogWriter:  &logBuf,
	}

	err = client.Unlock(context.Background(), UnlockOptions{
		Wait:    true,
		Timeout: 5 * time.Second,
		Stdin:   strings.NewReader(secret + "\n"),
	})
	if err != nil {
		t.Fatalf("Unlock --wait failed: %v (logs: %s)", err, logBuf.String())
	}

	if attempts.Load() < 3 {
		t.Fatalf("expected >= 3 retry attempts, got %d", attempts.Load())
	}

	store := NewPATStore(patDir, WithTmpfsChecker(okTmpfs))
	got, err := store.GetToken("wait-owner")
	if err != nil {
		t.Fatalf("GetToken(wait-owner) failed: %v", err)
	}
	if got != secret {
		t.Fatalf("stored token = %q, want %q", got, secret)
	}
}

func TestUnlockWaitTimeoutRedactsError(t *testing.T) {
	const secret = "synthetic-pat-timeout-0002"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	patDir := filepath.Join(t.TempDir(), "pat.d")
	t.Setenv("GO_WANT_UNLOCK_WAIT_WORKER", "1")
	t.Setenv("CI_RUNNERS_TEST_PAT_DIR", patDir)
	t.Setenv("CI_RUNNERS_TEST_GITHUB_URL", srv.URL)
	t.Setenv("CI_RUNNERS_TEST_OWNER", "octo")
	t.Setenv("CI_RUNNERS_TEST_TIMEOUT", "150ms")

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable failed: %v", err)
	}

	var logBuf bytes.Buffer
	client := &UnlockClient{
		PATDir:     patDir,
		WorkerExe:  exe,
		WorkerArgs: []string{"-test.run=^TestUnlockWaitWorkerHelperProcess$"},
		LogWriter:  &logBuf,
	}

	err = client.Unlock(context.Background(), UnlockOptions{
		Owner:   "octo",
		Wait:    true,
		Timeout: 150 * time.Millisecond,
		Stdin:   strings.NewReader(secret),
	})
	if err == nil {
		t.Fatal("expected timeout error, got nil")
	}
	if strings.Contains(err.Error(), secret) || strings.Contains(logBuf.String(), secret) {
		t.Fatal("timeout error or logs leaked raw PAT")
	}
}

func TestUnlockWaitPermanentAuthFailureFailsFast(t *testing.T) {
	const secret = "synthetic-pat-unauth-0003"
	var attempts atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()

	patDir := filepath.Join(t.TempDir(), "pat.d")
	t.Setenv("GO_WANT_UNLOCK_WAIT_WORKER", "1")
	t.Setenv("CI_RUNNERS_TEST_PAT_DIR", patDir)
	t.Setenv("CI_RUNNERS_TEST_GITHUB_URL", srv.URL)
	t.Setenv("CI_RUNNERS_TEST_OWNER", "octo")
	t.Setenv("CI_RUNNERS_TEST_TIMEOUT", "10s")

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable failed: %v", err)
	}

	var logBuf bytes.Buffer
	client := &UnlockClient{
		PATDir:     patDir,
		WorkerExe:  exe,
		WorkerArgs: []string{"-test.run=^TestUnlockWaitWorkerHelperProcess$"},
		LogWriter:  &logBuf,
	}

	err = client.Unlock(context.Background(), UnlockOptions{
		Owner:   "octo",
		Wait:    true,
		Timeout: 10 * time.Second,
		Stdin:   strings.NewReader(secret),
	})
	if err == nil {
		t.Fatal("expected error on 401 unauthorized, got nil")
	}
	if attempts.Load() != 1 {
		t.Fatalf("expected 1 attempt on 401, got %d", attempts.Load())
	}
	if strings.Contains(err.Error(), secret) || strings.Contains(logBuf.String(), secret) {
		t.Fatal("401 error or logs leaked raw PAT")
	}
}

func TestBuildWaitWorkerArgsForwardsGitHubURL(t *testing.T) {
	cDefault := &UnlockClient{}
	gotDefault := cDefault.buildWaitWorkerArgs("octo", 300*time.Second)
	wantDefault := []string{"unlock", "--wait-worker", "--timeout", "5m0s", "--pat-dir", "/run/ci-runners/pat.d", "--owner", "octo"}
	if strings.Join(gotDefault, "\x00") != strings.Join(wantDefault, "\x00") {
		t.Fatalf("buildWaitWorkerArgs(default) = %v, want %v", gotDefault, wantDefault)
	}

	cCustom := &UnlockClient{
		PATDir:        "/tmp/custom-pat.d",
		GitHubBaseURL: "http://127.0.0.1:18080",
	}
	gotCustom := cCustom.buildWaitWorkerArgs("", 45*time.Second)
	wantCustom := []string{"unlock", "--wait-worker", "--timeout", "45s", "--pat-dir", "/tmp/custom-pat.d", "--github-url", "http://127.0.0.1:18080"}
	if strings.Join(gotCustom, "\x00") != strings.Join(wantCustom, "\x00") {
		t.Fatalf("buildWaitWorkerArgs(custom) = %v, want %v", gotCustom, wantCustom)
	}
}

func TestUnlockWaitMalformedTokenFailsFastWithoutRequest(t *testing.T) {
	patDir := filepath.Join(t.TempDir(), "pat.d")
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	secret := "synthetic-pat-abc\ndef"
	t.Setenv("GO_WANT_UNLOCK_WAIT_WORKER", "1")
	t.Setenv("CI_RUNNERS_TEST_PAT_DIR", patDir)
	t.Setenv("CI_RUNNERS_TEST_GITHUB_URL", srv.URL)
	t.Setenv("CI_RUNNERS_TEST_OWNER", "octo")
	t.Setenv("CI_RUNNERS_TEST_TIMEOUT", "10s")

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable failed: %v", err)
	}

	var logBuf bytes.Buffer
	client := &UnlockClient{
		PATDir:     patDir,
		WorkerExe:  exe,
		WorkerArgs: []string{"-test.run=^TestUnlockWaitWorkerHelperProcess$"},
		LogWriter:  &logBuf,
	}

	err = client.Unlock(context.Background(), UnlockOptions{
		Owner:   "octo",
		Wait:    true,
		Timeout: 10 * time.Second,
		Stdin:   strings.NewReader(secret + "\n"),
	})
	if err == nil {
		t.Fatal("expected error for malformed multiline token, got nil")
	}
	if attempts.Load() != 0 {
		t.Fatalf("expected 0 HTTP requests for malformed token, got %d", attempts.Load())
	}
	if strings.Contains(err.Error(), "synthetic-pat-abc") || strings.Contains(logBuf.String(), "synthetic-pat-abc") {
		t.Fatal("malformed token error or logs leaked raw PAT")
	}
}

func TestUnlockWaitRetriesRateLimited403ThenSucceeds(t *testing.T) {
	patDir := filepath.Join(t.TempDir(), "pat.d")
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := attempts.Add(1)
		switch n {
		case 1:
			w.Header().Set("X-RateLimit-Remaining", "0")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"message":"API rate limit exceeded"}`))
		case 2:
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"message":"You have exceeded a secondary rate limit"}`))
		default:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"login":"octo"}`))
		}
	}))
	defer srv.Close()

	secret := "synthetic-pat-ratelimit-retry-123456"
	t.Setenv("GO_WANT_UNLOCK_WAIT_WORKER", "1")
	t.Setenv("CI_RUNNERS_TEST_PAT_DIR", patDir)
	t.Setenv("CI_RUNNERS_TEST_GITHUB_URL", srv.URL)
	t.Setenv("CI_RUNNERS_TEST_OWNER", "octo")
	t.Setenv("CI_RUNNERS_TEST_TIMEOUT", "10s")

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable failed: %v", err)
	}

	var logBuf bytes.Buffer
	client := &UnlockClient{
		PATDir:     patDir,
		WorkerExe:  exe,
		WorkerArgs: []string{"-test.run=^TestUnlockWaitWorkerHelperProcess$"},
		LogWriter:  &logBuf,
	}

	err = client.Unlock(context.Background(), UnlockOptions{
		Owner:   "octo",
		Wait:    true,
		Timeout: 10 * time.Second,
		Stdin:   strings.NewReader(secret + "\n"),
	})
	if err != nil {
		t.Fatalf("expected rate-limited 403 to retry and succeed, got %v", err)
	}
	if attempts.Load() != 3 {
		t.Fatalf("expected 3 attempts (two rate-limited 403s + 200), got %d", attempts.Load())
	}

	store := NewPATStore(patDir, WithTmpfsChecker(func(string) error { return nil }))
	got, err := store.GetToken("octo")
	if err != nil {
		t.Fatalf("store.GetToken failed: %v", err)
	}
	if got != secret {
		t.Fatalf("stored token = %q, want %q", got, secret)
	}
}

func writeUnixWrapScript(t *testing.T, dir, name string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	script := `#!/bin/sh
if [ "$1" != "unwrap" ]; then
  echo "unexpected subcommand: $1" >&2
  exit 2
fi
if [ -n "$CI_RUNNERS_TEST_WRAP_IN" ]; then
  cat > "$CI_RUNNERS_TEST_WRAP_IN"
else
  cat >/dev/null
fi
if [ -n "$CI_RUNNERS_TEST_WRAP_STDERR" ]; then
  printf '%s\n' "$CI_RUNNERS_TEST_WRAP_STDERR" >&2
fi
if [ -n "$CI_RUNNERS_TEST_WRAP_OUT_FILE" ]; then
  cat "$CI_RUNNERS_TEST_WRAP_OUT_FILE"
fi
exit "${CI_RUNNERS_TEST_WRAP_EXIT:-0}"
`
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatalf("WriteFile wrap script failed: %v", err)
	}
	return path
}

func TestUnlockUnixUnwrapFalseIgnoresPinVaultWrapEnv(t *testing.T) {
	const secret = "synthetic-pat-unix-plain-0001"
	dir := t.TempDir()
	marker := filepath.Join(dir, "wrap-was-called")
	failScript := filepath.Join(dir, "fail-wrap.sh")
	if err := os.WriteFile(failScript, []byte("#!/bin/sh\ntouch \""+marker+"\"\nexit 99\n"), 0o700); err != nil {
		t.Fatalf("WriteFile fail-wrap failed: %v", err)
	}
	t.Setenv("PIN_VAULT_WRAP", failScript)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"login":"octo"}`)
	}))
	defer srv.Close()

	patDir := filepath.Join(t.TempDir(), "pat.d")
	client := &UnlockClient{
		PATDir:        patDir,
		GitHubBaseURL: srv.URL,
		Validator:     testHTTPValidator(srv.URL),
		TmpfsChecker:  okTmpfs,
	}

	if err := client.Unlock(context.Background(), UnlockOptions{
		Owner:  "octo",
		Unwrap: false,
		Stdin:  strings.NewReader(secret + "\n"),
	}); err != nil {
		t.Fatalf("Unlock(Unwrap=false) failed: %v", err)
	}

	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("PIN_VAULT_WRAP script was invoked when Unwrap is false")
	}

	store := NewPATStore(patDir, WithTmpfsChecker(okTmpfs))
	got, err := store.GetToken("octo")
	if err != nil {
		t.Fatalf("GetToken(octo) failed: %v", err)
	}
	if got != secret {
		t.Fatalf("stored token = %q, want %q", got, secret)
	}
}

func TestUnlockUnixUnwrapTrueRealSubprocessAndPathLookup(t *testing.T) {
	binDir := t.TempDir()
	writeUnixWrapScript(t, binDir, "pin-vault-wrap")
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("PIN_VAULT_WRAP", "pin-vault-wrap")

	workDir := t.TempDir()
	inCapture := filepath.Join(workDir, "stdin.bin")
	outFile := filepath.Join(workDir, "stdout.txt")
	const unwrappedSecret = "synthetic-pat-unix-unwrap-0002"
	if err := os.WriteFile(outFile, []byte("  "+unwrappedSecret+"\n"), 0o600); err != nil {
		t.Fatalf("WriteFile outFile failed: %v", err)
	}
	t.Setenv("CI_RUNNERS_TEST_WRAP_IN", inCapture)
	t.Setenv("CI_RUNNERS_TEST_WRAP_OUT_FILE", outFile)
	t.Setenv("CI_RUNNERS_TEST_WRAP_EXIT", "0")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+unwrappedSecret {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = io.WriteString(w, `{"login":"octo"}`)
	}))
	defer srv.Close()

	rawWrapped := []byte(" \n\x00\x02synthetic-wrapped-unix-payload\t ")
	patDir := filepath.Join(t.TempDir(), "pat.d")
	var logBuf bytes.Buffer
	client := &UnlockClient{
		PATDir:        patDir,
		GitHubBaseURL: srv.URL,
		Validator:     testHTTPValidator(srv.URL),
		TmpfsChecker:  okTmpfs,
		LogWriter:     &logBuf,
	}

	if err := client.Unlock(context.Background(), UnlockOptions{
		Owner:  "octo",
		Unwrap: true,
		Stdin:  bytes.NewReader(rawWrapped),
	}); err != nil {
		t.Fatalf("Unlock(Unwrap=true) via PATH failed: %v (logs: %s)", err, logBuf.String())
	}

	gotIn, err := os.ReadFile(inCapture)
	if err != nil {
		t.Fatalf("ReadFile stdin capture failed: %v", err)
	}
	if !bytes.Equal(gotIn, rawWrapped) {
		t.Fatalf("subprocess stdin = %q, want %q", gotIn, rawWrapped)
	}

	store := NewPATStore(patDir, WithTmpfsChecker(okTmpfs))
	gotTok, err := store.GetToken("octo")
	if err != nil {
		t.Fatalf("GetToken(octo) failed: %v", err)
	}
	if gotTok != unwrappedSecret {
		t.Fatalf("stored token = %q, want %q", gotTok, unwrappedSecret)
	}

	if err := os.WriteFile(outFile, bytes.Repeat([]byte("b"), maxStdinTokenBytes+1), 0o600); err != nil {
		t.Fatalf("WriteFile oversized outFile failed: %v", err)
	}
	if err := client.Unlock(context.Background(), UnlockOptions{
		Owner:  "octo",
		Unwrap: true,
		Stdin:  bytes.NewReader(rawWrapped),
	}); err == nil {
		t.Fatal("Unlock succeeded with oversized unwrapped stdout, want error")
	}

	if err := os.WriteFile(outFile, []byte(unwrappedSecret), 0o600); err != nil {
		t.Fatalf("WriteFile outFile failed: %v", err)
	}
	t.Setenv("CI_RUNNERS_TEST_WRAP_EXIT", "1")
	t.Setenv("CI_RUNNERS_TEST_WRAP_STDERR", "unwrap failed cleanly")
	logBuf.Reset()
	err = client.Unlock(context.Background(), UnlockOptions{
		Owner:  "octo",
		Unwrap: true,
		Stdin:  bytes.NewReader(rawWrapped),
	})
	if err == nil {
		t.Fatal("Unlock succeeded when wrap command exited 1, want error")
	}
	if strings.Contains(err.Error(), "synthetic-wrapped-unix-payload") || strings.Contains(logBuf.String(), "synthetic-wrapped-unix-payload") {
		t.Fatal("unwrap subprocess failure leaked wrapped payload")
	}
}
