#!/usr/bin/env bash
# Selftest for scripts/with-ci-echo-sink.sh (INT-CI-052 AC5 + R2).
#
# Self-contained: needs only python3 + curl + bash. No external network — the
# substitution arms use a TEST-NET-1 address (192.0.2.1) which can never
# route, so the wrapper must substitute a runner-local sink for it.
# No pkill/pgrep anywhere: every process is tracked by explicit pid and port.
set -u

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
WRAPPER="$HERE/with-ci-echo-sink.sh"

fail() { echo "FAIL: $*"; exit 1; }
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

started_sink_pid() { # stderr file -> "started sink pid <n>" from the wrapper
    sed -n 's/.*started sink pid \([0-9][0-9]*\).*/\1/p' "$1" | head -n1
}

# wait_started_sink_pid: the wrapper prints "started sink pid <n>" right after
# its own health loop breaks, which can lag the port first answering — poll the
# stderr file for the line (bounded ~5s) instead of reading it once.
wait_started_sink_pid() {
    local file="$1" i pid
    for i in $(seq 1 20); do
        pid="$(started_sink_pid "$file")"
        [ -n "$pid" ] && { echo "$pid"; return 0; }
        sleep 0.25
    done
    return 1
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
pid_c="$(started_sink_pid "$stderr_c")"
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
# (e) non-local unreachable host (TEST-NET-1) => runner-local substitution AND
#     --sink ARGV rewrite (INT-CI-052 R2). The workflow caller expands
#     "$SINK_URL" before the wrapper starts, so a stand-in wrapped script that
#     parses --sink from ARGV (the way scripts/bunker-matrix.sh does) must see
#     the loopback URL, not the pre-expanded peer URL. Health must answer over
#     the loopback URL and the started sink pid must be gone after a normal
#     exit. (Asserting only \$SINK_URL from the environment is NOT enough —
#     R1 made that pass while the matrix still dialed the dead peer.)
# ---------------------------------------------------------------------------
port_e="$(free_port)"
probe_e="/tmp/with-ci-selftest-e-probe.sh"
cat >"$probe_e" <<'EOF'
#!/usr/bin/env bash
# Stand-in for scripts/bunker-matrix.sh: parse --sink from ARGV, print the
# value it will actually dial, and prove that URL answers /health.
sink=""
while [ "$#" -gt 0 ]; do
    case "$1" in
        --sink) sink="$2"; shift 2 ;;
        --sink=*) sink="${1#--sink=}"; shift ;;
        *) shift ;;
    esac
done
echo "PROBE_SAW_ARGV:$sink"
echo "PROBE_SAW_ENV:$SINK_URL"
curl -sf "$sink/health"
EOF
stderr_e="/tmp/with-ci-selftest-e.err"
peer_e="http://192.0.2.1:$port_e"
SINK_URL="$peer_e" bash "$WRAPPER" -- bash "$probe_e" --sink "$peer_e" \
    >/tmp/with-ci-selftest-e.out 2>"$stderr_e"
rc=$?
[ "$rc" -eq 0 ] || fail "e: wrapper rc=$rc (want 0); stderr: $(cat "$stderr_e")"
case "$(cat "$stderr_e")" in
    *"is not runner-local — substituting a runner-local sink on 127.0.0.1:$port_e"*) ;;
    *) fail "e: output lacks runner-local substitution line: $(cat "$stderr_e")" ;;
esac
grep -q "PROBE_SAW_ARGV:http://127.0.0.1:$port_e" /tmp/with-ci-selftest-e.out \
    || fail "e: probe parsed the pre-expanded peer URL from argv, not the loopback rewrite (out: $(cat /tmp/with-ci-selftest-e.out))"
grep -q "PROBE_SAW_ENV:http://127.0.0.1:$port_e" /tmp/with-ci-selftest-e.out \
    || fail "e: wrapped command did not see loopback SINK_URL env (out: $(cat /tmp/with-ci-selftest-e.out))"
grep -q '"status":"ok"' /tmp/with-ci-selftest-e.out \
    || fail "e: health did not answer over the rewritten loopback URL (out: $(cat /tmp/with-ci-selftest-e.out))"
