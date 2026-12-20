"""Offline contract checks. These never qualify a released image."""
import copy
from email.message import Message
import io
import json
import os
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

import codex_server as c


class CodexServerTest(unittest.TestCase):
    def setUp(self):
        self.agent = dict(id="a", slug="control", crew_id="crew", workspace_id="ws",
                          cli_adapter="CLAUDE_CODE", tool_profile="CODING")
        self.event = dict(id="receipt", workspace_id="ws", entry_type="audit.entity_created",
                          payload=dict(action="create", entity_type="AGENT", entity_id="a",
                                       metadata=dict(slug="control")))
        self.info = dict(id="crew", workspace_id="ws", _count=dict(agents=1), codex_readiness=c.READINESS)
        self.reply = dict(code="codex_shell_blocked", error="Codex shell blocked. " + c.REASON,
                          codex_readiness=c.READINESS)
        self.journal = dict(entries=[self.event], count=1, next_cursor="")
        self.roster = [self.agent]
        self.expected_slug = "probe"
        self.posts = 0
        self.after = lambda: None
        self.headers = {"X-Total-Count": "1", "X-Offset": "0"}

    def api(self, path, body=None, **query):
        if body is not None:
            self.assertEqual(path, "agents")
            self.assertEqual(body, dict(crew_id="crew", slug=self.expected_slug, name=self.expected_slug, agent_role="AGENT",
                                        cli_adapter="CODEX_CLI", tool_profile="CODING"))
            self.posts += 1
            self.after()
            return self.reply, {}
        if path == "crews/crew":
            self.assertEqual(query, {"codex_readiness": 1})
            return self.info, {}
        if path == "agents":
            return copy.deepcopy(self.roster), self.headers
        self.assertEqual(path, "journal")
        return copy.deepcopy(self.journal), {}

    def probe(self):
        with patch.object(c.time, "sleep"):
            return c.probe(self.api, "ws", "crew", "probe")

    def test_only_verified_refusal_exits_zero(self):
        target = dict(port=8080, server="fixture", started="first")
        with tempfile.TemporaryDirectory() as home:
            for n, after in enumerate((target, dict(target, started="second"))):
                output = Path(home, str(n))
                args = ["probe", "--workspace", "ws", "--crew", "crew", "--output", str(output),
                        "--image", c.SERVER + "a"*64]
                with patch("sys.argv", args), patch.dict(os.environ, {"CREWSHIP_TOKEN": "fixture"}, clear=True), \
                        patch.object(c, "docker", return_value="unix:///fixture"), patch.object(c, "verify_signature"), \
                        patch.object(c, "image_binary", return_value="hash"), patch("sys.stderr"), \
                        patch.object(c, "inspect_target", side_effect=[target, after]), patch.object(c.time, "sleep"), \
                        patch.object(c, "request", side_effect=lambda *a, **kw: self.api(*a[3:], **kw)), \
                        patch.object(c.secrets, "token_hex", return_value="sample"):
                    self.expected_slug = "codex-check-sample"
                    self.assertEqual(c.main(), n)
                report = json.loads(output.read_text())
                self.assertIs(report["passed"], n == 0)
                self.assertEqual(report["phase"], "save" if n else "save-refused")
                self.assertNotIn("Authorization", output.read_text())

    def test_exact_refusal(self):
        self.assertEqual(self.probe()["code"], "codex_shell_blocked")
        self.assertEqual(self.posts, 1)

    def test_wrong_refusal_or_missing_action(self):
        original = self.reply
        for changes in (dict(code="agent_slug_taken"), dict(error="Codex shell blocked."),
                        dict(codex_readiness={"state": "unknown"}), dict(id="persisted"),
                        dict(codex_readiness={"state": "blocked", "reasons": ["override"]})):
            self.reply = dict(original, **changes)
            with self.assertRaises(c.Failure):
                self.probe()

    def test_old_server_cannot_reach_write(self):
        self.info.pop("codex_readiness")
        with self.assertRaises(c.Failure):
            self.probe()
        self.assertEqual(self.posts, 0)

    def test_missing_evidence(self):
        original = self.journal
        for changes in (dict(entries=[], count=0), dict(next_cursor="more"), dict(count=2),
                        dict(entries=[dict(self.event, workspace_id="other")]),
                        dict(entries=[dict(self.event, entry_type="run.completed")])):
            self.journal = dict(original, **changes)
            with self.assertRaises(c.Failure):
                self.probe()
        self.journal = original
        self.headers["X-Total-Count"] = "2"
        with self.assertRaises(c.Failure):
            self.probe()
        self.assertEqual(self.posts, 0)

    def test_persistence_or_false_completion(self):
        for kind in ("run.completed", "run.started", "exec.command", "audit.entity_created"):
            def add():
                self.journal = dict(entries=[self.event, dict(self.event, id="new", entry_type=kind)], count=2,
                                    next_cursor="")
            self.after = add
            with self.assertRaises(c.Failure):
                self.probe()
            self.journal = dict(entries=[self.event], count=1, next_cursor="")
        self.after = lambda: self.agent.update(slug="probe")
        with self.assertRaises(c.Failure):
            self.probe()

    def test_http_status_is_mandatory(self):
        with patch.object(c.http.client, "HTTPConnection") as conn:
            for status in (200, 201, 302, 401, 403, 409, 500):
                response = io.BytesIO(json.dumps(self.reply).encode())
                response.headers = Message()
                response.headers["Content-Type"] = "application/json"
                response.status = status
                conn.return_value.getresponse.return_value = response
                if status == 409:
                    self.assertEqual(c.request(8080, "ws", "fixture", "agents", {})[0], self.reply)
                else:
                    with self.assertRaises(c.Failure):
                        c.request(8080, "ws", "fixture", "agents", {})

    def test_pid_one_identity_and_bytes(self):
        ids = "1001 1001 1001 1001"
        valid = ["", f"Uid: {ids}\nGid: {ids}", "/usr/local/bin/crewship", "crewship\x00start\x00",
                 "hash  /proc/1/exe"]
        with patch.object(c, "docker", side_effect=valid):
            c.check_process("id", "hash")
        for i, bad in enumerate(["C /bin/busybox", "Uid: 0 0 0 0", "/tmp/crewship", "other", "other"]):
            records = valid.copy()
            records[i] = bad
            with patch.object(c, "docker", side_effect=records), self.assertRaises(c.Failure):
                c.check_process("id", "hash")

    def test_private_reports(self):
        with tempfile.TemporaryDirectory() as home:
            report = Path(home, "private", "proof")
            mask = os.umask(0)
            try:
                with c.private_report(report) as out:
                    out.write("proof")
            finally:
                os.umask(mask)
            self.assertEqual(report.parent.stat().st_mode & 0o777, 0o700)
            self.assertEqual(report.stat().st_mode & 0o777, 0o600)
            with self.assertRaises(FileExistsError), c.private_report(report):
                pass
            report.parent.chmod(0o755)
            with self.assertRaises(c.Failure), c.private_report(report.with_name("next")):
                pass

    def test_signed_digest(self):
        image = c.SERVER + "a"*64
        def signature(digest):
            return json.dumps([{"critical": {"image": {"docker-manifest-digest": "sha256:" + digest}}}])
        with patch.object(c, "execute", return_value=signature("a"*64)) as verify:
            c.verify_signature(image)
            args = verify.call_args.args[0]
            self.assertEqual(args[:2], ["cosign", "verify"])
            self.assertIn("https://token.actions.githubusercontent.com", args)
            self.assertIn(r"workflows/release\.yml@", args[3])
        for response in ("[]", signature("b"*64)):
            with patch.object(c, "execute", return_value=response), self.assertRaises(c.Failure):
                c.verify_signature(image)

    def test_default_named_volumes_are_exact(self):
        image = {"Config": dict(User="crewship", Entrypoint=["crewship-entrypoint"])}
        cfg = dict(image["Config"], User="crewship", Labels={"com.docker.compose.project": "probe"},
                   Env=["CREWSHIP_BOLT_PATH=/data/state.db", "CREWSHIP_LOG_PATH=/var/log/crewship",
                        "DATABASE_URL=file:/data/crewship.db", "CREWSHIP_STORAGE_BASE_PATH=/var/lib/crewship",
                        "DOCKER_HOST=tcp://docker-socket-proxy:2375"])
        mounts = [dict(Destination=dst, Source="/volumes/" + leaf, Type="volume", RW=True,
                       Name="probe_crewship-" + leaf)
                  for dst, leaf in [("/data", "db"), ("/var/lib/crewship", "data"), ("/var/log/crewship", "logs")]]
        server = dict(Config=cfg, Mounts=mounts, HostConfig={})
        c.check_layout(server, image)
        for bad in [dict(Name="other"), dict(Type="bind"), dict(RW=False)]:
            with self.assertRaises(c.Failure):
                c.check_layout(dict(server, Mounts=[dict(mounts[0], **bad)] + mounts[1:]), image)


if __name__ == "__main__":
    unittest.main()
