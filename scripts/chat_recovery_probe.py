"""Read-only evidence checks for acceptance-chat-recovery-throwaway.sh."""

import json
from pathlib import Path
import subprocess
import sys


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
    mode, first, second, path = sys.argv[1:]
    if mode == "work":
        baseline = json.loads(Path(path).read_text()) if path else None
        print(verified_run(json.load(sys.stdin), first, second, baseline))
    elif mode == "runtime":
        print("alive" if runtime_alive(first, second, Path(path)) else "ended")
    else:
        sys.exit("unknown probe")
