"""Offline checks for the private acceptance script. No daemon or real CLI."""
import json
import os
import runpy
import sqlite3
import subprocess
import sys
import tempfile
import unittest
from contextlib import closing
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import patch

probe = runpy.run_path(str(Path(__file__).with_name("acceptance-restore-chat-restart.py")))
exercise = probe["exercise"]


class Offline(unittest.TestCase):
    def test_refusals(self):
        for fault in ("partial", "wrong-workspace", "same-pid", "changed-installation",
                      "missing", "reverse", "duplicate", "source", "bad-login", "wrong-content"):
            with self.subTest(fault=fault), self.assertRaises(RuntimeError):
                self.simulate(fault)

    def test_restore_failure_counts_only(self):
        for fault, expected in (
            ("exit-partial", "restore exit=10 rows_inserted=2 incomplete=1 rows_inserted_shortfalls=2 "
                             "user_shortfalls=1 environments=1 environments_not_restored=1"),
            ("exit-malformed", "restore exit=1 invalid_json"),
        ):
            with self.subTest(fault=fault), self.assertRaises(RuntimeError) as caught:
                self.simulate(fault)
            self.assertEqual(str(caught.exception), expected)

    def test_bindings(self):
        for fault in ("before-agent", "source-agent", "target-agent", "source-chat", "target-chat",
                      "changed-agent"):
            with self.subTest(fault=fault), self.assertRaisesRegex(RuntimeError, "chat or agent workspace mismatch"):
                self.simulate(fault)

    def test_original_content_after_restart(self):
        with self.assertRaisesRegex(RuntimeError, "message mismatch: content"):
            self.simulate("original-content")

    def test_teardown(self):
        for outcome in ("failed", "leftover", "ok"):
            with self.subTest(outcome=outcome), tempfile.TemporaryDirectory() as tmp:
                env = dict(GITHUB_ACTIONS="true", RUNNER_ENVIRONMENT="github-hosted",
                           RUNNER_TEMP=tmp, PATH=os.defpath)
                states = []

                def fake(args, **kw):
                    self.assertTrue(kw["check"])
                    if args == ["docker", "info"]:
                        return
                    self.assertEqual(args[:2], [str(probe["HELPER"]), "run"])
                    state = Path(kw["env"]["CREWSHIP_THROWAWAY_STATE"]) / args[2]
                    states.append(state)
                    if outcome != "ok":
                        state.mkdir(parents=True)
                        (state / "marker").touch()
                    if outcome == "failed":
                        raise subprocess.CalledProcessError(1, args)

                with patch.dict(os.environ, env, clear=True), patch.object(sys, "platform", "linux"), \
                        patch.object(sys, "argv", ["probe", sys.executable]), patch("os.umask"), \
                        patch("subprocess.run", side_effect=fake), patch("builtins.print") as output:
                    if outcome == "ok":
                        probe["main"]()
                        output.assert_called_once_with("PASS restore-chat-restart with teardown")
                        self.assertFalse(states[0].parent.parent.exists())
                    else:
                        error = subprocess.CalledProcessError if outcome == "failed" else RuntimeError
                        with self.assertRaises(error):
                            probe["main"]()
                        output.assert_not_called()
                        self.assertTrue((states[0] / "marker").is_file())
                    self.assertEqual(len(states), 1)

    def test_success(self):
        self.simulate("ok")

    def test_outside_runner(self):
        with patch.dict(os.environ, {}, clear=True), patch("os.umask"), patch("subprocess.run") as run:
            with self.assertRaises(RuntimeError):
                probe["main"]()
            run.assert_not_called()

    def simulate(self, fault):
        with tempfile.TemporaryDirectory(prefix="restore-chat-") as tmp:
            root = Path(tmp).resolve()
            name, nonce = "restore-" + "0"*12, "1"*32
            folder = root / "state" / name
            data = folder / "data"
            data.mkdir(parents=True)
            (data / "bootstrap-token").write_text("b" * 64 + "\n")
            file = data / "crewship.db"
            with closing(sqlite3.connect(file)) as db:
                db.executescript("""
                    create table workspace_members(workspace_id,user_id,role);
                    insert into workspace_members values('w','u','OWNER');
                    create table workspaces(id,slug);
                    insert into workspaces values('w','original');
                    create table crews(id,workspace_id,name,slug);
                    create table agents(id,crew_id,workspace_id,name,slug,status);
                    create table chats(id,workspace_id,agent_id,created_by,message_count);
                    create table conversation_messages(id,session_id,agent_id,role,content,tool_summary,ts);
                """)
            binary = root / "fake"
            meta = dict(name=name, owner_nonce=nonce, instance_id="i", state="running", binary=str(binary),
                        data_dir=str(data), database=str(file), port="8110", prefix="prefix", pid="111")
            manifest = folder / "manifest.json"
            manifest.write_text(json.dumps(meta))
            env = dict(CREWSHIP_THROWAWAY_STATE=str(root / "state"), HOME=str(root / "home"),
                       CREWSHIP_SERVER="http://127.0.0.1:8110", CREWSHIP_THROWAWAY_MANIFEST=str(manifest))
            logins = []
            calls = []
            reads = []
            source = data / "output/conversations/chat.jsonl"
            fork = source.with_name("new-chat.jsonl")

            class HTTP:
                def __init__(self, *args, **kwargs):
                    pass

                def request(self, method, path, *args):
                    if path == "/api/v1/bootstrap" and json.loads(args[0]).get("setup_token") != "b" * 64:
                        raise AssertionError("bootstrap omitted the fixture's setup token")
                    calls.append(path)

                def getresponse(self):
                    return SimpleNamespace(status=200, read=lambda: b'{"workspace_id":"w","user_id":"u"}')

                def close(self):
                    pass

            def fake(args, **kw):
                result = {}
                if args[1] == "restart":
                    self.assertNotEqual(fault, "before-agent", "invalid fork reached restart")
                    if fault == "original-content":
                        rows = [json.loads(line) for line in source.read_text().splitlines()]
                        rows[0]["content"] = "changed"
                        source.write_text("\n".join(map(json.dumps, rows)))
                    changes = {
                        "source-chat": "UPDATE chats SET workspace_id='new' WHERE id='chat'",
                        "target-chat": "UPDATE chats SET workspace_id='w' WHERE id='new-chat'",
                        "source-agent": "UPDATE agents SET workspace_id='new' WHERE workspace_id='w'",
                        "target-agent": "UPDATE agents SET workspace_id='w' WHERE id='new-agent'",
                        "changed-agent": "UPDATE chats SET agent_id='other' WHERE id='new-chat'",
                    }
                    if fault in changes:
                        with closing(sqlite3.connect(file)) as db, db:
                            db.execute(changes[fault])
                    meta.update(pid="111" if fault=="same-pid" else "222", restarts="1")
                    if fault == "changed-installation":
                        meta["instance_id"] = "alien"
                    manifest.write_text(json.dumps(meta))
                elif "login" in args:
                    self.assertTrue(kw["input"] and "--password-stdin" in args)
                    logins.append(kw["env"]["CREWSHIP_CONFIG"])
                    if fault == "bad-login" and len(logins) == 2:
                        return SimpleNamespace(returncode=1)
                elif "backup" in args:
                    bundle = data / "backups" / "fixture"
                    if "create" in args:
                        bundle.parent.mkdir()
                        bundle.touch()
                        result = dict(path=str(bundle), scope="workspace", encrypted=True)
                    else:
                        with closing(sqlite3.connect(file)) as db, db:
                            db.execute("INSERT INTO workspaces VALUES('new',?)", (args[args.index("--as-workspace")+1],))
                            db.execute("INSERT INTO crews VALUES('fork','new','Fixture','fixture')")
                            db.execute("INSERT INTO agents VALUES('new-agent','fork',?,'Reader','reader','IDLE')",
                                       ("w" if fault == "before-agent" else "new",))
                            db.execute("INSERT INTO agents VALUES('other','fork','new','Other','other','IDLE')")
                            db.execute("INSERT INTO chats VALUES('new-chat','new','new-agent','u',2)")
                        rows = [json.loads(line) for line in source.read_text().splitlines()]
                        if fault != "source":
                            for row in rows:
                                row.update(session_id="new-chat", agent_id="new-agent")
                        fork.write_text("\n".join(map(json.dumps, rows)))
                        result = dict(result="partial" if fault=="partial" else "ok", report_id="r",
                                      rows_inserted=2, restored_workspace_id="w" if fault=="wrong-workspace" else "new")
                        if fault == "exit-partial":
                            result.update(result="partial", report_id="private", columns_dropped="private",
                                          incomplete=[{"detail": "private"}], environments=[{"crew": "private"}],
                                          rows_inserted_shortfalls=[{"table": "users"}, {"table": "private"}])
                            return SimpleNamespace(returncode=10, stdout=json.dumps(result), stderr="private")
                        if fault == "exit-malformed":
                            return SimpleNamespace(returncode=1, stdout="private", stderr="private")
                elif "create" in args:
                    with closing(sqlite3.connect(file)) as db, db:
                        db.execute("INSERT INTO chats SELECT 'chat','w',id,'u',0 FROM agents")
                    result = {"id":"chat"}
                else:
                    reads.append((len(logins), args[args.index("--workspace")+1], args[-1]))
                    transcript = {"chat": source, "new-chat": fork}[args[-1]]
                    result = [json.loads(line) for line in transcript.read_text().splitlines()]
                    if transcript == fork:
                        if fault == "missing":
                            result.pop()
                        if fault == "reverse":
                            result.reverse()
                        if fault == "duplicate":
                            result[1] = result[0]
                        if fault == "wrong-content":
                            result[1]["content"] = "wrong"
                return SimpleNamespace(returncode=0, stdout=json.dumps(result))

            with patch.dict(os.environ, env), patch.dict(exercise.__globals__, HTTPConnection=HTTP), patch("subprocess.run", fake), patch("builtins.print"):
                exercise(binary, name, nonce)
            self.assertEqual(len(set(logins)), 2)
            if fault == "ok":
                self.assertEqual(reads, [(1, "w", "chat"), (2, "new", "new-chat"), (2, "w", "chat")])
            self.assertEqual(calls, ["/readyz", "/api/v1/bootstrap", "/readyz"])


if __name__ == "__main__":
    unittest.main()
