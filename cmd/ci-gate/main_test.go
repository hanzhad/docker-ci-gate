package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hanzhad/docker-ci-gate/internal/auth"
	"github.com/hanzhad/docker-ci-gate/internal/config"
	"github.com/hanzhad/docker-ci-gate/internal/control"
	"github.com/hanzhad/docker-ci-gate/internal/daemon"
	"github.com/hanzhad/docker-ci-gate/internal/forge"
	"github.com/hanzhad/docker-ci-gate/internal/setup"
)

type cliTestController struct {
	mu       sync.Mutex
	snapshot daemon.StatusSnapshot
}

func (c *cliTestController) Snapshot() daemon.StatusSnapshot {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.snapshot.Clone()
}

func (c *cliTestController) Pause() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.snapshot.Paused = true
	return nil
}

func (c *cliTestController) Resume() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.snapshot.Paused = false
	return nil
}

func newCLITestSnapshot(versionStr string) daemon.StatusSnapshot {
	return daemon.StatusSnapshot{
		Schema:      daemon.StatusSchemaVersion,
		TS:          time.Date(2026, 12, 12, 19, 0, 0, 0, time.UTC),
		Locked:      false,
		Paused:      false,
		Commit:      "testsha",
		Version:     versionStr,
		OwnerTokens: []auth.OwnerTokenMeta{},
		Slots: daemon.SlotsStatus{
			Little: daemon.SlotStatus{Count: 2, Used: 0, CPUs: 4, MemoryMiB: 4096, MaxBusySeconds: 2700},
			Big:    daemon.SlotStatus{Count: 2, Used: 0, CPUs: 4, MemoryMiB: 8192, MaxBusySeconds: 2700},
			Mega:   daemon.SlotStatus{Count: 0, Used: 0, CPUs: 4, MemoryMiB: 16384, MaxBusySeconds: 21600},
		},
		Pods:          []daemon.PodStatus{},
		Queue:         []daemon.QueueItemStatus{},
		RateLimit:     map[string]forge.RateLimitState{},
		MemoryFloorMB: 2048,
		LoadCeiling:   4.0,
		Repos:         []daemon.RepoStatus{},
	}
}

func TestCLIVersionAndPhase1Boundaries(t *testing.T) {
	for _, arg := range []string{"--version", "version"} {
		var stdout, stderr bytes.Buffer
		code := runCLI([]string{arg}, strings.NewReader(""), &stdout, &stderr, defaultCLIDeps())
		if code != 0 {
			t.Fatalf("%s exit code=%d stderr=%s", arg, code, stderr.String())
		}
		if !strings.Contains(stdout.String(), "ci-gate ") {
			t.Fatalf("%s unexpected stdout: %q", arg, stdout.String())
		}
	}

	for _, unsupported := range []string{"unknown-cmd"} {
		var stdout, stderr bytes.Buffer
		code := runCLI([]string{unsupported}, strings.NewReader(""), &stdout, &stderr, defaultCLIDeps())
		if code != 2 {
			t.Fatalf("expected exit 2 for %q, got %d", unsupported, code)
		}
	}

	// Verify mcp subcommand handles JSON-RPC initialize, tools/list, and ci_doctor error cause over stdio.
	mcpInput := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"ci_doctor","arguments":{}}}`,
	}, "\n") + "\n"
	missingDeps := defaultCLIDeps()
	missingDeps.defaultSocketPath = filepath.Join(t.TempDir(), "missing.sock")
	missingDeps.defaultTokenFile = filepath.Join(t.TempDir(), "missing.token")
	var mcpOut, mcpErr bytes.Buffer
	mcpCode := runCLI([]string{"mcp"}, strings.NewReader(mcpInput), &mcpOut, &mcpErr, missingDeps)
	if mcpCode != 0 || !strings.Contains(mcpOut.String(), `"serverInfo"`) {
		t.Fatalf("mcp initialize failed: code=%d out=%q err=%q", mcpCode, mcpOut.String(), mcpErr.String())
	}
	if !strings.Contains(mcpOut.String(), "Control API health") {
		t.Fatalf("tools/list ci_doctor description must accurately describe Control API health check: %s", mcpOut.String())
	}
	if !strings.Contains(mcpOut.String(), `\"ok\":false`) || !strings.Contains(mcpOut.String(), `\"error\":`) {
		t.Fatalf("ci_doctor must report ok:false with error cause when Control API is unavailable: %s", mcpOut.String())
	}
}

