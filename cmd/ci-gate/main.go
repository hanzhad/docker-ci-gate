package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/hanzhad/docker-ci-gate/internal/auth"
	"github.com/hanzhad/docker-ci-gate/internal/config"
	"github.com/hanzhad/docker-ci-gate/internal/control"
	"github.com/hanzhad/docker-ci-gate/internal/daemon"
	"github.com/hanzhad/docker-ci-gate/internal/forge"
)

var version = "v2.0.0-dev"

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "ci-gate: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		printUsage()
		return errors.New("missing command")
	}
	switch args[0] {
	case "--version", "-v", "version":
		fmt.Printf("ci-gate %s\n", version)
		return nil
	case "help", "-h", "--help":
		printUsage()
		return nil
	case "daemon", "up":
		return runDaemon(args[1:])
	case "status":
		return runStatus(args[1:])
	case "pause":
		return runSimplePost("/v2/pause", nil)
	case "resume":
		return runSimplePost("/v2/resume", nil)
	case "budget":
		return runBudget(args[1:])
	case "unlock":
		return runUnlock(args[1:])
	case "_sock-proxy":
		return runSockProxy(args[1:])
	default:
		return fmt.Errorf("unknown command %q", args[0])
	}
}

func printUsage() {
	fmt.Fprintln(os.Stderr, "usage: ci-gate <version|daemon|up|status|pause|resume|budget|unlock|_sock-proxy>")
}

func loadConfigOrDefault(pathOverride string) (config.Config, config.Paths, error) {
	paths, err := config.ResolvePaths()
	if err != nil {
		return config.Config{}, config.Paths{}, err
	}
	cfgPath := pathOverride
	if cfgPath == "" {
		cfgPath = paths.ConfigFile
	}
	if _, err := os.Stat(cfgPath); errors.Is(err, os.ErrNotExist) {
		return config.Default(), paths, nil
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return config.Config{}, paths, err
	}
	return cfg, paths, nil
}

func runDaemon(args []string) error {
	fs := flag.NewFlagSet("daemon", flag.ContinueOnError)
	cfgPath := fs.String("config", "", "path to config.yaml")
	if err := fs.Parse(args); err != nil {
		return err
	}

	cfg, paths, err := loadConfigOrDefault(*cfgPath)
	if err != nil {
		return err
	}
	apiToken, err := auth.EnsureAPIToken(paths.StateDir)
	if err != nil {
		return fmt.Errorf("ensure api.token: %w", err)
	}

	patStore := auth.NewPATStore(cfg.PATDir)
	adapter := forge.NewGitHubAdapter("", patStore, nil)
	d := daemon.New(cfg, adapter, nil)

	srv := &control.DualServer{
		TCPAddr:    cfg.TCPListenAddr,
		UnixPath:   cfg.UnixSocketPath,
		APIToken:   apiToken,
		Controller: d,
	}
	if err := srv.Start(); err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	go func() {
		<-ctx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
	}()

	return d.RunLoop(ctx)
}

func controlClient() (*http.Client, string, string, error) {
	cfg, paths, err := loadConfigOrDefault("")
	if err != nil {
		return nil, "", "", err
	}
	if _, err := os.Stat(cfg.UnixSocketPath); err == nil {
		cl := &http.Client{
			Timeout: 10 * time.Second,
			Transport: &http.Transport{
				DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
					var d net.Dialer
					return d.DialContext(ctx, "unix", cfg.UnixSocketPath)
				},
			},
		}
		return cl, "http://unix", "", nil
	}
	tok, err := auth.EnsureAPIToken(paths.StateDir)
	if err != nil {
		return nil, "", "", err
	}
	return &http.Client{Timeout: 10 * time.Second}, "http://" + cfg.TCPListenAddr, tok, nil
}

func runStatus(args []string) error {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	asJSON := fs.Bool("json", false, "output JSON status")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cl, base, tok, err := controlClient()
	if err != nil {
		return err
	}
	req, err := http.NewRequest(http.MethodGet, base+"/v2/status", nil)
	if err != nil {
		return err
	}
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := cl.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("status request failed (%d): %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	if *asJSON {
		_, err = os.Stdout.Write(body)
		return err
	}
	var snap control.StatusSnapshot
	if err := json.Unmarshal(body, &snap); err != nil {
		return err
	}
	fmt.Printf("paused=%v pods=%d slots(little=%d/%d big=%d/%d mega=%d/%d) queue(little=%d big=%d mega=%d)\n",
		snap.Paused, len(snap.Pods),
		snap.Slots.Little.Used, snap.Slots.Little.Capacity,
		snap.Slots.Big.Used, snap.Slots.Big.Capacity,
		snap.Slots.Mega.Used, snap.Slots.Mega.Capacity,
		snap.Queue.Little, snap.Queue.Big, snap.Queue.Mega,
	)
	return nil
}

func runSimplePost(path string, payload any) error {
	cl, base, tok, err := controlClient()
	if err != nil {
		return err
	}
	var body io.Reader
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(http.MethodPost, base+path, body)
	if err != nil {
		return err
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := cl.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("%s failed (%d): %s", path, resp.StatusCode, strings.TrimSpace(string(b)))
	}
	return nil
}

func runBudget(args []string) error {
	if len(args) != 1 {
		return errors.New("usage: ci-gate budget <daily_limit>")
	}
	limit, err := strconv.Atoi(args[0])
	if err != nil || limit < 0 {
		return errors.New("daily_limit must be an integer >= 0")
	}
	return runSimplePost("/v2/budget", map[string]int{"daily_limit": limit})
}

func runSockProxy(args []string) error {
	fs := flag.NewFlagSet("_sock-proxy", flag.ContinueOnError)
	sockPath := fs.String("socket", "/run/gate/api.sock", "path to control unix socket")
	if err := fs.Parse(args); err != nil {
		return err
	}
	return control.SockProxy(context.Background(), *sockPath, os.Stdin, os.Stdout)
}
