"""Contract checks for the post-update runner. No network or model required."""

import importlib.util
import json
from pathlib import Path
from types import SimpleNamespace
import subprocess
import tempfile
import unittest
from unittest.mock import patch

SCRIPT = Path(__file__).with_name("post-update.py")
spec = importlib.util.spec_from_file_location("post_update", SCRIPT)
runner = importlib.util.module_from_spec(spec)
spec.loader.exec_module(runner)
SHA = "a" * 40
DIGEST = "b" * 64
RUN = "00000000-0000-4000-8000-000000000001"


class PostUpdate(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name)
        self.script = self.root / SCRIPT.name
        self.script.write_bytes(SCRIPT.read_bytes())
        self.inventory = self.root / "post-update"
        self.inventory.mkdir()
        for name in runner.REQUIRED:
            self.manifest(name)
        self.driver = self.root / "driver"
        self.receipt()

    def manifest(self, name):
        data = dict(id=name, tests=[dict(package="./internal/example", name="TestExample")])
        (self.inventory / (name + ".json")).write_text(json.dumps(data))

    def receipt(self, change=None, code=0):
        self.driver.write_text("""#!/usr/bin/env python3
import json, os, sys
scenario, revision, run_id = sys.argv[1:]
data = dict(scenario=scenario, revision=revision, run_id=run_id,
            digest=os.environ["CREWSHIP_POST_UPDATE_DIGEST"], mode="live", status="PASS",
            detail="not-for-report")
data.update(%r)
print(json.dumps(data))
sys.exit(%d)
""" % (change or {}, code))
        self.driver.chmod(0o700)

    def invoke(self, *args, driver=True):
        cmd = ["python3", str(self.script), "--revision", SHA, "--run-id", RUN,
               "--digest", DIGEST, *args]
        if driver:
            cmd.extend(["--driver", str(self.driver)])
        result = subprocess.run(cmd, capture_output=True, text=True)
        self.assertNotIn("not-for-report", result.stdout + result.stderr)
        report = json.loads(result.stdout)
        self.assertEqual(result.returncode, report["code"])
        self.assertEqual(report["commit"], SHA)
        self.assertEqual(report["digest"], DIGEST)
        self.assertEqual(report["run_id"], RUN)
        return report

    def test_complete_and_extension(self):
        self.manifest("extra")
        output = self.root / "result.json"
        report = self.invoke("--release", "--output", str(output))
        self.assertEqual(report, json.loads(output.read_text()))
        self.assertEqual(report["status"], "PASS")
        self.assertEqual([x["id"] for x in report["checks"]], [*runner.REQUIRED, "extra"])

    def test_missing_and_renamed(self):
        (self.inventory / "chat.json").unlink()
        (self.inventory / "skills.json").unlink()
        self.manifest("renamed")
        report = self.invoke("--release")
        self.assertEqual(report["status"], "BLOCKED")
        self.assertEqual([c["id"] for c in report["checks"] if c["status"] == "BLOCKED"],
                         ["chat", "skills"])

    def test_no_driver(self):
        report = self.invoke("--release", driver=False)
        self.assertEqual(report["status"], "BLOCKED")
        self.assertTrue(all(c["status"] == "BLOCKED" for c in report["checks"]))

    def test_receipt_identity_and_mode(self):
        for key in ("scenario", "revision", "digest", "run_id", "mode", "status"):
            with self.subTest(key=key):
                self.receipt({key: "isolated"})
                self.assertEqual(self.invoke("--scenario", "chat")["status"], "FAIL")

    def test_exit_must_agree(self):
        for status, code in runner.CODES.items():
            self.receipt({"status": status}, code)
            self.assertEqual(self.invoke("--scenario", "chat")["status"], status)
        self.receipt(code=3)
        self.assertEqual(self.invoke("--scenario", "chat")["status"], "FAIL")

    def test_exact_executions(self):
        pkg = "./internal/example"
        def check(actions):
            lines = [json.dumps(dict(Package=runner.MODULE + pkg[1:], Test=name, Action=action))
                     for name, action in actions + [("", "pass")]]
            result = subprocess.CompletedProcess([], 0, stdout="\n".join(lines))
            return runner.go_status(result, pkg, ["TestExpected"])
        self.assertEqual(check([]), "FAIL")
        self.assertEqual(check([("TestOther", "run"), ("TestOther", "pass")]), "FAIL")
        self.assertEqual(check([("TestExpected", "pass")]), "FAIL")
        self.assertEqual(check([("TestExpected", "run"), ("TestExpected", "skip")]), "SKIP")
        both = [("TestExpected", "run"), ("TestExpected", "pass")]
        self.assertEqual(check(both), "PASS")
        self.assertEqual(check(both + [("TestExpected/sub", "skip")]), "SKIP")

    def test_clean_checkout(self):
        repo = self.root / "repo"
        repo.mkdir()

        def git(*args):
            return subprocess.check_output(["git", *args], cwd=repo, text=True).strip()

        git("init", "-q")
        tracked = repo / "tracked"
        tracked.write_text("before")
        git("add", "tracked")
        git("-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid",
            "commit", "-qm", "fixture", "--no-gpg-sign")
        head = git("rev-parse", "HEAD")
        with patch.object(runner, "ROOT", repo):
            self.assertTrue(runner.clean_checkout(head))
            self.assertFalse(runner.clean_checkout(SHA))
            nested = repo / "nested"
            nested.mkdir()
            extra = nested / "untracked"
            def change_during_test(packages):
                extra.touch()
                return "PASS"

            args = SimpleNamespace(scenario=None, release=False, driver=None, require_all=True,
                                   revision=head, digest=None, run_id=RUN)
            with patch.object(runner, "INVENTORY", self.inventory), \
                    patch.object(runner, "isolated", side_effect=change_during_test) as execute:
                report = runner.run(args)
                self.assertEqual(execute.call_count, len(runner.REQUIRED))
                self.assertEqual(report["status"], "BLOCKED")
                self.assertTrue(all(c["status"] == "BLOCKED" for c in report["checks"]))
                execute.reset_mock()
                self.assertEqual(runner.run(args)["status"], "BLOCKED")
                execute.assert_not_called()

            self.assertFalse(runner.clean_checkout(head))
            extra.unlink()
            tracked.write_text("after")
            self.assertFalse(runner.clean_checkout(head))
            git("add", "tracked")
            self.assertFalse(runner.clean_checkout(head))

    def test_real_go_renamed_test(self):
        (self.root / "go.mod").write_text("module " + runner.MODULE + "\n\ngo 1.22\n")
        package = self.root / "internal/example"
        package.mkdir(parents=True)
        (package / "example_test.go").write_text(
            'package example\nimport "testing"\nfunc TestPresent(t *testing.T) {}\n')
        with patch.object(runner, "ROOT", self.root):
            self.assertEqual(runner.isolated({"./internal/example": ["TestPresent"]}), "PASS")
            self.assertEqual(runner.isolated({"./internal/example": ["TestRemoved"]}), "FAIL")


if __name__ == "__main__":
    unittest.main()