func TestCLITransportPrecedenceAndCommands(t *testing.T) {
	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "api.token")
	tok, err := auth.LoadOrCreateAPIToken(tokenFile)
	if err != nil {
		t.Fatalf("LoadOrCreateAPIToken: %v", err)
	}

	// Start two independent control servers to verify precedence cleanly:
	// - sockCtrl serves Unix socket ("sock-ver")
	// - tcpCtrl serves TCP ("tcp-ver")
	sockCtrl := &cliTestController{snapshot: newCLITestSnapshot("sock-ver")}
	sockPath := filepath.Join(dir, "default.sock")
	sockSrv, err := control.NewServer(sockCtrl, control.Options{
		SocketPath: sockPath,
	})
	if err != nil {
		t.Fatalf("NewServer(unix): %v", err)
	}
	if err := sockSrv.Start(); err != nil {
		t.Fatalf("sockSrv.Start: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = sockSrv.Shutdown(ctx)
	})

	tcpCtrl := &cliTestController{snapshot: newCLITestSnapshot("tcp-ver")}
	tcpSrv, err := control.NewServer(tcpCtrl, control.Options{
		TCPAddr:  "127.0.0.1:0",
		APIToken: tok,
	})
	if err != nil {
		t.Fatalf("NewServer(tcp): %v", err)
	}
	if err := tcpSrv.Start(); err != nil {
		t.Fatalf("tcpSrv.Start: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = tcpSrv.Shutdown(ctx)
	})

	explicitSockPath := filepath.Join(dir, "explicit.sock")
	expCtrl := &cliTestController{snapshot: newCLITestSnapshot("explicit-sock-ver")}
	expSrv, err := control.NewServer(expCtrl, control.Options{
		SocketPath: explicitSockPath,
	})
	if err != nil {
		t.Fatalf("NewServer(explicit unix): %v", err)
	}
	if err := expSrv.Start(); err != nil {
		t.Fatalf("expSrv.Start: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = expSrv.Shutdown(ctx)
	})

	depsWithAccessibleDefault := cliDeps{
		defaultSocketPath: sockPath,
		defaultTCPAddr:    tcpSrv.TCPAddr(),
		defaultTokenFile:  tokenFile,
		httpTimeout:       5 * time.Second,
	}

	// 1. Explicit --socket overrides --addr and default socket.
	var stdout, stderr bytes.Buffer
	code := runCLI(
		[]string{"status", "--json", "--socket", explicitSockPath, "--addr", tcpSrv.TCPAddr()},
		strings.NewReader(""),
		&stdout,
		&stderr,
		depsWithAccessibleDefault,
	)
	if code != 0 {
		t.Fatalf("status --socket failed: %s", stderr.String())
	}
	var snap daemon.StatusSnapshot
	if err := json.Unmarshal(stdout.Bytes(), &snap); err != nil {
		t.Fatalf("decode status --json: %v", err)
	}
	if snap.Version != "explicit-sock-ver" {
		t.Fatalf("expected --socket precedence (explicit-sock-ver), got %q", snap.Version)
	}

	// 2. Explicit --addr overrides accessible default socket and uses LoadAPIToken.
	stdout.Reset()
	stderr.Reset()
	code = runCLI(
		[]string{"status", "--json", "--addr", tcpSrv.TCPAddr(), "--token-file", tokenFile},
		strings.NewReader(""),
		&stdout,
		&stderr,
		depsWithAccessibleDefault,
	)
	if code != 0 {
		t.Fatalf("status --addr failed: %s", stderr.String())
	}
	if err := json.Unmarshal(stdout.Bytes(), &snap); err != nil {
		t.Fatalf("decode status --json: %v", err)
	}
	if snap.Version != "tcp-ver" {
		t.Fatalf("expected --addr precedence (tcp-ver), got %q", snap.Version)
	}

	// 3. No --socket / --addr prefers accessible default socket over default TCP.
	stdout.Reset()
	stderr.Reset()
	code = runCLI([]string{"status", "--json"}, strings.NewReader(""), &stdout, &stderr, depsWithAccessibleDefault)
	if code != 0 {
		t.Fatalf("status default socket failed: %s", stderr.String())
	}
	if err := json.Unmarshal(stdout.Bytes(), &snap); err != nil {
		t.Fatalf("decode status --json: %v", err)
	}
	if snap.Version != "sock-ver" {
		t.Fatalf("expected default socket precedence (sock-ver), got %q", snap.Version)
	}

	// 4. Missing default socket falls back to default TCP using LoadAPIToken.
	depsMissingSocket := cliDeps{
		defaultSocketPath: filepath.Join(dir, "missing.sock"),
		defaultTCPAddr:    tcpSrv.TCPAddr(),
		defaultTokenFile:  tokenFile,
		httpTimeout:       5 * time.Second,
	}
	stdout.Reset()
	stderr.Reset()
	code = runCLI([]string{"status", "--json"}, strings.NewReader(""), &stdout, &stderr, depsMissingSocket)
	if code != 0 {
		t.Fatalf("status TCP fallback failed: %s", stderr.String())
	}
	if err := json.Unmarshal(stdout.Bytes(), &snap); err != nil {
		t.Fatalf("decode status --json: %v", err)
	}
	if snap.Version != "tcp-ver" {
		t.Fatalf("expected TCP fallback (tcp-ver), got %q", snap.Version)
	}

	// Human-readable status, pause, and resume commands.
	stdout.Reset()
	stderr.Reset()
	if code := runCLI([]string{"pause"}, strings.NewReader(""), &stdout, &stderr, depsMissingSocket); code != 0 {
		t.Fatalf("pause failed: %s", stderr.String())
	}
	if !tcpCtrl.Snapshot().Paused {
		t.Fatalf("expected tcpCtrl paused=true")
	}

	stdout.Reset()
	stderr.Reset()
	if code := runCLI([]string{"resume"}, strings.NewReader(""), &stdout, &stderr, depsMissingSocket); code != 0 {
		t.Fatalf("resume failed: %s", stderr.String())
	}
	if tcpCtrl.Snapshot().Paused {
		t.Fatalf("expected tcpCtrl paused=false")
	}

	stdout.Reset()
	stderr.Reset()
	if code := runCLI([]string{"status"}, strings.NewReader(""), &stdout, &stderr, depsMissingSocket); code != 0 {
		t.Fatalf("human status failed: %s", stderr.String())
	}
	if !strings.Contains(stdout.String(), "ci-gate tcp-ver (testsha)") {
		t.Fatalf("unexpected human status output: %q", stdout.String())
	}
}

