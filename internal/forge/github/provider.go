package github

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/hanzhad/self-hosted-ci-runners/internal/auth"
	"github.com/hanzhad/self-hosted-ci-runners/internal/config"
	"github.com/hanzhad/self-hosted-ci-runners/internal/forge"
)

const (
	// ProviderName is the canonical registry name for the GitHub forge adapter.
	ProviderName = "github"
	// DefaultGitHubWebURL is the default GitHub web base URL for git remotes.
	DefaultGitHubWebURL = "https://github.com"
)

var (
	_ forge.Provider            = (*Provider)(nil)
	_ forge.InteractiveSetup    = (*Provider)(nil)
	_ forge.CredentialValidator = (*TokenValidator)(nil)

	defaultLogDomains = []string{
		".blob.core.windows.net",
		".githubusercontent.com",
	}

	defaultAuthMethods = []forge.AuthMethodSpec{
		{
			Name:          "pat",
			Description:   "GitHub Personal Access Token (classic or fine-grained with Administration: Read & Write)",
			EnvVar:        "GITHUB_TOKEN",
			Required:      true,
			Recommended:   true,
			SetupHint:     "Create a fine-grained PAT with Administration (Read & Write) and pipe it to ci-runners unlock on stdin.",
			UnlockCommand: "ci-runners unlock --owner <OWNER> --stdin",
		},
		{
			Name:          "app",
			Description:   "GitHub App private key (PEM) with automatic 1-hour installation access tokens",
			Interactive:   true,
			SetupHint:     "Run ci-runners auth setup --provider github --method app for 1-click setup, or configure forge.github.app_id in config.yaml and pipe the PEM private key to ci-runners unlock --app --stdin.",
			UnlockCommand: "ci-runners unlock --app --stdin",
		},
	}
)

// Provider implements forge.Provider and forge.InteractiveSetup for GitHub Actions.
type Provider struct {
	manifestWebURL     string
	manifestAPIURL     string
	manifestListenAddr string
	manifestHTTPClient *http.Client
	manifestSecrets    *auth.SecretStore
	manifestOnReady    func(startURL string)
}

// NewProvider returns a GitHub forge.Provider.
func NewProvider() *Provider {
	return &Provider{}
}

// SetupPrompt runs the interactive 1-click GitHub App Manifest Flow.
func (p *Provider) SetupPrompt(ctx context.Context, in io.Reader, out io.Writer) error {
	return p.runManifestFlow(ctx, in, out)
}

// Name returns the unique provider identifier.
func (p *Provider) Name() string {
	return ProviderName
}

// Description returns a short human-readable summary of the provider.
func (p *Provider) Description() string {
	return "GitHub Actions self-hosted runner provider"
}

// AuthMethods returns the authentication methods supported by GitHub.
func (p *Provider) AuthMethods() []forge.AuthMethodSpec {
	return slices.Clone(defaultAuthMethods)
}

