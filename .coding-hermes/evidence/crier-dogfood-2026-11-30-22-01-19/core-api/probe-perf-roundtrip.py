"""Dogfood fire 24: provenance + performance arm on the shipped tree.

Fresh local clone of HEAD, fresh build, in-memory server on an ephemeral port.
Walks the documented A -> B deliver -> lease-retrieve -> ack cycle 10 times,
timing each leg and the end-to-end operation, plus the no-message_ids refusal.
Scratch-only; no repo, board or evidence writes.
"""
import base64
import json
import os
import os.path
import shutil
import signal
import socket
import statistics
import subprocess
import sys
import time

ROOT = "/home/kara/.hermes/cache/scratch/crier-d24"
SRC = os.path.join(ROOT, "src")
KEYS_SRC = "/home/kara/.hermes/cache/scratch/crier-d10/keys"
KEYS = os.path.join(ROOT, "keys")
PORT = 18774
BASE = "http://127.0.0.1:%d" % PORT
HEAD = "afa6504e8bbadc45fbca317953ca0fd3ed009eb4"
OUT = os.path.join(ROOT, "arm6-perf-results.json")

sys.path.insert(0, os.path.join(SRC, "clients", "python"))
import requests  # noqa: E402
from crier_client import SigningKey  # noqa: E402

R = {"head": HEAD, "backend": "memory", "port": PORT, "samples": [], "steps": []}


def record(name, ok, detail):
    R["steps"].append({"step": name, "ok": bool(ok), "detail": detail})
    print(("PASS " if ok else "FAIL ") + name + " :: " + str(detail)[:400], flush=True)


def headers_for(key, agent_id, method, path, body=b"", ts=None):
    ts = str(int(time.time()) if ts is None else ts)
    h = {"X-Agent-ID": agent_id, "X-Agent-Ts": ts, "Accept": "application/json"}
    payload = "%s\n%s\n%s" % (method.upper(), path, ts)
    if body:
        import hashlib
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


def listening():
    try:
        s = socket.create_connection(("127.0.0.1", PORT), timeout=1)
        s.close()
        return True
    except OSError:
        return False


def pct(vals, q):
    vals = sorted(vals)
    if not vals:
        return None
    idx = min(len(vals) - 1, int(round((len(vals) - 1) * q)))
    return round(vals[idx], 3)


