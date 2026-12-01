#!/usr/bin/env python3
"""Dogfood delivery-10 core-surface arm for crier @ HEAD 596c82b7.

Walks TESTERS.md §1-§2 the way a new user does: boot a fresh build, register
two agents with `crier keygen`, move a real message inbox-to-inbox, run the
documented round-trip + two-agent client scripts, hit the documented error
paths, test the in-memory restart claim, and time the headline operation.

Owns its own process group; teardown asserts the port went quiet.
No repo writes: everything lands under the scratch root.
"""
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
PORT = 18767
BASE = "http://127.0.0.1:%d" % PORT
os.makedirs(KEYS, exist_ok=True)

sys.path.insert(0, os.path.join(SRC, "clients", "python"))
import requests  # noqa: E402
from crier_client import SigningKey  # noqa: E402

R = {"tree": os.environ.get("TREE_SHA", ""), "port": PORT, "steps": []}


def record(name, ok, detail):
    R["steps"].append({"step": name, "ok": bool(ok), "detail": detail})
    print(("PASS " if ok else "FAIL ") + name + " :: " + str(detail)[:400], flush=True)


def port_free(port):
    s = socket.socket()
    try:
        s.bind(("127.0.0.1", port))
        return True
    except OSError:
        return False
    finally:
        s.close()


def wait_health(timeout=25.0):
    t0 = time.time()
    while time.time() - t0 < timeout:
        try:
            if requests.get(BASE + "/health", timeout=1.0).status_code == 200:
                return (time.time() - t0) * 1000.0
        except Exception:
            pass
        time.sleep(0.02)
    return None


def boot(tag):
    env = dict(os.environ)
    env["CR_GUARD_ENABLED"] = "false"
    for k in ("CR_DATABASE_URL", "DATABASE_URL", "CRIER_DATABASE_URL", "CR_AUTH_TOKEN"):
        env.pop(k, None)
    log = open(os.path.join(ROOT, "server-%s.log" % tag), "wb")
    p = subprocess.Popen(
        [os.path.join(SRC, "bin", "crier"), "-port", str(PORT),
         "-pidfile", os.path.join(ROOT, "crier-%s.pid" % tag)],
        cwd=ROOT, env=env, stdout=log, stderr=subprocess.STDOUT, start_new_session=True,
    )
    return p, wait_health()


def shutdown(p):
    try:
        os.killpg(os.getpgid(p.pid), signal.SIGTERM)
    except ProcessLookupError:
        pass
    for _ in range(100):
        if p.poll() is not None:
            break
        time.sleep(0.05)
    try:
        os.killpg(os.getpgid(p.pid), signal.SIGKILL)
    except (ProcessLookupError, PermissionError):
        pass
    p.wait(timeout=10)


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


def ms(fn, n=5):
    samples = []
    last = None
    for _ in range(n):
        t0 = time.perf_counter()
        last = fn()
        samples.append((time.perf_counter() - t0) * 1000.0)
    return statistics.median(samples), samples, last


