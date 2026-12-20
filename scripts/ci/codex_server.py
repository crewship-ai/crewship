"""Opt-in acceptance on an already provisioned, disposable Compose installation."""
import argparse
import contextlib
import hashlib
import json
import os
from pathlib import Path
import re
import secrets
import shlex
import stat
import subprocess
import sys
import tarfile
import tempfile
import threading
import time
import tomllib
from http.server import BaseHTTPRequestHandler, HTTPServer

DIGEST = r"[a-f0-9]{64}"
SERVER = "ghcr.io/crewship-ai/crewship@sha256:"
MCP = "crewship-routines"
TOOL = "artifact_create"


class Failure(Exception):
    pass


def require(condition, reason):
    if not condition:
        raise Failure(reason)


def one(items, reason):
    items = list(items)
    require(len(items) == 1, reason)
    return items[0]


def zero(value):
    return type(value) is int and value == 0


def admitted(chat, agent, run, audit, journal, target):
    event = one((a for a in audit if a["action"] == "codex.sandbox_preflight"
                 and a["entity_id"] == run and a["entity_type"] == "RUN"), "missing or repeated preflight")
    meta = json.loads(event["metadata"])
    require(meta["status"] == "admitted" and meta["source"] == "crew_opt_in"
            and meta["mode"] == "danger-full-access" and meta["run_id"] == run
            and meta["agent_id"] == agent and meta["crew_id"] == target["crew"]
            and meta["workspace_id"] == target["workspace"]
            and meta["image_id"] == target["image"] and meta["revision_id"]
            and meta["artifact_sha256"] == target["codex"], "wrong admission identity")
    rows = [e for e in journal if e.get("trace_id") == run]
    terminal = [e["entry_type"] for e in rows if e["entry_type"] in
                ("run.completed", "run.cancelled", "run.failed", "run.timeout", "run.recovered_stop")]
    require(terminal == ["run.completed"], "missing or failed terminal journal record")
    commands = [e for e in rows if e["entry_type"] == "exec.command"]
    require(len(commands) == 2, "expected one Codex process")
    for phase in ("start", "end"):
        entry = one((e for e in commands if e["payload"]["phase"] == phase), "missing exec phase")
        data = entry["payload"]
        launch = data["managed_launch"]
        require(entry["agent_id"] == agent and entry["crew_id"] == target["crew"]
                and entry["workspace_id"] == target["workspace"] and data["adapter"] == "CODEX_CLI"
                and data["container_id"] == target["container"][:12]
                and launch["sha256"] == target["codex"] and launch["binary"] == "codex"
                and launch["version"] == target["version"] and launch["format"] == "static_elf"
                and launch["image_id"] == meta["image_id"] and launch["revision_id"] == meta["revision_id"]
                and re.fullmatch(DIGEST, launch["lock_sha256"]), "unbound native executable")
        if phase == "start":
            if target.get("live"):
                require(not any("model_provider" in arg for arg in data["cmd"]), "unexpected provider override")
            require(entry["refs"]["chat_id"] == chat and entry["refs"]["container_id"] == target["container"],
                    "wrong chat or runtime")
        else:
            require(zero(data.get("exit_code")) and not data.get("error"), "Codex did not exit cleanly")
    return [e["payload"] for e in rows if e["entry_type"] == "run.agent_span" and e["agent_id"] == agent
            and e["crew_id"] == target["crew"] and e["workspace_id"] == target["workspace"]]


def tool_result(parts, spans, mode, run, command=None):
    # The artifact turn cannot use shell, even in addition to the native call.
    call = one((p for p in parts if p["type"] == "tool_call"), "expected exactly one native tool")
    result = one((p for p in parts if p["type"] == "tool_result"), "missing or extra result")
    require(call["tool_id"] and call["tool_id"] == result["tool_id"] and parts.index(call) < parts.index(result),
            "unpaired tool evidence")
    cm, rm = call["metadata"], result["metadata"]
    require(cm["codex_tool"] is True and rm["codex_tool"] is True
            and rm["outcome"] == "completed" and rm["is_error"] is False, "failed Codex tool")
    span = one((s for s in spans if s["run_id"] == run), "expected exactly one tool span")
    require(span["status"] == "ok" and span["attributes"]["outcome"] == "completed", "failed span")
    if mode == "artifact":
        require(cm["transport"] == "mcp" and cm["mcp_server"] == MCP and cm["mcp_tool"] == TOOL
                and call["tool_name"] == MCP + "." + TOOL and span["kind"] == "mcp_tool"
                and span["name"] == "MCP", "artifact must use native routines MCP")
    else:
        actual = cm["input"]["command"]
        words = shlex.split(actual)
        require(command and (actual == command or
                (len(words) == 3 and Path(words[0]).name in ("sh", "bash", "zsh")
                 and words[1] in ("-c", "-lc") and words[2] == command)), "unexpected shell command")
        require(call["tool_name"] == "shell" and zero(rm.get("exit_code"))
                and span["kind"] == "bash" and span["name"] == "shell"
                and span["attributes"].get("exit_code") == "0", "shell exit not proven")
    return result["content"]


