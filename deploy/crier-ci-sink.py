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

Parent-death binding (INT-CI-052 R2): when the CI wrapper starts this sink it
sets CRIER_CI_SINK_PDEATHSIG=1; the sink then asks Linux (prctl) to SIGTERM it
the moment the wrapper dies. No shell trap can catch a SIGKILL'd wrapper, so
this is the only guarantee that a killed wrapper cannot orphan the sink and
leave the port occupied for the next run. When the variable is unset (the
systemd service), behavior is unchanged.

Replaces the ad-hoc sink that died between 08:03Z and 08:05Z on 2026-08-24
(causing bunker-e2e run 32704314865 to fail with connection refused).
"""
import json
import os
import signal
import sys
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

PORT = int(sys.argv[1]) if len(sys.argv) > 1 else 19012
PARENT_PID = os.getppid()

PR_SET_PDEATHSIG = 1  # linux/prctl.h


def bind_parent_death_signal():
    """SIGTERM this process when the parent (the CI wrapper) dies.

    Only active when CRIER_CI_SINK_PDEATHSIG=1 (set by the wrapper for the
    sink it starts); a no-op otherwise, so the systemd service is unaffected.
    """
    if os.environ.get("CRIER_CI_SINK_PDEATHSIG") != "1":
        return
    try:
        import ctypes

        libc = ctypes.CDLL("libc.so.6", use_errno=True)
        libc.prctl.argtypes = [
            ctypes.c_int,
            ctypes.c_ulong,
            ctypes.c_ulong,
            ctypes.c_ulong,
            ctypes.c_ulong,
        ]
        libc.prctl.restype = ctypes.c_int
        if libc.prctl(PR_SET_PDEATHSIG, signal.SIGTERM, 0, 0, 0) != 0:
            print(
                "[ci-sink] prctl(PR_SET_PDEATHSIG) failed — sink may outlive its parent",
                file=sys.stderr,
                flush=True,
            )
            return
    except Exception as exc:  # non-glibc (musl) or hardened env: warn, don't crash
        print(
            f"[ci-sink] parent-death signal unavailable: {exc}",
            file=sys.stderr,
            flush=True,
        )
        return
    if os.getppid() != PARENT_PID:
        # The parent died between our start and the prctl call — don't linger.
        print("[ci-sink] parent already gone after prctl — exiting", flush=True)
        sys.exit(0)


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
    bind_parent_death_signal()
    print(f"[ci-sink] listening on 0.0.0.0:{PORT}", flush=True)
    ThreadingHTTPServer(("0.0.0.0", PORT), H).serve_forever()
