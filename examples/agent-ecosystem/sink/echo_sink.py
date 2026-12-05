# echo sink — the simplest agent in the mesh: receives webhook deliveries,
# replies ECHO:<text> (blocking), counts deliveries for the battery.
import json, os, threading, time
import urllib.error
import urllib.request
from pathlib import Path

from http.server import BaseHTTPRequestHandler, HTTPServer

PORT = int(os.environ.get("PORT", "9002"))
CRIER = os.environ.get("CRIER_URL", "http://crier:8767")
LOCK = threading.Lock()
COUNT = {"deliveries": 0, "batches": 0}
REGISTRATION_TEMPLATE = json.loads(
    Path(__file__).with_name("registration-payloads.json").read_text()
)["sink"]
# Registration state, served on /ready: an unregistered sink must never look
# ready (INT-CI-007 — the battery used to see "ready" and then eat 404s).
REG = {"registered": False, "last_status": None, "last_body": ""}


class _Resp:
    """The slice of the requests.Response surface the sink actually uses."""

    def __init__(self, status, text):
        self.status_code = status
        self.text = text

    @property
    def ok(self):
        return self.status_code < 400


def _request(method, url, payload=None, timeout=3):
    """Stdlib-only HTTP call (QA-CRIER-074 — no third-party 'requests').

    urllib raises HTTPError for any non-2xx status; that error carries the
    response, so it is returned, not raised — matching requests' behavior of
    returning a response object for every status code. Transport failures
    (connection refused, timeout) still raise, as they did with requests.
    """
    data = json.dumps(payload).encode() if payload is not None else None
    headers = {"Content-Type": "application/json"} if payload is not None else {}
    req = urllib.request.Request(url, data=data, headers=headers, method=method)
    try:
        with urllib.request.urlopen(req, timeout=timeout) as r:
            return _Resp(r.status, r.read().decode(errors="replace"))
    except urllib.error.HTTPError as e:
        return _Resp(e.code, e.read().decode(errors="replace"))


def register():
    """Self-register with crier as the 'sink' agent (blocking webhook).

    `POST /agents` decodes the `webhook` object STRICTLY — an unknown key is a
    400 at registration, not a silent drop (d97b777, DF-CRIER-150). The accepted
    keys are exactly `url, auth_type, auth_value_ref, schema_template,
    custom_schema, delivery_mode, batch, retries, timeout_ms`, so a webhook-level
    `response_map` is refused. Reply extraction lives on
    `custom_schema.response_map`; `schema_template: "generic"` needs none (the
    template's own default, `raw`, returns the response body).
    """
    import secrets
    pub = secrets.token_hex(32)
    # The checked-in payload is the contract source shared with the push-time
    # Go gate. Copy it before filling runtime-only values so retries stay clean.
    body = json.loads(json.dumps(REGISTRATION_TEMPLATE))
    body["public_key"] = pub
    body["webhook"]["url"] = f"http://sink:{PORT}/hook"

    def attempt():
        r = _request("POST", f"{CRIER}/agents", body, timeout=3)
        with LOCK:
            REG["last_status"] = r.status_code
            REG["last_body"] = r.text[:300]
        if r.status_code == 409:
            # crier never overwrites a registration, and its 409 also covers
            # "same id, different public_key". Accepting it would preserve
            # whatever webhook config an EARLIER process registered — on
            # 2026-11-16 that stale row is what let one battery run pass and
            # the next fail on the SAME sha (INT-CI-039). Replace the row so
            # the contract crier delivers through is always this payload.
            try:
                drop = _request("DELETE", f"{CRIER}/agents/{body['id']}", timeout=3)
                if drop.status_code not in (204, 404):
                    print(f"sink stale registration could not be replaced: "
                          f"HTTP {drop.status_code} — {drop.text[:200]}", flush=True)
            except Exception as e:
                print(f"sink stale registration replace error: {type(e).__name__}: {e}", flush=True)
            r = _request("POST", f"{CRIER}/agents", body, timeout=3)
            with LOCK:
                REG["last_status"] = r.status_code
                REG["last_body"] = r.text[:300]
        return r

    for _ in range(30):
        try:
            r = attempt()
            if r.status_code in (200, 201):
                with LOCK:
                    REG["registered"] = True
                print(f"sink registered with crier: {r.status_code}", flush=True)
                return
            # A rejected registration must be impossible to miss: the server's
            # response body names the exact field it refused. flush=True — the
            # container's stdout is block-buffered, so an unflushed line here
            # would never reach `docker compose logs sink`.
            print(f"sink registration REJECTED: HTTP {r.status_code} — {r.text[:300]}", flush=True)
        except Exception as e:
            with LOCK:
                REG["last_body"] = f"{type(e).__name__}: {e}"[:300]
            print(f"sink registration error: {type(e).__name__}: {e}", flush=True)
        time.sleep(1)
    print("sink: could not register with crier — "
          f"last HTTP {REG['last_status']} body {REG['last_body']}", flush=True)


