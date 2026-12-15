package egress

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"
)

// DefaultDenyCIDRs blocks all IANA reserved, RFC1918, CGNAT/Tailscale, link-local,
// 6to4 relay, and all IPv6 ranges (IPv4-only egress).
var DefaultDenyCIDRs = []string{
	"0.0.0.0/8",
	"10.0.0.0/8",
	"100.64.0.0/10",
	"127.0.0.0/8",
	"169.254.0.0/16",
	"172.16.0.0/12",
	"192.0.0.0/24",
	"192.0.2.0/24",
	"192.88.99.0/24",
	"192.168.0.0/16",
	"198.18.0.0/15",
	"198.51.100.0/24",
	"203.0.113.0/24",
	"224.0.0.0/4",
	"240.0.0.0/4",
	"::/0",
}

// Config configures the SSRF-hardened IPv4-only HTTP/HTTPS CONNECT egress proxy.
type Config struct {
	AllowedPorts []int
	ExtraDeny    []string // Additional /32 or CIDR ranges (e.g. host LAN/Tailscale/WAN IPs).
	DialTimeout  time.Duration
	LookupIPv4   func(ctx context.Context, host string) ([]netip.Addr, error)
}

// Proxy is an IPv4-only HTTP/HTTPS egress proxy enforcing port allowlists,
// IP deny ranges (DNS-rebinding safe via resolved IP pinning), and header blocks.
type Proxy struct {
	allowedPorts map[int]bool
	denyPrefixes []netip.Prefix
	dialTimeout  time.Duration
	lookupIPv4   func(ctx context.Context, host string) ([]netip.Addr, error)
	transport    *http.Transport
}

// NewProxy constructs a validated Proxy.
func NewProxy(cfg Config) (*Proxy, error) {
	ports := cfg.AllowedPorts
	if len(ports) == 0 {
		ports = []int{80, 443}
	}
	portSet := make(map[int]bool, len(ports))
	for _, p := range ports {
		if p < 1 || p > 65535 {
			return nil, fmt.Errorf("invalid allowed port %d", p)
		}
		portSet[p] = true
	}

	var prefixes []netip.Prefix
	for _, raw := range append(append([]string(nil), DefaultDenyCIDRs...), cfg.ExtraDeny...) {
		s := strings.TrimSpace(raw)
		if s == "" {
			continue
		}
		if !strings.Contains(s, "/") {
			addr, err := netip.ParseAddr(s)
			if err != nil {
				return nil, fmt.Errorf("invalid deny IP %q: %w", s, err)
			}
			u := addr.Unmap()
			bits := 32
			if u.Is6() {
				bits = 128
			}
			prefixes = append(prefixes, netip.PrefixFrom(u, bits))
			continue
		}
		pfx, err := netip.ParsePrefix(s)
		if err != nil {
			return nil, fmt.Errorf("invalid deny CIDR %q: %w", s, err)
		}
		prefixes = append(prefixes, pfx)
	}

	timeout := cfg.DialTimeout
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	lookup := cfg.LookupIPv4
	if lookup == nil {
		lookup = func(ctx context.Context, host string) ([]netip.Addr, error) {
			return net.DefaultResolver.LookupNetIP(ctx, "ip4", host)
		}
	}

	p := &Proxy{
		allowedPorts: portSet,
		denyPrefixes: prefixes,
		dialTimeout:  timeout,
		lookupIPv4:   lookup,
	}
	p.transport = &http.Transport{
		DialContext:           p.SafeDialContext,
		ForceAttemptHTTP2:     false,
		MaxIdleConns:          64,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
	return p, nil
}

// IsIPDenied reports whether addr falls inside any configured deny CIDR (or is IPv6).
func (p *Proxy) IsIPDenied(addr netip.Addr) bool {
	if !addr.IsValid() {
		return true
	}
	a := addr.Unmap()
	if !a.Is4() {
		return true
	}
	for _, pfx := range p.denyPrefixes {
		if pfx.Contains(a) {
			return true
		}
	}
	return false
}

// errPolicyBlocked marks requests denied by port allowlist or IP deny policy.
var errPolicyBlocked = errors.New("egress policy blocked")

// CheckPort verifies that port is a valid integer in the allowlist.
func (p *Proxy) CheckPort(portStr string) (int, error) {
	port, err := strconv.Atoi(strings.TrimSpace(portStr))
	if err != nil || port < 1 || port > 65535 {
		return 0, fmt.Errorf("invalid port %q", portStr)
	}
	if !p.allowedPorts[port] {
		return 0, fmt.Errorf("%w: port %d is not allowed", errPolicyBlocked, port)
	}
	return port, nil
}

// SafeDialContext resolves host to IPv4, validates port and EVERY resolved IP
// against deny ranges, and dials the validated IPv4 literal directly via tcp4.
func (p *Proxy) SafeDialContext(ctx context.Context, _, addr string) (net.Conn, error) {
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, fmt.Errorf("invalid target address %q: %w", addr, err)
	}
	port, err := p.CheckPort(portStr)
	if err != nil {
		return nil, err
	}

	var candidates []netip.Addr
	if ip, err := netip.ParseAddr(host); err == nil {
		candidates = []netip.Addr{ip}
	} else {
		resolved, err := p.lookupIPv4(ctx, host)
		if err != nil {
			return nil, fmt.Errorf("resolve %q: %w", host, err)
		}
		if len(resolved) == 0 {
			return nil, fmt.Errorf("no IPv4 addresses resolved for %q", host)
		}
		candidates = resolved
	}

	// Fail closed if ANY resolved IP is in a denied range (prevents DNS rebinding / mixed records).
	for _, ip := range candidates {
		if p.IsIPDenied(ip) {
			return nil, fmt.Errorf("%w: target IP %s is denied by egress policy", errPolicyBlocked, ip.String())
		}
	}

	d := net.Dialer{Timeout: p.dialTimeout}
	var lastErr error
	for _, ip := range candidates {
		target := net.JoinHostPort(ip.Unmap().String(), strconv.Itoa(port))
		conn, err := d.DialContext(ctx, "tcp4", target)
		if err == nil {
			return conn, nil
		}
		lastErr = err
	}
	if lastErr == nil {
		lastErr = errors.New("no dialable IPv4 target")
	}
	return nil, lastErr
}

