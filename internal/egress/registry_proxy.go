package egress

import (
	"fmt"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
)

// NewRegistryReadOnlyProxy creates a reverse proxy to the local registry:2 pull-through
// cache that strictly allows GET and HEAD under /v2 and rejects all mutating verbs (405).
func NewRegistryReadOnlyProxy(upstreamURL string) (http.Handler, error) {
	u, err := url.Parse(strings.TrimSpace(upstreamURL))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return nil, fmt.Errorf("invalid registry upstream URL %q", upstreamURL)
	}
	rp := httputil.NewSingleHostReverseProxy(u)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Upstream-Https-Proxy") != "" {
			http.Error(w, "forbidden header", http.StatusForbidden)
			return
		}
		if r.URL.Path != "/v2" && !strings.HasPrefix(r.URL.Path, "/v2/") {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "registry mirror is read-only", http.StatusMethodNotAllowed)
			return
		}
		rp.ServeHTTP(w, r)
	}), nil
}
