# Operations Runbook (v2)

This runbook covers host prerequisites, configuration, RAM-only PAT unlock, verification, and `delivery-gate` integration for `ci-gate` v2.

## 1. Host Prerequisites by Runtime Profile

Select one runtime profile for your host:

- `kata-dragonball`: WSL2 or Linux with `/dev/kvm` and Kata Containers `4.4.0`.
- `sysbox`: Native Linux or VPS without KVM (`kernel >= 6.3`, `Sysbox >= 0.7.2`), or Apple M1/M2 via Lima.
- `kata-vz`: Apple M3/M4 macOS (`darwin`) via Lima `vz`.

### WSL2 + Kata 4.4.0 (`kata-dragonball`)

1. Add `nestedVirtualization=true` under `[wsl2]` in `%USERPROFILE%\.wslconfig`.
2. Add `[boot]` and `systemd=true` to `/etc/wsl.conf`.
3. Run `wsl --shutdown` from PowerShell to restart WSL2.
4. Verify `/dev/kvm` exists and is readable and writable by your user.
5. Install Kata Containers `4.4.0` with the Dragonball hypervisor and register `io.containerd.kata-rs.v2` in `/etc/docker/daemon.json`:

```json
{
  "runtimes": {
    "kata": {
      "runtimeType": "io.containerd.kata-rs.v2"
    }
  }
}
```

6. Set `default_maxmemory = 0` and `default_maxvcpus = 0` under `[hypervisor.dragonball]` in `/etc/kata-containers/configuration.toml` (and `/etc/kata-containers/configuration-dragonball.toml` if present).
7. Run `sudo systemctl restart docker`.
8. Register the Windows keepalive logon task once from PowerShell:

```powershell
.\windows\install-tasks.ps1
```

### Native Linux and VPS Without KVM (`sysbox`)

1. Verify your Linux kernel is `6.3` or newer (`uname -r`).
2. Install Sysbox `0.7.2` or newer (`sysbox-runc --version`) and register `sysbox-runc` in `/etc/docker/daemon.json`:

```json
{
  "firewall-backend": "iptables",
  "runtimes": {
    "sysbox-runc": {
      "path": "/usr/bin/sysbox-runc"
    }
  }
}
```

3. Verify the Docker `data-root` uses `ext4`, `btrfs`, `zfs`, or `xfs` formatted with `ftype=1`.
4. Run `sudo systemctl restart docker`.
5. Run `ci-gate setup --profile sysbox` after installing the firewall service below.

`ci-gate setup --profile sysbox` skips `/dev/kvm`, `wsl_systemd`, and `windows_keepalive_task` checks outside WSL2.

### Install the Pod Isolation Firewall Service (Linux and WSL2)

> [!WARNING]
> Verify Docker uses the `iptables` firewall backend, `ufw` and `firewalld` are inactive, and `xt_physdev` is loaded before enabling the firewall service.

1. Inspect the generated firewall script and systemd unit without root:

```sh
ci-gate setup --print-firewall
```

2. Install `/usr/local/sbin/ci-gate-firewall.sh` (`0755`), write `/etc/systemd/system/ci-gate-firewall.service` (`0644`), and enable the service:

```sh
sudo ci-gate setup --install-firewall
```

3. Run `ci-gate setup` (or `ci-gate setup --profile sysbox`) to confirm all host checks pass.

### macOS Apple Silicon via Lima (`kata-vz` and `sysbox`)

> [!WARNING]
> Keep `mounts: []` empty in the Lima configuration. Never mount macOS host directories into the runner VM.

1. Install Lima (`limactl`) on your Apple Silicon (`arm64`) Mac.
2. Create the VM using the template for your chip:
   - **Apple M3/M4 (`kata-vz`):** `limactl start --name=ci-gate lima/ci-gate-kata-vz.yaml` (`vmType: "vz"`, `nestedVirtualization: true`, `io.containerd.kata.v2`).
   - **Apple M1/M2 (`sysbox`):** `limactl start --name=ci-gate lima/ci-gate-sysbox.yaml` (`vmType: "vz"`, `nestedVirtualization: false`, `sysbox-runc >= 0.7.2`).
