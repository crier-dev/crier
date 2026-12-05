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
#      http://127.0.0.1:<port> for the child, so it never depends on a
#      peer/tailscale address. Afterwards always kill that one child.
#   4. Genuine refusals fail closed with a "sink unavailable: ..." reason:
#      https URLs (fallback is local-http only), an occupied port whose
#      /health does not answer (a foreign process we refuse to touch), and
#      a sink that fails to start or answer /health.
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
    echo "with-ci-echo-sink: $host:$port is not runner-local — substituting a runner-local sink on 127.0.0.1:$port" >&2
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

# --- 5. rewrite SINK_URL to loopback, start the tracked sink, wait for /health ---
# The child must never depend on the configured (dead or peer) URL: after the
# sink is up on 0.0.0.0:<port>, SINK_URL points at 127.0.0.1:<port> and the
# health probes below target the same loopback URL.
script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
tracked_sink="$script_dir/../deploy/crier-ci-sink.py"
[ -r "$tracked_sink" ] || fail_sink "tracked sink source missing at $tracked_sink"

if is_local_host "$host"; then
    echo "with-ci-echo-sink: substituting runner-local sink URL http://127.0.0.1:$port for the wrapped command" >&2
fi
SINK_URL="http://127.0.0.1:$port"
export SINK_URL
health_url="${SINK_URL%/}/health"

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
