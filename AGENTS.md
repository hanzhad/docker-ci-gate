# Agent Rules (hanzhad/docker-ci-gate)

## Repository Layout & Three-Layer Contract

- `ci-runner.sh`: POSIX/Bash CLI (`status`, `list`, `adopt`, `forget`, `on`, `off`, `budget`, `pause`, `resume`, `mcp`).
- `mcp/ci_runner_mcp.py`: Stdlib stdio JSON-RPC 2.0 server (`ci_status`, `ci_list`, `ci_adopt`, `ci_on`, `ci_off`, `ci_budget`, `ci_pause_resume`).
- `plugin/`: Self-contained Antigravity plugin bundle (`plugin.json`, `mcp_config.json`, `README.md`, `skills/docker-ci-gate/SKILL.md`).
- `scripts/install.py`: Cross-platform installer (`local` and `--ssh <host>` for Antigravity, Claude Code, and Cursor).
- `scripts/scan.py`: Public safety scanner for tree and commit history.

## Security Boundaries

- Never expose CLI-only commands (`unlock`, `redeploy`, `install`, `build`, `seed`, `up`, `down`, `drain`, `purge`) inside MCP tools.
- Never write credentials, tokens, personal emails, private repo references, or host-specific home paths.
- Keep runtime scripts free of GNU-only flags (`sed -i`, `stat -c`, `readlink -f`) and third-party Python dependencies.

## Documentation & Prose Style

- Write all docs, comments, commit messages, and PR descriptions in ASD-STE100 controlled technical prose.
- Encode all files as UTF-8 without BOM and LF (`\n`).

## Verification Commands

```sh
python3 -B -m unittest discover -s tests -v
python3 -B -m compileall -q scripts tests
bash tests/test-ci-runner-images-blockers.sh
bash tests/test-ci-runner-cli-status.sh
bash tests/test-ci-runner-gate-scheduler.sh
python3 -B scripts/scan.py --tree .
python3 -B scripts/scan.py --history --range origin/main..HEAD
```
