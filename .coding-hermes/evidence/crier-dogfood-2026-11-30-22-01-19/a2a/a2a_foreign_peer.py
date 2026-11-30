#!/usr/bin/env python3
"""Foreign-peer interoperability dogfood for `crier a2a-client`.

The peer here is NOT crier: it is a small independent A2A JSON-RPC server with
cards exercising alternate auth schemes, a direct Message answer, a peer error,
an invalid JSON-RPC response and malformed discovery.
"""
import json
import os
import pathlib
import socket
import subprocess
import sys
import threading
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import urlparse, parse_qs

ROOT = pathlib.Path(sys.argv[1]).resolve()
BIN = ROOT / "crier"
requests_seen = []
state_lock = threading.Lock()
out = {"steps": [], "requests": []}
CARDS = {}
SCENARIOS = {}


def card_for(agent):
    return {
        "name": agent,
        "description": "independent foreign A2A peer",
        "version": "1.0",
        "supportedInterfaces": [{
            "url": f"http://127.0.0.1:{PORT}/a2a",
            "protocolBinding": "JSONRPC",
            "tenant": agent,
            "protocolVersion": "1.0",
        }],
        "capabilities": {"streaming": False, "pushNotifications": False},
        "defaultInputModes": ["application/json"],
        "defaultOutputModes": ["application/json"],
        "skills": [],
    }


def make_cards():
    cards = {}
    cards["plain"] = card_for("plain")
    cards["altbearer"] = card_for("altbearer")
    cards["altbearer"]["securitySchemes"] = {
        "peerBearer": {"httpAuthSecurityScheme": {"scheme": "bearer", "bearerFormat": "token"}}
    }
    cards["altbearer"]["securityRequirements"] = [{"schemes": {"peerBearer": {"list": []}}}]
    cards["apikey"] = card_for("apikey")
    cards["apikey"]["securitySchemes"] = {
        "peerKey": {"apiKeySecurityScheme": {"location": "header", "name": "X-Peer-Key"}}
    }
    cards["apikey"]["securityRequirements"] = [{"schemes": {"peerKey": {"list": []}}}]
    cards["emptyreq"] = card_for("emptyreq")
    cards["emptyreq"]["securityRequirements"] = [{"schemes": {}}]
    cards["andboth"] = card_for("andboth")
    cards["andboth"]["securitySchemes"] = {
        "peerBearer": {"httpAuthSecurityScheme": {"scheme": "bearer", "bearerFormat": "token"}},
        "peerKey": {"apiKeySecurityScheme": {"location": "header", "name": "X-Peer-Key"}},
    }
    cards["andboth"]["securityRequirements"] = [{"schemes": {
        "peerBearer": {"list": []}, "peerKey": {"list": []}}}]
    cards["cardauthkey"] = card_for("cardauthkey")
    cards["cardauthkey"]["securitySchemes"] = {
        "peerKey": {"apiKeySecurityScheme": {"location": "header", "name": "X-Peer-Key"}}
    }
    cards["cardauthkey"]["securityRequirements"] = [{"schemes": {"peerKey": {"list": []}}}]
    cards["cardauthbearer"] = card_for("cardauthbearer")
    cards["cardauthbearer"]["securitySchemes"] = {
        "peerBearer": {"httpAuthSecurityScheme": {"scheme": "bearer", "bearerFormat": "token"}}
    }
    cards["cardauthbearer"]["securityRequirements"] = [{"schemes": {"peerBearer": {"list": []}}}]
    cards["malformed"] = card_for("malformed")
    cards["malformed"].pop("name")
    cards["wrongid"] = card_for("wrongid")
    cards["rpcerror"] = card_for("rpcerror")
    cards["http500"] = card_for("http500")
    cards["auth401"] = card_for("auth401")
    return cards