func TestSockProxyHalfCloseAndControlRelay(t *testing.T) {
	dir := t.TempDir()
	halfCloseSock := filepath.Join(dir, "halfclose.sock")

	ln, err := net.Listen("unix", halfCloseSock)
	if err != nil {
		t.Fatalf("Listen unix: %v", err)
	}
	defer ln.Close()

	// Server specifically waits for client CloseWrite() EOF via io.ReadAll before replying.
	serverDone := make(chan error, 1)
	go func() {
		conn, acceptErr := ln.Accept()
		if acceptErr != nil {
			serverDone <- acceptErr
			return
		}
		defer conn.Close()

		reqBytes, readErr := io.ReadAll(conn)
		if readErr != nil {
			serverDone <- readErr
			return
		}
		_, writeErr := conn.Write([]byte("ECHO:" + string(reqBytes)))
		serverDone <- writeErr
	}()

	var stdout, stderr bytes.Buffer
	t.Setenv("CI_GATE_SOCKET", halfCloseSock)
	code := runCLI(
		[]string{"_sock-proxy"},
		strings.NewReader("hello-half-close"),
		&stdout,
		&stderr,
		defaultCLIDeps(),
	)
	if code != 0 {
		t.Fatalf("_sock-proxy failed: code=%d stderr=%s", code, stderr.String())
	}
	if err := <-serverDone; err != nil {
		t.Fatalf("half-close server error: %v", err)
	}
	if stdout.String() != "ECHO:hello-half-close" {
		t.Fatalf("unexpected _sock-proxy output: %q", stdout.String())
	}

	// Also relay an actual Control API HTTP request through _sock-proxy.
	ctrl := &cliTestController{snapshot: newCLITestSnapshot("proxy-ver")}
	apiSock := filepath.Join(dir, "api.sock")
	srv, err := control.NewServer(ctrl, control.Options{SocketPath: apiSock})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	if err := srv.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	})

	stdout.Reset()
	stderr.Reset()
	rawHTTP := "GET /v2/healthz HTTP/1.1\r\nHost: localhost\r\nConnection: close\r\n\r\n"
	code = runCLI([]string{"_sock-proxy", "--socket", apiSock}, strings.NewReader(rawHTTP), &stdout, &stderr, defaultCLIDeps())
	if code != 0 {
		t.Fatalf("_sock-proxy HTTP relay failed: code=%d stderr=%s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "HTTP/1.1 200 OK") || !strings.Contains(stdout.String(), `{"ok":true}`) {
		t.Fatalf("unexpected HTTP response via _sock-proxy:\n%s", stdout.String())
	}
}

