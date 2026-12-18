package github

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hanzhad/self-hosted-ci-runners/internal/auth"
	"github.com/hanzhad/self-hosted-ci-runners/internal/config"
	"github.com/hanzhad/self-hosted-ci-runners/internal/forge"
)

const (
	AuthModeAuto          = "auto"
	AuthModeApp           = "app"
	AuthModePAT           = "pat"
	DefaultAppRefreshSkew = 5 * time.Minute
	minAppRSABits         = 2048
	jwtBackdateSkew       = 60 * time.Second
	jwtLifetime           = 9 * time.Minute
	appHTTPTimeout        = 15 * time.Second
)

var (
	_ auth.TokenProvider        = (*AppTokenProvider)(nil)
	_ forge.CredentialValidator = (*AppValidator)(nil)

	rs256HeaderB64 = base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`))
)

// AppConfig holds GitHub App authentication settings under forge.github in config.yaml.
type AppConfig struct {
	AppID         int64            `yaml:"app_id"`
	Installations map[string]int64 `yaml:"installations,omitempty"`
	AuthMode      string           `yaml:"auth_mode,omitempty"`
}

// EffectiveAuthMode returns the normalized auth_mode, defaulting to AuthModeAuto.
func (c AppConfig) EffectiveAuthMode() string {
	if mode := strings.ToLower(strings.TrimSpace(c.AuthMode)); mode != "" {
		return mode
	}
	return AuthModeAuto
}

// Validate checks AppConfig fields, auth_mode, and explicit installation overrides.
func (c AppConfig) Validate() error {
	var errs []error
	mode := c.EffectiveAuthMode()
	if mode != AuthModeAuto && mode != AuthModeApp && mode != AuthModePAT {
		errs = append(errs, fmt.Errorf("invalid github auth_mode %q: expected auto, app, or pat", c.AuthMode))
	}
	if c.AppID < 0 {
		errs = append(errs, fmt.Errorf("github app_id must be >= 0 (got %d)", c.AppID))
	}
	if mode == AuthModeApp && c.AppID <= 0 {
		errs = append(errs, fmt.Errorf("github app_id must be > 0 when auth_mode is %q", AuthModeApp))
	}
	seen := make(map[string]string, len(c.Installations))
	for owner, id := range c.Installations {
		if norm, err := config.NormalizeOwner(owner); err != nil {
			errs = append(errs, fmt.Errorf("github installations[%q]: %w", owner, err))
		} else if prev, exists := seen[norm]; exists {
			errs = append(errs, fmt.Errorf("github installations[%q] duplicates %q case-insensitively", owner, prev))
		} else {
			seen[norm] = owner
		}
		if id <= 0 {
			errs = append(errs, fmt.Errorf("github installations[%q] must be > 0 (got %d)", owner, id))
		}
	}
	return errors.Join(errs...)
}

// ParseAppPrivateKey parses a PKCS#1 or PKCS#8 PEM-encoded RSA private key.
func ParseAppPrivateKey(pemBytes []byte) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		return nil, errors.New("parse github app private key: no PEM block found")
	}
	var (
		parsed any
		err    error
	)
	switch block.Type {
	case "RSA PRIVATE KEY":
		parsed, err = x509.ParsePKCS1PrivateKey(block.Bytes)
	case "PRIVATE KEY":
		parsed, err = x509.ParsePKCS8PrivateKey(block.Bytes)
	default:
		return nil, fmt.Errorf("parse github app private key: unsupported PEM block type %q", block.Type)
	}
	if err != nil {
		return nil, fmt.Errorf("parse github app private key: %w", err)
	}
	key, ok := parsed.(*rsa.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("parse github app private key: expected RSA key, got %T", parsed)
	}
	if err := key.Validate(); err != nil {
		return nil, fmt.Errorf("validate RSA private key: %w", err)
	}
	if key.N.BitLen() < minAppRSABits {
		return nil, fmt.Errorf("RSA private key length %d bits is below minimum %d bits", key.N.BitLen(), minAppRSABits)
	}
	return key, nil
}

// SignAppJWT signs a short-lived RS256 GitHub App JWT using Go standard library crypto.
func SignAppJWT(appID int64, key *rsa.PrivateKey, now time.Time) (string, error) {
	if appID <= 0 {
		return "", fmt.Errorf("sign github app JWT: appID must be > 0 (got %d)", appID)
	}
	if key == nil {
		return "", errors.New("sign github app JWT: private key must not be nil")
	}
	utcNow := now.UTC()
	payJSON, err := json.Marshal(struct {
		Iat int64  `json:"iat"`
		Exp int64  `json:"exp"`
		Iss string `json:"iss"`
	}{utcNow.Add(-jwtBackdateSkew).Unix(), utcNow.Add(jwtLifetime).Unix(), strconv.FormatInt(appID, 10)})
	if err != nil {
		return "", fmt.Errorf("marshal JWT payload: %w", err)
	}
	signingInput := rs256HeaderB64 + "." + base64.RawURLEncoding.EncodeToString(payJSON)
	digest := sha256.Sum256([]byte(signingInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
	if err != nil {
		return "", fmt.Errorf("sign RS256 JWT: %w", err)
	}
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

// KeyLoader retrieves raw GitHub App PEM private key bytes from RAM-backed storage.
type KeyLoader func() ([]byte, error)

// AppTokenProviderOption configures an AppTokenProvider.
type AppTokenProviderOption func(*AppTokenProvider)

func WithAppBaseURL(rawURL string) AppTokenProviderOption {
	return func(p *AppTokenProvider) { p.rawBaseURL = strings.TrimRight(strings.TrimSpace(rawURL), "/") }
}
func WithAppHTTPClient(hc *http.Client) AppTokenProviderOption {
	return func(p *AppTokenProvider) {
		if hc != nil {
			p.httpClient = cloneClientWithNoRedirect(hc)
		}
	}
}
func WithAppClock(now func() time.Time) AppTokenProviderOption {
	return func(p *AppTokenProvider) {
		if now != nil {
			p.now = now
		}
	}
}
func WithAppInstallations(overrides map[string]int64) AppTokenProviderOption {
	return func(p *AppTokenProvider) { p.rawOverrides = overrides }
}
func WithAppRefreshSkew(d time.Duration) AppTokenProviderOption {
	return func(p *AppTokenProvider) {
		if d >= 0 {
			p.refreshSkew = d
		}
	}
}

type cachedInstallToken struct {
	token          string
	expiresAt      time.Time
	installationID int64
}

// AppTokenProvider mints and caches per-owner GitHub App installation access tokens.
type AppTokenProvider struct {
	appID        int64
	keyLoader    KeyLoader
	rawBaseURL   string
	baseURL      *url.URL
	httpClient   *http.Client
	now          func() time.Time
	refreshSkew  time.Duration
	rawOverrides map[string]int64
	overrides    map[string]int64
	mu           sync.Mutex
	discovered   map[string]int64
	tokens       map[string]cachedInstallToken
}

// NewAppTokenProvider constructs an AppTokenProvider for appID using keyLoader.
func NewAppTokenProvider(appID int64, keyLoader KeyLoader, opts ...AppTokenProviderOption) (*AppTokenProvider, error) {
	if appID <= 0 {
		return nil, fmt.Errorf("github app_id must be > 0 (got %d)", appID)
	}
	if keyLoader == nil {
		return nil, errors.New("github app keyLoader must not be nil")
	}
	p := &AppTokenProvider{
		appID: appID, keyLoader: keyLoader, rawBaseURL: DefaultGitHubAPIURL,
		httpClient: cloneClientWithNoRedirect(&http.Client{Timeout: appHTTPTimeout}),
		now:        time.Now, refreshSkew: DefaultAppRefreshSkew,
		overrides: make(map[string]int64), discovered: make(map[string]int64), tokens: make(map[string]cachedInstallToken),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(p)
		}
	}
	if p.rawBaseURL == "" {
		p.rawBaseURL = DefaultGitHubAPIURL
	}
	parsedBase, err := url.Parse(p.rawBaseURL)
	if err != nil || parsedBase.Scheme == "" || parsedBase.Host == "" {
		return nil, fmt.Errorf("invalid github app base URL %q", p.rawBaseURL)
	}
	p.baseURL = parsedBase
	for owner, id := range p.rawOverrides {
		norm, err := auth.NormalizeOwner(owner)
		if err != nil || id <= 0 {
			return nil, fmt.Errorf("invalid installation override %q=%d", owner, id)
		}
		p.overrides[norm] = id
	}
	return p, nil
}

// Invalidate clears any cached installation token and discovered installation ID for owner.
func (p *AppTokenProvider) Invalidate(owner string) {
	if norm, err := auth.NormalizeOwner(owner); err == nil {
		p.mu.Lock()
		delete(p.tokens, norm)
		delete(p.discovered, norm)
		p.mu.Unlock()
	}
}

// GetToken returns a valid installation access token for owner, minting or refreshing as needed.
func (p *AppTokenProvider) GetToken(owner string) (string, error) {
	normOwner, err := auth.NormalizeOwner(owner)
	if err != nil {
		return "", err
	}
	now := p.now().UTC()
	p.mu.Lock()
	if cached, ok := p.tokens[normOwner]; ok && now.Add(p.refreshSkew).Before(cached.expiresAt) {
		p.mu.Unlock()
		return cached.token, nil
	}
	installID, hasInstall := p.resolveInstallationLocked(normOwner)
	p.mu.Unlock()
	if !hasInstall {
		if err := p.discoverInstallations(context.Background()); err != nil {
			return "", err
		}
		p.mu.Lock()
		installID, hasInstall = p.resolveInstallationLocked(normOwner)
		p.mu.Unlock()
		if !hasInstall {
			return "", fmt.Errorf("%w: no github app installation for owner %q", auth.ErrTokenNotFound, normOwner)
		}
	}
	minted, err := p.mintInstallationToken(context.Background(), normOwner, installID)
	if err != nil {
		return "", err
	}
	p.mu.Lock()
	p.tokens[normOwner] = minted
	p.mu.Unlock()
	return minted.token, nil
}

// ListOwners returns discovered and explicitly configured owners with cached token expiry metadata.
func (p *AppTokenProvider) ListOwners() ([]auth.OwnerTokenMeta, error) {
	if err := p.discoverInstallations(context.Background()); err != nil && len(p.overrides) == 0 {
		return nil, err
	}
	now := p.now().UTC()
	p.mu.Lock()
	defer p.mu.Unlock()
	names := make([]string, 0, len(p.discovered)+len(p.overrides))
	for owner := range p.discovered {
		names = append(names, owner)
	}
	for owner := range p.overrides {
		if _, exists := p.discovered[owner]; !exists {
			names = append(names, owner)
		}
	}
	slices.Sort(names)
	result := make([]auth.OwnerTokenMeta, 0, len(names))
	for _, owner := range names {
		meta := auth.OwnerTokenMeta{Owner: owner}
		if cached, ok := p.tokens[owner]; ok && cached.expiresAt.After(now) {
			exp := cached.expiresAt.UTC().Format(time.RFC3339)
			meta.Expires = &exp
		}
		result = append(result, meta)
	}
	return result, nil
}

func (p *AppTokenProvider) resolveInstallationLocked(normOwner string) (int64, bool) {
	if id, ok := p.overrides[normOwner]; ok {
		return id, true
	}
	id, ok := p.discovered[normOwner]
	return id, ok
}

func (p *AppTokenProvider) signCurrentJWT() (string, error) {
	pemBytes, err := p.keyLoader()
	if err != nil {
		return "", fmt.Errorf("load github app private key: %w", err)
	}
	defer clear(pemBytes)
	key, err := ParseAppPrivateKey(pemBytes)
	if err != nil {
		return "", fmt.Errorf("%w: %v", forge.ErrPermanentAuth, err)
	}
	return SignAppJWT(p.appID, key, p.now())
}

func (p *AppTokenProvider) discoverInstallations(ctx context.Context) error {
	jwtStr, err := p.signCurrentJWT()
	if err != nil {
		return err
	}
	found := make(map[string]int64)
	nextURL := p.rawBaseURL + "/app/installations?per_page=100"
	expectedPath := p.baseURL.Path + "/app/installations"
	for page := 1; nextURL != ""; page++ {
		if page > DefaultMaxPaginationPages {
			return fmt.Errorf("%w: /app/installations exceeded %d pages", forge.ErrPaginationLimit, DefaultMaxPaginationPages)
		}
		var pageItems []struct {
			ID      int64 `json:"id"`
			Account struct {
				Login string `json:"login"`
			} `json:"account"`
		}
		linkHeader, _, err := doAppJSON(ctx, p.httpClient, http.MethodGet, nextURL, jwtStr, "/app/installations", &pageItems)
		if err != nil {
			return err
		}
		for _, item := range pageItems {
			if item.ID > 0 {
				if norm, normErr := auth.NormalizeOwner(item.Account.Login); normErr == nil {
					found[norm] = item.ID
				}
			}
		}
		if nextURL, err = p.nextAppPageURL(linkHeader, expectedPath); err != nil {
			return err
		}
	}
	p.mu.Lock()
	p.discovered = found
	p.mu.Unlock()
	return nil
}

func (p *AppTokenProvider) mintInstallationToken(ctx context.Context, normOwner string, installID int64) (cachedInstallToken, error) {
	jwtStr, err := p.signCurrentJWT()
	if err != nil {
		return cachedInstallToken{}, err
	}
	endpoint := fmt.Sprintf("%s/app/installations/%d/access_tokens", p.rawBaseURL, installID)
	label := fmt.Sprintf("/app/installations/%d/access_tokens", installID)
	var wire struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	if _, status, err := doAppJSON(ctx, p.httpClient, http.MethodPost, endpoint, jwtStr, label, &wire); err != nil {
		if status == http.StatusNotFound {
			p.Invalidate(normOwner)
			return cachedInstallToken{}, fmt.Errorf("%w: installation %d for owner %q revoked", auth.ErrTokenNotFound, installID, normOwner)
		}
		if errors.Is(err, forge.ErrPermanentAuth) && !errors.Is(err, forge.ErrRedirectBlocked) {
			p.Invalidate(normOwner)
		}
		return cachedInstallToken{}, err
	}
	token := strings.TrimSpace(wire.Token)
	if token == "" {
		return cachedInstallToken{}, fmt.Errorf("installation %d access_tokens returned empty token", installID)
	}
	expiresAt := wire.ExpiresAt.UTC()
	if expiresAt.IsZero() {
		expiresAt = p.now().UTC().Add(time.Hour)
	}
	return cachedInstallToken{token: token, expiresAt: expiresAt, installationID: installID}, nil
}

func (p *AppTokenProvider) nextAppPageURL(linkHeader, expectedPath string) (string, error) {
	rawNext := extractNextLink(linkHeader)
	if rawNext == "" {
		return "", nil
	}
	nextURL, err := url.Parse(rawNext)
	if err != nil {
		return "", fmt.Errorf("%w: parse next link: %v", forge.ErrInvalidNextLink, err)
	}
	if nextURL.Scheme != p.baseURL.Scheme || nextURL.Host != p.baseURL.Host || nextURL.User != nil {
		return "", fmt.Errorf("%w: next link origin mismatch", forge.ErrInvalidNextLink)
	}
	if (nextURL.RawPath != "" && nextURL.RawPath != nextURL.Path) || hasPathTraversal(nextURL.Path) || nextURL.Path != expectedPath {
		return "", fmt.Errorf("%w: next link path mismatch (%q vs %q)", forge.ErrInvalidNextLink, nextURL.Path, expectedPath)
	}
	return nextURL.String(), nil
}

// AppValidatorOption configures an AppValidator.
type AppValidatorOption func(*AppValidator)

func WithAppValidatorHTTPClient(hc *http.Client) AppValidatorOption {
	return func(v *AppValidator) {
		if hc != nil {
			v.httpClient = cloneClientWithNoRedirect(hc)
		}
	}
}

// AppValidator validates a GitHub App ID and PEM private key against GET /app.
type AppValidator struct {
	appID      int64
	baseURL    string
	httpClient *http.Client
}

// NewAppValidator creates an AppValidator targeting baseURL (defaults to DefaultGitHubAPIURL).
func NewAppValidator(appID int64, baseURL string, opts ...AppValidatorOption) *AppValidator {
	trimmed := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if trimmed == "" {
		trimmed = DefaultGitHubAPIURL
	}
	v := &AppValidator{appID: appID, baseURL: trimmed, httpClient: cloneClientWithNoRedirect(&http.Client{Timeout: appHTTPTimeout})}
	for _, opt := range opts {
		if opt != nil {
			opt(v)
		}
	}
	return v
}

// Validate signs a JWT using pemKey and verifies it against GitHub GET /app.
func (v *AppValidator) Validate(ctx context.Context, pemKey []byte) (string, string, error) {
	if v.appID <= 0 {
		return "", "", fmt.Errorf("%w: github app_id must be > 0 (got %d)", forge.ErrPermanentAuth, v.appID)
	}
	key, err := ParseAppPrivateKey(pemKey)
	if err != nil {
		return "", "", fmt.Errorf("%w: %v", forge.ErrPermanentAuth, err)
	}
	jwtStr, err := SignAppJWT(v.appID, key, time.Now())
	if err != nil {
		return "", "", fmt.Errorf("sign github app JWT: %w", err)
	}
	var appResp struct {
		Slug string `json:"slug"`
		Name string `json:"name"`
	}
	if _, _, err := doAppJSON(ctx, v.httpClient, http.MethodGet, v.baseURL+"/app", jwtStr, "/app", &appResp); err != nil {
		return "", "", err
	}
	if slug := strings.TrimSpace(appResp.Slug); slug != "" {
		return slug, "", nil
	}
	return strings.TrimSpace(appResp.Name), "", nil
}

func doAppJSON(ctx context.Context, hc *http.Client, method, endpoint, jwtStr, label string, out any) (string, int, error) {
	req, err := http.NewRequestWithContext(ctx, method, endpoint, nil)
	if err != nil {
		return "", 0, fmt.Errorf("build github %s request: %w", label, err)
	}
	req.Header.Set("Authorization", "Bearer "+jwtStr)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "self-hosted-ci-runners")
	resp, err := hc.Do(req)
	if err != nil {
		return "", 0, fmt.Errorf("request github %s: %w", label, err)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxErrorBodyBytes))
		_ = resp.Body.Close()
	}()
	if statusErr := classifyAppAPIStatus(resp, label); statusErr != nil {
		return "", resp.StatusCode, statusErr
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxResponseBodyBytes)).Decode(out); err != nil {
		return "", resp.StatusCode, fmt.Errorf("decode github %s response: %w", label, err)
	}
	return resp.Header.Get("Link"), resp.StatusCode, nil
}

func classifyAppAPIStatus(resp *http.Response, endpoint string) error {
	switch {
	case resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusCreated:
		return nil
	case resp.StatusCode == http.StatusTooManyRequests || (resp.StatusCode == http.StatusForbidden && isValidatorRateLimited(resp.Header)):
		return fmt.Errorf("%w: github %s returned HTTP %d", forge.ErrRateLimited, endpoint, resp.StatusCode)
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return fmt.Errorf("%w: github %s returned HTTP %d", forge.ErrPermanentAuth, endpoint, resp.StatusCode)
	case resp.StatusCode >= 300 && resp.StatusCode < 400:
		return fmt.Errorf("%w: %w: github %s HTTP %d", forge.ErrPermanentAuth, forge.ErrRedirectBlocked, endpoint, resp.StatusCode)
	default:
		return fmt.Errorf("%w: github %s returned HTTP %d", forge.ErrUnexpectedStatus, endpoint, resp.StatusCode)
	}
}
