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
#   3. Otherwise, only when the host in SINK_URL is local to this runner
#      (localhost, 127.0.0.1, ::1, or an address on a local interface) start
#      the tracked deploy/crier-ci-sink.py on 0.0.0.0:<port> for the duration
#      of the wrapped command, then always kill that one child.
#   4. Anything else fails closed with a "sink unavailable: ..." reason:
#      https URLs (fallback is local-http only), an occupied port whose /health
#      does not answer (a foreign process we refuse to touch), and a
#      non-local unreachable host (owner-hosted sink down).
#
# Usage:
#   SINK_URL=http://localhost:19012 scripts/with-ci-echo-sink.sh -- <cmd> [args...]
#   SINK_URL=http://localhost:19012 scripts/with-ci-echo-sink.sh <cmd> [args...]
#
# The wrapped command's exit status is preserved; the locally started sink
# (if any) is cleaned up on EXIT/INT/TERM. Requires only bash, curl, python3
# and coreutils; no network beyond the health probe and the wrapped command.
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

if [ "${1:-}" = "--" ]; then
    shift
fi
[ "$#" -gt 0 ] || { usage; exit 2; }

# --- trap wiring: always clean up the local sink, preserve the exit status ---
sink_pid=""
SINK_LOG=""
cleanup() {
    rc=$?
    if [ -n "$sink_pid" ]; then
        kill "$sink_pid" 2>/dev/null
        wait "$sink_pid" 2>/dev/null
    fi
    exit "$rc"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

# --- 1. reuse a live sink; own nothing, kill nothing ---
health_url="${SINK_URL%/}/health"
if curl -sf --max-time 3 "$health_url" >/dev/null 2>&1; then
    echo "with-ci-echo-sink: sink alive at $health_url — reusing it" >&2
    "$@"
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

# --- 3. local-host admission ---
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

if ! is_local_host "$host"; then
    fail_sink "owner-hosted $host:$port unreachable; start that sink or point SINK_URL at the runner"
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

# --- 5. start the tracked sink and wait for /health (up to ~10s) ---
script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
tracked_sink="$script_dir/../deploy/crier-ci-sink.py"
[ -r "$tracked_sink" ] || fail_sink "tracked sink source missing at $tracked_sink"

SINK_LOG="${TMPDIR:-/tmp}/with-ci-echo-sink.$$.log"
python3 "$tracked_sink" "$port" >"$SINK_LOG" 2>&1 &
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

# --- 6. run the wrapped command; the EXIT trap cleans up the sink ---
"$@"
status=$?
exit "$status"
