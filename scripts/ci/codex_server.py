"""Check the save-time Codex refusal on a disposable default Compose server."""
import argparse
import contextlib
import hashlib
import http.client
import ipaddress
import json
import os
from pathlib import Path
import re
import secrets
import stat
import subprocess
import sys
import tempfile
import time
from urllib.parse import urlencode

DIGEST = r"[a-f0-9]{64}"
SERVER = "ghcr.io/crewship-ai/crewship@sha256:"
PROJECT = "codex-acceptance"
PROXY = "tecnativa/docker-socket-proxy:3.4"
INTERNAL, AGENTS = "crewship-internal", "crewship-agents"
SOCKET = "/var/run/docker.sock"
REASON = ("Crewship 1.0 does not support Codex with tools on the default Docker server (UID 1001). "
          "Choose Claude Code, use Codex with MINIMAL, or use a qualified native installation.")
READINESS = {"state": "blocked", "reasons": [REASON]}


class Failure(Exception):
    pass


def require(condition, reason):
    if not condition:
        raise Failure(reason)


def one(items, reason):
    items = list(items)
    require(len(items) == 1, reason)
    return items[0]


def execute(argv, timeout=30):
    # CLI output may contain user material. Keep it in memory and fail with
    # the phase and exit code only, even when a subprocess times out.
    p = subprocess.run(argv, stdin=subprocess.DEVNULL,
                       capture_output=True, timeout=timeout, text=True)
    require(p.returncode == 0, f"{argv[0]} {argv[1]} exited {p.returncode}")
    return p.stdout.strip()


def docker(*args):
    return execute(["docker", *args])


def verify_signature(image, *, nightly=False):
    require(re.fullmatch(re.escape(SERVER) + DIGEST, image), "official digest required")
    if nightly:
        identity = ["--certificate-identity",
                    "https://github.com/crewship-ai/crewship/.github/workflows/nightly.yml@refs/heads/main"]
    else:
        identity = ["--certificate-identity-regexp",
                    r"^https://github\.com/crewship-ai/crewship/\.github/workflows/release\.yml@"]
    signed = execute(["cosign", "verify", *identity,
                      "--certificate-oidc-issuer", "https://token.actions.githubusercontent.com",
                      "--output", "json", image], timeout=120)
    repo, digest = image.split("@")
    require(any(s["critical"]["image"]["docker-manifest-digest"] == digest
                and (not nightly or s["critical"]["identity"]["docker-reference"] == repo)
                for s in json.loads(signed)), "missing matching image signature")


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


def environment(cfg):
    values = dict(item.split("=", 1) for item in cfg["Env"])
    require(len(values) == len(cfg["Env"]), "duplicate environment variable")
    return values


def check_service(container, name, service):
    labels = container["Config"]["Labels"]
    require(container["State"]["Running"] is True and container["Name"] == "/" + name
            and labels["com.docker.compose.project"] == PROJECT
            and labels["com.docker.compose.service"] == service, "wrong Compose service or project")


def check_layout(server, image):
    cfg = server["Config"]
    require(cfg["User"] == image["Config"]["User"] == "crewship"
            and cfg["Entrypoint"] == image["Config"]["Entrypoint"] == ["crewship-entrypoint"]
            and not cfg.get("Cmd") and not image["Config"].get("Cmd")
            and not server["HostConfig"].get("Privileged") and not server["HostConfig"].get("Tmpfs"),
            "unexpected server command, user or overlay")
    expected = {"/data": "crewship-db", "/var/lib/crewship": "crewship-data", "/var/log/crewship": "crewship-logs"}
    mounts = {m["Destination"]: m for m in server["Mounts"]}
    require(len(mounts) == len(server["Mounts"]) and mounts.keys() == expected.keys(), "unexpected mounts")
    for path, name in expected.items():
        m = mounts[path]
        require(m["RW"] is True and m["Type"] == "volume" and m["Name"] == PROJECT + "_" + name,
                "wrong default Compose volume")
    env = environment(cfg)
    # An exact set also excludes CREWSHIP_CODEX_SANDBOX_MODE, even when empty.
    defaults = {"CREWSHIP_CONTAINER_PROVIDER": "docker", "CREWSHIP_STORAGE_PROVIDER": "localfs",
                 "CREWSHIP_STATE_PROVIDER": "bbolt", "CREWSHIP_STORAGE_BASE_PATH": "/var/lib/crewship",
                 "CREWSHIP_LOG_PATH": "/var/log/crewship", "CREWSHIP_BOLT_PATH": "/data/state.db"}
    require({k: v for k, v in env.items() if k.startswith("CREWSHIP_")} == defaults
            and env.get("DATABASE_URL") == "file:/data/crewship.db"
            and not any(k.startswith("LD_") for k in env)
            and not server["HostConfig"].get("ExtraHosts")
            and env.get("DOCKER_HOST") == "tcp://docker-socket-proxy:2375", "unexpected server configuration")


