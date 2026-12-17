# Native VM Runtime Profiles Architecture

This document defines the architecture for native VM runner profiles (`tart`, `qemu`, and `hyperv`) for `hanzhad/self-hosted-ci-runners#57`. It covers the VM lifecycle, the Apple `2`-VM concurrency limit, networking, security boundaries, failure recovery, and scheduler integration.

## 1. Overview & Profile Matrix

`ci-runners` supports three native VM profiles alongside three container sandbox profiles. Select the active profile via `runtime_profile` in `config.yaml` or `--profile` in CLI commands.

| Profile | Type | Host OS | Guest OS | Hypervisor / OCI Runtime | `Config.NodeLabels()` OS |
| --- | --- | --- | --- | --- | --- |
| `RuntimeTart` (`tart`) | VM | macOS (`arm64`) | macOS | Apple Virtualization.framework via `tart` | `macOS` |
| `RuntimeQEMU` (`qemu`) | VM | Linux | Windows | QEMU/KVM via `qemu-system-*` | `Windows` |
| `RuntimeHyperV` (`hyperv`) | VM | Windows | Windows | Windows Hyper-V via PowerShell | `Windows` |
| `RuntimeKataDragonball` (`kata-dragonball`) | Container | Linux | Linux | `io.containerd.kata-rs.v2` | `Linux` |
| `RuntimeKataVZ` (`kata-vz`) | Container | macOS (Lima) | Linux | `io.containerd.kata.v2` | `Linux` |
| `RuntimeSysbox` (`sysbox`) | Container | Linux / Lima | Linux | `sysbox-runc` | `Linux` |

Container profiles preserve all existing OCI defaults, `DockerClient` wiring, and host cache behavior. `RuntimeProfile.IsVM()` returns `true` only for `RuntimeTart`, `RuntimeQEMU`, and `RuntimeHyperV`. `RuntimeProfile.OCIRuntime()` returns an empty string for all VM profiles.

## 2. Ephemeral VM Lifecycle

`VMPodClient` implements the `DockerClient` interface and delegates pod operations to `vm.Manager`. `vm.Manager` tracks active metadata JSON files under `<work_dir>/state/<name>.json` and drives `TartDriver`, `QEMUDriver`, or `HyperVDriver`.

> [!WARNING]
> Do not wait for job completion inside `Driver.CreateAndStart`. `Daemon.RunOnce` holds `tickMu` across `RunPod` calls, so blocking blocks the scheduler loop.

Execute each ephemeral VM run in six stages:

1. **Validate `Spec` and base image:** Reject empty `Name`, `Repo`, `JITConfig`, or `BaseImage` before touching hypervisor state. Validate `vm.base_image` syntax while permitting OCI references that contain `/` or `:`, and reject `..` path traversal.
2. **Reserve capacity and persist metadata:** For `RuntimeTart`, acquire a slot in `tartLimiter` after reconciling active host VMs. Write `<work_dir>/state/<name>.json` with file mode `0600` and omit `JITConfig` from the JSON payload.
3. **Create ephemeral storage:** Clone `vm.base_image` with `tart clone`, or create an overlay (`qemu-img` or `New-VHD -Differencing`). Keep the base image read-only across all runs.
4. **Apply compute resources and boot:** Configure `CPUs` and `MemoryMiB` for the resolved slot class (`little`, `big`, or `mega`). Start the VM headless when `vm.headless` is `nil` or `true`, and wait within a bounded boot timeout.
5. **Inject `JITCONFIG` and launch detached `Runner.Listener`:** Deliver `JITCONFIG` over `stdin` or a `0600` QGA Unix socket. Start `Runner.Listener` detached inside the guest so `CreateAndStart` returns immediately to `Daemon.RunOnce`.
6. **Trigger guest shutdown:** Run `sudo shutdown -h now` (macOS) or `shutdown /s /t 0` (Windows) on `Runner.Listener` exit. Next, `Daemon.RunOnce` calls `CleanupExitedPods` (`vm.Manager.CleanupExited`) and `StopPod` (`vm.Manager.Stop`) on `DockerClient` to delete the VM.

Automatic guest shutdown moves finished VMs out of `Running` state immediately after job completion. Without automatic shutdown, the daemon would wait for `boot_grace_seconds` plus `cold_quiet_ticks * poll_interval_seconds`.

## 3. Apple 2-VM Concurrency Limit (`tart`)

Apple Virtualization.framework SLA permits at most `2` concurrent macOS VMs on one Apple Silicon host. Exceeding this limit fails VM startup at the OS hypervisor layer.

`ci-runners` enforces `MaxTartConcurrentVMs = 2` at both the scheduler and `vm.Manager` layers:

