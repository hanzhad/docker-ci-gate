# Optimizing CI Jobs

This guide explains how `self-hosted-ci-runners` schedules jobs across slot classes and multiple hosts. Use these controls to match job sizes, target specific machines, and prioritize primary hosts.

## 1. Slot Classes and Default `self-hosted` Routing

Each host splits capacity into three slot classes (`little`, `big`, and `mega`). Every slot enforces fixed CPU, memory, and busy timeout limits per pod.

| Slot Class | Default `count` | Default `cpus` | Default `memory_mib` | Default `max_busy_seconds` | Typical Workload |
| --- | --- | --- | --- | --- | --- |
| `little` | `2` | `4` | `4096` | `2700` | Lint, typecheck, and fast unit tests |
| `big` | `2` | `4` | `8192` | `2700` | Builds, test suites, and default jobs |
| `mega` | `0` | `max(numCPU - 2, 1)` | `16384` | `21600` | Full-machine end-to-end and stress suites |

`slots.big.count` must be at least `1`. Both `little` and `mega` can stay at `0` when a host does not need them.

When a job specifies `runs-on: self-hosted` without a slot class, the scheduler routes it to a `big` slot. Every label on the job must still match the host. The scheduler ignores jobs that request `ubuntu-latest`, `macos-latest`, or unknown labels. Bare labels without `self-hosted` or a slot class (such as `[Linux]` or `[vps]`) do not match.

## 2. Work Stealing with `steal_after_seconds`

Idle `big` slots can claim queued `little` jobs to prevent small-queue backlogs. Configure `steal_after_seconds` under `slots.big` in `config.yaml` (default `30` seconds):

```yaml
slots:
  little:
    count: 2
  big:
    count: 2
    steal_after_seconds: 30
```

- **Wait threshold (`slots.little.count > 0`):** A `big` slot steals a queued `little` job once `now - anchor >= steal_after_seconds`. The scheduler computes `anchor` as the earlier of `FirstSeenQueuedAt` and `job.CreatedAt`.
- **Immediate steal (`slots.little.count == 0`):** When `little` slots are disabled and `big` slots are enabled, `big` slots steal `little` jobs immediately. The `steal_after_seconds` wait does not apply.
- **Pod limits:** A stolen job occupies one `big` slot while keeping the CPU, memory, and timeout limits of `slots.little`.

## 3. Full-Machine `mega` Drain Mode

When a `mega` job queues while pods are active, the scheduler enters drain mode. Drain mode stops new pod spawns until all active pods finish.

- **Overdue warning (`mega_drain_warn_seconds`):** Status output sets `draining.overdue` to `true` when drain waits reach `mega_drain_warn_seconds` (default `1800` seconds).
- **Infeasible-memory bypass:** Before draining, the scheduler checks if freeing every active pod yields enough RAM for `slots.mega.memory_mib` above `memory_floor_mib`. If total recoverable RAM stays below that threshold, the scheduler skips drain mode and sets `waiting: "memory"`. Smaller `big` and `little` jobs continue running without a deadlock.
- **Empty-host memory bypass:** On an empty host without enough free RAM for `mega`, the scheduler steps over the `mega` job and schedules smaller jobs.

```yaml
memory_floor_mib: 2048
mega_drain_warn_seconds: 1800
slots:
  mega:
    count: 1
    cpus: 14
    memory_mib: 16384
    max_busy_seconds: 21600
```

## 4. Targeting Hosts with `host_tag`, OS, and Architecture

Every host advertises labels from `Config.NodeLabels()` and matches job labels case-insensitively.

- **Default host labels:** Every host advertises `self-hosted` and `Linux`.
- **Architecture labels:** `amd64` hosts advertise `X64`. `arm64` hosts advertise `ARM64`.
- **Host tag (`host_tag`):** Configure a unique `host_tag` (for example `vps`, `pc`, or `mac`) to target one machine.

`host_tag` must not reuse reserved labels (`self-hosted`, `linux`, `x64`, `arm64`, `little`, `big`, `mega`, `ubuntu-latest`, `macos-latest`, `windows-latest`).

Use label arrays in workflows to target specific machines, slot classes, or OS and architecture combinations:

