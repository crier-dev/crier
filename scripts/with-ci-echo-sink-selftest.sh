#!/usr/bin/env bash
# Selftest for scripts/with-ci-echo-sink.sh (INT-CI-052 AC5).
#
# Self-contained: needs only python3 + curl + bash. No external network — the
# non-local arm uses a TEST-NET-1 address (192.0.2.1) which can never route.
# No pkill/pgrep anywhere: every process is tracked by explicit pid and port.
set -u

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
WRAPPER="$HERE/with-ci-echo-sink.sh"

fail() { echo "FAIL: $*" >&2; exit 1; }
pass() { echo "PASS: $*"; }

[ -x "$WRAPPER" ] || fail "wrapper $WRAPPER missing or not executable"

# free_port: ask the kernel for an unused TCP port (bind to 0, read it back).
free_port() {
    python3 - <<'PY'
import socket
s = socket.socket()
s.bind(("", 0))
print(s.getsockname()[1])
s.close()
PY
}

wait_health() { # port -> succeeds when /health answers (bounded, ~10s)
    for _ in $(seq 1 10); do
        curl -sf --max-time 1 "http://localhost:$1/health" >/dev/null 2>&1 && return 0
        sleep 0.25
    done
    return 1
}

health_once() { # single bounded probe for expected-failure paths
    curl -sf --max-time 1 "http://localhost:$1/health" >/dev/null 2>&1
}

# ---------------------------------------------------------------------------
# (a) missing SINK_URL => nonzero + "sink unavailable", before anything runs
# ---------------------------------------------------------------------------
out="$(env -u SINK_URL bash "$WRAPPER" true 2>&1)"
rc=$?
if [ "$rc" -eq 0 ]; then fail "a: missing SINK_URL must exit nonzero (rc=$rc)"; fi
case "$out" in
    *"sink unavailable"*) ;;
    *) fail "a: missing SINK_URL output lacks 'sink unavailable': $out" ;;
esac
pass "a: missing SINK_URL => rc=$rc + 'sink unavailable' token"

# ---------------------------------------------------------------------------
# (b) live sink is reused, not owned: wrapper sees it, leaves the pid running
# ---------------------------------------------------------------------------
port_b="$(free_port)"
python3 "$HERE/../deploy/crier-ci-sink.py" "$port_b" >/dev/null 2>&1 &
pid_b=$!
wait_health "$port_b" || { kill "$pid_b" 2>/dev/null; fail "b: fixture sink did not come up on $port_b"; }
SINK_URL="http://localhost:$port_b" bash "$WRAPPER" sh -c 'echo WRAPPED_SAW:$SINK_URL' >/tmp/with-ci-selftest-b.out 2>/dev/null
rc=$?
kill -0 "$pid_b" 2>/dev/null || { fail "b: pre-existing sink pid $pid_b was killed"; }
[ "$rc" -eq 0 ] || fail "b: wrapper rc=$rc (want 0)"
grep -q "WRAPPED_SAW:http://localhost:$port_b" /tmp/with-ci-selftest-b.out \
    || fail "b: wrapped command did not see SINK_URL (out: $(cat /tmp/with-ci-selftest-b.out))"
kill "$pid_b" 2>/dev/null
wait "$pid_b" 2>/dev/null
pass "b: live sink reused (wrapped cmd saw URL), wrapper did not kill pid $pid_b"

# ---------------------------------------------------------------------------
# (c) local unreachable host => wrapper starts the tracked sink, health answers,
#     started pid gone after exit
# ---------------------------------------------------------------------------
port_c="$(free_port)"
stderr_c="/tmp/with-ci-selftest-c.err"
SINK_URL="http://localhost:$port_c" bash "$WRAPPER" \
    curl -sf "http://localhost:$port_c/health" >/tmp/with-ci-selftest-c.out 2>"$stderr_c"
rc=$?
[ "$rc" -eq 0 ] || fail "c: wrapper rc=$rc (want 0); stderr: $(cat "$stderr_c")"
grep -q '"status":"ok"' /tmp/with-ci-selftest-c.out \
    || fail "c: wrapped curl did not get health body (out: $(cat /tmp/with-ci-selftest-c.out))"
pid_c="$(sed -n 's/.*started sink pid \([0-9][0-9]*\).*/\1/p' "$stderr_c" | head -n1)"
[ -n "$pid_c" ] || fail "c: could not read started sink pid from stderr: $(cat "$stderr_c")"
if kill -0 "$pid_c" 2>/dev/null; then fail "c: started sink pid $pid_c still alive after exit"; fi
sleep 0.5
if health_once "$port_c"; then fail "c: port $port_c still answering after exit"; fi
pass "c: local fallback started tracked sink (pid $pid_c), health answered, pid gone after exit"

# ---------------------------------------------------------------------------
# (d) occupied port with no /health => nonzero + occupied reason, foreign
#     process NOT killed
# ---------------------------------------------------------------------------
port_d="$(free_port)"
python3 -c "
import socket, sys
s = socket.socket()
s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
s.bind(('', $port_d))
s.listen(5)
while True:
    s.accept()
" >/dev/null 2>&1 &
pid_d=$!
sleep 0.5
if health_once "$port_d"; then kill -9 "$pid_d" 2>/dev/null; fail "d: fixture unexpectedly answers /health"; fi
out="$(SINK_URL="http://localhost:$port_d" bash "$WRAPPER" true 2>&1)"
rc=$?
if [ "$rc" -eq 0 ]; then fail "d: occupied port must exit nonzero (rc=$rc)"; fi
case "$out" in
    *"occupied"*) ;;
    *) fail "d: output lacks occupied reason: $out" ;;
esac
kill -0 "$pid_d" 2>/dev/null || fail "d: foreign listener pid $pid_d was killed"
kill -9 "$pid_d" 2>/dev/null
wait "$pid_d" 2>/dev/null
pass "d: occupied port without /health => rc=$rc + occupied reason, foreign pid $pid_d untouched"

# ---------------------------------------------------------------------------
# (e) non-local unreachable host (TEST-NET-1) => nonzero + owner-hosted reason,
#     no local sink started
# ---------------------------------------------------------------------------
port_e="$(free_port)"
out="$(SINK_URL="http://192.0.2.1:$port_e" bash "$WRAPPER" true 2>&1)"
rc=$?
if [ "$rc" -eq 0 ]; then fail "e: unreachable TEST-NET host must exit nonzero (rc=$rc)"; fi
case "$out" in
    *"owner-hosted"*) ;;
    *) fail "e: output lacks owner-hosted reason: $out" ;;
esac
if echo "$out" | grep -q "started sink pid"; then fail "e: wrapper started a local sink for a non-local host"; fi
pass "e: non-local unreachable host => rc=$rc + owner-hosted reason, no local start"

echo "with-ci-echo-sink-selftest: all arms passed"
exit 0