pid_e="$(started_sink_pid "$stderr_e")"
[ -n "$pid_e" ] || fail "e: could not read started sink pid from stderr: $(cat "$stderr_e")"
if kill -0 "$pid_e" 2>/dev/null; then fail "e: started sink pid $pid_e still alive after exit"; fi
sleep 0.5
if health_once "$port_e"; then fail "e: port $port_e still answering after exit"; fi
pass "e: TEST-NET host substituted (pid $pid_e); probe parsed --sink from argv and saw loopback http://127.0.0.1:$port_e, health answered, pid gone after exit"

# ---------------------------------------------------------------------------
# (f) SIGTERM to the wrapper while the wrapped command ignores TERM =>
#     wrapper exits 143, the wrapped child is killed (escalated to SIGKILL),
#     the started sink pid is gone and the port is silent (INT-CI-052 R2).
#     (trap '' TERM; exec sleep) keeps ONE pid: sleep inherits the ignored
#     disposition across exec, so it genuinely ignores TERM and the escalation
#     is exercised without orphaning a grandchild.
# ---------------------------------------------------------------------------
port_f="$(free_port)"
stderr_f="/tmp/with-ci-selftest-f.err"
child_f_file="/tmp/with-ci-selftest-f.child"
rm -f "$child_f_file"
SINK_URL="http://localhost:$port_f" bash "$WRAPPER" -- \
    sh -c "trap '' TERM; echo \$\$ > '$child_f_file'; exec sleep 30" \
    >/dev/null 2>"$stderr_f" &
wrap_f=$!
wait_health "$port_f" || kill -TERM "$wrap_f" 2>/dev/null
if health_once "$port_f" && kill -0 "$wrap_f" 2>/dev/null; then
    : # sink up and wrapper alive — proceed with the signal
else
    kill -KILL "$wrap_f" 2>/dev/null
    wait "$wrap_f" 2>/dev/null
    fail "f: fixture did not reach the signalable state (stderr: $(cat "$stderr_f"))"
fi
pid_f="$(wait_started_sink_pid "$stderr_f")"
[ -n "$pid_f" ] || { kill -KILL "$wrap_f" 2>/dev/null; wait "$wrap_f" 2>/dev/null; fail "f: could not read started sink pid from stderr: $(cat "$stderr_f")"; }
child_f="$(cat "$child_f_file" 2>/dev/null)"
[ -n "$child_f" ] || { kill -KILL "$wrap_f" 2>/dev/null; wait "$wrap_f" 2>/dev/null; kill -TERM "$pid_f" 2>/dev/null; fail "f: wrapped child did not record its pid"; }
kill -TERM "$wrap_f"
wait "$wrap_f"; rc_f=$?
[ "$rc_f" -eq 143 ] || fail "f: wrapper rc=$rc_f after SIGTERM (want 143)"
if kill -0 "$child_f" 2>/dev/null; then
    kill -KILL "$child_f" 2>/dev/null; fail "f: TERM-ignoring wrapped child $child_f survived the wrapper"
fi
if kill -0 "$pid_f" 2>/dev/null; then
    kill -KILL "$pid_f" 2>/dev/null; fail "f: started sink pid $pid_f survived the wrapper's SIGTERM"
fi
sleep 0.5
if health_once "$port_f"; then fail "f: port $port_f still answering after SIGTERM cleanup"; fi
pass "f: SIGTERM => wrapper rc=143, TERM-ignoring child $child_f killed, sink pid $pid_f gone, port silent"

# ---------------------------------------------------------------------------
# (g) SIGKILL to the wrapper while the wrapped command sleeps => no shell trap
#     can catch it, so the sink must die via its own parent-death binding
#     (CRIER_CI_SINK_PDEATHSIG -> prctl): after a bounded wait the started
#     sink pid is gone and the port is silent (INT-CI-052 R2).
# ---------------------------------------------------------------------------
port_g="$(free_port)"
stderr_g="/tmp/with-ci-selftest-g.err"
SINK_URL="http://localhost:$port_g" bash "$WRAPPER" -- sleep 30 \
    >/dev/null 2>"$stderr_g" &
