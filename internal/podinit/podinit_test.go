package podinit

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestRenderDockerDaemonJSONHasHyphenatedProxiesAndMirror(t *testing.T) {
	cfg := PodConfig{
		EphemeralDir:   "/mnt/ephemeral",
		EgressProxy:    "http://10.249.0.2:3128",
		RegistryMirror: "http://10.249.0.2:5000",
		NoProxy:        DefaultNoProxy,
	}
	raw, err := RenderDockerDaemonJSON(cfg)
	if err != nil {
		t.Fatalf("RenderDockerDaemonJSON failed: %v", err)
	}

	var parsed map[string]any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("invalid json: %v", err)
	}
	if parsed["data-root"] != "/mnt/ephemeral/docker" {
		t.Fatalf("unexpected data-root: %v", parsed["data-root"])
	}
	if parsed["bip"] != "10.250.0.1/24" {
		t.Fatalf("unexpected bip: %v", parsed["bip"])
	}
	proxies, ok := parsed["proxies"].(map[string]any)
	if !ok {
		t.Fatalf("missing proxies map: %v", parsed)
	}
	if proxies["http-proxy"] != cfg.EgressProxy || proxies["https-proxy"] != cfg.EgressProxy {
		t.Fatalf("expected hyphenated proxy keys, got %v", proxies)
	}
	mirrors, ok := parsed["registry-mirrors"].([]any)
	if !ok || len(mirrors) != 1 || mirrors[0] != cfg.RegistryMirror {
		t.Fatalf("unexpected registry-mirrors: %v", parsed["registry-mirrors"])
	}
}

func TestRenderAptAndClientConfigs(t *testing.T) {
	cfg := ConfigFromEnv(func(k string) string {
		switch k {
		case "CI_EGRESS_PROXY":
			return "http://10.249.1.2:3128"
		case "EPHEMERAL_SIZE_GB":
			return "40"
		default:
			return ""
		}
	})
	if cfg.EphemeralSizeGB != 40 {
		t.Fatalf("expected EphemeralSizeGB=40, got %d", cfg.EphemeralSizeGB)
	}
	apt := RenderAptProxyConf(cfg.EgressProxy)
	if !strings.Contains(apt, `Acquire::https::Proxy "http://10.249.1.2:3128";`) {
		t.Fatalf("unexpected apt proxy conf: %q", apt)
	}
	clientRaw, err := RenderDockerClientConfigJSON(cfg)
	if err != nil {
		t.Fatalf("RenderDockerClientConfigJSON: %v", err)
	}
	if !strings.Contains(string(clientRaw), `"httpsProxy": "http://10.249.1.2:3128"`) {
		t.Fatalf("unexpected docker client config: %s", string(clientRaw))
	}
}

func TestSelectIPTablesBackendFallbackToLegacy(t *testing.T) {
	var calls []string
	mode := SelectIPTablesBackend(func(name string, args ...string) error {
		calls = append(calls, name+" "+strings.Join(args, " "))
		if name == "iptables-nft" {
			return errors.New("nf_tables unsupported")
		}
		return nil
	})
	if mode != "legacy" {
		t.Fatalf("expected legacy fallback, got %q", mode)
	}
	if len(calls) != 3 || !strings.Contains(calls[1], "iptables-legacy") {
		t.Fatalf("unexpected fallback commands: %v", calls)
	}
}

