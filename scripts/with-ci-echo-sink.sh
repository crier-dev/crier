#!/usr/bin/env bash
# with-ci-echo-sink.sh — fail-closed SINK_URL preflight + runner-local echo sink.
#
# INT-CI-052: the blocking cell of the bunker config-matrix depends on an echo
# sink at SINK_URL. When that sink is an unsupervised external process and it
# dies, the whole battery reports connection refused and reads like a product
# regression. This wrapper makes the dependency explicit and self-healing:
#
#   1. SINK_URL must be set (machine-readable "sink unavailable: ..." failure
#      BEFORE any deployment runs).
#   2. If ${SINK_URL%/}/health answers (curl -sf --max-time 3), the sink is
#      already live — reuse it, own nothing, kill nothing.
#   3. Otherwise — whether the dead SINK_URL host is local or not (e.g. an
#      owner-hosted sink on a peer this runner does not own, run 47502269937)
#      — start the tracked deploy/crier-ci-sink.py on 0.0.0.0:<port> for the
#      duration of the wrapped command and rewrite SINK_URL to
#      http://<advertise-host>:<port> for the child, so it never depends on a
#      peer/tailscale address. Afterwards always kill that one child.
#   4. Genuine refusals fail closed with a "sink unavailable: ..." reason:
#      https URLs (fallback is local-http only), an occupied port whose
#      /health does not answer (a foreign process we refuse to touch), and
#      a sink that fails to start or answer /health.
#   5. The substitution is not env-only (INT-CI-052 R2): the workflow
#      caller expands "$SINK_URL" BEFORE this wrapper starts, and the wrapped
#      matrix reads --sink from argv — so the wrapper also rebuilds its argv
#      with every --sink value replaced by the advertise URL.
#   6. The advertise host is CI_SINK_ADVERTISE_HOST (INT-CI-052 R4), which
#      defaults to 127.0.0.1 for local runs and selftests. When the wrapped
#      client runs INSIDE a remote container (the bunker matrix deploys to a
#      container on the bunker host — run 47505542532), 127.0.0.1 is that
#      container's loopback and the sink is unreachable: the caller must set
#      CI_SINK_ADVERTISE_HOST to a runner (tailnet/LAN) address the remote
#      container can reach. The sink still binds 0.0.0.0:<port>.
#   7. The wrapper owns the started sink across signals: the wrapped command
#      runs as a background child so INT/TERM traps are delivered promptly
#      (bash otherwise defers them until the child returns), and the sink is
#      started with CRIER_CI_SINK_PDEATHSIG=1 so a SIGKILL'd wrapper cannot
#      orphan it (no shell trap can catch SIGKILL).
#
# Usage:
#   SINK_URL=http://localhost:19012 scripts/with-ci-echo-sink.sh -- <cmd> [args...]
#   SINK_URL=http://localhost:19012 scripts/with-ci-echo-sink.sh <cmd> [args...]
#
# The wrapped command's exit status is preserved; the locally started sink
# (if any) is cleaned up on EXIT/INT/TERM and dies with the wrapper even on
# SIGKILL. Requires only bash, curl, python3 and coreutils; no network beyond
# the health probe and the wrapped command.
set -u

usage() {
    echo "usage: SINK_URL=<url> $0 [--] <command> [args...]" >&2
}

fail_sink() {
    # Machine-readable failure contract (INT-CI-052 AC3): every refusal prints
    # the "sink unavailable:" token so callers/CI can classify it.
    echo "sink unavailable: $*" >&2
    exit 1
}

SINK_URL="${SINK_URL:-}"
[ -n "$SINK_URL" ] || fail_sink "SINK_URL is not set"

# INT-CI-052 R4: the address the substituted sink is advertised at. Defaults to
# loopback (local runs, selftests); CI sets it to a runner tailnet/LAN address
# when the wrapped client runs inside a remote container that cannot reach the
# runner's 127.0.0.1. The sink itself always binds 0.0.0.0:<port>.
advertise_host="${CI_SINK_ADVERTISE_HOST:-127.0.0.1}"