wrap_g=$!
wait_health "$port_g" || { kill -KILL "$wrap_g" 2>/dev/null; wait "$wrap_g" 2>/dev/null; fail "g: fixture sink did not come up on $port_g"; }
pid_g="$(wait_started_sink_pid "$stderr_g")"
[ -n "$pid_g" ] || { kill -KILL "$wrap_g" 2>/dev/null; wait "$wrap_g" 2>/dev/null; fail "g: could not read started sink pid from stderr: $(cat "$stderr_g")"; }
kill -KILL "$wrap_g"
wait "$wrap_g" 2>/dev/null
sink_gone=0
for _ in $(seq 1 40); do
    if ! kill -0 "$pid_g" 2>/dev/null; then
        sink_gone=1
        break
    fi
    sleep 0.25
done
[ "$sink_gone" -eq 1 ] || { kill -KILL "$pid_g" 2>/dev/null; fail "g: started sink pid $pid_g still alive 10s after the wrapper was SIGKILLed (pdeathsig missing?)"; }
sleep 0.5
if health_once "$port_g"; then fail "g: port $port_g still answering after the SIGKILLed wrapper died"; fi
pass "g: SIGKILL => wrapper killed; sink pid $pid_g reaped via parent-death binding, port silent"

# ---------------------------------------------------------------------------
# (h) CI_SINK_ADVERTISE_HOST set (INT-CI-052 R4) => the fallback rewrites
#     SINK_URL and --sink argv to http://<advertise-host>:<port> (a real local
#     address, the way CI advertises the sink for a remote bunker container),
#     /health answers over that advertised URL, and the started sink pid is
#     gone after a normal exit. The sink still binds 0.0.0.0.
# ---------------------------------------------------------------------------
port_h="$(free_port)"
advertise_h="$(hostname -I 2>/dev/null | awk '{print $1}')"
[ -n "$advertise_h" ] || fail "h: could not resolve a local advertise host via hostname -I"
probe_h="/tmp/with-ci-selftest-h-probe.sh"
cat >"$probe_h" <<'EOF'
#!/usr/bin/env bash
# Stand-in for scripts/bunker-matrix.sh: parse --sink from ARGV and print the
# value it will actually dial (the way CI's remote container would).
sink=""
while [ "$#" -gt 0 ]; do
    case "$1" in
        --sink) sink="$2"; shift 2 ;;
        --sink=*) sink="${1#--sink=}"; shift ;;
        *) shift ;;
    esac
done
echo "PROBE_SAW_ARGV:$sink"
curl -sf "$sink/health"
EOF
stderr_h="/tmp/with-ci-selftest-h.err"
want_h="http://${advertise_h}:${port_h}"
CI_SINK_ADVERTISE_HOST="$advertise_h" SINK_URL="http://192.0.2.1:$port_h" bash "$WRAPPER" -- \
    bash "$probe_h" --sink "http://192.0.2.1:$port_h" \
    >/tmp/with-ci-selftest-h.out 2>"$stderr_h"
rc=$?
[ "$rc" -eq 0 ] || fail "h: wrapper rc=$rc (want 0); stderr: $(cat "$stderr_h")"
grep -q "PROBE_SAW_ARGV:$want_h" /tmp/with-ci-selftest-h.out \
    || fail "h: probe did not see the advertised URL $want_h from argv (out: $(cat /tmp/with-ci-selftest-h.out))"
grep -q '"status":"ok"' /tmp/with-ci-selftest-h.out \
    || fail "h: health did not answer over the advertised URL $want_h (out: $(cat /tmp/with-ci-selftest-h.out))"
pid_h="$(started_sink_pid "$stderr_h")"
[ -n "$pid_h" ] || fail "h: could not read started sink pid from stderr: $(cat "$stderr_h")"
if kill -0 "$pid_h" 2>/dev/null; then fail "h: started sink pid $pid_h still alive after exit"; fi
sleep 0.5
if health_once "$port_h"; then fail "h: port $port_h still answering after exit"; fi
pass "h: CI_SINK_ADVERTISE_HOST=$advertise_h => probe parsed --sink from argv and saw $want_h, health answered, pid gone after exit"

echo "with-ci-echo-sink-selftest: all arms passed"
exit 0
