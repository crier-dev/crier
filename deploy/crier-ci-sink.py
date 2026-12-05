#!/usr/bin/env python3
"""Crier CI echo sink — webhook receiver for the bunker-e2e matrix blocking cell.

Tracked copy of the runner sink (previously only at ~/bin/crier-ci-sink.py,
outside the repo — INT-CI-052). scripts/with-ci-echo-sink.sh starts this file
runner-locally when SINK_URL is unreachable, and deploy/install-ci-sink.sh
installs it to the systemd unit's ExecStart target.

The matrix configures the agent with schema_template=openai-compatible, so the
server POSTs an OpenAI-shaped envelope and extracts the reply from
choices.0.message.content. This receiver answers that contract with an
uppercase ECHO (probe checks body contains 'ECHO'). Path-agnostic (the matrix
posts to /hooks/blocking). Also answers /health and /stats with 200.

Serves 0.0.0.0:PORT (systemd user unit: crier-ci-sink.service, default 19012).
Stdlib only — no requests, no register() (the matrix registers its own agent).

Replaces the ad-hoc sink that died between 08:03Z and 08:05Z on 2026-08-24
(causing bunker-e2e run 32704314865 to fail with connection refused).
"""
import json
import sys
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

PORT = int(sys.argv[1]) if len(sys.argv) > 1 else 19012


class H(BaseHTTPRequestHandler):
    def do_POST(self):  # noqa: N802 (http.server naming)
        n = int(self.headers.get("Content-Length", 0))
        raw = self.rfile.read(n) if n else b"{}"
        try:
            data = json.loads(raw)
        except Exception:
            data = {}
        text = "no text"
        msgs = data.get("messages") or []  # openai-compatible envelope
        if msgs:
            text = msgs[-1].get("content", "")
        elif isinstance(data.get("payload"), dict) and isinstance(
            data["payload"].get("text"), str
        ):
            text = data["payload"]["text"]
        print(f"[ci-sink] POST {self.path} -> ECHO: {text[:80]}", flush=True)
        reply = {"choices": [{"message": {"role": "assistant",
                                          "content": f"ECHO: {text}"}}]}
        body = json.dumps(reply).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def do_GET(self):  # noqa: N802
        body = b'{"status":"ok"}'
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, *a):
        pass


if __name__ == "__main__":
    print(f"[ci-sink] listening on 0.0.0.0:{PORT}", flush=True)
    ThreadingHTTPServer(("0.0.0.0", PORT), H).serve_forever()