def check_network(entries, before, target, agent, allowed, denied, run):
    # A crew-scoped CONNECT, even to a fresh host, cannot identify the caller.
    rows = [e for e in entries if e["id"] not in before and e["entry_type"] == "network.egress"
            and e["actor_type"] == "sidecar" and e["workspace_id"] == target["workspace"]
            and e["crew_id"] == target["crew"] and e.get("agent_id") == agent
            and run and e.get("trace_id") == run]
    ids = []
    for host, status, blocked in ((allowed, 200, False), (denied, 403, True)):
        entry = one((e for e in rows if e["payload"]["host"] in (host, host + ":443")
                     and e["payload"]["method"] == "CONNECT"), "missing or ambiguous run-bound CONNECT")
        row = entry["payload"]
        require(row["status_code"] == status and row.get("denied", False) is blocked, "wrong egress decision")
        require(entry["id"] and entry["id"] not in ids, "invalid network event ID")
        ids.append(entry["id"])
    return ids


def network_probe(allowed, denied, nonce):
    curl = "curl -sS --max-time 12 --noproxy '' --proxy http://127.0.0.1:9119 -o /dev/null"
    # Check the final HTTPS response separately from the proxy handshake.
    command = (f"ok=$({curl} -w '%{{http_connect}} %{{http_code}}' https://{allowed}/{nonce}) && "
               f"blocked=$({curl} -w '%{{http_connect}} %{{http_code}}' https://{denied}/ 2>/dev/null || true) && "
               "printf '%s %s\\n' \"$ok\" \"$blocked\"")
    return command, "200 200 403 000"


def check_draft(snapshot, receipt, args, chat, agent):
    mcp = json.loads(receipt)
    require(mcp.get("isError", False) is False, "MCP returned an error")
    text = one((c["text"] for c in mcp["content"] if c["type"] == "text"), "missing MCP receipt")
    saved = json.loads(text)
    require(saved["page_id"] and saved["page_id"] == snapshot["page_id"]
            and saved["slug"] == snapshot["slug"] == args["slug"]
            and saved["version"] == snapshot["latest_version"] == snapshot["manifest"]["version"] == 1
            and zero(snapshot.get("shared_version")) and snapshot["can_share"] is True
            and snapshot["origin"] == {"chat_id": chat, "agent_id": agent}
            and snapshot["name"] == args["name"] and snapshot["manifest"]["entrypoint"] == args["entrypoint"]
            and snapshot["manifest"]["files"] == args["files"], "owner read did not confirm the private draft")


def discover(tools, kind):
    """Use only the functions Codex advertised on this Responses request."""
    matches = []
    for tool in tools:
        if tool["type"] == "namespace":
            if kind == "artifact" and tool["name"] in ("mcp__crewship-routines", "mcp__crewship_routines"):
                matches += [{"namespace": tool["name"], "name": f["name"]} for f in tool["tools"]
                            if f["type"] == "function" and f["name"] == TOOL]
        elif tool["type"] == "function":
            expected = ("mcp__crewship-routines__artifact_create", "mcp__crewship_routines__artifact_create")
            if tool["name"] in (expected if kind == "artifact" else ("exec_command",)):
                matches.append({"name": tool["name"]})
    return one(matches, "required tool not advertised by Codex")


class Responses:
    """One local model turn. No MCP implementation or command execution here."""
    def __init__(self, kind, args, nonce):
        self.kind, self.args, self.nonce = kind, args, nonce
        self.step = 0

    def next_item(self, body):
        ident = "call_" + self.nonce
        if self.step == 0:
            require(self.nonce in json.dumps(body["input"]), "wrong local model turn")
            tool = discover(body["tools"], self.kind)
            item = dict(type="function_call", id="fc_" + self.nonce, call_id=ident,
                        arguments=json.dumps(self.args), status="completed", **tool)
        else:
            require(self.step == 1, "unexpected model turn")
            output = one((i for i in body["input"] if i.get("type") == "function_call_output"
                          and i.get("call_id") == ident), "missing native function output")
            require(output["output"], "empty tool result")
            item = dict(type="message", id="msg_" + self.nonce, role="assistant", status="completed",
                        content=[dict(type="output_text", text="DONE", annotations=[])])
        self.step += 1
        return item