def check_proxy(server):
    proxy = json.loads(docker("container", "inspect", "crewship-docker-proxy"))[0]
    check_service(proxy, "crewship-docker-proxy", "docker-socket-proxy")
    image = json.loads(docker("image", "inspect", PROXY))[0]
    cfg, base = proxy["Config"], image["Config"]
    expected = environment(base)
    expected.update(dict.fromkeys("POST CONTAINERS EXEC IMAGES NETWORKS VOLUMES INFO PING VERSION".split(), "1"))
    expected["EVENTS"] = "0"
    require(cfg["Image"] == PROXY and proxy["Image"] == image["Id"] and environment(cfg) == expected
            and all(cfg.get(k) == base.get(k) for k in ("Cmd", "Entrypoint", "User"))
            and not proxy["HostConfig"].get("Privileged") and not proxy["HostConfig"].get("PortBindings"),
            "unexpected socket proxy configuration")
    mount = one(proxy["Mounts"], "unexpected proxy mounts")
    require(mount["Type"] == "bind" and mount["RW"] is False
            and mount["Source"] == mount["Destination"] == SOCKET, "wrong socket bind")

    front = server["NetworkSettings"]["Networks"]
    back = proxy["NetworkSettings"]["Networks"]
    require(set(front) == {AGENTS, INTERNAL} and set(back) == {INTERNAL}
            and all("docker-socket-proxy" not in (ep.get("Aliases") or []) for ep in front.values())
            and "docker-socket-proxy" in back[INTERNAL]["Aliases"], "wrong Compose network attachments")
    for name in (AGENTS, INTERNAL):
        net = one(json.loads(docker("network", "inspect", name)), "missing Compose network")
        members = {server["Id"]: front[name]}
        if name == INTERNAL:
            members[proxy["Id"]] = back[name]
        require(net["Name"] == name and net["Internal"] is True and net["Driver"] == "bridge"
                and net["Labels"]["com.docker.compose.project"] == PROJECT
                and net["Labels"]["com.docker.compose.network"] == name
                and members.keys() == net["Containers"].keys(), "unexpected Compose network or peer")
        for cid, endpoint in members.items():
            require(net["Id"] and net["Id"] == endpoint["NetworkID"] and endpoint["EndpointID"]
                    and net["Containers"][cid]["EndpointID"] == endpoint["EndpointID"], "wrong network endpoint")
        # Only the server is attached to the agents bridge in this idle fixture.
        if name == AGENTS:
            ep = front[name]
            ip = ipaddress.IPv4Interface(net["Containers"][server["Id"]]["IPv4Address"])
            pool = one(net["IPAM"]["Config"], "expected one bridge subnet")
            gateway = ipaddress.IPv4Address(pool["Gateway"])
            require(str(ip.ip) == ep["IPAddress"] and ip.network.prefixlen == ep["IPPrefixLen"]
                    and str(ip.network) == pool["Subnet"] and gateway in ip.network
                    and ip.ip not in (gateway, ip.network.network_address, ip.network.broadcast_address)
                    and any(ip.network.subnet_of(ipaddress.IPv4Network(cidr))
                            for cidr in ("10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16")), "wrong bridge address")
    return dict(address=str(ip.ip), gateway=str(gateway), endpoint=ep["EndpointID"],
                proxy=proxy["Id"], proxy_started=proxy["State"]["StartedAt"],
                networks={name: endpoint["NetworkID"] for name, endpoint in front.items()})


