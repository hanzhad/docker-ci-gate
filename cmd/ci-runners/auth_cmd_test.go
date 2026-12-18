package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/hanzhad/self-hosted-ci-runners/internal/forge"
	forgegithub "github.com/hanzhad/self-hosted-ci-runners/internal/forge/github"
)

type fakeAuthProvider struct {
	name        string
	description string
	methods     []forge.AuthMethodSpec
}

func (f *fakeAuthProvider) Name() string                      { return f.name }
func (f *fakeAuthProvider) Description() string               { return f.description }
func (f *fakeAuthProvider) AuthMethods() []forge.AuthMethodSpec { return f.methods }
func (f *fakeAuthProvider) NewValidator(string) forge.CredentialValidator {
	return nil
}
func (f *fakeAuthProvider) NewClient(forge.ClientConfig) (forge.Client, error) {
	return nil, errors.New("not implemented")
}
func (f *fakeAuthProvider) GitRemoteURL(owner, repo string) string {
	return fmt.Sprintf("https://example.invalid/%s/%s.git", owner, repo)
}
func (f *fakeAuthProvider) AllowedLogDomains() []string { return nil }

type fakeInteractiveProvider struct {
	fakeAuthProvider
	setupCalls int
	setupFn    func(ctx context.Context, in io.Reader, out io.Writer) error
}

func (f *fakeInteractiveProvider) SetupPrompt(ctx context.Context, in io.Reader, out io.Writer) error {
	f.setupCalls++
	if f.setupFn != nil {
		return f.setupFn(ctx, in, out)
	}
	_, err := fmt.Fprintln(out, "interactive setup completed")
	return err
}

func newTestAuthRegistry(t *testing.T) (*forge.Registry, *fakeInteractiveProvider) {
	t.Helper()
	reg := forge.NewRegistry()

	alpha := &fakeAuthProvider{
		name:        "alpha",
		description: "Alpha Forge Provider",
		methods: []forge.AuthMethodSpec{
			{
				Name:          "legacy-key",
				Description:   "Legacy API key",
				EnvVar:        "ALPHA_LEGACY_KEY",
				SetupHint:     "Generate a legacy key in Alpha settings.",
				UnlockCommand: "ci-runners unlock --owner <OWNER> --stdin",
			},
			{
				Name:          "scoped-token",
				Description:   "Scoped runner token",
				EnvVar:        "ALPHA_TOKEN",
				Required:      true,
				Recommended:   true,
				SetupHint:     "Create a scoped runner token in Alpha.",
				UnlockCommand: "ci-runners unlock --owner <OWNER> --stdin",
			},
		},
	}
	beta := &fakeInteractiveProvider{
		fakeAuthProvider: fakeAuthProvider{
			name:        "beta",
			description: "Beta Forge Provider",
			methods: []forge.AuthMethodSpec{
				{
					Name:        "wizard",
					Description: "Interactive Beta App wizard",
					Recommended: true,
					Interactive: true,
					SetupHint:   "Run interactive setup wizard for Beta.",
				},
				{
					Name:          "token",
					Description:   "Static Beta token",
					EnvVar:        "BETA_TOKEN",
					Interactive:   false,
					SetupHint:     "Paste a Beta token via stdin.",
					UnlockCommand: "ci-runners unlock --owner <OWNER> --stdin",
				},
			},
		},
	}

	if err := reg.Register(alpha); err != nil {
		t.Fatalf("register alpha: %v", err)
	}
	if err := reg.Register(beta); err != nil {
		t.Fatalf("register beta: %v", err)
	}
	return reg, beta
}

