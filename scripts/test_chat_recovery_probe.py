"""Offline regression checks. No Docker daemon or server needed."""

from copy import deepcopy
import json
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest.mock import patch

import chat_recovery_probe as probe


class RetryEvidence(unittest.TestCase):
    original = dict(id="work", session_id="chat", domain_id="run", attempt_count=1,
                    attempts=[dict(run_id="run", attempt=1, generation=1)])

    def test_same_attempt_after_restart(self):
        for state in ("running", "failed"):
            current = dict(self.original, state=state)
            self.assertEqual(probe.verified_run(current, "work", "chat", self.original), "run")

    def test_identity_change(self):
        for key in ("id", "session_id", "domain_id", "attempt_count", "run_id",
                    "attempt", "generation", "extra_attempt", "replacement_run"):
            with self.subTest(key=key), self.assertRaises(ValueError):
                current = deepcopy(self.original)
                if key == "extra_attempt":
                    current["attempts"] *= 2
                elif key == "replacement_run":
                    current["domain_id"] = current["attempts"][0]["run_id"] = "new"
                elif key in current:
                    current[key] = "changed"
                else:
                    current["attempts"][0][key] = 2
                probe.verified_run(current, "work", "chat", self.original)


class DockerEvidence(unittest.TestCase):
    info = dict(ID="exec", ContainerID="container", Running=True, Pid=42)

    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.sids = Path(temp.name) / "sids"

    def inspect(self, info, top):
        def read(path):
            if path == self.sids:
                return path.read_bytes().decode()
            return "42 (worker) R 1 42 42" if path.parent.name == "42" else "1 (init) S 0 1 1"

        with patch.object(probe, "output", side_effect=[json.dumps(info), top]), patch.object(Path, "read_text", read):
            return probe.runtime_alive("container", "exec", self.sids)

    def test_live_then_ended(self):
        self.assertTrue(self.inspect(self.info, "PID\n1\n42"))
        self.assertFalse(self.inspect(dict(self.info, Running=False, Pid=0), "PID\n1"))

    def test_inspection_failure_is_not_exit(self):
        error = subprocess.CalledProcessError(1, "docker")
        with patch.object(probe, "output", side_effect=error), self.assertRaises(subprocess.CalledProcessError):
            probe.runtime_alive("container", "exec", self.sids)
        with self.assertRaises(subprocess.CalledProcessError):
            self.inspect(dict(self.info, Running=False, Pid=0), error)
        for info, top in [(self.info, "PID\n1"), (self.info, ""), (dict(self.info, ID="other"), "PID\n42"),
                          (dict(self.info, ContainerID="other"), "PID\n42")]:
            with self.subTest(info=info, top=top), self.assertRaises(ValueError):
                self.inspect(info, top)
