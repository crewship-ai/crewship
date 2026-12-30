"""Private acceptance probe. Run with python3 scripts/acceptance-restore-chat-restart.py ./crewship
on a fresh GitHub-hosted Ubuntu runner with local Docker, after make build:go.
No external provider, shared environment, pre-existing server or user config.
"""
import json
import os
import re
import secrets
import sqlite3
import stat
import subprocess
import sys
import tempfile
import time
from contextlib import closing
from datetime import datetime, timezone
from http.client import HTTPConnection
from pathlib import Path

HELPER = Path(__file__).resolve().with_name("throwaway-server.sh")
EMAIL = "fixture@restore.example.test"


def require(condition, message):
    if not condition:
        raise RuntimeError(message)


def verify_messages(rows, expected, chat, agent):
    require(isinstance(rows, list) and len(rows) == len(expected) == 2, "wrong transcript size")
    for row, original in zip(rows, expected):
        require(row["session_id"] == chat and row["agent_id"] == agent, "wrong message owner")
        for field in ("id", "role", "content"):
            require(row[field] == original[field], "message mismatch: " + field)


def verify_bindings(db, workspace, chats, agent):
    rows = db.execute("SELECT c.id, a.id FROM chats c JOIN agents a ON a.id=c.agent_id "
                      "JOIN workspaces w ON w.id=c.workspace_id AND w.id=a.workspace_id "
                      "WHERE w.id=? ORDER BY c.id", (workspace,)).fetchall()
    require(rows == sorted((chat, agent) for chat in chats), "chat or agent workspace mismatch")


def verify_restart(before, after):
    for key in ("name", "owner_nonce", "instance_id", "database", "data_dir", "prefix", "port", "binary"):
        require(before[key] and after[key] == before[key], "identity drift: " + key)
    require(before["pid"] and before["pid"] != after["pid"] and after["pid"], "unchanged server PID")
    require(after["state"] == "running" and after["restarts"] == "1", "restart failed")


def fixture(db, ws, owner, agent):
    # Minimal non-provisioned fixture from internal/backup/e2e_roundtrip_test.go.
    require(db.execute("SELECT user_id FROM workspace_members WHERE workspace_id=? AND role='OWNER'",
                       (ws,)).fetchall() == [(owner,)], "bootstrap and database disagree")
    crew = "c" + secrets.token_hex(12)
    with db:
        db.execute("INSERT INTO crews(id,workspace_id,name,slug) VALUES(?,?,'Fixture','fixture')", (crew, ws))
        db.execute("INSERT INTO agents(id,crew_id,workspace_id,name,slug,status) "
                   "VALUES(?,?,?,'Reader','reader','IDLE')", (agent, crew, ws))


def seed_messages(db, data, chat, agent, owner):
    # As in e2e/chat-search.spec.ts, write only the disposable transcript and search mirror.
    directory = data / "output" / "conversations"
    require(directory.resolve() == directory, "unowned transcript directory")
    directory.mkdir(parents=True, exist_ok=True)
    require(re.fullmatch(r"[a-zA-Z0-9_-]+", chat), "unsafe chat path")
    messages = []
    with db, (directory / (chat + ".jsonl")).open("x") as stream:
        for role in ("user", "assistant"):
            row = dict(id="m-" + secrets.token_hex(12), role=role, session_id=chat, agent_id=agent,
                       content=role + "-" + secrets.token_hex(16),
                       ts=datetime.now(timezone.utc).isoformat().replace("+00:00", "Z"))
            if role == "user":
                row["author_user_id"] = owner
            stream.write(json.dumps(row) + "\n")
            db.execute("INSERT INTO conversation_messages(id,session_id,agent_id,role,content,tool_summary,ts) "
                       "VALUES(:id,:session_id,:agent_id,:role,:content,'',:ts)", row)
            messages.append(row)
        require(db.execute("UPDATE chats SET message_count=2 WHERE id=? AND agent_id=? AND created_by=?",
                           (chat, agent, owner)).rowcount == 1, "wrong source chat")
        identity = os.fstat(stream.fileno())
    return messages, identity


def verify_transcript(path, expected, identity=None):
    require(path.resolve() == path and path.is_file(), "missing or unowned transcript")
    with path.open("rb") as stream:
        current = os.fstat(stream.fileno())
        require(stat.S_ISREG(current.st_mode) and current.st_nlink == 1
                and (identity is None or os.path.samestat(identity, current)), "unowned transcript")
        rows = [json.loads(line) for line in stream]
    require(rows == expected, "transcript messages differ")


