"""Contract tests only. No green unit test is a live image qualification."""
import copy
import hashlib
import io
import json
import os
import subprocess
import tarfile
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

import codex_server as c


class CodexServerTest(unittest.TestCase):
    def setUp(self):
        self.target = dict(workspace="ws", crew="crew", container="c" * 64, image="sha256:" + "a" * 64,
                           codex="d" * 64, version="0.177.4")
        self.scope = dict(workspace_id="ws", crew_id="crew", agent_id="a")
        meta = dict(self.scope, status="admitted", run_id="run", source="crew_opt_in", mode="danger-full-access",
                    image_id=self.target["image"], artifact_sha256=self.target["codex"], revision_id="rev")
        self.audit = [dict(action="codex.sandbox_preflight", entity_id="run", entity_type="RUN",
                           metadata=json.dumps(meta))]
        launch = dict(sha256=self.target["codex"], image_id=self.target["image"], revision_id="rev",
                      binary="codex", format="static_elf", lock_sha256="b" * 64, version="0.177.4")
        self.journal = [dict(self.scope, trace_id="run", entry_type="exec.command",
                             refs=dict(container_id="c" * 64, chat_id="chat"),
                             payload=dict(phase=phase, adapter="CODEX_CLI", container_id="c" * 12,
                                          managed_launch=launch, exit_code=0)) for phase in ("start", "end")]
        self.journal.append(dict(trace_id="run", entry_type="run.completed"))

    def test_exact_run(self):
        def check(rows, audit):
            return c.admitted("chat", "a", "run", audit, rows, self.target)
        self.assertEqual(check(self.journal, self.audit), [])
        for rows, audit in [(self.journal[:-1], self.audit), (self.journal, []),
                            (self.journal, self.audit * 2), (self.journal[1:], self.audit)]:
            with self.assertRaises(c.Failure):
                check(rows, audit)
        for key, value in [("revision_id", "other"), ("image_id", "other"), ("sha256", ""),
                           ("version", "0.179.0"), ("lock_sha256", "bad")]:
            rows = copy.deepcopy(self.journal)
            rows[0]["payload"]["managed_launch"][key] = value
            with self.assertRaises(c.Failure):
                check(rows, self.audit)
        for code in (None, False, 1, "0"):
            self.journal[1]["payload"]["exit_code"] = code
            with self.assertRaises(c.Failure):
                check(self.journal, self.audit)

    def test_flat_function_name_is_the_advertised_string(self):
        for kind, name in (("shell", "exec_command"), ("artifact", "mcp__crewship-routines__artifact_create")):
            item = c.Responses(kind, {}, "nonce").next_item(
                dict(input=[{"content": "nonce"}], tools=[dict(type="function", name=name)]))
            self.assertEqual(item["name"], name)

    def test_native_discovery_required(self):
        model = c.Responses("artifact", {"slug": "demo"}, "nonce")
        body = dict(input=[{"content": "nonce"}], tools=[dict(type="function", name="exec_command")])
        with self.assertRaises(c.Failure):
            model.next_item(body)
        body["tools"].append(dict(type="namespace", name="mcp__crewship_routines",
                                  tools=[dict(type="function", name="artifact_create")]))
        item = model.next_item(body)
        self.assertEqual(item["namespace"], "mcp__crewship_routines")
        self.assertEqual(item["name"], "artifact_create")
        with self.assertRaises(c.Failure):
            model.next_item(dict(input=[dict(type="function_call_output", call_id="other", output="DONE")]))
        reply = model.next_item(dict(input=[dict(type="function_call_output", call_id=item["call_id"], output="ok")]))
        self.assertEqual(reply["type"], "message")

    def test_text_or_shell_cannot_substitute_for_mcp(self):
        call = dict(type="tool_call", tool_id="t", tool_name="crewship-routines.artifact_create",
                    metadata=dict(codex_tool=True, transport="mcp", mcp_server=c.MCP, mcp_tool=c.TOOL))
        result = dict(type="tool_result", tool_id="t", content="receipt",
                      metadata=dict(codex_tool=True, outcome="completed", is_error=False))
        span = dict(kind="mcp_tool", name="MCP", run_id="r", status="ok", attributes=dict(outcome="completed"))
        def check(parts):
            return c.tool_result(parts, [span], "artifact", "r")
        self.assertEqual(check([call, result]), "receipt")
        for parts in [[dict(type="text", content="receipt")], [result, call],
                      [dict(call, tool_name="shell"), result], [call, dict(result, tool_id="other")],
                      [call, result, dict(call, tool_name="shell")]]:
            with self.assertRaises(c.Failure):
                check(parts)
        result["metadata"]["is_error"] = True
        with self.assertRaises(c.Failure):
            check([call, result])

    def test_explicit_shell_exit_and_span(self):
        parts = [dict(type="tool_call", tool_id="t", tool_name="shell",
                      metadata=dict(codex_tool=True, input={"command": "/bin/bash -lc 'ls -1 /tmp/probe'"})),
                 dict(type="tool_result", tool_id="t", content="hidden",
                      metadata=dict(codex_tool=True, outcome="completed", is_error=False, exit_code=0))]
        span = dict(kind="bash", name="shell", run_id="r", status="ok",
                    attributes=dict(outcome="completed", exit_code="0"))
        self.assertEqual(c.tool_result(parts, [span], "shell", "r", "ls -1 /tmp/probe"), "hidden")
        with self.assertRaises(c.Failure):
            c.tool_result(parts, [span], "shell", "r", "echo hidden")
        for attrs in [span["attributes"], parts[1]["metadata"]]:
            code = attrs.pop("exit_code")
            with self.assertRaises(c.Failure):
                c.tool_result(parts, [span], "shell", "r", "ls -1 /tmp/probe")
            attrs["exit_code"] = code

    def test_egress_requires_fresh_policy_decisions(self):
        rows = [dict(self.scope, id=h, trace_id="run", actor_type="sidecar", entry_type="network.egress",
                     payload=dict(host=h + ":443", method="CONNECT", status_code=code, denied=blocked))
                for h, code, blocked in [("yes", 200, False), ("no", 403, True)]]
        def check(before):
            c.check_network(rows, before, self.target, "a", "yes", "no", "run")
        check(set())
        with self.assertRaises(c.Failure):
            check({"yes"})
        for field in ("agent_id", "trace_id"):
            value = rows[0].pop(field)
            with self.assertRaises(c.Failure):
                check(set())
            rows[0][field] = "other"
            with self.assertRaises(c.Failure):
                check(set())
            rows[0][field] = value
        rows.append(rows[0])
        with self.assertRaises(c.Failure):
            check(set())
        rows.pop()
        rows[1]["payload"]["denied"] = False
        with self.assertRaises(c.Failure):
            check(set())

    def test_private_draft_bound_to_owner_chat(self):
        args = dict(name="demo", slug="demo", entrypoint="index.html", files=[{"content": "nonce"}])
        snapshot = dict(name="demo", slug="demo", page_id="p", origin=dict(chat_id="chat", agent_id="a"),
                        latest_version=1, shared_version=0, can_share=True, manifest=dict(args, version=1))
        saved = json.dumps(dict(page_id="p", slug="demo", version=1))
        receipt = json.dumps(dict(content=[dict(type="text", text=saved)]))
        c.check_draft(snapshot, receipt, args, "chat", "a")
        for key, value in [("page_id", "other"), ("origin", None), ("shared_version", 1),
                           ("shared_version", None), ("can_share", False),
                           ("manifest", dict(args, files=[], version=1))]:
            with self.assertRaises(c.Failure):
                c.check_draft(dict(snapshot, **{key: value}), receipt, args, "chat", "a")

    def test_reuse_and_upgrade(self):
        old = dict(layout="managed", data="vol", server="old", image="image", crew="crew",
                   workspace="ws", agent="agent", anchor="shell", nonce="a"*24, case="baseline",
                   signature_verified=True, server_sha256="b"*64, allowed_host="allowed",
                   phase="complete", passed=True, model="local-responses", version="0.177.4",
                   codex_sha256="d"*64, egress_ids=["one", "two"], private_page_id="page",
                   runs={kind: kind for kind in c.KINDS},
                   evidence={kind: dict(chat=kind, journal_ids=[kind]) for kind in c.KINDS})
        new = dict(old, server="new", case="reuse", nonce="b"*24)
        c.continuity(old, new)
        c.continuity(old, dict(new, case="upgrade", image="next"))
        for change in [dict(server="old"), dict(data="empty"), dict(layout="default"), dict(case="upgrade"),
                       dict(nonce=old["nonce"]), dict(model="live-login-requested"), dict(codex_sha256="a"*64)]:
            with self.assertRaises(c.Failure):
                c.continuity(old, dict(new, **change))
        for change in [dict(passed=False), dict(passed=1), dict(phase="artifact:chat"), dict(runs={}),
                       dict(signature_verified=False), dict(server_sha256="c"*64),
                       dict(egress_ids=[]), dict(private_page_id=""), dict(anchor="other"), dict(evidence={})]:
            with self.assertRaises(c.Failure):
                c.continuity(dict(old, **change), new)
        with patch.object(c, "verify_signature"), self.assertRaises(c.Failure):
            c.verify_previous(lambda *args: [], old, new)
        # A retained transcript alone cannot substitute for old journal evidence.
        history = [dict(role="user", session_id="shell", content=old["nonce"]),
                   dict(role="assistant", run_id="shell", session_id="shell", content="DONE")]
        old.update(runtime="c"*64, runtime_image="sha256:" + "a"*64)
        with patch.object(c, "verify_signature"), self.assertRaisesRegex(c.Failure, "receipts missing"):
            c.verify_previous(lambda cmd, *args: history if cmd == "chat" else [], old, new)

    def test_history_is_read_back(self):
        old = dict(anchor="chat", nonce="marker", runs={"shell": "run"})
        message = dict(session_id="chat", role="user", content="Probe marker.")
        reply = dict(session_id="chat", role="assistant", run_id="run", content="DONE")
        c.verify_history([message, reply], old)
        for history in [[], [message], [reply], [message, dict(reply, run_id="other")],
                        [dict(message, session_id="other"), reply], [dict(message, content="other"), reply]]:
            with self.assertRaises(c.Failure):
                c.verify_history(history, old)

    def test_provider_separation(self):
        local = dict(cli_adapter="CODEX_CLI", tool_profile="CODING", llm_model="openai_compat/gpt-5-mini")
        live = dict(local, llm_model="gpt-5-mini",
                    pays_with=dict(login=dict(provider="OPENAI", mode="subscription")))
        c.provider_mode(local, False)
        c.provider_mode(live, True)
        for agent, login in [(live, False), (local, True), (dict(local, pays_with=live["pays_with"]), False)]:
            with self.assertRaises(c.Failure):
                c.provider_mode(agent, login)

    def test_unavailable_runtime_is_failure_without_secret_output(self):
        with tempfile.TemporaryDirectory() as home:
            output = Path(home, "report")
            argv = ["probe", "--layout", "default", "--case", "baseline", "--output", str(output),
                    "--codex-archive", "missing", "--fixture-port", "1234", "--image", c.SERVER + "a"*64, "--container", "b"*64,
                    "--codex-sha256", "d"*64, "--crew", "crew", "--workspace", "ws", "--agent", "a",
                    "--allowed-host", "example.com", "--version", "0.177.4"]
            with patch("sys.argv", argv), patch.object(c, "approved_codex", return_value=("0.177.4", "d"*64)), \
                    patch.object(c, "verify_signature"), patch.object(c, "docker", side_effect=OSError("sensitive")), \
                    patch("sys.stderr") as stderr:
                self.assertEqual(c.main(), 1)
                self.assertNotIn("sensitive", str(stderr.mock_calls))
            self.assertFalse(json.loads(output.read_text())["passed"])
            output.unlink()
            def negative(opts, report, home):
                report.update(phase="default:managed-refused", denied_run="run")
            with patch("sys.argv", argv), patch.object(c, "run", side_effect=negative):
                self.assertEqual(c.main(), 3)
                self.assertFalse(json.loads(output.read_text())["passed"])


    def test_refusal_is_specific_and_fresh(self):
        failure = subprocess.CompletedProcess([], 1, stderr="managed launch: server UID 1001 collides with agent/sidecar UID")
        meta = json.loads(self.audit[0]["metadata"])
        denied = [dict(self.audit[0], metadata=json.dumps(dict(meta, status="denied")))]
        self.assertEqual(c.refused_run(failure, set(), denied, self.target, "a"), "run")
        for result, seen, logs in [(failure, {"run"}, denied), (failure, set(), self.audit),
                                   (subprocess.CompletedProcess([], 0, stderr=failure.stderr), set(), denied),
                                   (subprocess.CompletedProcess([], 1, stderr="unavailable"), set(), denied)]:
            with self.assertRaises(c.Failure):
                c.refused_run(result, seen, logs, self.target, "a")

    def test_connect_does_not_establish_http_success(self):
        command, expected = c.network_probe("allowed", "blocked", "nonce")
        self.assertEqual(command.count("%{http_connect} %{http_code}"), 2)
        self.assertEqual(expected, "200 200 403 000")
        with tempfile.TemporaryDirectory() as home:
            curl = Path(home, "curl")
            curl.write_text("""#!/bin/sh
case "$*" in
  *https://allowed/*) printf '200 %s' "$STATUS" ;;
  *) printf '403 000'; exit 56 ;;
esac
""")
            curl.chmod(0o700)
            for status in ("200", "403", "500"):
                actual = c.execute(["/bin/sh", "-c", command], env={"PATH": home, "STATUS": status})
                self.assertEqual(actual == expected, status == "200")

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

    def test_package_is_independent_of_requested_pair(self):
        with tempfile.TemporaryDirectory() as home:
            archive = Path(home, "fixture.tar.gz")
            lock = Path(home, "fixture.lock")
            with tarfile.open(archive, "w:gz") as tar:
                info = tarfile.TarInfo("bin/codex")
                info.size = 3
                tar.addfile(info, io.BytesIO(b"elf"))
            sha = hashlib.sha256(archive.read_bytes()).hexdigest()
            lock.write_text('[[tools.codex]]\nversion="0.177.4"\n[tools.codex."platforms.linux-x64"]\n'
                            f'checksum="sha256:{sha}"\n')
            pair = ("0.177.4", hashlib.sha256(b"elf").hexdigest())
            self.assertEqual(c.approved_codex(archive, lock), pair)
            archive.write_bytes(b"substitute")
            with self.assertRaises(c.Failure):
                c.approved_codex(archive, lock)
            for version, digest in [("0.179.0", pair[1]), (pair[0], sha)]:
                opts = c.argparse.Namespace(version=version, codex_sha256=digest, container="c"*64,
                                            codex_archive=archive)
                with patch.object(c, "approved_codex", return_value=pair), self.assertRaises(c.Failure):
                    c.run(opts, {}, home)

    def test_pid_one_identity_and_bytes(self):
        for layout, uid in [("managed", "1003"), ("default", "1001")]:
            ids = " ".join([uid]*4)
            valid = [f"Uid: {ids}\nGid: {ids}", "/usr/local/bin/crewship", "crewship\x00start\x00", "hash  /proc/1/exe"]
            with patch.object(c, "docker", side_effect=[""] + valid):
                c.check_process("id", layout, "hash")
            with patch.object(c, "docker", return_value="C /bin/busybox"), self.assertRaises(c.Failure):
                c.check_process("id", layout, "hash")
            for i, bad in enumerate(["Uid: 0 0 0 0", "/tmp/crewship", "crewship\x00other\x00", "other"]):
                records = valid.copy()
                records[i] = bad
                with patch.object(c, "docker", side_effect=[""] + records), self.assertRaises(c.Failure):
                    c.check_process("id", layout, "hash")

    def test_default_named_volumes_are_exact(self):
        image = {"Config": dict(Entrypoint=["crewship-entrypoint"])}
        cfg = dict(image["Config"], User="crewship", Labels={"com.docker.compose.project": "probe"},
                   Env=["CREWSHIP_BOLT_PATH=/data/state.db", "CREWSHIP_LOG_PATH=/var/log/crewship",
                        "DATABASE_URL=file:/data/crewship.db", "CREWSHIP_STORAGE_BASE_PATH=/var/lib/crewship",
                        "DOCKER_HOST=tcp://docker-socket-proxy:2375"])
        mounts = [dict(Destination=dst, Source="/volumes/" + leaf, Type="volume", RW=True,
                       Name="probe_crewship-" + leaf)
                  for dst, leaf in [("/data", "db"), ("/var/lib/crewship", "data"), ("/var/log/crewship", "logs")]]
        server = dict(Config=cfg, Mounts=mounts, HostConfig={})
        self.assertEqual(c.check_layout(server, "default", image)["/data"], "/volumes/db")
        for bad in [dict(Name="other"), dict(Type="bind"), dict(RW=False)]:
            with self.assertRaises(c.Failure):
                c.check_layout(dict(server, Mounts=[dict(mounts[0], **bad)] + mounts[1:]), "default", image)

    def test_exact_mount_set_and_command(self):
        storage = "/srv/crewship-managed/storage"
        image = {"Config": dict(Entrypoint=["crewship-entrypoint"], Cmd=None)}
        cfg = dict(image["Config"], User="1003:1003", Labels={"com.docker.compose.project": "probe"},
                   Env=["CREWSHIP_BOLT_PATH=/data/state.db", "CREWSHIP_LOG_PATH=/var/log/crewship",
                        "DATABASE_URL=file:/data/crewship.db", "CREWSHIP_STORAGE_BASE_PATH=" + storage,
                        "CREWSHIP_MANAGED_BIND_CHECK=1", "DOCKER_HOST=tcp://docker-socket-proxy:2375"])
        mounts = [dict(Destination=dst, Source="/srv/crewship-managed/" + leaf, Type="bind", RW=True)
                  for dst, leaf in [("/data", "data"), (storage, "storage"), ("/var/log/crewship", "logs")]]
        server = dict(Config=cfg, Mounts=mounts, HostConfig={})
        self.assertEqual(c.check_layout(server, "managed", image)[storage], storage)
        for bad in [dict(Mounts=mounts + [dict(Destination="/usr/local/bin")]),
                    dict(Mounts=mounts + mounts), dict(Config=dict(cfg, User="crewship")),
                    dict(Config=dict(cfg, Cmd=["start"])), dict(Config=dict(cfg, Entrypoint=["sh"])),
                    dict(HostConfig={"Tmpfs": {"/bin": ""}}), dict(HostConfig={"Privileged": True})]:
            with self.assertRaises(c.Failure):
                c.check_layout(dict(server, **bad), "managed", image)


if __name__ == "__main__":
    unittest.main()