class Handler(BaseHTTPRequestHandler):
    timeout = 10

    def log_message(self, *args):
        pass  # Never persist headers, prompts, tool data or credentials.

    def do_POST(self):
        try:
            size = int(self.headers.get("Content-Length", "0"))
            require(self.path in ("/responses", "/v1/responses") and 0 < size <= 8 << 20, "bad request")
            body = json.loads(self.rfile.read(size))
            model = self.server.model
            item = model.next_item(body)
        except (ValueError, KeyError, TypeError, Failure) as exc:
            self.server.failure = str(exc) if isinstance(exc, Failure) else "invalid Responses envelope"
            self.send_error(400)
            return
        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream")
        self.end_headers()
        response = dict(id=f"resp_{model.nonce}_{model.step}", status="completed", output=[item],
                        model=body["model"], usage=dict(input_tokens=10, output_tokens=10, total_tokens=20))
        for event in [dict(type="response.output_item.done", output_index=0, item=item),
                      dict(type="response.completed", response=response)]:
            self.wfile.write(f"event: {event['type']}\ndata: {json.dumps(event)}\n\n".encode())


@contextlib.contextmanager
def local_model(port, model):
    if not port:
        yield
        return
    with HTTPServer(("127.0.0.1", port), Handler) as server:
        server.model, server.failure = model, None
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        try:
            yield
        finally:
            server.shutdown()
            thread.join()
            require(not server.failure, server.failure)
        require(model.step == 2, "local fixture did not receive both requests")


def execute(argv, env=None, cwd=None, timeout=30):
    # CLI output may contain user material. Keep it in memory and fail with
    # the phase and exit code only, even when a subprocess times out.
    p = subprocess.run(argv, env=env, cwd=cwd, stdin=subprocess.DEVNULL,
                       capture_output=True, timeout=timeout, text=True)
    require(p.returncode == 0, f"{argv[0]} {argv[1]} exited {p.returncode}")
    return p.stdout.strip()


def docker(*args):
    return execute(["docker", *args])


def verify_signature(image):
    require(re.fullmatch(re.escape(SERVER) + DIGEST, image), "official digest required")
    signed = execute(["cosign", "verify", "--certificate-identity-regexp",
                      r"^https://github\.com/crewship-ai/crewship/\.github/workflows/release\.yml@",
                      "--certificate-oidc-issuer", "https://token.actions.githubusercontent.com",
                      "--output", "json", image], timeout=120)
    require(any(s["critical"]["image"]["docker-manifest-digest"] == image.split("@")[1]
                for s in json.loads(signed)), "missing release signature for digest")


def approved_codex(archive, lock):
    # The reviewed mise lock pins the package, not the executable inside it.
    pin = one(tomllib.loads(lock.read_text())["tools"]["codex"], "ambiguous Codex lock")
    checksum = pin["platforms.linux-x64"]["checksum"]
    with archive.open("rb") as src:
        require("sha256:" + hashlib.file_digest(src, "sha256").hexdigest() == checksum,
                "Codex package does not match the reviewed lock")
        src.seek(0)
        with tarfile.open(fileobj=src, mode="r:gz") as package:
            binary = one((m for m in package if m.isfile() and Path(m.name).name == "codex"),
                         "expected one native Codex binary")
            with package.extractfile(binary) as f:
                return pin["version"], hashlib.file_digest(f, "sha256").hexdigest()


def image_binary(image):
    # Read a pristine rootfs without starting any process in the reference container.
    ref = docker("create", "--network", "none", image)
    require(re.fullmatch(DIGEST, ref), "invalid reference container")
    try:
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp, "crewship")
            docker("cp", ref + ":/usr/local/bin/crewship", str(path))
            with path.open("rb") as f:
                return hashlib.file_digest(f, "sha256").hexdigest()
    finally:
        docker("rm", ref)