func TestCLIUnlockStdinAndArgRejection(t *testing.T) {
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/user" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer test-synthetic-token-value" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("GitHub-Authentication-Token-Expiration", "2027-02-01 00:00:00 UTC")
		_, _ = io.WriteString(w, `{"login":"AcmeOrg"}`)
	}))
	defer gh.Close()

	patDir := filepath.Join(t.TempDir(), "pat.d")
	deps := cliDeps{
		defaultPATDir:    patDir,
		defaultGitHubURL: gh.URL,
		tmpfsChecker:     func(string) error { return nil },
	}

	// Reject positional args (must never pass token on CLI).
	var stdout, stderr bytes.Buffer
	code := runCLI([]string{"unlock", "positional-secret"}, strings.NewReader(""), &stdout, &stderr, deps)
	if code == 0 {
		t.Fatalf("expected non-zero exit when positional arg is passed to unlock")
	}

	// Unlock via --stdin stores lowercased owner token without exposing secret on stdout.
	stdout.Reset()
	stderr.Reset()
	code = runCLI(
		[]string{"unlock", "--stdin", "--timeout", "10s", "--pat-dir", patDir, "--github-url", gh.URL},
		strings.NewReader("test-synthetic-token-value\n"),
		&stdout,
		&stderr,
		deps,
	)
	if code != 0 {
		t.Fatalf("unlock --stdin failed: code=%d stderr=%s", code, stderr.String())
	}
	if strings.Contains(stdout.String(), "test-synthetic-token-value") {
		t.Fatalf("unlock stdout leaked token")
	}

	store := auth.NewPATStore(patDir, auth.WithTmpfsChecker(deps.tmpfsChecker))
	got, err := store.GetToken("acmeorg")
	if err != nil {
		t.Fatalf("GetToken: %v", err)
	}
	if got != "test-synthetic-token-value" {
		t.Fatalf("stored token mismatch")
	}
}

type fakeCharDeviceInfo struct{}

func (fakeCharDeviceInfo) Name() string       { return "tty" }
func (fakeCharDeviceInfo) Size() int64        { return 0 }
func (fakeCharDeviceInfo) Mode() os.FileMode  { return os.ModeCharDevice }
func (fakeCharDeviceInfo) ModTime() time.Time { return time.Time{} }
func (fakeCharDeviceInfo) IsDir() bool        { return false }
func (fakeCharDeviceInfo) Sys() any           { return nil }

type fakeTTYReader struct {
	io.Reader
}

func (fakeTTYReader) Stat() (os.FileInfo, error) {
	return fakeCharDeviceInfo{}, nil
}

