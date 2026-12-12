"""Contract tests for ci-gate v2 schema, launcher, and workflow pinning."""

import json
import os
import re
import subprocess
import tempfile
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
USES_RE = re.compile(r"^\s*-?\s*uses:\s*([^\s#]+)")
SHA_PIN_RE = re.compile(r"^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+(?:/[A-Za-z0-9_.-]+)*@[0-9a-f]{40}$")


class V2ContractsTest(unittest.TestCase):
    def test_status_v2_schema_valid(self):
        schema_path = ROOT / "status.v2.schema.json"
        data = json.loads(schema_path.read_text(encoding="utf-8"))
        self.assertEqual(data["properties"]["schema_version"]["const"], 2)
        for key in (
            "schema_version",
            "generated_at",
            "paused",
            "slots",
            "label_aliases",
            "pods",
            "queue",
            "budget",
            "host",
            "owners",
            "registry_cache",
        ):
            self.assertIn(key, data["required"])

    def test_bin_launcher_refuses_network_on_unlock_and_logs_stderr(self):
        with tempfile.TemporaryDirectory() as tmp:
            env = os.environ.copy()
            env["XDG_DATA_HOME"] = tmp
            env["CI_GATE_DOWNLOAD_URL"] = "https://example.invalid/ci-gate"
            proc = subprocess.run(
                ["sh", str(ROOT / "bin" / "ci-gate"), "unlock", "--stdin"],
                input=b"",
                capture_output=True,
                env=env,
                check=False,
            )
            self.assertNotEqual(proc.returncode, 0)
            self.assertEqual(proc.stdout, b"")
            self.assertIn(b"refusing network fetch during unlock", proc.stderr)

    def test_github_workflows_pin_actions_to_40_hex_sha(self):
        workflows_dir = ROOT / ".github" / "workflows"
        for wf in sorted(workflows_dir.glob("*.yml")):
            text = wf.read_text(encoding="utf-8")
            for lineno, line in enumerate(text.splitlines(), 1):
                match = USES_RE.match(line)
                if not match:
                    continue
                ref = match.group(1)
                if ref.startswith("./"):
                    continue
                self.assertRegex(
                    ref,
                    SHA_PIN_RE,
                    f"{wf.name}:{lineno} uses unpinned action reference",
                )


if __name__ == "__main__":
    unittest.main()
