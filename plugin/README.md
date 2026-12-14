# docker-ci-gate Plugin

This plugin connects coding agents to `docker-ci-gate` over stdio JSON-RPC 2.0 (`ci-runner mcp`).

## Install

Run the cross-platform installer locally or over SSH:

```sh
python3 scripts/install.py local
python3 scripts/install.py --ssh mybox --remote-bin ci-runner
```

## MCP Tools and Approval Matrix

| Policy | Tools | Purpose |
| --- | --- | --- |
| `allow` | `ci_status`, `ci_list` | Inspect gate status, runner state, and adopted repositories. |
| `ask` | `ci_adopt`, `ci_on`, `ci_off`, `ci_budget`, `ci_pause_resume` | Adopt or forget repositories, toggle CI routing, change budget, or pause and resume runners. |

## CLI-Only Operations

Never expose host lifecycle or credential commands as MCP tools. Run these commands directly in a terminal:

- `unlock`, `redeploy`, `install`, `build`, `seed`, `up`, `down`, `drain`, `purge`
