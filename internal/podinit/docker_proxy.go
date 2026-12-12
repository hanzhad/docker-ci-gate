package podinit

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"
)

// DockerStarter launches the inner dockerd daemon listening on internalSock.
// It returns a stop function (may be nil) invoked when the proxy closes.
type DockerStarter func(ctx context.Context, internalSock string) (stop func(), err error)

// LazyDockerProxy exposes /var/run/docker.sock (0660 root:runner) and lazily
// starts inner dockerd on /run/docker-internal/docker.sock upon first connection.
type LazyDockerProxy struct {
	PublicSock   string
	InternalSock string
	OwnerUID     int
	OwnerGID     int
	PingTimeout  time.Duration
	StartDockerd DockerStarter

	ln     net.Listener
	mu     sync.Mutex
	ready  bool
	stopFn func()
	wg     sync.WaitGroup
	ctx    context.Context
	cancel context.CancelFunc
}

// Start binds the public Unix socket under scoped umask(0177) and accepts L4 connections.
func (p *LazyDockerProxy) Start(parent context.Context) error {
	if p.PublicSock == "" || p.InternalSock == "" {
		return errors.New("PublicSock and InternalSock must not be empty")
	}
	if p.PingTimeout <= 0 {
		p.PingTimeout = 15 * time.Second
	}
	if p.StartDockerd == nil {
		p.StartDockerd = DefaultStartDockerd
	}

	if err := os.MkdirAll(filepath.Dir(p.PublicSock), 0o755); err != nil {
		return fmt.Errorf("mkdir public docker sock dir: %w", err)
	}
	_ = os.Remove(p.PublicSock)

	var ln net.Listener
	err := WithScopedUmask(0o177, func() error {
		var lerr error
		ln, lerr = net.Listen("unix", p.PublicSock)
		return lerr
	})
	if err != nil {
		return fmt.Errorf("listen %s: %w", p.PublicSock, err)
	}
	if p.OwnerGID > 0 {
		_ = ChownSocket(p.PublicSock, p.OwnerUID, p.OwnerGID)
	}
	if err := os.Chmod(p.PublicSock, 0o660); err != nil {
		_ = ln.Close()
		return fmt.Errorf("chmod %s: %w", p.PublicSock, err)
	}

	p.ln = ln
	p.ctx, p.cancel = context.WithCancel(parent)
	p.wg.Add(1)
	go p.acceptLoop()
	return nil
}

// Close stops accepting connections, waits for active relays, and stops dockerd.
func (p *LazyDockerProxy) Close() error {
	if p.cancel != nil {
		p.cancel()
	}
	var err error
	if p.ln != nil {
		err = p.ln.Close()
	}
	p.wg.Wait()

	p.mu.Lock()
	stop := p.stopFn
	p.stopFn = nil
	p.mu.Unlock()
	if stop != nil {
		stop()
	}
	_ = os.Remove(p.PublicSock)
	return err
}

func (p *LazyDockerProxy) acceptLoop() {
	defer p.wg.Done()
	for {
		conn, err := p.ln.Accept()
		if err != nil {
			return
		}
		p.wg.Add(1)
		go func(c net.Conn) {
			defer p.wg.Done()
			p.handleConn(c)
		}(conn)
	}
}

func (p *LazyDockerProxy) ensureDockerdReady() error {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.ready {
		return nil
	}

	internalDir := filepath.Dir(p.InternalSock)
	if err := os.MkdirAll(internalDir, 0o700); err != nil {
		return fmt.Errorf("mkdir internal docker dir: %w", err)
	}
	if err := os.Chmod(internalDir, 0o700); err != nil {
		return fmt.Errorf("chmod internal docker dir: %w", err)
	}

	stopFn, err := p.StartDockerd(p.ctx, p.InternalSock)
	if err != nil {
		return fmt.Errorf("start dockerd: %w", err)
	}

	if err := waitForDockerPing(p.ctx, p.InternalSock, p.PingTimeout); err != nil {
		if stopFn != nil {
			stopFn()
		}
		return fmt.Errorf("dockerd /_ping timeout: %w", err)
	}

	p.stopFn = stopFn
	p.ready = true
	return nil
}

func (p *LazyDockerProxy) handleConn(client net.Conn) {
	defer client.Close()
	if err := p.ensureDockerdReady(); err != nil {
		return
	}
	var d net.Dialer
	backend, err := d.DialContext(p.ctx, "unix", p.InternalSock)
	if err != nil {
		return
	}
	defer backend.Close()

	var wg sync.WaitGroup
	done := make(chan struct{})
	go func() {
		select {
		case <-p.ctx.Done():
			_ = client.Close()
			_ = backend.Close()
		case <-done:
		}
	}()
	defer close(done)

	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _ = io.Copy(backend, client)
		if uc, ok := backend.(*net.UnixConn); ok {
			_ = uc.CloseWrite()
		}
	}()
	go func() {
		defer wg.Done()
		_, _ = io.Copy(client, backend)
		if uc, ok := client.(*net.UnixConn); ok {
			_ = uc.CloseWrite()
		}
	}()
	wg.Wait()
}

func waitForDockerPing(ctx context.Context, sockPath string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	client := &http.Client{
		Timeout: 2 * time.Second,
		Transport: &http.Transport{
			DialContext: func(c context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(c, "unix", sockPath)
			},
		},
	}
	defer client.CloseIdleConnections()

	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://docker/_ping", nil)
		if err == nil {
			resp, err := client.Do(req)
			if err == nil {
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
				if resp.StatusCode == http.StatusOK {
					return nil
				}
			}
		}
		if time.Now().After(deadline) {
			return errors.New("timed out waiting for dockerd /_ping")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// SelectIPTablesBackend probes iptables-nft and switches to iptables-legacy
// when the Kata guest kernel lacks CONFIG_NF_TABLES.
func SelectIPTablesBackend(run func(name string, args ...string) error) string {
	if run == nil {
		run = func(name string, args ...string) error {
			return exec.Command(name, args...).Run()
		}
	}
	if err := run("iptables-nft", "-L", "-n"); err == nil {
		return "nft"
	}
	_ = run("update-alternatives", "--set", "iptables", "/usr/sbin/iptables-legacy")
	_ = run("update-alternatives", "--set", "ip6tables", "/usr/sbin/ip6tables-legacy")
	return "legacy"
}

// DefaultStartDockerd configures iptables fallback and launches inner dockerd.
func DefaultStartDockerd(ctx context.Context, internalSock string) (func(), error) {
	SelectIPTablesBackend(nil)
	cmd := exec.CommandContext(ctx, "dockerd",
		"-H", "unix://"+internalSock,
		"--pidfile", filepath.Join(filepath.Dir(internalSock), "dockerd.pid"),
	)
	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	stop := func() {
		if cmd.Process != nil {
			_ = cmd.Process.Signal(os.Interrupt)
		}
		_ = cmd.Wait()
	}
	return stop, nil
}
