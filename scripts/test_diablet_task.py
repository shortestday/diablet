"""Bridge contract with a local API. Needs no real model or credentials."""
import http.server
import json
from pathlib import Path
import secrets
import subprocess
import sys
import tempfile
import threading
import unittest


class TaskBridge(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.token_file = Path(directory.name) / "key"
        token = "dbt_" + secrets.token_hex(32)
        self.token_file.write_text(token + "\n")
        self.token_file.chmod(0o600)
        self.calls = []
        calls = self.calls

        class API(http.server.BaseHTTPRequestHandler):
            def log_message(self, *args):
                pass

            def execute(self):
                size = int(self.headers.get("Content-Length", 0))
                payload = json.loads(self.rfile.read(size) or b"{}")
                calls.append((self.command, self.path, payload))
                if self.headers.get("Authorization") != "Bearer " + token:
                    self.send_error(401)
                    return
                if payload.get("prompt") == "redirigir":
                    self.send_response(307)
                    self.send_header("Location", "/ajeno")
                    self.end_headers()
                    return
                if self.command == "GET":
                    self.send_response(200)
                    result = {"id": "sc_1", "status": "completed", "response": "yes"}
                else:
                    self.send_response(202)
                    result = {"id": "sc_1", "status": "running"}
                self.end_headers()
                self.wfile.write(json.dumps(result).encode())

            do_GET = do_POST = execute

        server = http.server.HTTPServer(("127.0.0.1", 0), API)
        self.url = "http://127.0.0.1:" + str(server.server_port)
        threading.Thread(target=server.serve_forever, daemon=True).start()
        self.addCleanup(server.server_close)
        self.addCleanup(server.shutdown)

    def cli(self, prompt, *mode, ok=True):
        script = Path(__file__).with_name("diablet_task.py")
        result = subprocess.run([sys.executable, script, "--url", self.url, "--token-file",
                                 self.token_file, *mode], input=prompt, text=True,
                                capture_output=True, timeout=6)
        self.assertNotIn("dbt_", result.stderr + result.stdout)
        self.assertEqual(result.returncode == 0, ok, result.stderr)
        return result.stdout.strip()

    def test_submit_once(self):
        self.assertEqual(self.cli("query"), "yes")
        self.assertEqual([(m, p) for m, p, _ in self.calls],
                         [("POST", "/api/tasks"), ("GET", "/api/tasks/sc_1")])
        self.assertEqual(self.calls[0][2]["prompt"], "query")
        self.assertEqual(self.cli("query", "--submit"), "sc_1")

    def test_reject_unsafe_input(self):
        self.cli("redirigir", ok=False)
        self.cli("", "--get", "../config", ok=False)
        self.cli("orden", "--url", "http://equipo.invalid", ok=False)
        self.cli("x" * (1 << 20), ok=False)
        self.token_file.chmod(0o644)
        self.cli("orden", ok=False)
        self.assertEqual(len(self.calls), 1)