def check_layout(server, layout, image):
    cfg = server["Config"]
    managed = layout == "managed"
    require(cfg["User"] == ("1003:1003" if managed else "crewship")
            and cfg["Entrypoint"] == image["Config"]["Entrypoint"] == ["crewship-entrypoint"]
            and not cfg.get("Cmd") and not image["Config"].get("Cmd")
            and not server["HostConfig"].get("Privileged") and not server["HostConfig"].get("Tmpfs"),
            "unexpected server command, user or overlay")
    storage = "/srv/crewship-managed/storage" if managed else "/var/lib/crewship"
    paths = {"/data": "data", storage: "storage", "/var/log/crewship": "logs"}
    mounts = {m["Destination"]: m for m in server["Mounts"]}
    require(len(mounts) == len(server["Mounts"]) and mounts.keys() == paths.keys(),
            "unexpected mount set")
    project = cfg["Labels"]["com.docker.compose.project"]
    names = {"data": "crewship-db", "storage": "crewship-data", "logs": "crewship-logs"}
    for path, leaf in paths.items():
        m = mounts[path]
        require(m["RW"] is True and m["Source"], "missing writable storage")
        if managed:
            require(m["Type"] == "bind" and m["Source"] == "/srv/crewship-managed/" + leaf,
                    "wrong managed bind")
        else:
            require(m["Type"] == "volume" and m["Name"] == project + "_" + names[leaf],
                    "wrong default Compose volume")
    env = dict(item.split("=", 1) for item in cfg["Env"])
    require(len(env) == len(cfg["Env"]) and env.get("DATABASE_URL") == "file:/data/crewship.db"
            and env.get("CREWSHIP_STORAGE_BASE_PATH") == storage
            and env.get("CREWSHIP_MANAGED_BIND_CHECK") == ("1" if managed else None)
            and not any(k.startswith("LD_") for k in env)
            and env.get("CREWSHIP_BOLT_PATH") == "/data/state.db"
            and env.get("CREWSHIP_LOG_PATH") == "/var/log/crewship"
            and env.get("DOCKER_HOST") == "tcp://docker-socket-proxy:2375",
            "unexpected server configuration")
    return {path: m["Source"] for path, m in mounts.items()}


def check_process(server, layout, expected):
    def busybox(*args):
        return docker("exec", server, "/bin/busybox", *args)

    for change in docker("diff", server).splitlines():
        path = change.split(" ", 1)[1]
        require(not path.startswith(("/usr/", "/bin/", "/lib/", "/sbin/")), "modified server tools")
    uid = "1003" if layout == "managed" else "1001"
    status = busybox("cat", "/proc/1/status").splitlines()
    for field in ("Uid:", "Gid:"):
        line = one((s for s in status if s.startswith(field)), "missing PID 1 identity")
        require(line.split()[1:] == [uid] * 4, "wrong PID 1 identity")
    require(busybox("readlink", "/proc/1/exe") == "/usr/local/bin/crewship"
            and busybox("cat", "/proc/1/cmdline") == "crewship\x00start\x00"
            and busybox("sha256sum", "/proc/1/exe").split()[0] == expected,
            "PID 1 is not the signed server binary")


def inspect_target(opts, binary, version, codex):
    image = json.loads(docker("image", "inspect", opts.image))[0]
    server = json.loads(docker("container", "inspect", "crewship"))[0]
    cfg, ports = server["Config"], server["NetworkSettings"]["Ports"]
    require(server["State"]["Running"] and cfg["Image"] == opts.image
            and server["Image"] == image["Id"] and opts.image in image["RepoDigests"]
            and cfg["Labels"]["com.docker.compose.service"] == "crewship", "wrong Compose server image")
    binding = one(ports["8080/tcp"], "expected a single server port")
    require(binding["HostIp"] == "127.0.0.1" and binding["HostPort"].isdigit(), "loopback publication required")
    mounts = check_layout(server, opts.layout, image)
    check_process(server["Id"], opts.layout, binary)
    runtime = json.loads(docker("container", "inspect", opts.container))[0]
    labels = runtime["Config"]["Labels"]
    require(runtime["Id"] == opts.container and runtime["State"]["Running"] and labels["crewship.kind"] == "crew"
            and labels["crewship.crew-id"] == opts.crew, "wrong crew container")
    return dict(crew=opts.crew, workspace=opts.workspace, container=opts.container, image=runtime["Image"],
                version=version, codex=codex, port=binding["HostPort"], live=opts.live_login,
                data=mounts, server=server["Id"], started=server["State"]["StartedAt"],
                runtime_started=runtime["State"]["StartedAt"])


