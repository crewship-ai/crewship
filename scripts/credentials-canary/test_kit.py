#!/usr/bin/env python3
"""Local checks of the K-01 canary kit (mock upstream and scanner).

  python3 -m unittest discover -s scripts/credentials-canary -p test_kit.py -v

Needs openssl for the mock tests (skipped without it). No network beyond
127.0.0.1, no server, no VM.
"""

import base64
import hashlib
import json
import os
import shutil
import socket
import sqlite3
import ssl
import subprocess
import sys
import tempfile
import time
import unittest
import urllib.error
import urllib.request

HERE = os.path.dirname(os.path.abspath(__file__))
BEARER = "K01BEARERtest0123456789abcd"
HDRVAL = "K01HEADERtest0123456789abcd"
BASIC = "K01BASICtest0123456789abcde"


def free_port():
    with socket.socket() as s:
        s.bind(("127.0.0.1", 0))
        return s.getsockname()[1]


def sha(s):
    return hashlib.sha256(s.encode()).hexdigest()


class CleanupTest(unittest.TestCase):
    def setUp(self):
        fixture = tempfile.TemporaryDirectory()
        self.addCleanup(fixture.cleanup)
        self.root = os.path.realpath(fixture.name)
        self.bin = self.make_dir("bin")
        self.config = self.make_dir("config")
        self.state = self.make_dir("local/dev")
        self.remote = self.make_dir("remote")
        self.output = self.make_dir("crew-output")
        self.env = dict(os.environ, PATH=self.bin + ":" + os.environ["PATH"],
                        K01_CONFIG_DIR=self.config, K01_STATE_DIR=os.path.join(self.root, "local"))
        self.write(self.config, "dev.env", "K01_SSH=fake\nK01_UNIT=crewship\n"
                   "K01_PROFILE=dev\nK01_WORKSPACE=test\n")
        for binary, body in {"ssh": "shift 5; exec bash -c \"$1\"", "sudo": "shift; exec \"$@\"",
                             "id": "echo 0", "systemctl": "exit 0"}.items():
            os.chmod(self.write(self.bin, binary, "#!/bin/bash\n" + body + "\n"), 0o700)
        with open(os.path.join(HERE, "k01")) as script:
            self.driver = self.write(self.root, "k01", script.read().replace(
                "KIT=/var/tmp/k01-canary", "KIT=" + self.remote))
        with open(os.path.join(HERE, "vm.sh")) as script:
            vm_script = script.read().replace("KIT=/var/tmp/k01-canary", "KIT=" + self.remote)
        # Bash cleanup uses GNU stat and sha256sum on the VM. Here the
        # fixture records the same identity and supplies portable stubs.
        self.write(self.remote, "vm.sh", vm_script)
        os.chmod(self.write(self.bin, "stat", "#!/bin/bash\nprintf \"test-output-id\\n\"\n"), 0o700)
        os.chmod(self.write(self.bin, "sha256sum", "#!/bin/bash\nexec shasum -a 256\n"), 0o700)
        os.chmod(self.write(self.bin, "realpath", "#!/bin/bash\nshift 2; exec python3 -c '"
                                "import os, sys; print(os.path.realpath(sys.argv[1]))' \"$1\"\n"), 0o700)
        remote_state = self.make_dir("remote/state")
        self.write(remote_state, "crew-output", self.output + "\n")
        self.write(remote_state, "crew-output-id", "test-output-id\n")
        self.write(remote_state, "clean-probe", "")
        self.write(remote_state, "crew-control-sha", sha("test marker") + "\n")

    def make_dir(self, name):
        path = os.path.join(self.root, name)
        os.makedirs(path)
        return path

    def write(self, directory, name, content):
        path = os.path.join(directory, name)
        with open(path, "w") as file:
            file.write(content)
        return path

    def cleanup(self, *args):
        return subprocess.run(["bash", self.driver, "cleanup", "dev", *args],
                              env=self.env, capture_output=True, text=True)

    def test_cleanup_stopped_container_then_purge(self):
        control = self.write(self.output, "k01-control.txt", "test marker")
        probe = self.make_dir("crew-output/agents/k01-probe")
        peer = self.make_dir("crew-output/agents/another-agent")
        result = self.cleanup()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertFalse(os.path.exists(control))
        self.assertFalse(os.path.exists(probe))
        self.assertTrue(os.path.isdir(peer))
        self.assertTrue(os.path.isdir(self.state))
        result = self.cleanup("--purge")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertFalse(os.path.exists(self.state))

    def test_cleanup_preserves_unrelated_control_file(self):
        control = self.write(self.output, "k01-control.txt", "different file")
        result = self.cleanup()
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("crew control changed", result.stderr)
        self.assertTrue(os.path.isfile(control))
        self.assertTrue(os.path.isdir(self.remote))

    def test_cleanup_preserves_nonempty_probe_output(self):
        probe = self.make_dir("crew-output/runs/k01-probe")
        report = self.write(probe, "report.txt", "retained")
        result = self.cleanup("--purge")
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("probe directory needs manual cleanup", result.stderr)
        self.assertTrue(os.path.isfile(report))
        self.assertTrue(os.path.isdir(self.remote))
        self.assertTrue(os.path.isdir(self.state))

    def test_purge_requires_api_undo(self):
        self.write(self.state, "api-ids.json", "{}")
        result = self.cleanup("--purge")
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("api-undo", result.stderr)
        self.assertTrue(os.path.isdir(self.remote))
        self.assertTrue(os.path.isdir(self.state))

    def api_undo_fixture(self, failures):
        manifest = {"crew_id": "crew", "agent_id": "agent", "grant_id": "grant",
                    "servers": ["server"], "credentials": ["credential"]}
        self.ids = self.write(self.state, "api-ids.json", json.dumps(manifest))
        self.policy = {"allow_private_endpoints": False, "allowed_domains": ["example.test"]}
        self.write(self.state, "crew-before.json", json.dumps(dict(self.policy, network_mode="restricted")))
        self.grant = "/api/v1/agents/agent/credentials/grant"
        self.integration = "/api/v1/crews/crew/integrations/server"
        self.credential = "/api/v1/credentials/credential"
        self.restore = "/api/v1/crews/crew"
        mock = {"remaining": [self.grant, self.integration, self.credential],
                "failures": failures, "calls": []}
        self.mock_state = self.write(self.root, "api.json", json.dumps(mock))
        self.env["K01_TEST_API_STATE"] = self.mock_state
        os.chmod(self.write(self.bin, "crewship", """#!/usr/bin/env python3
import json, os, sys
method, path = sys.argv[7:9]
filename = os.environ["K01_TEST_API_STATE"]
with open(filename) as f:
    state = json.load(f)
state["calls"].append([method, path])
code, status = state["failures"].pop(path, (0, None))
if not code:
    if method == "PATCH":
        with open(sys.argv[sys.argv.index("--input") + 1]) as f:
            state["restored"] = json.load(f)
    elif path in state["remaining"]:
        state["remaining"].remove(path)
    else:
        code, status = 3, 404
with open(filename, "w") as f:
    json.dump(state, f)
if code:
    error = {"exit_code": code}
    if status is not None:
        error["status"] = status
    print(json.dumps({"error": error}), file=sys.stderr)
sys.exit(code)
"""), 0o700)

    def api_undo(self):
        return subprocess.run(["bash", self.driver, "api-undo", "dev"],
                              env=self.env, capture_output=True, text=True)

    def api_state(self):
        with open(self.mock_state) as f:
            return json.load(f)

    def test_api_undo_retries_partial_delete(self):
        self.api_undo_fixture({"/api/v1/crews/crew/integrations/server": [7, 503]})
        result = self.api_undo()
        self.assertEqual(result.returncode, 2, result.stderr)
        self.assertIn("503", result.stderr)
        self.assertTrue(os.path.isfile(self.ids))
        self.assertEqual(self.api_state()["remaining"], [self.integration])
        self.assertEqual(self.api_state()["restored"], self.policy)
        self.assertEqual(self.cleanup("--purge").returncode, 2)

        result = self.api_undo()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(result.stderr, "")
        self.assertFalse(os.path.exists(self.ids))
        self.assertEqual(self.api_state()["remaining"], [])
        self.assertEqual(self.api_state()["calls"], [
            ["DELETE", self.grant], ["DELETE", self.integration],
            ["DELETE", self.credential], ["PATCH", self.restore],
        ] * 2)
        self.assertEqual(self.cleanup("--purge").returncode, 0)

    def test_api_undo_keeps_manifest_when_restore_fails(self):
        self.api_undo_fixture({"/api/v1/crews/crew": [3, 404]})
        result = self.api_undo()
        self.assertEqual(result.returncode, 2, result.stderr)
        self.assertIn("404", result.stderr)
        self.assertTrue(os.path.isfile(self.ids))
        self.assertEqual(self.api_state()["remaining"], [])
        self.assertNotIn("restored", self.api_state())

        result = self.api_undo()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertFalse(os.path.exists(self.ids))
        self.assertEqual(self.api_state()["restored"], self.policy)

    def test_api_undo_rejects_not_found_without_http_status(self):
        self.api_undo_fixture({"/api/v1/credentials/credential": [3, None]})
        result = self.api_undo()
        self.assertEqual(result.returncode, 2, result.stderr)
        self.assertIn("exit 3", result.stderr)
        self.assertTrue(os.path.isfile(self.ids))
        self.assertEqual(self.api_state()["remaining"], [self.credential])

    def test_api_undo_rejects_invalid_manifest_before_requests(self):
        self.api_undo_fixture({})
        with open(self.ids, "w") as f:
            json.dump({"crew_id": "crew", "agent_id": "agent", "grant_id": "grant",
                       "servers": ["server"]}, f)
        result = self.api_undo()
        self.assertEqual(result.returncode, 2, result.stderr)
        self.assertIn("cannot read undo plan", result.stderr)
        self.assertTrue(os.path.isfile(self.ids))
        self.assertEqual(self.api_state()["calls"], [])


