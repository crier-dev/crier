#!/usr/bin/env python3
"""Edge-path dogfood for `crier a2a-client`: what a script sees when the
post-send record cannot be written, and whether -record's documented 0600
mode is enforced when the path already exists."""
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
AGENT = "agent-edge"
MESSAGE = "df-crier-20261130-record-edge"
out = {"steps": []}


def free_port():
    s = socket.socket(); s.bind(("127.0.0.1", 0)); p = s.getsockname()[1]; s.close(); return p


def run(label, args):
    t0 = time.perf_counter()
    cp = subprocess.run([str(BIN), "a2a-client", *args], capture_output=True, text=True, timeout=40)
    item = {"label": label, "exit_code": cp.returncode, "ms": round((time.perf_counter() - t0) * 1000, 3),
            "stdout": cp.stdout, "stderr": cp.stderr}
    out["steps"].append(item)
    return item


def main():
    port = free_port()
    base = f"http://127.0.0.1:{port}"
    key = ROOT / "edge-agent.key"
    cred = ROOT / "edge.token"
    cred.write_text(TOKEN + "\n"); cred.chmod(0o600)
    kg = subprocess.run([str(BIN), "keygen", "-out", str(key), "-id", AGENT, "-json"],
                        capture_output=True, text=True, timeout=30, check=True)
    pub = json.loads(kg.stdout)["public_key"]
    env = os.environ.copy()
    env.update({"CR_A2A_ENABLED": "true", "CR_AUTH_TOKEN": TOKEN,
                "CR_REQUIRE_AGENT_SIG": "true", "CR_PIDFILE": str(ROOT / "edge.pid")})
    with (ROOT / "edge-peer.stdout.log").open("wb") as o, (ROOT / "edge-peer.stderr.log").open("wb") as e:
        proc = subprocess.Popen([str(BIN), "-port", str(port)], stdout=o, stderr=e, env=env, cwd=str(ROOT))
    try:
        deadline = time.time() + 20
        while time.time() < deadline:
            try:
                with urllib.request.urlopen(base + "/health", timeout=1) as r:
                    if r.status == 200:
                        break
            except Exception:
                time.sleep(0.1)
        else:
            raise RuntimeError("peer did not start")

        req = urllib.request.Request(base + "/agents", method="POST",
                                     data=json.dumps({"id": AGENT, "public_key": pub,
                                                      "a2a": {"enabled": True}}).encode())
        req.add_header("Content-Type", "application/json")
        req.add_header("Authorization", "Bearer " + TOKEN)
        with urllib.request.urlopen(req, timeout=10) as r:
            out["register"] = {"status": r.status, "body": r.read().decode()}

        # 1. -record over an existing 0644 file: does it become 0600?
        existing = ROOT / "edge-existing-record.json"
        existing.write_text("{}\n")
        existing.chmod(0o644)
        before = oct(existing.stat().st_mode & 0o777)
        card = run("card_record_existing_0644", ["card", "-url", base, "-agent-id", AGENT,
                                                "-credential-file", str(cred),
                                                "-record", str(existing), "-json"])
        after = oct(existing.stat().st_mode & 0o777)
        out["record_mode"] = {"before": before, "after": after, "exit_code": card["exit_code"],
                              "env_umask": oct(os.umask(0o022))}

        # 2. A send whose record path cannot be written. The send itself is
        #    accepted by the peer; the CLI then returns exit 2 before printing
        #    any result. Re-running with the SAME message-id and a writable
        #    record proves whether the first send created the task.
        bad_record = "/proc/1/crier-dogfood-record.json"
        bad = run("send_bad_record", ["send", "-url", base, "-agent-id", AGENT,
                                      "-credential-file", str(cred), "-text", "record failure probe",
                                      "-message-id", MESSAGE, "-record", bad_record, "-json"])
        good_record = ROOT / "edge-good-record.json"
        retry = run("send_same_id_writable_record", ["send", "-url", base, "-agent-id", AGENT,
                                                    "-credential-file", str(cred), "-text", "record failure probe",
                                                    "-message-id", MESSAGE,
                                                    "-record", str(good_record), "-json"])
        out["record_failure"] = {
            "bad_exit": bad["exit_code"],
            "bad_stdout_is_empty": bad["stdout"] == "",
            "bad_stderr": bad["stderr"].strip(),
            "retry_exit": retry["exit_code"],
            "retry_json": json.loads(retry["stdout"]) if retry["stdout"].strip() else None,
        }
        if good_record.exists():
            out["record_failure"]["good_record"] = json.loads(good_record.read_text())

        # 3. A card with an alternate API-key scheme against a static foreign
        #    peer is exercised separately in a2a_foreign_peer.py.
        (ROOT / "a2a-edge-results.json").write_text(json.dumps(out, indent=2) + "\n")
        print(json.dumps(out, indent=2))
        return 0
    finally:
        proc.terminate()
        try:
            proc.wait(timeout=10)
        except subprocess.TimeoutExpired:
            proc.kill(); proc.wait(timeout=5)


if __name__ == "__main__":
    sys.exit(main())