KINDS = {"shell", "path", "egress", "artifact"}


def continuity(previous, report):
    require(previous.get("passed") is True and previous.get("phase") == "complete"
            and previous.get("layout") == "managed" and previous.get("case") in ("baseline", "reuse", "upgrade")
            and previous.get("signature_verified") is True
            and re.fullmatch(DIGEST, previous.get("server_sha256", ""))
            and previous.get("private_page_id") and re.fullmatch(r"[a-f0-9]{24}", previous.get("nonce", ""))
            and set(previous["runs"]) == set(previous["evidence"]) == KINDS
            and len(set(previous["runs"].values())) == 4 and all(previous["runs"].values())
            and len(set(previous["egress_ids"])) == 2 and all(previous["egress_ids"])
            and len({e["chat"] for e in previous["evidence"].values()}) == 4
            and previous["anchor"] == previous["evidence"]["shell"]["chat"]
            and all(ev["chat"] and ev["journal_ids"] for ev in previous["evidence"].values()),
            "previous qualification incomplete")
    for key in ("layout", "data", "workspace", "agent", "crew", "model", "version", "codex_sha256", "allowed_host"):
        require(previous[key] == report[key], "changed installation identity: " + key)
    if report["case"] == "reuse":
        require(previous["server_sha256"] == report["server_sha256"], "changed server bytes on reuse")
    require(previous["nonce"] != report["nonce"], "previous nonce reused")
    require(previous["server"] and previous["server"] != report["server"], "recreate the server first")
    require((previous["image"] != report["image"]) == (report["case"] == "upgrade"),
            "upgrade requires a changed digest, reuse requires the original digest")


def verify_history(history, previous):
    require(any(m.get("role") == "user" and previous["nonce"] in m["content"]
                and m["session_id"] == previous["anchor"] for m in history),
            "previous user message missing after recreation")
    require(any(m.get("role") == "assistant" and m.get("run_id") == previous["runs"]["shell"]
                and m["session_id"] == previous["anchor"] and m["content"].strip() for m in history),
            "previous completed reply missing")


def provider_mode(agent, live):
    require(agent["cli_adapter"] == "CODEX_CLI" and agent["tool_profile"] in ("CODING", "FULL"),
            "Codex with native tools required")
    login = (agent.get("pays_with") or {}).get("login") or {}
    model = agent["llm_model"]
    if live:
        require(login.get("provider") == "OPENAI" and login.get("mode") == "subscription"
                and model and "/" not in model, "explicit Codex subscription login required")
    else:
        require(model.startswith("openai_compat/") and not agent.get("pays_with"),
                "dedicated local Responses agent required")


def refused_run(result, before, logs, target, agent):
    require(result.returncode > 0 and "managed launch: server UID 1001 collides with agent/sidecar UID"
            in result.stderr, "expected the managed UID refusal")
    event = one((a for a in logs if a["action"] == "codex.sandbox_preflight"
                 and a["entity_type"] == "RUN" and a["entity_id"] not in before),
                "missing or ambiguous fresh refusal")
    meta = json.loads(event["metadata"])
    require(meta["status"] == "denied" and meta["source"] == "crew_opt_in"
            and meta["run_id"] == event["entity_id"] and meta["run_id"]
            and meta["agent_id"] == agent and meta["crew_id"] == target["crew"]
            and meta["workspace_id"] == target["workspace"] and meta["image_id"] == target["image"]
            and meta["artifact_sha256"] == target["codex"], "unrelated preflight refusal")
    return meta["run_id"]


def draft(nonce):
    slug = "probe-" + nonce
    return dict(name=slug, slug=slug, entrypoint="index.html",
                files=[dict(path="index.html", media_type="text/html", content=f"<main>{nonce}</main>")])


