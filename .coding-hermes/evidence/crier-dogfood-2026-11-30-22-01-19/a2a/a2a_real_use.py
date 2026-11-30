#!/usr/bin/env python3
"""Real-use dogfood: crier's outbound A2A client against a live crier peer.

This is a consumer script, not product code. It starts an unmodified crier
binary as a foreign peer, registers one opted-in A2A agent, then drives the
documented `crier a2a-client` verbs end to end and records timings/results.
"""
import json
import os
import pathlib
import socket
import subprocess
import sys
import time
import urllib.error
import urllib.request

ROOT = pathlib.Path(sys.argv[1]).resolve()
BIN = ROOT / "crier"
TOKEN = "SYNTHETIC-LOCAL-TOKEN-REDACTED"  # not a credential; literal scrubbed for the committed artifact
AGENT = "agent-b"
MESSAGE_A = "df-crier-20261130-a2aclient-a"
MESSAGE_B = "df-crier-20261130-a2aclient-b"
MALFORMED_URL = None  # filled by the caller when probing a bad card

results = []
timings = {}
server = None


def log(name, payload):
    results.append({"step": name, "at": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()), **payload})


def free_port():
    s = socket.socket()
    s.bind(("127.0.0.1", 0))
    p = s.getsockname()[1]
    s.close()
    return p


def http_json(method, url, body=None, token=None, timeout=10):
    data = None if body is None else json.dumps(body).encode()
    req = urllib.request.Request(url, data=data, method=method)
    if body is not None:
        req.add_header("Content-Type", "application/json")
    if token:
        req.add_header("Authorization", "Bearer " + token)
    t0 = time.perf_counter()
    try:
        with urllib.request.urlopen(req, timeout=timeout) as r:
            raw = r.read()
            return {"status": r.status, "headers": dict(r.headers), "body": raw.decode("utf-8", "replace"),
                    "ms": round((time.perf_counter() - t0) * 1000, 3)}
    except urllib.error.HTTPError as e:
        raw = e.read()
        return {"status": e.code, "headers": dict(e.headers), "body": raw.decode("utf-8", "replace"),
                "ms": round((time.perf_counter() - t0) * 1000, 3)}


def run_cli(label, args, extra_env=None):
    env = os.environ.copy()
    env.pop("CR_A2A_ENABLED", None)
    if extra_env:
        env.update(extra_env)
    t0 = time.perf_counter()
    cp = subprocess.run([str(BIN), "a2a-client", *args], capture_output=True, text=True, env=env, timeout=45)
    elapsed = round((time.perf_counter() - t0) * 1000, 3)
    item = {
        "label": label,
        "argv": ["crier", "a2a-client", *args],
        "exit_code": cp.returncode,
        "ms": elapsed,
        "stdout": cp.stdout,
        "stderr": cp.stderr,
    }
    log("cli", item)
    try:
        item["json"] = json.loads(cp.stdout) if cp.stdout.strip().startswith("{") else None
    except Exception:
        pass
    return item


def wait_health(base, timeout=20):
    t0 = time.perf_counter()
    deadline = time.time() + timeout
    last = None
    while time.time() < deadline:
        try:
            r = http_json("GET", base + "/health", timeout=2)
            if r["status"] == 200:
                return round((time.perf_counter() - t0) * 1000, 3), r
            last = r
        except Exception as e:
            last = {"error": repr(e)}
        time.sleep(0.1)
    raise RuntimeError(f"server never answered /health: {last}")


