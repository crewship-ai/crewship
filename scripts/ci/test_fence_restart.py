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

        def check_timeout(timeout):
            self.assertGreater(timeout, 0)
            self.assertLessEqual(timeout, 45 - now)

        def docker(*args, timeout, **kwargs):
            check_timeout(timeout)
            if "sh" in args and fault == "pid" and 1 <= now < 2:
                raise RuntimeError("occupant exited")
            opened = fault == "direct" and 1 <= now < 2
            return SimpleNamespace(returncode=0 if opened or "sh" in args else 7, stdout="")

        def proxy(*args, timeout):
            check_timeout(timeout)
            return "fence-fixture\n200" if fault == "proxy" and 1 <= now < 2 else "denied\n403"

        reads = 0

        def policy(crew_id, *, timeout):
            nonlocal reads
            check_timeout(timeout)
            reads += 1
            if now >= 3 and reads % 2 == 0:
                if fault == "late":
                    sleep(46)
                if fault == "revision":
                    return 5, state()
            return 4, state()

        def api(method, path, *, timeout):
            check_timeout(timeout)
            return {"network_apply_state": state()}

        instance = SimpleNamespace(api=api, policy=policy)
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

    def test_occupant_must_survive_every_poll(self):
        with self.assertRaisesRegex(RuntimeError, "occupant exited"):
            self.simulate("pid")

    def test_revision_changed_during_last_probe(self):
        with self.assertRaisesRegex(RuntimeError, "same revision"):
            self.simulate("revision")

    def test_last_probe_overruns_deadline(self):
        with self.assertRaisesRegex(RuntimeError, "timed out"):
            self.simulate("late")


if __name__ == "__main__":
    unittest.main()
