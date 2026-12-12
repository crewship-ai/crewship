"""Read-only evidence checks for acceptance-chat-recovery-throwaway.sh."""

import json
from pathlib import Path
import subprocess
import sys
import time


def verified_run(detail, work, chat, original=None):
    run = detail["domain_id"]
    if not isinstance(run, str) or not run or detail["id"] != work or detail["session_id"] != chat:
        raise ValueError("unexpected work, session or domain")
    attempts = detail["attempts"]
    if detail["attempt_count"] != 1 or len(attempts) != 1:
        raise ValueError("expected exactly one attempt")
    attempt = attempts[0]
    if attempt["attempt"] != 1 or attempt["run_id"] != run:
        raise ValueError("attempt does not identify this chat run")
    if original is not None and (run != original["domain_id"] or
                                 attempt["generation"] != original["attempts"][0]["generation"]):
        raise ValueError("chat run or attempt generation changed across restart")
    return run


def output(*args):
    return subprocess.run(args, check=True, capture_output=True, text=True, timeout=15).stdout


def session_work(page, chat):
    if page.get("next_cursor"):
        raise ValueError("incomplete work list")
    matches = [row for row in page["items"] or [] if row["session_id"] == chat]
    if len(matches) > 1:
        raise ValueError("ambiguous session")
    return matches[0] if matches else None


def start_phase(detail, work, chat):
    if detail["id"] != work or detail["session_id"] != chat:
        raise ValueError("unexpected work identity")
    if detail["state"] == "queued" and not detail["attempt_count"] and not detail["attempts"]:
        return "queued"
    run = verified_run(detail, work, chat)
    attempt = detail["attempts"][0]
    # The CLI exposes attempts and events, not the database runtime_phase.
    confirmed = any(e["to_state"] == "running" and e["reason"] == "runtime confirmed"
                    and e["run_id"] == run and e["generation"] == attempt["generation"]
                    for e in detail["events"])
    if attempt["ended_at"] or attempt["runtime_end_confirmed_at"] or detail["state"] not in ("starting", "running"):
        return "short-run" if confirmed else "start-failed"
    if confirmed and detail["state"] == "running" and detail["state_reason"] == "runtime confirmed":
        return "confirmed"
    return "starting"


def await_turn(binary, agent, chat, since, exit_file, snapshot):
    start = time.monotonic()
    previous = None
    while time.monotonic() - start < 240:
        stage = "work-list"
        try:
            page = json.loads(output(binary, "work", "list", "--agent", agent, "--since", since, "-f", "json"))
            row = session_work(page, chat)
            phase = "awaiting-work"
            if row is not None:
                stage = "work-get"
                detail = json.loads(output(binary, "work", "get", row["id"], "-f", "json"))
                phase = start_phase(detail, row["id"], chat)
            code = int(exit_file.read_text()) if exit_file.exists() else None
        except (OSError, KeyError, TypeError, ValueError, subprocess.SubprocessError) as err:
            rc = getattr(err, "returncode", "invalid")
            sys.exit(f"phase={stage} read-failed exit={rc} elapsed={time.monotonic()-start:.1f}s")
        if phase != previous or code is not None:
            print(f"phase={phase} cli_exit={code if code is not None else 'pending'} "
                  f"elapsed={time.monotonic()-start:.1f}s", file=sys.stderr)
            previous = phase
        if phase in ("short-run", "start-failed"):
            sys.exit(1)
        if code is not None:
            sys.exit("send-failed" if code else "sender-ended-before-live-observation")
        if phase == "confirmed":
            snapshot.write_text(json.dumps(detail))
            return row["id"]
        time.sleep(2)
    sys.exit(f"runtime not confirmed phase={previous} elapsed={time.monotonic()-start:.1f}s")


def runtime_alive(container, exec_id, sid_file):
    # A missing exec, failed inspection or malformed process list is not proof of exit.
    info = json.loads(output("curl", "-q", "--silent", "--show-error", "--fail", "--noproxy", "*",
                             "--unix-socket", "/var/run/docker.sock",
                             f"http://localhost/exec/{exec_id}/json"))
    leader = info["Pid"]
    if info["ID"] != exec_id or info["ContainerID"] != container:
        raise ValueError("unexpected Docker exec or container")
    if type(info["Running"]) is not bool or type(leader) is not int or leader < 0:
        raise ValueError("invalid Docker exec inspection")
    top = output("docker", "top", container, "-o", "pid").split()
    if len(top) < 2 or top[0] != "PID":
        raise ValueError("missing Docker process list")
    procs = {}
    for pid in map(int, top[1:]):
        try:
            stat = Path(f"/proc/{pid}/stat").read_text()
        except FileNotFoundError:
            continue  # An unrelated process can exit between top and stat.
        fields = stat[stat.rindex(")") + 2:].split()
        procs[pid] = (int(fields[1]), int(fields[3]))  # ppid, sid
    if not procs or (info["Running"] and leader not in procs):
        raise ValueError("incomplete Docker process snapshot")
    tree = {leader} & procs.keys()
    while True:
        children = {pid for pid, (parent, _) in procs.items() if parent in tree}
        if children <= tree:
            break
        tree.update(children)
    sids = set(map(int, sid_file.read_text().split())) if sid_file.exists() else set()
    sids.update(procs[p][1] for p in tree if procs[p][1] not in (0, 1))
    sid_file.write_text(" ".join(map(str, sorted(sids))))
    return bool(tree) or any(sid in sids for _, sid in procs.values())


if __name__ == "__main__":
    if sys.argv[1] == "start":
        binary, agent, chat, since, exit_path, snapshot = sys.argv[2:]
        print(await_turn(binary, agent, chat, since, Path(exit_path), Path(snapshot)))
        sys.exit(0)
    mode, first, second, path = sys.argv[1:]
    if mode == "work":
        baseline = json.loads(Path(path).read_text()) if path else None
        print(verified_run(json.load(sys.stdin), first, second, baseline))
    elif mode == "runtime":
        print("alive" if runtime_alive(first, second, Path(path)) else "ended")
    else:
        sys.exit("unknown probe")
