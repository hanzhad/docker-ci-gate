# Pure Core Architecture

This document defines the 4-layer Pure Core architecture for `self-hosted-ci-runners`.
It isolates forge-specific protocols, URLs, and credentials from the runner scheduler and daemon.

## 4-Layer Architecture

```mermaid
flowchart TD
    CR["Layer 4: Composition Root (cmd/ci-runners)"]
    PA["Layer 3: Provider Adapters (internal/forge/<provider>)"]
    FC["Layer 2: Forge Contracts & Registry (internal/forge)"]
    CORE["Layer 1: Core (internal/daemon, scheduler, auth, mcp, gitmirror, ...)"]

    CR --> PA
    CR --> FC
    CR --> CORE
    PA --> FC
    CORE --> FC
```

### Layer 1: Core

Core packages implement scheduling, pod orchestration, token storage, git mirroring, control APIs, and MCP tools.
Core packages include `internal/auth`, `internal/cache`, `internal/config`, `internal/control`, `internal/daemon`, `internal/gitmirror`, `internal/mcp`, `internal/network`, `internal/registry`, `internal/scheduler`, `internal/setup`, and `internal/vm`.
Core packages depend only on Go standard packages, shared utility packages, and Layer 2 (`internal/forge`).

### Layer 2: Forge Contracts & Registry (`internal/forge`)

`internal/forge` defines provider-agnostic interfaces, domain models, sentinel errors, and `forge.Registry`.
`internal/forge` must not import any provider adapter or any other `internal/*` package.

### Layer 3: Provider Adapters (`internal/forge/<provider>`)

Each forge lives in its own subpackage under `internal/forge/<provider>` (for example, `internal/forge/github`).
An adapter implements `forge.Provider`, `forge.Client`, and `forge.CredentialValidator`.
All forge-specific API paths, headers, rate-limit parsers, git remote templates, and log domain allowlists reside in this layer.

### Layer 4: Composition Root (`cmd/ci-runners`)

`cmd/ci-runners` registers enabled providers in `forge.NewRegistry()`.
It resolves the active provider, builds `forge.Client` and `forge.CredentialValidator`, and injects them into Core components.

## Prohibited Core Dependencies and Literals

Core packages (`internal/*` outside `internal/forge/<provider>`) must obey these rules:

- Do not import any package under `internal/forge/<provider>`.
- Do not hardcode forge API or web hostnames (such as `api.github.com` or `github.com`).
- Do not hardcode forge log storage domains (such as `.githubusercontent.com` or `.blob.core.windows.net`).
- Do not hardcode forge-specific HTTP headers or authentication endpoints (such as `X-GitHub-Api-Version` or `/user`).
- Inject `forge.Client`, `forge.CredentialValidator`, remote URLs, and log domain allowlists from the Composition Root.

## Provider Contract

Every provider adapter must implement `forge.Provider`:

| Method | Purpose |
| --- | --- |
| `Name() string` | Returns the unique lowercase provider identifier (for example, `github`). |
| `Description() string` | Returns a short human-readable summary of the provider. |
| `AuthMethods() []AuthMethodSpec` | Lists supported credential types, descriptions, and environment hints. |
| `NewValidator(baseURL string) CredentialValidator` | Creates a validator that verifies credentials and returns `(login, expiry, err)`. |
| `NewClient(cfg ClientConfig) (Client, error)` | Builds a `forge.Client` using `cfg.Tokens`, `cfg.BaseURL`, and `cfg.HTTPClient`. |
| `GitRemoteURL(owner, repo string) string` | Formats the HTTPS git clone URL for `owner` and `repo`. |
| `AllowedLogDomains() []string` | Lists trusted host suffixes for job log downloads. |

Providers may also implement the optional `forge.InteractiveSetup` interface (`SetupPrompt(ctx, in, out) error`) for guided CLI onboarding.

### Registry Semantics

`forge.Registry` manages registered providers safely across goroutines:

- `Register(p Provider) error` rejects nil providers, empty names, and duplicate names.
- `Get(name string) (Provider, error)` looks up a provider case-insensitively.
- `List() []Provider` returns all providers sorted by name.
- `Names() []string` returns all provider names sorted alphabetically.
- `Default() (Provider, error)` returns the first registered provider, or `ErrNoProviders` when empty.

## Checklist for Adding a New Forge

1. Create a new package at `internal/forge/<provider>`.
2. Implement `forge.Client` for polling runs, listing jobs, issuing runner configs, and managing runners.
3. Implement `forge.CredentialValidator` with redirect blocking and permanent vs. transient error classification.
4. Implement `forge.Provider` with `NewProvider()`, `AuthMethods()`, `NewValidator()`, `NewClient()`, `GitRemoteURL()`, and `AllowedLogDomains()`.
5. Add unit tests for the adapter, validator, and provider contract in `internal/forge/<provider>/*_test.go`.
6. Register `<provider>.NewProvider()` in `cmd/ci-runners/main.go`.
7. Run `go test -race ./...`, `go vet ./...`, and `python3 scripts/scan.py --tree .`.