func TestCLIUnlockInteractivePromptBehavior(t *testing.T) {
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/user" {
			http.NotFound(w, r)
			return
		}
		_, _ = io.WriteString(w, `{"login":"PromptOrg"}`)
	}))
	defer gh.Close()

	patDir := filepath.Join(t.TempDir(), "pat.d")
	deps := cliDeps{
		defaultPATDir:    patDir,
		defaultGitHubURL: gh.URL,
		tmpfsChecker:     func(string) error { return nil },
	}

	const wantPrompt = "Paste GitHub PAT, press Enter, then Ctrl+D: "

	// 1. Interactive character device without --stdin prints prompt to stderr.
	var stdout, stderr bytes.Buffer
	code := runCLI(
		[]string{"unlock", "--pat-dir", patDir, "--github-url", gh.URL},
		fakeTTYReader{Reader: strings.NewReader("test-synthetic-token-value\n")},
		&stdout,
		&stderr,
		deps,
	)
	if code != 0 {
		t.Fatalf("interactive unlock failed: code=%d stderr=%s", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), wantPrompt) {
		t.Fatalf("expected interactive prompt on stderr, got %q", stderr.String())
	}
	if strings.Contains(stdout.String(), wantPrompt) {
		t.Fatalf("prompt must not be written to stdout, got %q", stdout.String())
	}

	// 2. --stdin suppresses prompt even when stdin is a character device.
	stdout.Reset()
	stderr.Reset()
	code = runCLI(
		[]string{"unlock", "--stdin", "--pat-dir", patDir, "--github-url", gh.URL},
		fakeTTYReader{Reader: strings.NewReader("test-synthetic-token-value\n")},
		&stdout,
		&stderr,
		deps,
	)
	if code != 0 {
		t.Fatalf("unlock --stdin failed: code=%d stderr=%s", code, stderr.String())
	}
	if strings.Contains(stderr.String(), wantPrompt) {
		t.Fatalf("unexpected prompt on stderr with --stdin: %q", stderr.String())
	}

	// 3. Pipe stdin without --stdin suppresses prompt.
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	defer pr.Close()
	if _, err := io.WriteString(pw, "test-synthetic-token-value\n"); err != nil {
		_ = pw.Close()
		t.Fatalf("write pipe: %v", err)
	}
	if err := pw.Close(); err != nil {
		t.Fatalf("close pipe writer: %v", err)
	}
	stdout.Reset()
	stderr.Reset()
	code = runCLI(
		[]string{"unlock", "--pat-dir", patDir, "--github-url", gh.URL},
		pr,
		&stdout,
		&stderr,
		deps,
	)
	if code != 0 {
		t.Fatalf("pipe unlock failed: code=%d stderr=%s", code, stderr.String())
	}
	if strings.Contains(stderr.String(), wantPrompt) {
		t.Fatalf("unexpected prompt on stderr for pipe stdin: %q", stderr.String())
	}
}

func TestBinLauncherStderrOnlyAndOfflineUnlock(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell launcher test runs on Unix")
	}

	launcherPath := filepath.Join("..", "..", "bin", "ci-gate")
	info, err := os.Stat(launcherPath)
	if err != nil {
		t.Fatalf("stat %s: %v", launcherPath, err)
	}
	if info.Mode()&0o111 == 0 {
		t.Fatalf("expected %s to be executable", launcherPath)
	}

	rawLauncher, err := os.ReadFile(launcherPath)
	if err != nil {
		t.Fatalf("read launcher: %v", err)
	}
	for _, netTool := range []string{"curl", "wget", "nc ", "gh "} {
		if strings.Contains(string(rawLauncher), netTool) {
			t.Fatalf("bin/ci-gate must not invoke network tool %q", netTool)
		}
	}

	// 1. Missing binary writes strictly to stderr, keeping stdout empty.
	missingBin := filepath.Join(t.TempDir(), "missing-ci-gate")
	cmd := exec.Command(launcherPath, "--version")
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"CI_GATE_BIN=" + missingBin,
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err = cmd.Run()
	if err == nil {
		t.Fatalf("expected non-zero exit when target binary is missing")
	}
	if stdout.Len() != 0 {
		t.Fatalf("expected empty stdout on launcher error, got %q", stdout.String())
	}
	if stderr.Len() == 0 {
		t.Fatalf("expected diagnostic on stderr when target binary is missing")
	}

	// 2. Non-executable binary writes strictly to stderr, keeping stdout empty.
	nonExec := filepath.Join(t.TempDir(), "non-exec-ci-gate")
	if err := os.WriteFile(nonExec, []byte("#!/bin/sh\necho ok\n"), 0o644); err != nil {
		t.Fatalf("write non-exec: %v", err)
	}
	stdout.Reset()
	stderr.Reset()
	cmd = exec.Command(launcherPath, "--version")
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"CI_GATE_BIN=" + nonExec,
	}
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err = cmd.Run()
	if err == nil {
		t.Fatalf("expected non-zero exit when target binary is non-executable")
	}
	if stdout.Len() != 0 {
		t.Fatalf("expected empty stdout on non-exec error, got %q", stdout.String())
	}
	if stderr.Len() == 0 {
		t.Fatalf("expected diagnostic on stderr on non-exec error")
	}

	// 3. XDG_DATA_HOME resolution and offline unlock forwarding without network calls.
	xdgData := t.TempDir()
	targetDir := filepath.Join(xdgData, "ci-gate", "bin")
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		t.Fatalf("mkdir targetDir: %v", err)
	}
	stubBin := filepath.Join(targetDir, "ci-gate")
	recordFile := filepath.Join(t.TempDir(), "recorded")
	stubScript := "#!/usr/bin/env sh\nprintf 'ARGS:%s\\n' \"$*\" > \"" + recordFile + "\"\ncat >> \"" + recordFile + "\"\necho 'unlocked'\n"
	if err := os.WriteFile(stubBin, []byte(stubScript), 0o755); err != nil {
		t.Fatalf("write stub binary: %v", err)
	}

	stdout.Reset()
	stderr.Reset()
	cmd = exec.Command(launcherPath, "unlock", "--stdin")
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"XDG_DATA_HOME=" + xdgData,
	}
	cmd.Stdin = strings.NewReader("offline-stub-token\n")
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("launcher unlock failed: %v stderr=%s", err, stderr.String())
	}
	if stderr.Len() != 0 {
		t.Fatalf("expected empty stderr on valid launcher exec, got %q", stderr.String())
	}
	if strings.TrimSpace(stdout.String()) != "unlocked" {
		t.Fatalf("unexpected stdout: %q", stdout.String())
	}
	recorded, err := os.ReadFile(recordFile)
	if err != nil {
		t.Fatalf("read recorded: %v", err)
	}
	if !strings.Contains(string(recorded), "ARGS:unlock --stdin") || !strings.Contains(string(recorded), "offline-stub-token") {
		t.Fatalf("unexpected forwarded args/stdin: %q", string(recorded))
	}

	// Ensure config package import compiles and default paths resolve cleanly.
	_ = config.ResolvePaths()
}

