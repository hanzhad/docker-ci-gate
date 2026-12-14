import json
import os
import pathlib
import subprocess
import tempfile
import unittest

ROOT = pathlib.Path(__file__).resolve().parents[1]
CI_RUNNER = ROOT / "ci-runner.sh"
STATUS_SCHEMA = ROOT / "status.schema.json"

STUB_PREAMBLE = r'''
docker() {
  local a="$*"
  local interactive=0
  local x
  for x in "$@"; do
    case "$x" in
      --interactive|-i) interactive=1 ;;
    esac
  done
  printf 'docker %s\n' "$a" >> "$CALLS"
  local stdin_data=""
  if [ "$interactive" = 1 ]; then
    stdin_data=$(cat)
  fi
  case "${1:-}" in
    inspect)
      [ "${GATE_STATE:-absent}" = absent ] && return 1
      case "$a" in
        *State.Status*)
          printf '%s\n' "$GATE_STATE"
          ;;
        *Config.Env*)
          printf 'BUDGET=%s\nBIG_CAP=%s\nBIG_COST=4\nLITTLE_COST=2\nDEFER=0\nHOST_TAG=box\nGATE_COMMIT=%s\n' \
            "${BOOT_BUDGET:-12}" "${BOOT_BIG_CAP:-6}" "${GATE_COMMIT_ENV:-abc1234}"
          ;;
      esac
      return 0
      ;;
    ps)
      local filter_slug=""
      for x in "$@"; do
        case "$x" in
          label=ci-runner.gate=*)
            filter_slug=${x#label=ci-runner.gate=}
            ;;
        esac
      done
      if [ -n "$filter_slug" ] && [ -f "$RUNNER_COUNTS_DIR/$filter_slug" ]; then
        cat "$RUNNER_COUNTS_DIR/$filter_slug"
      fi
      return 0
      ;;
    exec)
      [ "${GATE_STATE:-absent}" = running ] || return 1
      case "$a" in
        *"touch /run/gate/paused"*)
          : > "$GATEFS/paused"
          ;;
        *"rm -f /run/gate/paused"*)
          rm -f "$GATEFS/paused"
          ;;
        *"test -e /run/gate/paused"*)
          [ -e "$GATEFS/paused" ]
          return $?
          ;;
        *"test -s /run/gate/pat"*)
          [ "${GATE_LOCKED:-0}" = 0 ]
          return $?
          ;;
        *"cat /run/gate/pat.expiry"*)
          [ "${GATE_LOCKED:-0}" = 0 ] && printf '2026-12-01\n'
          ;;
        *"pat.d/*"*)
          printf 'acme (2026-12-02) '
          ;;
        *"tee /run/gate/budget"*)
          printf '%s\n' "$stdin_data" > "$GATEFS/budget"
          ;;
        *"rm -f /run/gate/budget"*)
          rm -f "$GATEFS/budget"
          ;;
        *"cat /run/gate/budget"*)
          [ -s "$GATEFS/budget" ] && cat "$GATEFS/budget"
          ;;
        *"cat /run/gate/status.json"*)
          [ -f "$GATEFS/status.json" ] && cat "$GATEFS/status.json"
          ;;
        *"tee /run/gate/repos"*)
          printf '%s\n' "$stdin_data" > "$GATEFS/repos"
          ;;
      esac
      return 0
      ;;
    *)
      return 0
      ;;
  esac
}

gh() {
  printf 'gh %s\n' "$*" >> "$CALLS"
  local repo slug vname val add_t rem_t
  case "${1:-} ${2:-}" in
    "auth status")
      return 0
      ;;
    "variable set")
      vname=${3:-}; repo=""; val=""
      shift 3 2>/dev/null || shift $#
      while [ $# -gt 0 ]; do
        case "$1" in
          --repo) repo=${2:-}; shift 2 ;;
          --body) val=${2:-}; shift 2 ;;
          *) shift ;;
        esac
      done
      slug=$(printf '%s' "$repo" | tr '/[:upper:]' '-[:lower:]')
      printf '%s\n' "$val" > "$GHREG/var-$vname-$slug"
      return 0
      ;;
    "variable get")
      vname=${3:-}; repo=""
      shift 3 2>/dev/null || shift $#
      while [ $# -gt 0 ]; do
        case "$1" in
          --repo) repo=${2:-}; shift 2 ;;
          *) shift ;;
        esac
      done
      slug=$(printf '%s' "$repo" | tr '/[:upper:]' '-[:lower:]')
      if [ -f "$GHREG/var-$vname-$slug" ]; then
        cat "$GHREG/var-$vname-$slug"
        return 0
      fi
      return 1
      ;;
    "repo view")
      printf '{"visibility":"%s","isArchived":%s}\n' "${VIS:-PRIVATE}" "${ARCH:-false}"
      return 0
      ;;
    "repo edit")
      repo=${3:-}; add_t=""; rem_t=""
      shift 3 2>/dev/null || shift $#
      while [ $# -gt 0 ]; do
        case "$1" in
          --add-topic) add_t=${2:-}; shift 2 ;;
          --remove-topic) rem_t=${2:-}; shift 2 ;;
          *) shift ;;
        esac
      done
      if [ "$add_t" = ci-local ] && [ -n "$repo" ]; then
        touch "$GHREG/repos"
        grep -qxF "$repo" "$GHREG/repos" || printf '%s\n' "$repo" >> "$GHREG/repos"
      fi
      if [ "$rem_t" = ci-local ] && [ -n "$repo" ] && [ -f "$GHREG/repos" ]; then
        grep -vxF "$repo" "$GHREG/repos" > "$GHREG/repos.tmp" || true
        mv "$GHREG/repos.tmp" "$GHREG/repos"
      fi
      return 0
      ;;
    "repo list")
      local has_cold=0 x
      for x in "$@"; do
        case "$x" in
          ci-local-cold) has_cold=1 ;;
        esac
      done
      [ "$has_cold" = 1 ] && return 0
      [ -f "$GHREG/repos" ] && cat "$GHREG/repos"
      return 0
      ;;
    "api user/orgs")
      return 0
      ;;
    "api user")
      printf '%s\n' "${ACCOUNT:-hanzhad}"
      return 0
      ;;
  esac
  case "$*" in
    *"/contents/.github/workflows"*)
      printf '.github/workflows/ci.yml\n'
      return 0
      ;;
    *"/contents/.github/workflows/ci.yml"*)
      printf '%s' "$CLEAN_WORKFLOW_B64"
      return 0
      ;;
    *"/actions/runners"*)
      printf '{"runners":[{"name":"r1","status":"online","busy":false,"labels":[{"name":"local-docker"}]}]}\n'
      return 0
      ;;
  esac
  return 0
}

export -f docker gh
'''