// NewValidator returns a CredentialValidator that validates PATs against GitHub GET /user.
func (p *Provider) NewValidator(baseURL string) forge.CredentialValidator {
	trimmed := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if trimmed == "" {
		trimmed = DefaultGitHubAPIURL
	}
	return &TokenValidator{
		baseURL: trimmed,
		httpClient: &http.Client{
			Timeout: 15 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}
}

// NewAppValidator returns a CredentialValidator that validates GitHub App PEM keys against GET /app.
func (p *Provider) NewAppValidator(appID int64, baseURL string, opts ...AppValidatorOption) forge.CredentialValidator {
	return NewAppValidator(appID, baseURL, opts...)
}

// NewTokenProvider resolves the active TokenProvider from forge.github config (auto, app, or pat).
func (p *Provider) NewTokenProvider(cfg config.Config, secrets *auth.SecretStore, patFallback auth.TokenProvider, opts ...AppTokenProviderOption) (auth.TokenProvider, error) {
	var appCfg AppConfig
	found, err := cfg.DecodeForgeConfig(ProviderName, &appCfg)
	if err != nil || !found {
		return patFallback, err
	}
	if err := appCfg.Validate(); err != nil {
		return nil, err
	}
	mode := appCfg.EffectiveAuthMode()
	if mode == AuthModePAT || (mode == AuthModeAuto && (appCfg.AppID <= 0 || secrets == nil)) {
		return patFallback, nil
	}
	if secrets == nil {
		return nil, errors.New("github app auth requires non-nil SecretStore")
	}
	loader := func() ([]byte, error) { return secrets.Get(AppSecretNamespace, AppPrivateKeySecret) }
	appProvider, err := NewAppTokenProvider(appCfg.AppID, loader, append([]AppTokenProviderOption{WithAppInstallations(appCfg.Installations)}, opts...)...)
	if err != nil || mode == AuthModeApp || patFallback == nil {
		return appProvider, err
	}
	return auth.NewCompositeTokenProvider(appProvider, patFallback), nil
}

// NewClient constructs a GitHubAdapter from provider-agnostic configuration.
func (p *Provider) NewClient(cfg forge.ClientConfig) (forge.Client, error) {
	if cfg.Tokens == nil {
		return nil, errors.New("github provider requires non-nil Tokens")
	}
	var opts []GitHubOption
	if strings.TrimSpace(cfg.BaseURL) != "" {
		opts = append(opts, WithBaseURL(cfg.BaseURL))
	}
	if cfg.HTTPClient != nil {
		opts = append(opts, WithHTTPClient(cfg.HTTPClient))
	}
	return NewGitHubAdapter(cfg.Tokens, opts...), nil
}

// GitRemoteURL returns the HTTPS git clone URL for owner/repo on GitHub.
func (p *Provider) GitRemoteURL(owner, repo string) string {
	return fmt.Sprintf("%s/%s/%s.git", DefaultGitHubWebURL, strings.TrimSpace(owner), strings.TrimSpace(repo))
}

// AllowedLogDomains returns the trusted host suffixes for GitHub Actions job logs.
func (p *Provider) AllowedLogDomains() []string {
	return slices.Clone(defaultLogDomains)
}

// TokenValidator validates GitHub PATs against GET /user.
type TokenValidator struct {
	baseURL    string
	httpClient *http.Client
}

type githubUserResponse struct {
	Login string `json:"login"`
}

// Validate checks token against GitHub GET /user and returns the login and optional RFC3339 expiry.
func (v *TokenValidator) Validate(ctx context.Context, token []byte) (string, string, error) {
	trimmed := bytes.TrimSpace(token)
	if len(trimmed) == 0 {
		return "", "", fmt.Errorf("%w: token must not be empty", forge.ErrPermanentAuth)
	}
	for _, b := range trimmed {
		if b <= 0x20 || b == 0x7f {
			return "", "", fmt.Errorf("%w: token contains invalid whitespace or control character", forge.ErrPermanentAuth)
		}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, v.baseURL+"/user", nil)
	if err != nil {
		return "", "", fmt.Errorf("build github /user request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+string(trimmed))
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "self-hosted-ci-runners")

	resp, err := v.httpClient.Do(req)
	if err != nil {
		return "", "", fmt.Errorf("request github /user: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusUnauthorized {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxErrorBodyBytes))
		return "", "", fmt.Errorf("%w: github /user returned HTTP %d", forge.ErrPermanentAuth, resp.StatusCode)
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxErrorBodyBytes))
		return "", "", fmt.Errorf("%w: github /user returned HTTP %d", forge.ErrRateLimited, resp.StatusCode)
	}
	if resp.StatusCode == http.StatusForbidden {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxErrorBodyBytes))
		if isValidatorRateLimited(resp.Header) {
			return "", "", fmt.Errorf("%w: github /user returned HTTP 403", forge.ErrRateLimited)
		}
		return "", "", fmt.Errorf("%w: github /user returned HTTP %d", forge.ErrPermanentAuth, resp.StatusCode)
	}
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxErrorBodyBytes))
		return "", "", fmt.Errorf("%w: %w: github /user HTTP %d", forge.ErrPermanentAuth, forge.ErrRedirectBlocked, resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxErrorBodyBytes))
		return "", "", fmt.Errorf("%w: github /user returned HTTP %d", forge.ErrUnexpectedStatus, resp.StatusCode)
	}

	var user githubUserResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1024*1024)).Decode(&user); err != nil {
		return "", "", fmt.Errorf("decode github /user response: %w", err)
	}

	expiry := parseTokenExpiration(resp.Header.Get("GitHub-Authentication-Token-Expiration"))
	return user.Login, expiry, nil
}

func isValidatorRateLimited(h http.Header) bool {
	if strings.TrimSpace(h.Get("Retry-After")) != "" {
		return true
	}
	return strings.TrimSpace(h.Get("X-RateLimit-Remaining")) == "0"
}

func parseTokenExpiration(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	layouts := []string{
		"2006-01-02 15:04:05 -0700",
		"2006-01-02 15:04:05 MST",
		time.RFC3339,
	}
	for _, layout := range layouts {
		if ts, err := time.Parse(layout, raw); err == nil {
			return ts.UTC().Format(time.RFC3339)
		}
	}
	return ""
}