func TestCLIUnlockWaitEndToEndForwardsGitHubURL(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("detached Setsid unlock --wait worker runs on Unix")
	}

	shmBase, err := os.MkdirTemp("/dev/shm", "ci-gate-unlock-e2e-*")
	if err != nil {
		t.Skipf("/dev/shm unavailable for tmpfs E2E unlock test: %v", err)
	}
	t.Cleanup(func() {
		_ = os.RemoveAll(shmBase)
	})

	probeDir := filepath.Join(shmBase, "probe-pat.d")
	probeStore := auth.NewPATStore(probeDir)
	if err := probeStore.Set("probe", "synthetic-probe-0001", "unknown"); err != nil {
		if errors.Is(err, auth.ErrNotTmpfs) {
			t.Skipf("/dev/shm is not backed by tmpfs in this environment: %v", err)
		}
		t.Fatalf("unexpected tmpfs probe failure: %v", err)
	}
	_ = os.RemoveAll(probeDir)

	const secret = "synthetic-e2e-wait-secret"
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/user" || r.Method != http.MethodGet {
			http.NotFound(w, r)
			return
		}
		hits.Add(1)
		if r.Header.Get("Authorization") != "Bearer "+secret {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("GitHub-Authentication-Token-Expiration", "2027-07-04 00:00:00 UTC")
		_, _ = io.WriteString(w, `{"login":"E2E-Org"}`)
	}))
	defer srv.Close()

	binPath := filepath.Join(t.TempDir(), "ci-gate")
	buildCmd := exec.Command("go", "build", "-o", binPath, ".")
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("go build ./cmd/ci-gate failed: %v\n%s", err, out)
	}

	patDir := filepath.Join(shmBase, "pat.d")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	cmd := exec.CommandContext(
		ctx,
		binPath,
		"unlock",
		"--stdin",
		"--wait",
		"--timeout", "5s",
		"--pat-dir", patDir,
		"--github-url", srv.URL,
	)
	cmd.Stdin = strings.NewReader(secret + "\n")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("ci-gate unlock --wait failed: %v\nstdout: %s\nstderr: %s", err, stdout.String(), stderr.String())
	}

	if hits.Load() < 1 {
		t.Fatalf("expected >= 1 hit on local mock --github-url server, got %d", hits.Load())
	}
	if strings.TrimSpace(stdout.String()) != "unlocked" {
		t.Fatalf("unexpected stdout: %q", stdout.String())
	}
	if strings.Contains(stdout.String(), secret) || strings.Contains(stderr.String(), secret) {
		t.Fatal("unlock output leaked secret")
	}

	store := auth.NewPATStore(patDir)
	gotToken, err := store.GetToken("e2e-org")
	if err != nil {
		t.Fatalf("GetToken(e2e-org) failed: %v", err)
	}
	if gotToken != secret {
		t.Fatalf("stored token = %q, want %q", gotToken, secret)
	}

	expiryBytes, err := os.ReadFile(filepath.Join(patDir, "e2e-org.expiry"))
	if err != nil {
		t.Fatalf("read e2e-org.expiry failed: %v", err)
	}
	if strings.TrimSpace(string(expiryBytes)) != "2027-07-04" {
		t.Fatalf("expiry = %q, want 2027-07-04", strings.TrimSpace(string(expiryBytes)))
	}
}

