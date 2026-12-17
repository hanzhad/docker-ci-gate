# Architecture (v2)

## Standalone Multi-Host Operation

`self-hosted-ci-runners` runs isolated, single-use GitHub Actions runners across `1` to `10+` independent machines. Supported hosts include WSL2, macOS Apple Silicon via Lima, and native Linux or VPS servers. Each host operates without Kubernetes, cloud lock-in, inbound webhooks, or a central coordinator. Every host polls GitHub outbound over HTTPS using a unique `host_tag` and ephemeral single-use JIT tokens.

## Compose Topology

- **`orchestrator` (`ci-runners`, `images/ci-runners/Dockerfile`, `alpine:3.24`, UID `65532`):** Stores GitHub PATs in `/run/ci-runners/pat.d` (`tmpfs`) and polls queued runs. It schedules slots, serves the Control API, triggers isolated cache prune helpers (`CI_ORCHESTRATOR_IMAGE`), and never runs repository code.
- **`egress` (`ci-egress`, `images/ci-egress/Dockerfile`, `alpine:3.24`, UID `65532`):** Runs an IPv4-only HTTP/HTTPS proxy on `:3128` across per-pod `/29` bridges.
- **`registry` (`registry:2`):** Runs a pull-through mirror for `https://registry-1.docker.io` (`ttl: 168h`) on port `5000` backed by `ci-registry-data`. `ci-egress` forwards `:5000` on each pod bridge to `registry`, and `orchestrator` enforces `CI_REGISTRY_CACHE_CAP_GB`.
- **`ci-runner` (`images/ci-runner/Dockerfile`, `ubuntu:24.04`, UID `1001`):** Executes one queued job with a single-use JIT token. It exits with `AutoRemove=false` so `orchestrator` collects diagnostics before removal.
- **Networks:** `ci-runners-ctrl` connects `orchestrator`, `egress`, and `registry`, while `ciegress0` and `cidirect0` isolate pod egress modes.

## RAM-Only Credentials (`tmpfs` and `pin-vault`)

> [!WARNING]
> Never write GitHub PATs or wrapped payloads to disk or terminal logs.

