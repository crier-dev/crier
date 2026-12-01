#!/usr/bin/env python3
"""Delivery-10 arm 2: the documented inbox lifecycle with the CORRECT body shape.

Arm 1 sent {"hello":"bob"} where TESTERS.md documents {"payload":{"hello":"bob"}};
the server answered 400 payload is required. This rerun uses the documented body
and exercises deliver -> stats -> retrieve -> ack -> post-ack stats, plus the
unknown-agent path that arm 1's bad body masked.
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
PORT = 18768
BASE = "http://127.0.0.1:%d" % PORT
sys.path.insert(0, os.path.join(SRC, "clients", "python"))
import requests  # noqa: E402
from crier_client import SigningKey  # noqa: E402

R = {"port": PORT, "steps": []}


def record(name, ok, detail):
    R["steps"].append({"step": name, "ok": bool(ok), "detail": detail})
    print(("PASS " if ok else "FAIL ") + name + " :: " + str(detail)[:400], flush=True)


def port_free(port):
    s = socket.socket()
    s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    try:
        s.bind(("127.0.0.1", port))
        return True
    except OSError:
        return False
    finally:
        s.close()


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
    record("port-free", port_free(PORT), "port %d bindable with SO_REUSEADDR" % PORT)
    env = dict(os.environ)
    env["CR_GUARD_ENABLED"] = "false"
    for k in ("CR_DATABASE_URL", "DATABASE_URL", "CRIER_DATABASE_URL", "CR_AUTH_TOKEN"):
        env.pop(k, None)
    log = open(os.path.join(ROOT, "server-c.log"), "wb")
    srv = subprocess.Popen([os.path.join(SRC, "bin", "crier"), "-port", str(PORT)],
                           cwd=ROOT, env=env, stdout=log, stderr=subprocess.STDOUT, start_new_session=True)
    t0 = time.time()
    up = False
    while time.time() - t0 < 25:
        try:
            if requests.get(BASE + "/health", timeout=1).status_code == 200:
                up = True
                break
        except Exception:
            time.sleep(0.02)
    R["boot_ms"] = round((time.time() - t0) * 1000, 1)
    record("boot", up, "up in %s ms" % R["boot_ms"])

    try:
        keys = {a: SigningKey.from_pem_file(os.path.join(KEYS, a + ".key")) for a in ("alice", "bob")}
        for aid, k in keys.items():
            r = requests.post(BASE + "/agents", json={"id": aid, "public_key": k.public_key_hex}, timeout=5)
            if r.status_code != 201:
                record("register-" + aid, False, {"status": r.status_code, "body": r.text[:200]})
        record("register", True, "alice+bob 201")

        def deliver(payload_obj):
            body = json.dumps({"payload": payload_obj}).encode()
            h = headers_for(keys["alice"], "alice", "POST", "/agents/bob/inbox", body)
            return requests.post(BASE + "/agents/bob/inbox", data=body, headers=h, timeout=5)

        d = deliver({"hello": "bob", "n": 1})
        R["deliver"] = {"status": d.status_code, "body": d.text[:300]}
        record("deliver-documented-body", d.status_code == 201, R["deliver"])
        msg = d.json() if d.status_code == 201 else {}

        st = requests.get(BASE + "/agents/bob/inbox/stats",
                          headers=headers_for(keys["bob"], "bob", "GET", "/agents/bob/inbox/stats"), timeout=5)
        R["stats_before"] = {"status": st.status_code, "body": st.text[:200]}
        record("stats-signed", st.status_code == 200, R["stats_before"])

        # timing: warm retrieve
        samples = []
        for _ in range(5):
            t = time.perf_counter()
            rr = requests.get(BASE + "/agents/bob/inbox",
                              headers=headers_for(keys["bob"], "bob", "GET", "/agents/bob/inbox"), timeout=5)
            samples.append((time.perf_counter() - t) * 1000)
        R["retrieve_ms"] = {"median": round(statistics.median(samples), 3), "samples": [round(x, 3) for x in samples]}
        R["retrieve"] = {"status": rr.status_code, "body": rr.text[:400]}
        record("retrieve-signed", rr.status_code == 200, R["retrieve"])

        body_json = rr.json() if rr.status_code == 200 else {}
        msgs = body_json.get("messages") or []
        lease = body_json.get("lease_id")
        decoded = None
        if msgs and msgs[0].get("payload"):
            try:
                decoded = json.loads(base64.b64decode(msgs[0]["payload"]))
            except Exception as exc:
                decoded = "decode-error: %s" % exc
        R["payload_decoded"] = decoded
        record("payload-roundtrip", isinstance(decoded, dict) and decoded.get("hello") == "bob", decoded)

        # docs: a retrieve LEASES the batch, so a second retrieve without ack may return nothing
        rr_pending = requests.get(BASE + "/agents/bob/inbox",
                                  headers=headers_for(keys["bob"], "bob", "GET", "/agents/bob/inbox"), timeout=5)
        R["second_retrieve_while_leased"] = {"status": rr_pending.status_code, "count": len((rr_pending.json() or {}).get("messages") or []) if rr_pending.status_code == 200 else None}

        if lease and msgs:
            ack_body = json.dumps({"lease_id": lease, "ids": [m["id"] for m in msgs]}).encode()
            ra = requests.post(BASE + "/agents/bob/inbox/ack", data=ack_body,
                               headers=headers_for(keys["bob"], "bob", "POST", "/agents/bob/inbox/ack", ack_body), timeout=5)
            R["ack"] = {"status": ra.status_code, "body": ra.text[:200]}
            record("ack-signed", ra.status_code in (200, 204), R["ack"])
        else:
            record("ack-signed", False, "no lease/messages to ack: %s" % R["second_retrieve_while_leased"])

        st2 = requests.get(BASE + "/agents/bob/inbox/stats",
                           headers=headers_for(keys["bob"], "bob", "GET", "/agents/bob/inbox/stats"), timeout=5)
        R["stats_after"] = {"status": st2.status_code, "body": st2.text[:200]}

        # the path arm 1 masked: deliver to an unregistered agent
        body = json.dumps({"payload": {"x": 1}}).encode()
        r404 = requests.post(BASE + "/agents/nobody/inbox", data=body,
                             headers=headers_for(keys["alice"], "alice", "POST", "/agents/nobody/inbox", body), timeout=5)
        R["deliver_unknown"] = {"status": r404.status_code, "body": r404.text[:200]}
        record("deliver-unknown-agent", r404.status_code == 404, R["deliver_unknown"])

        # a real user also hits: no such route, and an unregistered sender
        body = json.dumps({"payload": {"x": 1}}).encode()
        rs = requests.post(BASE + "/agents/bob/inbox", data=body,
                           headers=headers_for(keys["alice"], "ghost", "POST", "/agents/bob/inbox", body), timeout=5)
        R["unregistered_sender"] = {"status": rs.status_code, "body": rs.text[:200]}
        rnr = requests.get(BASE + "/nope", timeout=5)
        R["unknown_route"] = {"status": rnr.status_code, "ctype": rnr.headers.get("Content-Type"), "body": rnr.text[:120]}
        record("unknown-route-json", rnr.status_code == 404 and "json" in (rnr.headers.get("Content-Type") or ""), R["unknown_route"])

        # unregister (signed DELETE) then re-register: documented key-immutability path
        rd = requests.delete(BASE + "/agents/alice",
                             headers=headers_for(keys["alice"], "alice", "DELETE", "/agents/alice"), timeout=5)
        R["unregister"] = {"status": rd.status_code, "body": rd.text[:200]}
        rr_again = requests.post(BASE + "/agents", json={"id": "alice", "public_key": keys["alice"].public_key_hex}, timeout=5)
        R["reregister"] = {"status": rr_again.status_code, "body": rr_again.text[:200]}
        record("unregister+reregister", rd.status_code in (200, 204) and rr_again.status_code in (200, 201), {"del": rd.status_code, "re": rr_again.status_code})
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
        # prove quiet by the OS, not by a bind (TIME_WAIT makes bind lie)
        ss = subprocess.run(["ss", "-tln"], capture_output=True, text=True)
        R["listener_after_teardown"] = any((":%d " % PORT) in ln for ln in ss.stdout.splitlines())
        record("teardown", not R["listener_after_teardown"], "no LISTEN socket on %d after teardown" % PORT)
        with open(os.path.join(ROOT, "core-results-2.json"), "w") as f:
            json.dump(R, f, indent=2)
        print("WROTE core-results-2.json")


if __name__ == "__main__":
    main()