func TestCLIAuthProvidersHumanAndJSON(t *testing.T) {
	reg, _ := newTestAuthRegistry(t)
	deps := defaultCLIDeps()
	deps.forgeRegistry = reg

	t.Run("human output lists all registered providers and metadata", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := runCLI([]string{"auth", "providers"}, strings.NewReader(""), &stdout, &stderr, deps)
		if code != 0 {
			t.Fatalf("exit code = %d, stderr = %s", code, stderr.String())
		}
		out := stdout.String()
		for _, want := range []string{
			"alpha",
			"Alpha Forge Provider",
			"scoped-token",
			"recommended",
			"Create a scoped runner token in Alpha.",
			"beta",
			"Beta Forge Provider",
			"wizard",
			"interactive",
			"ci-runners unlock --owner <OWNER> --stdin",
		} {
			if !strings.Contains(out, want) {
				t.Fatalf("stdout missing %q:\n%s", want, out)
			}
		}
	})

	t.Run("json output reflects registered providers dynamically", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := runCLI([]string{"auth", "providers", "--json"}, strings.NewReader(""), &stdout, &stderr, deps)
		if code != 0 {
			t.Fatalf("exit code = %d, stderr = %s", code, stderr.String())
		}

		var got []struct {
			Name             string `json:"name"`
			Description      string `json:"description"`
			InteractiveSetup bool   `json:"interactive_setup"`
			AuthMethods      []struct {
				Name          string `json:"name"`
				Description   string `json:"description"`
				EnvVar        string `json:"env_var"`
				Required      bool   `json:"required"`
				Recommended   bool   `json:"recommended"`
				Interactive   bool   `json:"interactive"`
				SetupHint     string `json:"setup_hint"`
				UnlockCommand string `json:"unlock_command"`
			} `json:"auth_methods"`
		}
		if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
			t.Fatalf("unmarshal json: %v\nraw:\n%s", err, stdout.String())
		}
		if len(got) != 2 {
			t.Fatalf("len(providers) = %d, want 2", len(got))
		}
		if got[0].Name != "alpha" || got[0].InteractiveSetup {
			t.Fatalf("got[0] = %+v, want alpha with interactive_setup=false", got[0])
		}
		if got[1].Name != "beta" || !got[1].InteractiveSetup {
			t.Fatalf("got[1] = %+v, want beta with interactive_setup=true", got[1])
		}
		if len(got[1].AuthMethods) != 2 || !got[1].AuthMethods[0].Interactive || got[1].AuthMethods[1].Interactive {
			t.Fatalf("beta auth_methods = %+v, want wizard interactive=true and token interactive=false", got[1].AuthMethods)
		}
	})
}

func TestCLIAuthSetupInteractiveAndGuided(t *testing.T) {
	t.Run("invokes InteractiveSetup for interactive method", func(t *testing.T) {
		reg, beta := newTestAuthRegistry(t)
		beta.setupFn = func(_ context.Context, in io.Reader, out io.Writer) error {
			data, _ := io.ReadAll(in)
			_, err := fmt.Fprintf(out, "wizard-ok:%s\n", strings.TrimSpace(string(data)))
			return err
		}
		deps := defaultCLIDeps()
		deps.forgeRegistry = reg

		var stdout, stderr bytes.Buffer
		code := runCLI([]string{"auth", "setup", "--provider", "beta", "--method", "wizard"}, strings.NewReader("yes\n"), &stdout, &stderr, deps)
		if code != 0 {
			t.Fatalf("exit code = %d, stderr = %s", code, stderr.String())
		}
		if beta.setupCalls != 1 {
			t.Fatalf("setupCalls = %d, want 1", beta.setupCalls)
		}
		if !strings.Contains(stdout.String(), "wizard-ok:yes") {
			t.Fatalf("stdout = %q, want wizard-ok:yes", stdout.String())
		}
	})

	t.Run("prints guided instructions for non-interactive method on interactive provider", func(t *testing.T) {
		reg, beta := newTestAuthRegistry(t)
		deps := defaultCLIDeps()
		deps.forgeRegistry = reg

		var stdout, stderr bytes.Buffer
		code := runCLI([]string{"auth", "setup", "--provider", "beta", "--method", "token"}, strings.NewReader(""), &stdout, &stderr, deps)
		if code != 0 {
			t.Fatalf("exit code = %d, stderr = %s", code, stderr.String())
		}
		if beta.setupCalls != 0 {
			t.Fatalf("setupCalls = %d, want 0 for non-interactive method", beta.setupCalls)
		}
		out := stdout.String()
		if !strings.Contains(out, "Paste a Beta token via stdin.") || !strings.Contains(out, "ci-runners unlock --owner <OWNER> --stdin") {
			t.Fatalf("stdout missing guided instructions:\n%s", out)
		}
	})

	t.Run("defaults to registry default provider and recommended method", func(t *testing.T) {
		reg, _ := newTestAuthRegistry(t)
		deps := defaultCLIDeps()
		deps.forgeRegistry = reg

		var stdout, stderr bytes.Buffer
		code := runCLI([]string{"auth", "setup"}, strings.NewReader(""), &stdout, &stderr, deps)
		if code != 0 {
			t.Fatalf("exit code = %d, stderr = %s", code, stderr.String())
		}
		out := stdout.String()
		if !strings.Contains(out, "alpha") || !strings.Contains(out, "scoped-token") || !strings.Contains(out, "Create a scoped runner token in Alpha.") {
			t.Fatalf("stdout missing default provider/recommended method:\n%s", out)
		}
	})

	t.Run("returns clear errors for unknown provider or method", func(t *testing.T) {
		reg, _ := newTestAuthRegistry(t)
		deps := defaultCLIDeps()
		deps.forgeRegistry = reg

		var stdout, stderr bytes.Buffer
		code := runCLI([]string{"auth", "setup", "--provider", "unknown-forge"}, strings.NewReader(""), &stdout, &stderr, deps)
		if code == 0 {
			t.Fatal("expected non-zero exit for unknown provider")
		}
		if !strings.Contains(stderr.String(), "unknown-forge") {
			t.Fatalf("stderr = %q, want mention of unknown-forge", stderr.String())
		}

		stdout.Reset()
		stderr.Reset()
		code = runCLI([]string{"auth", "setup", "--provider", "alpha", "--method", "no-such-method"}, strings.NewReader(""), &stdout, &stderr, deps)
		if code == 0 {
			t.Fatal("expected non-zero exit for unknown method")
		}
		if !strings.Contains(stderr.String(), "no-such-method") {
			t.Fatalf("stderr = %q, want mention of no-such-method", stderr.String())
		}
	})

	t.Run("propagates InteractiveSetup error", func(t *testing.T) {
		reg, beta := newTestAuthRegistry(t)
		beta.setupFn = func(context.Context, io.Reader, io.Writer) error {
			return errors.New("prompt aborted")
		}
		deps := defaultCLIDeps()
		deps.forgeRegistry = reg

		var stdout, stderr bytes.Buffer
		code := runCLI([]string{"auth", "setup", "--provider", "beta", "--method", "wizard"}, strings.NewReader(""), &stdout, &stderr, deps)
		if code == 0 {
			t.Fatal("expected non-zero exit when SetupPrompt fails")
		}
		if !strings.Contains(stderr.String(), "prompt aborted") {
			t.Fatalf("stderr = %q, want prompt aborted", stderr.String())
		}
	})

	t.Run("rejects missing or unknown auth subcommand", func(t *testing.T) {
		reg, _ := newTestAuthRegistry(t)
		deps := defaultCLIDeps()
		deps.forgeRegistry = reg

		var stdout, stderr bytes.Buffer
		if code := runCLI([]string{"auth"}, strings.NewReader(""), &stdout, &stderr, deps); code == 0 {
			t.Fatal("expected non-zero exit for bare auth command")
		}
		stdout.Reset()
		stderr.Reset()
		if code := runCLI([]string{"auth", "bogus"}, strings.NewReader(""), &stdout, &stderr, deps); code == 0 {
			t.Fatal("expected non-zero exit for unknown auth subcommand")
		}
	})
}

