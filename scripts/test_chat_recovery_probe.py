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


class RetryConsent(unittest.TestCase):
    def test_only_chat_opt_in_on_linux_reaches_docker(self):
        script = Path(__file__).with_name("acceptance-chat-recovery-throwaway.sh")
        general = {"CREWSHIP_TEST_DISPOSABLE_DOCKER": "1"}
        chat = {"CREWSHIP_TEST_CHAT_RETRY_DISPOSABLE": "1"}
        for platform, flags, allowed in [
            ("Linux", {}, False), ("Linux", general, False),
            ("Linux", {**general, **chat}, False), ("Darwin", chat, False),
            ("Linux", chat, True),
        ]:
            with self.subTest(platform=platform, flags=flags), tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp)
                marker = root / "called"
                for tool, body in [
                    ("uname", 'echo "$PLATFORM"'),
                    ("docker", 'echo "$1 ${CREWSHIP_TEST_CHAT_RETRY_DISPOSABLE-unset}" > "$HOME/called"; exit 1'),
                ]:
                    (root / tool).write_text("#!/bin/sh\n" + body + "\n")
                    (root / tool).chmod(0o700)
                result = subprocess.run(
                    ["bash", str(script), "--retry-only", "--binary", "/bin/sh",
                     "--evidence", str(root / "evidence")],
                    env=dict(PATH=tmp + ":/usr/bin:/bin", HOME=tmp, PLATFORM=platform, **flags),
                    capture_output=True, text=True, timeout=10,
                )
                self.assertEqual(result.returncode, 1, result.stderr)
                if allowed:
                    self.assertEqual(marker.read_text(), "info unset\n")
                    self.assertIn("docker unavailable", result.stderr)
                else:
                    self.assertFalse(marker.exists())
                    self.assertRegex(result.stderr, "requires a disposable|unexpected general Docker")


class TurnAdmission(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.exit_file = Path(temp.name) / "exit"
        self.snapshot = Path(temp.name) / "original"
        self.page = dict(items=[dict(id="work", session_id="chat"), dict(id="other", session_id="foreign")])
        self.detail = deepcopy(RetryEvidence.original)
        self.detail.update(state="running", state_reason="runtime confirmed",
                           events=[dict(run_id="run", generation=1, to_state="running", reason="runtime confirmed")])
        self.detail["attempts"][0].update(ended_at=None, runtime_end_confirmed_at=None)

    def poll(self):
        with patch.object(probe, "output", side_effect=[json.dumps(self.page), json.dumps(self.detail)]) as cli:
            result = self.poll_without_stub()
            self.assertEqual(cli.call_count, 2)
            return result

    def test_selects_exact_chat_and_saves_single_detail(self):
        self.assertEqual(self.poll(), "work")
        self.assertEqual(json.loads(self.snapshot.read_text()), self.detail)

    def test_duplicate_or_incomplete_list_fails(self):
        self.page["items"].append(self.page["items"][0])
        with self.assertRaisesRegex(SystemExit, "work-list read-failed"):
            self.poll()
        self.page.update(items=[], next_cursor="more")
        with self.assertRaisesRegex(SystemExit, "work-list read-failed"):
            self.poll()

    def test_send_failed_before_work(self):
        self.exit_file.write_text("23")
        self.page["items"].pop(0)
        with self.assertRaisesRegex(SystemExit, "send-failed"):
            self.poll()

    def test_detail_error_suppresses_raw_output(self):
        error = subprocess.CalledProcessError(7, "private command", stderr="private content")
        with patch.object(probe, "output", side_effect=[json.dumps(self.page), error]):
            with self.assertRaisesRegex(SystemExit, "^phase=work-get read-failed exit=7 elapsed=[0-9.]+s$"):
                self.poll_without_stub()

    def poll_without_stub(self):
        return probe.await_turn("cli", "agent", "chat", "since", self.exit_file, self.snapshot)

    def test_terminal_attempt_never_passes(self):
        self.detail["attempts"][0]["ended_at"] = "ended"
        self.assertEqual(probe.start_phase(self.detail, "work", "chat"), "short-run")
        self.detail["events"].clear()
        self.assertEqual(probe.start_phase(self.detail, "work", "chat"), "start-failed")
        with self.assertRaises(SystemExit):
            self.poll()

    def test_history_alone_cannot_confirm_runtime(self):
        self.detail["state"] = "failed"
        self.assertEqual(probe.start_phase(self.detail, "work", "chat"), "short-run")
        self.detail["events"][0]["run_id"] = "another"
        self.assertEqual(probe.start_phase(self.detail, "work", "chat"), "start-failed")
