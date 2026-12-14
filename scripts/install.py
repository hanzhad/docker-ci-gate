#!/usr/bin/env python3
"""Cross-platform installer for docker-ci-gate plugin and MCP configs."""

from __future__ import annotations

import sys

sys.dont_write_bytecode = True

import argparse
import json
import os
import pathlib
import re
import tempfile
from typing import Any

TOOL_NAME = "docker-ci-gate"
SERVER_NAME = "docker-ci-gate"
DEFAULT_REMOTE_BIN = "ci-runner"
HOST_RE = re.compile(r"^[A-Za-z0-9._-]+$")
REMOTE_BIN_RE = re.compile(r"^[A-Za-z0-9._/~-]+$")


class InstallError(Exception):
    """Raised when CLI arguments or target config files are invalid."""


def _repo_root() -> pathlib.Path:
    return pathlib.Path(__file__).resolve().parents[1]


def _validate_host(host: str) -> str:
    if not host or host.startswith("-") or not HOST_RE.fullmatch(host):
        raise InstallError("invalid SSH host: must match ^[A-Za-z0-9._-]+$ without leading '-'")
    return host


def _validate_remote_bin(cmd: str) -> str:
    if not cmd or cmd.startswith("-") or not REMOTE_BIN_RE.fullmatch(cmd):
        raise InstallError("invalid --remote-bin value")
    return cmd


def _render_server_entry(
    mode: str, host: str | None, remote_bin: str, python_cmd: str | None, repo_root: pathlib.Path
) -> dict[str, Any]:
    if mode == "ssh":
        assert host is not None
        return {"command": "ssh", "args": ["-T", "-o", "BatchMode=yes", host, remote_bin, "mcp"]}
    if python_cmd:
        return {"command": python_cmd, "args": ["-B", str(repo_root / "mcp" / "ci_runner_mcp.py")]}
    return {"command": "ci-runner", "args": ["mcp"]}


def _normalize_lf_utf8(raw: bytes, source: pathlib.Path) -> bytes:
    if raw.startswith(b"\xef\xbb\xbf"):
        raw = raw[3:]
    try:
        text = raw.decode("utf-8").replace("\r\n", "\n").replace("\r", "\n")
    except UnicodeDecodeError as exc:
        raise InstallError(f"invalid UTF-8 in {source}: {exc}") from exc
    if text and not text.endswith("\n"):
        text += "\n"
    return text.encode("utf-8")


def _atomic_write(path: pathlib.Path, data: bytes) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    mode = path.stat().st_mode & 0o777 if path.exists() else 0o644
    fd, tmp_name = tempfile.mkstemp(prefix=f".{path.name}.", suffix=".tmp", dir=str(path.parent))
    tmp_path = pathlib.Path(tmp_name)
    try:
        with os.fdopen(fd, "wb") as handle:
            handle.write(data)
            handle.flush()
            os.fsync(handle.fileno())
        os.chmod(tmp_path, mode)
        os.replace(tmp_path, path)
    except Exception:
        if tmp_path.exists():
            tmp_path.unlink()
        raise


def _plan_antigravity(
    plugin_src: pathlib.Path, target_root: pathlib.Path, server_entry: dict[str, Any]
) -> tuple[list[tuple[pathlib.Path, bytes]], list[pathlib.Path]]:
    if not plugin_src.is_dir():
        raise InstallError(f"plugin directory missing: {plugin_src}")

    dest_root = target_root / "config" / "plugins" / TOOL_NAME
    writes: list[tuple[pathlib.Path, bytes]] = []
    expected_rels: set[str] = set()

    for src in sorted(plugin_src.rglob("*")):
        if not src.is_file() or "__pycache__" in src.parts:
            continue
        rel = src.relative_to(plugin_src).as_posix()
        expected_rels.add(rel)
        dest = dest_root / rel

        if rel == "mcp_config.json":
            raw_text = _normalize_lf_utf8(src.read_bytes(), src).decode("utf-8")
            try:
                cfg = json.loads(raw_text)
            except json.JSONDecodeError as exc:
                raise InstallError(f"invalid plugin mcp_config.json: {exc}") from exc
            if not isinstance(cfg, dict):
                raise InstallError("plugin mcp_config.json root must be an object")
            servers = dict(cfg["mcpServers"]) if isinstance(cfg.get("mcpServers"), dict) else {}
            servers[SERVER_NAME] = server_entry
            cfg["mcpServers"] = servers
            desired = (json.dumps(cfg, indent=2, ensure_ascii=False) + "\n").encode("utf-8")
        else:
            desired = _normalize_lf_utf8(src.read_bytes(), src)

        if not dest.is_file() or dest.read_bytes() != desired:
            writes.append((dest, desired))

    removals: list[pathlib.Path] = []
    if dest_root.is_dir():
        for existing in sorted(dest_root.rglob("*")):
            if existing.is_file() and existing.relative_to(dest_root).as_posix() not in expected_rels:
                removals.append(existing)

    return writes, removals


def _plan_mcp_json_merge(
    path: pathlib.Path, server_entry: dict[str, Any]
) -> tuple[pathlib.Path, bytes] | None:
    if path.exists():
        raw = path.read_bytes()
        if raw.startswith(b"\xef\xbb\xbf"):
            raw = raw[3:]
        try:
            data = json.loads(raw.decode("utf-8"))
        except (UnicodeDecodeError, json.JSONDecodeError) as exc:
            raise InstallError(f"invalid JSON in {path}: {exc}") from exc
        if not isinstance(data, dict):
            raise InstallError(f"expected JSON object in {path}")
    else:
        data = {}

    existing_servers = data.get("mcpServers")
    if isinstance(existing_servers, dict) and existing_servers.get(SERVER_NAME) == server_entry:
        return None

    updated = dict(data)
    servers = dict(existing_servers) if isinstance(existing_servers, dict) else {}
    servers[SERVER_NAME] = server_entry
    updated["mcpServers"] = servers
    return path, (json.dumps(updated, indent=2, ensure_ascii=False) + "\n").encode("utf-8")


