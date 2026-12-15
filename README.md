# docker-ci-gate

[![CI](https://github.com/hanzhad/docker-ci-gate/actions/workflows/ci.yml/badge.svg)](https://github.com/hanzhad/docker-ci-gate/actions/workflows/ci.yml)
[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)

Single-use GitHub Actions runners inside isolated micro-VMs or Sysbox sandboxes behind a `tmpfs` credential gate.

## Overview

`docker-ci-gate` isolates untrusted pull-request jobs from long-lived GitHub credentials and host services.

- **`ci-gate`:** Runs as an unprivileged Go daemon (`127.0.0.1:47291` and `/run/gate/api.sock`). It stores GitHub PATs only in `tmpfs` RAM (`/run/gate/pat.d`), polls queued jobs outbound, and spawns single-use pods.
- **`ci-runner`:** Boots under `tini` and `ci-pod-init` with lazy inner `dockerd`, read-only tool seed overlays, and one-way `.git` seeds. Each pod runs one job with a single-use JIT token and exits.
- **`ci-egress`:** Filters pod HTTP and HTTPS traffic on port `3128` over per-pod `/29` bridges in `allowlist` mode. It enforces IPv4-only egress and denies private, link-local, CGNAT, and loopback IP ranges.
- **`cidirect0` (optional `direct` mode):** Connects pods directly to public WAN endpoints with public DNS (`1.1.1.1`, `8.8.8.8`) and no `HTTP_PROXY`, while host iptables block local host, LAN, CGNAT, and metadata ranges.
- **`ci-registry`:** Serves a `registry:2` pull-through cache on port `5000` through `ci-egress` to accelerate container pulls inside jobs.

## Architecture

```mermaid
flowchart LR
  GH["GitHub Actions Queue"] <-- "Outbound HTTPS polling" --> Gate["ci-gate (tmpfs PAT + Control API)"]
  Unlock["pin-vault / stdin unlock"] -->|"RAM-only PAT"| Gate
  Gate -->|"Spawn pod + JIT token"| Runner["ci-runner (little / big / mega)"]
  Runner -->|"HTTP/HTTPS :3128"| Egress["ci-egress (IPv4 proxy)"]
  Egress -->|"Registry mirror :5000"| Registry["ci-registry (registry:2)"]
  Egress -->|"Port 80/443 (public IPv4)"| Internet["GitHub & Package Registries"]
```

## Quick Start

1. Run `ci-gate setup` to verify host prerequisites for your OS and runtime profile.
2. Create `~/.config/ci-gate/config.yaml` with `runtime_profile`, `repos`, and `slots`.
3. Export `DOCKER_GID`, `CI_GATE_CONFIG_DIR`, and `CI_GATE_STATE_DIR`.
4. Run `docker compose up -d --build` to start `ci-gate`, `ci-egress`, and `ci-registry`.
5. Pipe your fine-grained PAT into `ci-gate unlock --owner <owner> --stdin`.
6. Run `ci-gate status` and `ci-gate doctor` to verify daemon readiness.

On macOS (`darwin`), `ci-gate unlock --stdin` forwards stdin into the Lima VM via `limactl shell`. On native Linux or VPS hosts using [`pin-vault`](https://github.com/hanzhad/pin-vault), pass `--unwrap` with `PIN_VAULT_WRAP` set.

## Dual Egress Modes (`allowlist` and `direct`)

Configure pod egress globally with `egress_mode` (default `allowlist`) and override per repository with `repo_egress_modes` in `config.yaml`:

```yaml
egress_mode: allowlist
repo_egress_modes:
  acme/e2e-app: direct
```

- **`allowlist` (default):** Routes HTTP/HTTPS through `ci-egress:3128` on isolated per-pod `/29` bridges, runs a local `dnsmasq` NXDOMAIN sinkhole (`127.0.0.1`), and exports `HTTP_PROXY`/`HTTPS_PROXY` plus `CI_GATE_EGRESS_MODE=allowlist`.
- **`direct`:** Attaches pods to `cidirect0`, omits `HTTP_PROXY`/`HTTPS_PROXY`, writes public DNS (`1.1.1.1`, `8.8.8.8`) to `/etc/resolv.conf`, and exports `CI_GATE_EGRESS_MODE=direct`. The daemon fails closed if the `cidirect0` bridge or firewall rules are missing.

See [Architecture (v2)](docs/architecture.md) for the 3-layer `direct` security boundary and [Operations Runbook (v2)](docs/operations.md) for the Troubleshooting & AI Agent Guide.

## Host Runtime Profiles

| Profile | OCI Runtime | Target Hosts | Notes |
| --- | --- | --- | --- |
| `kata-dragonball` | `io.containerd.kata-rs.v2` | WSL2 and Linux with `/dev/kvm` | Default profile; sparse ext4 ephemeral disk per micro-VM |
| `kata-vz` | `io.containerd.kata.v2` | Apple M3/M4 macOS (`darwin`) via Lima `vz` | Nested virtualization with `mounts: []` |
| `sysbox` | `sysbox-runc` | Native Linux/VPS without KVM; Apple M1/M2 via Lima `vz` | Kernel `>= 6.3`, Sysbox `>= 0.7.2`, userns overlays |

## Runner Classes and Label Aliases

Each slot class enforces fixed `--cpus` and `--memory` limits per pod.

| Slot Class | Default Aliases | Default Resources | Scheduling Behavior |
| --- | --- | --- | --- |
| `little` | `local-docker-light` | `2` slots, `4` CPUs, `4096` MiB | Runs lint, typecheck, and unit suites |
| `big` | `local-docker` | `2` slots, `4` CPUs, `8192` MiB | Runs heavy builds and e2e; steals `little` jobs after `steal_after_seconds` |
| `mega` | `local-docker-mega` | `0` slots (`16384` MiB when enabled) | Drains active pods before claiming full machine capacity |

## Control API, Status Schema, and MCP

- **`status.v2.schema.json`:** `GET /v2/status` and `ci-gate status --json` emit a `schema: 2` JSON payload. It reports lock state, slots, pods, queue depth, rate limits, memory floor, and load.
- **`ci-gate mcp`:** Runs a newline-delimited JSON-RPC 2.0 MCP server over stdio exposing `ci_status`, `ci_doctor`, and `ci_job_logs`.
- **`delivery-gate`:** Host PR workflows on `local-docker*` or `little`/`big`/`mega` labels execute on isolated `ci-gate` pods while `delivery-gate` tracks check status.

## Documentation and Tests

- [Architecture (v2)](docs/architecture.md) — `tini` + `ci-pod-init`, runtime profiles, host firewalls, `ci-egress`, `ci-registry`, `.git` mirror seeding, Control API, and `status.v2.schema.json`.
- [Operations Runbook (v2)](docs/operations.md) — WSL2, native Linux Sysbox, and macOS Lima setup, `PIN_VAULT_WRAP` / `--unwrap`, `ci-gate setup --install-firewall`, and `delivery-gate` integration.
- [Security Policy](SECURITY.md) & [Contributing](CONTRIBUTING.md)

```sh
go test -race ./...
go vet ./...
GOOS=darwin go vet ./...
GOOS=windows go vet ./...
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build ./...
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build ./...
CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build ./...
CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build ./...
python3 -m unittest discover -s tests -v
bash tests/test-ci-runner-images-blockers.sh
bash tests/test-ci-runner-cli-status.sh
bash tests/test-ci-runner-gate-scheduler.sh
python3 scripts/scan.py --tree .
python3 scripts/scan.py --history
```

## Local Agentic Engineering Stack

| Repository | Role |
| --- | --- |
| [`agent-dev-slots`](https://github.com/hanzhad/agent-dev-slots) | Isolated, leased dev containers for parallel coding agents |
| [`pin-vault`](https://github.com/hanzhad/pin-vault) | PIN-protected, machine-bound credential vault with `stdin` daemon unlock |
| [`docker-ci-gate`](https://github.com/hanzhad/docker-ci-gate) *(this repo)* | Single-use GitHub Actions runners behind a `tmpfs` credential gate |
| [`pr-auto-review`](https://github.com/hanzhad/pr-auto-review) | Sandboxed continuous PR auto-reviewer across repositories |
| [`delivery-gate`](https://github.com/hanzhad/delivery-gate) | Deterministic PR delivery gate, workspace router, and NDJSON watcher |
| [`ops-console`](https://github.com/hanzhad/ops-console) | Local operations console for slots, CI gate queue, and GitHub API quota |