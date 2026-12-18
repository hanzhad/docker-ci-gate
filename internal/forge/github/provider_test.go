package github_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/hanzhad/self-hosted-ci-runners/internal/forge"
	"github.com/hanzhad/self-hosted-ci-runners/internal/forge/github"
)

type mapTokenSource map[string]string

func (m mapTokenSource) GetToken(owner string) (string, error) {
	tok, ok := m[owner]
	if !ok {
		return "", errors.New("token not found")
	}
	return tok, nil
}

func TestProviderMetadataAndContracts(t *testing.T) {
	var p forge.Provider = github.NewProvider()
	if _, ok := p.(forge.InteractiveSetup); !ok {
		t.Fatal("github.Provider must implement forge.InteractiveSetup")
	}

	if p.Name() != "github" {
		t.Fatalf("Name() = %q, want %q", p.Name(), "github")
	}
	if p.Description() == "" {
		t.Fatal("Description() must not be empty")
	}

	methods := p.AuthMethods()
	if len(methods) == 0 {
		t.Fatal("AuthMethods() must declare at least one auth method")
	}
	foundPAT := false
	foundApp := false
	for _, m := range methods {
		if m.Name == "pat" {
			foundPAT = true
			if m.Description == "" {
				t.Fatal("pat AuthMethodSpec.Description must not be empty")
			}
			if m.Interactive {
				t.Fatal("pat AuthMethodSpec.Interactive = true, want false")
			}
		}
		if m.Name == "app" {
			foundApp = true
			if !m.Interactive {
				t.Fatal("app AuthMethodSpec.Interactive = false, want true")
			}
		}
	}
	if !foundPAT {
		t.Fatalf("AuthMethods() = %+v, missing pat method", methods)
	}
	if !foundApp {
		t.Fatalf("AuthMethods() = %+v, missing app method", methods)
	}

	gotRemote := p.GitRemoteURL("acme", "widget")
	wantRemote := "https://github.com/acme/widget.git"
	if gotRemote != wantRemote {
		t.Fatalf("GitRemoteURL() = %q, want %q", gotRemote, wantRemote)
	}

	domains := p.AllowedLogDomains()
	if !slices.Contains(domains, ".githubusercontent.com") || !slices.Contains(domains, ".blob.core.windows.net") {
		t.Fatalf("AllowedLogDomains() = %v, want .githubusercontent.com and .blob.core.windows.net", domains)
	}

	// Mutating returned slices must not affect subsequent calls.
	domains[0] = "mutated.invalid"
	if slices.Contains(p.AllowedLogDomains(), "mutated.invalid") {
		t.Fatal("AllowedLogDomains() returned an uncopied slice")
	}
}

func TestProviderNewClient(t *testing.T) {
	p := github.NewProvider()

	if _, err := p.NewClient(forge.ClientConfig{}); err == nil {
		t.Fatal("NewClient with nil Tokens must return error")
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/acme/widget" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"private":true}`))
	}))
	defer srv.Close()

	client, err := p.NewClient(forge.ClientConfig{
		Tokens:     mapTokenSource{"acme": "test-token"},
		BaseURL:    srv.URL,
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewClient(): %v", err)
	}
	if err := client.CheckPrivate(context.Background(), "acme/widget"); err != nil {
		t.Fatalf("CheckPrivate(): %v", err)
	}
}

func TestProviderValidator(t *testing.T) {
	p := github.NewProvider()

	t.Run("valid token returns login and RFC3339 expiry", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/user" {
				http.NotFound(w, r)
				return
			}
			if r.Header.Get("Authorization") != "Bearer valid-tok" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("GitHub-Authentication-Token-Expiration", "2027-01-15 12:30:00 UTC")
			_, _ = w.Write([]byte(`{"login":"octocat"}`))
		}))
		defer srv.Close()

		v := p.NewValidator(srv.URL)
		login, expiry, err := v.Validate(context.Background(), []byte("valid-tok"))
		if err != nil {
			t.Fatalf("Validate(): %v", err)
		}
		if login != "octocat" {
			t.Fatalf("login = %q, want %q", login, "octocat")
		}
		if expiry != "2027-01-15T12:30:00Z" {
			t.Fatalf("expiry = %q, want %q", expiry, "2027-01-15T12:30:00Z")
		}
	})

	t.Run("unauthorized returns ErrPermanentAuth", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
		}))
		defer srv.Close()

		v := p.NewValidator(srv.URL)
		_, _, err := v.Validate(context.Background(), []byte("bad-tok"))
		if !errors.Is(err, forge.ErrPermanentAuth) {
			t.Fatalf("Validate(401) error = %v, want %v", err, forge.ErrPermanentAuth)
		}
	})

	t.Run("rate limited 403 returns ErrRateLimited", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("X-RateLimit-Remaining", "0")
			w.WriteHeader(http.StatusForbidden)
		}))
		defer srv.Close()

		v := p.NewValidator(srv.URL)
		_, _, err := v.Validate(context.Background(), []byte("rate-limited-tok"))
		if !errors.Is(err, forge.ErrRateLimited) {
			t.Fatalf("Validate(403 rate limit) error = %v, want %v", err, forge.ErrRateLimited)
		}
	})

	t.Run("rate limited 429 returns ErrRateLimited", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Retry-After", "60")
			w.WriteHeader(http.StatusTooManyRequests)
		}))
		defer srv.Close()

		v := p.NewValidator(srv.URL)
		_, _, err := v.Validate(context.Background(), []byte("rate-limited-tok"))
		if !errors.Is(err, forge.ErrRateLimited) {
			t.Fatalf("Validate(429) error = %v, want %v", err, forge.ErrRateLimited)
		}
	})

	t.Run("redirect is blocked as permanent error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "https://evil.invalid/user", http.StatusFound)
		}))
		defer srv.Close()

		v := p.NewValidator(srv.URL)
		_, _, err := v.Validate(context.Background(), []byte("redir-tok"))
		if !errors.Is(err, forge.ErrRedirectBlocked) {
			t.Fatalf("Validate(302) error = %v, want %v", err, forge.ErrRedirectBlocked)
		}
	})

	t.Run("empty token returns ErrPermanentAuth", func(t *testing.T) {
		v := p.NewValidator("http://127.0.0.1:1")
		_, _, err := v.Validate(context.Background(), []byte("   "))
		if !errors.Is(err, forge.ErrPermanentAuth) {
			t.Fatalf("Validate(empty) error = %v, want %v", err, forge.ErrPermanentAuth)
		}
	})
}
