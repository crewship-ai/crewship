#!/usr/bin/env python3
"""Exercise persisted policy recovery inside a throwaway-server.sh run."""

from contextlib import ExitStack, closing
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


HOST = "fence-peer.test"
PID_MARKER = "/tmp/crewship-fence-restart-fixture"
STATE_TIMEOUT = 45


def require(condition, message):
    if not condition:
        raise RuntimeError(message)


def command(*args, check=True, timeout=110):
    return subprocess.run(args, check=check, text=True, stdout=subprocess.PIPE, timeout=timeout)


def docker(*args, check=True, timeout=110):
    return command("docker", *args, check=check, timeout=timeout)


def wait_for(description, predicate):
    deadline = time.monotonic() + STATE_TIMEOUT
    while time.monotonic() < deadline:
        if result := predicate():
            return result
        time.sleep(0.25)
    raise RuntimeError(f"timed out waiting for {description}")


class Instance:
    def __init__(self):
        self.manifest_path = Path(os.environ["CREWSHIP_THROWAWAY_MANIFEST"])
        self.original = self.manifest()
        self.url = f"http://127.0.0.1:{self.original['port']}"
        require(self.url == os.environ["CREWSHIP_SERVER"], "expected the throwaway server URL")
        require(self.original["instance_id"], "throwaway installation identity is missing")
        self.data = self.manifest_path.parent / "data"
        require(self.data == Path(self.original["data_dir"]), "expected the owned data directory")
        self.db = self.data / "crewship.db"
        self.headers = {}
        # The fixture API must always go directly to the owned loopback port.
        self.http = urllib.request.build_opener(urllib.request.ProxyHandler({}))

    def manifest(self):
        return json.loads(self.manifest_path.read_text())

    def request(self, method, path, body=None, headers=None, *, timeout=65):
        data = None if body is None else json.dumps(body).encode()
        request = urllib.request.Request(
            self.url + path, data=data, method=method,
            headers={"Content-Type": "application/json", **self.headers, **(headers or {})},
        )
        with self.http.open(request, timeout=timeout) as response:
            return response.read()

    def api(self, method, path, body=None, headers=None, *, timeout=65):
        return json.loads(self.request(method, "/api/v1" + path, body, headers, timeout=timeout))

    def ready(self):
        try:
            self.request("GET", "/readyz")
        except (urllib.error.URLError, TimeoutError):
            return False
        return True

    def bootstrap(self):
        token = (self.data / "bootstrap-token").read_text().strip()
        require(re.fullmatch(r"[a-fA-F0-9]{64}", token), "invalid setup token file")
        owner = self.api("POST", "/bootstrap", {
            "setup_token": token,
            "email": "fence-restart@example.test",
            "full_name": "Fence Restart Fixture",
            "password": secrets.token_hex(24),
        })
        self.headers = {
            "Authorization": "Bearer " + owner["cli_token"],
            "X-Workspace-ID": owner["workspace_id"],
        }

    def select_fixture_image(self, crew_id, image):
        # Seed the already-built synthetic image before the scenario. The
        # public runtime_image field validates registry references, while
        # this image exists only on this runner. Policy writes below use HTTP.
        image_id = docker("image", "inspect", "--format", "{{.Id}}", image).stdout.strip()
        require(image_id.startswith("sha256:") and len(image_id) == 71, "missing immutable fixture image")
        with closing(sqlite3.connect(self.db.as_uri() + "?mode=rw", uri=True)) as db, db:
            changed = db.execute(
                "UPDATE crews SET cached_image=? WHERE id=? AND cached_image IS NULL",
                (image_id, crew_id),
            ).rowcount
            require(changed == 1, "could not set the fixture's initial image")
        return image_id

    def policy(self, crew_id, *, timeout=5):
        # Observe the revision and persisted state using a read-only connection.
        with closing(sqlite3.connect(self.db.as_uri() + "?mode=ro", uri=True, timeout=timeout)) as db:
            return db.execute(
                "SELECT network_policy_revision, network_apply_state "
                "FROM crews WHERE id=? AND deleted_at IS NULL", (crew_id,),
            ).fetchone()


def remove_image_reference(instance_id, image_id):
    # Image retention creates a never-started container outside the helper's
    # runtime prefix. Remove only the reference for this installation and image.
    digest = sha256(f"{instance_id}\0{image_id}".encode()).hexdigest()
    name = "crewship-image-ref-" + digest
    references = docker("ps", "--all", "--quiet", "--no-trunc", "--filter", f"name=^/{name}$").stdout.split()
    if not references:
        return
    require(len(references) == 1, "multiple containers matched the fixture image reference name")
    reference = json.loads(docker("inspect", references[0]).stdout)[0]
    labels = reference["Config"]["Labels"]
    require(reference["Name"] == "/" + name and reference["State"]["Status"] == "created"
            and reference["Image"] == image_id
            and labels.get("crewship.image.reference.instance-id") == instance_id
            and labels.get("crewship.image.reference.image-id") == image_id,
            "refusing to remove a container that is not this fixture's image reference")
    docker("rm", reference["Id"])


