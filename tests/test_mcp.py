import json
import os
import pathlib
import shutil
import subprocess
import sys
import tempfile
import unittest

REPO_ROOT = pathlib.Path(__file__).resolve().parents[1]
CI_RUNNER_SH = REPO_ROOT / "ci-runner.sh"
MCP_DIR = REPO_ROOT / "mcp"
MCP_SERVER = MCP_DIR / "ci_runner_mcp.py"

EXPECTED_TOOLS = {
    "ci_status",
    "ci_list",
    "ci_adopt",
    "ci_on",
    "ci_off",
    "ci_budget",
    "ci_pause_resume",
}

FORBIDDEN_TOOLS = {
    "unlock",
    "redeploy",
    "install",
    "build",
    "seed",
    "up",
    "down",
    "drain",
    "purge",
    "ci_unlock",
    "ci_redeploy",
    "ci_install",
    "ci_build",
    "ci_seed",
    "ci_up",
    "ci_down",
    "ci_drain",
    "ci_purge",
}

STUB_SCRIPT = """#!/usr/bin/env python3
import json
import os
import sys

log_path = os.environ["CI_STUB_LOG"]
behavior = json.loads(os.environ.get("CI_STUB_BEHAVIOR", "{}"))

devnull_stat = os.stat(os.devnull)
stdin_stat = os.fstat(0)
stdin_is_devnull = (
    stdin_stat.st_dev == devnull_stat.st_dev
    and stdin_stat.st_ino == devnull_stat.st_ino
)
stdin_data = sys.stdin.read()

with open(log_path, "a", encoding="utf-8") as fh:
    fh.write(json.dumps({
        "argv": sys.argv[1:],
        "stdin_is_devnull": stdin_is_devnull,
        "stdin_data": stdin_data,
    }) + "\\n")

rc = int(behavior.get("rc", 0))
stderr_text = behavior.get("stderr", "")
if stderr_text:
    sys.stderr.write(stderr_text)
    sys.stderr.flush()

if "raw_stdout" in behavior:
    sys.stdout.write(behavior["raw_stdout"])
else:
    payload = behavior.get("payload")
    if payload is None:
        cmd = sys.argv[1] if len(sys.argv) > 1 else ""
        payload = {"schema": 1, "ok": rc == 0, "cmd": cmd, "argv": sys.argv[1:]}
    sys.stdout.write(json.dumps(payload, ensure_ascii=False) + "\\n")
sys.stdout.flush()
sys.exit(rc)
"""


def _encode_content_length(msg: dict) -> bytes:
    body = json.dumps(msg, ensure_ascii=False).encode("utf-8")
    header = f"Content-Length: {len(body)}\r\n\r\n".encode("ascii")
    return header + body


def _encode_ndjson(msg: dict) -> bytes:
    return (json.dumps(msg, ensure_ascii=False) + "\n").encode("utf-8")


def _parse_content_length_stream(raw: bytes) -> list[dict]:
    messages = []
    pos = 0
    while pos < len(raw):
        sep = raw.find(b"\r\n\r\n", pos)
        if sep == -1:
            raise AssertionError(f"Missing Content-Length header separator in {raw[pos:]!r}")
        header_block = raw[pos:sep].decode("ascii")
        length = None
        for line in header_block.split("\r\n"):
            name, _, value = line.partition(":")
            if name.lower() == "content-length":
                length = int(value.strip())
        if length is None:
            raise AssertionError(f"Missing Content-Length header in {header_block!r}")
        body_start = sep + 4
        body_end = body_start + length
        body = raw[body_start:body_end]
        if len(body) != length:
            raise AssertionError(f"Truncated frame: expected {length} bytes, got {len(body)}")
        if body.startswith(b"\xef\xbb\xbf"):
            raise AssertionError("Response body must not contain UTF-8 BOM")
        messages.append(json.loads(body.decode("utf-8")))
        pos = body_end
    return messages


