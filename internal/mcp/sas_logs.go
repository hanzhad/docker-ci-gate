package mcp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	// DefaultMaxLogBytes caps downloaded job logs to 2 MiB.
	DefaultMaxLogBytes int64 = 2 << 20
	// HardMaxLogBytes is the upper bound accepted from callers (16 MiB).
	HardMaxLogBytes int64 = 16 << 20
)

// ValidateSASLogURL enforces https, default port 443, no userinfo, and a
// non-empty subdomain under one of the injected allowedDomains suffixes.
// Fails closed when allowedDomains is empty.
func ValidateSASLogURL(raw string, allowedDomains []string) (*url.URL, error) {
	if len(allowedDomains) == 0 {
		return nil, errors.New("no allowed log domains configured")
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, errors.New("SAS log URL must not be empty")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return nil, errors.New("invalid SAS log URL")
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return nil, errors.New("SAS log URL must use https")
	}
	if u.User != nil {
		return nil, errors.New("SAS log URL must not contain userinfo")
	}
	if port := u.Port(); port != "" && port != "443" {
		return nil, errors.New("SAS log URL port must be 443")
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if host == "" {
		return nil, errors.New("SAS log URL host must not be empty")
	}
	matched := false
	for _, rawSuffix := range allowedDomains {
		suffix := strings.ToLower(strings.TrimSpace(rawSuffix))
		if suffix == "" || suffix == "." {
			continue
		}
		if !strings.HasPrefix(suffix, ".") {
			suffix = "." + suffix
		}
		if strings.HasSuffix(host, suffix) && len(host) > len(suffix) {
			prefix := strings.TrimSuffix(host, suffix)
			if prefix != "" && !strings.HasSuffix(prefix, ".") && !strings.HasPrefix(prefix, ".") {
				matched = true
				break
			}
		}
	}
	if !matched {
		return nil, errors.New("SAS log URL host is not an allowed log domain")
	}
	return u, nil
}

// ScrubURLError strips any *url.Error URL field so SAS query tokens never leak.
func ScrubURLError(err error) error {
	if err == nil {
		return nil
	}
	var uerr *url.Error
	if errors.As(err, &uerr) {
		return fmt.Errorf("%s [redacted-url]: %w", uerr.Op, uerr.Err)
	}
	return err
}

// FetchJobLogs downloads a forge job log from a pre-signed SAS URL using
// a dedicated unauthenticated http.Client (ErrUseLastResponse, io.LimitReader).
// It fails closed when allowedDomains is empty and never leaks the SAS URL,
// Location headers, or storage error bodies.
func FetchJobLogs(ctx context.Context, sasURL string, maxBytes int64, transport http.RoundTripper, allowedDomains []string) (string, error) {
	u, err := ValidateSASLogURL(sasURL, allowedDomains)
	if err != nil {
		return "", err
	}
	if maxBytes <= 0 {
		maxBytes = DefaultMaxLogBytes
	}
	if maxBytes > HardMaxLogBytes {
		maxBytes = HardMaxLogBytes
	}

	client := &http.Client{
		Timeout:   30 * time.Second,
		Transport: transport,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return "", errors.New("failed to construct SAS log request")
	}

	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("fetch SAS job log: %w", ScrubURLError(err))
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		return "", fmt.Errorf("SAS job log fetch failed with HTTP %d", resp.StatusCode)
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes))
	if err != nil {
		return "", fmt.Errorf("read SAS job log: %w", ScrubURLError(err))
	}
	return string(data), nil
}