def _confirm_write(path: pathlib.Path) -> bool:
    return sys.stdin.isatty() and input(f"Update {path}? [y/N] ").strip().lower() in ("y", "yes")


def _parse_args(argv: list[str] | None) -> argparse.Namespace:
    p = argparse.ArgumentParser(description="Install docker-ci-gate plugin and MCP configs.")
    p.add_argument("mode", nargs="?", choices=("local",), help="Install mode (defaults to local).")
    p.add_argument("--ssh", dest="ssh_host", metavar="HOST", default=None, help="Use ssh -T -o BatchMode=yes HOST.")
    p.add_argument("--remote-bin", default=DEFAULT_REMOTE_BIN, help="Remote ci-runner binary for --ssh.")
    p.add_argument("--client", choices=("antigravity", "claude", "cursor", "all"), default="antigravity")
    p.add_argument("--target", default=None, help="Antigravity config root (default ~/.gemini).")
    p.add_argument("--python-cmd", default=None, help="Python command for local MCP mode.")
    p.add_argument("--check", action="store_true", help="Exit 0 when synced, 1 on drift.")
    p.add_argument("--dry-run", action="store_true", help="Plan changes without writing.")
    p.add_argument("--yes", action="store_true", help="Confirm writes without prompting.")
    p.add_argument("--write-mcp", action="store_true", help="Write Claude/Cursor MCP config files.")
    p.add_argument("--json", action="store_true", help="Emit JSON output.")
    return p.parse_args(argv)


def main(argv: list[str] | None = None) -> int:
    args = _parse_args(argv)
    try:
        if args.ssh_host is not None:
            if args.mode == "local":
                raise InstallError("cannot combine positional 'local' with --ssh")
            mode, host = "ssh", _validate_host(args.ssh_host)
        else:
            mode, host = "local", None

        remote_bin = _validate_remote_bin(args.remote_bin)
        repo_root = _repo_root()
        server_entry = _render_server_entry(mode, host, remote_bin, args.python_cmd, repo_root)
        home = pathlib.Path.home()
        target_root = pathlib.Path(args.target).expanduser() if args.target else home / ".gemini"
        selected = ("antigravity", "claude", "cursor") if args.client == "all" else (args.client,)

        planned_writes: list[tuple[pathlib.Path, bytes]] = []
        planned_removals: list[pathlib.Path] = []
        snippets: dict[str, Any] = {}

        if "antigravity" in selected:
            writes, removals = _plan_antigravity(repo_root / "plugin", target_root, server_entry)
            planned_writes.extend(writes)
            planned_removals.extend(removals)
            snippets["antigravity"] = {
                "path": str(target_root / "config" / "plugins" / TOOL_NAME / "mcp_config.json"),
                "config": {"mcpServers": {SERVER_NAME: server_entry}},
            }

        confirmed_mcp: set[str] = set()
        for client_name, cfg_path in (("claude", home / ".claude.json"), ("cursor", home / ".cursor" / "mcp.json")):
            if client_name not in selected:
                continue
            snippets[client_name] = {"path": str(cfg_path), "config": {"mcpServers": {SERVER_NAME: server_entry}}}
            merge_plan = _plan_mcp_json_merge(cfg_path, server_entry)
            if args.check or args.dry_run:
                if merge_plan is not None:
                    planned_writes.append(merge_plan)
            elif args.write_mcp or args.yes:
                confirmed_mcp.add(client_name)
                if merge_plan is not None:
                    planned_writes.append(merge_plan)
            elif not args.json and merge_plan is not None and _confirm_write(cfg_path):
                confirmed_mcp.add(client_name)
                planned_writes.append(merge_plan)

        if not args.check and not args.dry_run:
            for dest, data in planned_writes:
                _atomic_write(dest, data)
            for stale in planned_removals:
                if stale.exists():
                    stale.unlink()

        changed = [str(p) for p, _ in planned_writes]
        removed = [str(p) for p in planned_removals]
        payload = {
            "ok": True,
            "mode": mode,
            "host": host,
            "client": args.client,
            "changed": changed,
            "removed": removed,
            "snippets": snippets,
        }
        if args.json:
            print(json.dumps(payload, ensure_ascii=False))
        else:
            status = "check" if args.check else ("dry-run" if args.dry_run else "ok")
            print(f"docker-ci-gate install ({mode}, {args.client}): {status}")
            for path in changed:
                print(f"  changed: {path}")
            for path in removed:
                print(f"  removed: {path}")
            for client_name in ("claude", "cursor"):
                if client_name in snippets and client_name not in confirmed_mcp:
                    print(f"{client_name} snippet ({snippets[client_name]['path']}):")
                    print(json.dumps(snippets[client_name]["config"], indent=2, ensure_ascii=False))

        return 1 if args.check and (changed or removed) else 0
    except InstallError as exc:
        if args.json:
            print(json.dumps({"ok": False, "error": str(exc)}, ensure_ascii=False))
        else:
            print(f"error: {exc}", file=sys.stderr)
        return 2


if __name__ == "__main__":
    raise SystemExit(main())