- **Full host inventory count:** `TartDriver.List` runs `tart list --format json` and returns every VM on the host. It sets `Managed: true` for tracked `ci-runners` VMs and `Managed: false` for external VMs.
- **Tracked-only mutations:** `vm.Manager` counts both tracked and external running `tart` VMs against `MaxTartConcurrentVMs`. `vm.Manager` never stops, deletes, or modifies external VMs (`Managed: false`).
- **Startup reconciliation:** `tartLimiter` reconciles its active count from `Driver.List` on startup, on `List`, and before each `Start`.
- **`PlanTick` drain priority:** When `RuntimeProfile` equals `RuntimeTart`, `PlanTick` enforces `MaxTartConcurrentVMs` as the effective spawn ceiling. `PlanTick` evaluates `SlotMega` drain entry (`activeCount > 0`) before applying the `2`-VM spawn cap so `mega` jobs never starve.
- **Fail-closed slot release:** When `tart` active count reaches `2`, `PlanTick` sets waiting reason `slots` and skips the spawn. If `RunPod` still hits `vm.ErrCapacityReached`, `Daemon.RunOnce` calls `planner.ClearIssued(sp.JobID)` and sets `plan.Waiting = "slots"`. Any error during `Start` releases the reserved `tartLimiter` slot inside cleanup.

## 4. Networking & Egress Modes

VM profiles do not attach to Docker `ciegress0`, `cidirect0`, or `cipod-*` bridge networks. When `d.runtimeProfile.IsVM()` is `true`, `Daemon.RunOnce` skips `podNet` bridge allocation and `directEgressCheck`.

| Backend | `allowlist` Mode | `direct` Mode |
| --- | --- | --- |
| `TartDriver` (`tart`) | Inject `HTTP_PROXY`, `HTTPS_PROXY`, `NO_PROXY`, and `CI_RUNNERS_EGRESS_MODE=allowlist` via `tart exec -i` | Export `CI_RUNNERS_EGRESS_MODE=direct` without proxy variables on host VM network |
| `QEMUDriver` (`qemu`) | Attach `-netdev user,id=net0,restrict=on,guestfwd=tcp:10.0.2.250:3128-tcp:<proxy_host>:<proxy_port>` | Attach `-netdev bridge,id=net0,br=<switch_name>` (or `tap`/`user` fallback) under host firewall rules |
| `HyperVDriver` (`hyperv`) | Attach isolated internal NAT switch (`vm.switch_name`) and inject proxy env via PowerShell Direct | Attach configured external or NAT `vm.switch_name` without proxy variables |

In `qemu` `allowlist` mode, `restrict=on` blocks guest access to host loopback (`10.0.2.2`) and direct WAN routes. Only forwarded TCP traffic to the configured `EgressProxy` leaves the QEMU user-mode network stack.

In `hyperv` `allowlist` mode, operators attach an isolated internal NAT switch without a default WAN gateway. PowerShell Direct delivers `HTTP_PROXY` and `HTTPS_PROXY` over VMBus without exposing host filesystems.

## 5. Isolation & Security Boundaries

Each VM job receives dedicated single-use compute and storage boundaries:

- **Single-use ephemeral disks:** Every run uses a fresh clone, qcow2 overlay, or differencing VHDX destroyed after job exit.
- **No host filesystem mounts:** `TartDriver` never passes `--dir` host shares. `QEMUDriver` never passes `-virtfs` or 9p shares. `HyperVDriver` disables `Guest Service Interface` via `Disable-VMIntegrationService`.
- **Daemon skip of host bind volumes:** When `cfg.EffectiveRuntimeProfile().IsVM()` is `true`, `runDaemonCmd` omits `podNetMgr`, `gitSeedMgr`, and `cacheMgr`. When `d.runtimeProfile.IsVM()` is `true`, `Daemon.RunOnce` skips `hostCache` pruning unless configured.
- **RAM-only `JITCONFIG` transport:** Drivers pass `JITCONFIG` only through `StdinRunner` (`tart exec -i` or `powershell.exe -Command -`) or a `0600` QGA Unix socket. Drivers never place `JITCONFIG` in CLI `argv`, `-Command` strings, state files, or error messages.
- **Short private QEMU sockets:** `QEMUDriver` creates a `0700` socket directory and names sockets `<hex8>-qmp.sock` and `<hex8>-qga.sock` (`sun_path <= 104` bytes).
- **RAM-only `PATStore` boundaries:** On Linux (`qemu`), `PATStore` keeps `/run/ci-runners/pat.d` on `tmpfs` and preserves `ci-runners unlock`. On non-Linux hosts (`tart`, `hyperv`), `PATStore` stays fail-closed with `ErrNotTmpfs` so plaintext PATs never touch APFS or NTFS disks. Native non-Linux daemons configure a RAM-backed `TokenProvider` or RAM-disk `WithTmpfsChecker` and override `paths.run_dir` or `control_socket`.

