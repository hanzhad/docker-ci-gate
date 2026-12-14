# Architecture (v2)

## Four-Service Runtime Topology

- **`ci-gate`** (`images/ci-gate/Dockerfile`, `alpine:3.24`, UID `65532`): Stores GitHub PATs in `/run/gate` (`tmpfs`) and polls queued runs. It schedules slots, serves the Control API, and never runs repository code.
- **`ci-runner`** (`images/ci-runner/Dockerfile`, `ubuntu:24.04`, UID `1001`): Runs one queued job with a single-use JIT token. It exits with `AutoRemove=false` so the daemon collects diagnostics first.
- **`ci-egress`** (`images/ci-egress/Dockerfile`, `alpine:3.24`, UID `65532`): Runs an IPv4-only HTTP/HTTPS proxy on `:3128` across per-pod `/29` bridge networks.
- **`ci-registry`** (`registry:2`): Runs an internal pull-through container registry cache for `https://registry-1.docker.io` (`ttl: 168h`), exposed to pods at `:5000` through `ci-egress`.

## Pod Entrypoint (`tini` + `ci-pod-init`)

Each runner pod starts with `ENTRYPOINT ["/usr/bin/tini", "--", "/usr/local/bin/ci-pod-init"]`.

1. `ci-pod-init` validates `JITCONFIG` and `CI_RUNTIME_PROFILE` (`kata-dragonball`, `kata-vz`, or `sysbox`).
2. It prepares the ephemeral disk, read-only seed overlays, and cgroup v2 hierarchy according to the active runtime profile.
3. It writes `/etc/docker/daemon.json`, `/etc/apt/apt.conf.d/99proxy`, `/etc/sudoers.d/ci-proxy`, and `/home/runner/.docker/config.json`.
4. It starts a local `dnsmasq` NXDOMAIN resolver on `127.0.0.1` and rewrites `/etc/resolv.conf` so pods resolve external hosts only through `ci-egress`.
5. It opens `LazyDockerProxy` on `/var/run/docker.sock` (`0660`, `root:runner`), starting inner `dockerd` on `/run/docker-internal/docker.sock` on first socket access.
6. It copies the one-way `.git` seed (when present) into `/home/runner/actions-runner/_work/<repo>/<repo>/.git` and runs `Runner.Listener` as UID/GID `1001`.

## Runtime Profiles

| Profile | OCI Runtime | Pod Prep Behavior | Docker Security Flags |
| --- | --- | --- | --- |
| `kata-dragonball` | `io.containerd.kata-rs.v2` | Runs `PrepareKataFS`, sparse ext4 on `/mnt/ephemeral`, strict overlayfs on `/mnt/seed`, strict cgroup evacuation | `--cap-add=ALL`, `seccomp=unconfined`, `apparmor=unconfined`, loop and device-mapper cgroup rules, `net.ipv4.ip_forward=1` |
| `kata-vz` | `io.containerd.kata.v2` | Same Kata prep inside a Lima `vz` Linux VM on Apple M3/M4 | Same Kata flags inside the Linux guest |
| `sysbox` | `sysbox-runc` | Skips `PrepareKataFS` and ext4 loopback, creates `/mnt/ephemeral`, retries overlayfs with `userxattr` or falls back to `cp -a`, tolerates read-only `cgroup.subtree_control` in root cgroup namespace | Omits `--cap-add=ALL`, seccomp/apparmor unconfined, and `--device-cgroup-rule`; keeps `--sysctl net.ipv4.ip_forward=1` |

## Outbound-Only Networking and Firewall (`CI-GATE-INPUT` + `DOCKER-USER`)

The daemon allocates an isolated `/29` Docker bridge (`cipod-<hex8>`) for each pod and attaches `ci-egress` to both `ciegress0` and that bridge.

- **Egress proxy (`ci-egress`):** Allows only ports `80` and `443` and resolves targets to IPv4. It rejects IPv6 (`::/0`), private, loopback, link-local, CGNAT, and reserved CIDRs, and `X-Upstream-Https-Proxy`.
- **Host firewall (`ci-gate-firewall.service`):** Installs `CI-GATE-INPUT` on `INPUT` to drop packets from `cipod-+` and accept only established replies on `ciegress0`. It also installs `DOCKER-USER` on `FORWARD` using `xt_physdev` (`--physdev-is-bridged`) so intra-bridge traffic reaches `ci-egress` while cross-bridge and IPv6 pod forwarding drop.
- **No inbound ports:** Both `ci-gate` and `ci-runner` dial GitHub outward over HTTPS, so no public IP or tunnel is required.

## Read-Only Seed Overlays and One-Way `.git` Mirror

- **Read-only tool seeds:** The `ci-runner-seed` volume mounts read-only at `/mnt/seed:ro`. Inside each pod, `ci-pod-init` overlays tool directories onto `/mnt/ephemeral` so jobs cannot pollute shared seeds.
- **One-way `.git` mirror:** `LocalGitSeedManager` maintains bare mirrors under `$CI_GATE_STATE_DIR/mirrors` under a per-repo write lock using `HardenedGitEnv` (`protocol.file.allow=never`, `http.followRedirects=false`, `core.hooksPath=/dev/null`, `core.fsmonitor=false`). Before starting a pod, `ExportSeed` copies objects and refs under a read lock into `/mnt/pod-scratch` without hooks or credentials. Data never flows back from the pod to the mirror.

## Pull-Through Registry Cache (`ci-registry`)

`ci-registry` runs `registry:2` configured as a pull-through mirror for `https://registry-1.docker.io` with a `168h` TTL. `ci-egress` forwards `:5000` on each pod bridge to `ci-registry`, and `ci-gate` runs `LocalRegistryCacheCapper` periodically to keep cache storage within `CI_REGISTRY_CACHE_CAP_GB`.

## Dual Control API, `_sock-proxy`, and MCP

`internal/control` exposes `/v2/health`, `/v2/healthz`, `/v2/status`, `/v2/pause`, and `/v2/resume` over two transports:

1. **Loopback TCP (`127.0.0.1:47291`):** Requires a Bearer token from `api.token`, validates a loopback `Host` header, and rejects `Origin` and `Sec-Fetch-*` browser headers.
2. **Unix domain socket (`/run/gate/api.sock`):** Uses mode `0660` owned by group `ci-api`. Local clients or `ci-gate _sock-proxy` connect without a Bearer token when file permissions grant access.

`ci-gate mcp` runs a stdio JSON-RPC 2.0 server exposing `ci_status` (`/v2/status`), `ci_doctor` (`/v2/health`), and `ci_job_logs` (fetches pre-signed HTTPS SAS job log URLs).

## Slot Scheduling and `status.v2.schema.json`

`ci-gate` assigns jobs to `little`, `big`, and `mega` slots with explicit `--cpus` and `--memory` bounds and optional `label_aliases` (`local-docker-light`, `local-docker`, `local-docker-mega`).

- **Work stealing:** Idle `big` slots can claim queued `little` jobs once queue wait exceeds `steal_after_seconds`.
- **Drain mode:** When a `mega` job queues, the scheduler halts new launches and drains active pods before starting `mega`.
- **Resource guards:** Spawning pauses whenever host `MemAvailable` falls below `memory_floor_mib` or load exceeds `max_load_avg`.
- **Status contract:** `GET /v2/status` and `ci-gate status --json` emit a `schema: 2` payload matching `status.v2.schema.json`.