def main():
    global server
    port = free_port()
    base = f"http://127.0.0.1:{port}"
    key = ROOT / "peer-agent.key"
    record_dir = ROOT / "records"
    record_dir.mkdir(exist_ok=True)
    cred = ROOT / "peer.token"
    cred.write_text(TOKEN + "\n")
    cred.chmod(0o600)
    wrong = ROOT / "wrong.token"
    wrong.write_text("wrong-token\n")
    wrong.chmod(0o600)
    sqlite = ROOT / "peer-registry.sqlite"
    pidfile = ROOT / "peer.pid"
    stdout_path = ROOT / "peer.stdout.log"
    stderr_path = ROOT / "peer.stderr.log"

    kg = subprocess.run([str(BIN), "keygen", "-out", str(key), "-id", AGENT, "-json"],
                        capture_output=True, text=True, timeout=30)
    log("keygen", {"exit_code": kg.returncode, "stdout": kg.stdout, "stderr": kg.stderr})
    if kg.returncode != 0:
        raise RuntimeError("keygen failed")
    cfg = json.loads(kg.stdout)
    pub = cfg.get("public_key")
    if not pub:
        raise RuntimeError(f"keygen JSON has no public_key: {cfg}")

    env = os.environ.copy()
    env.update({
        "CR_A2A_ENABLED": "true",
        "CR_AUTH_TOKEN": TOKEN,
        "CR_REQUIRE_AGENT_SIG": "true",
        "CR_REGISTRY_SQLITE_PATH": str(sqlite),
        "CR_PIDFILE": str(pidfile),
    })
    boot0 = time.perf_counter()
    with stdout_path.open("wb") as out, stderr_path.open("wb") as err:
        server = subprocess.Popen([str(BIN), "-port", str(port)], stdout=out, stderr=err, env=env,
                                  cwd=str(ROOT))
    boot_ms, health = wait_health(base)
    timings["server_boot_ms"] = boot_ms
    log("server", {"port": port, "pid": server.pid, "boot_ms": boot_ms, "health": health})

    reg = http_json("POST", base + "/agents", {
        "id": AGENT,
        "public_key": pub,
        "capabilities": ["solver", "dogfood"],
        "a2a": {"enabled": True},
    }, token=TOKEN)
    log("register", reg)
    if reg["status"] not in (200, 201):
        raise RuntimeError(f"register failed: {reg}")

    # A2A client path: discovery first.
    card = run_cli("card_with_credential", ["card", "-url", base, "-agent-id", AGENT,
                                           "-credential-file", str(cred), "-json"])
    timings["card_ms"] = card["ms"]

    missing_cred = run_cli("card_without_credential", ["card", "-url", base, "-agent-id", AGENT, "-json"])
    wrong_cred = run_cli("card_with_wrong_credential", ["card", "-url", base, "-agent-id", AGENT,
                                                        "-credential-file", str(wrong), "-json"])

    rec_a = record_dir / "task-a.json"
    send_a = run_cli("send_cold", ["send", "-url", base, "-agent-id", AGENT,
                                   "-credential-file", str(cred), "-text",
                                   "deploy the canary from dogfood 2026-11-30",
                                   "-message-id", MESSAGE_A, "-record", str(rec_a), "-json"])
    timings["send_cold_ms"] = send_a["ms"]
    task_a = (send_a.get("json") or {}).get("task_id")
    if not task_a:
        raise RuntimeError(f"send_cold did not return a task_id: {send_a}")

    replay = run_cli("send_same_message_id", ["send", "-url", base, "-agent-id", AGENT,
                                             "-credential-file", str(cred), "-text",
                                             "deploy the canary from dogfood 2026-11-30",
                                             "-message-id", MESSAGE_A, "-json"])
    timings["send_replay_ms"] = replay["ms"]

    rec_b = record_dir / "task-b.json"
    send_b = run_cli("send_warm_new_message", ["send", "-url", base, "-agent-id", AGENT,
                                              "-credential-file", str(cred), "-text",
                                              "second independent task",
                                              "-message-id", MESSAGE_B,
                                              "-record", str(rec_b), "-json"])
    timings["send_warm_ms"] = send_b["ms"]
    task_b = (send_b.get("json") or {}).get("task_id")

    get_a = run_cli("get_a", ["get", "-url", base, "-agent-id", AGENT,
                              "-credential-file", str(cred), "-task", task_a, "-json"])
    get_b = run_cli("get_b", ["get", "-url", base, "-agent-id", AGENT,
                              "-credential-file", str(cred), "-task", task_b, "-json"])

    cancel_a = run_cli("cancel_a", ["cancel", "-url", base, "-agent-id", AGENT,
                                    "-credential-file", str(cred), "-task", task_a, "-json"])
    get_after_cancel = run_cli("get_a_after_cancel", ["get", "-url", base, "-agent-id", AGENT,
                                                      "-credential-file", str(cred), "-task", task_a, "-json"])
    cancel_b = run_cli("cancel_b", ["cancel", "-url", base, "-agent-id", AGENT,
                                    "-credential-file", str(cred), "-task", task_b, "-json"])

    # A non-existent host: the documented PEER_UNREACHABLE class (exit 1).
    run_cli("card_unreachable", ["card", "-url", "http://127.0.0.1:1", "-json"])

    # Record file facts, including the mode the docs promise.
    record_facts = {}
    for p in (rec_a, rec_b):
        if p.exists():
            st = p.stat()
            record_facts[p.name] = {"mode": oct(st.st_mode & 0o777), "sha256": __import__("hashlib").sha256(p.read_bytes()).hexdigest(),
                                    "json": json.loads(p.read_text())}
    log("records", record_facts)

    # Independent idempotency check: same task id and replay=true.
    a = send_a.get("json") or {}
    r = replay.get("json") or {}
    checks = {
        "same_task_on_replay": bool(a.get("task_id")) and a.get("task_id") == r.get("task_id"),
        "replay_marked": r.get("replayed") is True,
        "different_task_for_new_message": bool(task_a and task_b and task_a != task_b),
        "get_a_submitted": (get_a.get("json") or {}).get("state") == "TASK_STATE_SUBMITTED",
        "get_b_submitted": (get_b.get("json") or {}).get("state") == "TASK_STATE_SUBMITTED",
        "cancel_a_ok": cancel_a["exit_code"] == 0,
        "cancel_b_ok": cancel_b["exit_code"] == 0,
        "get_after_cancel_refused": get_after_cancel["exit_code"] == 8,
        "record_modes_0600": all(v["mode"] == "0o600" for v in record_facts.values()),
        "card_exit_0": card["exit_code"] == 0,
        "missing_credential_exit_5": missing_cred["exit_code"] == 5,
        "wrong_credential_exit_5": wrong_cred["exit_code"] == 5,
    }
    log("checks", checks)
    log("timings", timings)

    summary = {
        "port": port,
        "agent": AGENT,
        "server_pid": server.pid,
        "task_a": task_a,
        "task_b": task_b,
        "checks": checks,
        "timings_ms": timings,
        "results": results,
    }
    (ROOT / "real-use-results.json").write_text(json.dumps(summary, indent=2) + "\n")
    print(json.dumps({"checks": checks, "timings_ms": timings, "task_a": task_a, "task_b": task_b,
                      "results_file": str(ROOT / "real-use-results.json")}, indent=2))
    return 0 if all(checks.values()) else 1


if __name__ == "__main__":
    rc = 1
    try:
        rc = main()
    finally:
        if server is not None and server.poll() is None:
            server.terminate()
            try:
                server.wait(timeout=10)
            except subprocess.TimeoutExpired:
                server.kill()
                server.wait(timeout=5)
            log("server_stop", {"returncode": server.returncode})
            # Persist even on exception paths.
            try:
                p = ROOT / "real-use-results.json"
                if p.exists():
                    data = json.loads(p.read_text())
                    data["results"] = results
                    p.write_text(json.dumps(data, indent=2) + "\n")
            except Exception:
                pass
    sys.exit(rc)
