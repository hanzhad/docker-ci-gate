import json
import os
import pathlib
import subprocess
import sys
import tempfile
import unittest

ROOT = pathlib.Path(__file__).resolve().parents[1]
PLUGIN_DIR = ROOT / "plugin"
INSTALL_PY = ROOT / "scripts" / "install.py"
SCAN_PY = ROOT / "scripts" / "scan.py"
README_PATH = ROOT / "README.md"
AGENTS_PATH = ROOT / "AGENTS.md"

ALLOW_TOOLS = ("ci_status", "ci_list")
ASK_TOOLS = ("ci_adopt", "ci_on", "ci_off", "ci_budget", "ci_pause_resume")
CLI_ONLY_COMMANDS = ("unlock", "redeploy", "install", "build", "seed")


def _read_utf8_lf(path: pathlib.Path) -> str:
    raw = path.read_bytes()
    if raw.startswith(b"\xef\xbb\xbf"):
        raise AssertionError(f"{path} has UTF-8 BOM")
    if b"\r" in raw:
        raise AssertionError(f"{path} contains CR line endings")
    return raw.decode("utf-8")


def _parse_frontmatter(text: str) -> tuple[dict[str, str], str]:
    lines = text.splitlines()
    if len(lines) < 3 or lines[0] != "---":
        raise AssertionError("SKILL.md missing opening YAML frontmatter")
    end_idx = None
    for idx in range(1, len(lines)):
        if lines[idx] == "---":
            end_idx = idx
            break
    if end_idx is None:
        raise AssertionError("SKILL.md missing closing YAML frontmatter")
    meta: dict[str, str] = {}
    for line in lines[1:end_idx]:
        if ":" in line and not line.startswith(" "):
            key, val = line.split(":", 1)
            meta[key.strip()] = val.strip().strip("'\"")
    body = "\n".join(lines[end_idx + 1 :])
    return meta, body


class BundleFilesTests(unittest.TestCase):
    def test_plugin_bundle_files_exist_with_utf8_lf(self):
        required = (
            PLUGIN_DIR / "plugin.json",
            PLUGIN_DIR / "README.md",
            PLUGIN_DIR / "mcp_config.json",
            PLUGIN_DIR / "skills" / "docker-ci-gate" / "SKILL.md",
        )
        for path in required:
            with self.subTest(path=str(path.relative_to(ROOT))):
                self.assertTrue(path.is_file(), f"missing bundle file: {path}")
                text = _read_utf8_lf(path)
                self.assertTrue(text.strip(), f"empty bundle file: {path}")

    def test_plugin_json_and_mcp_config_valid(self):
        plugin_data = json.loads(_read_utf8_lf(PLUGIN_DIR / "plugin.json"))
        self.assertIsInstance(plugin_data, dict)
        self.assertIn("docker-ci-gate", str(plugin_data.get("name", "")))
        self.assertTrue(plugin_data.get("version"))
        self.assertTrue(plugin_data.get("description"))

        mcp_data = json.loads(_read_utf8_lf(PLUGIN_DIR / "mcp_config.json"))
        self.assertIsInstance(mcp_data, dict)
        servers = mcp_data.get("mcpServers")
        self.assertIsInstance(servers, dict)
        self.assertGreater(len(servers), 0)
        for name, cfg in servers.items():
            with self.subTest(server=name):
                self.assertIsInstance(cfg.get("command"), str)
                self.assertTrue(cfg["command"])
                args = cfg.get("args")
                self.assertIsInstance(args, list)
                self.assertTrue(all(isinstance(a, str) for a in args))
                self.assertTrue(
                    any("mcp" in a for a in args),
                    f"server {name} args should invoke mcp: {args}",
                )

    def test_skill_frontmatter_and_boundaries(self):
        skill_text = _read_utf8_lf(
            PLUGIN_DIR / "skills" / "docker-ci-gate" / "SKILL.md"
        )
        meta, body = _parse_frontmatter(skill_text)
        self.assertEqual(meta.get("name"), "docker-ci-gate")
        self.assertTrue(meta.get("description"))

        plugin_readme = _read_utf8_lf(PLUGIN_DIR / "README.md")
        combined = f"{body}\n{plugin_readme}"
        for tool in ALLOW_TOOLS + ASK_TOOLS:
            self.assertIn(tool, combined)
        for cmd in CLI_ONLY_COMMANDS:
            self.assertIn(cmd, combined)

    def test_scan_py_zero_findings_on_deliverables(self):
        targets = ("plugin", "scripts/install.py", "README.md", "AGENTS.md")
        for rel in targets:
            path = ROOT / rel
            with self.subTest(target=rel):
                self.assertTrue(path.exists(), f"missing target: {rel}")
                proc = subprocess.run(
                    [sys.executable, "-B", str(SCAN_PY), "--tree", str(path)],
                    cwd=str(ROOT),
                    stdin=subprocess.DEVNULL,
                    capture_output=True,
                    text=True,
                )
                self.assertEqual(proc.returncode, 0, proc.stdout + proc.stderr)
                self.assertIn("findings: 0", proc.stdout)