func TestLazyDockerProxyStartsOnceAndForwardsTraffic(t *testing.T) {
	tmp := t.TempDir()
	pubSock := filepath.Join(tmp, "docker.sock")
	intSock := filepath.Join(tmp, "internal", "docker.sock")

	var starts atomic.Int32
	var backendSrv *http.Server

	proxy := &LazyDockerProxy{
		PublicSock:   pubSock,
		InternalSock: intSock,
		PingTimeout:  5 * time.Second,
		StartDockerd: func(_ context.Context, sock string) (func(), error) {
			starts.Add(1)
			ln, err := net.Listen("unix", sock)
			if err != nil {
				return nil, err
			}
			mux := http.NewServeMux()
			mux.HandleFunc("/_ping", func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte("OK"))
			})
			mux.HandleFunc("/version", func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(`{"Version":"test"}`))
			})
			srv := &http.Server{Handler: mux}
			backendSrv = srv
			go func() { _ = srv.Serve(ln) }()
			return func() {
				_ = srv.Close()
				_ = os.Remove(sock)
			}, nil
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := proxy.Start(ctx); err != nil {
		t.Fatalf("LazyDockerProxy.Start: %v", err)
	}
	defer func() { _ = proxy.Close() }()

	// Must remain lazy until first client connects.
	if starts.Load() != 0 {
		t.Fatalf("dockerd must not start before first connection")
	}

	client := &http.Client{
		Transport: &http.Transport{
			DialContext: func(c context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(c, "unix", pubSock)
			},
		},
	}

	// Fire 5 concurrent requests; starter must run exactly once.
	var wg sync.WaitGroup
	errs := make(chan error, 5)
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := client.Get("http://docker/version")
			if err != nil {
				errs <- err
				return
			}
			defer resp.Body.Close()
			b, err := io.ReadAll(resp.Body)
			if err != nil || !strings.Contains(string(b), `"Version":"test"`) {
				errs <- errors.New("unexpected response: " + string(b))
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("proxy request failed: %v", err)
	}

	if starts.Load() != 1 {
		t.Fatalf("expected StartDockerd called exactly once, got %d", starts.Load())
	}
	if backendSrv == nil {
		t.Fatalf("expected backend server to be created")
	}
}

func TestLazyDockerProxyRetriesAfterFailedStart(t *testing.T) {
	tmp := t.TempDir()
	pubSock := filepath.Join(tmp, "docker.sock")
	intSock := filepath.Join(tmp, "internal", "docker.sock")

	var starts atomic.Int32
	var stops atomic.Int32

	proxy := &LazyDockerProxy{
		PublicSock:   pubSock,
		InternalSock: intSock,
		PingTimeout:  300 * time.Millisecond,
		StartDockerd: func(_ context.Context, sock string) (func(), error) {
			attempt := starts.Add(1)
			if attempt == 1 {
				// Simulate slow/unresponsive dockerd: never serves /_ping.
				return func() { stops.Add(1) }, nil
			}
			ln, err := net.Listen("unix", sock)
			if err != nil {
				return nil, err
			}
			mux := http.NewServeMux()
			mux.HandleFunc("/_ping", func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte("OK"))
			})
			mux.HandleFunc("/version", func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(`{"Version":"retry-ok"}`))
			})
			srv := &http.Server{Handler: mux}
			go func() { _ = srv.Serve(ln) }()
			return func() {
				stops.Add(1)
				_ = srv.Close()
				_ = os.Remove(sock)
			}, nil
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := proxy.Start(ctx); err != nil {
		t.Fatalf("LazyDockerProxy.Start: %v", err)
	}
	defer func() { _ = proxy.Close() }()

	client := &http.Client{
		Transport: &http.Transport{
			DialContext: func(c context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(c, "unix", pubSock)
			},
		},
	}

	// First request fails /_ping; proxy must clean up attempt 1 and NOT cache failure.
	if resp, err := client.Get("http://docker/version"); err == nil {
		_ = resp.Body.Close()
		t.Fatalf("expected first request to fail when attempt 1 never serves /_ping")
	}
	if stops.Load() != 1 {
		t.Fatalf("expected failed attempt 1 stopFn to be called, got stops=%d", stops.Load())
	}

	// Second request retries and succeeds.
	resp, err := client.Get("http://docker/version")
	if err != nil {
		t.Fatalf("expected second request to succeed after retry: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil || !strings.Contains(string(body), `"Version":"retry-ok"`) {
		t.Fatalf("unexpected retry response: %q err=%v", string(body), err)
	}
	if starts.Load() != 2 {
		t.Fatalf("expected exactly 2 start attempts, got %d", starts.Load())
	}
}