def check_process(server, expected):
    def busybox(*args):
        return docker("exec", server, "/bin/busybox", *args)

    for change in docker("diff", server).splitlines():
        path = change.split(" ", 1)[1]
        require(not path.startswith(("/usr/", "/bin/", "/lib/", "/sbin/")), "modified server tools")
    status = busybox("cat", "/proc/1/status").splitlines()
    for field in ("Uid:", "Gid:"):
        line = one((s for s in status if s.startswith(field)), "missing PID 1 identity")
        require(line.split()[1:] == ["1001"] * 4, "wrong PID 1 identity")
    require(busybox("readlink", "/proc/1/exe") == "/usr/local/bin/crewship"
            and busybox("cat", "/proc/1/cmdline") == "crewship\x00start\x00"
            and busybox("sha256sum", "/proc/1/exe").split()[0] == expected,
            "PID 1 is not the signed server binary")


def inspect_target(reference, binary):
    image = json.loads(docker("image", "inspect", reference))[0]
    server = json.loads(docker("container", "inspect", "crewship"))[0]
    cfg = server["Config"]
    check_service(server, "crewship", "crewship")
    require(cfg["Image"] == reference and server["Image"] == image["Id"] and reference in image["RepoDigests"],
            "wrong Compose server image")
    check_layout(server, image)
    transport = check_proxy(server)
    check_process(server["Id"], binary)
    return dict(**transport, project=PROJECT, server=server["Id"],
                started=server["State"]["StartedAt"])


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


def request(target, workspace, token, path, body=None, **query):
    # No redirect following or environment proxy. Never forward the owner token.
    url = "/api/v1/" + path + "?" + urlencode(dict(query, workspace_id=workspace))
    headers = {"Authorization": "Bearer " + token, "Content-Type": "application/json", "Cache-Control": "no-cache"}
    address = target["address"]
    with contextlib.closing(http.client.HTTPConnection(address, 8080, timeout=15,
                                                        source_address=(target["gateway"], 0))) as conn:
        conn.auto_open = False
        conn.connect()
        # Pin this socket before sending credentials. A recycled bridge IP
        # must still belong to the same running server and endpoint.
        live = one(json.loads(docker("container", "inspect", target["server"])), "missing server")
        ep = live["NetworkSettings"]["Networks"][AGENTS]
        require(conn.sock.getpeername() == (address, 8080) and live["Id"] == target["server"]
                and live["State"]["Running"] is True and live["State"]["StartedAt"] == target["started"]
                and ep["IPAddress"] == address and ep["NetworkID"] == target["networks"][AGENTS]
                and ep["EndpointID"] == target["endpoint"], "server endpoint changed")
        conn.request("GET" if body is None else "POST", url, None if body is None else json.dumps(body), headers)
        response = conn.getresponse()
        require(response.status == (200 if body is None else 409), f"unexpected {path} HTTP {response.status}")
        require(response.headers.get_content_type() == "application/json", "expected JSON evidence")
        return json.load(response), response.headers


def snapshot(api, workspace, crew, slug):
    info, _ = api("crews/" + crew, codex_readiness=1)
    require(info["id"] == crew and info["workspace_id"] == workspace
            and info.get("codex_readiness") == READINESS, "default Docker block not advertised")
    agents, headers = api("agents", limit=500, include_setup=1)
    require(isinstance(agents, list) and headers.get("X-Total-Count") == str(len(agents))
            and headers.get("X-Offset") == "0", "incomplete agent list")
    roster = {}
    for agent in agents:
        require(agent["workspace_id"] == workspace and agent["id"] and agent["id"] not in roster
                and agent["slug"] and agent["slug"] != slug, "wrong agent scope or probe persisted")
        roster[agent["id"]] = (agent["slug"], agent["crew_id"], agent["cli_adapter"], agent["tool_profile"])
    members = {key for key, row in roster.items() if row[1] == crew}
    require(members and type(info["_count"]["agents"]) is int and info["_count"]["agents"] == len(members), "crew roster mismatch")

    # The refusal precedes INSERT. It creates no denial journal row. Demand
    # a real, visible create receipt for a control agent in this very crew.
    page, _ = api("journal", limit=500)
    rows = page["entries"]
    require(rows and type(page["count"]) is int and page["count"] == len(rows) and page["next_cursor"] == "", "empty or partial journal")
    control = False
    entries = {}
    for row in rows:
        require(row["workspace_id"] == workspace and row["id"] and row["entry_type"]
                and row["id"] not in entries, "ambiguous journal")
        entries[row["id"]] = row
        if row["entry_type"] == "audit.entity_created":
            payload = row["payload"]
            if payload.get("entity_type") == "AGENT" and payload.get("action") == "create":
                created = payload["metadata"]["slug"]
                require(created != slug, "probe creation was committed")
                key = payload["entity_id"]
                if key in members and roster[key][0] == created:
                    control = True
    require(control, "missing control agent creation receipt")
    return roster, entries