def container_facts(container):
    facts = json.loads(docker("inspect", container).stdout)[0]
    state = facts["State"]
    require(state["Running"] and facts["HostConfig"]["Runtime"] == "runc", "crew must be running on runc")
    return facts["Id"], state["Pid"], state["StartedAt"]


def direct_peer(peer_ip):
    return command("curl", "--silent", "--noproxy", "*", "--max-time", "2",
                   f"http://{peer_ip}/", check=False)


def proxy_result(container, *, timeout=110):
    probe = docker("exec", "--user", "1001:1001", container, "curl",
                   "--silent", "--max-time", str(min(4, timeout)), "--noproxy", "",
                   "--proxy", "http://127.0.0.1:9119",
                   "--write-out", "\n%{http_code}", f"http://{HOST}/",
                   timeout=timeout)
    return probe.stdout.strip()


def exercise(instance, helper, image, slug):
    wait_for("the original server to become ready", instance.ready)
    instance.bootstrap()
    crew_id = instance.api("POST", "/crews", {
        "name": "Fence Restart Fixture",
        "slug": slug,
        "network_mode": "restricted",
        "allow_private_endpoints": True,
        "devcontainer_config": json.dumps({"image": image}),
    })["id"]
    image_id = instance.select_fixture_image(crew_id, image)
    with ExitStack() as cleanup:
        cleanup.callback(remove_image_reference, instance.original["instance_id"], image_id)
        crew_path = "/crews/" + crew_id
        container = instance.api("POST", crew_path + "/container-start")["container_id"]
        runtime = container_facts(container)
        networks = json.loads(docker("inspect", "--format", "{{json .NetworkSettings.Networks}}", container).stdout)
        require(len(networks) == 1, "expected one crew network for the HTTP fixture")
        network = next(iter(networks))
        # HTTP uses the ordinary non-model proxy path. Opaque TLS CONNECT
        # requires host admission over TCP, but this server is bound to loopback.
        peer = docker("run", "--detach", "--network", network, "--network-alias", HOST,
                      image, "node", "-e",
                      'require("node:http").createServer((req, res) => res.end("fence-fixture")).listen(80, "0.0.0.0")',
                      ).stdout.strip()
        cleanup.callback(docker, "rm", "--force", peer)
        verify_restart(instance, helper, crew_path, crew_id, container, runtime, peer, network)


def wait_for_pending(instance, crew_path, crew_id, revision, container, occupant, peer_ip):
    # The fence log precedes the process census and its database update.
    # An inconclusive census leaves the old policy in force until the next
    # pass. Never wait through an activation or a change of revision.
    observed_at = time.monotonic()
    deadline = observed_at + STATE_TIMEOUT

    def remaining():
        seconds = deadline - time.monotonic()
        require(seconds > 0, "timed out verifying the pending policy after restart")
        return seconds

    def pending():
        allowed = ("pending_idle", "apply_failed")
        api_state = instance.api("GET", crew_path, timeout=remaining()).get("network_apply_state")
        require(api_state in allowed, f"unexpected policy state while busy: {api_state}")
        stored = instance.policy(crew_id, timeout=min(5, remaining()))
        print(f"fence restart +{time.monotonic() - observed_at:.3f}s: expected revision={revision} "
              f"API={api_state} DB={stored}", flush=True)
        require(stored and stored[0] == revision and stored[1] in allowed,
                "same revision must still be pending while the fixture is busy")
        return api_state == "pending_idle" and stored[1] == "pending_idle"

    while True:
        before = pending()
        docker("exec", "--user", "1001:1001", container, "sh", "-c", 'kill -0 "$1"',
               "fence-fixture", occupant, timeout=remaining())
        require(proxy_result(container, timeout=remaining()).endswith("\n403"),
                "policy became usable before the fixture released")
        # A dropped SYN must not consume the whole observation window. Even
        # a connection that times out waiting for HTTP headers is a failure.
        budget = remaining()
        direct = docker("exec", "--user", "1001:1001", container, "curl", "--silent",
                        "--noproxy", "*", "--max-time", str(min(0.25, budget)),
                        "--output", "/dev/null", "--write-out", "%{remote_ip}",
                        f"http://{peer_ip}/", check=False, timeout=budget)
        require(direct.returncode in (7, 28) and not direct.stdout,
                "network-layer fence did not block the direct HTTP connection while busy")
        after = pending()
        left = remaining()
        if before and after:
            return
        time.sleep(min(0.25, left))


