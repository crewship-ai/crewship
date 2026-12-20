"""Contract tests only. No green unit test is a live image qualification."""
import copy
import json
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
                           ("version", "latest"), ("lock_sha256", "bad")]:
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
        rows = [dict(self.scope, id=h, actor_type="sidecar", entry_type="network.egress",
                     payload=dict(host=h + ":443", method="CONNECT", status_code=code, denied=blocked))
                for h, code, blocked in [("yes", 200, False), ("no", 403, True)]]
        def check(before):
            c.check_network(rows, before, self.target, "a", "yes", "no")
        check(set())
        with self.assertRaises(c.Failure):
            check({"yes"})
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
        old = dict(layout="default", data="vol", server="old", image="image", crew="crew",
                   workspace="ws", agent="agent", anchor="chat")
        new = dict(old, server="new", case="reuse")
        c.continuity(old, new)
        c.continuity(old, dict(new, case="upgrade", image="next"))
        for change in [dict(server="old"), dict(data="empty"), dict(layout="managed"), dict(case="upgrade")]:
            with self.assertRaises(c.Failure):
                c.continuity(old, dict(new, **change))

    def test_history_is_read_back(self):
        old = dict(anchor="chat", nonce="marker")
        message = dict(session_id="chat", role="user", content="Probe marker.")
        c.verify_history([message], old)
        for history in [[], [dict(message, role="assistant")], [dict(message, session_id="other")],
                        [dict(message, content="other")]]:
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
                    "--fixture-port", "1234", "--image", c.SERVER + "a"*64, "--container", "b"*64,
                    "--codex-sha256", "d"*64, "--crew", "crew", "--workspace", "ws", "--agent", "a",
                    "--allowed-host", "example.com", "--version", "0.177.4"]
            with patch("sys.argv", argv), patch.object(c, "docker", side_effect=OSError("sensitive")), \
                    patch("sys.stderr") as stderr:
                self.assertEqual(c.main(), 1)
                self.assertNotIn("sensitive", str(stderr.mock_calls))
            self.assertFalse(json.loads(output.read_text())["passed"])


if __name__ == "__main__":
    unittest.main()