func TestCLISetupAndDoctorCommands(t *testing.T) {
	dir := t.TempDir()
	sockPath := filepath.Join(dir, "api.sock")
	ctrl := &cliTestController{snapshot: newCLITestSnapshot("doctor-ver")}
	srv, err := control.NewServer(ctrl, control.Options{SocketPath: sockPath})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	if err := srv.Start(); err != nil {
		t.Fatalf("srv.Start: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	})

	readyReport := setup.BuildReport([]setup.CheckResult{
		{Name: "kvm", Status: setup.StatusPass, Detail: "/dev/kvm ready"},
	})
	failingReport := setup.BuildReport([]setup.CheckResult{
		{Name: "kvm", Status: setup.StatusFail, Detail: "/dev/kvm missing", Remediation: "enable nestedVirtualization"},
	})

	// 1. ci-gate setup --json (ready -> exit 0)
	deps := defaultCLIDeps()
	deps.defaultSocketPath = sockPath
	deps.setupChecker = func(context.Context) setup.Report { return readyReport }

	var stdout, stderr bytes.Buffer
	code := runCLI([]string{"setup", "--json"}, strings.NewReader(""), &stdout, &stderr, deps)
	if code != 0 {
		t.Fatalf("setup --json ready failed: code=%d stderr=%s", code, stderr.String())
	}
	var got setup.Report
	if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
		t.Fatalf("decode setup --json: %v (raw=%q)", err, stdout.String())
	}
	if !got.OK || len(got.Checks) != 1 {
		t.Fatalf("unexpected setup report: %+v", got)
	}

	// 2. ci-gate setup (failing -> exit 1, prints remediation)
	depsFail := deps
	depsFail.setupChecker = func(context.Context) setup.Report { return failingReport }
	stdout.Reset()
	stderr.Reset()
	code = runCLI([]string{"setup"}, strings.NewReader(""), &stdout, &stderr, depsFail)
	if code != 1 {
		t.Fatalf("expected setup failing exit 1, got %d", code)
	}
	if !strings.Contains(stdout.String(), "remediation: enable nestedVirtualization") {
		t.Fatalf("expected remediation in setup stdout, got %q", stdout.String())
	}

	// 3. ci-gate doctor --json with healthy Control API /v2/health and valid --config -> exit 0
	cfgPath := filepath.Join(dir, "config.yaml")
	cfgYAML := "host_tag: test-host\nrepos:\n  - acme/demo\ncontrol_socket: " + sockPath + "\n"
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o600); err != nil {
		t.Fatalf("write config.yaml: %v", err)
	}
	stdout.Reset()
	stderr.Reset()
	code = runCLI([]string{"doctor", "--json", "--config", cfgPath}, strings.NewReader(""), &stdout, &stderr, deps)
	if code != 0 {
		t.Fatalf("doctor --json healthy failed: code=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	got = setup.Report{}
	if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
		t.Fatalf("decode doctor --json: %v", err)
	}
	if !got.OK {
		t.Fatalf("expected doctor OK=true, got %+v", got)
	}
	hasConfig, hasControlAPI := false, false
	for _, c := range got.Checks {
		if c.Name == "config" && c.Status == setup.StatusPass {
			hasConfig = true
		}
		if c.Name == "control_api" && c.Status == setup.StatusPass {
			hasControlAPI = true
		}
	}
	if !hasConfig || !hasControlAPI {
		t.Fatalf("expected config and control_api pass checks, got %+v", got.Checks)
	}

	// 4. ci-gate doctor --json with unreachable Control API -> exit 1
	depsUnreachable := deps
	depsUnreachable.defaultSocketPath = filepath.Join(dir, "missing.sock")
	depsUnreachable.defaultTokenFile = filepath.Join(dir, "missing.token")
	stdout.Reset()
	stderr.Reset()
	code = runCLI([]string{"doctor", "--json"}, strings.NewReader(""), &stdout, &stderr, depsUnreachable)
	if code != 1 {
		t.Fatalf("expected doctor exit 1 when Control API is unreachable, got %d", code)
	}
	got = setup.Report{}
	if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
		t.Fatalf("decode doctor unreachable JSON: %v", err)
	}
	if got.OK {
		t.Fatalf("expected doctor OK=false when Control API is unreachable")
	}
}