def restore_counts(stdout):
    # The CLI emits JSON even on partial restore. Never log the response,
    # stderr, paths, report IDs, table names or free-form reason strings.
    try:
        doc = json.loads(stdout)
    except (ValueError, RecursionError):
        return "invalid_json"
    if not isinstance(doc, dict):
        return "invalid_report"
    counts = []
    for key in ("rows_inserted", "security_level_clamped", "columns_dropped",
                "attachments_missing", "attachments_conflicts"):
        value = doc.get(key)
        if type(value) is int and 0 <= value <= 2**63 - 1:
            counts.append(f"{key}={value}")
    for key in ("incomplete", "dropped_crew_filesystems", "payload_row_count_mismatches",
                "rows_inserted_shortfalls", "environments"):
        items = doc.get(key)
        if isinstance(items, list):
            counts.append(f"{key}={len(items)}")
            if key == "rows_inserted_shortfalls":
                users = sum(isinstance(item, dict) and item.get("table") == "users" for item in items)
                counts.append(f"user_shortfalls={users}")
            if key == "environments":
                failed = sum(not isinstance(item, dict) or item.get("result") != "restored" for item in items)
                counts.append(f"environments_not_restored={failed}")
    return " ".join(counts) or "no_counts"


def verify_restore(result, ws):
    require(result["result"] == "ok" and result["rows_inserted"] > 0 and result["report_id"]
            and not result.get("incomplete") and not result.get("dropped_crew_filesystems"),
            "incomplete restore")
    require(result["restored_workspace_id"] == ws, "restored into another workspace")


def exercise(binary, name, nonce):
    root = Path(os.environ["CREWSHIP_THROWAWAY_STATE"])
    require(re.fullmatch(r"restore-[a-f0-9]{12}", name) and re.fullmatch(r"[a-f0-9]{32}", nonce)
            and root.is_absolute() and root.name == "state" and root.parent == Path(os.environ["HOME"]).parent
            and root.parent.name.startswith("restore-chat-"), "invalid test root")
    manifest = root / name / "manifest.json"
    require(manifest == Path(os.environ["CREWSHIP_THROWAWAY_MANIFEST"]) == manifest.resolve(strict=True),
            "unexpected manifest")
    before = json.loads(manifest.read_text())
    data = manifest.parent / "data"
    file = data / "crewship.db"
    port = before["port"]
    url = f"http://127.0.0.1:{port}"
    require(before["name"] == name and before["owner_nonce"] == nonce and before["instance_id"]
            and before["state"] == "running" and before["binary"] == str(binary)
            and before["data_dir"] == str(data) and before["database"] == str(file)
            and file.resolve(strict=True) == file and file.is_file() and file.stat().st_nlink == 1
            and url == os.environ["CREWSHIP_SERVER"] and 8110 <= int(port) <= 8199, "unowned server")
    identity = file.stat()

    def connect():
        require(os.path.samestat(identity, file.stat()), "database replaced")
        db = sqlite3.connect(file.as_uri() + "?mode=rw", uri=True, timeout=10)
        db.execute("PRAGMA foreign_keys=ON")
        return closing(db)

    def request(method, path, body=None, headers=None):
        with closing(HTTPConnection("127.0.0.1", int(port), timeout=10)) as conn:
            conn.request(method, path, body, headers or {})
            response = conn.getresponse()
            return response.status, response.read()

    def ready():
        for _ in range(90):
            if request("GET", "/readyz")[0] == 200:
                return
            time.sleep(1)
        raise RuntimeError("server not ready")

    ready()
    password = secrets.token_hex(24)
    headers = {"Content-Type": "application/json"}
    token = data / "bootstrap-token"
    require(token.resolve() == token and token.is_file(), "invalid setup fixture")
    setup = token.read_text().strip()
    require(re.fullmatch(r"[a-fA-F0-9]{64}", setup), "invalid setup token file")
    status, raw = request("POST", "/api/v1/bootstrap", json.dumps(dict(
        setup_token=setup, email=EMAIL, full_name="Restore Fixture", password=password)), headers)
    require(status in (200, 201), "bootstrap refused")
    bootstrap = json.loads(raw)
    ws, owner = bootstrap["workspace_id"], bootstrap["user_id"]

    def login(stage):
        home = manifest.parent / stage
        home.mkdir(mode=0o700)
        env = dict(PATH=os.environ["PATH"], HOME=str(home), CREWSHIP_CONFIG=str(home / "client.yaml"),
                   CREWSHIP_SERVER=url)

        def cli(*args, stdin="", workspace=ws, output=True):
            command = [str(binary), "--server", url]
            if workspace:
                command.extend(["--workspace", workspace, "--format", "json"])
            proc = subprocess.run([*command, *args], input=stdin, env=env, cwd=home, timeout=180,
                                  text=True, capture_output=True)
            if proc.returncode != 0 and args[:2] == ("backup", "restore"):
                raise RuntimeError(f"restore exit={proc.returncode} " + restore_counts(proc.stdout))
            require(proc.returncode == 0, f"{stage} {args[0]} failed ({proc.returncode})")
            if workspace and output:
                return json.loads(proc.stdout)

        cli("login", "--email", EMAIL, "--password-stdin", stdin=password + "\n", workspace=None)
        return cli

    cli = login("source-client")
    agent = "c" + secrets.token_hex(12)
    with connect() as db:
        fixture(db, ws, owner, agent)
    # One chat stays, the other is deleted after the backup.
    kept, lost = (cli("chat", "create", "reader")["id"] for _ in range(2))
    require(kept != lost, "one chat instead of two")
    with connect() as db:
        seeded = {chat: seed_messages(db, data, chat, agent, owner) for chat in (kept, lost)}
    messages = {chat: rows for chat, (rows, _) in seeded.items()}
    transcript = data / "output" / "conversations" / (lost + ".jsonl")
    for chat in (kept, lost):
        verify_messages(cli("chat", chat), messages[chat], chat, agent)

    with tempfile.NamedTemporaryFile(dir=manifest.parent) as key:
        key.write(secrets.token_hex(32).encode())
        key.flush()
        flags = ["--passphrase-file", key.name]
        created = cli("backup", "create", "--scope", "workspace", *flags)
        bundle = Path(created["path"])
        require(created["encrypted"] is True and created["scope"] == "workspace"
                and not created.get("incomplete") and not created.get("missing_container_crews")
                and bundle.resolve(strict=True) == bundle and bundle.parent == data / "backups"
                and bundle.is_file(), "invalid workspace backup")
        cli("chat", "delete", lost, "--yes", output=False)
        with connect() as db:
            verify_bindings(db, ws, (kept,), agent)
            require(not db.execute("SELECT 1 FROM conversation_messages WHERE session_id=?", (lost,)).fetchall(),
                    "deleted chat kept its messages")
        # DeleteChat keeps the JSONL. Move only our original file out of the
        # server's data directory so a database-only restore cannot pass.
        verify_transcript(transcript, messages[lost], seeded[lost][1])
        parked = Path(tempfile.mkdtemp(dir=manifest.parent)) / transcript.name
        transcript.rename(parked)
        verify_transcript(parked, messages[lost], seeded[lost][1])
        require(not os.path.lexists(transcript), "transcript still present before dry run")
        # The dry run lists the people, the restore confirms exactly these.
        people = cli("backup", "restore", str(bundle), "--dry-run", *flags)
        require([p["server_id"] for p in people["people_to_confirm"]] == [owner] and people["confirm_people"],
                "unexpected people in the backup")
        require(not os.path.lexists(transcript), "dry run recreated transcript")
        verify_restore(cli("backup", "restore", str(bundle), "--confirm-people", people["confirm_people"], *flags), ws)

    with connect() as db:
        verify_bindings(db, ws, (kept, lost), agent)
    verify_transcript(transcript, messages[lost])
    subprocess.run([str(HELPER), "restart", name], check=True, timeout=720)
    after = json.loads(manifest.read_text())
    verify_restart(before, after)
    ready()
    with connect() as db:
        require(db.execute("PRAGMA integrity_check").fetchall() == [("ok",)]
                and not db.execute("PRAGMA foreign_key_check").fetchall(), "database integrity failure")
        verify_bindings(db, ws, (kept, lost), agent)
    fresh = login("restart-client")
    for chat in (lost, kept):
        verify_messages(fresh("chat", chat), messages[chat], chat, agent)
        verify_transcript(transcript.with_name(chat + ".jsonl"), messages[chat])
    print(f"Verified encrypted restore of a deleted chat and fresh CLI login, PID {before['pid']} -> {after['pid']}, four messages")