func TestConfigFromEnvRuntimeProfile(t *testing.T) {
	cases := []struct {
		name string
		val  string
		want string
	}{
		{name: "unset defaults to kata-dragonball", val: "", want: "kata-dragonball"},
		{name: "whitespace defaults to kata-dragonball", val: "   ", want: "kata-dragonball"},
		{name: "kata-dragonball", val: "kata-dragonball", want: "kata-dragonball"},
		{name: "kata-vz", val: "kata-vz", want: "kata-vz"},
		{name: "sysbox trimmed", val: " sysbox ", want: "sysbox"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := ConfigFromEnv(func(k string) string {
				if k == "CI_RUNTIME_PROFILE" {
					return tc.val
				}
				return ""
			})
			if cfg.RuntimeProfile != tc.want {
				t.Fatalf("RuntimeProfile = %q, want %q", cfg.RuntimeProfile, tc.want)
			}
		})
	}
}

func TestEnsureEphemeralDir(t *testing.T) {
	tmp := t.TempDir()
	target := filepath.Join(tmp, "nested", "ephemeral")
	cfg := PodConfig{EphemeralDir: target}

	if err := EnsureEphemeralDir(cfg); err != nil {
		t.Fatalf("EnsureEphemeralDir() error = %v", err)
	}
	info, err := os.Stat(target)
	if err != nil {
		t.Fatalf("Stat(%q) error = %v", target, err)
	}
	if !info.IsDir() {
		t.Fatalf("%q is not a directory", target)
	}

	// Idempotent when directory already exists.
	if err := EnsureEphemeralDir(cfg); err != nil {
		t.Fatalf("EnsureEphemeralDir() second call error = %v", err)
	}

	// Fails when parent path is a regular file.
	fileParent := filepath.Join(tmp, "file-parent")
	if err := os.WriteFile(fileParent, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := EnsureEphemeralDir(PodConfig{EphemeralDir: filepath.Join(fileParent, "ephemeral")}); err == nil {
		t.Fatalf("expected EnsureEphemeralDir() to fail when parent is a regular file")
	}
}

func TestRunRuntimeProfileValidationAndDispatch(t *testing.T) {
	origPrepare := PrepareRuntime
	t.Cleanup(func() { PrepareRuntime = origPrepare })

	for _, bad := range []string{"unknown", "runc", "kata-qemu"} {
		t.Run("rejects-"+bad, func(t *testing.T) {
			called := false
			PrepareRuntime = func(context.Context, PodConfig) error {
				called = true
				return nil
			}
			err := Run(context.Background(), PodConfig{
				JITConfig:      "jit-token",
				RuntimeProfile: bad,
			})
			if err == nil {
				t.Fatalf("Run() succeeded for unknown RuntimeProfile %q", bad)
			}
			if called {
				t.Fatalf("PrepareRuntime must not be called for unknown RuntimeProfile %q", bad)
			}
		})
	}

	sentinel := errors.New("stop-after-prepare")
	for _, profile := range []string{"", "kata-dragonball", "kata-vz", "sysbox"} {
		t.Run("dispatches-"+profile, func(t *testing.T) {
			var gotCfg PodConfig
			PrepareRuntime = func(_ context.Context, cfg PodConfig) error {
				gotCfg = cfg
				return sentinel
			}
			err := Run(context.Background(), PodConfig{
				JITConfig:      "jit-token",
				RuntimeProfile: profile,
			})
			if !errors.Is(err, sentinel) {
				t.Fatalf("Run() error = %v, want errors.Is(sentinel)", err)
			}
			if gotCfg.RuntimeProfile != profile {
				t.Fatalf("PrepareRuntime got RuntimeProfile = %q, want %q", gotCfg.RuntimeProfile, profile)
			}
		})
	}
}

func TestPrepareRuntimeBranching(t *testing.T) {
	if err := PrepareRuntime(context.Background(), PodConfig{RuntimeProfile: "runc"}); err == nil {
		t.Fatalf("PrepareRuntime() accepted unknown profile")
	}

	runBranch := func(t *testing.T, profile string, failStep string) ([]string, string, error) {
		t.Helper()
		var steps []string
		var gotEvacProfile string
		stepErr := errors.New("boom-" + failStep)

		err := prepareRuntimeWith(
			PodConfig{RuntimeProfile: profile, EphemeralDir: t.TempDir()},
			func() error {
				steps = append(steps, "PrepareKataFS")
				if failStep == "PrepareKataFS" {
					return stepErr
				}
				return nil
			},
			func(PodConfig) error {
				steps = append(steps, "SetupEphemeralExt4")
				if failStep == "SetupEphemeralExt4" {
					return stepErr
				}
				return nil
			},
			func(PodConfig) error {
				steps = append(steps, "EnsureEphemeralDir")
				if failStep == "EnsureEphemeralDir" {
					return stepErr
				}
				return nil
			},
			func(PodConfig) error {
				steps = append(steps, "MountSeedOverlays")
				if failStep == "MountSeedOverlays" {
					return stepErr
				}
				return nil
			},
			func(p string) error {
				steps = append(steps, "EvacuateCgroupsForProfile")
				gotEvacProfile = p
				if failStep == "EvacuateCgroupsForProfile" {
					return stepErr
				}
				return nil
			},
		)
		return steps, gotEvacProfile, err
	}

	for _, profile := range []string{"", "kata-dragonball", "kata-vz"} {
		t.Run("kata-profile-"+profile, func(t *testing.T) {
			steps, evacProfile, err := runBranch(t, profile, "")
			if err != nil {
				t.Fatalf("prepareRuntimeWith(%q) error = %v", profile, err)
			}
			wantSteps := []string{"PrepareKataFS", "SetupEphemeralExt4", "MountSeedOverlays", "EvacuateCgroupsForProfile"}
			if !slices.Equal(steps, wantSteps) {
				t.Fatalf("steps = %v, want %v", steps, wantSteps)
			}
			if profile == "" {
				if evacProfile != "" && evacProfile != "kata-dragonball" {
					t.Fatalf("evacProfile = %q, want empty or kata-dragonball", evacProfile)
				}
			} else if evacProfile != profile {
				t.Fatalf("evacProfile = %q, want %q", evacProfile, profile)
			}
		})
	}

	t.Run("sysbox-skips-katafs-and-ext4", func(t *testing.T) {
		steps, evacProfile, err := runBranch(t, "sysbox", "")
		if err != nil {
			t.Fatalf("prepareRuntimeWith(sysbox) error = %v", err)
		}
		wantSteps := []string{"EnsureEphemeralDir", "MountSeedOverlays", "EvacuateCgroupsForProfile"}
		if !slices.Equal(steps, wantSteps) {
			t.Fatalf("steps = %v, want %v", steps, wantSteps)
		}
		if evacProfile != "sysbox" {
			t.Fatalf("evacProfile = %q, want sysbox", evacProfile)
		}
	})

	t.Run("unknown-profile-fails-fast", func(t *testing.T) {
		steps, _, err := runBranch(t, "runc", "")
		if err == nil {
			t.Fatalf("expected error for unknown profile")
		}
		if len(steps) != 0 {
			t.Fatalf("expected zero steps on unknown profile, got %v", steps)
		}
	})

	t.Run("propagates-step-errors", func(t *testing.T) {
		steps, _, err := runBranch(t, "kata-vz", "SetupEphemeralExt4")
		if err == nil {
			t.Fatalf("expected SetupEphemeralExt4 error")
		}
		want := []string{"PrepareKataFS", "SetupEphemeralExt4"}
		if !slices.Equal(steps, want) {
			t.Fatalf("steps = %v, want %v", steps, want)
		}

		steps, _, err = runBranch(t, "sysbox", "EnsureEphemeralDir")
		if err == nil {
			t.Fatalf("expected EnsureEphemeralDir error")
		}
		wantSysbox := []string{"EnsureEphemeralDir"}
		if !slices.Equal(steps, wantSysbox) {
			t.Fatalf("sysbox steps = %v, want %v", steps, wantSysbox)
		}
	})
}

func TestCIRunnerDockerfileParity(t *testing.T) {
	dockerfilePath := filepath.Join("..", "..", "images", "ci-runner", "Dockerfile")
	raw, err := os.ReadFile(dockerfilePath)
	if err != nil {
		t.Fatalf("read %s: %v", dockerfilePath, err)
	}

	// Strip comment lines and join backslash line continuations into logical instructions.
	var logicalLines []string
	var cur strings.Builder
	for _, line := range strings.Split(string(raw), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if strings.HasSuffix(trimmed, "\\") {
			cur.WriteString(strings.TrimSuffix(trimmed, "\\"))
			cur.WriteByte(' ')
			continue
		}
		cur.WriteString(trimmed)
		logicalLines = append(logicalLines, cur.String())
		cur.Reset()
	}
	if cur.Len() > 0 {
		logicalLines = append(logicalLines, cur.String())
	}
	joined := strings.Join(logicalLines, "\n")

	t.Run("installs-openssh-client", func(t *testing.T) {
		aptWithSSH := regexp.MustCompile(`apt-get\s+install\b[^\n]*\bopenssh-client\b`)
		if !aptWithSSH.MatchString(joined) {
			t.Fatalf("images/ci-runner/Dockerfile must install openssh-client via apt-get")
		}
	})

	t.Run("installs-multiarch-gh-cli", func(t *testing.T) {
		ghVersionArg := regexp.MustCompile(`(?m)^\s*ARG\s+GH_VERSION=\S+`)
		if !ghVersionArg.MatchString(joined) {
			t.Fatalf("images/ci-runner/Dockerfile must define non-empty ARG GH_VERSION=")
		}

		var ghRunLine string
		for _, inst := range logicalLines {
			if strings.Contains(inst, "github.com/cli/cli/releases/download/") &&
				strings.Contains(inst, "gh_${GH_VERSION}_linux_") {
				ghRunLine = inst
				break
			}
		}
		if ghRunLine == "" {
			t.Fatalf("images/ci-runner/Dockerfile must download gh_${GH_VERSION}_linux_ from github.com/cli/cli/releases/download/")
		}
		if !regexp.MustCompile(`gh_\$\{GH_VERSION\}_linux_\$`).MatchString(ghRunLine) {
			t.Fatalf("gh CLI download must parameterize architecture instead of hardcoding a single arch: %s", ghRunLine)
		}
		if !strings.Contains(ghRunLine, "amd64") || !strings.Contains(ghRunLine, "arm64") {
			t.Fatalf("gh CLI download RUN instruction must support both amd64 and arm64: %s", ghRunLine)
		}
	})

	t.Run("grants-runner-ownership-of-writable-dirs", func(t *testing.T) {
		ownerPattern := `(?:runner:runner|1001:1001|"?\$\{?RUNNER_UID\}?:\$\{?RUNNER_GID\}?"?)`
		for _, dir := range []string{"/opt/ms-playwright", "/opt/hostedtoolcache", "/usr/local/bin"} {
			re := regexp.MustCompile(`chown\b[^\n;&|]*` + ownerPattern + `[^\n;&|]*\s+` + regexp.QuoteMeta(dir) + `(?:\s|$|;|&|\|)`)
			if !re.MatchString(joined) {
				t.Fatalf("images/ci-runner/Dockerfile must grant runner ownership of %s", dir)
			}
		}
	})
}