class InstallScriptTests(unittest.TestCase):
    def _run_install(
        self, args: list[str], extra_env: dict[str, str] | None = None
    ) -> subprocess.CompletedProcess[str]:
        self.assertTrue(INSTALL_PY.is_file(), "scripts/install.py missing")
        _read_utf8_lf(INSTALL_PY)
        env = os.environ.copy()
        env["PYTHONDONTWRITEBYTECODE"] = "1"
        if extra_env:
            env.update(extra_env)
        return subprocess.run(
            [sys.executable, "-B", str(INSTALL_PY), *args],
            cwd=str(ROOT),
            env=env,
            stdin=subprocess.DEVNULL,
            capture_output=True,
            text=True,
        )

    def test_local_install_drift_and_config_preservation(self):
        with tempfile.TemporaryDirectory() as tmp:
            target = pathlib.Path(tmp) / "gemini"
            config_dir = target / "config"
            config_dir.mkdir(parents=True)
            config_file = config_dir / "config.json"
            original_cfg = '{"sentinel": "café", "keep": 1}\n'.encode("utf-8")
            config_file.write_bytes(original_cfg)

            dry = self._run_install(
                ["local", "--target", str(target), "--dry-run", "--json"]
            )
            self.assertEqual(dry.returncode, 0, dry.stdout + dry.stderr)
            self.assertFalse(
                (target / "config" / "plugins" / "docker-ci-gate").exists()
            )

            res = self._run_install(
                ["local", "--target", str(target), "--yes", "--json"]
            )
            self.assertEqual(res.returncode, 0, res.stdout + res.stderr)
            payload = json.loads(res.stdout)
            self.assertTrue(payload.get("ok"))
            self.assertEqual(payload.get("mode"), "local")
            self.assertIsNone(payload.get("host"))
            self.assertGreater(len(payload.get("changed", [])), 0)
            self.assertIsInstance(payload.get("removed"), list)
            self.assertIsInstance(payload.get("snippets"), dict)
            self.assertEqual(config_file.read_bytes(), original_cfg)

            installed_dir = target / "config" / "plugins" / "docker-ci-gate"
            for rel in (
                "plugin.json",
                "README.md",
                "mcp_config.json",
                "skills/docker-ci-gate/SKILL.md",
            ):
                synced = installed_dir / rel
                self.assertTrue(synced.is_file(), f"missing synced file: {synced}")
                _read_utf8_lf(synced)

            check_ok = self._run_install(
                ["local", "--target", str(target), "--check", "--json"]
            )
            self.assertEqual(check_ok.returncode, 0, check_ok.stdout + check_ok.stderr)
            check_payload = json.loads(check_ok.stdout)
            self.assertEqual(check_payload.get("changed"), [])

            (installed_dir / "README.md").write_text(
                "drifted\n", encoding="utf-8", newline="\n"
            )
            check_drift = self._run_install(
                ["local", "--target", str(target), "--check", "--json"]
            )
            self.assertEqual(check_drift.returncode, 1, check_drift.stdout)

    def test_ssh_install_renders_batchmode_command(self):
        with tempfile.TemporaryDirectory() as tmp:
            target = pathlib.Path(tmp) / "gemini"
            res = self._run_install(
                [
                    "--ssh",
                    "dev-engine",
                    "--remote-bin",
                    "ci-runner",
                    "--target",
                    str(target),
                    "--yes",
                    "--json",
                ]
            )
            self.assertEqual(res.returncode, 0, res.stdout + res.stderr)
            payload = json.loads(res.stdout)
            self.assertTrue(payload.get("ok"))
            self.assertEqual(payload.get("mode"), "ssh")
            self.assertEqual(payload.get("host"), "dev-engine")

            mcp_path = (
                target / "config" / "plugins" / "docker-ci-gate" / "mcp_config.json"
            )
            mcp_cfg = json.loads(_read_utf8_lf(mcp_path))
            servers = mcp_cfg["mcpServers"]
            expected_args = [
                "-T",
                "-o",
                "BatchMode=yes",
                "dev-engine",
                "ci-runner",
                "mcp",
            ]
            self.assertTrue(
                any(
                    entry.get("command") == "ssh"
                    and entry.get("args") == expected_args
                    for entry in servers.values()
                ),
                f"expected ssh BatchMode args in {servers}",
            )

            check_ok = self._run_install(
                [
                    "--ssh",
                    "dev-engine",
                    "--remote-bin",
                    "ci-runner",
                    "--target",
                    str(target),
                    "--check",
                    "--json",
                ]
            )
            self.assertEqual(check_ok.returncode, 0, check_ok.stdout + check_ok.stderr)

    def test_invalid_ssh_hostname_rejected(self):
        invalid_hosts = ("-oProxyCommand=id", "bad host", "host;rm", "../etc", "")
        with tempfile.TemporaryDirectory() as tmp:
            for idx, host in enumerate(invalid_hosts):
                with self.subTest(host=host):
                    target = pathlib.Path(tmp) / f"case_{idx}"
                    res = self._run_install(
                        ["--ssh", host, "--target", str(target), "--yes", "--json"]
                    )
                    self.assertNotEqual(res.returncode, 0)
                    self.assertFalse(
                        (target / "config" / "plugins" / "docker-ci-gate").exists()
                    )

    def test_clients_claude_cursor_all_and_non_ascii_preservation(self):
        with tempfile.TemporaryDirectory() as tmp:
            root_tmp = pathlib.Path(tmp)
            home = root_tmp / "home"
            home.mkdir()
            target = root_tmp / "gemini"
            claude_path = home / ".claude.json"
            cursor_dir = home / ".cursor"
            cursor_dir.mkdir()
            cursor_path = cursor_dir / "mcp.json"

            non_ascii_key = "/home/user/café"
            seed = {
                "mcpServers": {"other": {"command": "echo", "args": ["ok"]}},
                "projects": {non_ascii_key: {"enabled": True}},
            }
            seed_text = json.dumps(seed, indent=2, ensure_ascii=False) + "\n"
            claude_path.write_bytes(seed_text.encode("utf-8"))
            cursor_path.write_bytes(seed_text.encode("utf-8"))
            env = {"HOME": str(home), "USERPROFILE": str(home)}

            for client, cfg_path in (("claude", claude_path), ("cursor", cursor_path)):
                with self.subTest(client=client):
                    res = self._run_install(
                        [
                            "local",
                            "--client",
                            client,
                            "--target",
                            str(target),
                            "--yes",
                            "--json",
                        ],
                        extra_env=env,
                    )
                    self.assertEqual(res.returncode, 0, res.stdout + res.stderr)
                    data = json.loads(_read_utf8_lf(cfg_path))
                    self.assertIn("other", data["mcpServers"])
                    added = [k for k in data["mcpServers"] if k != "other"]
                    self.assertEqual(len(added), 1)
                    self.assertIn(non_ascii_key, data["projects"])

            # Ensure antigravity target is synced and literal UTF-8 non-ASCII key
            # is present alongside the up-to-date docker-ci-gate entry.
            sync_all = self._run_install(
                ["local", "--client", "all", "--target", str(target), "--yes", "--json"],
                extra_env=env,
            )
            self.assertEqual(sync_all.returncode, 0, sync_all.stdout + sync_all.stderr)
            for cfg_path in (claude_path, cursor_path):
                parsed = json.loads(_read_utf8_lf(cfg_path))
                self.assertIn(non_ascii_key, parsed["projects"])
                cfg_path.write_bytes(
                    (json.dumps(parsed, indent=2, ensure_ascii=False) + "\n").encode(
                        "utf-8"
                    )
                )

            check_all = self._run_install(
                ["local", "--client", "all", "--target", str(target), "--check", "--json"],
                extra_env=env,
            )
            self.assertEqual(check_all.returncode, 0, check_all.stdout + check_all.stderr)

            reinstall_all = self._run_install(
                ["local", "--client", "all", "--target", str(target), "--yes", "--json"],
                extra_env=env,
            )
            self.assertEqual(
                reinstall_all.returncode, 0, reinstall_all.stdout + reinstall_all.stderr
            )
            for cfg_path in (claude_path, cursor_path):
                raw = _read_utf8_lf(cfg_path)
                self.assertIn(non_ascii_key, raw)
                self.assertIn(non_ascii_key, json.loads(raw)["projects"])

    def test_cursor_requires_explicit_consent_before_writing(self):
        with tempfile.TemporaryDirectory() as tmp:
            root_tmp = pathlib.Path(tmp)
            home = root_tmp / "home"
            home.mkdir()
            target = root_tmp / "gemini"
            cursor_path = home / ".cursor" / "mcp.json"
            env = {"HOME": str(home), "USERPROFILE": str(home)}

            res = self._run_install(
                ["local", "--client", "cursor", "--target", str(target), "--json"],
                extra_env=env,
            )
            self.assertEqual(res.returncode, 0, res.stdout + res.stderr)
            payload = json.loads(res.stdout)
            self.assertTrue(payload.get("ok"))
            self.assertIn("cursor", payload.get("snippets", {}))
            self.assertTrue(payload["snippets"]["cursor"])
            self.assertFalse(cursor_path.exists())
            changed = payload.get("changed", [])
            self.assertFalse(
                any(".cursor" in str(entry) for entry in changed),
                f"unexpected cursor write in changed={changed}",
            )


class DocsContractTests(unittest.TestCase):
    def test_readme_covers_three_layer_standard(self):
        text = _read_utf8_lf(README_PATH)
        for heading in ("Linux / VPS", "macOS", "Windows via SSH"):
            self.assertIn(heading, text)
        for token in (
            "scripts/install.py",
            "--ssh",
            "Antigravity",
            "Claude Code",
            "Cursor",
            "mcpServers",
            "--json",
            "allow",
            "ask",
        ):
            self.assertIn(token, text)
        for cli_cmd in ("status", "list", "adopt", "on", "off", "budget", "pause", "resume"):
            self.assertIn(cli_cmd, text)
        for item in ALLOW_TOOLS + ASK_TOOLS + CLI_ONLY_COMMANDS:
            self.assertIn(item, text)

    def test_agents_md_covers_verification_and_boundaries(self):
        text = _read_utf8_lf(AGENTS_PATH)
        for token in (
            "unittest",
            "scan.py",
            "ASD-STE100",
            "scripts/install.py",
            "plugin/",
        ):
            self.assertIn(token, text)
        for cmd in CLI_ONLY_COMMANDS:
            self.assertIn(cmd, text)


if __name__ == "__main__":
    unittest.main()