class Handler(BaseHTTPRequestHandler):
    def log_message(self, *args):
        return

    def _send(self, status, body, content_type="application/json", extra=None):
        raw = body.encode() if isinstance(body, str) else body
        self.send_response(status)
        self.send_header("Content-Type", content_type)
        self.send_header("Content-Length", str(len(raw)))
        if extra:
            for k, v in extra.items():
                self.send_header(k, v)
        self.end_headers()
        self.wfile.write(raw)

    def do_GET(self):
        u = urlparse(self.path)
        with state_lock:
            requests_seen.append({"http": "GET", "path": self.path,
                                  "authorization": self.headers.get("Authorization"),
                                  "x_peer_key": self.headers.get("X-Peer-Key")})
        if u.path != "/.well-known/agent-card.json":
            return self._send(404, "{}")
        agent = (parse_qs(u.query).get("agent_id") or [""])[0]
        if agent == "notfound":
            return self._send(404, "{}")
        if agent == "auth401":
            return self._send(401, '{"error":"missing bearer"}')
        if agent == "cardauthkey" and not self.headers.get("X-Peer-Key"):
            return self._send(401, '{"error":"missing api key"}')
        if agent == "cardauthbearer" and not self.headers.get("Authorization"):
            return self._send(401, '{"error":"missing bearer"}')
        if agent == "http500":
            return self._send(500, '{"error":"boom"}')
        body = json.dumps(CARDS[agent], separators=(",", ":"))
        return self._send(200, body, "application/a2a+json", {"ETag": '"foreign-card-etag"', "Cache-Control": "private, max-age=60"})

    def do_POST(self):
        n = int(self.headers.get("Content-Length") or "0")
        raw = self.rfile.read(n).decode()
        try:
            req = json.loads(raw)
        except Exception:
            req = None
        with state_lock:
            requests_seen.append({"http": "POST", "path": self.path, "body": req,
                                  "authorization": self.headers.get("Authorization"),
                                  "x_peer_key": self.headers.get("X-Peer-Key")})
        if self.path != "/a2a":
            return self._send(404, "{}")
        rid = req.get("id") if isinstance(req, dict) else None
        method = req.get("method") if isinstance(req, dict) else None
        agent = (req.get("params") or {}).get("tenant") if isinstance(req, dict) else None
        if agent == "auth401":
            return self._send(401, '{"jsonrpc":"2.0","id":null,"error":{"code":-32600,"message":"unauthenticated"}}')
        if agent == "http500":
            return self._send(500, '{"error":"boom"}')
        if agent == "rpcerror":
            return self._send(200, json.dumps({"jsonrpc": "2.0", "id": rid,
                                               "error": {"code": -32001, "message": "Task not found"}}))
        if agent == "wrongid":
            return self._send(200, json.dumps({"jsonrpc": "2.0", "id": "not-the-request-id",
                                               "result": {"task": {"id": "t"}}}))
        if method in ("SendMessage", "message/send"):
            if agent == "plain":
                return self._send(200, json.dumps({"jsonrpc": "2.0", "id": rid, "result": {
                    "message": {"messageId": "peer-direct-reply-1", "role": "ROLE_AGENT",
                                "parts": [{"text": "answered inline"}]}
                }}))
            return self._send(200, json.dumps({"jsonrpc": "2.0", "id": rid, "result": {
                "task": {"id": "peer-task-" + str(agent), "contextId": "ctx-1",
                         "status": {"state": "TASK_STATE_SUBMITTED"}}
            }}))
        if method in ("GetTask", "tasks/get"):
            return self._send(200, json.dumps({"jsonrpc": "2.0", "id": rid, "result": {
                "task": {"id": (req.get("params") or {}).get("id"), "contextId": "ctx-1",
                         "status": {"state": "TASK_STATE_SUBMITTED"}}
            }}))
        return self._send(200, json.dumps({"jsonrpc": "2.0", "id": rid,
                                           "error": {"code": -32601, "message": "Method not found"}}))


def run(label, args):
    t0 = time.perf_counter()
    cp = subprocess.run([str(BIN), "a2a-client", *args], capture_output=True, text=True, timeout=40)
    item = {"label": label, "argv": ["crier", "a2a-client", *args], "exit_code": cp.returncode,
            "ms": round((time.perf_counter() - t0) * 1000, 3),
            "stdout": cp.stdout, "stderr": cp.stderr}
    try:
        item["json"] = json.loads(cp.stdout) if cp.stdout.strip().startswith("{") else None
    except Exception:
        pass
    out["steps"].append(item)
    return item


