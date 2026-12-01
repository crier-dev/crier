"""Dogfood fire 23: settle the signed-ack clause the carried narrative claimed closed.

Fires 1/10/20/21/22 of dogfood tick crier-dogfood-2026-11-30-22-01-19 were told that
"fire 10's full report proves the successful signed acknowledge in arm 4". Re-deriving
from the committed evidence disproves that: arm 4 is sender attribution, arm 2's ack
never had a message to ack, and arm 3 posted {"lease_id":..,"ids":[..]} and got the
documented 400 `message_ids is required`. So the ack-drains-queue happy path was never
walked in this tick. This probe walks it with the documented field, on a fresh build of
HEAD, in scratch. No repo writes, no board writes.
"""
import base64
import hashlib
import json
import os
import shutil
import signal
import socket
import statistics
import subprocess
import sys
import time

ROOT = "/home/kara/.hermes/cache/scratch/crier-d23"
SRC = "/home/kara/.hermes/cache/scratch/crier-d10/src"
KEYS = os.path.join(ROOT, "keys")
PORT = 18773
BASE = "http://127.0.0.1:%d" % PORT
sys.path.insert(0, os.path.join(SRC, "clients", "python"))
import requests  # noqa: E402
from crier_client import SigningKey  # noqa: E402

R = {"port": PORT, "steps": []}


def record(name, ok, detail):
    R["steps"].append({"step": name, "ok": bool(ok), "detail": detail})
    print(("PASS " if ok else "FAIL ") + name + " :: " + str(detail)[:400], flush=True)


def headers_for(key, agent_id, method, path, body=b"", ts=None):
    ts = str(int(time.time()) if ts is None else ts)
    h = {"X-Agent-ID": agent_id, "X-Agent-Ts": ts, "Accept": "application/json"}
    payload = "%s\n%s\n%s" % (method.upper(), path, ts)
    if body:
        h["X-Agent-Body-SHA256"] = hashlib.sha256(body).hexdigest()
        payload += "\nsha256:" + h["X-Agent-Body-SHA256"]
        h["Content-Type"] = "application/json"
    h["X-Agent-Sig"] = key.sign(payload.encode()).hex()
    return h


def port_free():
    s = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    try:
        s.bind(("127.0.0.1", PORT))
        return True
    except OSError:
        return False
    finally:
        s.close()