def main():
    os.umask(0o077)
    require(sys.platform == "linux" and os.getenv("GITHUB_ACTIONS") == "true"
            and os.getenv("RUNNER_ENVIRONMENT") == "github-hosted", "requires isolated GitHub-hosted Linux")
    binary = Path(sys.argv[1]).resolve(strict=True)
    if len(sys.argv) == 4:
        exercise(binary, sys.argv[2], sys.argv[3])
        return
    require(len(sys.argv) == 2 and binary.is_file() and os.access(binary, os.X_OK), "expected binary")
    # Keep state on failed teardown. Only the helper owns the installation.
    base = Path(tempfile.mkdtemp(prefix="restore-chat-", dir=os.environ["RUNNER_TEMP"])).resolve()
    home = base / "home"
    home.mkdir(mode=0o700)
    env = dict(PATH=os.environ["PATH"], HOME=str(home), CREWSHIP_THROWAWAY_STATE=str(base / "state"),
               GITHUB_ACTIONS="true", RUNNER_ENVIRONMENT="github-hosted")
    subprocess.run(["docker", "info"], env=env, check=True, stdout=subprocess.DEVNULL, timeout=20)
    name = "restore-" + secrets.token_hex(6)
    nonce = secrets.token_hex(16)
    subprocess.run([str(HELPER), "run", name, "--binary", str(binary), "--owner-nonce", nonce,
                    "--env", "CREWSHIP_SKIP_SIDECAR=1", "--", sys.executable, str(Path(__file__).resolve()),
                    str(binary), name, nonce], env=env, check=True)
    require(not (base / "state" / name).exists(), "teardown incomplete")
    for directory in (base / "state", home, base):
        if directory.is_dir() and not any(directory.iterdir()):
            directory.rmdir()
    print("PASS restore-chat-restart with teardown")


if __name__ == "__main__":
    main()