if [ "${1:-}" = "--" ]; then
    shift
fi
[ "$#" -gt 0 ] || { usage; exit 2; }

# --- trap wiring: always clean up the local sink, preserve the exit status ---
sink_pid=""
SINK_LOG=""
child_pid=""

# kill_and_reap PID: TERM, bounded wait (~2s), escalate to SIGKILL, reap.
kill_and_reap() {
    local pid="$1" i
    [ -n "$pid" ] || return 0
    if ! kill -0 "$pid" 2>/dev/null; then
        wait "$pid" 2>/dev/null
        return 0
    fi
    kill -TERM "$pid" 2>/dev/null
    for i in $(seq 1 20); do
        kill -0 "$pid" 2>/dev/null || break
        sleep 0.1
    done
    kill -KILL "$pid" 2>/dev/null
    wait "$pid" 2>/dev/null
}

# EXIT: kill only the started sink (never the wrapped command's own tree on a
# normal exit), remove the sink log, preserve the exit status.
cleanup() {
    rc=$?
    if [ -n "$sink_pid" ]; then
        kill_and_reap "$sink_pid"
    fi
    if [ -n "$SINK_LOG" ]; then
        rm -f "$SINK_LOG"
    fi
    exit "$rc"
}

# INT/TERM: kill the wrapped child (escalating past a TERM-ignoring child)
# and the started sink, then exit 130/143.
on_signal() {
    sig="$1"
    if [ -n "$child_pid" ]; then
        kill_and_reap "$child_pid"
    fi
    if [ -n "$sink_pid" ]; then
        kill_and_reap "$sink_pid"
    fi
    exit "$sig"
}
trap cleanup EXIT
trap 'on_signal 130' INT
trap 'on_signal 143' TERM

# --- 1. reuse a live sink; own nothing, kill nothing ---
health_url="${SINK_URL%/}/health"
if curl -sf --max-time 3 "$health_url" >/dev/null 2>&1; then
    echo "with-ci-echo-sink: sink alive at $health_url — reusing it" >&2
    "$@" &
    child_pid=$!
    wait "$child_pid"
    status=$?
    exit "$status"
fi
echo "with-ci-echo-sink: no live sink at $health_url — falling back" >&2

# --- 2. parse http(s) host and port ---
case "$SINK_URL" in
    http://*) ;;
    https://*)
        fail_sink "runner-local fallback only supports http"
        ;;
    *)
        fail_sink "cannot parse host and port from SINK_URL '$SINK_URL'"
        ;;
esac
rest="${SINK_URL#http://}"
hostport="${rest%%/*}"
port=""
if [[ "$hostport" == \[*\]*:* ]]; then
    # bracketed IPv6 literal: [::1]:19012
    host="${hostport%%]*}"
    host="${host#\[}"
    port="${hostport##*:}"
elif [[ "$hostport" == *:* ]]; then
    host="${hostport%%:*}"
    port="${hostport#*:}"
fi
case "$port" in
    ''|*[!0-9]*)
        fail_sink "cannot parse host and port from SINK_URL '$SINK_URL'"
        ;;
esac

# --- 3. runner-local substitution (INT-CI-052 R1) ---
is_local_host() {
    case "$1" in
        localhost|127.0.0.1|::1) return 0 ;;
    esac
    if command -v ip >/dev/null 2>&1; then
        if ip -4 -o addr show 2>/dev/null \
            | awk '{print $4}' | cut -d/ -f1 | grep -Fxq "$1"; then
            return 0
        fi
    fi
    return 1
}

# A dead SINK_URL on a host this runner does not own (owner-hosted sink on a
# peer, run 47502269937) is NOT an error: we substitute a runner-local sink on
# the same port. Never require the peer to be reachable or local to start it.
if ! is_local_host "$host"; then
    echo "with-ci-echo-sink: $host:$port is not runner-local — substituting a runner-local sink on ${advertise_host}:$port" >&2
fi