def probe(api, workspace, crew, slug):
    before = None
    for _ in range(15):
        status = api("crews/" + crew + "/provision")[0]["status"]
        require(status in ("pending", "running", "idle", "completed", "failed"), "unknown provisioning state")
        current = None if status in ("pending", "running") else snapshot(api, workspace, crew, slug)
        if current is not None and current == before:
            break
        before = current
        time.sleep(1)
    else:
        raise Failure("wait for provisioning and journal activity to settle")
    response, _ = api("agents", dict(crew_id=crew, name=slug, slug=slug, agent_role="AGENT",
                                     cli_adapter="CODEX_CLI", tool_profile="CODING"))
    require(response == {"code": "codex_shell_blocked", "error": "Codex shell blocked. " + REASON,
                         "codex_readiness": READINESS}, "wrong refusal or missing next step")
    # Agent creation commits its audit synchronously. Read again after the
    # normal journal flush interval to catch queued run or completion events.
    for delay in (0, 1):
        time.sleep(delay)
        require(snapshot(api, workspace, crew, slug) == before, "roster or journal changed during refusal")
    return dict(agents=len(before[0]), journal_entries=len(before[1]), code=response["code"], http_status=409)


def main():
    parser = argparse.ArgumentParser(description=__doc__, allow_abbrev=False)
    parser.add_argument("--nightly", action="store_true", help="require the main nightly signature")
    parser.add_argument("--image", required=True)
    parser.add_argument("--workspace", required=True)
    parser.add_argument("--crew", required=True)
    parser.add_argument("--output", type=Path, required=True)
    opts = parser.parse_args()
    if not all(re.fullmatch(r"[a-zA-Z0-9][a-zA-Z0-9_-]{0,127}", v) for v in (opts.workspace, opts.crew)):
        parser.error("invalid fixture ID")
    token = os.environ.pop("CREWSHIP_TOKEN", "")
    report = dict(passed=False, phase="preflight", channel="nightly" if opts.nightly else "release",
                  slug="codex-check-" + secrets.token_hex(10))
    with private_report(opts.output) as output:
        try:
            require(token.strip(), "missing fixture owner token")
            require(sys.platform == "linux" and not os.getenv("DOCKER_HOST") and docker("context", "inspect", "--format",
                    "{{.Endpoints.docker.Host}}").startswith("unix://"), "local Linux Docker required")
            verify_signature(opts.image, nightly=opts.nightly)
            binary = image_binary(opts.image)
            target = inspect_target(opts.image, binary)
            report.update(target, image=opts.image, server_sha256=binary, uid=1001, phase="save")

            def api(*args, **kwargs):
                return request(target, opts.workspace, token, *args, **kwargs)

            evidence = probe(api, opts.workspace, opts.crew, report["slug"])
            require(inspect_target(opts.image, binary) == target, "server changed during check")
            report.update(evidence, passed=True, phase="save-refused")
        except Failure as err:
            print(report["phase"], err, file=sys.stderr)
        except (OSError, ValueError, TypeError, KeyError, IndexError, AttributeError,
                http.client.HTTPException, subprocess.SubprocessError) as err:
            print(report["phase"], type(err).__name__, file=sys.stderr)
        json.dump(report, output, indent=2)
        output.write("\n")
    return 0 if report["passed"] else 1


if __name__ == "__main__":
    try:
        sys.exit(main())
    except (Failure, OSError) as exc:
        sys.exit(str(exc) if isinstance(exc, Failure) else "cannot create private report")