def verify_previous(cli, previous, report):
    continuity(previous, report)
    verify_signature(previous["image"])
    verify_history(cli("chat", previous["anchor"]), previous)
    target = dict(crew=previous["crew"], workspace=previous["workspace"], container=previous["runtime"],
                  image=previous["runtime_image"], version=previous["version"], codex=previous["codex_sha256"],
                  live=previous["model"] == "live-login-requested")
    artifact = draft(previous["nonce"])
    command, expected = network_probe(previous["allowed_host"], artifact["slug"] + ".invalid", previous["nonce"])
    commands = {"shell": "ls -1 /tmp/" + artifact["slug"], "path": "command -v ls", "egress": command}
    for kind, run_id in previous["runs"].items():
        evidence = previous["evidence"][kind]
        chat = evidence["chat"]
        events = cli("journal", "--trace-id", run_id, "--lines", "500")
        require(set(evidence["journal_ids"]) <= {e["id"] for e in events if e.get("trace_id") == run_id},
                "previous run receipts missing")
        logs = cli("audit", "--action", "codex.sandbox_preflight", "--entity-id", run_id)
        spans = admitted(chat, previous["agent"], run_id, logs, events, target)
        reply = one((m for m in cli("chat", chat) if m["role"] == "assistant"
                     and m["session_id"] == chat and m.get("run_id") == run_id), "previous reply missing")
        receipt = tool_result(reply["parts"], spans, kind, run_id, commands.get(kind))
        if kind != "artifact":
            require(hashlib.sha256(receipt.strip().encode()).hexdigest() == evidence["output_sha256"],
                    "previous shell output changed")
        if kind == "egress":
            require(receipt.strip() == expected, "previous HTTP response failed")
            ids = check_network(events, set(), target, previous["agent"], previous["allowed_host"],
                                artifact["slug"] + ".invalid", run_id)
            require(ids == previous["egress_ids"], "previous network receipts changed")
        if kind == "artifact":
            snapshot = cli("page", "artifact", "get", artifact["slug"])
            check_draft(snapshot, receipt, artifact, chat, previous["agent"])
            require(snapshot["page_id"] == previous["private_page_id"], "previous draft replaced")