- `[self-hosted, vps]` — routes only to host `vps` and defaults to a `big` slot.
- `[self-hosted, vps, mega]` — routes only to host `vps` in a `mega` slot.
- `[self-hosted, pc, little]` — routes only to host `pc` in a `little` slot.
- `[self-hosted, little]` or `little` — routes to any host with `little` or `big` slots enabled.
- `[self-hosted, Linux, X64]` — matches case-insensitively on any `amd64` host and defaults to `big`.
- `[self-hosted, linux, arm64]` — matches case-insensitively on any `arm64` host and defaults to `big`.

## 5. Primary and Secondary Host Priority (`claim_delay_seconds`)

Use `claim_delay_seconds` to prefer a primary host while keeping a secondary host as overflow backup. The default value is `0`.

```yaml
# Primary host (claims immediately)
host_tag: pc
claim_delay_seconds: 0
```

```yaml
# Secondary host (waits 45 seconds before claiming)
host_tag: vps
claim_delay_seconds: 45
```

1. Keep `claim_delay_seconds: 0` on your primary host so it claims queued jobs on the first poll.
2. Set a positive `claim_delay_seconds` (for example `45`) on secondary hosts.
3. Verify that secondary hosts wait until `now - anchor >= claim_delay_seconds`, where `anchor` is `min(FirstSeenQueuedAt, job.CreatedAt)`.

While a secondary host waits, `ci-runners status` reports `waiting: "claim_delay"`. Delayed `mega` jobs do not trigger drain mode on the secondary host during the delay window. For stolen `little` jobs, a secondary host waits until both `claim_delay_seconds` and `steal_after_seconds` elapse.

## 6. Custom Names with `label_aliases`

Map custom workflow label names to `little`, `big`, or `mega` under `label_aliases` in `config.yaml`:

```yaml
host_tag: pc
label_aliases:
  fast-check: little
  heavy-build: big
  full-suite: mega
```

- Alias matching is case-insensitive and uses the target slot class rules.
- Reserved labels and the host's own `host_tag` cannot serve as alias keys.
- Duplicate alias keys that differ only by letter case fail config validation.
- A host advertises an alias only when its target slot class is enabled.
- If `slots.little.count == 0` and `slots.big.count > 0`, the scheduler still accepts aliases targeting `little` for immediate `big` stealing.

## 7. Workflow `runs-on` Examples

### Direct Labels

Use explicit labels when a repository always targets your self-hosted fleet:

```yaml
jobs:
  lint:
    runs-on: [self-hosted, little]
    steps:
      - uses: actions/checkout@v4
      - run: npm run lint

  build:
    runs-on: self-hosted
    steps:
      - uses: actions/checkout@v4
      - run: go test ./...

  e2e:
    runs-on: [self-hosted, vps, mega]
    steps:
      - uses: actions/checkout@v4
      - run: npm run test:e2e

  arm-test:
    runs-on: [self-hosted, linux, arm64]
    steps:
      - uses: actions/checkout@v4
      - run: cargo test
```

### Portable Routing with `vars.CI_RUNNER`

Use repository variable `CI_RUNNER` so forks and repositories without self-hosted runners fall back to `ubuntu-latest`.

**Scalar fallback pattern** (set `CI_RUNNER` to a single label string such as `self-hosted`, `little`, `big`, or `mega`):

```yaml
jobs:
  test:
    runs-on: ${{ vars.CI_RUNNER || 'ubuntu-latest' }}
    steps:
      - uses: actions/checkout@v4
      - run: go test ./...
```

**JSON array pattern with `fromJSON`** (set `CI_RUNNER` to a JSON array such as `["self-hosted", "vps", "mega"]`):

```yaml
jobs:
  build:
    runs-on: ${{ fromJSON(vars.CI_RUNNER || '["ubuntu-latest"]') }}
    steps:
      - uses: actions/checkout@v4
      - run: npm test
```

1. Open repository settings in GitHub and select **Secrets and variables > Actions > Variables**.
2. Create `CI_RUNNER` with `self-hosted` for the scalar pattern or `["self-hosted", "vps", "mega"]` for `fromJSON`.
3. Leave `CI_RUNNER` unset on forks so jobs fall back to `ubuntu-latest`.
