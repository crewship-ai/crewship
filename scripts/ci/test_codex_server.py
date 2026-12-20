"""Offline contract checks. These never qualify a released image."""
import copy
from email.message import Message
import io
import json
import os
from pathlib import Path
import subprocess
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

    def test_rendered_compose_before_owner_request(self):
        # Render the two files used by the manual check. Only daemon-assigned
        # IDs, image defaults and the Docker inspect envelope are simulated.
        root = Path(__file__).resolve().parents[2]
        reference = c.SERVER + "a"*64
        env = dict(PATH=os.environ["PATH"], HOME=os.environ["HOME"], CREWSHIP_SERVER_IMAGE=reference,
                   NEXTAUTH_SECRET="fixture", ENCRYPTION_KEY="fixture")
        raw = subprocess.check_output(["docker", "compose", "--env-file", os.devnull, "-p", "codex-acceptance",
                                       "-f", "docker/docker-compose.prod.yml", "-f", "scripts/ci/codex-server.compose.yml",
                                       "config", "--format", "json"], env=env, cwd=root)
        spec = json.loads(raw)
        records = {}
        for name, net in spec["networks"].items():
            labels = {"com.docker.compose.project": spec["name"], "com.docker.compose.network": name}
            records["network", name] = dict(Name=net["name"], Id="id-" + name, Internal=net["internal"],
                                            Driver=net.get("driver", "bridge"), Labels=labels, Containers={})
        for service, cfg in spec["services"].items():
            name = cfg["container_name"]
            cid = "id-" + name
            base = dict(Env=["PATH=/bin"])
            if service == "crewship":
                base.update(User="crewship", Entrypoint=["crewship-entrypoint"])
                base["Env"].append("CREWSHIP_BOLT_PATH=/data/state.db")
            image = dict(Id="image-" + name, Config=base, RepoDigests=[cfg["image"]])
            records["image", cfg["image"]] = image
            labels = {"com.docker.compose.project": spec["name"], "com.docker.compose.service": service}
            config = dict(base, Labels=labels, Image=cfg["image"],
                          Env=base["Env"] + [f"{k}={v}" for k, v in cfg["environment"].items()])
            mounts = [dict(Type=m["type"], Destination=m["target"], Source=m["source"],
                           Name=spec["volumes"].get(m["source"], {}).get("name"), RW=not m.get("read_only"))
                      for m in cfg["volumes"]]
            networks = {}
            for key in cfg["networks"]:
                net = records["network", key]
                endpoint = name + "-" + key
                net["Containers"][cid] = dict(EndpointID=endpoint)
                networks[key] = dict(NetworkID=net["Id"], EndpointID=endpoint, Aliases=[service])
            ports = {str(m["target"]) + "/tcp": [dict(HostIp=m["host_ip"], HostPort=str(m["published"]))]
                     for m in cfg.get("ports", [])}
            records["container", name] = dict(Config=config, State=dict(Running=True, StartedAt="first"), Id=cid,
                                               Name="/" + name, HostConfig={}, Mounts=mounts, Image=image["Id"],
                                               NetworkSettings=dict(Ports=ports, Networks=networks))

        def docker(kind, action, name, *args):
            if kind == "context":
                return "unix:///fixture"
            self.assertEqual(action, "inspect")
            return json.dumps([current[kind, name]])

        current = records
        with patch.object(c, "docker", side_effect=docker), patch.object(c, "check_process"):
            self.assertEqual(c.inspect_target(reference, "hash")["project"], "codex-acceptance")
            for change in ("project", "volume", "volume-type", "volume-ro", "container-provider",
                           "storage-provider", "state-provider", "override", "extra", "missing", "internal",
                           "peer", "proxy-project", "alias", "socket", "image", "proxy-env", "network-id"):
                with self.subTest(change=change), tempfile.TemporaryDirectory() as home:
                    current = copy.deepcopy(records)
                    server = current["container", "crewship"]
                    proxy = current["container", "crewship-docker-proxy"]
                    front = server["NetworkSettings"]["Networks"]
                    internal = current["network", "crewship-internal"]
                    if change == "project":
                        server["Config"]["Labels"]["com.docker.compose.project"] = "other"
                    elif change == "volume":
                        server["Mounts"][0]["Name"] = "other"
                    elif change == "volume-type":
                        server["Mounts"][0]["Type"] = "bind"
                    elif change == "volume-ro":
                        server["Mounts"][0]["RW"] = False
                    elif change.endswith("-provider"):
                        key = "CREWSHIP_" + change.upper().replace("-", "_")
                        values = server["Config"]["Env"]
                        values[values.index(key + "=" + spec["services"]["crewship"]["environment"][key])] = key + "=other"
                    elif change == "override":
                        server["Config"]["Env"].append("CREWSHIP_CODEX_SANDBOX_MODE=danger-full-access")
                    elif change == "extra":
                        front["other"] = {}
                    elif change == "missing":
                        del front["crewship-agents"]
                    elif change == "internal":
                        internal["Internal"] = False
                    elif change == "peer":
                        internal["Containers"]["other"] = {}
                    elif change == "proxy-project":
                        proxy["Config"]["Labels"]["com.docker.compose.project"] = "other"
                    elif change == "alias":
                        proxy["NetworkSettings"]["Networks"]["crewship-internal"]["Aliases"] = []
                    elif change == "socket":
                        proxy["Mounts"][0]["RW"] = True
                    elif change == "image":
                        proxy["Image"] = "other"
                    elif change == "proxy-env":
                        proxy["Config"]["Env"].append("COMMIT=1")
                    elif change == "network-id":
                        front["crewship-internal"]["NetworkID"] = "other"
                    args = ["probe", "--workspace", "ws", "--crew", "crew", "--output", home + "/result",
                            "--image", reference]
                    with patch("sys.argv", args), patch.dict(os.environ, {"CREWSHIP_TOKEN": "fixture"}, clear=True), \
                            patch.object(c, "verify_signature"), patch.object(c, "image_binary", return_value="hash"), \
                            patch.object(c, "request") as request, patch("sys.stderr"):
                        self.assertEqual(c.main(), 1)
                        request.assert_not_called()
                        self.assertEqual(json.loads(Path(home, "result").read_text())["phase"], "preflight")


if __name__ == "__main__":
    unittest.main()