def run(opts, report, home):
    require(re.fullmatch(DIGEST, opts.container), "full crew container ID required")
    report["phase"] = "codex-package"
    lock = Path(__file__).resolve().parents[2] / "internal/devcontainer/testdata/codex-v5.lock"
    version, codex = approved_codex(opts.codex_archive, lock)
    require((opts.version, opts.codex_sha256) == (version, codex), "unapproved Codex version or SHA")
    report["phase"] = "release-signature"
    verify_signature(opts.image)
    report["phase"] = "inspect"
    require(docker("context", "inspect", "--format", "{{.Endpoints.docker.Host}}").startswith("unix://")
            and not os.getenv("DOCKER_HOST"), "use a local Docker daemon")
    binary = image_binary(opts.image)
    target = inspect_target(opts, binary, version, codex)
    report.update(data=target["data"], server=target["server"], runtime=target["container"],
                  runtime_image=target["image"], codex_sha256=codex, version=version,
                  server_sha256=binary, signature_verified=True, allowed_host=opts.allowed_host)
    env = dict(PATH=os.environ["PATH"], HOME=home, CREWSHIP_TOKEN=os.environ["CREWSHIP_TOKEN"],
               CREWSHIP_WORKSPACE=opts.workspace, CREWSHIP_SERVER="http://127.0.0.1:" + target["port"])
    require(env["CREWSHIP_TOKEN"].strip(), "missing human fixture token")

    def cli(*args):
        return json.loads(execute(["crewship", *args, "-f", "json"], env, home))

    report["phase"] = "provider"
    agent_info = cli("agent", "get", opts.agent)
    require(agent_info["id"] == opts.agent, "expected agent ID")
    provider_mode(agent_info, opts.live_login)
    if opts.layout == "default":
        report["phase"] = "default:dispatch"
        audit = ("audit", "--action", "codex.sandbox_preflight", "--lines", "100")
        before = {a["entity_id"] for a in cli(*audit)}
        chat = cli("chat", "create", opts.agent)
        require(chat["agent_id"] == opts.agent and chat["id"], "wrong negative chat")
        result = subprocess.run(["crewship", "run", opts.agent, "--chat", chat["id"], "--wait",
                                 "--prompt", "Reply with " + report["nonce"]], env=env, cwd=home,
                                stdin=subprocess.DEVNULL, capture_output=True, timeout=240, text=True)
        denied_run = refused_run(result, before, cli(*audit), target, opts.agent)
        events = cli("journal", "--trace-id", denied_run, "--lines", "500")
        require(not any(e["entry_type"] in ("exec.command", "run.completed") for e in events),
                "unexpected execution on refused run")
        require(inspect_target(opts, binary, version, codex) == target, "runtime changed")
        report.update(phase="default:managed-refused", denied_run=denied_run)
        return
    if opts.previous:
        report["phase"] = "continuity"
        previous = json.loads(opts.previous.read_text())
        verify_previous(cli, previous, report)
        report["previous_chat_verified"] = True
    nonce = report["nonce"]
    slug = "probe-" + nonce
    denied = slug + ".invalid"
    require(re.fullmatch(r"[a-z0-9][a-z0-9.-]+[a-z0-9]", opts.allowed_host)
            and opts.allowed_host not in (denied, "chatgpt.com"), "invalid allowed host")
    command, expected_network = network_probe(opts.allowed_host, denied, nonce)
    artifact = draft(nonce)

    def network():
        return cli("journal", "--type", "network.egress", "--lines", "500", "--crew", opts.crew)

    login_before = {e["id"] for e in network()} if opts.live_login else set()

    def turn(kind, args, expected=None):
        report["phase"] = kind + ":chat"
        created = cli("chat", "create", opts.agent)
        chat, agent = created["id"], created["agent_id"]
        require(agent == opts.agent and chat, "expected the pinned agent ID")
        if opts.previous:
            require(chat not in {ev["chat"] for ev in previous["evidence"].values()}, "previous chat reused")
        report.setdefault("anchor", chat)
        extra = []
        if kind == "artifact":
            file = Path(home, "intent.json")
            file.write_text(json.dumps({"submission_id": slug}))
            extra = ["--artifact-target", str(file)]
            prompt = ("Create one private HTML artifact. Use only the native crewship-routines "
                      "artifact_create MCP tool once with this exact JSON. Never use shell. " + json.dumps(args))
        else:
            prompt = f"Probe {nonce}. Execute exactly this shell command once and no other tools: {args['cmd']}"
        report["phase"] = kind + ":dispatch"
        with local_model(opts.fixture_port, Responses(kind, args, nonce)):
            execute(["crewship", "run", agent, "--chat", chat, "--wait", *extra, "--prompt", prompt],
                    env, home, timeout=240)
        report["phase"] = kind + ":history"
        messages = cli("chat", chat)
        reply = one((m for m in messages if m["role"] == "assistant" and m.get("run_id")),
                    "missing or ambiguous persisted assistant turn")
        run_id = reply["run_id"]
        require(run_id and run_id not in report["runs"].values() and reply["content"].strip()
                and (not opts.previous or run_id not in previous["runs"].values())
                and reply["session_id"] == chat, "missing fresh reply")
        report["phase"] = kind + ":admission"
        logs = cli("audit", "--action", "codex.sandbox_preflight", "--lines", "100")
        events = cli("journal", "--trace-id", run_id, "--lines", "500")
        spans = admitted(chat, agent, run_id, logs, events, target)
        report["phase"] = kind + ":tool"
        content = tool_result(reply["parts"], spans, kind, run_id, args.get("cmd"))
        if kind == "artifact":
            report["phase"] = "artifact:owner-read"
            snapshot = cli("page", "artifact", "get", slug)
            check_draft(snapshot, content, artifact, chat, agent)
            report["private_page_id"] = snapshot["page_id"]
        else:
            require(content.strip() == expected, "shell output mismatch")
        report["runs"][kind] = run_id
        ids = [e["id"] for e in events if e.get("trace_id") == run_id]
        require(chat not in {e["chat"] for e in report["evidence"].values()}, "chat reused")
        report["evidence"][kind] = dict(chat=chat, journal_ids=ids)
        if kind != "artifact":
            report["evidence"][kind]["output_sha256"] = hashlib.sha256(content.strip().encode()).hexdigest()

    # Generate the marker independently in the attested container. Never
    # send its filename as part of the prompt or the Responses function call.
    def agent_exec(*args):
        return docker("exec", "--user", "1001:1001", opts.container, *args)

    report["phase"] = "shell:prepare"
    directory = "/tmp/" + slug
    marker = secrets.token_hex(16)
    agent_exec("mkdir", "-m", "700", directory)
    try:
        agent_exec("touch", directory + "/" + marker)
        turn("shell", {"cmd": "ls -1 " + directory}, marker)
    finally:
        agent_exec("rm", "-f", directory + "/" + marker)
        agent_exec("rmdir", directory)
    path = agent_exec("sh", "-c", "command -v ls")
    require(path.startswith("/"), "no independent ls path")
    turn("path", {"cmd": "command -v ls"}, path)
    before = {e["id"] for e in network()}
    turn("egress", {"cmd": command}, expected_network)
    turn("artifact", artifact)
    report["phase"] = "egress:journal"
    for attempt in range(9):
        try:
            report["egress_ids"] = check_network(network(), before, target, opts.agent, opts.allowed_host, denied,
                                                  report["runs"]["egress"])
            break
        except Failure:
            if attempt == 8:
                raise
            time.sleep(1)
    if opts.live_login:
        report["phase"] = "subscription-route"
        require(any(e["id"] not in login_before and e["actor_type"] == "sidecar"
                    and e.get("agent_id") == opts.agent and e.get("trace_id") in report["runs"].values()
                    and e["workspace_id"] == opts.workspace and e["crew_id"] == opts.crew
                    and e["payload"]["host"] in ("chatgpt.com", "chatgpt.com:443")
                    and e["payload"]["method"] == "CONNECT" and e["payload"]["status_code"] == 200
                    and not e["payload"].get("denied") for e in network()), "no fresh ChatGPT connection")
        report["subscription_route_observed"] = True
    require(inspect_target(opts, binary, version, codex) == target, "runtime changed during qualification")
    require(report.get("signature_verified") is True and (not opts.previous or report.get("previous_chat_verified")),
            "unverified installation")
    report["phase"] = "complete"


