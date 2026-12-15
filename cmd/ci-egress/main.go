package main

import (
	"context"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/hanzhad/self-hosted-ci-runners/internal/egress"
)

var version = "v2.0.0-dev"

func main() {
	if len(os.Args) > 1 && (os.Args[1] == "--version" || os.Args[1] == "-v") {
		fmt.Printf("ci-egress %s\n", version)
		return
	}

	proxyAddr := flag.String("proxy-addr", ":3128", "listen address for HTTP/HTTPS egress proxy")
	registryAddr := flag.String("registry-addr", ":5000", "listen address for read-only registry mirror proxy")
	registryUpstream := flag.String("registry-upstream", "http://ci-registry:5000", "upstream registry:2 URL")
	allowedPortsCSV := flag.String("allowed-ports", "80,443", "comma-separated allowed egress ports")
	extraDenyCSV := flag.String("deny-cidrs", "", "comma-separated extra deny IPs or CIDRs (host LAN/Tailscale/WAN)")
	flag.Parse()

	ports, err := parsePorts(*allowedPortsCSV)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ci-egress: %v\n", err)
		os.Exit(1)
	}
	var extraDeny []string
	for _, s := range strings.Split(*extraDenyCSV, ",") {
		if t := strings.TrimSpace(s); t != "" {
			extraDeny = append(extraDeny, t)
		}
	}

	proxyHandler, err := egress.NewProxy(egress.Config{
		AllowedPorts: ports,
		ExtraDeny:    extraDeny,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "ci-egress: %v\n", err)
		os.Exit(1)
	}

	proxySrv := &http.Server{
		Addr:              *proxyAddr,
		Handler:           proxyHandler,
		ReadHeaderTimeout: 10 * time.Second,
	}

	var regSrv *http.Server
	if strings.TrimSpace(*registryAddr) != "" && strings.TrimSpace(*registryUpstream) != "" {
		regHandler, err := egress.NewRegistryReadOnlyProxy(*registryUpstream)
		if err != nil {
			fmt.Fprintf(os.Stderr, "ci-egress: %v\n", err)
			os.Exit(1)
		}
		regSrv = &http.Server{
			Addr:              *registryAddr,
			Handler:           regHandler,
			ReadHeaderTimeout: 10 * time.Second,
		}
	}

	errCh := make(chan error, 2)
	go func() {
		if err := proxySrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			errCh <- fmt.Errorf("proxy server: %w", err)
		}
	}()
	if regSrv != nil {
		go func() {
			if err := regSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
				errCh <- fmt.Errorf("registry proxy server: %w", err)
			}
		}()
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	select {
	case <-ctx.Done():
	case err := <-errCh:
		fmt.Fprintf(os.Stderr, "ci-egress: %v\n", err)
		os.Exit(1)
	}

	shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = proxySrv.Shutdown(shutCtx)
	if regSrv != nil {
		_ = regSrv.Shutdown(shutCtx)
	}
}

func parsePorts(csv string) ([]int, error) {
	var out []int
	for _, part := range strings.Split(csv, ",") {
		s := strings.TrimSpace(part)
		if s == "" {
			continue
		}
		p, err := strconv.Atoi(s)
		if err != nil || p < 1 || p > 65535 {
			return nil, fmt.Errorf("invalid port %q", s)
		}
		out = append(out, p)
	}
	return out, nil
}
