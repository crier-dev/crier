#!/usr/bin/env python3
"""Delivery-10 arm 4: attribution honesty on the inbox path.

Question a recipient/operator actually asks: "who sent this?" The middleware
verifies alice's ed25519 proof (INT-018 refuses unsigned senders for exactly
that reason), then the record's `sender` comes from the request BODY
(deliverRequest.Sender, handler.go:91) rather than the verified X-Agent-ID.

Three deliveries, all signed as alice:
  A: documented body {"payload":...}            -> what does the record say?
  B: body with "sender":"mallory" (unverified)  -> does the claim land?
  C: body with "sender":"alice"                 -> baseline control
"""
import base64
import hashlib
import json
import os
import signal
import subprocess
import sys
import time
import traceback

ROOT = "/home/kara/.hermes/cache/scratch/crier-d10"
SRC = os.path.join(ROOT, "src")
KEYS = os.path.join(ROOT, "keys")
PORT = 18770
BASE = "http://127.0.0.1:%d" % PORT
sys.path.insert(0, os.path.join(SRC, "clients", "python"))
import requests  # noqa: E402
from crier_client import SigningKey  # noqa: E402

R = {"port": PORT, "steps": []}


def record(name, ok, detail):
    R["steps"].append({"step": name, "ok": bool(ok), "detail": detail})
    print(("PASS " if ok else "FAIL ") + name + " :: " + str(detail)[:500], flush=True)


def headers_for(key, agent_id, method, path, body=b""):
    ts = str(int(time.time()))
    h = {"X-Agent-ID": agent_id, "X-Agent-Ts": ts, "Accept": "application/json"}
    payload = "%s\n%s\n%s" % (method.upper(), path, ts)
    if body:
        h["X-Agent-Body-SHA256"] = hashlib.sha256(body).hexdigest()
        payload += "\nsha256:" + h["X-Agent-Body-SHA256"]
        h["Content-Type"] = "application/json"
    h["X-Agent-Sig"] = key.sign(payload.encode()).hex()
    return h


def main():
    env = dict(os.environ)
    env["CR_GUARD_ENABLED"] = "false"
    for k in ("CR_DATABASE_URL", "DATABASE_URL", "CRIER_DATABASE_URL", "CR_AUTH_TOKEN"):
        env.pop(k, None)
    logpath = os.path.join(ROOT, "server-e.log")
    log = open(logpath, "wb")
    srv = subprocess.Popen([os.path.join(SRC, "bin", "crier"), "-port", str(PORT)],
                           cwd=ROOT, env=env, stdout=log, stderr=subprocess.STDOUT, start_new_session=True)
    t0 = time.time()
    while time.time() - t0 < 25:
        try:
            if requests.get(BASE + "/health", timeout=1).status_code == 200:
                break
        except Exception:
            time.sleep(0.02)
    try:
        keys = {a: SigningKey.from_pem_file(os.path.join(KEYS, a + ".key")) for a in ("alice", "bob")}
        for aid, k in keys.items():
            requests.post(BASE + "/agents", json={"id": aid, "public_key": k.public_key_hex}, timeout=5)

        def signed_deliver(payload_obj, sender_field=None):
            body_obj = {"payload": payload_obj}
            if sender_field is not None:
                body_obj["sender"] = sender_field
            body = json.dumps(body_obj).encode()
            return requests.post(BASE + "/agents/bob/inbox", data=body,
                                 headers=headers_for(keys["alice"], "alice", "POST", "/agents/bob/inbox", body), timeout=5)

        cases = {
            "A_documented_body": signed_deliver({"case": "A"}),
            "B_claimed_other_sender": signed_deliver({"case": "B"}, sender_field="mallory"),
            "C_claimed_own_sender": signed_deliver({"case": "C"}, sender_field="alice"),
        }
        R["deliver_status"] = {k: v.status_code for k, v in cases.items()}
        record("deliver-statuses", all(v.status_code == 201 for v in cases.values()), R["deliver_status"])

        rr = requests.get(BASE + "/agents/bob/inbox", headers=headers_for(keys["bob"], "bob", "GET", "/agents/bob/inbox"), timeout=5)
        msgs = (rr.json() or {}).get("messages") or []
        rows = []
        for m in msgs:
            try:
                pl = json.loads(base64.b64decode(m.get("payload") or ""))
            except Exception:
                pl = None
            rows.append({"case": (pl or {}).get("case"), "sender_field": m.get("sender"), "keys": sorted(m.keys())})
        R["inbox_records"] = rows
        record("inbox-records", len(rows) >= 3, rows)

        by_case = {r["case"]: r["sender_field"] for r in rows}
        R["sender_by_case"] = by_case
        # the finding shape: the verified sender (alice) never appears; an unverified claim does
        record("unverified_claim_lands_in_record", by_case.get("B") == "mallory",
               {"case_B_sender": by_case.get("B"), "case_A_sender": by_case.get("A")})
        record("verified_sender_absent", by_case.get("A") in (None, ""),
               {"case_A_sender": by_case.get("A")})
    except Exception:
        traceback.print_exc()
        R["exception"] = traceback.format_exc()[-1200:]
    finally:
        try:
            os.killpg(os.getpgid(srv.pid), signal.SIGTERM)
        except ProcessLookupError:
            pass
        time.sleep(1.0)
        try:
            os.killpg(os.getpgid(srv.pid), signal.SIGKILL)
        except (ProcessLookupError, PermissionError):
            pass
        srv.wait(timeout=10)
        log.close()
        # exact audit lines for the three deliveries
        lines = [ln for ln in open(logpath, errors="replace").read().splitlines()
                 if "inbox deliver accepted" in ln or "federation inbound delivery" in ln]
        R["audit_lines"] = lines
        print("--- audit lines ---")
        for ln in lines[:12]:
            print(ln)
        with open(os.path.join(ROOT, "core-results-4.json"), "w") as f:
            json.dump(R, f, indent=2)
        print("WROTE core-results-4.json")


if __name__ == "__main__":
    main()