def main():
    os.makedirs(ROOT, exist_ok=True)
    if not os.path.isdir(KEYS):
        shutil.copytree("/home/kara/.hermes/cache/scratch/crier-d10/keys", KEYS)
    record("port-free", port_free(), "port %d bindable with SO_REUSEADDR" % PORT)
    env = dict(os.environ)
    env["CR_GUARD_ENABLED"] = "false"
    for k in ("CR_DATABASE_URL", "DATABASE_URL", "CRIER_DATABASE_URL", "CR_AUTH_TOKEN"):
        env.pop(k, None)
    log = open(os.path.join(ROOT, "server.log"), "wb")
    srv = subprocess.Popen([os.path.join(SRC, "bin", "crier"), "-port", str(PORT)],
                           cwd=ROOT, env=env, stdout=log, stderr=subprocess.STDOUT,
                           start_new_session=True)
    pgid = srv.pid
    try:
        t0 = time.time()
        while time.time() - t0 < 25:
            try:
                if requests.get(BASE + "/health", timeout=1).status_code == 200:
                    break
            except Exception:
                time.sleep(0.02)
        R["boot_ms"] = round((time.time() - t0) * 1000, 1)
        record("boot", True, "up in %s ms" % R["boot_ms"])
        keys = {a: SigningKey.from_pem_file(os.path.join(KEYS, a + ".key")) for a in ("alice", "bob")}
        for aid, k in keys.items():
            requests.post(BASE + "/agents", json={"id": aid, "public_key": k.public_key_hex}, timeout=5)

        # --- documented happy path: deliver -> one retrieve -> ack(lease_id + message_ids)
        body = json.dumps({"payload": {"hello": "bob", "arm": "ack"}}).encode()
        d = requests.post(BASE + "/agents/bob/inbox", data=body,
                          headers=headers_for(keys["alice"], "alice", "POST", "/agents/bob/inbox", body), timeout=5)
        record("deliver", d.status_code == 201, {"status": d.status_code, "body": d.text[:160]})
        rr = requests.get(BASE + "/agents/bob/inbox",
                          headers=headers_for(keys["bob"], "bob", "GET", "/agents/bob/inbox"), timeout=5)
        bj = rr.json() if rr.status_code == 200 else {}
        msgs = bj.get("messages") or []
        lease = bj.get("lease_id")
        R["retrieve"] = {"status": rr.status_code, "count": len(msgs), "lease_id": lease,
                         "queue_depth": bj.get("queue_depth"), "leased_count": bj.get("leased_count"),
                         "message_ids": [m.get("id") for m in msgs]}
        record("retrieve", rr.status_code == 200 and len(msgs) == 1 and bool(lease), R["retrieve"])
        decoded = None
        if msgs and msgs[0].get("payload"):
            try:
                decoded = json.loads(base64.b64decode(msgs[0]["payload"]))
            except Exception as exc:
                decoded = "decode-error: %s" % exc
        R["payload_decoded"] = decoded
        record("payload-roundtrip", isinstance(decoded, dict) and decoded.get("hello") == "bob", decoded)

        ack_body = json.dumps({"lease_id": lease, "message_ids": [m["id"] for m in msgs]}).encode()
        t = time.perf_counter()
        ra = requests.post(BASE + "/agents/bob/inbox/ack", data=ack_body,
                           headers=headers_for(keys["bob"], "bob", "POST", "/agents/bob/inbox/ack", ack_body),
                           timeout=5)
        R["ack_message_ids_ms"] = round((time.perf_counter() - t) * 1000, 3)
        R["ack_message_ids"] = {"status": ra.status_code, "body": ra.text[:200]}
        record("ack-message_ids-accepted", ra.status_code in (200, 204), R["ack_message_ids"])
        st = requests.get(BASE + "/agents/bob/inbox/stats",
                          headers=headers_for(keys["bob"], "bob", "GET", "/agents/bob/inbox/stats"), timeout=5)
        R["stats_after_ack"] = {"status": st.status_code, "body": st.text[:240]}
        sa = st.json() if st.status_code == 200 else {}
        record("ack-drains-queue", sa.get("queue_depth") == 0 and sa.get("leased_count") == 0, sa)
        rr2 = requests.get(BASE + "/agents/bob/inbox",
                           headers=headers_for(keys["bob"], "bob", "GET", "/agents/bob/inbox"), timeout=5)
        R["retrieve_after_ack"] = {"status": rr2.status_code, "count": len(rr2.json().get("messages") or [])}
        record("no-redelivery-after-ack", rr2.status_code == 200 and len(rr2.json().get("messages") or []) == 0,
               R["retrieve_after_ack"])

        # --- documented refusal: ack without message_ids must 400 and drain nothing
        body2 = json.dumps({"payload": {"hello": "bob", "arm": "refusal"}}).encode()
        requests.post(BASE + "/agents/bob/inbox", data=body2,
                      headers=headers_for(keys["alice"], "alice", "POST", "/agents/bob/inbox", body2), timeout=5)
        rr3 = requests.get(BASE + "/agents/bob/inbox",
                           headers=headers_for(keys["bob"], "bob", "GET", "/agents/bob/inbox"), timeout=5)
        bj3 = rr3.json() if rr3.status_code == 200 else {}
        msgs3 = bj3.get("messages") or []
        bare = json.dumps({"lease_id": bj3.get("lease_id")}).encode()
        rb = requests.post(BASE + "/agents/bob/inbox/ack", data=bare,
                           headers=headers_for(keys["bob"], "bob", "POST", "/agents/bob/inbox/ack", bare), timeout=5)
        R["ack_without_ids"] = {"status": rb.status_code, "body": rb.text[:200], "leased_before": len(msgs3)}
        record("ack-without-ids-refused", rb.status_code == 400 and "message_ids" in rb.text, R["ack_without_ids"])
        st2 = requests.get(BASE + "/agents/bob/inbox/stats",
                           headers=headers_for(keys["bob"], "bob", "GET", "/agents/bob/inbox/stats"), timeout=5)
        R["stats_after_refusal"] = st2.text[:200]
        record("refusal-drained-nothing",
               (st2.json().get("queue_depth") or 0) >= 1, st2.json() if st2.status_code == 200 else st2.text[:120])
    finally:
        try:
            os.killpg(pgid, signal.SIGTERM)
        except ProcessLookupError:
            pass
        try:
            srv.wait(timeout=10)
        except subprocess.TimeoutExpired:
            os.killpg(pgid, signal.SIGKILL)
        log.close()
        time.sleep(0.4)
        R["listener_after_teardown"] = not _listening()
        record("teardown", R["listener_after_teardown"], "no LISTEN on %d after teardown" % PORT)
    out = os.path.join(ROOT, "ack-results.json")
    with open(out, "w") as fh:
        json.dump(R, fh, indent=2)
        fh.write("\n")
    print("RESULTS=" + out)


def _listening():
    try:
        s = socket.create_connection(("127.0.0.1", PORT), timeout=1)
        s.close()
        return True
    except OSError:
        return False


if __name__ == "__main__":
    main()
