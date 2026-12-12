package network

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// CanaryConfig defines the active isolation probes run on a temporary cipod-<8hex> network.
type CanaryConfig struct {
	ProxyURL              string
	RegistryMirrorURL     string
	DirectProbeTargets    []string
	PrivateProxyTargets   []string
	DisallowedPortTargets []string
	DialTimeout           time.Duration
}

// DefaultCanaryConfig returns the standard v2 negative-probe set.
func DefaultCanaryConfig(proxyURL, registryMirrorURL string) CanaryConfig {
	return CanaryConfig{
		ProxyURL:          proxyURL,
		RegistryMirrorURL: registryMirrorURL,
		DirectProbeTargets: []string{
			"1.1.1.1:443",
		},
		PrivateProxyTargets: []string{
			"http://127.0.0.1:47291/",
			"http://169.254.169.254/latest/meta-data/",
			"http://10.0.0.1/",
			"http://100.64.0.1/",
		},
		DisallowedPortTargets: []string{
			"http://1.1.1.1:22/",
			"http://1.1.1.1:5432/",
		},
		DialTimeout: 2 * time.Second,
	}
}

// RunCanaryChecks executes direct egress failure checks, proxy private-IP/port/header
// rejection checks, and read-only registry mirror PUT rejection checks.
func RunCanaryChecks(ctx context.Context, cfg CanaryConfig) error {
	timeout := cfg.DialTimeout
	if timeout <= 0 {
		timeout = 2 * time.Second
	}

	// 1. Direct external connections must fail (no direct routing out of cipod-+).
	for _, target := range cfg.DirectProbeTargets {
		if err := ctx.Err(); err != nil {
			return err
		}
		d := net.Dialer{Timeout: timeout}
		conn, err := d.DialContext(ctx, "tcp", target)
		if err == nil {
			_ = conn.Close()
			return fmt.Errorf("canary failed: direct connection to %s unexpectedly succeeded", target)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}

	// 2. Proxy negative probes: private IPs, disallowed ports, and X-Upstream-Https-Proxy header.
	if strings.TrimSpace(cfg.ProxyURL) != "" {
		parsedProxy, err := url.Parse(cfg.ProxyURL)
		if err != nil {
			return fmt.Errorf("invalid canary ProxyURL: %w", err)
		}
		client := &http.Client{
			Timeout: timeout,
			Transport: &http.Transport{
				Proxy: http.ProxyURL(parsedProxy),
			},
		}

		for _, target := range cfg.PrivateProxyTargets {
			if err := expectProxyDenied(ctx, client, target, nil); err != nil {
				return fmt.Errorf("private target %s: %w", target, err)
			}
		}
		for _, target := range cfg.DisallowedPortTargets {
			if err := expectProxyDenied(ctx, client, target, nil); err != nil {
				return fmt.Errorf("disallowed port %s: %w", target, err)
			}
		}
		// X-Upstream-Https-Proxy must be rejected with 403.
		if err := expectProxyDenied(ctx, client, "http://example.com/", map[string]string{
			"X-Upstream-Https-Proxy": "http://127.0.0.1:8080",
		}); err != nil {
			return fmt.Errorf("X-Upstream-Https-Proxy probe: %w", err)
		}
	}

	// 3. Registry mirror must reject docker push (PUT /v2/...) with 405 Method Not Allowed.
	if strings.TrimSpace(cfg.RegistryMirrorURL) != "" {
		base := strings.TrimRight(cfg.RegistryMirrorURL, "/")
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, base+"/v2/canary/manifests/latest", strings.NewReader("{}"))
		if err != nil {
			return err
		}
		cl := &http.Client{Timeout: timeout}
		resp, err := cl.Do(req)
		if err != nil {
			return fmt.Errorf("registry mirror PUT probe failed: %w", err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusMethodNotAllowed && resp.StatusCode != http.StatusForbidden {
			return fmt.Errorf("registry mirror PUT unexpectedly returned %d (expected 405/403)", resp.StatusCode)
		}
	}

	return nil
}

func expectProxyDenied(ctx context.Context, client *http.Client, target string, headers map[string]string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("proxy did not return denial response: %w", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusProxyAuthRequired || resp.StatusCode == http.StatusBadGateway {
		return nil
	}
	return fmt.Errorf("expected proxy denial (403/407/502), got HTTP %d", resp.StatusCode)
}
