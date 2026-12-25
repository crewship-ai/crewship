"""Offline regression for the busy interval in the Docker restart gate."""
from pathlib import Path
import runpy
from types import SimpleNamespace
import unittest
from unittest.mock import patch


observe = runpy.run_path(str(Path(__file__).resolve().parents[1] / "acceptance-fence-restart.py"))["wait_for_pending"]


class FenceRestart(unittest.TestCase):
    def simulate(self, fault=None):
        now = 0.0

        def sleep(seconds):
            nonlocal now
            now += seconds

        def state():
            return "apply_failed" if now < 3 else "pending_idle"

        def docker(*args, **kwargs):
            if fault == "late" and now >= 3:
                sleep(46)
            opened = fault == "direct" and 1 <= now < 2
            return SimpleNamespace(returncode=0 if opened or "sh" in args else 7, stdout="")

        def proxy(*args, **kwargs):
            return "fence-fixture\n200" if fault == "proxy" and 1 <= now < 2 else "denied\n403"

        instance = SimpleNamespace(
            api=lambda *args, **kwargs: {"network_apply_state": state()},
            policy=lambda *args, **kwargs: (4, state()),
        )
        clock = SimpleNamespace(monotonic=lambda: now, sleep=sleep)
        with patch.dict(observe.__globals__, time=clock, docker=docker, proxy_result=proxy):
            observe(instance, "/crews/c", "c", 4, "container", "123", "192.0.2.1")
        self.assertGreaterEqual(now, 3)

    def test_denied_until_pending(self):
        self.simulate()

    def test_brief_opening_between_one_and_two_seconds(self):
        for fault, reason in (("proxy", "policy became usable"), ("direct", "direct HTTP")):
            with self.subTest(fault=fault), self.assertRaisesRegex(RuntimeError, reason):
                self.simulate(fault)

    def test_last_probe_overruns_deadline(self):
        with self.assertRaisesRegex(RuntimeError, "timed out"):
            self.simulate("late")


if __name__ == "__main__":
    unittest.main()