func TestCLISetupFirewallFlags(t *testing.T) {
	// 1. --print-firewall prints both firewall script and systemd unit without root.
	deps := defaultCLIDeps()
	var stdout, stderr bytes.Buffer
	code := runCLI([]string{"setup", "--print-firewall"}, strings.NewReader(""), &stdout, &stderr, deps)
	if code != 0 {
		t.Fatalf("setup --print-firewall failed: code=%d stderr=%s", code, stderr.String())
	}
	out := stdout.String()
	for _, want := range []string{
		setup.DefaultFirewallScriptPath,
		setup.DefaultFirewallUnitPath,
		"CI-GATE-INPUT",
		"DOCKER-USER",
		"[Unit]",
		"ExecStart=/usr/local/sbin/ci-gate-firewall.sh",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("setup --print-firewall missing %q in output:\n%s", want, out)
		}
	}

	// 2. --install-firewall delegates to installer and reports success.
	called := false
	depsInstall := defaultCLIDeps()
	depsInstall.firewallInstaller = func(_ context.Context, _ setup.FirewallInstallOptions) error {
		called = true
		return nil
	}
	stdout.Reset()
	stderr.Reset()
	code = runCLI([]string{"setup", "--install-firewall"}, strings.NewReader(""), &stdout, &stderr, depsInstall)
	if code != 0 || !called {
		t.Fatalf("setup --install-firewall failed: code=%d called=%t stderr=%s", code, called, stderr.String())
	}
	if !strings.Contains(stdout.String(), setup.DefaultFirewallUnitName) {
		t.Fatalf("expected unit name in stdout, got %q", stdout.String())
	}

	// 3. --install-firewall propagates non-root error as exit 1.
	depsNonRoot := defaultCLIDeps()
	depsNonRoot.firewallInstaller = func(ctx context.Context, _ setup.FirewallInstallOptions) error {
		return setup.InstallFirewall(ctx, setup.FirewallInstallOptions{
			GOOS:    "linux",
			GetEUID: func() int { return 1000 },
		})
	}
	stdout.Reset()
	stderr.Reset()
	code = runCLI([]string{"setup", "--install-firewall"}, strings.NewReader(""), &stdout, &stderr, depsNonRoot)
	if code != 1 {
		t.Fatalf("expected exit 1 on non-root --install-firewall, got %d", code)
	}
	if !strings.Contains(stderr.String(), "root") {
		t.Fatalf("expected root error in stderr, got %q", stderr.String())
	}

	// 4. Conflicting flags fail cleanly.
	for _, args := range [][]string{
		{"setup", "--print-firewall", "--install-firewall"},
		{"setup", "--json", "--print-firewall"},
		{"setup", "--json", "--install-firewall"},
	} {
		stdout.Reset()
		stderr.Reset()
		code = runCLI(args, strings.NewReader(""), &stdout, &stderr, depsInstall)
		if code != 1 {
			t.Fatalf("expected exit 1 for conflicting flags %v, got %d", args, code)
		}
	}
}

func TestCLIAndLauncherHaveNoExcludedTerms(t *testing.T) {
	excluded := []string{"bud" + "get", "daily_" + "jobs", "Bud" + "getConfig", "Bud" + "getState", "big_" + "cap"}
	paths := []string{
		"main.go",
		"main_test.go",
		"unlock_unix.go",
		"unlock_other.go",
		filepath.Join("..", "..", "bin", "ci-gate"),
	}
	for _, p := range paths {
		data, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("ReadFile(%q): %v", p, err)
		}
		lower := strings.ToLower(string(data))
		for _, term := range excluded {
			if strings.Contains(lower, strings.ToLower(term)) {
				t.Fatalf("%s unexpectedly contains excluded term %q", p, term)
			}
		}
	}
}
