#!/usr/bin/env python3
"""Stdio JSON-RPC 2.0 MCP server for docker-ci-gate."""

from __future__ import annotations

import sys

sys.dont_write_bytecode = True

import json
import os
import pathlib
import subprocess
from typing import Any, BinaryIO

PROTOCOL_VERSION = "2024-11-05"
SERVER_INFO = {"name": "docker-ci-gate", "version": "1.0.0"}

TOOLS: list[dict[str, Any]] = [
    {
        "name": "ci_status",
        "description": "Read gate status or repository CI status as JSON.",
        "inputSchema": {
            "type": "object",
            "properties": {
                "repo_or_path": {
                    "type": "string",
                    "description": "Optional repository slug (owner/repo) or local checkout path.",
                }
            },
            "additionalProperties": False,
        },
        "annotations": {"readOnlyHint": True},
    },
    {
        "name": "ci_list",
        "description": "List adopted repositories and their CI runner settings.",
        "inputSchema": {
            "type": "object",
            "properties": {},
            "additionalProperties": False,
        },
        "annotations": {"readOnlyHint": True},
    },
    {
        "name": "ci_adopt",
        "description": "Add or remove a repository in the local CI registry.",
        "inputSchema": {
            "type": "object",
            "properties": {
                "target": {
                    "type": "string",
                    "description": "Repository slug (owner/repo) or local checkout path.",
                },
                "action": {
                    "type": "string",
                    "enum": ["adopt", "forget"],
                    "default": "adopt",
                    "description": "Select adopt to add or forget to remove.",
                },
            },
            "required": ["target"],
            "additionalProperties": False,
        },
        "annotations": {"readOnlyHint": False},
    },
    {
        "name": "ci_on",
        "description": "Route repository CI runs to this local machine.",
        "inputSchema": {
            "type": "object",
            "properties": {
                "target": {
                    "type": "string",
                    "description": "Repository slug (owner/repo), local checkout path, or --all.",
                }
            },
            "required": ["target"],
            "additionalProperties": False,
        },
        "annotations": {"readOnlyHint": False},
    },
    {
        "name": "ci_off",
        "description": "Return repository CI runs to GitHub-hosted runners.",
        "inputSchema": {
            "type": "object",
            "properties": {
                "target": {
                    "type": "string",
                    "description": "Repository slug (owner/repo), local checkout path, or --all.",
                }
            },
            "required": ["target"],
            "additionalProperties": False,
        },
        "annotations": {"readOnlyHint": False},
    },
    {
        "name": "ci_budget",
        "description": "Read, update, or reset the live gate core budget.",
        "inputSchema": {
            "type": "object",
            "properties": {
                "budget": {
                    "type": "integer",
                    "minimum": 1,
                    "description": "Total CPU core budget across runner classes.",
                },
                "big_cap": {
                    "type": "integer",
                    "minimum": 1,
                    "description": "Maximum cores for big runners.",
                },
                "reset": {
                    "type": "boolean",
                    "default": False,
                    "description": "Reset live budget to boot flags.",
                },
            },
            "additionalProperties": False,
        },
        "annotations": {"readOnlyHint": False},
    },
    {
        "name": "ci_pause_resume",
        "description": "Pause or resume runner scheduling on the gate.",
        "inputSchema": {
            "type": "object",
            "properties": {
                "action": {
                    "type": "string",
                    "enum": ["pause", "resume"],
                    "description": "Select pause or resume.",
                }
            },
            "required": ["action"],
            "additionalProperties": False,
        },
        "annotations": {"readOnlyHint": False},
    },
]

TOOL_NAMES = {tool["name"] for tool in TOOLS}


def _resolve_ci_runner_bin() -> str:
    env_bin = os.environ.get("CI_RUNNER_BIN", "").strip()
    if env_bin:
        return env_bin
    repo_script = pathlib.Path(__file__).resolve().parents[1] / "ci-runner.sh"
    if repo_script.is_file():
        return str(repo_script)
    return "ci-runner"


def _validate_target(value: Any, *, field: str, allow_all: bool = False) -> tuple[str | None, str | None]:
    if not isinstance(value, str):
        return None, f"{field} must be a string"
    stripped = value.strip()
    if not stripped or "\x00" in value:
        return None, f"{field} must be a non-empty string"
    if stripped.startswith("-") and not (allow_all and stripped == "--all"):
        return None, f"{field} must not start with '-'"
    return stripped, None


def _is_int(value: Any) -> bool:
    return isinstance(value, int) and not isinstance(value, bool)