// ServeHTTP handles both HTTPS CONNECT tunnels and plain HTTP proxy requests.
func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("X-Upstream-Https-Proxy") != "" {
		http.Error(w, "X-Upstream-Https-Proxy is forbidden", http.StatusForbidden)
		return
	}
	if r.Method == http.MethodConnect {
		p.handleConnect(w, r)
		return
	}
	p.handleHTTP(w, r)
}

func writeAllowlistForbidden(w http.ResponseWriter, host string) {
	w.Header().Set("X-CI-Egress-Block", "allowlist")
	http.Error(
		w,
		fmt.Sprintf("blocked by ci-egress allowlist (host=%s); add host to allowlist or switch repo to egress_mode: direct in config.yaml", host),
		http.StatusForbidden,
	)
}

func (p *Proxy) handleConnect(w http.ResponseWriter, r *http.Request) {
	host, portStr, err := net.SplitHostPort(r.Host)
	if err != nil || host == "" {
		http.Error(w, "CONNECT requires host:port", http.StatusBadRequest)
		return
	}
	if _, err := p.CheckPort(portStr); err != nil {
		if errors.Is(err, errPolicyBlocked) {
			writeAllowlistForbidden(w, host)
		} else {
			http.Error(w, err.Error(), http.StatusBadRequest)
		}
		return
	}

	upstream, err := p.SafeDialContext(r.Context(), "tcp4", net.JoinHostPort(host, portStr))
	if err != nil {
		if errors.Is(err, errPolicyBlocked) {
			writeAllowlistForbidden(w, host)
		} else {
			http.Error(w, err.Error(), http.StatusBadGateway)
		}
		return
	}

	hj, ok := w.(http.Hijacker)
	if !ok {
		_ = upstream.Close()
		http.Error(w, "hijacking not supported", http.StatusInternalServerError)
		return
	}
	clientConn, buf, err := hj.Hijack()
	if err != nil {
		_ = upstream.Close()
		return
	}
	defer clientConn.Close()
	defer upstream.Close()

	if _, err := io.WriteString(clientConn, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		return
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		if buf.Reader.Buffered() > 0 {
			_, _ = io.CopyN(upstream, buf, int64(buf.Reader.Buffered()))
		}
		_, _ = io.Copy(upstream, clientConn)
		if tc, ok := upstream.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
	}()
	go func() {
		defer wg.Done()
		_, _ = io.Copy(clientConn, upstream)
		if tc, ok := clientConn.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
	}()
	wg.Wait()
}

func (p *Proxy) handleHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL == nil || (r.URL.Scheme != "http" && r.URL.Scheme != "https") || r.URL.Host == "" {
		http.Error(w, "absolute http/https URL required", http.StatusBadRequest)
		return
	}
	portStr := r.URL.Port()
	if portStr == "" {
		if r.URL.Scheme == "https" {
			portStr = "443"
		} else {
			portStr = "80"
		}
	}
	if _, err := p.CheckPort(portStr); err != nil {
		if errors.Is(err, errPolicyBlocked) {
			writeAllowlistForbidden(w, r.URL.Hostname())
		} else {
			http.Error(w, err.Error(), http.StatusBadRequest)
		}
		return
	}

	outReq := r.Clone(r.Context())
	outReq.RequestURI = ""
	stripHopByHop(outReq.Header)

	resp, err := p.transport.RoundTrip(outReq)
	if err != nil {
		if errors.Is(err, errPolicyBlocked) {
			writeAllowlistForbidden(w, r.URL.Hostname())
		} else {
			http.Error(w, err.Error(), http.StatusBadGateway)
		}
		return
	}
	defer resp.Body.Close()

	stripHopByHop(resp.Header)
	for k, vals := range resp.Header {
		for _, v := range vals {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

func stripHopByHop(h http.Header) {
	for _, k := range []string{
		"Connection",
		"Proxy-Connection",
		"Keep-Alive",
		"Proxy-Authenticate",
		"Proxy-Authorization",
		"Te",
		"Trailer",
		"Transfer-Encoding",
		"Upgrade",
	} {
		h.Del(k)
	}
}