class H(BaseHTTPRequestHandler):
    def _send(self, code, obj):
        body = json.dumps(obj).encode()
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        # INT-CI-039: echo the per-delivery token crier sent, byte-identically.
        # crier's blocking driver rejects a reply that does not return it
        # (internal/webhook/driver.go → ErrResponseTokenMismatch, permanent →
        # 502). The single source is THIS request's header — never env, never a
        # cached "last token", so concurrent deliveries each answer with their
        # own proof. Absent header ⇒ absent response header.
        token = self.headers.get("X-Crier-Response-Token")
        if token:
            self.send_header("X-Crier-Response-Token", token)
        self.end_headers()
        self.wfile.write(body)

    def do_POST(self):
        n = int(self.headers.get("Content-Length", 0))
        raw = self.rfile.read(n) if n else b"{}"
        try:
            data = json.loads(raw)
        except Exception:
            data = {"raw": raw.decode(errors="replace")}
        with LOCK:
            COUNT["deliveries"] += 1
            if self.headers.get("X-Crier-Event") == "batch":
                COUNT["batches"] += 1
                COUNT["deliveries"] += len(data.get("messages", [])) - 1
        # blocking reply: the message payload text, echoed. The fallback carries
        # NO prefix of its own — the single "ECHO: " is added by the reply
        # builder below, so a wrong-shape payload answers "ECHO: no text"
        # (DF-CRIER-274; it used to read "ECHO: ECHO: no text").
        text = "no text"
        if isinstance(data, dict):
            payload = data.get("payload")
            if isinstance(payload, dict) and isinstance(payload.get("text"), str):
                text = payload["text"]
            elif isinstance(payload, str):
                text = payload
        self._send(200, {"reply": "ECHO: " + text})

    def do_GET(self):
        if self.path == "/stats":
            with LOCK:
                self._send(200, dict(COUNT))
        elif self.path == "/health":
            self._send(200, {"status": "ok"})
        elif self.path == "/ready":
            # Live check: re-register if crier lost us (restart/recreate).
            # 200 ONLY once registered; until then 503 carrying the last
            # registration status + body, so a failed registration cannot
            # masquerade as readiness (INT-CI-007). The process stays alive.
            ok = False
            try:
                ok = _request("GET", f"{CRIER}/agents/sink", timeout=3).ok
            except Exception:
                pass
            if not ok:
                register()
                try:
                    ok = _request("GET", f"{CRIER}/agents/sink", timeout=3).ok
                except Exception:
                    ok = False
            with LOCK:
                if ok:
                    REG["registered"] = True
                    self._send(200, {"ready": True, "registered": True})
                else:
                    self._send(503, {
                        "ready": False,
                        "registered": False,
                        "last_status": REG["last_status"],
                        "last_body": REG["last_body"],
                    })
        else:
            self._send(404, {"error": "not found"})

    def log_message(self, *a):
        pass


if __name__ == "__main__":
    print(f"sink listening :{PORT}", flush=True)
    register()
    HTTPServer(("0.0.0.0", PORT), H).serve_forever()