def _build_cli_argv(name: str, args: dict[str, Any]) -> tuple[list[str] | None, str | None]:
    if name == "ci_status":
        extra = set(args) - {"repo_or_path"}
        if extra:
            return None, f"unexpected arguments: {', '.join(sorted(extra))}"
        target = args.get("repo_or_path")
        if target is None:
            return ["status", "--json"], None
        clean, err = _validate_target(target, field="repo_or_path")
        if err:
            return None, err
        return ["status", clean, "--json"], None

    if name == "ci_list":
        if args:
            return None, f"unexpected arguments: {', '.join(sorted(args))}"
        return ["list", "--json"], None

    if name == "ci_adopt":
        extra = set(args) - {"target", "action"}
        if extra:
            return None, f"unexpected arguments: {', '.join(sorted(extra))}"
        clean, err = _validate_target(args.get("target"), field="target")
        if err:
            return None, err
        action = args.get("action", "adopt")
        if action not in ("adopt", "forget"):
            return None, "action must be 'adopt' or 'forget'"
        return [action, clean, "--json"], None

    if name == "ci_on":
        extra = set(args) - {"target"}
        if extra:
            return None, f"unexpected arguments: {', '.join(sorted(extra))}"
        clean, err = _validate_target(args.get("target"), field="target", allow_all=True)
        if err:
            return None, err
        return ["on", clean, "--json"], None

    if name == "ci_off":
        extra = set(args) - {"target"}
        if extra:
            return None, f"unexpected arguments: {', '.join(sorted(extra))}"
        clean, err = _validate_target(args.get("target"), field="target", allow_all=True)
        if err:
            return None, err
        return ["off", clean, "--json"], None

    if name == "ci_budget":
        extra = set(args) - {"budget", "big_cap", "reset"}
        if extra:
            return None, f"unexpected arguments: {', '.join(sorted(extra))}"
        reset = args.get("reset", False)
        if not isinstance(reset, bool):
            return None, "reset must be a boolean"
        budget = args.get("budget")
        big_cap = args.get("big_cap")
        if budget is not None and (not _is_int(budget) or budget < 1):
            return None, "budget must be an integer >= 1"
        if big_cap is not None and (not _is_int(big_cap) or big_cap < 1):
            return None, "big_cap must be an integer >= 1"
        if reset and (budget is not None or big_cap is not None):
            return None, "reset cannot be combined with budget or big_cap"
        if big_cap is not None and budget is None:
            return None, "big_cap requires budget"
        if budget is not None and big_cap is not None and big_cap > budget:
            return None, "big_cap cannot exceed budget"
        if reset:
            return ["budget", "--reset", "--json"], None
        if budget is not None:
            argv = ["budget", str(budget)]
            if big_cap is not None:
                argv.extend(["--big-cap", str(big_cap)])
            argv.append("--json")
            return argv, None
        return ["budget", "--json"], None

    if name == "ci_pause_resume":
        extra = set(args) - {"action"}
        if extra:
            return None, f"unexpected arguments: {', '.join(sorted(extra))}"
        action = args.get("action")
        if action not in ("pause", "resume"):
            return None, "action must be 'pause' or 'resume'"
        return [action, "--json"], None

    return None, f"unknown tool: {name}"


def _run_cli(argv: list[str]) -> dict[str, Any]:
    bin_path = _resolve_ci_runner_bin()
    timeout_raw = os.environ.get("CI_RUNNER_MCP_TIMEOUT", "120")
    try:
        timeout = max(1, int(timeout_raw))
    except ValueError:
        timeout = 120
    try:
        proc = subprocess.run(
            [bin_path, *argv],
            stdin=subprocess.DEVNULL,
            capture_output=True,
            timeout=timeout,
            check=False,
        )
    except subprocess.TimeoutExpired:
        return {
            "ok": False,
            "code": "TIMEOUT",
            "error": f"ci-runner timed out after {timeout}s",
        }
    except OSError as exc:
        return {
            "ok": False,
            "code": "EXEC_ERROR",
            "error": f"failed to execute ci-runner: {exc}",
        }

    stdout_text = proc.stdout.decode("utf-8", errors="replace").lstrip("\ufeff").strip()
    stderr_text = proc.stderr.decode("utf-8", errors="replace").strip()

    if stdout_text:
        try:
            parsed = json.loads(stdout_text)
        except json.JSONDecodeError:
            parsed = None
        if isinstance(parsed, dict):
            if proc.returncode == 0:
                parsed.setdefault("ok", True)
            else:
                parsed["ok"] = False
                if "error" not in parsed and stderr_text:
                    parsed["error"] = stderr_text
            return parsed

    detail = stderr_text or stdout_text or f"ci-runner exited {proc.returncode}"
    return {
        "ok": False,
        "code": "CLI_ERROR" if proc.returncode != 0 else "INVALID_JSON",
        "exit_code": proc.returncode,
        "error": detail,
    }


def _tool_result(payload: dict[str, Any]) -> dict[str, Any]:
    normalized = dict(payload)
    ok = bool(normalized.get("ok", False))
    normalized["ok"] = ok
    return {
        "content": [{"type": "text", "text": json.dumps(normalized, ensure_ascii=False)}],
        "structuredContent": normalized,
        "isError": not ok,
    }


