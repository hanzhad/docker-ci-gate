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
