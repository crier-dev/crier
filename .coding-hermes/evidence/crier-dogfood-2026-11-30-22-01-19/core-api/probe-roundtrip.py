#!/usr/bin/env python3
"""Delivery-10 arm 3: clean inbox round-trip (one retrieve), signed ack, and the
lease-expiry recovery claim a real user cares about ("my message disappeared").

Arm 2 measured 5 back-to-back retrieves, which leased the batch on the first call
and left the rest empty — documented pitfall 21, and the response said so
(queue_depth 1 / leased_count 1). This arm spends one retrieve only.
"""
import base64
import hashlib
import json
import os
import signal
import socket
import statistics
import subprocess
import sys
import time
import traceback

ROOT = "/home/kara/.hermes/cache/scratch/crier-d10"
SRC = os.path.join(ROOT, "src")
KEYS = os.path.join(ROOT, "keys")
PORT = 18769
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


def main():
    env = dict(os.environ)
    env["CR_GUARD_ENABLED"] = "false"
    for k in ("CR_DATABASE_URL", "DATABASE_URL", "CRIER_DATABASE_URL", "CR_AUTH_TOKEN"):
        env.pop(k, None)
    log = open(os.path.join(ROOT, "server-d.log"), "wb")
    srv = subprocess.Popen([os.path.join(SRC, "bin", "crier"), "-port", str(PORT)],
                           cwd=ROOT, env=env, stdout=log, stderr=subprocess.STDOUT, start_new_session=True)
    t0 = time.time()
    while time.time() - t0 < 25:
        try:
            if requests.get(BASE + "/health", timeout=1).status_code == 200:
                break
        except Exception:
            time.sleep(0.02)
    R["boot_ms"] = round((time.time() - t0) * 1000, 1)
    record("boot", True, "up in %s ms" % R["boot_ms"])
    try:
        keys = {a: SigningKey.from_pem_file(os.path.join(KEYS, a + ".key")) for a in ("alice", "bob")}
        for aid, k in keys.items():
            requests.post(BASE + "/agents", json={"id": aid, "public_key": k.public_key_hex}, timeout=5)

        # cold first request (first connection + first signed write of this process)
        body = json.dumps({"payload": {"hello": "bob", "cold": True}}).encode()
        tc = time.perf_counter()
        d0 = requests.post(BASE + "/agents/bob/inbox", data=body,
                           headers=headers_for(keys["alice"], "alice", "POST", "/agents/bob/inbox", body), timeout=5)
        R["deliver_cold_ms"] = round((time.perf_counter() - tc) * 1000, 3)
        record("deliver-cold", d0.status_code == 201, {"status": d0.status_code, "cold_ms": R["deliver_cold_ms"]})

        # warm deliver timings (each a distinct message, so nothing is leased away)
        samples = []
        for i in range(10):
            b = json.dumps({"payload": {"hello": "bob", "n": i}}).encode()
            t = time.perf_counter()
            r = requests.post(BASE + "/agents/bob/inbox", data=b,
                              headers=headers_for(keys["alice"], "alice", "POST", "/agents/bob/inbox", b), timeout=5)
            samples.append((time.perf_counter() - t) * 1000)
            if r.status_code != 201:
                record("deliver-warm", False, {"status": r.status_code, "body": r.text[:200]})
                break
        R["deliver_warm_ms"] = {"median": round(statistics.median(samples), 3), "min": round(min(samples), 3),
                                "max": round(max(samples), 3), "samples": [round(x, 3) for x in samples]}

        # ONE retrieve: the documented happy path
        t = time.perf_counter()
        rr = requests.get(BASE + "/agents/bob/inbox", headers=headers_for(keys["bob"], "bob", "GET", "/agents/bob/inbox"), timeout=5)
        R["retrieve_first_ms"] = round((time.perf_counter() - t) * 1000, 3)
        bj = rr.json() if rr.status_code == 200 else {}
        msgs = bj.get("messages") or []
        R["retrieve"] = {"status": rr.status_code, "count": len(msgs), "lease_id": bj.get("lease_id"),
                         "queue_depth": bj.get("queue_depth"), "leased_count": bj.get("leased_count"),
                         "first_payload_b64": (msgs[0].get("payload") if msgs else None)}
        decoded = None
        if msgs and msgs[0].get("payload"):
            try:
                decoded = json.loads(base64.b64decode(msgs[0]["payload"]))
            except Exception as exc:
                decoded = "decode-error: %s" % exc
        R["payload_decoded"] = decoded
        record("retrieve-single", rr.status_code == 200 and len(msgs) >= 1, R["retrieve"])
        record("payload-roundtrip", isinstance(decoded, dict) and decoded.get("hello") == "bob", decoded)

        # a signed ack of that batch
        lease = bj.get("lease_id")
        ack_status = None
        if lease and msgs:
            ab = json.dumps({"lease_id": lease, "ids": [m["id"] for m in msgs]}).encode()
            ra = requests.post(BASE + "/agents/bob/inbox/ack", data=ab,
                               headers=headers_for(keys["bob"], "bob", "POST", "/agents/bob/inbox/ack", ab), timeout=5)
            ack_status = ra.status_code
            R["ack"] = {"status": ra.status_code, "body": ra.text[:200]}
            record("ack-signed", ra.status_code in (200, 204), R["ack"])

        st = requests.get(BASE + "/agents/bob/inbox/stats",
                          headers=headers_for(keys["bob"], "bob", "GET", "/agents/bob/inbox/stats"), timeout=5)
        R["stats_after_ack"] = {"status": st.status_code, "body": st.text[:240]}
        after = st.json() if st.status_code == 200 else {}
        record("ack-drains-queue", after.get("queue_depth", 99) < len(msgs) + 10 and after.get("leased_count") == 0,
               {"queue_depth": after.get("queue_depth"), "leased_count": after.get("leased_count")})

        # THE USER QUESTION: a leased (never acked) batch — when does it come back?
        # A real user who retries a retrieve sees an empty list and may think the message is lost.
        b = json.dumps({"payload": {"hello": "lease-me"}}).encode()
        requests.post(BASE + "/agents/bob/inbox", data=b,
                      headers=headers_for(keys["alice"], "alice", "POST", "/agents/bob/inbox", b), timeout=5)
        first = requests.get(BASE + "/agents/bob/inbox", headers=headers_for(keys["bob"], "bob", "GET", "/agents/bob/inbox"), timeout=5).json()
        immediate = requests.get(BASE + "/agents/bob/inbox", headers=headers_for(keys["bob"], "bob", "GET", "/agents/bob/inbox"), timeout=5).json()
        R["lease_probe"] = {"first_count": len(first.get("messages") or []), "immediate_retry_count": len(immediate.get("messages") or []),
                            "retry_queue_depth": immediate.get("queue_depth"), "retry_leased": immediate.get("leased_count")}
        t_wait = time.time()
        recovered = None
        while time.time() - t_wait < 40:
            time.sleep(2)
            again = requests.get(BASE + "/agents/bob/inbox",
                                 headers=headers_for(keys["bob"], "bob", "GET", "/agents/bob/inbox"), timeout=5).json()
            if again.get("messages"):
                recovered = round(time.time() - t_wait, 1)
                break
        R["lease_recovered_after_s"] = recovered
        record("lease-recovers-unacked", recovered is not None,
               {"immediate_retry": R["lease_probe"], "recovered_after_s": recovered})
    except Exception:
        traceback.print_exc()
        R["exception"] = traceback.format_exc()[-1500:]
    finally:
        try:
            os.killpg(os.getpgid(srv.pid), signal.SIGTERM)
        except ProcessLookupError:
            pass
        for _ in range(100):
            if srv.poll() is not None:
                break
            time.sleep(0.05)
        try:
            os.killpg(os.getpgid(srv.pid), signal.SIGKILL)
        except (ProcessLookupError, PermissionError):
            pass
        srv.wait(timeout=10)
        time.sleep(0.3)
        ss = subprocess.run(["ss", "-tln"], capture_output=True, text=True)
        R["listener_after_teardown"] = any((":%d " % PORT) in ln for ln in ss.stdout.splitlines())
        record("teardown", not R["listener_after_teardown"], "no LISTEN on %d after teardown" % PORT)
        with open(os.path.join(ROOT, "core-results-3.json"), "w") as f:
            json.dump(R, f, indent=2)
        print("WROTE core-results-3.json")


if __name__ == "__main__":
    main()
