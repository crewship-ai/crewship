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
                      "missing", "reverse", "duplicate", "source", "bad-login", "wrong-content", "same-chat",
                      "messages-stayed", "other-person", "nobody"):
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
        for fault in ("not-deleted", "before-agent", "gone-kept", "gone-after", "other-workspace", "changed-agent"):
            with self.subTest(fault=fault), self.assertRaisesRegex(RuntimeError, "chat or agent workspace mismatch"):
                self.simulate(fault)

    def test_original_content_after_restart(self):
        with self.assertRaisesRegex(RuntimeError, "message mismatch: content"):
            self.simulate("original-content")

    def test_database_only_restore_is_rejected_before_restart(self):
        with self.assertRaisesRegex(RuntimeError, "missing or unowned transcript"):
            self.simulate("database-only")

    def test_checks_the_complete_restored_file_after_restart(self):
        with self.assertRaisesRegex(RuntimeError, "transcript messages differ"):
            self.simulate("lost-author")

    def test_refuses_a_replaced_or_linked_transcript(self):
        for fault in ("replaced-file", "linked-file", "symlink"):
            with self.subTest(fault=fault), self.assertRaisesRegex(RuntimeError, "unowned transcript"):
                self.simulate(fault)

    def test_dry_run_must_leave_the_transcript_absent(self):
        with self.assertRaisesRegex(RuntimeError, "dry run recreated transcript"):
            self.simulate("dry-write")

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
            folder_of = data / "output/conversations"
            chats = []
            saved = {}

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
                    self.assertNotEqual(fault, "database-only", "missing transcript reached restart")
                    self.assertNotEqual(fault, "before-agent", "invalid restore reached restart")
                    if fault == "lost-author":
                        lost = folder_of / "chat-2.jsonl"
                        rows = [json.loads(line) for line in lost.read_text().splitlines()]
                        rows[0].pop("author_user_id")
                        lost.write_text("\n".join(map(json.dumps, rows)))
                    if fault == "original-content":
                        kept = folder_of / "chat-1.jsonl"
                        rows = [json.loads(line) for line in kept.read_text().splitlines()]
                        rows[0]["content"] = "changed"
                        kept.write_text("\n".join(map(json.dumps, rows)))
                    changes = {
                        "gone-kept": "DELETE FROM chats WHERE id='chat-1'",
                        "gone-after": "DELETE FROM chats WHERE id='chat-2'",
                        "other-workspace": "UPDATE chats SET workspace_id='new' WHERE id='chat-2'",
                        "changed-agent": "UPDATE chats SET agent_id='other' WHERE id='chat-2'",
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
                        saved.update({f: f.read_text() for f in folder_of.iterdir()})
                        result = dict(path=str(bundle), scope="workspace", encrypted=True)
                    elif "--dry-run" in args:
                        lost = folder_of / "chat-2.jsonl"
                        self.assertFalse(os.path.lexists(lost))
                        if fault == "dry-write":
                            lost.write_text(saved[lost])
                        people = {"other-person": ["x"], "nobody": []}.get(fault, ["u"])
                        result = dict(people_to_confirm=[{"server_id": p} for p in people], confirm_people="code")
                    else:
                        self.assertEqual(args[args.index("--confirm-people")+1], "code")
                        self.assertFalse({"--as-workspace", "--as-crew", "--replace"} & set(args))
                        lost = folder_of / "chat-2.jsonl"
                        self.assertFalse(os.path.lexists(lost))
                        with closing(sqlite3.connect(file)) as db, db:
                            db.execute("INSERT INTO workspaces VALUES('new','other')")
                            db.execute("INSERT INTO agents VALUES('other','x','w','Other','other','IDLE')")
                            db.execute("INSERT INTO chats SELECT 'chat-2','w',id,'u',2 FROM agents WHERE slug=?",
                                       ("other" if fault == "before-agent" else "reader",))
                            db.executemany("INSERT INTO conversation_messages VALUES "
                                           "(:id,:session_id,:agent_id,:role,:content,'',:ts)",
                                           [json.loads(line) for line in saved[lost].splitlines()])
                        if fault != "database-only":
                            lost.write_text(saved[folder_of / "chat-1.jsonl" if fault == "source" else lost])
                        result = dict(result="partial" if fault=="partial" else "ok", report_id="r",
                                      rows_inserted=2, restored_workspace_id="new" if fault=="wrong-workspace" else "w")
                        if fault == "exit-partial":
                            result.update(result="partial", report_id="private", columns_dropped="private",
                                          incomplete=[{"detail": "private"}], environments=[{"crew": "private"}],
                                          rows_inserted_shortfalls=[{"table": "users"}, {"table": "private"}])
                            return SimpleNamespace(returncode=10, stdout=json.dumps(result), stderr="private")
                        if fault == "exit-malformed":
                            return SimpleNamespace(returncode=1, stdout="private", stderr="private")
                elif "create" in args:
                    chat = "chat-1" if fault == "same-chat" else f"chat-{len(chats) + 1}"
                    chats.append(chat)
                    with closing(sqlite3.connect(file)) as db, db:
                        db.execute("INSERT INTO chats SELECT ?,'w',id,'u',0 FROM agents", (chat,))
                    result = {"id": chat}
                elif "delete" in args:
                    self.assertEqual(args[-2:], ["chat-2", "--yes"])
                    # Like DeleteChat, leave the original transcript in place.
                    lost = folder_of / "chat-2.jsonl"
                    other = folder / "other.jsonl"
                    if fault == "linked-file":
                        os.link(lost, other)
                    if fault in ("replaced-file", "symlink"):
                        lost.rename(other)
                        if fault == "replaced-file":
                            lost.write_text(saved[lost])
                        else:
                            lost.symlink_to(other)
                    with closing(sqlite3.connect(file)) as db, db:
                        if fault != "not-deleted":
                            db.execute("DELETE FROM chats WHERE id='chat-2'")
                        if fault != "messages-stayed":
                            db.execute("DELETE FROM conversation_messages WHERE session_id='chat-2'")
                    return SimpleNamespace(returncode=0, stdout="Chat deleted")
                else:
                    reads.append((len(logins), args[args.index("--workspace")+1], args[-1]))
                    result = [json.loads(line) for line in (folder_of / (args[-1] + ".jsonl")).read_text().splitlines()]
                    if args[-1] == "chat-2" and len(logins) == 2:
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
                self.assertEqual(reads, [(1, "w", "chat-1"), (1, "w", "chat-2"), (2, "w", "chat-2"), (2, "w", "chat-1")])
            self.assertEqual(calls, ["/readyz", "/api/v1/bootstrap", "/readyz"])


if __name__ == "__main__":
    unittest.main()
