"""Offline regression checks. No Docker daemon or server needed."""

from contextlib import closing
from copy import deepcopy
import io
import json
from pathlib import Path
import sqlite3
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


class RetryFixture(unittest.TestCase):
    def test_bootstrap_uses_private_throwaway_config(self):
        with tempfile.TemporaryDirectory() as temp, patch.object(probe.urllib.request, "build_opener") as http:
            path = Path(temp)
            url = "http://127.0.0.1:9999"
            (path / "manifest.json").write_text(json.dumps(dict(port=9999, data_dir=str(path / "data"))))
            (path / "data").mkdir()
            (path / "data/bootstrap-token").write_text("a" * 64 + "\n")
            http.return_value.open.return_value = io.BytesIO(b'{"workspace_id":"ws","cli_token":"fixture"}')
            with patch.dict(probe.os.environ, CREWSHIP_SERVER=url):
                probe.bootstrap(path)
            req = http.return_value.open.call_args.args[0]
            self.assertEqual(req.full_url, url + "/api/v1/bootstrap")
            self.assertEqual(json.loads(req.data)["setup_token"], "a" * 64)
            self.assertNotIn("a" * 64, str(req.header_items()))
            config = path / "cli-config.yaml"
            self.assertEqual(config.stat().st_mode & 0o777, 0o600)
            self.assertEqual(json.loads(config.read_text()), dict(server=url, workspace="ws", token="fixture"))
            with patch.dict(probe.os.environ, CREWSHIP_SERVER=url + "0"), self.assertRaises(ValueError):
                probe.bootstrap(path)
            http.return_value.open.assert_called_once()

    def test_only_status_and_fixed_stage_leave_cli(self):
        for status, detail, stage in (
            (502, "preparing the crew container image failed: trigger provisioning:", "enqueue"),
            (502, "preparing the crew container image failed:", "provision"),
            (502, "starting the crew container failed:", "container-start"),
            (502, "the crew container did not come up", "running-check"),
            (503, "no container runtime is configured", "runtime"),
            (500, "unknown", "api"),
        ):
            with self.subTest(stage=stage):
                body = dict(error=dict(status=status, detail=detail + " private", exit_code=7))
                raw = "Starting crew…\n" + json.dumps(body, indent=2)
                self.assertEqual(probe.diagnostic(raw.encode()), f"stage={stage} http={status}")
        for raw in (b"private", b'{"error":{"status":"private"}}', b'{"error":{"status":600}}'):
            self.assertEqual(probe.diagnostic(raw), "stage=cli http=unknown")

    def test_crew_start_clipped_cli_detail(self):
        # CheckError reads 4096 bytes of replyError's compact JSON. When
        # that is incomplete, the CLI keeps those bytes as error.detail.
        for prefix, stage in (
            ("preparing the crew container image failed: provisioning crew fixture failed: "
             "provision: building feature image: docker build failed for ", "docker-build"),
            ("preparing the crew container image failed: trigger provisioning: ", "enqueue"),
            ("preparing the crew container image failed: ", "provision"),
            ("starting the crew container failed: ", "container-start"),
            ("unrecognized error mentioning starting the crew container failed: ", "api"),
        ):
            with self.subTest(stage=stage):
                body = json.dumps({"error": prefix + "private" * 800}, separators=(",", ":"))
                detail = body.encode()[:4096].decode()
                with self.assertRaises(json.JSONDecodeError):
                    json.loads(detail)
                envelope = dict(error=dict(status=502, exit_code=7, detail=detail,
                                           message="API error (502): " + detail))
                raw = "Starting crew…\n" + json.dumps(envelope, indent=2)
                self.assertEqual(probe.diagnostic(raw.encode()), f"stage={stage} http=502 source=body-prefix")

    def test_adapter_evidence(self):
        image = "sha256:" + "a" * 64
        verified = json.dumps(dict(adapterBinaries=["claude"], adapterReleasePolicy={"claude": "2.1.346"}))
        with tempfile.TemporaryDirectory() as temp:
            path = Path(temp)
            (path / "data").mkdir()
            with closing(sqlite3.connect(path / "data/crewship.db")) as db:
                db.execute("CREATE TABLE crews(id,slug,deleted_at,devcontainer_config,cached_image,cached_requirements)")
                db.execute("INSERT INTO crews VALUES ('id','retry',NULL,NULL,?,NULL)", (image,))
                for req, actual, version, ok in (
                    (verified, image, "2.1.346 (Claude Code)", True),
                    (None, image, "2.1.346", False),
                    ('{"adapterBinaries":["claude"]}', image, "2.1.346", False),
                    (verified, image[:-1] + "b", "2.1.346", False),
                    (verified, image, "2.1.338", False),
                ):
                    db.execute("UPDATE crews SET cached_requirements=?", (req,))
                    db.commit()
                    started = dict(crew_id="id", container_id="cid")
                    with self.subTest(req=req, actual=actual, version=version), patch.object(
                            probe, "output", side_effect=[actual, version]) as docker:
                        if ok:
                            probe.verify_image(path, "retry", started)
                            docker.assert_called_with("docker", "exec", "--user", "1001:1001", "cid", "claude", "--version")
                        else:
                            with self.assertRaises(ValueError):
                                probe.verify_image(path, "retry", started)

    def test_cleanup_only_own_reference(self):
        image = "sha256:" + "a" * 64
        cid = "b" * 64
        name = "/crewship-image-ref-" + probe.sha256(f"owner\0{image}".encode()).hexdigest()
        labels = {"crewship.image.reference.instance-id": "owner", "crewship.image.reference.image-id": image}
        ref = dict(Id=cid, Image=image, Name=name, Config=dict(Labels=labels), State=dict(Status="created"))
        with patch.object(probe, "output", side_effect=[cid, json.dumps([ref]), "", ""]) as docker:
            probe.cleanup_references("owner")
            docker.assert_any_call("docker", "rm", cid)
        for changed in (dict(Name="wrong"), dict(State=dict(Status="running")), dict(Config=dict(Labels={}))):
            with patch.object(probe, "output", side_effect=[cid, json.dumps([dict(ref, **changed)])]) as docker:
                with self.assertRaises(ValueError):
                    probe.cleanup_references("owner")
                self.assertEqual(docker.call_count, 2)