class CiRunnerJsonTests(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.root = pathlib.Path(self.tmp.name)
        self.home = self.root / "home"
        self.state = self.root / "state"
        self.work = self.root / "work"
        self.ghreg = self.root / "gh"
        self.gatefs = self.root / "gatefs"
        self.runner_counts = self.root / "runner-counts"
        self.empty = self.root / "empty"
        self.calls = self.root / "calls.log"
        for d in (
            self.home,
            self.state,
            self.work,
            self.ghreg,
            self.gatefs,
            self.runner_counts,
            self.empty,
        ):
            d.mkdir(parents=True, exist_ok=True)
        self.calls.write_text("", encoding="utf-8")
        self.set_registry(["hanzhad/demo", "hanzhad/other"])
        self.env_overrides = {
            "HOME": str(self.home),
            "CI_RUNNER_STATE_DIR": str(self.state),
            "CI_RUNNER_WORK_ROOT": str(self.work),
            "CALLS": str(self.calls),
            "GHREG": str(self.ghreg),
            "GATEFS": str(self.gatefs),
            "RUNNER_COUNTS_DIR": str(self.runner_counts),
            "GATE_STATE": "running",
            "GATE_LOCKED": "0",
            "BOOT_BUDGET": "12",
            "BOOT_BIG_CAP": "6",
            "GATE_COMMIT_ENV": "abc1234",
            "VIS": "PRIVATE",
            "ARCH": "false",
            "ACCOUNT": "hanzhad",
            # Base64 for minimal clean workflow reading vars.CI_RUNNER
            "CLEAN_WORKFLOW_B64": (
                "am9iczoKICB0ZXN0OgogICAgcnVucy1vbjogJHt7IHZhcnMuQ0lfUlVOTkVS"
                "ID09ICcxJyAmJiAnbG9jYWwtZG9ja2VyJyB8fCAndWJ1bnR1LWxhdGVzdCcg"
                "fX0KICAgIHN0ZXBzOgogICAgICAtIHJ1bjogZWNobyBvaw=="
            ),
        }

    def tearDown(self):
        self.tmp.cleanup()

    @staticmethod
    def slug(repo):
        return repo.replace("/", "-").lower()

    def set_registry(self, repos):
        content = "\n".join(repos) + ("\n" if repos else "")
        (self.ghreg / "repos").write_text(content, encoding="utf-8")

    def set_var(self, name, repo, value):
        path = self.ghreg / f"var-{name}-{self.slug(repo)}"
        path.write_text(f"{value}\n", encoding="utf-8")

    def get_var(self, name, repo):
        path = self.ghreg / f"var-{name}-{self.slug(repo)}"
        if not path.is_file():
            return None
        return path.read_text(encoding="utf-8").strip()

    def set_runner_names(self, repo, names):
        path = self.runner_counts / self.slug(repo)
        path.write_text("\n".join(names) + ("\n" if names else ""), encoding="utf-8")

    def write_gate_status(self):
        payload = {
            "schema": 1,
            "ts": "2026-11-05T00:00:00Z",
            "locked": False,
            "paused": False,
            "repos": ["hanzhad/demo", "hanzhad/other"],
            "queue": [],
            "busy": 0,
            "used": 0,
            "budget": 12,
            "big_used": 0,
            "big_cap": 6,
            "class_costs": {"big": 4, "little": 2},
            "memory_available_mb": 8000,
            "memory_floor_mb": 2048,
            "load": 0.5,
            "load_ceiling": 7,
            "waiting": None,
            "commit": "abc1234",
        }
        (self.gatefs / "status.json").write_text(
            json.dumps(payload), encoding="utf-8"
        )
        return payload

    def make_checkout(self, name, url):
        repo_dir = self.root / name
        repo_dir.mkdir(parents=True, exist_ok=True)
        subprocess.run(
            ["git", "init", "-q", str(repo_dir)],
            check=True,
            stdin=subprocess.DEVNULL,
        )
        subprocess.run(
            ["git", "-C", str(repo_dir), "remote", "add", "origin", url],
            check=True,
            stdin=subprocess.DEVNULL,
        )
        return repo_dir

    def run_cli(self, *args, cwd=None, extra_env=None):
        env = os.environ.copy()
        env.update(self.env_overrides)
        if extra_env:
            env.update(extra_env)
        script = (
            STUB_PREAMBLE
            + '\ncd "$TEST_CWD" && exec bash "$CI_RUNNER_BIN" "$@"\n'
        )
        env["TEST_CWD"] = str(cwd or self.empty)
        env["CI_RUNNER_BIN"] = str(CI_RUNNER)
        return subprocess.run(
            ["bash", "-c", script, "ci-runner-test", *args],
            env=env,
            capture_output=True,
            text=True,
            encoding="utf-8",
            stdin=subprocess.DEVNULL,
            timeout=15,
        )

    def parse_json_ok(self, proc):
        self.assertEqual(
            proc.returncode,
            0,
            f"expected exit 0, got {proc.returncode}; stdout={proc.stdout!r}; stderr={proc.stderr!r}",
        )
        try:
            return json.loads(proc.stdout)
        except json.JSONDecodeError as exc:
            self.fail(
                f"stdout was not valid JSON: {exc}; stdout={proc.stdout!r}; stderr={proc.stderr!r}"
            )

    def read_calls(self):
        return self.calls.read_text(encoding="utf-8").splitlines()

    # ── list --json ────────────────────────────────────────────────────────────

    def test_list_json_running_gate(self):
        self.set_registry(["hanzhad/demo", "hanzhad/other", "hanzhad/unset"])
        self.set_var("CI_RUNNER", "hanzhad/demo", "1")
        self.set_var("CI_RUNNER", "hanzhad/other", "0")
        self.set_runner_names("hanzhad/demo", ["r1", "r2"])

        proc = self.run_cli("list", "--json")
        data = self.parse_json_ok(proc)

        self.assertEqual(data["schema"], 1)
        self.assertIsInstance(data["gate"], dict)
        self.assertEqual(data["gate"]["state"], "running")
        self.assertIsInstance(data["repositories"], list)

        by_repo = {entry["repo"]: entry for entry in data["repositories"]}
        self.assertEqual(
            set(by_repo.keys()),
            {"hanzhad/demo", "hanzhad/other", "hanzhad/unset"},
        )
        self.assertIn(by_repo["hanzhad/demo"]["ci_runner"], ("1", 1))
        self.assertEqual(by_repo["hanzhad/demo"]["runners"], 2)
        self.assertIn(by_repo["hanzhad/other"]["ci_runner"], ("0", 0))
        self.assertEqual(by_repo["hanzhad/other"]["runners"], 0)
        self.assertIsNone(by_repo["hanzhad/unset"]["ci_runner"])
        self.assertEqual(by_repo["hanzhad/unset"]["runners"], 0)

    def test_list_json_absent_gate(self):
        self.set_var("CI_RUNNER", "hanzhad/demo", "1")
        proc = self.run_cli("list", "--json", extra_env={"GATE_STATE": "absent"})
        data = self.parse_json_ok(proc)

        self.assertEqual(data["schema"], 1)
        self.assertIsInstance(data["gate"], dict)
        self.assertEqual(data["gate"]["state"], "absent")
        self.assertEqual(len(data["repositories"]), 2)

    # ── budget --json ──────────────────────────────────────────────────────────

    def test_budget_read_boot_and_live_json(self):
        proc = self.run_cli("budget", "--json")
        data = self.parse_json_ok(proc)

        self.assertEqual(data["schema"], 1)
        self.assertTrue(data["ok"])
        self.assertFalse(data["live"])
        self.assertEqual(data["budget"], 12)
        self.assertEqual(data["big_cap"], 6)
        self.assertEqual(data["boot_budget"], 12)
        self.assertEqual(data["boot_cap"], 6)

        (self.gatefs / "budget").write_text("18 10\n", encoding="utf-8")
        proc_live = self.run_cli("budget", "--json")
        live_data = self.parse_json_ok(proc_live)

        self.assertEqual(live_data["schema"], 1)
        self.assertTrue(live_data["ok"])
        self.assertTrue(live_data["live"])
        self.assertEqual(live_data["budget"], 18)
        self.assertEqual(live_data["big_cap"], 10)
        self.assertEqual(live_data["boot_budget"], 12)
        self.assertEqual(live_data["boot_cap"], 6)

    def test_budget_set_and_flag_order_json(self):
        proc = self.run_cli("budget", "16", "--big-cap", "8", "--json")
        data = self.parse_json_ok(proc)

        self.assertEqual(data["schema"], 1)
        self.assertTrue(data["ok"])
        self.assertTrue(data["live"])
        self.assertEqual(data["budget"], 16)
        self.assertEqual(data["big_cap"], 8)
        self.assertEqual(data["boot_budget"], 12)
        self.assertEqual(data["boot_cap"], 6)
        self.assertEqual((self.gatefs / "budget").read_text(encoding="utf-8").strip(), "16 8")

        proc_reordered = self.run_cli("budget", "--json", "20", "--big-cap", "10")
        reordered = self.parse_json_ok(proc_reordered)
        self.assertTrue(reordered["ok"])
        self.assertTrue(reordered["live"])
        self.assertEqual(reordered["budget"], 20)
        self.assertEqual(reordered["big_cap"], 10)
        self.assertEqual((self.gatefs / "budget").read_text(encoding="utf-8").strip(), "20 10")

    def test_budget_reset_json(self):
        (self.gatefs / "budget").write_text("16 8\n", encoding="utf-8")
        proc = self.run_cli("budget", "--reset", "--json")
        data = self.parse_json_ok(proc)

        self.assertEqual(data["schema"], 1)
        self.assertTrue(data["ok"])
        self.assertFalse(data["live"])
        self.assertEqual(data["budget"], 12)
        self.assertEqual(data["big_cap"], 6)
        self.assertEqual(data["boot_budget"], 12)
        self.assertEqual(data["boot_cap"], 6)
        self.assertFalse((self.gatefs / "budget").exists())

        (self.gatefs / "budget").write_text("14 7\n", encoding="utf-8")
        proc_reordered = self.run_cli("budget", "--json", "--reset")
        reordered = self.parse_json_ok(proc_reordered)
        self.assertTrue(reordered["ok"])
        self.assertFalse(reordered["live"])
        self.assertFalse((self.gatefs / "budget").exists())

    def test_budget_invalid_cap_and_absent_gate_fail(self):
        proc = self.run_cli("budget", "4", "--big-cap", "8", "--json")
        self.assertNotEqual(proc.returncode, 0)
        self.assertNotEqual(proc.returncode, 127)
        self.assertFalse((self.gatefs / "budget").exists())

        proc_absent = self.run_cli(
            "budget", "--json", extra_env={"GATE_STATE": "absent"}
        )
        self.assertNotEqual(proc_absent.returncode, 0)
        self.assertNotEqual(proc_absent.returncode, 127)

    # ── adopt --json ───────────────────────────────────────────────────────────

    def test_adopt_slug_both_flag_orders_json(self):
        proc1 = self.run_cli("adopt", "hanzhad/newrepo", "--json")
        data1 = self.parse_json_ok(proc1)
        self.assertEqual(data1["schema"], 1)
        self.assertTrue(data1["ok"])
        self.assertEqual(data1["repo"], "hanzhad/newrepo")
        self.assertTrue(data1["adopted"])
        self.assertIsInstance(data1["warnings"], list)

        proc2 = self.run_cli("adopt", "--json", "hanzhad/secondrepo")
        data2 = self.parse_json_ok(proc2)
        self.assertEqual(data2["schema"], 1)
        self.assertTrue(data2["ok"])
        self.assertEqual(data2["repo"], "hanzhad/secondrepo")
        self.assertTrue(data2["adopted"])
        self.assertIsInstance(data2["warnings"], list)

        calls = self.read_calls()
        self.assertTrue(
            any("gh repo edit hanzhad/newrepo --add-topic ci-local" in c for c in calls)
        )
        self.assertTrue(
            any("gh repo edit hanzhad/secondrepo --add-topic ci-local" in c for c in calls)
        )

    def test_adopt_checkout_path_both_flag_orders_json(self):
        co1 = self.make_checkout("co1", "https://github.com/hanzhad/pathone.git")
        co2 = self.make_checkout("co2", "https://github.com/hanzhad/pathtwo.git")

        data1 = self.parse_json_ok(self.run_cli("adopt", str(co1), "--json"))
        self.assertEqual(data1["schema"], 1)
        self.assertTrue(data1["ok"])
        self.assertEqual(data1["repo"], "hanzhad/pathone")
        self.assertTrue(data1["adopted"])

        data2 = self.parse_json_ok(self.run_cli("adopt", "--json", str(co2)))
        self.assertEqual(data2["schema"], 1)
        self.assertTrue(data2["ok"])
        self.assertEqual(data2["repo"], "hanzhad/pathtwo")
        self.assertTrue(data2["adopted"])

    def test_adopt_public_repo_refused(self):
        proc = self.run_cli(
            "adopt", "hanzhad/pubrepo", "--json", extra_env={"VIS": "PUBLIC"}
        )
        self.assertNotEqual(proc.returncode, 0)
        msg = proc.stderr.lower()
        if proc.stdout.strip():
            payload = json.loads(proc.stdout)
            self.assertFalse(payload["ok"])
            msg += " " + str(payload.get("error", "")).lower()
        self.assertIn("public", msg)
        calls = self.read_calls()
        self.assertFalse(any("gh repo edit" in c for c in calls))

    # ── forget --json ──────────────────────────────────────────────────────────

    def test_forget_slug_and_path_both_flag_orders_json(self):
        self.set_registry(["hanzhad/demo", "hanzhad/other", "hanzhad/pathrepo"])
        co = self.make_checkout("co-forget", "https://github.com/hanzhad/pathrepo.git")

        d1 = self.parse_json_ok(self.run_cli("forget", "hanzhad/demo", "--json"))
        self.assertEqual(d1["schema"], 1)
        self.assertTrue(d1["ok"])
        self.assertEqual(d1["repo"], "hanzhad/demo")
        self.assertFalse(d1["adopted"])

        d2 = self.parse_json_ok(self.run_cli("forget", "--json", "hanzhad/other"))
        self.assertEqual(d2["schema"], 1)
        self.assertTrue(d2["ok"])
        self.assertEqual(d2["repo"], "hanzhad/other")
        self.assertFalse(d2["adopted"])

        d3 = self.parse_json_ok(self.run_cli("forget", "--json", str(co)))
        self.assertEqual(d3["schema"], 1)
        self.assertTrue(d3["ok"])
        self.assertEqual(d3["repo"], "hanzhad/pathrepo")
        self.assertFalse(d3["adopted"])

        calls = self.read_calls()
        self.assertTrue(
            any("gh repo edit hanzhad/demo --remove-topic ci-local" in c for c in calls)
        )
        self.assertTrue(
            any("gh repo edit hanzhad/other --remove-topic ci-local" in c for c in calls)
        )

    # ── on / off --json & flag ordering ────────────────────────────────────────

    def test_on_flag_before_target_json(self):
        proc = self.run_cli("on", "--json", "hanzhad/demo")
        data = self.parse_json_ok(proc)

        self.assertEqual(data["schema"], 1)
        self.assertTrue(data["ok"])
        self.assertEqual(data["repo"], "hanzhad/demo")
        self.assertEqual(self.get_var("CI_RUNNER", "hanzhad/demo"), "1")

    def test_off_single_target_both_flag_orders_json(self):
        self.set_var("CI_RUNNER", "hanzhad/demo", "1")
        self.set_var("CI_RUNNER", "hanzhad/other", "1")
        co = self.make_checkout("co-off", "https://github.com/hanzhad/pathrepo.git")
        self.set_var("CI_RUNNER", "hanzhad/pathrepo", "1")

        d1 = self.parse_json_ok(self.run_cli("off", "hanzhad/demo", "--json"))
        self.assertEqual(d1["schema"], 1)
        self.assertTrue(d1["ok"])
        self.assertEqual(d1["repo"], "hanzhad/demo")
        self.assertEqual(self.get_var("CI_RUNNER", "hanzhad/demo"), "0")

        d2 = self.parse_json_ok(self.run_cli("off", "--json", "hanzhad/other"))
        self.assertEqual(d2["schema"], 1)
        self.assertTrue(d2["ok"])
        self.assertEqual(d2["repo"], "hanzhad/other")
        self.assertEqual(self.get_var("CI_RUNNER", "hanzhad/other"), "0")

        d3 = self.parse_json_ok(self.run_cli("off", "--json", str(co)))
        self.assertEqual(d3["schema"], 1)
        self.assertTrue(d3["ok"])
        self.assertEqual(d3["repo"], "hanzhad/pathrepo")
        self.assertEqual(self.get_var("CI_RUNNER", "hanzhad/pathrepo"), "0")

    def test_off_all_both_flag_orders_json(self):
        self.set_registry(["hanzhad/demo", "hanzhad/other"])
        self.set_var("CI_RUNNER", "hanzhad/demo", "1")
        self.set_var("CI_RUNNER", "hanzhad/other", "1")

        d1 = self.parse_json_ok(self.run_cli("off", "--all", "--json"))
        self.assertEqual(d1["schema"], 1)
        self.assertTrue(d1["ok"])
        self.assertIsInstance(d1["results"], list)
        self.assertEqual(
            {entry["repo"] for entry in d1["results"]},
            {"hanzhad/demo", "hanzhad/other"},
        )
        for entry in d1["results"]:
            self.assertTrue(entry.get("ok", True))
        self.assertEqual(self.get_var("CI_RUNNER", "hanzhad/demo"), "0")
        self.assertEqual(self.get_var("CI_RUNNER", "hanzhad/other"), "0")

        self.set_var("CI_RUNNER", "hanzhad/demo", "1")
        d2 = self.parse_json_ok(self.run_cli("off", "--json", "--all"))
        self.assertEqual(d2["schema"], 1)
        self.assertTrue(d2["ok"])
        self.assertEqual(len(d2["results"]), 2)
        self.assertEqual(self.get_var("CI_RUNNER", "hanzhad/demo"), "0")

    # ── pause / resume --json ──────────────────────────────────────────────────

    def test_pause_and_resume_json(self):
        p_data = self.parse_json_ok(self.run_cli("pause", "--json"))
        self.assertEqual(p_data["schema"], 1)
        self.assertTrue(p_data["ok"])
        self.assertTrue(p_data["paused"])
        self.assertTrue((self.gatefs / "paused").exists())

        r_data = self.parse_json_ok(self.run_cli("resume", "--json"))
        self.assertEqual(r_data["schema"], 1)
        self.assertTrue(r_data["ok"])
        self.assertFalse(r_data["paused"])
        self.assertFalse((self.gatefs / "paused").exists())

    def test_pause_and_resume_absent_gate_fail(self):
        p = self.run_cli("pause", "--json", extra_env={"GATE_STATE": "absent"})
        self.assertNotEqual(p.returncode, 0)
        self.assertIn("no gate", (p.stderr + p.stdout).lower())
        r = self.run_cli("resume", "--json", extra_env={"GATE_STATE": "absent"})
        self.assertNotEqual(r.returncode, 0)
        self.assertIn("no gate", (r.stderr + r.stdout).lower())

    # ── status --json (fleet & per-repo slug) ──────────────────────────────────

    def test_status_fleet_json_preserves_schema(self):
        schema_doc = json.loads(STATUS_SCHEMA.read_text(encoding="utf-8"))
        gate_status = self.write_gate_status()
        self.set_var("CI_RUNNER", "hanzhad/demo", "1")
        self.set_var("CI_RUNNER_LABEL_MEGA", "hanzhad/other", "local-docker-mega")

        data = self.parse_json_ok(self.run_cli("status", "--json"))
        self.assertEqual(data["schema"], 1)
        for req_key in schema_doc["required"]:
            self.assertIn(req_key, data)
        for gate_key in schema_doc["properties"]["gate"]["required"]:
            self.assertIn(gate_key, data["gate"])
        self.assertEqual(data["gate"]["state"], "running")
        self.assertFalse(data["gate"]["locked"])
        self.assertFalse(data["gate"]["paused"])
        self.assertEqual(data["gate"]["commit"], "abc1234")
        self.assertEqual(data["gate"]["token_expires"], "2026-12-01")
        self.assertEqual(
            data["gate"]["owner_tokens"],
            [{"owner": "acme", "expires": "2026-12-02"}],
        )
        self.assertEqual(data["status"], gate_status)
        repos = {entry["repo"]: entry for entry in data["repositories"]}
        self.assertEqual(set(repos.keys()), {"hanzhad/demo", "hanzhad/other"})
        self.assertEqual(repos["hanzhad/demo"]["ci_runner"], 1)
        self.assertIsNone(repos["hanzhad/demo"]["mega"])
        self.assertEqual(repos["hanzhad/other"]["mega"], "local-docker-mega")

    def test_status_owner_repo_slug_json_without_checkout(self):
        self.set_var("CI_RUNNER", "hanzhad/demo", "1")
        self.set_var("CI_RUNNER_LABEL", "hanzhad/demo", "local-docker")
        self.set_var("CI_RUNNER_LABEL_MEGA", "hanzhad/demo", "local-docker-mega")
        self.set_var("CI_RUNNER", "hanzhad/other", "0")

        proc1 = self.run_cli("status", "hanzhad/demo", "--json", cwd=self.empty)
        d1 = self.parse_json_ok(proc1)
        self.assertEqual(d1["schema"], 1)
        self.assertEqual(d1["repo"], "hanzhad/demo")
        self.assertIn(d1["ci_runner"], ("1", 1))
        self.assertEqual(d1["label"], "local-docker")
        self.assertEqual(d1["mega"], "local-docker-mega")
        self.assertNotIn("workflows", proc1.stderr.lower())

        proc2 = self.run_cli("status", "--json", "hanzhad/other", cwd=self.empty)
        d2 = self.parse_json_ok(proc2)
        self.assertEqual(d2["schema"], 1)
        self.assertEqual(d2["repo"], "hanzhad/other")
        self.assertIn(d2["ci_runner"], ("0", 0))
        self.assertIn("label", d2)
        self.assertIsNone(d2["mega"])

    def test_status_checkout_path_json(self):
        co = self.make_checkout("co-status", "https://github.com/hanzhad/demo.git")
        self.set_var("CI_RUNNER", "hanzhad/demo", "1")
        self.set_var("CI_RUNNER_LABEL", "hanzhad/demo", "local-docker")

        d1 = self.parse_json_ok(self.run_cli("status", str(co), "--json"))
        self.assertEqual(d1["schema"], 1)
        self.assertEqual(d1["repo"], "hanzhad/demo")
        self.assertIn(d1["ci_runner"], ("1", 1))
        self.assertEqual(d1["label"], "local-docker")
        self.assertIsNone(d1["mega"])

        d2 = self.parse_json_ok(self.run_cli("status", "--json", str(co)))
        self.assertEqual(d2["schema"], 1)
        self.assertEqual(d2["repo"], "hanzhad/demo")

    def test_adopt_invalid_target_prints_json_error_on_stdout(self):
        proc = self.run_cli("adopt", "not-a-path", "--json")
        self.assertNotEqual(proc.returncode, 0)
        self.assertTrue(proc.stdout.strip(), f"expected JSON error on stdout; stderr={proc.stderr!r}")
        payload = json.loads(proc.stdout)
        self.assertFalse(payload["ok"])
        self.assertIsInstance(payload.get("error"), str)
        self.assertTrue(payload["error"])

    def test_missing_target_and_status_invalid_target_print_json_error_on_stdout(self):
        proc_adopt = self.run_cli("adopt", "--json")
        self.assertNotEqual(proc_adopt.returncode, 0)
        self.assertTrue(proc_adopt.stdout.strip(), f"expected JSON error on stdout; stderr={proc_adopt.stderr!r}")
        adopt_payload = json.loads(proc_adopt.stdout)
        self.assertFalse(adopt_payload["ok"])
        self.assertIsInstance(adopt_payload.get("error"), str)
        self.assertTrue(adopt_payload["error"])

        proc_status = self.run_cli("status", "not-a-path", "--json")
        self.assertNotEqual(proc_status.returncode, 0)
        self.assertTrue(proc_status.stdout.strip(), f"expected JSON error on stdout; stderr={proc_status.stderr!r}")
        status_payload = json.loads(proc_status.stdout)
        self.assertFalse(status_payload["ok"])
        self.assertIsInstance(status_payload.get("error"), str)
        self.assertTrue(status_payload["error"])


if __name__ == "__main__":
    unittest.main()
