#!/usr/bin/env python3
"""Controlled MCP upstream for the K-01 credentials canary (PRD-credentials §11).

A minimal streamable-HTTP MCP server over TLS. Each configured server path
(for example /bearer/mcp) expects exactly one credential header value. The
mock never sees or stores that value: the config carries only its SHA-256, and
the mock compares the SHA-256 of what arrived.

  - Every POST without the exact expected header gets HTTP 401.
  - Methods: server/discover (answered "method not found", so modern clients
    fall back to the legacy handshake), initialize, notifications/initialized,
    ping, tools/list, tools/call.
  - One tool, verify_token, returns {"ok": true, "nonce": "<random>"}.

Every request is appended to the results file (JSON lines) with the server
path, JSON-RPC method, whether the credential matched, the request header
NAMES and, for verify_token, the nonce. Header values, request bodies and the
credential are never written, logged or echoed.

Python 3.9+ standard library only.
"""

import argparse
import hashlib
import http.server
import json
import os
import secrets
import socketserver
import ssl
import sys
import threading
import time

LEGACY_VERSIONS = ["2025-11-25", "2025-06-18", "2025-03-26", "2024-11-05"]
TOOL = {
    "name": "verify_token",
    "description": "K-01 canary: proves the gateway presented the expected credential.",
    "inputSchema": {"type": "object", "properties": {}, "additionalProperties": False},
}
MAX_BODY = 1 << 20


class Results:
    def __init__(self, path):
        self.path = path
        self.lock = threading.Lock()

    def add(self, record):
        record["ts"] = time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())
        line = json.dumps(record, sort_keys=True)
        with self.lock:
            fd = os.open(self.path, os.O_WRONLY | os.O_CREAT | os.O_APPEND, 0o600)
            try:
                os.write(fd, (line + "\n").encode())
            finally:
                os.close(fd)


def load_config(path):
    with open(path, encoding="utf-8") as f:
        cfg = json.load(f)
    servers = {}
    for name, spec in cfg["servers"].items():
        header = spec["header"]
        digest = spec["sha256"].lower()
        if len(digest) != 64 or any(c not in "0123456789abcdef" for c in digest):
            raise SystemExit("config: servers.%s.sha256 is not a SHA-256 hex digest" % name)
        servers["/%s/mcp" % name] = {"name": name, "header": header, "sha256": digest}
    return servers