- `orchestrator` mounts `/run/ci-runners` as `tmpfs` and reads owner PATs only from `/run/ci-runners/pat.d`.
- Run `ci-runners unlock --owner <owner> --stdin` to store an owner PAT in RAM.
- For unattended reboots, pair [`pin-vault`](https://github.com/hanzhad/pin-vault) with `PIN_VAULT_WRAP` and pass `--unwrap` to `ci-runners unlock --stdin`.
- `ci-runners` executes the unwrap command directly without a shell and zeroes buffers immediately.

## Pod Entrypoint (`tini` + `ci-pod-init`)

Each runner pod starts with `ENTRYPOINT ["/usr/bin/tini", "--", "/usr/local/bin/ci-pod-init"]`.

1. Validate `JITCONFIG` and `CI_RUNTIME_PROFILE` (`kata-dragonball`, `kata-vz`, or `sysbox`).
2. Prepare the sparse ephemeral disk, `/mnt/cache` symlinks, and cgroup v2 hierarchy for the active profile.
3. In `allowlist` mode, configure proxy settings in Docker, APT, sudoers, and `/home/runner/.docker/config.json`.
4. In `allowlist` mode, start `dnsmasq` as an NXDOMAIN sinkhole on `127.0.0.1` and update `/etc/resolv.conf`.
5. In `direct` mode, omit proxy settings, skip `dnsmasq`, and write `1.1.1.1` and `8.8.8.8` to `/etc/resolv.conf`.
6. Print the startup diagnostic banner to stderr and export `CI_RUNNERS_EGRESS_MODE=allowlist|direct` to the job environment.
7. Open `LazyDockerProxy` on `/var/run/docker.sock` (`0660`, `root:runner`), starting inner `dockerd` on first socket access.
8. Stage the one-way `.git` seed into `/home/runner/actions-runner/_work/<repo>/<repo>/.git` and run `Runner.Listener` as UID/GID `1001`.

## Host Runtime Profiles

| Profile | OCI Runtime | Pod Preparation | Docker Security Flags |
| --- | --- | --- | --- |
| `kata-dragonball` | `io.containerd.kata-rs.v2` | Runs `PrepareKataFS`, sparse ext4 on `/mnt/ephemeral`, links `/mnt/cache` subdirectories, evacuates cgroups | `--cap-add=ALL`, unconfined seccomp/apparmor, loop cgroup rules, `net.ipv4.ip_forward=1` |
| `kata-vz` | `io.containerd.kata.v2` | Runs `PrepareKataFS` and sparse ext4 inside a Lima `vz` Linux VM on Apple M3/M4 | Same Kata flags inside the Linux guest |
| `sysbox` | `sysbox-runc` | Skips `PrepareKataFS` and loopback, creates `/mnt/ephemeral`, links `/mnt/cache` subdirectories | Omits `--cap-add=ALL`, unconfined seccomp/apparmor, and device cgroup rules |

## Dual Egress Modes and Firewall (`CI-RUNNERS-INPUT` + `DOCKER-USER`)

`orchestrator` configures egress globally via `egress_mode` (default `allowlist`) and per repository via `repo_egress_modes`.

### `allowlist` Mode (Default)

`orchestrator` allocates an isolated `/29` bridge (`cipod-<hex8>`) per pod, attaches `ci-egress`, and exports `CI_RUNNERS_EGRESS_MODE=allowlist`.

- **Proxy filtering (`ci-egress`):** Allows only ports `80` and `443` and resolves targets to IPv4. It rejects IPv6, private, loopback, link-local, CGNAT, and reserved CIDRs, returning `403 Forbidden` with header `X-CI-Egress-Block: allowlist`.
- **DNS exfiltration defense:** `ci-pod-init` runs `dnsmasq` on `127.0.0.1` so pods cannot exfiltrate data over DNS.
- **Host firewall (`ci-runners-firewall.service`):** `CI-RUNNERS-INPUT` drops packets from `cipod-+` and accepts only established replies on `ciegress0`. `DOCKER-USER` uses `xt_physdev` (`--physdev-is-bridged`) so intra-bridge traffic reaches `ci-egress` while cross-bridge forwarding drops.

### `direct` Mode (3-Layer Boundary on `cidirect0`)

`orchestrator` verifies `cidirect0` and active IPv4/IPv6 firewall rules before spawning a pod (fail-closed). It attaches the pod to `cidirect0`, omits proxy variables, and exports `CI_RUNNERS_EGRESS_MODE=direct`. `ci-runners-firewall.service` enforces three isolation layers on `cidirect0`:

1. **Host `LOCAL` block:** `CI-RUNNERS-INPUT` drops new packets from `cidirect0`, and `DOCKER-USER` drops `--dst-type LOCAL` for IPv4 and IPv6.
2. **WAN-only forwarding:** `DOCKER-USER` allows `cidirect0` forwarding only through `DEFAULT_WAN_IF` or `DEFAULT_WAN_IF6` and drops all other interfaces.
3. **Private and metadata drop:** `DOCKER-USER` drops non-routable IPv4 (`10.0.0.0/8`, `172.16.0.0/12`, `192.168.0.0/16`, `100.64.0.0/10`, `169.254.0.0/16`, `127.0.0.0/8`, `224.0.0.0/4`) CIDRs. It also drops IPv6 (`fc00::/7`, `fe80::/10`, `::1/128`, `ff00::/8`) CIDRs.

## Shared Host Cache (`ci-runner-cache`) and One-Way `.git` Mirror

- **Shared cache volume:** Each pod mounts `ci-runner-cache` read-write at `/mnt/cache`. Docker creates the named volume automatically on first pod start.
- **Symlink initialization:** `ci-pod-init` creates `/mnt/cache/xdg` and `/mnt/cache/toolcache` and sets `1001:1001` ownership on those root directories. It links `/home/runner/.cache` to `/mnt/cache/xdg` and `/opt/hostedtoolcache` to `/mnt/cache/toolcache` for `kata-dragonball`, `kata-vz`, and `sysbox`.
- **Standard environment variables:** `ci-pod-init` sets `AGENT_TOOLSDIRECTORY=/opt/hostedtoolcache` and `XDG_CACHE_HOME=/home/runner/.cache` without language-specific cache overrides. All other paths under `/home/runner` (`actions-runner`, `_work`, `.docker`, `.gitconfig`) stay ephemeral per pod.
- **Isolated LRU pruner:** `orchestrator` never mounts `ci-runner-cache` directly. It runs `ci-runners cache-prune-helper` inside an isolated `--rm --network none` container using `CI_ORCHESTRATOR_IMAGE`.
- **Prune triggers and policy:** `orchestrator` triggers pruning asynchronously with single-flight protection on startup, every `10` minutes, and after pod exit. When usage exceeds `cache_max_gb` (default `20`, minimum `1`), the pruner deletes oldest entries by `max(atime, mtime)` down to `<= 80%`.
- **Protection and granularity:** The pruner never deletes files or directories accessed within the last `3600` seconds. It deletes `/mnt/cache/toolcache/<tool>/<version>` and `/mnt/cache/xdg/ms-playwright/<entry>` atomically by directory and prunes other `/mnt/cache/xdg/*` entries per file with stale empty-directory cleanup.
- **Safe reset:** Remove the volume with `docker volume rm ci-runner-cache` when idle. The next runner pod recreates `/mnt/cache/xdg` and `/mnt/cache/toolcache` automatically.
- **One-way `.git` mirror:** `LocalGitSeedManager` maintains bare mirrors under `~/.local/state/ci-runners/mirrors/` using `HardenedGitEnv` (`protocol.file.allow=never`, `http.followRedirects=false`, `core.hooksPath=/dev/null`). `ExportSeed` copies objects and refs into pod scratch storage without hooks or credentials, and pods never write back.

## Scheduler, Guardrails, Control API, and MCP

- **Slot classes:** `orchestrator` assigns jobs to `little`, `big`, and `mega` slots without default aliases.
- **Work stealing and drain mode:** Idle `big` slots claim queued `little` jobs after `steal_after_seconds`. When a `mega` job queues, `orchestrator` halts new launches and drains active pods before starting `mega`.
- **Resource guardrails:** Spawning pauses whenever host `MemAvailable` falls below `memory_floor_mib` or load exceeds `max_load_avg`.
- **Control API:** Serves `/v2/health`, `/v2/healthz`, `/v2/status`, `/v2/pause`, and `/v2/resume` over `/run/ci-runners/api.sock` (`0660`, group `ci-api`). It also listens on `127.0.0.1:47291` with a Bearer token from `api.token` and rejects `Origin` and `Sec-Fetch-*` headers.
- **Status and MCP:** `GET /v2/status` and `ci-runners status --json` match `status.v2.schema.json` (`schema: 2`), including `cache_bytes` and `cache_max_bytes`. `ci-runners mcp` exposes `ci_status`, `ci_doctor`, and `ci_job_logs` over stdio JSON-RPC 2.0.
