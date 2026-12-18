package forge

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
)

var (
	// ErrInvalidProvider indicates a nil provider or one with an empty name.
	ErrInvalidProvider = errors.New("invalid forge provider")
	// ErrDuplicateProvider indicates a provider name is already registered.
	ErrDuplicateProvider = errors.New("duplicate forge provider")
	// ErrProviderNotFound indicates no provider is registered under the requested name.
	ErrProviderNotFound = errors.New("forge provider not found")
	// ErrNoProviders indicates the registry contains no registered providers.
	ErrNoProviders = errors.New("no forge providers registered")
	// ErrPermanentAuth indicates credential validation failed permanently (for example, HTTP 401 or 403).
	ErrPermanentAuth = errors.New("permanent credential validation error")
)

// TokenSource retrieves an API token for a forge owner or organization.
type TokenSource interface {
	GetToken(owner string) (string, error)
}

// AuthMethodSpec describes an authentication mechanism supported by a forge provider.
type AuthMethodSpec struct {
	Name          string `json:"name"`
	Description   string `json:"description"`
	EnvVar        string `json:"env_var,omitempty"`
	Required      bool   `json:"required,omitempty"`
	Recommended   bool   `json:"recommended,omitempty"`
	Interactive   bool   `json:"interactive,omitempty"`
	SetupHint     string `json:"setup_hint,omitempty"`
	UnlockCommand string `json:"unlock_command,omitempty"`
}

// CredentialValidator verifies a raw credential against a forge API and returns
// the authenticated account login and optional RFC3339 expiry timestamp.
type CredentialValidator interface {
	Validate(ctx context.Context, token []byte) (login string, expiry string, err error)
}

// ClientConfig holds provider-agnostic configuration for constructing a Client.
type ClientConfig struct {
	Tokens     TokenSource
	BaseURL    string
	HTTPClient *http.Client
}

// InteractiveSetup is an optional interface that a Provider may implement
// to guide users through interactive credential or provider configuration.
type InteractiveSetup interface {
	SetupPrompt(ctx context.Context, in io.Reader, out io.Writer) error
}

// Provider defines the contract for a pluggable forge adapter.
type Provider interface {
	Name() string
	Description() string
	AuthMethods() []AuthMethodSpec
	NewValidator(baseURL string) CredentialValidator
	NewClient(cfg ClientConfig) (Client, error)
	GitRemoteURL(owner, repo string) string
	AllowedLogDomains() []string
}

// Registry stores and resolves named forge providers.
type Registry struct {
	mu          sync.RWMutex
	providers   map[string]Provider
	defaultName string
}

// NewRegistry creates an empty forge provider Registry.
func NewRegistry() *Registry {
	return &Registry{
		providers: make(map[string]Provider),
	}
}

// Register adds p to the registry under its normalized lowercase name.
func (r *Registry) Register(p Provider) error {
	if p == nil {
		return fmt.Errorf("%w: nil provider", ErrInvalidProvider)
	}
	key := normalizeProviderName(p.Name())
	if key == "" {
		return fmt.Errorf("%w: empty provider name", ErrInvalidProvider)
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.providers == nil {
		r.providers = make(map[string]Provider)
	}
	if _, exists := r.providers[key]; exists {
		return fmt.Errorf("%w: %q", ErrDuplicateProvider, key)
	}
	r.providers[key] = p
	if r.defaultName == "" {
		r.defaultName = key
	}
	return nil
}

// Get returns the provider registered under name (case-insensitive).
func (r *Registry) Get(name string) (Provider, error) {
	key := normalizeProviderName(name)

	r.mu.RLock()
	defer r.mu.RUnlock()
	p, ok := r.providers[key]
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrProviderNotFound, strings.TrimSpace(name))
	}
	return p, nil
}

// List returns all registered providers sorted alphabetically by name.
func (r *Registry) List() []Provider {
	r.mu.RLock()
	defer r.mu.RUnlock()

	names := r.sortedNamesLocked()
	out := make([]Provider, 0, len(names))
	for _, name := range names {
		out = append(out, r.providers[name])
	}
	return out
}

// Names returns all registered provider names sorted alphabetically.
func (r *Registry) Names() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.sortedNamesLocked()
}

// Default returns the first registered provider, or ErrNoProviders when empty.
func (r *Registry) Default() (Provider, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.defaultName == "" {
		return nil, ErrNoProviders
	}
	p, ok := r.providers[r.defaultName]
	if !ok {
		return nil, ErrNoProviders
	}
	return p, nil
}

func (r *Registry) sortedNamesLocked() []string {
	names := make([]string, 0, len(r.providers))
	for name := range r.providers {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func normalizeProviderName(name string) string {
	return strings.ToLower(strings.TrimSpace(name))
}