def main():
    os.makedirs(ROOT, exist_ok=True)
    if not os.path.isdir(KEYS):
        shutil.copytree(KEYS_SRC, KEYS)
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
        t0 = time.perf_counter()
        up = False
        while time.perf_counter() - t0 < 25:
            try:
                if requests.get(BASE + "/health", timeout=1).status_code == 200:
                    up = True
                    break
            except Exception:
                time.sleep(0.02)
        R["boot_ms"] = round((time.perf_counter() - t0) * 1000, 3)
        record("boot", up, "up in %s ms" % R["boot_ms"])
        keys = {a: SigningKey.from_pem_file(os.path.join(KEYS, a + ".key")) for a in ("alice", "bob")}
        for aid, k in keys.items():
            requests.post(BASE + "/agents", json={"id": aid, "public_key": k.public_key_hex}, timeout=5)

        for i in range(10):
            body = json.dumps({"payload": {"seq": i, "hello": "bob"}}).encode()
            t = time.perf_counter()
            d = requests.post(BASE + "/agents/bob/inbox", data=body,
                              headers=headers_for(keys["alice"], "alice", "POST", "/agents/bob/inbox", body),
                              timeout=5)
            deliver_ms = (time.perf_counter() - t) * 1000
            t = time.perf_counter()
            rr = requests.get(BASE + "/agents/bob/inbox",
                              headers=headers_for(keys["bob"], "bob", "GET", "/agents/bob/inbox"), timeout=5)
            retrieve_ms = (time.perf_counter() - t) * 1000
            bj = rr.json() if rr.status_code == 200 else {}
            msgs = bj.get("messages") or []
            lease = bj.get("lease_id")
            payload_ok = False
            if msgs and msgs[0].get("payload"):
                try:
                    payload_ok = json.loads(base64.b64decode(msgs[0]["payload"])).get("seq") == i
                except Exception:
                    payload_ok = False
            ack_body = json.dumps({"lease_id": lease, "message_ids": [m.get("id") for m in msgs]}).encode()
            t = time.perf_counter()
            ra = requests.post(BASE + "/agents/bob/inbox/ack", data=ack_body,
                               headers=headers_for(keys["bob"], "bob", "POST", "/agents/bob/inbox/ack", ack_body),
                               timeout=5)
            ack_ms = (time.perf_counter() - t) * 1000
            sample = {
                "seq": i,
                "deliver_status": d.status_code,
                "retrieve_status": rr.status_code,
                "retrieved": len(msgs),
                "payload_ok": payload_ok,
                "ack_status": ra.status_code,
                "deliver_ms": round(deliver_ms, 3),
                "retrieve_ms": round(retrieve_ms, 3),
                "ack_ms": round(ack_ms, 3),
                "e2e_ms": round(deliver_ms + retrieve_ms + ack_ms, 3),
            }
            R["samples"].append(sample)
            print("sample %d: deliver=%s retrieve=%s ack=%s e2e=%.3f ms" %
                  (i, sample["deliver_status"], sample["retrieve_status"], sample["ack_status"], sample["e2e_ms"]), flush=True)

        all_ok = all(s["deliver_status"] == 201 and s["retrieve_status"] == 200 and s["retrieved"] == 1
                     and s["payload_ok"] and s["ack_status"] == 204 for s in R["samples"])
        record("ten-deliver-retrieve-ack-cycles", all_ok, "10/10 complete" if all_ok else R["samples"])

        st = requests.get(BASE + "/agents/bob/inbox/stats",
                          headers=headers_for(keys["bob"], "bob", "GET", "/agents/bob/inbox/stats"), timeout=5)
        sa = st.json() if st.status_code == 200 else {}
        R["stats_after_cycles"] = sa
        record("queue-empty-after-acks", st.status_code == 200 and sa.get("queue_depth") == 0
               and sa.get("leased_count") == 0 and sa.get("unacked_count") == 0, sa)

        body2 = json.dumps({"payload": {"seq": 99, "refusal": True}}).encode()
        requests.post(BASE + "/agents/bob/inbox", data=body2,
                      headers=headers_for(keys["alice"], "alice", "POST", "/agents/bob/inbox", body2), timeout=5)
        rr3 = requests.get(BASE + "/agents/bob/inbox",
                           headers=headers_for(keys["bob"], "bob", "GET", "/agents/bob/inbox"), timeout=5)
        bj3 = rr3.json() if rr3.status_code == 200 else {}
        bare = json.dumps({"lease_id": bj3.get("lease_id")}).encode()
        t = time.perf_counter()
        rb = requests.post(BASE + "/agents/bob/inbox/ack", data=bare,
                           headers=headers_for(keys["bob"], "bob", "POST", "/agents/bob/inbox/ack", bare), timeout=5)
        refusal_ms = (time.perf_counter() - t) * 1000
        R["refusal"] = {"status": rb.status_code, "body": rb.text[:200], "ms": round(refusal_ms, 3)}
        record("ack-without-ids-refused", rb.status_code == 400 and "message_ids" in rb.text, R["refusal"])
        st2 = requests.get(BASE + "/agents/bob/inbox/stats",
                           headers=headers_for(keys["bob"], "bob", "GET", "/agents/bob/inbox/stats"), timeout=5)
        R["stats_after_refusal"] = st2.json() if st2.status_code == 200 else st2.text[:200]
        record("refusal-drained-nothing", (R["stats_after_refusal"].get("queue_depth") or 0) >= 1,
               R["stats_after_refusal"])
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
        R["listener_after_teardown"] = not listening()
        record("teardown", R["listener_after_teardown"], "no LISTEN on %d after teardown" % PORT)

    for leg in ("deliver", "retrieve", "ack", "e2e"):
        vals = [s[leg + "_ms"] for s in R["samples"]]
        R[leg + "_summary"] = {
            "n": len(vals),
            "cold_ms": vals[0],
            "warm_median_ms": round(statistics.median(vals[1:]), 3),
            "warm_min_ms": round(min(vals[1:]), 3),
            "warm_max_ms": round(max(vals[1:]), 3),
            "warm_p95_ms": pct(vals[1:], 0.95),
        }
    R["all_steps_ok"] = all(s["ok"] for s in R["steps"])
    with open(OUT, "w") as fh:
        json.dump(R, fh, indent=2)
        fh.write("\n")
    print("SUMMARY=" + json.dumps({k: R[k] for k in ("boot_ms", "deliver_summary", "retrieve_summary",
                                                      "ack_summary", "e2e_summary", "all_steps_ok")}, sort_keys=True))
    print("RESULTS=" + OUT)


if __name__ == "__main__":
    main()
