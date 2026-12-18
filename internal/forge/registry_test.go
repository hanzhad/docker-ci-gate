package forge_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/hanzhad/self-hosted-ci-runners/internal/forge"
)

type stubProvider struct {
	name        string
	description string
	authMethods []forge.AuthMethodSpec
	logDomains  []string
}

func (s *stubProvider) Name() string        { return s.name }
func (s *stubProvider) Description() string { return s.description }
func (s *stubProvider) AuthMethods() []forge.AuthMethodSpec {
	return slices.Clone(s.authMethods)
}
func (s *stubProvider) NewValidator(string) forge.CredentialValidator { return nil }
func (s *stubProvider) NewClient(forge.ClientConfig) (forge.Client, error) {
	return nil, errors.New("not implemented")
}
func (s *stubProvider) GitRemoteURL(owner, repo string) string {
	return "https://example.invalid/" + owner + "/" + repo + ".git"
}
func (s *stubProvider) AllowedLogDomains() []string { return slices.Clone(s.logDomains) }

type stubValidator struct{}

func (stubValidator) Validate(context.Context, []byte) (string, string, error) {
	return "octocat", "", nil
}

func TestRegistryRegisterGetListNamesAndDefault(t *testing.T) {
	reg := forge.NewRegistry()

	if _, err := reg.Default(); !errors.Is(err, forge.ErrNoProviders) {
		t.Fatalf("empty Default() error = %v, want %v", err, forge.ErrNoProviders)
	}
	if _, err := reg.Get("github"); !errors.Is(err, forge.ErrProviderNotFound) {
		t.Fatalf("empty Get() error = %v, want %v", err, forge.ErrProviderNotFound)
	}
	if got := reg.List(); len(got) != 0 {
		t.Fatalf("empty List() len = %d, want 0", len(got))
	}
	if got := reg.Names(); len(got) != 0 {
		t.Fatalf("empty Names() len = %d, want 0", len(got))
	}

	pGitHub := &stubProvider{name: "github", description: "GitHub"}
	pGitLab := &stubProvider{name: "gitlab", description: "GitLab"}
	pForgejo := &stubProvider{name: "forgejo", description: "Forgejo"}

	if err := reg.Register(pGitHub); err != nil {
		t.Fatalf("Register(github): %v", err)
	}
	if err := reg.Register(pGitLab); err != nil {
		t.Fatalf("Register(gitlab): %v", err)
	}
	if err := reg.Register(pForgejo); err != nil {
		t.Fatalf("Register(forgejo): %v", err)
	}

	// Default returns the first registered provider.
	def, err := reg.Default()
	if err != nil {
		t.Fatalf("Default(): %v", err)
	}
	if def.Name() != "github" {
		t.Fatalf("Default().Name() = %q, want %q", def.Name(), "github")
	}

	// Get resolves case-insensitively and trims whitespace.
	got, err := reg.Get("  GitLab ")
	if err != nil {
		t.Fatalf("Get(GitLab): %v", err)
	}
	if got.Name() != "gitlab" {
		t.Fatalf("Get(GitLab).Name() = %q, want %q", got.Name(), "gitlab")
	}

	// Names and List are deterministically sorted.
	wantNames := []string{"forgejo", "github", "gitlab"}
	if names := reg.Names(); !slices.Equal(names, wantNames) {
		t.Fatalf("Names() = %v, want %v", names, wantNames)
	}
	list := reg.List()
	if len(list) != len(wantNames) {
		t.Fatalf("List() len = %d, want %d", len(list), len(wantNames))
	}
	for i, p := range list {
		if p.Name() != wantNames[i] {
			t.Fatalf("List()[%d].Name() = %q, want %q", i, p.Name(), wantNames[i])
		}
	}
}

func TestRegistryRejectsInvalidAndDuplicateProviders(t *testing.T) {
	reg := forge.NewRegistry()

	if err := reg.Register(nil); !errors.Is(err, forge.ErrInvalidProvider) {
		t.Fatalf("Register(nil) = %v, want %v", err, forge.ErrInvalidProvider)
	}
	if err := reg.Register(&stubProvider{name: "   "}); !errors.Is(err, forge.ErrInvalidProvider) {
		t.Fatalf("Register(empty name) = %v, want %v", err, forge.ErrInvalidProvider)
	}
	if err := reg.Register(&stubProvider{name: "github"}); err != nil {
		t.Fatalf("Register(github): %v", err)
	}
	if err := reg.Register(&stubProvider{name: "GitHub"}); !errors.Is(err, forge.ErrDuplicateProvider) {
		t.Fatalf("Register(duplicate) = %v, want %v", err, forge.ErrDuplicateProvider)
	}
}

func TestCredentialValidatorInterfaceContract(t *testing.T) {
	var v forge.CredentialValidator = stubValidator{}
	login, expiry, err := v.Validate(context.Background(), []byte("tok"))
	if err != nil {
		t.Fatalf("Validate(): %v", err)
	}
	if login != "octocat" || expiry != "" {
		t.Fatalf("Validate() = (%q, %q), want (%q, %q)", login, expiry, "octocat", "")
	}
}