## 6. Failure Modes & Cleanup

> [!WARNING]
> Always execute cleanup with a fresh bounded context so caller context cancellation cannot abort VM removal.

`vm.Manager` enforces deterministic teardown across all error and lifecycle paths:

- **Clone, overlay, or config failure:** Remove partial disk directories and state JSON files synchronously, and release any reserved `tartLimiter` slot.
- **Boot timeout or early exit:** Monitor `Process.Done()` while waiting for `tart ip --wait 30`. Stop the VM, delete the VM, remove `<work_dir>/state/<name>.json`, and release the `tartLimiter` slot if boot fails.
- **`JITCONFIG` or guest exec failure:** Kill or power off the VM, delete its ephemeral disk, and return an error scrubbed of secrets.
- **Context cancellation during `Start`:** Run `driver.Stop(cleanupCtx, name, true)` and `driver.Delete(cleanupCtx, name)` using a non-canceled cleanup context.
- **`cold_quiet` and `max_busy_seconds` reaps:** `Stop` sends graceful shutdown (`tart stop`, QMP `system_powerdown`, or `Stop-VM`) and deletes the VM. `ForceRemove` forces termination (`tart` process kill, QMP `quit` or PID kill, or `Stop-VM -TurnOff`) before calling `Delete`.
- **Idempotent `Delete`:** All three drivers ignore not-found errors during `Delete` so repeated sweeps remain safe.
- **Startup and tick orphan sweeps:** `CleanupExited` lists hypervisor instances and deletes stopped tracked VMs. It also deletes orphaned `<work_dir>` overlays and state files, and reconciles `tartLimiter`.

## 7. `Config.NodeLabels()` & Scheduler Integration

`Config.NodeLabels()` delegates to `nodeLabelsForArch(runtime.GOARCH)` and derives the OS label from `Config.EffectiveRuntimeProfile().TargetOSLabel()`.

| `runtime_profile` | OS Label | Arch Labels (`runtime.GOARCH`) | Reserved OS Labels Blocked in `host_tag` / `label_aliases` |
| --- | --- | --- | --- |
| `tart` | `macOS` | `ARM64` (`arm64`), `X64` (`amd64`) | `macos`, `windows`, `linux` |
| `qemu` | `Windows` | `ARM64` (`arm64`), `X64` (`amd64`) | `macos`, `windows`, `linux` |
| `hyperv` | `Windows` | `ARM64` (`arm64`), `X64` (`amd64`) | `macos`, `windows`, `linux` |
| `kata-dragonball`, `kata-vz`, `sysbox` | `Linux` | `ARM64` (`arm64`), `X64` (`amd64`) | `macos`, `windows`, `linux` |

`IsReservedLabel` rejects `macos` and `windows` alongside `linux`, `self-hosted`, `x64`, `arm64`, slot classes, and GitHub hosted labels.

Because `Config.NodeLabels()` publishes `macOS` or `Windows`, `Planner.PlanTick` and `matchLocalLabels` route VM jobs using existing scheduler rules:

1. `[self-hosted, macOS]` matches only `tart` hosts and defaults to `SlotBig` when `slots.big.count > 0`.
2. `[self-hosted, Windows]` matches only `qemu` or `hyperv` hosts and defaults to `SlotBig` when `slots.big.count > 0`.
3. `[self-hosted, macOS, little|big|mega]` and `[self-hosted, Windows, little|big|mega]` route to the explicit slot class or `label_aliases` target.
4. `host_tag`, `claim_delay_seconds`, `steal_after_seconds`, and `label_aliases` apply identically across VM and container hosts.
5. `[self-hosted, Linux]` never matches `tart`, `qemu`, or `hyperv` hosts because `Config.NodeLabels()` omits `Linux`.

`mergeReloadedConfig` and `startupBoundChanges` treat `Config.VM` as startup-bound alongside `Config.RuntimeProfile`. `Config.Validate()` permits `runtime_profile: tart|qemu|hyperv` without `vm.base_image` at parse time, while `vm.Manager` and `setup` fail closed if `vm.base_image` is empty at runtime.

## 8. Out of Scope Boundaries

This architecture leaves the following repository contracts and documents unchanged:

- Default `self-hosted` to `SlotBig` routing in `internal/scheduler/planner.go` when a job omits explicit slot labels.
- `host_tag` configuration validation and matching rules in `internal/config/config.go` and `internal/scheduler/planner.go`.
- `X64` and `ARM64` architecture mapping (`hostArchLabel`) and matching rules.
- `docs/optimizing-jobs.md` (must remain unmodified).
- `status.v2.schema.json` and `StatusSnapshot` JSON schema fields (`additionalProperties: false`).