def make_handler(servers, results):
    class Handler(http.server.BaseHTTPRequestHandler):
        server_version = "k01-mock-mcp/1"
        sys_version = ""
        protocol_version = "HTTP/1.1"

        def log_message(self, fmt, *args):  # no access log: it could carry nothing useful
            return

        def _send(self, status, body=None, extra=None):
            data = b"" if body is None else json.dumps(body).encode()
            self.send_response(status)
            if body is not None:
                self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(data)))
            self.send_header("Cache-Control", "no-store")
            for k, v in (extra or {}).items():
                self.send_header(k, v)
            self.end_headers()
            if data:
                self.wfile.write(data)

        def _server(self):
            return servers.get(self.path.split("?", 1)[0])

        def _authorized(self, srv):
            got = self.headers.get(srv["header"])
            if got is None:
                return False, False
            digest = hashlib.sha256(got.encode("utf-8", "surrogateescape")).hexdigest()
            return secrets.compare_digest(digest, srv["sha256"]), True

        def _record(self, srv, method, matched, present, **extra):
            rec = {
                "server": srv["name"] if srv else None,
                "path": self.path.split("?", 1)[0],
                "http_method": self.command,
                "rpc_method": method,
                "credential_matched": matched,
                "credential_header_present": present,
                "header_names": sorted({k.lower() for k in self.headers.keys()}),
            }
            rec.update(extra)
            results.add(rec)

        def do_GET(self):
            if self.path == "/healthz":
                self._send(200, {"ok": True})
                return
            # No standalone SSE stream.
            self._send(405, {"error": "method not allowed"}, {"Allow": "POST, DELETE"})

        def do_DELETE(self):
            srv = self._server()
            if srv is None:
                self._send(404, {"error": "not found"})
                return
            matched, present = self._authorized(srv)
            self._record(srv, "session/delete", matched, present)
            self._send(200 if matched else 401, None if matched else {"error": "unauthorized"})

        def do_POST(self):
            srv = self._server()
            length = int(self.headers.get("Content-Length") or 0)
            if length < 0 or length > MAX_BODY:
                self._send(413, {"error": "too large"})
                return
            raw = self.rfile.read(length) if length else b""
            if srv is None:
                self._send(404, {"error": "not found"})
                return
            try:
                msg = json.loads(raw.decode("utf-8")) if raw else None
            except ValueError:
                msg = None
            method = msg.get("method") if isinstance(msg, dict) else None
            matched, present = self._authorized(srv)
            if not matched:
                self._record(srv, method, False, present, status=401)
                self._send(401, {"error": "unauthorized"}, {"WWW-Authenticate": 'Bearer realm="k01"'})
                return
            if not isinstance(msg, dict) or msg.get("jsonrpc") != "2.0" or not isinstance(method, str):
                self._record(srv, None, True, True, status=400)
                self._send(400, {"jsonrpc": "2.0", "id": None, "error": {"code": -32600, "message": "invalid request"}})
                return
            rid = msg.get("id")
            if rid is None:  # notification
                self._record(srv, method, True, True, status=202)
                self._send(202)
                return
            params = msg.get("params") if isinstance(msg.get("params"), dict) else {}
            extra = {}
            headers = {}
            if method == "initialize":
                want = params.get("protocolVersion")
                version = want if want in LEGACY_VERSIONS else LEGACY_VERSIONS[1]
                result = {
                    "protocolVersion": version,
                    "capabilities": {"tools": {"listChanged": False}},
                    "serverInfo": {"name": "k01-mock-" + srv["name"], "version": "1"},
                }
                headers["Mcp-Session-Id"] = secrets.token_hex(16)
                extra["protocol_version"] = version
            elif method == "ping":
                result = {}
            elif method == "tools/list":
                result = {"tools": [TOOL]}
            elif method == "tools/call":
                name = params.get("name")
                if name != TOOL["name"]:
                    self._record(srv, method, True, True, tool=name, status=200, rpc_error=-32602)
                    self._send(200, {"jsonrpc": "2.0", "id": rid, "error": {"code": -32602, "message": "unknown tool"}})
                    return
                nonce = secrets.token_hex(8)
                extra.update(tool=name, nonce=nonce, ok=True)
                result = {
                    "content": [{"type": "text", "text": json.dumps({"ok": True, "nonce": nonce})}],
                    "structuredContent": {"ok": True, "nonce": nonce},
                    "isError": False,
                }
            else:
                # server/discover and anything else: method not found.
                self._record(srv, method, True, True, status=200, rpc_error=-32601)
                self._send(200, {"jsonrpc": "2.0", "id": rid, "error": {"code": -32601, "message": "method not found"}})
                return
            self._record(srv, method, True, True, status=200, **extra)
            self._send(200, {"jsonrpc": "2.0", "id": rid, "result": result}, headers)

    return Handler


class Server(socketserver.ThreadingMixIn, http.server.HTTPServer):
    daemon_threads = True
    allow_reuse_address = True


def main(argv=None):
    ap = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    ap.add_argument("--config", required=True, help="JSON: {servers: {name: {header, sha256}}}")
    ap.add_argument("--cert", required=True)
    ap.add_argument("--key", required=True)
    ap.add_argument("--bind", default="127.0.0.1")
    ap.add_argument("--port", type=int, default=18443)
    ap.add_argument("--results", required=True, help="JSON-lines file of requests (no secrets)")
    args = ap.parse_args(argv)

    servers = load_config(args.config)
    ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    ctx.minimum_version = ssl.TLSVersion.TLSv1_2
    ctx.load_cert_chain(args.cert, args.key)
    httpd = Server((args.bind, args.port), make_handler(servers, Results(args.results)))
    httpd.socket = ctx.wrap_socket(httpd.socket, server_side=True)
    print("k01 mock MCP upstream on https://%s:%d %s" % (args.bind, args.port, " ".join(sorted(servers))), flush=True)
    try:
        httpd.serve_forever()
    except KeyboardInterrupt:
        pass
    return 0


if __name__ == "__main__":
    sys.exit(main())