def main():
    if not port_free(PORT):
        record("port-free", False, "port %d already held; refusing to probe" % PORT)
        return
    record("port-free", True, "port %d free before boot" % PORT)

    srv, boot_ms = boot("a")
    R["boot_ms"] = boot_ms
    record("boot", boot_ms is not None, "health answered after %s ms" % (None if boot_ms is None else round(boot_ms, 1)))
    if boot_ms is None:
        shutdown(srv)
        return

    try:
        # ---- documented surfaces ----
        health_ms, health_samples, rh = ms(lambda: requests.get(BASE + "/health", timeout=5))
        R["health_ms"] = {"median": round(health_ms, 3), "samples": [round(x, 3) for x in health_samples]}
        record("health", rh.status_code == 200 and rh.json().get("status") == "ok", rh.text[:120])

        rv = requests.get(BASE + "/version", timeout=5)
        R["version"] = {"status": rv.status_code, "body": rv.text[:200], "json": rv.json() if rv.headers.get("Content-Type", "").startswith("application/json") else None}
        record("version", rv.status_code == 200, R["version"])

        rd = requests.get(BASE + "/docs", timeout=10)
        R["docs"] = {"status": rd.status_code, "ctype": rd.headers.get("Content-Type"), "bytes": len(rd.content)}
        record("docs-page", rd.status_code == 200 and "html" in (rd.headers.get("Content-Type") or ""), R["docs"])

        ro = requests.get(BASE + "/openapi.json", timeout=10)
        spec = ro.json() if ro.status_code == 200 else {}
        paths = spec.get("paths", {})
        R["openapi"] = {"status": ro.status_code, "paths": len(paths), "title": spec.get("info", {}).get("title")}
        record("openapi", ro.status_code == 200 and len(paths) > 10, R["openapi"])
        R["docs_links_spec"] = ("/openapi.json" in rd.text) and ("/openapi.yaml" in rd.text)
        record("docs-links-spec", R["docs_links_spec"], "static page links /openapi.json and /openapi.yaml")

        # ---- keygen: the documented no-ceremony path ----
        kg = {}
        for aid in ("alice", "bob"):
            kp = os.path.join(KEYS, aid + ".key")
            if os.path.exists(kp):
                os.chmod(kp, 0o600)
            p = subprocess.run([os.path.join(SRC, "bin", "crier"), "keygen", "-out", kp, "-id", aid],
                               capture_output=True, text=True, timeout=30)
            kg[aid] = {"rc": p.returncode, "stdout": p.stdout.strip(),
                       "mode": oct(os.stat(kp).st_mode & 0o777) if os.path.exists(kp) else None}
        R["keygen"] = kg
        record("keygen", all(v["rc"] == 0 and v["mode"] == "0o600" for v in kg.values()),
               {k: (v["rc"], v["mode"]) for k, v in kg.items()})

        keys = {a: SigningKey.from_pem_file(os.path.join(KEYS, a + ".key")) for a in ("alice", "bob")}
        # doc claim: keygen prints "the exact POST /agents body" — check the pubkey it printed
        printed = kg["alice"]["stdout"]
        R["keygen_body_matches"] = keys["alice"].public_key_hex in printed
        record("keygen-print-matches", R["keygen_body_matches"],
               "printed body carries the derived pubkey" if R["keygen_body_matches"] else printed[:300])

        # ---- register both agents ----
        reg = {}
        for aid, k in keys.items():
            r = requests.post(BASE + "/agents", json={"id": aid, "public_key": k.public_key_hex}, timeout=5)
            reg[aid] = {"status": r.status_code, "body": r.text[:200]}
        R["register"] = reg
        record("register", all(v["status"] == 201 for v in reg.values()), reg)
        rl = requests.get(BASE + "/agents", timeout=5)
        listed = [a.get("id") for a in (rl.json().get("agents") or [])] if rl.status_code == 200 else []
        R["agent_list"] = listed
        record("registry-list", rl.status_code == 200 and "alice" in listed and "bob" in listed, listed)

        # ---- the headline operation: deliver alice -> bob, read it back as bob ----
        body = json.dumps({"hello": "bob", "from": "alice", "n": 1}).encode()
        d_ms, d_samples, dr = ms(lambda: requests.post(
            BASE + "/agents/bob/inbox", data=body, headers=headers_for(keys["alice"], "alice", "POST", "/agents/bob/inbox", body), timeout=5))
        R["deliver_ms"] = {"median": round(d_ms, 3), "samples": [round(x, 3) for x in d_samples]}
        record("deliver", dr.status_code == 201, {"status": dr.status_code, "body": dr.text[:200]})
        msg_id = (dr.json() or {}).get("id") if dr.headers.get("Content-Type", "").startswith("application/json") else None

        r_ms, r_samples, rr = ms(lambda: requests.get(
            BASE + "/agents/bob/inbox", headers=headers_for(keys["bob"], "bob", "GET", "/agents/bob/inbox"), timeout=5))
        R["retrieve_ms"] = {"median": round(r_ms, 3), "samples": [round(x, 3) for x in r_samples]}
        payloads = rr.json().get("messages", []) if rr.status_code == 200 else []
        R["retrieve"] = {"status": rr.status_code, "count": len(payloads), "lease_id": (rr.json() or {}).get("lease_id"), "first_payload_b64": (payloads[0].get("payload") if payloads else None)}
        record("retrieve", rr.status_code == 200 and len(payloads) >= 1, R["retrieve"])
        if payloads and payloads[0].get("payload"):
            import base64
            try:
                R["payload_decoded"] = json.loads(base64.b64decode(payloads[0]["payload"]))
            except Exception as exc:
                R["payload_decoded"] = "decode-error: %s" % exc
        record("payload-roundtrip", R.get("payload_decoded", {}).get("hello") == "bob" if isinstance(R.get("payload_decoded"), dict) else False, R.get("payload_decoded"))

        # ---- negative controls the docs promise ----
        ru = requests.get(BASE + "/agents/bob/inbox", timeout=5)
        R["unsigned_retrieve"] = {"status": ru.status_code, "body": ru.text[:200]}
        record("unsigned-retrieve-refused", ru.status_code == 401, R["unsigned_retrieve"])

        rw = requests.get(BASE + "/agents/bob/inbox",
                          headers=headers_for(keys["alice"], "alice", "GET", "/agents/bob/inbox"), timeout=5)
        R["wrong_key_retrieve"] = {"status": rw.status_code, "body": rw.text[:200]}
        record("wrong-key-refused", rw.status_code in (401, 403), R["wrong_key_retrieve"])

        rst = requests.get(BASE + "/agents/bob/inbox",
                           headers=headers_for(keys["bob"], "bob", "GET", "/agents/bob/inbox", ts=int(time.time()) - 120), timeout=5)
        R["stale_ts_retrieve"] = {"status": rst.status_code, "body": rst.text[:200]}
        record("stale-timestamp-refused", rst.status_code == 401, R["stale_ts_retrieve"])

        # deliver to an unregistered agent
        b2 = json.dumps({"hello": "ghost"}).encode()
        r404 = requests.post(BASE + "/agents/nobody/inbox", data=b2,
                             headers=headers_for(keys["alice"], "alice", "POST", "/agents/nobody/inbox", b2), timeout=5)
        R["deliver_unknown"] = {"status": r404.status_code, "body": r404.text[:200]}
        record("deliver-unknown-agent", r404.status_code == 404, R["deliver_unknown"])

        # oversized body against the documented 1 MiB cap
        big = b'{"blob":"' + b"x" * (1024 * 1024 + 64) + b'"}'
        rbig = requests.post(BASE + "/agents/bob/inbox", data=big,
                             headers=headers_for(keys["alice"], "alice", "POST", "/agents/bob/inbox", big), timeout=10)
        R["oversize"] = {"status": rbig.status_code, "body": rbig.text[:160]}
        record("oversize-413", rbig.status_code == 413, R["oversize"])

        # malformed JSON
        bad = b"{not json"
        rbad = requests.post(BASE + "/agents/bob/inbox", data=bad,
                             headers=headers_for(keys["alice"], "alice", "POST", "/agents/bob/inbox", bad), timeout=5)
        R["bad_json"] = {"status": rbad.status_code, "body": rbad.text[:160]}
        record("bad-json-4xx", 400 <= rbad.status_code < 500, R["bad_json"])

        # ---- documented shipped clients (the copy-me path) ----
        clients = {}
        p = subprocess.run([sys.executable, os.path.join(SRC, "clients", "python", "round_trip.py"),
                            "--server", BASE, "--id", "alice", "--key", os.path.join(KEYS, "alice.key")],
                           capture_output=True, text=True, timeout=180)
        clients["round_trip"] = {"rc": p.returncode, "tail": (p.stdout or p.stderr)[-1200:]}
        record("client-round-trip", p.returncode == 0, clients["round_trip"]["tail"][-500:])

        p2 = subprocess.run([sys.executable, os.path.join(SRC, "clients", "python", "two_agents.py"),
                             "--server", BASE, "--alice-id", "alice", "--alice-key", os.path.join(KEYS, "alice.key"),
                             "--bob-id", "bob", "--bob-key", os.path.join(KEYS, "bob.key")],
                            capture_output=True, text=True, timeout=180)
        clients["two_agents"] = {"rc": p2.returncode, "tail": (p2.stdout or p2.stderr)[-1200:]}
        record("client-two-agents", p2.returncode == 0, clients["two_agents"]["tail"][-500:])
        R["clients"] = clients

        # ---- trustworthiness: the documented in-memory restart claim ----
        b3 = json.dumps({"hello": "survive?"}).encode()
        requests.post(BASE + "/agents/bob/inbox", data=b3,
                      headers=headers_for(keys["alice"], "alice", "POST", "/agents/bob/inbox", b3), timeout=5)
        shutdown(srv)
        time.sleep(0.3)
        srv, boot2_ms = boot("b")
        R["boot2_ms"] = boot2_ms
        rr2 = requests.get(BASE + "/agents/bob/inbox",
                           headers=headers_for(keys["bob"], "bob", "GET", "/agents/bob/inbox"), timeout=5)
        R["restart_inmemory"] = {"status": rr2.status_code, "body": rr2.text[:200]}
        # docs say in-memory keeps nothing; a 404 (agent gone) or empty inbox are both "nothing kept"
        kept = rr2.status_code == 200 and len((rr2.json() or {}).get("messages") or []) > 0
        record("inmemory-restart-drops-state", not kept, R["restart_inmemory"])
    except Exception:
        traceback.print_exc()
        R["exception"] = traceback.format_exc()[-2000:]
    finally:
        shutdown(srv)
        time.sleep(0.2)
        R["port_free_after_teardown"] = port_free(PORT)
        record("teardown", R["port_free_after_teardown"], "port %d free after group SIGTERM/SIGKILL" % PORT)
        with open(os.path.join(ROOT, "core-results.json"), "w") as f:
            json.dump(R, f, indent=2)
        print("WROTE " + os.path.join(ROOT, "core-results.json"))


if __name__ == "__main__":
    main()