def _parse_ndjson_stream(raw: bytes) -> list[dict]:
    if raw.startswith(b"\xef\xbb\xbf"):
        raise AssertionError("NDJSON stdout must not contain UTF-8 BOM")
    if b"\r\n" in raw:
        raise AssertionError("NDJSON stdout must use LF line endings without CR")
    lines = [line for line in raw.split(b"\n") if line]
    return [json.loads(line.decode("utf-8")) for line in lines]


class CiRunnerMcpTests(unittest.TestCase):
    def setUp(self) -> None:
        self._tmp = tempfile.TemporaryDirectory()
        self.tmp_dir = pathlib.Path(self._tmp.name)
        self.home_dir = self.tmp_dir / "home"
        self.home_dir.mkdir()
        self.stub_path = self.tmp_dir / "ci-runner.sh"
        self.stub_path.write_text(STUB_SCRIPT, encoding="utf-8", newline="\n")
        self.stub_path.chmod(0o755)
        self.log_path = self.tmp_dir / "stub-calls.jsonl"

        self.isolated_mcp_dir = self.tmp_dir / "mcp"
        self.isolated_mcp_server = self.isolated_mcp_dir / "ci_runner_mcp.py"
        if MCP_DIR.is_dir():
            self.isolated_mcp_dir.mkdir()
            for item in MCP_DIR.iterdir():
                if item.is_file() and item.suffix == ".py":
                    shutil.copy2(item, self.isolated_mcp_dir / item.name)

    def tearDown(self) -> None:
        self._tmp.cleanup()

    def _base_env(self, behavior: dict | None = None) -> dict[str, str]:
        env = os.environ.copy()
        env["HOME"] = str(self.home_dir)
        env["CI_RUNNER_BIN"] = str(self.stub_path)
        env["CI_STUB_LOG"] = str(self.log_path)
        if behavior is not None:
            env["CI_STUB_BEHAVIOR"] = json.dumps(behavior, ensure_ascii=False)
        else:
            env.pop("CI_STUB_BEHAVIOR", None)
        return env

    def _stub_calls(self) -> list[dict]:
        if not self.log_path.is_file():
            return []
        lines = self.log_path.read_text(encoding="utf-8").splitlines()
        return [json.loads(line) for line in lines if line.strip()]

    def _run_mcp_batch(
        self,
        requests: list[dict],
        *,
        framing: str = "ndjson",
        behavior: dict | None = None,
        via_cli: bool = False,
    ) -> tuple[list[dict], bytes]:
        if via_cli:
            cmd = ["bash", str(CI_RUNNER_SH), "mcp"]
        else:
            self.assertTrue(
                self.isolated_mcp_server.is_file(),
                f"Expected MCP server at {MCP_SERVER}",
            )
            cmd = [sys.executable, "-B", str(self.isolated_mcp_server)]

        encoder = _encode_content_length if framing == "content-length" else _encode_ndjson
        payload = b"".join(encoder(req) for req in requests)

        proc = subprocess.run(
            cmd,
            input=payload,
            capture_output=True,
            env=self._base_env(behavior),
            timeout=10,
            check=False,
        )
        self.assertEqual(
            proc.returncode,
            0,
            f"MCP server exited {proc.returncode}; stderr={proc.stderr.decode('utf-8', 'replace')}",
        )
        self.assertFalse(
            proc.stdout.startswith(b"\xef\xbb\xbf"),
            "MCP stdout must not start with UTF-8 BOM",
        )
        if framing == "content-length":
            return _parse_content_length_stream(proc.stdout), proc.stdout
        self.assertTrue(proc.stdout.endswith(b"\n"), "NDJSON stdout must end with LF")
        return _parse_ndjson_stream(proc.stdout), proc.stdout

    def _assert_tool_payload(self, resp: dict, *, expect_ok: bool) -> dict:
        self.assertIn("result", resp, f"Expected tool result, got: {resp}")
        result = resp["result"]
        self.assertEqual(result.get("isError"), not expect_ok)
        self.assertIn("structuredContent", result)
        structured = result["structuredContent"]
        self.assertIsInstance(structured, dict)
        self.assertEqual(structured.get("ok"), expect_ok)
        content = result.get("content")
        self.assertIsInstance(content, list)
        self.assertGreaterEqual(len(content), 1)
        self.assertEqual(content[0].get("type"), "text")
        parsed_text = json.loads(content[0]["text"])
        self.assertEqual(parsed_text, structured)
        return structured

    def test_ci_runner_mcp_entrypoint_lifecycle_and_framing(self) -> None:
        requests = [
            {
                "jsonrpc": "2.0",
                "id": 1,
                "method": "initialize",
                "params": {
                    "protocolVersion": "2024-11-05",
                    "capabilities": {},
                    "clientInfo": {"name": "test-client", "version": "1.0"},
                },
            },
            {"jsonrpc": "2.0", "method": "notifications/initialized"},
            {"jsonrpc": "2.0", "method": "notifications/cancelled", "params": {"requestId": 99}},
            {"jsonrpc": "2.0", "id": 2, "method": "ping"},
            {"jsonrpc": "2.0", "id": 3, "method": "tools/list"},
        ]

        for framing in ("content-length", "ndjson"):
            with self.subTest(framing=framing):
                responses, _ = self._run_mcp_batch(requests, framing=framing, via_cli=True)
                self.assertEqual([r.get("id") for r in responses], [1, 2, 3])
                init_res = responses[0]["result"]
                self.assertEqual(init_res.get("protocolVersion"), "2024-11-05")
                self.assertIn("tools", init_res.get("capabilities", {}))
                self.assertTrue(init_res.get("serverInfo", {}).get("name"))
                self.assertEqual(responses[1].get("result"), {})
                names = {tool["name"] for tool in responses[2]["result"]["tools"]}
                self.assertEqual(names, EXPECTED_TOOLS)

    def test_interactive_flushing_before_eof(self) -> None:
        self.assertTrue(
            self.isolated_mcp_server.is_file(),
            f"Expected MCP server at {MCP_SERVER}",
        )
        proc = subprocess.Popen(
            [sys.executable, "-B", str(self.isolated_mcp_server)],
            stdin=subprocess.PIPE,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            bufsize=0,
            env=self._base_env(),
        )
        try:
            assert proc.stdin is not None and proc.stdout is not None
            proc.stdin.write(_encode_ndjson({
                "jsonrpc": "2.0",
                "id": 10,
                "method": "initialize",
                "params": {"protocolVersion": "2024-11-05"},
            }))
            proc.stdin.flush()
            line1 = proc.stdout.readline()
            self.assertTrue(line1.endswith(b"\n"))
            self.assertNotIn(b"\r\n", line1)
            msg1 = json.loads(line1.decode("utf-8"))
            self.assertEqual(msg1["id"], 10)
            self.assertEqual(msg1["result"]["protocolVersion"], "2024-11-05")

            proc.stdin.write(_encode_ndjson({"jsonrpc": "2.0", "method": "notifications/initialized"}))
            proc.stdin.write(_encode_ndjson({"jsonrpc": "2.0", "id": 11, "method": "ping"}))
            proc.stdin.flush()
            line2 = proc.stdout.readline()
            msg2 = json.loads(line2.decode("utf-8"))
            self.assertEqual(msg2["id"], 11)
            self.assertEqual(msg2["result"], {})

            proc.stdin.close()
            rc = proc.wait(timeout=5)
            self.assertEqual(rc, 0)
        finally:
            if proc.poll() is None:
                proc.kill()
                proc.wait(timeout=5)

    def test_tools_list_surface_and_exclusions(self) -> None:
        responses, _ = self._run_mcp_batch(
            [{"jsonrpc": "2.0", "id": 1, "method": "tools/list"}],
            framing="ndjson",
        )
        self.assertEqual(len(responses), 1)
        tools = responses[0]["result"]["tools"]
        names = [t["name"] for t in tools]
        self.assertEqual(len(names), len(EXPECTED_TOOLS))
        self.assertEqual(set(names), EXPECTED_TOOLS)
        self.assertTrue(set(names).isdisjoint(FORBIDDEN_TOOLS))
        for tool in tools:
            self.assertIsInstance(tool.get("description"), str)
            self.assertTrue(tool["description"].strip())
            schema = tool.get("inputSchema")
            self.assertIsInstance(schema, dict)
            self.assertEqual(schema.get("type"), "object")

    def test_all_seven_tools_call_and_stdin_isolation(self) -> None:
        cases = [
            (
                "ci_status_global",
                "ci_status",
                {},
                {"schema": 1, "gate": {"state": "running", "locked": False}, "repositories": []},
                lambda argv: self.assertEqual(argv, ["status", "--json"]),
            ),
            (
                "ci_status_target",
                "ci_status",
                {"repo_or_path": "example/app"},
                {"schema": 1, "ok": True, "repo": "example/app", "ci_runner": 1},
                lambda argv: (
                    self.assertEqual(argv[0], "status"),
                    self.assertIn("--json", argv),
                    self.assertIn("example/app", argv),
                ),
            ),
            (
                "ci_list",
                "ci_list",
                {},
                {"schema": 1, "gate": {"state": "running"}, "repositories": [{"repo": "example/app"}]},
                lambda argv: self.assertEqual(argv, ["list", "--json"]),
            ),
            (
                "ci_adopt_default",
                "ci_adopt",
                {"target": "example/app"},
                {"schema": 1, "ok": True, "repo": "example/app", "adopted": True, "warnings": []},
                lambda argv: (
                    self.assertEqual(argv[0], "adopt"),
                    self.assertIn("--json", argv),
                    self.assertIn("example/app", argv),
                ),
            ),
            (
                "ci_adopt_forget",
                "ci_adopt",
                {"target": "example/app", "action": "forget"},
                {"schema": 1, "ok": True, "repo": "example/app", "adopted": False},
                lambda argv: (
                    self.assertEqual(argv[0], "forget"),
                    self.assertIn("--json", argv),
                    self.assertIn("example/app", argv),
                ),
            ),
            (
                "ci_on",
                "ci_on",
                {"target": "example/app"},
                {"schema": 1, "ok": True, "repo": "example/app", "blockers": [], "warnings": []},
                lambda argv: (
                    self.assertEqual(argv[0], "on"),
                    self.assertIn("--json", argv),
                    self.assertIn("example/app", argv),
                ),
            ),
            (
                "ci_off",
                "ci_off",
                {"target": "example/app"},
                {"schema": 1, "ok": True, "repo": "example/app"},
                lambda argv: (
                    self.assertEqual(argv[0], "off"),
                    self.assertIn("--json", argv),
                    self.assertIn("example/app", argv),
                ),
            ),
            (
                "ci_budget_read",
                "ci_budget",
                {},
                {"schema": 1, "ok": True, "live": False, "budget": 10, "big_cap": 8},
                lambda argv: self.assertEqual(argv, ["budget", "--json"]),
            ),
            (
                "ci_budget_reset",
                "ci_budget",
                {"reset": True},
                {"schema": 1, "ok": True, "live": False, "budget": 10, "big_cap": 8},
                lambda argv: (
                    self.assertEqual(argv[0], "budget"),
                    self.assertIn("--reset", argv),
                    self.assertIn("--json", argv),
                ),
            ),
            (
                "ci_budget_set",
                "ci_budget",
                {"budget": 12, "big_cap": 8},
                {"schema": 1, "ok": True, "live": True, "budget": 12, "big_cap": 8},
                lambda argv: (
                    self.assertEqual(argv[0], "budget"),
                    self.assertIn("12", argv),
                    self.assertIn(("--big-cap", "8"), list(zip(argv, argv[1:]))),
                    self.assertIn("--json", argv),
                ),
            ),
            (
                "ci_pause",
                "ci_pause_resume",
                {"action": "pause"},
                {"schema": 1, "ok": True, "paused": True},
                lambda argv: self.assertEqual(argv, ["pause", "--json"]),
            ),
            (
                "ci_resume",
                "ci_pause_resume",
                {"action": "resume"},
                {"schema": 1, "ok": True, "paused": False},
                lambda argv: self.assertEqual(argv, ["resume", "--json"]),
            ),
        ]

        for label, tool_name, arguments, stub_payload, check_argv in cases:
            with self.subTest(case=label):
                if self.log_path.exists():
                    self.log_path.unlink()
                requests = [
                    {
                        "jsonrpc": "2.0",
                        "id": 1,
                        "method": "tools/call",
                        "params": {"name": tool_name, "arguments": arguments},
                    },
                    {"jsonrpc": "2.0", "id": 2, "method": "ping"},
                ]
                responses, _ = self._run_mcp_batch(
                    requests,
                    framing="content-length",
                    behavior={"rc": 0, "payload": stub_payload},
                )
                self.assertEqual([r.get("id") for r in responses], [1, 2])
                self.assertEqual(responses[1].get("result"), {})

                structured = self._assert_tool_payload(responses[0], expect_ok=True)
                for key, val in stub_payload.items():
                    self.assertEqual(structured.get(key), val)

                calls = self._stub_calls()
                self.assertEqual(len(calls), 1)
                self.assertTrue(
                    calls[0]["stdin_is_devnull"],
                    f"{label}: child stdin must be subprocess.DEVNULL",
                )
                self.assertEqual(calls[0]["stdin_data"], "")
                check_argv(calls[0]["argv"])

    def test_utf8_content_length_byte_count_and_cli_error(self) -> None:
        err_payload = {
            "schema": 1,
            "ok": False,
            "error": "gate not running \u2014 start with ci-runner up",
        }
        responses, raw = self._run_mcp_batch(
            [
                {
                    "jsonrpc": "2.0",
                    "id": 7,
                    "method": "tools/call",
                    "params": {"name": "ci_on", "arguments": {"target": "example/app"}},
                }
            ],
            framing="content-length",
            behavior={"rc": 1, "payload": err_payload},
        )
        self.assertIn(b"\xe2\x80\x94", raw)
        structured = self._assert_tool_payload(responses[0], expect_ok=False)
        self.assertIn("gate not running", structured.get("error", ""))

    def test_rejects_unknown_tools_and_invalid_arguments(self) -> None:
        invalid_cases = [
            ("unknown_tool", "nonexistent_tool", {}),
            ("cli_only_unlock", "unlock", {}),
            ("cli_only_redeploy", "redeploy", {"yes": True}),
            ("bad_adopt_action", "ci_adopt", {"target": "example/app", "action": "purge"}),
            ("missing_adopt_target", "ci_adopt", {"action": "adopt"}),
            ("missing_on_target", "ci_on", {}),
            ("missing_off_target", "ci_off", {"target": ""}),
            ("bad_pause_action", "ci_pause_resume", {"action": "drain"}),
            ("missing_pause_action", "ci_pause_resume", {}),
        ]

        for label, tool_name, arguments in invalid_cases:
            with self.subTest(case=label):
                if self.log_path.exists():
                    self.log_path.unlink()
                responses, _ = self._run_mcp_batch(
                    [
                        {
                            "jsonrpc": "2.0",
                            "id": 1,
                            "method": "tools/call",
                            "params": {"name": tool_name, "arguments": arguments},
                        }
                    ],
                    framing="ndjson",
                )
                self.assertEqual(len(responses), 1)
                resp = responses[0]
                if "error" in resp:
                    self.assertIsInstance(resp["error"], dict)
                else:
                    self._assert_tool_payload(resp, expect_ok=False)
                self.assertEqual(
                    self._stub_calls(),
                    [],
                    f"{label}: invalid tool/args must not invoke ci-runner",
                )


if __name__ == "__main__":
    unittest.main()
