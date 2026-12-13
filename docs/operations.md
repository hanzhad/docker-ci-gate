# Operations Runbook (v2)

This runbook covers WSL2 host prerequisites, startup, RAM-only PAT unlock, and verification for `ci-gate` v2.

## 1. One-Time WSL2 Host Prerequisites

### Enable KVM and Systemd

1. Add `nestedVirtualization=true` under `[wsl2]` in `%USERPROFILE%\.wslconfig`.
2. Add `[boot]` and `systemd=true` to `/etc/wsl.conf`.
3. Run `wsl --shutdown` from PowerShell to restart WSL2.
4. Verify `/dev/kvm` exists and is readable and writable by your user.

### Configure Kata Containers 4.4.0 (Dragonball)

1. Install Kata Containers 4.4.0 with the Dragonball hypervisor.
2. Register `io.containerd.kata-rs.v2` in `/etc/docker/daemon.json`:

```json
{
  "runtimes": {
    "kata": {
      "runtimeType": "io.containerd.kata-rs.v2"
    }
  }
}
```

3. Set `default_maxmemory = 0` and `default_maxvcpus = 0` under `[hypervisor.dragonball]` in `/etc/kata-containers/configuration.toml` (and `/etc/kata-containers/configuration-dragonball.toml` if present).
4. Restart Docker:

```sh
sudo systemctl restart docker
```

### Register the Windows Keepalive Logon Task

WSL2 shuts down when no Windows process holds it open. Run this command from PowerShell once:

```powershell
.\windows\install-tasks.ps1
```

### Install the Pod Isolation Firewall Service

> [!WARNING]
> Ensure Docker uses the `iptables` firewall backend, `ufw` and `firewalld` are inactive, and `xt_physdev` is available before you enable the firewall service.

1. Inspect the generated script and systemd unit without root:

```sh
ci-gate setup --print-firewall
```

2. Install `/usr/local/sbin/ci-gate-firewall.sh` (`0755`), write `/etc/systemd/system/ci-gate-firewall.service` (`0644`), and enable the service:

```sh
sudo ci-gate setup --install-firewall
```

3. Run `ci-gate setup` to verify all host prerequisites pass.

## 2. Configuration and Startup

1. Create `~/.config/ci-gate/config.yaml`:

```yaml
host_tag: my-host
repos:
  - acme/demo
slots:
  little:
    count: 2
    cpus: 4
    memory_mib: 4096
  big:
    count: 2
    cpus: 4
    memory_mib: 8192
  mega:
    count: 0
```

2. Export the host Docker socket GID and state directory, then build and start the stack:

```sh
export DOCKER_GID="$(stat -c '%g' /var/run/docker.sock)"
export CI_GATE_CONFIG_DIR="$HOME/.config/ci-gate"
export CI_GATE_STATE_DIR="$HOME/.local/state/ci-gate"
docker compose up -d --build
```

`docker-compose.yml` mounts `/run/gate` as `tmpfs`, exposes the Control API on `127.0.0.1:47291`, and starts `ci-gate`, `ci-egress`, and `ci-registry`.

## 3. Token Permissions and RAM-Only Unlock

Create a fine-grained GitHub PAT per owner or organization with these permissions:

- **Administration:** Read & Write (registers ephemeral self-hosted JIT runners).
- **Actions:** Read & Write (polls queued workflow jobs).
- **Metadata:** Read-only (required by GitHub API).
- **Contents:** Read (optional; enables bare git mirror seeding, skipped cleanly if omitted).

Unlock the gate after startup or reboot so the PAT lives only in RAM-only `tmpfs` (`/run/gate/pat.d`):

```sh
printf '%s\n' "$GITHUB_GATE_PAT" | ci-gate unlock --owner <owner> --stdin
```

For unattended reboot recovery behind a single PIN, pair `ci-gate` with [`pin-vault`](https://github.com/hanzhad/pin-vault). Configure `ci-gate unlock --owner <owner> --stdin` as the `pin-vault` receiver command so tokens never touch disk.

## 4. Verification and Troubleshooting

Run these commands to verify host readiness, daemon health, and scheduling:

- `ci-gate setup`: checks `/dev/kvm`, `/etc/wsl.conf`, Kata 4.4.0 Dragonball config, firewall prerequisites, and the Windows keepalive task.
- `ci-gate doctor`: runs host readiness checks, validates `config.yaml` (with `--config`), and probes Control API `/v2/health`.
- `ci-gate status`: prints lock state, pause state, slot utilization (`little`, `big`, `mega`), active pods, and queue depth.
- `docker compose logs -f ci-gate`: streams daemon polling, scheduling, and pod lifecycle logs.

### Inner `docker compose` Services and `NO_PROXY`

Runner pods route outbound HTTP and HTTPS traffic through `ci-egress` via `HTTP_PROXY` and `HTTPS_PROXY`.

- Non-HTTP TCP services (such as Postgres or Redis) bypass `HTTP_PROXY` automatically.
- HTTP clients inside a job that target bare inner `docker compose` service names (for example `http://api:8080`) route to `ci-egress` unless excluded. Add each bare service hostname to `NO_PROXY` (or unset `HTTP_PROXY` and `HTTPS_PROXY` for that client).
