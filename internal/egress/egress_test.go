package egress

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
)

func TestProxyBlocksPrivateIPsDisallowedPortsAndUpstreamHeader(t *testing.T) {
	p, err := NewProxy(Config{
		AllowedPorts: []int{80, 443},
		ExtraDeny:    []string{"203.0.113.55", "198.51.100.10/32"},
		LookupIPv4: func(_ context.Context, host string) ([]netip.Addr, error) {
			switch host {
			case "rebind.example":
				// Mixed public + private IP must fail closed.
				return []netip.Addr{netip.MustParseAddr("1.1.1.1"), netip.MustParseAddr("10.0.0.5")}, nil
			case "tailscale.example":
				return []netip.Addr{netip.MustParseAddr("100.64.0.1")}, nil
			default:
				return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
			}
		},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}

	// X-Upstream-Https-Proxy must be rejected with 403.
	req := httptest.NewRequest(http.MethodGet, "http://example.com/", nil)
	req.Header.Set("X-Upstream-Https-Proxy", "http://127.0.0.1:8080")
	rr := httptest.NewRecorder()
	p.ServeHTTP(rr, req)
	if rr.Code != http.StatusForbidden {
		t.Fatalf("X-Upstream-Https-Proxy got %d, want 403", rr.Code)
	}

	// Disallowed port on CONNECT and plain HTTP must be rejected with 403.
	reqConn := httptest.NewRequest(http.MethodConnect, "http://example.com:22", nil)
	reqConn.Host = "example.com:22"
	rrConn := httptest.NewRecorder()
	p.ServeHTTP(rrConn, reqConn)
	if rrConn.Code != http.StatusForbidden {
		t.Fatalf("CONNECT :22 got %d, want 403", rrConn.Code)
	}

	reqHTTP := httptest.NewRequest(http.MethodGet, "http://example.com:5432/", nil)
	rrHTTP := httptest.NewRecorder()
	p.ServeHTTP(rrHTTP, reqHTTP)
	if rrHTTP.Code != http.StatusForbidden {
		t.Fatalf("HTTP :5432 got %d, want 403", rrHTTP.Code)
	}

	// Private / CGNAT / IPv6 / mixed DNS rebinding must fail in SafeDialContext.
	for _, target := range []string{
		"127.0.0.1:80",
		"10.0.0.1:443",
		"100.64.0.1:443",
		"169.254.169.254:80",
		"192.88.99.1:80",
		"[2001:4860:4860::8888]:443",
		"rebind.example:443",
		"tailscale.example:443",
	} {
		if conn, err := p.SafeDialContext(context.Background(), "tcp4", target); err == nil {
			_ = conn.Close()
			t.Fatalf("SafeDialContext(%q) unexpectedly succeeded", target)
		}
	}

	if !p.IsIPDenied(netip.MustParseAddr("100.100.100.100")) {
		t.Fatalf("100.100.100.100 (Tailscale CGNAT) must be denied")
	}
	if p.IsIPDenied(netip.MustParseAddr("1.1.1.1")) {
		t.Fatalf("public IPv4 1.1.1.1 must be allowed")
	}
}

func TestRegistryReadOnlyProxyAllowsGetHeadAndRejectsPush(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok:" + r.URL.Path))
	}))
	defer upstream.Close()

	h, err := NewRegistryReadOnlyProxy(upstream.URL)
	if err != nil {
		t.Fatalf("NewRegistryReadOnlyProxy: %v", err)
	}

	// GET /v2/ succeeds.
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/v2/", nil))
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "ok:/v2/") {
		t.Fatalf("GET /v2/ failed: code=%d body=%q", rr.Code, rr.Body.String())
	}

	// HEAD /v2/library/alpine/manifests/latest succeeds.
	rrHead := httptest.NewRecorder()
	h.ServeHTTP(rrHead, httptest.NewRequest(http.MethodHead, "/v2/library/alpine/manifests/latest", nil))
	if rrHead.Code != http.StatusOK {
		t.Fatalf("HEAD /v2/... failed: code=%d", rrHead.Code)
	}

	// PUT / POST / DELETE (docker push) rejected with 405.
	for _, method := range []string{http.MethodPut, http.MethodPost, http.MethodPatch, http.MethodDelete} {
		rrMut := httptest.NewRecorder()
		h.ServeHTTP(rrMut, httptest.NewRequest(method, "/v2/library/alpine/blobs/uploads/", nil))
		if rrMut.Code != http.StatusMethodNotAllowed {
			t.Fatalf("%s /v2/... got %d, want 405", method, rrMut.Code)
		}
	}

	// Non-/v2 path rejected with 404.
	rrOther := httptest.NewRecorder()
	h.ServeHTTP(rrOther, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rrOther.Code != http.StatusNotFound {
		t.Fatalf("GET /metrics got %d, want 404", rrOther.Code)
	}
}