# --- 4. occupied-port refusal (never kill a foreign process) ---
port_has_listener() {
    if command -v ss >/dev/null 2>&1; then
        ss -ltnH "sport = :$port" 2>/dev/null | grep -q .
        return
    fi
    # No ss: a successful TCP connect means something is listening.
    if (exec 3<>"/dev/tcp/127.0.0.1/$port") 2>/dev/null; then
        exec 3>&- 2>/dev/null
        return 0
    fi
    return 1
}

if port_has_listener; then
    fail_sink "port $port is occupied but health did not answer; refusing to reuse a foreign process"
fi

# --- 5. rewrite SINK_URL to the advertise host, start the tracked sink, wait for /health ---
# The child must never depend on the configured (dead or peer) URL: after the
# sink is up on 0.0.0.0:<port>, SINK_URL points at
# http://<advertise-host>:<port> and the health probes below target the same
# URL. advertise_host defaults to loopback; when the wrapped client runs inside
# a remote container (bunker matrix), CI sets it to a runner address the
# container can reach (127.0.0.1 inside the container is the container itself).
script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
tracked_sink="$script_dir/../deploy/crier-ci-sink.py"
[ -r "$tracked_sink" ] || fail_sink "tracked sink source missing at $tracked_sink"

if is_local_host "$host"; then
    echo "with-ci-echo-sink: substituting runner-local sink URL http://${advertise_host}:$port for the wrapped command" >&2
fi
SINK_URL="http://${advertise_host}:$port"
export SINK_URL
health_url="${SINK_URL%/}/health"

# --- 5b. rewrite --sink ARGUMENTS, not just the environment (INT-CI-052 R2) ---
# The workflow caller expands "$SINK_URL" before the wrapper starts, so the
# export above never reaches scripts/bunker-matrix.sh (it reads --sink from
# argv). Rebuild the argument list with every --sink value replaced by the
# loopback URL; every other argument passes through byte-for-byte.
args=("$@")
argv=()
n=${#args[@]}
i=0
while [ "$i" -lt "$n" ]; do
    a="${args[$i]}"
    case "$a" in
        --sink)
            if [ "$((i + 1))" -lt "$n" ]; then
                argv+=("--sink" "$SINK_URL")
                i=$((i + 2))
            else
                argv+=("--sink")
                i=$((i + 1))
            fi
            ;;
        --sink=*)
            argv+=("--sink=$SINK_URL")
            i=$((i + 1))
            ;;
        *)
            argv+=("$a")
            i=$((i + 1))
            ;;
    esac
done

SINK_LOG="${TMPDIR:-/tmp}/with-ci-echo-sink.$$.log"
# CRIER_CI_SINK_PDEATHSIG=1 is exported to the SINK ONLY (prefix assignment on
# a single command, never the shell environment): it asks deploy/crier-ci-sink.py
# to prctl(PR_SET_PDEATHSIG, SIGTERM) so a SIGKILL'd wrapper cannot orphan it.
CRIER_CI_SINK_PDEATHSIG=1 python3 "$tracked_sink" "$port" >"$SINK_LOG" 2>&1 &
sink_pid=$!

healthy=""
for _ in $(seq 1 20); do
    if curl -sf --max-time 1 "$health_url" >/dev/null 2>&1; then
        healthy=1
        break
    fi
    kill -0 "$sink_pid" 2>/dev/null || break
    sleep 0.5
done

if [ -z "$healthy" ]; then
    tail -n 20 "$SINK_LOG" >&2 2>/dev/null
    fail_sink "local sink (pid $sink_pid) on 0.0.0.0:$port did not answer $health_url within 10s"
fi
echo "with-ci-echo-sink: started sink pid $sink_pid on 0.0.0.0:$port (log: $SINK_LOG)" >&2

# --- 6. run the wrapped command as a background child ---
# Foreground execution made bash defer the INT/TERM traps until the child
# returned, so a signaled wrapper leaked the sink. With the child in the
# background, `wait` is interrupted by the signal and the traps fire
# immediately; a normal completion keeps the child's exit status.
"${argv[@]}" &
child_pid=$!
wait "$child_pid"
status=$?
exit "$status"