def verify_restart(instance, helper, crew_path, crew_id, container, runtime, peer, network):
    peer_networks = json.loads(docker("inspect", "--format", "{{json .NetworkSettings.Networks}}", peer).stdout)
    peer_ip = peer_networks[network]["IPAddress"]
    require(peer_ip, "HTTP peer was not assigned an address")
    wait_for("a working HTTP peer outside the crew", lambda: direct_peer(peer_ip).stdout == "fence-fixture")

    def state_is(state):
        return instance.api("GET", crew_path).get("network_apply_state") == state

    # Start the sidecar with an unrelated allowed host before the tested PATCH.
    instance.api("PATCH", crew_path, {"allowed_domains": ["baseline.test"]})
    wait_for("baseline policy to become active", lambda: state_is("active"))
    require(proxy_result(container).endswith("\n403"), "baseline sidecar must deny the HTTP fixture")

    # Keep one process alive across the restart. Spawning sleep repeatedly can
    # make a PID disappear between the idle census listing /proc and reading
    # its status, which correctly makes that observation inconclusive.
    docker("exec", "--detach", "--user", "1001:1001", container, "node", "-e",
           'const fs = require("node:fs"), marker = process.argv[1]; '
           'fs.writeFileSync(marker, String(process.pid), {flag: "wx"}); '
           'setInterval(() => { if (fs.existsSync(marker + ".release")) process.exit(0) }, 100)',
           PID_MARKER)
    occupant = wait_for("live synthetic process", lambda: docker("exec", "--user", "1001:1001", container,
                        "cat", PID_MARKER, check=False).stdout.strip())
    require(occupant.isdecimal(), "fixture did not record a process ID")
    instance.api("PATCH", crew_path, {"allowed_domains": ["baseline.test", HOST]})
    wait_for("pending_idle before restart", lambda: state_is("pending_idle"))
    revision, state = instance.policy(crew_id)
    require(state == "pending_idle", "tested policy did not persist pending_idle")
    require(proxy_result(container).endswith("\n403"), "pending change activated before restart")

    before_db = instance.db.stat()
    log = instance.manifest_path.parent / "server.log"
    log_offset = log.stat().st_size
    command(str(helper), "restart", instance.original["name"])
    wait_for("the restarted server to become ready", instance.ready)
    after = instance.manifest()
    after_db = instance.db.stat()
    require(after["pid"] != instance.original["pid"] and after["restarts"] == "1", "server did not restart exactly once")
    require(after["instance_id"] == instance.original["instance_id"], "installation identity changed")
    require((after_db.st_dev, after_db.st_ino) == (before_db.st_dev, before_db.st_ino), "SQLite file was replaced")
    require(container_facts(container) == runtime, "crew container restarted or was replaced")

    def restored():
        with log.open("rb") as stream:
            stream.seek(log_offset)
            return any(b"egress fence installed" in line and crew_id.encode() in line
                       and container[:12].encode() in line for line in stream)

    # Read-only checks up to here: only the new server's reconciler can restore
    # fence state. Keep the fixture busy until we see that exact installation.
    wait_for("fence restoration by the new server", restored)

    wait_for_pending(instance, crew_path, crew_id, revision, container, occupant, peer_ip)
    docker("exec", "--user", "1001:1001", container, "touch", PID_MARKER + ".release")
    wait_for("automatic pending_idle -> active", lambda: state_is("active"))
    require(instance.policy(crew_id) == (revision, "active"), "server activated a different policy revision")
    require(proxy_result(container) == "fence-fixture\n200", "newly allowed HTTP failed through the sidecar")
    require(direct_peer(peer_ip).stdout == "fence-fixture", "HTTP control peer stopped answering")
    direct = docker("exec", "--user", "1001:1001", container, "curl", "--silent",
                    "--noproxy", "*", "--max-time", "3", f"http://{peer_ip}/", check=False)
    require(direct.returncode in (7, 28), "network-layer fence did not block the direct HTTP connection")
    require(container_facts(container) == runtime, "crew container changed during activation")
    print(f"PASS runc fence restart: crew={crew_id} container={container} "
          f"server_pid={instance.original['pid']}->{after['pid']} db_inode={after_db.st_ino} "
          f"revision={revision} pending_idle->active; proxy HTTP 200; direct blocked", flush=True)


if __name__ == "__main__":
    helper_path, fixture_image, crew_slug = sys.argv[1:]
    exercise(Instance(), Path(helper_path), fixture_image, crew_slug)