func TestProxyAllowlist403Diagnostics(t *testing.T) {
	p, err := NewProxy(Config{
		AllowedPorts: []int{80, 443},
		LookupIPv4: func(_ context.Context, host string) ([]netip.Addr, error) {
			switch host {
			case "tailscale.example":
				return []netip.Addr{netip.MustParseAddr("100.64.0.1")}, nil
			default:
				return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
			}
		},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}

	cases := []struct {
		name     string
		method   string
		target   string
		host     string
		wantHost string
	}{
		{
			name:     "CONNECT disallowed port 22",
			method:   http.MethodConnect,
			target:   "http://example.com:22",
			host:     "example.com:22",
			wantHost: "example.com",
		},
		{
			name:     "GET disallowed port 5432",
			method:   http.MethodGet,
			target:   "http://blocked.example:5432/",
			wantHost: "blocked.example",
		},
		{
			name:     "CONNECT denied IP",
			method:   http.MethodConnect,
			target:   "http://tailscale.example:443",
			host:     "tailscale.example:443",
			wantHost: "tailscale.example",
		},
		{
			name:     "GET denied IP",
			method:   http.MethodGet,
			target:   "http://tailscale.example/",
			wantHost: "tailscale.example",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, tc.target, nil)
			if tc.host != "" {
				req.Host = tc.host
			}
			rr := httptest.NewRecorder()
			p.ServeHTTP(rr, req)

			if rr.Code != http.StatusForbidden {
				t.Fatalf("status = %d, want 403 (body=%q)", rr.Code, rr.Body.String())
			}
			if got := rr.Header().Get("X-CI-Egress-Block"); got != "allowlist" {
				t.Fatalf("X-CI-Egress-Block = %q, want %q", got, "allowlist")
			}
			wantMsg := "blocked by ci-egress allowlist (host=" + tc.wantHost + "); add host to allowlist or switch repo to egress_mode: direct in config.yaml"
			if !strings.Contains(rr.Body.String(), wantMsg) {
				t.Fatalf("body = %q, want substring %q", rr.Body.String(), wantMsg)
			}
		})
	}
}

func TestProxyTransportErrorsDoNotEmitAllowlistBlock(t *testing.T) {
	p, err := NewProxy(Config{
		AllowedPorts: []int{80, 443},
		LookupIPv4: func(_ context.Context, host string) ([]netip.Addr, error) {
			if host == "nxdomain.example" {
				return nil, errors.New("dns lookup failed")
			}
			return []netip.Addr{netip.MustParseAddr("1.1.1.1")}, nil
		},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}

	cases := []struct {
		name      string
		method    string
		target    string
		host      string
		cancelCtx bool
		wantText  string
	}{
		{
			name:     "CONNECT DNS lookup error",
			method:   http.MethodConnect,
			target:   "http://nxdomain.example:443",
			host:     "nxdomain.example:443",
			wantText: "dns lookup failed",
		},
		{
			name:     "GET DNS lookup error",
			method:   http.MethodGet,
			target:   "http://nxdomain.example/",
			wantText: "dns lookup failed",
		},
		{
			name:      "CONNECT dial failure",
			method:    http.MethodConnect,
			target:    "http://up.example:443",
			host:      "up.example:443",
			cancelCtx: true,
			wantText:  "canceled",
		},
		{
			name:      "GET dial failure",
			method:    http.MethodGet,
			target:    "http://up.example/",
			cancelCtx: true,
			wantText:  "canceled",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			if tc.cancelCtx {
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}
			req := httptest.NewRequest(tc.method, tc.target, nil).WithContext(ctx)
			if tc.host != "" {
				req.Host = tc.host
			}
			rr := httptest.NewRecorder()
			p.ServeHTTP(rr, req)

			if rr.Code != http.StatusBadGateway {
				t.Fatalf("status = %d, want 502 (body=%q)", rr.Code, rr.Body.String())
			}
			if got := rr.Header().Get("X-CI-Egress-Block"); got != "" {
				t.Fatalf("X-CI-Egress-Block = %q, want empty on non-policy error", got)
			}
			if strings.Contains(rr.Body.String(), "blocked by ci-egress allowlist") {
				t.Fatalf("body = %q, must not emit allowlist block message on transport/DNS error", rr.Body.String())
			}
			if !strings.Contains(rr.Body.String(), tc.wantText) {
				t.Fatalf("body = %q, want substring %q", rr.Body.String(), tc.wantText)
			}
		})
	}
}