def main():
    global PORT, CARDS
    s = socket.socket(); s.bind(("127.0.0.1", 0)); PORT = s.getsockname()[1]; s.close()
    CARDS = make_cards()
    srv = ThreadingHTTPServer(("127.0.0.1", PORT), Handler)
    th = threading.Thread(target=srv.serve_forever, daemon=True)
    th.start()
    base = f"http://127.0.0.1:{PORT}"
    cred_bearer = ROOT / "foreign-peer.token"
    cred_bearer.write_text("foreign-bearer\n"); cred_bearer.chmod(0o600)
    cred_key = ROOT / "foreign-key.token"
    cred_key.write_text("foreign-api-key\n"); cred_key.chmod(0o600)
    try:
        run("plain_card", ["card", "-url", base, "-agent-id", "plain", "-json"])

        direct = run("plain_send_direct_message", ["send", "-url", base, "-agent-id", "plain",
                                                   "-text", "hello", "-message-id", "foreign-1",
                                                   "-json"])
        out["direct_message_check"] = {
            "exit": direct["exit_code"],
            "state": (direct.get("json") or {}).get("state"),
            "message_id": (direct.get("json") or {}).get("message_id"),
            "task_id": (direct.get("json") or {}).get("task_id"),
        }

        alt = run("alt_bearer_send", ["send", "-url", base, "-agent-id", "altbearer",
                                      "-scheme", "peerBearer", "-credential-file", str(cred_bearer),
                                      "-text", "hello", "-message-id", "foreign-2", "-json"])
        out["alt_bearer_check"] = {
            "exit": alt["exit_code"],
            "task_id": (alt.get("json") or {}).get("task_id"),
            "authorization": next((r.get("authorization") for r in requests_seen
                                   if r.get("http") == "POST" and r.get("authorization")), None),
        }

        apikey = run("api_key_send", ["send", "-url", base, "-agent-id", "apikey",
                                      "-scheme", "peerKey", "-credential-file", str(cred_key),
                                      "-text", "hello", "-message-id", "foreign-3", "-json"])
        out["api_key_check"] = {
            "exit": apikey["exit_code"],
            "task_id": (apikey.get("json") or {}).get("task_id"),
            "header": next((r.get("x_peer_key") for r in requests_seen
                            if r.get("http") == "POST" and r.get("x_peer_key")), None),
        }

        empty = run("empty_security_requirement", ["card", "-url", base, "-agent-id", "emptyreq", "-json"])
        out["empty_requirement_check"] = {"exit": empty["exit_code"], "stderr": empty["stderr"].strip()}

        card_bearer = run("card_route_bearer_named_scheme", ["card", "-url", base,
                                                             "-agent-id", "cardauthbearer",
                                                             "-scheme", "peerBearer",
                                                             "-credential-file", str(cred_bearer), "-json"])
        out["card_route_bearer_check"] = {
            "exit": card_bearer["exit_code"],
            "json_name": (card_bearer.get("json") or {}).get("name"),
            "stderr": card_bearer["stderr"].strip(),
        }
        card_key = run("card_route_api_key", ["card", "-url", base,
                                              "-agent-id", "cardauthkey",
                                              "-scheme", "peerKey",
                                              "-credential-file", str(cred_key), "-json"])
        out["card_route_api_key_check"] = {
            "exit": card_key["exit_code"],
            "json_name": (card_key.get("json") or {}).get("name"),
            "stderr": card_key["stderr"].strip(),
        }
        and_send = run("and_requirement_one_credential", ["send", "-url", base,
                                                           "-agent-id", "andboth",
                                                           "-scheme", "peerBearer",
                                                           "-credential-file", str(cred_bearer),
                                                           "-text", "hello",
                                                           "-message-id", "foreign-4", "-json"])
        out["and_requirement_check"] = {
            "exit": and_send["exit_code"],
            "json_name": (and_send.get("json") or {}).get("name"),
            "stderr": and_send["stderr"].strip(),
        }

        no_cred = run("alt_bearer_without_credential", ["card", "-url", base, "-agent-id", "altbearer", "-json"])
        out["credential_required_check"] = {
            "exit": no_cred["exit_code"],
            "json_name": (no_cred.get("json") or {}).get("name"),
            "stderr": no_cred["stderr"].strip(),
            "post_count_after_card": len([r for r in requests_seen if r.get("http") == "POST"]),
        }

        run("malformed_card", ["card", "-url", base, "-agent-id", "malformed", "-json"])
        run("card_404", ["card", "-url", base, "-agent-id", "notfound", "-json"])
        run("card_401", ["card", "-url", base, "-agent-id", "auth401",
                         "-credential-file", str(cred_bearer), "-json"])
        run("card_500", ["card", "-url", base, "-agent-id", "http500", "-json"])
        run("peer_rpc_error", ["get", "-url", base, "-agent-id", "rpcerror",
                               "-task", "missing-1", "-json"])
        run("invalid_jsonrpc_id", ["get", "-url", base, "-agent-id", "wrongid",
                                   "-task", "task-1", "-json"])

        out["side_effects"] = {
            "post_methods": [r.get("body", {}).get("method") for r in requests_seen if r.get("http") == "POST"],
            "plain_card_endpoint": "✓",
        }
        (ROOT / "a2a-foreign-peer-results.json").write_text(json.dumps(out, indent=2) + "\n")
        print(json.dumps({
            "checks": {k: v for k, v in out.items() if k.endswith("_check")},
            "steps": [{"label": s["label"], "exit": s["exit_code"], "ms": s["ms"],
                       "json_name": (s.get("json") or {}).get("name")} for s in out["steps"]],
            "asked_methods": out["side_effects"]["post_methods"],
        }, indent=2))
        return 0
    finally:
        srv.shutdown()
        srv.server_close()


if __name__ == "__main__":
    sys.exit(main())
