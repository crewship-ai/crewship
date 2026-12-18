"""Disposable retry fixture and evidence checks for acceptance-chat-recovery-throwaway.sh."""

from contextlib import closing
from hashlib import sha256
import json
import os
from pathlib import Path
import re
import secrets
import sqlite3
import subprocess
import sys
import time
import urllib.error
import urllib.request


def bootstrap(directory):
    manifest = json.loads((directory / "manifest.json").read_text())
    server = f"http://127.0.0.1:{int(manifest['port'])}"
    if server != os.environ["CREWSHIP_SERVER"] or directory / "data" != Path(manifest["data_dir"]):
        raise ValueError("unexpected throwaway target")
    headers = {"Content-Type": "application/json"}
    setup = directory / "data/initial_setup_token"
    if setup.exists():
        headers["X-Setup-Token"] = next(line for line in setup.read_text().splitlines()
                                        if line and not line.startswith("#"))
    data = json.dumps(dict(email="retry@example.test", full_name="Chat Retry",
                           password=secrets.token_hex(24))).encode()
    http = urllib.request.build_opener(urllib.request.ProxyHandler({}))
    request = urllib.request.Request(server + "/api/v1/bootstrap", data=data, headers=headers)
    with http.open(request, timeout=30) as response:
        owner = json.load(response)
    # The helper removes this private config with the instance, including on failure.
    with open(directory / "cli-config.yaml", "x", opener=lambda path, flags: os.open(path, flags, 0o600)) as f:
        json.dump(dict(server=server, workspace=owner["workspace_id"], token=owner["cli_token"]), f)


def diagnostic(stderr):
    # crew start writes progress ahead of the indented CLI error envelope.
    try:
        error = json.loads(stderr[stderr.index(b"{"):])["error"]
        status = error["status"]
        if type(status) is not int or not 400 <= status <= 599:
            raise ValueError
        detail = error.get("detail", "")
    except (ValueError, KeyError, TypeError):
        return "stage=cli http=unknown"
    # cli.CheckError reads at most 4096 bytes. A Docker build tail can
    # already fill that budget before replyError adds its JSON wrapper.
    # On a failed decode the CLI uses the raw prefix as detail. Recognize
    # only the canonical opening and never emit any of the response text.
    if not isinstance(detail, str):
        detail = ""
    opening = '{"error":"'
    source = ""
    if status == 502 and detail.startswith(opening):
        detail = detail[len(opening):]
        source = " source=body-prefix"
    stages = {
        "preparing the crew container image failed: trigger provisioning:": "enqueue",
        "preparing the crew container image failed:": "provision",
        "starting the crew container failed:": "container-start",
        "the crew container did not come up": "running-check",
        "no container runtime is configured": "runtime",
    }
    stage = next((name for prefix, name in stages.items() if detail.startswith(prefix)), "api")
    if stage == "provision" and re.match(
            r"preparing the crew container image failed: provisioning crew [A-Za-z0-9_-]+ failed: "
            r"provision: building feature image: docker build failed for ", detail):
        stage = "docker-build"
    return f"stage={stage} http={status}{source}"


def verify_image(directory, slug, started):
    # Check what the product actually provisioned. Never inject a cached ID
    # or invent adapter verification metadata for a bare fence image.
    uri = (directory / "data/crewship.db").as_uri() + "?mode=ro"
    with closing(sqlite3.connect(uri, uri=True)) as db:
        image, raw = db.execute(
            "SELECT cached_image, cached_requirements FROM crews WHERE id=? AND slug=? "
            "AND deleted_at IS NULL AND NULLIF(devcontainer_config,'') IS NULL",
            (started["crew_id"], slug)).fetchone()
    req = json.loads(raw or "{}")
    release = req.get("adapterReleasePolicy", {}).get("claude")
    if req.get("adapterBinaries") != ["claude"] or not release:
        raise ValueError("missing adapter evidence")
    cid = started["container_id"]
    actual = output("docker", "container", "inspect", "--format", "{{.Image}}", cid).strip()
    if not re.fullmatch(r"sha256:[0-9a-f]{64}", actual) or actual != image:
        raise ValueError("unexpected runtime image")
    version = output("docker", "exec", "--user", "1001:1001", cid, "claude", "--version")
    if version.split()[:1] != [release]:
        raise ValueError("adapter version mismatch")


def cleanup_references(instance):
    # Retention creates stopped references outside throwaway's runtime prefix.
    if not instance.strip():
        raise ValueError("missing installation identity")
    owner = "crewship.image.reference.instance-id"
    query = ("docker", "ps", "-aq", "--no-trunc", "--filter", f"label={owner}={instance}")
    for cid in output(*query).split():
        ref = json.loads(output("docker", "container", "inspect", cid))[0]
        labels = ref["Config"]["Labels"]
        image = ref["Image"]
        digest = sha256(f"{instance}\0{image}".encode()).hexdigest()
        if (not re.fullmatch(r"[0-9a-f]{64}", cid) or not re.fullmatch(r"sha256:[0-9a-f]{64}", image)
                or ref["Id"] != cid or ref["Name"] != "/crewship-image-ref-" + digest
                or ref["State"]["Status"] != "created" or labels.get(owner) != instance
                or labels.get("crewship.image.reference.image-id") != image):
            raise ValueError("refusing unexpected image reference")
        output("docker", "rm", cid)
    if output(*query).strip():
        raise ValueError("image references remain")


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
    if sys.argv[1] == "cli":
        result = subprocess.run(sys.argv[2:], stderr=subprocess.PIPE)
        if result.returncode:
            print(diagnostic(result.stderr), file=sys.stderr)
        sys.exit(result.returncode)
    if sys.argv[1] in ("bootstrap", "image"):
        try:
            if sys.argv[1] == "bootstrap":
                bootstrap(Path(sys.argv[2]))
            else:
                verify_image(Path(sys.argv[2]), sys.argv[3], json.load(sys.stdin))
        except urllib.error.HTTPError as error:
            sys.exit(f"stage=bootstrap http={error.code}")
        except subprocess.CalledProcessError as error:
            sys.exit(f"stage=docker exit={error.returncode}")
        except (OSError, ValueError, TypeError, KeyError, StopIteration, sqlite3.Error,
                AttributeError, subprocess.TimeoutExpired):
            sys.exit("fixture check failed")
        sys.exit(0)
    if sys.argv[1] == "cleanup":
        cleanup_references(sys.argv[2])
        sys.exit(0)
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