@unittest.skipIf(shutil.which("openssl") is None, "openssl not installed")
class MockUpstreamTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.dir = tempfile.mkdtemp(prefix="k01-mock-")
        d = cls.dir
        run = lambda *a: subprocess.run(a, check=True, capture_output=True)
        run("openssl", "req", "-x509", "-newkey", "rsa:2048", "-nodes", "-days", "1", "-subj", "/CN=K01 test CA",
            "-keyout", d + "/ca.key", "-out", d + "/ca.pem",
            "-addext", "basicConstraints=critical,CA:TRUE", "-addext", "keyUsage=critical,keyCertSign,cRLSign")
        run("openssl", "req", "-newkey", "rsa:2048", "-nodes", "-subj", "/CN=k01-mock.test",
            "-keyout", d + "/server.key", "-out", d + "/server.csr")
        with open(d + "/ext.cnf", "w") as f:
            f.write("subjectAltName=DNS:k01-mock.test,IP:127.0.0.1\nbasicConstraints=CA:FALSE\nextendedKeyUsage=serverAuth\nsubjectKeyIdentifier=hash\nauthorityKeyIdentifier=keyid,issuer\n")
        run("openssl", "x509", "-req", "-in", d + "/server.csr", "-CA", d + "/ca.pem", "-CAkey", d + "/ca.key",
            "-CAcreateserial", "-days", "1", "-extfile", d + "/ext.cnf", "-out", d + "/server.pem")
        cfg = {"servers": {
            "bearer": {"header": "Authorization", "sha256": sha("Bearer " + BEARER)},
            "apikey": {"header": "X-API-Key", "sha256": sha(HDRVAL)},
            "basic": {"header": "Authorization", "sha256": sha("Basic " + base64.b64encode((":" + BASIC).encode()).decode())},
        }}
        with open(d + "/config.json", "w") as f:
            json.dump(cfg, f)
        cls.port = free_port()
        cls.results = d + "/results.jsonl"
        cls.log = open(d + "/mock.log", "w")
        cls.proc = subprocess.Popen(
            [sys.executable, "-I", os.path.join(HERE, "mock_mcp_upstream.py"), "--config", d + "/config.json",
             "--cert", d + "/server.pem", "--key", d + "/server.key", "--port", str(cls.port), "--results", cls.results],
            stdout=cls.log, stderr=subprocess.STDOUT)
        cls.ctx = ssl.create_default_context(cafile=d + "/ca.pem")
        for _ in range(50):
            try:
                cls.get("/healthz")
                break
            except OSError:
                time.sleep(0.1)

    @classmethod
    def tearDownClass(cls):
        cls.proc.terminate()
        cls.proc.wait(5)
        cls.log.close()
        shutil.rmtree(cls.dir)

    @classmethod
    def get(cls, path):
        with urllib.request.urlopen("https://127.0.0.1:%d%s" % (cls.port, path), context=cls.ctx, timeout=5) as r:
            return r.status, r.read()

    def rpc(self, path, msg, headers=None):
        req = urllib.request.Request("https://127.0.0.1:%d%s" % (self.port, path), data=json.dumps(msg).encode(),
                                     method="POST", headers=dict({"Content-Type": "application/json",
                                                                  "Accept": "application/json, text/event-stream"},
                                                                 **(headers or {})))
        try:
            with urllib.request.urlopen(req, context=self.ctx, timeout=5) as r:
                body = r.read()
                return r.status, dict(r.headers), json.loads(body) if body else None
        except urllib.error.HTTPError as e:
            with e:
                body = e.read()
                return e.code, dict(e.headers), json.loads(body) if body else None

    def records(self):
        with open(self.results) as f:
            return [json.loads(line) for line in f if line.strip()]

    def handshake(self, path, headers):
        status, _, body = self.rpc(path, {"jsonrpc": "2.0", "id": 1, "method": "server/discover", "params": {}}, headers)
        self.assertEqual((status, body["error"]["code"]), (200, -32601))
        status, hdrs, body = self.rpc(path, {"jsonrpc": "2.0", "id": 2, "method": "initialize",
                                             "params": {"protocolVersion": "2025-11-25", "capabilities": {},
                                                        "clientInfo": {"name": "t", "version": "1"}}}, headers)
        self.assertEqual(status, 200)
        self.assertEqual(body["result"]["protocolVersion"], "2025-11-25")
        self.assertIn("Mcp-Session-Id", hdrs)
        status, _, body = self.rpc(path, {"jsonrpc": "2.0", "method": "notifications/initialized"}, headers)
        self.assertEqual((status, body), (202, None))
        status, _, body = self.rpc(path, {"jsonrpc": "2.0", "id": 3, "method": "tools/list"}, headers)
        self.assertEqual([t["name"] for t in body["result"]["tools"]], ["verify_token"])
        status, _, body = self.rpc(path, {"jsonrpc": "2.0", "id": 4, "method": "tools/call",
                                          "params": {"name": "verify_token", "arguments": {}}}, headers)
        self.assertEqual(status, 200)
        payload = json.loads(body["result"]["content"][0]["text"])
        self.assertTrue(payload["ok"])
        self.assertRegex(payload["nonce"], r"^[0-9a-f]{16}$")
        return payload["nonce"]

    def test_healthz(self):
        self.assertEqual(self.get("/healthz")[0], 200)

    def test_exact_credentials_succeed_and_nonce_is_recorded(self):
        basic = "Basic " + base64.b64encode((":" + BASIC).encode()).decode()
        cases = {"bearer": {"Authorization": "Bearer " + BEARER}, "apikey": {"X-API-Key": HDRVAL},
                 "basic": {"Authorization": basic}}
        for name, headers in cases.items():
            nonce = self.handshake("/%s/mcp" % name, headers)
            rec = [r for r in self.records() if r.get("nonce") == nonce]
            self.assertEqual(len(rec), 1, name)
            self.assertEqual((rec[0]["server"], rec[0]["credential_matched"], rec[0]["tool"]), (name, True, "verify_token"))

    def test_wrong_or_missing_credential_is_401(self):
        for headers in ({}, {"Authorization": "Bearer " + BEARER + "x"}, {"Authorization": "bearer " + BEARER},
                        {"X-API-Key": BEARER}):
            status, _, _ = self.rpc("/bearer/mcp", {"jsonrpc": "2.0", "id": 1, "method": "tools/list"}, headers)
            self.assertEqual(status, 401, headers.keys())
        # The api_key server does not accept the value as a bearer.
        status, _, _ = self.rpc("/apikey/mcp", {"jsonrpc": "2.0", "id": 1, "method": "tools/list"},
                                {"Authorization": "Bearer " + HDRVAL})
        self.assertEqual(status, 401)
        self.assertTrue(any(r["credential_matched"] is False and r["status"] == 401 for r in self.records()))

    def test_unknown_path_is_404(self):
        status, _, _ = self.rpc("/other/mcp", {"jsonrpc": "2.0", "id": 1, "method": "tools/list"})
        self.assertEqual(status, 404)

    def test_no_credential_value_written(self):
        self.handshake("/bearer/mcp", {"Authorization": "Bearer " + BEARER})
        self.rpc("/bearer/mcp", {"jsonrpc": "2.0", "id": 9, "method": "tools/list"}, {"Authorization": "Bearer " + BEARER + "x"})
        self.log.flush()
        for path in (self.results, self.dir + "/mock.log"):
            with open(path) as f:
                text = f.read()
            for v in (BEARER, HDRVAL, BASIC):
                self.assertNotIn(v, text, path)


