---
name: docker-ci-gate
description: Operate ephemeral Docker GitHub Actions runners via ci_status, ci_list, ci_adopt, ci_on, ci_off, ci_budget, and ci_pause_resume.
---

# docker-ci-gate

Use `docker-ci-gate` MCP tools to inspect and control local self-hosted GitHub Actions runners.

## Read-Only Checks (`allow`)

1. Call `ci_status` to check gate lock state, budget, and queue status.
2. Pass `repo_or_path` to `ci_status` to inspect one repository.
3. Call `ci_list` to list all adopted repositories.

## Mutating Actions (`ask`)

Confirm intent before calling mutating tools:

- Call `ci_adopt` with `target` and `action` (`adopt` or `forget`) to update the registry.
- Call `ci_on` with `target` to route repository CI runs to local Docker runners.
- Call `ci_off` with `target` to route repository CI runs back to GitHub-hosted runners.
- Call `ci_budget` with `budget`, `big_cap`, or `reset` to update the live CPU core budget.
- Call `ci_pause_resume` with `action` (`pause` or `resume`) to pause or resume runner scheduling.

## CLI-Only Boundaries

Keep credential and host lifecycle commands in the owner terminal. Never wrap `unlock`, `redeploy`, `install`, `build`, `seed`, `up`, `down`, `drain`, or `purge` inside MCP.