func TestCLIAuthSetupGitHubProviderDispatch(t *testing.T) {
	reg := forge.NewRegistry()
	if err := reg.Register(forgegithub.NewProvider()); err != nil {
		t.Fatalf("register github provider: %v", err)
	}
	deps := defaultCLIDeps()
	deps.forgeRegistry = reg

	t.Run("auth providers reports github app interactive and pat non-interactive", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := runCLI([]string{"auth", "providers", "--json"}, strings.NewReader(""), &stdout, &stderr, deps)
		if code != 0 {
			t.Fatalf("exit code = %d, stderr = %s", code, stderr.String())
		}
		var got []struct {
			Name             string `json:"name"`
			InteractiveSetup bool   `json:"interactive_setup"`
			AuthMethods      []struct {
				Name        string `json:"name"`
				Interactive bool   `json:"interactive"`
			} `json:"auth_methods"`
		}
		if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
			t.Fatalf("unmarshal json: %v", err)
		}
		if len(got) != 1 || got[0].Name != "github" || !got[0].InteractiveSetup {
			t.Fatalf("providers = %+v, want github with interactive_setup=true", got)
		}
		seen := make(map[string]bool)
		for _, m := range got[0].AuthMethods {
			seen[m.Name] = m.Interactive
		}
		if !seen["app"] || seen["pat"] {
			t.Fatalf("github auth_methods interactive flags = %+v, want app=true pat=false", seen)
		}
	})

	t.Run("auth setup --provider github --method pat prints guided PAT instructions", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := runCLI([]string{"auth", "setup", "--provider", "github", "--method", "pat"}, strings.NewReader(""), &stdout, &stderr, deps)
		if code != 0 {
			t.Fatalf("exit code = %d, stderr = %s", code, stderr.String())
		}
		if !strings.Contains(stdout.String(), "GITHUB_TOKEN") {
			t.Fatalf("stdout missing guided PAT instructions:\n%s", stdout.String())
		}
	})

	t.Run("auth setup --provider github --method app dispatches to GitHub Manifest Flow", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := runCLI(
			[]string{"auth", "setup", "--provider", "github", "--method", "app"},
			strings.NewReader("my-app\nprivate\n\n0.0.0.0:8080\n"),
			&stdout,
			&stderr,
			deps,
		)
		if code == 0 {
			t.Fatal("expected non-zero exit for non-loopback listen address")
		}
		if !strings.Contains(stdout.String(), "GitHub App Manifest") {
			t.Fatalf("stdout missing GitHub App Manifest Flow banner:\n%s", stdout.String())
		}
		if !strings.Contains(strings.ToLower(stderr.String()), "loopback") {
			t.Fatalf("stderr = %q, want loopback validation error", stderr.String())
		}
	})
}
