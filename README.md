# docker-ci-gate

[![CI](https://github.com/hanzhad/docker-ci-gate/actions/workflows/ci.yml/badge.svg)](https://github.com/hanzhad/docker-ci-gate/actions/workflows/ci.yml)
[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)

Run single-use Docker self-hosted GitHub Actions runners behind a `tmpfs` credential gate.

## Why

- **`ci-gate` (~30 MB):** Holds the GitHub PAT in `tmpfs` RAM, polls repositories outbound, and mints single-use JIT tokens. It never runs repository code.
- **`ci-runner` (`--rm`):** Starts only for queued jobs, uses one single-use credential, shares the machine CPU budget (`--cpu-shares`), and exits.

## Platform Support

| Platform | Mode | Install Command |
| --- | --- | --- |
| `Linux / VPS` | Local gate and runners | `python3 scripts/install.py local` |
| `macOS` | Local Docker or SSH | `python3 scripts/install.py local` |
| `Windows via SSH` | Remote `ssh -T` client | `python3 scripts/install.py --ssh mybox` |

## Quick Start

```sh
./ci-runner.sh install --budget 10 --host mybox
./ci-runner.sh adopt owner/repo
./ci-runner.sh up
printf '%s\n' "$GITHUB_GATE_PAT" | ./ci-runner.sh unlock --stdin
./ci-runner.sh on owner/repo --json
./ci-runner.sh status --json
```

Pass `--stdin` to `unlock` on Linux and Windows, or use [`pin-vault`](https://github.com/hanzhad/pin-vault).

## CLI `--json` Contracts

- `ci-runner status [target] --json`: Gate state, budget, and repository switch state.
- `ci-runner list --json`: Adopted repositories and `CI_RUNNER` state.
- `ci-runner adopt <target> --json` / `forget <target> --json`: Register or remove a repository.
- `ci-runner on <target> --json` / `off <target> --json`: Toggle local vs GitHub-hosted runners.
- `ci-runner budget [N --big-cap M | --reset] --json`: Read, update, or reset live budget.
- `ci-runner pause --json` / `resume --json`: Pause or resume runner scheduling.

## Plugin & MCP Setup

```sh
python3 scripts/install.py local --client all --yes
python3 scripts/install.py --ssh mybox --client all --yes
```

**Antigravity** (`~/.gemini/config/plugins/docker-ci-gate/mcp_config.json`):

```json
{
  "mcpServers": {
    "docker-ci-gate": { "command": "ci-runner", "args": ["mcp"] }
  }
}
```

**Claude Code** (`~/.claude.json`) and **Cursor** (`~/.cursor/mcp.json`) over SSH:

```json
{
  "mcpServers": {
    "docker-ci-gate": {
      "command": "ssh",
      "args": ["-T", "-o", "BatchMode=yes", "mybox", "ci-runner", "mcp"]
    }
  }
}
```

## Approval Matrix & Security

| Policy | Tools / Commands | Scope |
| --- | --- | --- |
| `allow` | `ci_status`, `ci_list` | Read-only gate and repository checks. |
| `ask` | `ci_adopt`, `ci_on`, `ci_off`, `ci_budget`, `ci_pause_resume` | Registry, routing, budget, and schedule mutations. |
| CLI-only | `unlock`, `redeploy`, `install`, `build`, `seed`, `up`, `down`, `drain`, `purge` | Never exposed via MCP. Run in an owner terminal. |

## Verification & Docs

See [Architecture](docs/architecture.md), [Operations](docs/operations.md), [Security](SECURITY.md), and [Contributing](CONTRIBUTING.md).

```sh
python3 -B -m unittest discover -s tests -v
bash tests/test-ci-runner-images-blockers.sh
bash tests/test-ci-runner-cli-status.sh
bash tests/test-ci-runner-gate-scheduler.sh
python3 -B scripts/scan.py --tree .
python3 -B scripts/scan.py --history
```