@contextlib.contextmanager
def private_report(path):
    path.parent.mkdir(mode=0o700, exist_ok=True)
    directory = os.open(path.parent, os.O_DIRECTORY | os.O_NOFOLLOW)
    try:
        info = os.fstat(directory)
        require(info.st_uid == os.geteuid() and stat.S_IMODE(info.st_mode) == 0o700,
                "use an owner-only 0700 report directory")
        fd = os.open(path.name, os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW, 0o600, dir_fd=directory)
        with os.fdopen(fd, "w") as stream:
            os.fchmod(fd, 0o600)
            yield stream
    finally:
        os.close(directory)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--layout", choices=("default", "managed"), required=True)
    parser.add_argument("--case", choices=("baseline", "reuse", "upgrade"), required=True)
    parser.add_argument("--codex-archive", type=Path, required=True)
    parser.add_argument("--previous", type=Path)
    parser.add_argument("--output", type=Path, required=True)
    for name in ("image", "crew", "workspace", "agent", "container", "version", "codex-sha256", "allowed-host"):
        parser.add_argument("--" + name, required=True)
    group = parser.add_mutually_exclusive_group(required=True)
    group.add_argument("--fixture-port", type=int)
    group.add_argument("--live-login", action="store_true", help="explicitly request real provider calls")
    opts = parser.parse_args()
    for value in (opts.agent, opts.workspace, opts.crew):
        if not re.fullmatch(r"[a-zA-Z0-9][a-zA-Z0-9_-]{0,127}", value):
            parser.error("invalid fixture ID")
    if opts.layout == "default" and (opts.case != "baseline" or opts.live_login):
        parser.error("default Compose is a local negative baseline only")
    if (opts.case == "baseline") != (opts.previous is None):
        parser.error("reuse and upgrade require --previous, baseline forbids it")
    if not opts.live_login and not (0 < opts.fixture_port <= 65535):
        parser.error("invalid fixture port")
    report = dict(case=opts.case, layout=opts.layout, image=opts.image, workspace=opts.workspace,
                  crew=opts.crew, agent=opts.agent, nonce=secrets.token_hex(12), phase="inspect",
                  model="live-login-requested" if opts.live_login else "local-responses",
                  login_verified=False, runs={}, evidence={}, passed=False)
    with private_report(opts.output) as output:
        try:
            with tempfile.TemporaryDirectory() as home:
                run(opts, report, home)
            if opts.layout == "managed":
                require(report["phase"] == "complete" and set(report["runs"]) == KINDS
                        and len(set(report["runs"].values())) == 4 and report.get("private_page_id")
                        and len(set(report.get("egress_ids", []))) == 2, "incomplete qualification")
                report["passed"] = True
        except Failure as error:
            print(report["phase"], error, file=sys.stderr)
        except (OSError, ValueError, TypeError, KeyError, IndexError, tarfile.TarError, subprocess.SubprocessError) as error:
            print(report["phase"], type(error).__name__, file=sys.stderr)
        finally:
            json.dump(report, output, indent=2)
            output.write("\n")
    if report["phase"] == "default:managed-refused":
        return 3
    return 0 if report["passed"] else 1


if __name__ == "__main__":
    try:
        sys.exit(main())
    except (Failure, OSError) as exc:
        sys.exit(str(exc) if isinstance(exc, Failure) else "cannot create private report")
