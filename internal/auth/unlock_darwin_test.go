//go:build darwin

package auth

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func writeDarwinFakeLima(t *testing.T) string {
	t.Helper()
	script := filepath.Join(t.TempDir(), "limactl")
	body := `#!/bin/sh
if [ -n "$CI_RUNNERS_TEST_LIMA_ARGS" ]; then
  printf '%s\n' "$@" > "$CI_RUNNERS_TEST_LIMA_ARGS"
fi
if [ -n "$CI_RUNNERS_TEST_LIMA_STDIN" ]; then
  cat > "$CI_RUNNERS_TEST_LIMA_STDIN"
else
  cat >/dev/null
fi
if [ -n "$CI_RUNNERS_TEST_LIMA_STDERR" ]; then
  printf '%s\n' "$CI_RUNNERS_TEST_LIMA_STDERR" >&2
fi
exit "${CI_RUNNERS_TEST_LIMA_EXIT:-0}"
`
	if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
		t.Fatalf("WriteFile fake limactl failed: %v", err)
	}
	return script
}

func TestDarwinUnlockPlatformInvokesLimactlAndPipesStdin(t *testing.T) {
	const secret = "synthetic-pat-darwin-0001"
	workDir := t.TempDir()
	argsFile := filepath.Join(workDir, "args.txt")
	stdinFile := filepath.Join(workDir, "stdin.txt")

	t.Setenv("CI_RUNNERS_TEST_LIMA_ARGS", argsFile)
	t.Setenv("CI_RUNNERS_TEST_LIMA_STDIN", stdinFile)
	t.Setenv("CI_RUNNERS_TEST_LIMA_EXIT", "0")

	var logBuf bytes.Buffer
	client := &UnlockClient{
		LimaCommand:   writeDarwinFakeLima(t),
		LimaInstance:  "ci-runners-vz",
		LimaBinary:    "/usr/local/bin/ci-runners",
		GitHubBaseURL: "http://127.0.0.1:18080",
		LogWriter:     &logBuf,
	}

	err := client.Unlock(context.Background(), UnlockOptions{
		Owner:   "Octo-User",
		Wait:    true,
		Timeout: 45 * time.Second,
		Stdin:   strings.NewReader("  " + secret + "\n"),
	})
	if err != nil {
		t.Fatalf("darwin Unlock failed: %v (logs: %s)", err, logBuf.String())
	}

	rawArgs, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatalf("ReadFile args failed: %v", err)
	}
	gotArgs := strings.Split(strings.TrimSuffix(string(rawArgs), "\n"), "\n")
	wantArgs := BuildLimaUnlockArgs("ci-runners-vz", "/usr/local/bin/ci-runners", "octo-user", true, 45*time.Second, "http://127.0.0.1:18080")
	if !reflect.DeepEqual(gotArgs, wantArgs) {
		t.Fatalf("limactl args = %v, want %v", gotArgs, wantArgs)
	}
	for _, arg := range gotArgs {
		if strings.Contains(arg, secret) {
			t.Fatalf("limactl arg leaked token: %q", arg)
		}
	}

	gotStdin, err := os.ReadFile(stdinFile)
	if err != nil {
		t.Fatalf("ReadFile stdin failed: %v", err)
	}
	if string(gotStdin) != secret {
		t.Fatalf("limactl stdin = %q, want %q", string(gotStdin), secret)
	}
}

func TestDarwinUnlockPlatformDefaultsInstanceAndBinary(t *testing.T) {
	const secret = "synthetic-pat-darwin-0002"
	workDir := t.TempDir()
	argsFile := filepath.Join(workDir, "args.txt")
	stdinFile := filepath.Join(workDir, "stdin.txt")

	t.Setenv("CI_"+"GATE_LIMA_INSTANCE", "legacy-vm")
	t.Setenv("CI_RUNNERS_LIMA_INSTANCE", "ci-runners-sysbox")
	t.Setenv("CI_RUNNERS_TEST_LIMA_ARGS", argsFile)
	t.Setenv("CI_RUNNERS_TEST_LIMA_STDIN", stdinFile)
	t.Setenv("CI_RUNNERS_TEST_LIMA_EXIT", "0")

	client := &UnlockClient{
		LimaCommand: writeDarwinFakeLima(t),
	}

	if err := client.Unlock(context.Background(), UnlockOptions{
		Stdin: strings.NewReader(secret),
	}); err != nil {
		t.Fatalf("darwin Unlock with defaults failed: %v", err)
	}

	rawArgs, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatalf("ReadFile args failed: %v", err)
	}
	gotArgs := strings.Split(strings.TrimSuffix(string(rawArgs), "\n"), "\n")
	wantArgs := BuildLimaUnlockArgs("", "", "", false, DefaultUnlockTimeout, "")
	if !reflect.DeepEqual(gotArgs, wantArgs) {
		t.Fatalf("limactl default args = %v, want %v", gotArgs, wantArgs)
	}
}

func TestDarwinUnlockPlatformRedactsErrors(t *testing.T) {
	const secret = "synthetic-pat-darwin-secret-9999"
	t.Setenv("CI_RUNNERS_TEST_LIMA_STDERR", "limactl guest unavailable")
	t.Setenv("CI_RUNNERS_TEST_LIMA_EXIT", "1")

	var logBuf bytes.Buffer
	client := &UnlockClient{
		LimaCommand: writeDarwinFakeLima(t),
		LogWriter:   &logBuf,
	}

	err := client.Unlock(context.Background(), UnlockOptions{
		Owner: "octo",
		Stdin: strings.NewReader(secret),
	})
	if err == nil {
		t.Fatal("expected error when limactl exits non-zero, got nil")
	}
	if strings.Contains(err.Error(), secret) || strings.Contains(logBuf.String(), secret) {
		t.Fatal("darwin limactl failure leaked token")
	}
}