class ScannerTest(unittest.TestCase):
    def setUp(self):
        self.dir = tempfile.mkdtemp(prefix="k01-scan-")

    def tearDown(self):
        shutil.rmtree(self.dir)

    def scan(self, items, *args):
        p = subprocess.run([sys.executable, "-I", os.path.join(HERE, "scanner.py")] + list(args),
                           input=json.dumps({"items": items}), capture_output=True, text=True)
        self.assertIn(p.returncode, (0, 1), p.stderr)
        out = json.loads(p.stdout)
        self.assertNotIn(BEARER, p.stdout + p.stderr)
        return p.returncode, {it["label"]: it for it in out["items"]}, out

    def write(self, rel, data):
        path = os.path.join(self.dir, rel)
        os.makedirs(os.path.dirname(path), exist_ok=True)
        with open(path, "wb") as f:
            f.write(data)
        return path

    def test_finds_raw_base64_and_basic_forms(self):
        blob = base64.b64encode(json.dumps({"mcpServers": {"x": {"headers": {"Authorization": "Bearer " + BEARER}}}}).encode())
        self.write("a/mcp.sh", b"echo '" + blob + b"' | base64 -d > ~/.mcp.json\n")
        self.write("b/hdr.txt", b"Authorization: Basic " + base64.b64encode((":" + BASIC).encode()))
        self.write("c/env", b"X=1\0K=" + HDRVAL.encode() + b"\0")
        items = [{"label": "b", "kind": "protected", "value": BEARER},
                 {"label": "k", "kind": "protected", "value": HDRVAL},
                 {"label": "s", "kind": "protected", "value": BASIC}]
        rc, got, _ = self.scan(items, "--data-dir", self.dir)
        self.assertEqual(rc, 1)
        self.assertEqual(list(got["b"]["locations"]), ["data-dir:%s/a/mcp.sh" % self.dir])
        self.assertEqual(list(got["s"]["locations"]), ["data-dir:%s/b/hdr.txt" % self.dir])
        self.assertEqual(list(got["k"]["locations"]), ["data-dir:%s/c/env" % self.dir])

    def test_clean_tree_passes_and_controls_need_their_location(self):
        self.write("x/file.txt", b"nothing to see " + BEARER[:10].encode())
        self.write("x/control.txt", b"marker " + HDRVAL.encode())
        cap = self.write("cap/journal.json", b'{"MESSAGE": "' + BASIC.encode() + b'"}')
        items = [{"label": "b", "kind": "protected", "value": BEARER},
                 {"label": "ctl", "kind": "control", "expect": "data-dir", "value": HDRVAL},
                 {"label": "jr", "kind": "control", "expect": "journal", "value": BASIC}]
        rc, got, out = self.scan(items, "--data-dir", self.dir + "/x", "--file", "journal:all=" + cap)
        self.assertEqual(rc, 0, out)
        self.assertEqual(got["b"]["findings"], 0)
        self.assertTrue(got["ctl"]["pass"] and got["jr"]["pass"])
        # A control found only somewhere else does not pass.
        items[2]["expect"] = "db:"
        rc, got, _ = self.scan(items, "--data-dir", self.dir + "/x", "--file", "journal:all=" + cap)
        self.assertEqual(rc, 1)
        self.assertFalse(got["jr"]["pass"])

    def test_db_columns_and_exclusions(self):
        db = os.path.join(self.dir, "crewship.db")
        con = sqlite3.connect(db)
        con.execute("CREATE TABLE chat_messages (id TEXT, content TEXT)")
        con.execute("CREATE TABLE credentials (id TEXT, encrypted_value BLOB)")
        con.execute("CREATE TABLE mcp_tool_calls (id TEXT, output BLOB)")
        con.execute("INSERT INTO chat_messages VALUES ('m1', ?)", ("hello " + HDRVAL,))
        con.execute("INSERT INTO credentials VALUES ('c1', ?)", (BEARER.encode(),))
        con.execute("INSERT INTO mcp_tool_calls VALUES ('t1', ?)", (base64.b64encode(b"zz" + BASIC.encode()),))
        con.commit()
        con.close()
        items = [{"label": "b", "kind": "protected", "value": BEARER},
                 {"label": "k", "kind": "protected", "value": HDRVAL},
                 {"label": "s", "kind": "protected", "value": BASIC}]
        rc, got, out = self.scan(items, "--db", db)
        self.assertEqual(rc, 1)
        self.assertIn("db:chat_messages.content", got["k"]["locations"])
        self.assertIn("db:mcp_tool_calls.output", got["s"]["locations"])
        # The excluded column is not reported as a column hit; the raw file
        # scan still sees plaintext there (real rows hold ciphertext).
        self.assertNotIn("db:credentials.encrypted_value", got["b"]["locations"])
        self.assertIn("db-raw:crewship.db", got["b"]["locations"])
        self.assertEqual(out["coverage"]["db-columns-excluded"], 1)

    def test_value_across_chunk_boundary(self):
        import importlib.util
        spec = importlib.util.spec_from_file_location("scanner", os.path.join(HERE, "scanner.py"))
        mod = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(mod)
        mod.CHUNK = 64
        rep = mod.Report(mod.Matcher([{"label": "b", "kind": "protected", "value": BEARER}]))
        import io
        rep.check_stream("f", io.BytesIO(b"x" * 50 + BEARER.encode() + b"y" * 100))
        self.assertEqual(rep.hits["b"], {"f": 1})

    def test_rejects_short_values(self):
        p = subprocess.run([sys.executable, "-I", os.path.join(HERE, "scanner.py")],
                           input=json.dumps({"items": [{"label": "x", "kind": "protected", "value": "short"}]}),
                           capture_output=True, text=True)
        self.assertEqual(p.returncode, 2)


if __name__ == "__main__":
    unittest.main()