def _jsonrpc_error(req_id: Any, code: int, message: str) -> dict[str, Any]:
    return {"jsonrpc": "2.0", "id": req_id, "error": {"code": code, "message": message}}


def _handle_request(req: Any) -> dict[str, Any] | None:
    if not isinstance(req, dict):
        return _jsonrpc_error(None, -32600, "Invalid Request")
    method = req.get("method")
    if not isinstance(method, str) or not method:
        return _jsonrpc_error(req.get("id"), -32600, "Invalid Request")

    if method.startswith("notifications/") or "id" not in req:
        return None

    req_id = req.get("id")
    if method == "initialize":
        return {
            "jsonrpc": "2.0",
            "id": req_id,
            "result": {
                "protocolVersion": PROTOCOL_VERSION,
                "capabilities": {"tools": {"listChanged": False}},
                "serverInfo": SERVER_INFO,
            },
        }
    if method == "ping":
        return {"jsonrpc": "2.0", "id": req_id, "result": {}}
    if method == "tools/list":
        return {"jsonrpc": "2.0", "id": req_id, "result": {"tools": TOOLS}}
    if method == "tools/call":
        params = req.get("params")
        if not isinstance(params, dict):
            return _jsonrpc_error(req_id, -32602, "Invalid params")
        name = params.get("name")
        if not isinstance(name, str) or name not in TOOL_NAMES:
            return _jsonrpc_error(req_id, -32601, f"Unknown tool: {name}")
        arguments = params.get("arguments")
        if arguments is None:
            arguments = {}
        if not isinstance(arguments, dict):
            return {
                "jsonrpc": "2.0",
                "id": req_id,
                "result": _tool_result({"ok": False, "code": "INVALID_ARG", "error": "arguments must be an object"}),
            }
        argv, err = _build_cli_argv(name, arguments)
        if err is not None or argv is None:
            return {
                "jsonrpc": "2.0",
                "id": req_id,
                "result": _tool_result({"ok": False, "code": "INVALID_ARG", "error": err or "invalid arguments"}),
            }
        payload = _run_cli(argv)
        return {"jsonrpc": "2.0", "id": req_id, "result": _tool_result(payload)}

    return _jsonrpc_error(req_id, -32601, f"Method not found: {method}")


def _read_message(stream: BinaryIO) -> tuple[str, Any, str | None] | None:
    while True:
        first_line = stream.readline()
        if not first_line:
            return None
        if first_line in (b"\r\n", b"\n"):
            continue
        break

    if first_line.startswith(b"\xef\xbb\xbf"):
        first_line = first_line[3:]

    stripped = first_line.lstrip()
    if stripped.startswith((b"{", b"[")):
        try:
            return "ndjson", json.loads(first_line.decode("utf-8")), None
        except (UnicodeDecodeError, json.JSONDecodeError) as exc:
            return "ndjson", None, f"Parse error: {exc}"

    headers = [first_line]
    while True:
        hdr_line = stream.readline()
        if not hdr_line or hdr_line in (b"\r\n", b"\n"):
            break
        headers.append(hdr_line)

    length: int | None = None
    for raw_hdr in headers:
        try:
            text_hdr = raw_hdr.decode("ascii").strip()
        except UnicodeDecodeError:
            continue
        name, sep, value = text_hdr.partition(":")
        if sep and name.strip().lower() == "content-length":
            try:
                length = int(value.strip())
            except ValueError:
                return "content-length", None, "Invalid Content-Length header"

    if length is None or length < 0:
        return "content-length", None, "Missing or invalid Content-Length header"

    buf = bytearray()
    while len(buf) < length:
        chunk = stream.read(length - len(buf))
        if not chunk:
            return "content-length", None, "Unexpected EOF in Content-Length body"
        buf.extend(chunk)

    if bytes(buf).startswith(b"\xef\xbb\xbf"):
        del buf[:3]

    try:
        return "content-length", json.loads(buf.decode("utf-8")), None
    except (UnicodeDecodeError, json.JSONDecodeError) as exc:
        return "content-length", None, f"Parse error: {exc}"


def _write_message(stream: BinaryIO, framing: str, payload: dict[str, Any]) -> None:
    body = json.dumps(payload, ensure_ascii=False).encode("utf-8")
    if framing == "content-length":
        header = f"Content-Length: {len(body)}\r\n\r\n".encode("ascii")
        stream.write(header + body)
    else:
        stream.write(body + b"\n")
    stream.flush()


def main() -> int:
    stdin_buf = sys.stdin.buffer
    stdout_buf = sys.stdout.buffer
    while True:
        frame = _read_message(stdin_buf)
        if frame is None:
            break
        framing, req, parse_err = frame
        if parse_err is not None:
            _write_message(stdout_buf, framing, _jsonrpc_error(None, -32700, parse_err))
            continue
        resp = _handle_request(req)
        if resp is not None:
            _write_message(stdout_buf, framing, resp)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
