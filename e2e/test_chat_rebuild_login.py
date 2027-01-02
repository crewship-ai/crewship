"""Loopback-only browser regression for the fixture login in chat-rebuild-live.py."""
from contextlib import contextmanager
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import os
from pathlib import Path
import runpy
import threading
import unittest
from unittest.mock import patch

from playwright.sync_api import sync_playwright


sign_in = runpy.run_path(str(Path(__file__).with_name("chat-rebuild-live.py")))["sign_in"]
CREDENTIALS = {"E2E_EMAIL": "test@example.invalid", "E2E_PASSWORD": "local fixture value"}


@contextmanager
def server():
    class Handler(BaseHTTPRequestHandler):
        def do_GET(self):
            if self.path == "/login" and self.server.scenario == "navigation":
                self.send_response(302)
                self.send_header("Location", self.server.other + "/login")
                self.end_headers()
                return
            action = self.server.other if self.server.scenario == "form" else "/"
            html = f"""<form action="{action}" onsubmit="login(event)">
                <input id="email"><input id="password"><button type="submit">Login</button></form>
                <script>
                async function login(event) {{
                    event.preventDefault();
                    try {{
                        await fetch('/api/auth/callback/credentials', {{
                            method: 'POST', headers: {{'Content-Type': 'application/json'}},
                            body: JSON.stringify({{email: email.value, password: password.value, csrfToken: 'fixture'}})
                        }});
                    }} finally {{ location.replace('/complete'); }}
                }}
                </script>""".encode()
            self.send_response(200)
            self.send_header("Content-Type", "text/html")
            self.end_headers()
            self.wfile.write(html)

        def do_POST(self):
            self.server.posts.append(json.loads(self.rfile.read(int(self.headers["Content-Length"]))))
            if self.server.scenario == "callback":
                self.send_response(307)
                self.send_header("Location", self.server.other + "/complete")
            else:
                self.send_response(200)
            self.end_headers()

        def log_message(self, *args):
            pass

    with ThreadingHTTPServer(("127.0.0.1", 0), Handler) as http:
        http.posts = []
        http.scenario = ""
        http.other = ""
        http.origin = f"http://127.0.0.1:{http.server_port}"
        thread = threading.Thread(target=http.serve_forever)
        thread.start()
        try:
            yield http
        finally:
            http.shutdown()
            thread.join()


class LiveChatLoginTest(unittest.TestCase):
    def test_only_the_trusted_callback_receives_fixture_credentials(self):
        with server() as trusted, server() as other, sync_playwright() as pw, patch.dict(os.environ, CREDENTIALS):
            browser = pw.chromium.launch(channel="chrome")
            try:
                trusted.other = other.origin
                for scenario in ("success", "navigation", "form", "callback"):
                    with self.subTest(scenario=scenario):
                        trusted.scenario = scenario
                        trusted.posts.clear()
                        if scenario == "success":
                            page = sign_in(browser, trusted.origin, "fixture-workspace")
                            self.assertEqual(page.url, trusted.origin + "/complete")
                            page.context.close()
                        else:
                            with self.assertRaises(AssertionError):
                                sign_in(browser, trusted.origin, "fixture-workspace")
                        self.assertEqual(other.posts, [])
                        expected = [{"email": CREDENTIALS["E2E_EMAIL"], "password": CREDENTIALS["E2E_PASSWORD"],
                                     "csrfToken": "fixture"}] if scenario in ("success", "callback") else []
                        self.assertEqual(trusted.posts, expected)
            finally:
                browser.close()


if __name__ == "__main__":
    unittest.main()