3. Both templates forward guest `127.0.0.1:47291` to host `127.0.0.1:47291` and install `/usr/local/bin/ci-gate` inside the guest.
4. Export `CI_GATE_LIMA_INSTANCE` if your instance name differs from `ci-gate`.
5. Run `ci-gate setup` on macOS to verify `lima_cli`, `macos_chip_profile`, `lima_instance`, `lima_no_mounts`, and `lima_guest_runtime`.

## 2. Configuration and Startup

1. Create `~/.config/ci-gate/config.yaml` (or inside your Lima guest for macOS):

```yaml
host_tag: my-host
runtime_profile: kata-dragonball
egress_mode: allowlist
repo_egress_modes:
  acme/e2e-app: direct
repos:
  - acme/demo
  - acme/e2e-app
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

Set `runtime_profile` to `kata-dragonball`, `kata-vz`, or `sysbox`. When omitted, `config.yaml` defaults to `kata-dragonball`, while `ci-gate setup` and `ci-gate doctor` auto-select `kata-vz` or `sysbox` by chip on macOS.

Set `egress_mode` to `allowlist` (default) or `direct`. Use `repo_egress_modes` to override the mode for specific `owner/repo` entries. Before enabling `direct` mode, run `sudo ci-gate setup --install-firewall` and `docker compose up -d` so `cidirect0` and its IPv4/IPv6 firewall rules exist.

2. Export the Docker socket GID and state directory, then start the stack:

```sh
export DOCKER_GID="$(stat -c '%g' /var/run/docker.sock)"
export CI_GATE_CONFIG_DIR="$HOME/.config/ci-gate"
export CI_GATE_STATE_DIR="$HOME/.local/state/ci-gate"
docker compose up -d --build
```

`docker-compose.yml` mounts `/run/gate` as `tmpfs`, binds the Control API on `127.0.0.1:47291`, and starts `ci-gate`, `ci-egress`, and `ci-registry`. Set `CI_REGISTRY_CACHE_CAP_GB` to override the pull-through cache size limit.

## 3. Token Permissions and RAM-Only Unlock

Create a fine-grained GitHub PAT per owner or organization with these permissions:

- **Administration:** Read & Write (registers single-use JIT runners).
- **Actions:** Read & Write (polls queued workflow jobs).
- **Metadata:** Read-only (required by GitHub API).
- **Contents:** Read (optional; enables bare git mirror seeding).

### Direct `stdin` Unlock

Unlock the gate after startup or reboot so the PAT stays only in `tmpfs` RAM (`/run/gate/pat.d`):

```sh
printf '%s\n' "$GITHUB_GATE_PAT" | ci-gate unlock --owner <owner> --stdin
```

On macOS (`darwin`), `ci-gate unlock --stdin` forwards stdin via `limactl shell <instance> -- ci-gate unlock --stdin`. It omits the token from arguments and environment variables.

### Wrapped Unlock with `pin-vault` and `PIN_VAULT_WRAP`

For unattended reboot recovery behind a PIN, pair `ci-gate` with [`pin-vault`](https://github.com/hanzhad/pin-vault).

- **Plaintext pipe:** Configure `pin-vault` to pipe the unwrapped PAT to `ci-gate unlock --owner <owner> --stdin`.
- **Wrapped blob (`--unwrap`):** Export `PIN_VAULT_WRAP=/path/to/pin-vault` or pass `--wrap-cmd <path>`. Pipe up to `64` KiB of wrapped data into `ci-gate unlock --owner <owner> --stdin --unwrap`. `ci-gate` runs `<wrap-cmd> unwrap` directly without a shell and scrubs buffers immediately.

> [!WARNING]
> Never combine `--unwrap` or `--wrap-cmd` with `--wait-worker`. Keep wrapped payloads off disk and terminal logs.

## 4. Verification and Troubleshooting

Run these commands to verify readiness, control reachability, and active pods:

- `ci-gate setup [--profile <profile>] [--config <path>]`: validates host prerequisites (`--profile` overrides `runtime_profile`).
- `ci-gate doctor [--profile <profile>] [--config <path>]`: checks host readiness, validates `config.yaml`, and probes Control API `/v2/health`.
- `ci-gate status [--json]`: prints lock state, pause state, `little`/`big`/`mega` slot usage, active pods, queue items, and rate limits (`status.v2.schema.json`).
- `ci-gate pause` / `ci-gate resume`: pauses or resumes new pod launches without killing active jobs.
- `docker compose logs -f ci-gate`: streams polling, scheduling, and pod lifecycle logs.

### Troubleshooting & AI Agent Guide

Every runner job exports `CI_GATE_EGRESS_MODE` (`allowlist` or `direct`) and prints a startup diagnostic banner to stderr. Use this table to diagnose egress failures:

| Symptom | Cause | Resolution |
| --- | --- | --- |
| `ssh-keyscan` or SSH port `22` fails with `NXDOMAIN` or connection error | Pod runs in `allowlist` mode: local `dnsmasq` returns `NXDOMAIN` and `ci-egress` allows only ports `80` and `443`. | Use HTTPS (`git` over `443`), or switch the repository to `direct` under `repo_egress_modes` in `config.yaml`. |
| Playwright or Chromium E2E tests time out on mocked domains | Chromium inherits `HTTP_PROXY`/`HTTPS_PROXY` in `allowlist` mode and routes mocked requests to `ci-egress` instead of local route handlers. | Add mocked hosts to `NO_PROXY`, unset proxy vars in the browser launch config, or switch the repository to `egress_mode: direct`. |
| HTTP `403 Forbidden` with header `X-CI-Egress-Block: allowlist` and body `blocked by ci-egress allowlist (host=<host>)` | `ci-egress` rejected a disallowed port or denied IP range in `allowlist` mode. | Allow the required host/port policy if supported, or switch the repository to `egress_mode: direct` in `config.yaml`. |
| Daemon refuses to spawn a `direct` pod with a `cidirect0` error | Fail-closed check detected missing `cidirect0` Docker network or missing IPv4/IPv6 `CI-GATE-INPUT`/`DOCKER-USER` firewall rules. | Run `docker compose up -d` to create `cidirect0`, run `sudo ci-gate setup --install-firewall`, and verify with `ci-gate doctor`. |

### Inner `docker compose` Services and `NO_PROXY`

In `allowlist` mode, runner pods route outbound HTTP and HTTPS requests through `ci-egress` using `HTTP_PROXY` and `HTTPS_PROXY`.

- Non-HTTP TCP services (such as Postgres or Redis) bypass `HTTP_PROXY` automatically.
- HTTP clients inside a job that target inner `docker compose` service names (for example `http://api:8080`) route to `ci-egress` unless excluded. Add each bare service hostname to `NO_PROXY` or unset `HTTP_PROXY` and `HTTPS_PROXY` for that client.

## 5. Integrating with `delivery-gate`

`docker-ci-gate` serves repository workflows targeted by [`delivery-gate`](https://github.com/hanzhad/delivery-gate) without exposing forge write tokens inside runner containers.

- **Runner routing:** Target self-hosted jobs at `little`, `big`, `mega`, or legacy `local-docker-light`, `local-docker`, and `local-docker-mega` labels.
- **Live queue inspection:** Run `delivery-gate <PR> --watch` on the host. Use `ci-gate status --json` (`status.v2.schema.json`) or `ci-gate mcp` (`ci_status`, `ci_doctor`, `ci_job_logs`) to inspect queue pressure.
- **Security boundary:** `delivery-gate` coordinates pull request gates on the host, while `ci-gate` schedules untrusted workflow steps inside single-use sandboxes.