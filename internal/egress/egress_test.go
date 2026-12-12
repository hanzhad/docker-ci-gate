package egress

import (
	"context"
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
