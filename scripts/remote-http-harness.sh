#!/usr/bin/env bash
#
# scripts/remote-http-harness.sh — separate-home / separate-process remote HTTP
# verification harness for the Crier ↔ Hermes kanban contract.
#
# Spec: specs/CRIER-HERMES-REMOTE-HTTP-VERIFICATION.md (cell registry, verdict
# vocabulary, prerequisites, unsupported cases). The contract this harness
# produces evidence for is specs/CRIER-HERMES-REMOTE-HTTP-V2.md (branch
# wt/t_0c0ce616), section "Required real-network evidence before approval".
#
# WHAT IT DOES
# ------------
# Boots Crier and (by default) a stock Hermes gateway as TWO isolated OS
# processes, each with its OWN home directory (fresh throwaway homes, never
# ~/.hermes, never the live board), bound on scratch ports, and drives every
# verdict over plain HTTP from this script (no SQLite reads, no shared files,
# no Hermes CLI calls, no live deployment). Cells cover: destination
# authentication (denied + accepted), create + exact readback, assignment
# readback, scheduling capability census, duplicate requests (sequential
# replay, changed intent, concurrent race), archive/delete retention, tenant
# isolation, ambiguous outcome (SIGKILL window) + HTTP-only reconciliation,
# clean restart persistence, harness guard liveness, Crier-side auth/denied/
# durable-roundtrip cells, and the gated E2E adapter cells.
#
# MODES
# -----
#   default            boot both processes locally (same-host network
#                      transport via a non-loopback bind when available)
#   --hermes-url U --hermes-token T
#                      connect to an EXTERNAL already-running gateway instead
#                      of booting one — the true two-machine acceptance path;
#                      restart/ambiguity cells that need process control SKIP.
#   --profile stock    (default) cells assert the contract's REQUIRED behavior
#                      but stock-shaped answers are recorded as named GAPs
#                      (confirmed absent guarantees), never as PASS.
#   --profile v2       for a future destination implementing
#                      crier-kanban-http/2: stock-shaped answers FAIL.
#   --bind HOST        bind host for the local gateway (default: first global
#                      IPv4 address; loopback only with --allow-loopback).
#   --allow-loopback   permit a 127.0.0.1 bind (sign-in gate OFF — loopback
#                      cells are then marked gate-off in the output).
#   --phase all|crier|destination|e2e   run a subset (default all).
#   --keep             keep the throwaway homes + evidence for inspection
#                      (processes are still killed; secrets still deleted).
#
# ISOLATION CONTRACT (measured prior art: t_6fce1cda)
# ---------------------------------------------------
#   * HERMES_HOME must live OUTSIDE ~/.hermes (a second gateway under ~/.hermes
#     is refused by Hermes' runtime-ownership reserve) — asserted, abort
#     otherwise. Fresh mktemp home per run; config.yaml contains only
#     webapp:{enabled:true}; the listener bind is per-run via --listen.
#   * Both processes launch under env -i with an explicit allowlist, because
#     worker shells leak HERMES_KANBAN_* / HERMES_DELEGATED_CHILD_CONTEXT which
#     otherwise make the gateway read the live board and refuse mutations.
#   * Machine credential: HERMES_DASHBOARD_SESSION_TOKEN (session-token
#     provider) sent as Authorization: Bearer — generated fresh per run,
#     never printed, deleted with the work dir.
#   * Cleanup: EXIT trap kills both pids (TERM, bounded wait, KILL), asserts
#     both ports are FREED, and removes the work dir (--keep preserves homes
#     but the secrets file is always removed).
#
# EXIT CODES: 0 = no FAIL/ERROR (GAP/SKIP are recorded, not fatal);
#             1 = at least one cell FAILED or a harness ERROR occurred;
#             2 = misuse or missing hard dependency.
#
# PREREQUISITES: bash 4+, curl, jq, openssl, ss (iproute2), go (to build
# crier); the `hermes` CLI on PATH for the destination phase (stock install —
# the harness forks no Hermes source). PostgreSQL is NOT required (Crier runs
# its registry/sessions on per-home sqlite files; this is test-harness
# storage, not the production transport — verdicts never read it).

set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
. "$REPO_ROOT/scripts/lib/port-guard.sh"

# ── arguments ─────────────────────────────────────────────────────────────────
PHASE="all"
PROFILE="stock"
BIND_HOST=""
ALLOW_LOOPBACK=0
KEEP=0
EXTERNAL_HERMES_URL=""
EXTERNAL_HERMES_TOKEN=""

while [ $# -gt 0 ]; do
  case "$1" in
    --phase) PHASE="${2:?--phase needs a value}"; shift 2 ;;
    --profile) PROFILE="${2:?--profile needs a value}"; shift 2 ;;
    --bind) BIND_HOST="${2:?--bind needs a value}"; shift 2 ;;
    --allow-loopback) ALLOW_LOOPBACK=1; shift ;;
    --keep) KEEP=1; shift ;;
    --hermes-url) EXTERNAL_HERMES_URL="${2:?--hermes-url needs a value}"; shift 2 ;;
    --hermes-token) EXTERNAL_HERMES_TOKEN="${2:?--hermes-token needs a value}"; shift 2 ;;
    -h|--help) sed -n '2,60p' "$0" | grep -E '^#|^$' | sed 's/^# \{0,1\}//'; exit 0 ;;
    *) echo "ERROR: unknown argument '$1' (see --help)" >&2; exit 2 ;;
  esac
done

case "$PHASE" in all|crier|destination|e2e) ;; *)
  echo "ERROR: --phase must be all|crier|destination|e2e (got '$PHASE')" >&2; exit 2 ;;
esac
case "$PROFILE" in stock|v2) ;; *)
  echo "ERROR: --profile must be stock|v2 (got '$PROFILE')" >&2; exit 2 ;;
esac

# ── hard dependencies ─────────────────────────────────────────────────────────
for tool in curl jq openssl; do
  command -v "$tool" >/dev/null 2>&1 || {
    echo "ERROR: remote-http-harness needs '$tool' on PATH" >&2; exit 2
  }
done

CURL_TIMEOUT="${HARNESS_CURL_TIMEOUT:-15}"
WORK="$(mktemp -d "${TMPDIR:-/tmp}/crier-remote-http.XXXXXX")"
EVID="$WORK/evidence.log"
SECRETS="$WORK/secrets.env"
umask 077
: >"$EVID"
mkdir -p "$WORK/crier-home" "$WORK/hermes-home"

CRIER_PID="" HERMES_PID=""
CRIER_PORT="" HERMES_PORT=""
CRIER_URL="" HERMES_URL=""
CRIER_TOKEN="" D_TOKEN=""
BOARD="crier-remote-http-harness"
RUN_ID="$(date -u +%Y%m%dT%H%M%SZ)"
CREATED_IDS=""   # every card id the harness created on the destination

PASS_C=0 GAP_C=0 SKIP_C=0 FAIL_C=0

say()  { printf '%s\n' "$*"; }
note() { printf '%s\n' "$*" >>"$EVID"; }

# cell <id> <verdict> <detail...> — verdict: PASS|GAP|SKIP|FAIL|ERROR
cell() {
  local id="$1" verdict="$2"; shift 2
  local detail="$*"
  case "$verdict" in
    PASS) PASS_C=$((PASS_C + 1)) ;;
    GAP)  GAP_C=$((GAP_C + 1)) ;;
    SKIP) SKIP_C=$((SKIP_C + 1)) ;;
    FAIL|ERROR) FAIL_C=$((FAIL_C + 1)) ;;
    *) echo "ERROR: internal: bad verdict '$verdict'" >&2; exit 2 ;;
  esac
  say "CELL $id $verdict ${detail}"
  note "CELL $id $verdict ${detail}"
}

# ── cleanup: the process-lifecycle contract (CR-GAP-069 shape) ────────────────
# The EXIT trap names cleanup() and this function MUST be the reaper: it kills
# the spawn pids ($CRIER_PID / $HERMES_PID) with TERM, a bounded wait, then
# KILL, asserts neither port stayed held, deletes the secrets file, and removes
# the work dir (--keep preserves homes for inspection). NOTE: no blank or
# comment-only lines inside the function body — scripts/check-demo-cleanup.sh
# emits one TRAPBODY record per body line and an empty record crashes its
# analyzer (kept this way so the gate stays green on this script).
cleanup() {
  local rc=$?
  if [ -n "$CRIER_PID" ] && kill -0 "$CRIER_PID" 2>/dev/null; then
    kill "$CRIER_PID" 2>/dev/null || true
    local i=0
    while [ "$i" -lt 20 ] && kill -0 "$CRIER_PID" 2>/dev/null; do
      sleep 0.25; i=$((i + 1))
    done
    kill -9 "$CRIER_PID" 2>/dev/null || true
  fi
  if [ -n "$HERMES_PID" ] && kill -0 "$HERMES_PID" 2>/dev/null; then
    kill "$HERMES_PID" 2>/dev/null || true
    local j=0
    while [ "$j" -lt 30 ] && kill -0 "$HERMES_PID" 2>/dev/null; do
      sleep 0.25; j=$((j + 1))
    done
    kill -9 "$HERMES_PID" 2>/dev/null || true
  fi
  if [ -n "$CRIER_PORT" ]; then
    local h1
    h1="$(port_holder_pid "$CRIER_PORT" 2>/dev/null || true)"
    if [ -n "$h1" ]; then
      note "CLEANUP-LEAK crier port :$CRIER_PORT still held by pid $h1 after kill"
      say "WARN: crier port :$CRIER_PORT still held by pid $h1 — audit: ss -tlnp | grep :$CRIER_PORT"
    fi
  fi
  if [ -n "$HERMES_PORT" ]; then
    local h2
    h2="$(port_holder_pid "$HERMES_PORT" 2>/dev/null || true)"
    if [ -n "$h2" ]; then
      note "CLEANUP-LEAK hermes port :$HERMES_PORT still held by pid $h2 after kill"
      say "WARN: hermes port :$HERMES_PORT still held by pid $h2 — audit: ss -tlnp | grep :$HERMES_PORT"
    fi
  fi
  rm -f "$SECRETS"
  if [ "$KEEP" = "1" ]; then
    say "homes + evidence kept under $WORK (secrets deleted; remove manually when done)"
  else
    rm -rf "$WORK"
  fi
  return "$rc"
}
trap cleanup EXIT

# ── HTTP helpers (every verdict rides these; tokens never logged) ─────────────
mask() { # mask <token> on stdin text — TOTAL: empty token passes input through
  local t="$1"
  if [ -n "$t" ]; then
    sed -e "s|${t}|***TOKEN***|g"
  else
    cat
  fi
}

# http <outfile> <curl-args...> — bounded request; prints the HTTP code
# (000 = transport failure: refused, timeout, reset). Body in <outfile>.
http() {
  local out="$1"; shift
  local code=""
  code="$(curl -sS -m "$CURL_TIMEOUT" -o "$out" -w '%{http_code}' "$@" 2>"$WORK/curl.err")" || code="000"
  printf '%s' "$code"
}

# req <id> <description> <curl-args...> — one logged probe; echoes "<code> <bodyhead>"
req() {
  local id="$1" desc="$2"; shift 2
  local body="$WORK/body.$id" code=""
  code="$(http "$body" "$@")" || code="000"
  local head_txt
  head_txt="$(head -c 240 "$body" 2>/dev/null | tr '\n' ' ' | mask "$CRIER_TOKEN" | mask "$D_TOKEN")"
  local masked_args
  masked_args="$(printf '%s\n' "$*" | mask "$CRIER_TOKEN" | mask "$D_TOKEN")"
  note "REQ $id [$desc] $masked_args -> $code ${head_txt}"
  printf '%s %s' "$code" "$head_txt"
}

auth_hdr() { printf 'Authorization: Bearer %s' "$1"; }

# dst_census <key> — count DISTINCT live task ids carrying idempotency_key
# <key> on the harness board, over HTTP only (GET /board). Prints the count.
dst_census() {
  local key="$1" body="$WORK/census.$$" n=""
  local code
  code="$(http "$body" -H "Authorization: Bearer $D_TOKEN" \
    "$HERMES_URL/api/plugins/kanban/board?board=$BOARD")" || code="000"
  if [ "$code" != "200" ]; then
    note "CENSUS $key -> board read failed (code $code)"
    rm -f "$body"
    printf 'census-error'
    return 0
  fi
  n="$(jq -r --arg k "$key" '[.columns[].tasks[] | select(.idempotency_key == $k) | .id] | unique | length' "$body" 2>/dev/null || echo parse-error)"
  rm -f "$body"
  printf '%s' "${n:-parse-error}"
}

# dst_find <key> — print the single matching live task id, or "" (none),
# "MULTIPLE:<n>" (duplicates), or "census-error".
dst_find() {
  local key="$1" body="$WORK/find.$$" n="" ids=""
  local code
  code="$(http "$body" -H "Authorization: Bearer $D_TOKEN" \
    "$HERMES_URL/api/plugins/kanban/board?board=$BOARD")" || code="000"
  if [ "$code" != "200" ]; then
    rm -f "$body"; printf 'census-error'; return 0
  fi
  n="$(jq -r --arg k "$key" '[.columns[].tasks[] | select(.idempotency_key == $k) | .id] | unique | length' "$body" 2>/dev/null || echo parse-error)"
  ids="$(jq -r --arg k "$key" '[.columns[].tasks[] | select(.idempotency_key == $k) | .id] | unique | .[0] // ""' "$body" 2>/dev/null || echo parse-error)"
  rm -f "$body"
  case "$n" in
    0) printf '' ;;
    1) printf '%s' "$ids" ;;
    parse-error) printf 'parse-error' ;;
    *) printf 'MULTIPLE:%s:%s' "$n" "$ids" ;;
  esac
}

# field_eq <json-file> <jq-path> <expected> — exact readback comparison
field_eq() { # <file> <path> <expected-raw>
  local got=""
  got="$(jq -r "$2" "$1" 2>/dev/null || echo __parse_error__)"
  [ "$got" = "__parse_error__" ] && return 1
  [ "$got" = "$3" ]
}

# bounded sleep — never an unbounded wait
bsleep() { sleep "$1"; }

# ── Crier side ────────────────────────────────────────────────────────────────
CR_COMMIT="$(git -C "$REPO_ROOT" rev-parse HEAD 2>/dev/null || echo unknown)"

start_crier() {
  command -v go >/dev/null 2>&1 || {
    echo "ERROR: go toolchain required to build crier (bin not found and go missing)" >&2
    exit 2
  }
  say "==> building crier from $REPO_ROOT @ $CR_COMMIT"
  mkdir -p "$WORK/bin"
  go -C "$REPO_ROOT" build -o "$WORK/bin/crier" ./cmd/server || {
    echo "ERROR: crier build failed" >&2; exit 2
  }
  select_scratch_port "" 28710 "crier-harness" 20 "CRIER_HARNESS_PORT"
  CRIER_PORT="$PORT_GUARD_SELECTED"
  CRIER_TOKEN="$(openssl rand -hex 24)"
  note "crier home: $WORK/crier-home (registry+sessions sqlite, own home)"
  env -i \
    HOME="$HOME" PATH="$PATH" TERM=xterm LANG=C.UTF-8 \
    CRIER_PORT="$CRIER_PORT" \
    CR_REGISTRY_BACKEND=sqlite CR_REGISTRY_SQLITE_PATH="$WORK/crier-home/registry.sqlite" \
    CR_SESSION_BACKEND=sqlite CR_SESSION_SQLITE_PATH="$WORK/crier-home/sessions.sqlite" \
    CR_AUTH_TOKEN="$CRIER_TOKEN" \
    CR_REQUIRE_AGENT_SIG=false \
    CR_GUARD_ENABLED=false \
    "$WORK/bin/crier" >"$WORK/crier.log" 2>&1 &
  CRIER_PID=$!
  wait_http_or_die "http://127.0.0.1:$CRIER_PORT/health" "$CRIER_PID" "$WORK/crier.log" "crier"
  assert_port_owned "$CRIER_PORT" "$CRIER_PID" "crier"
  CRIER_URL="http://127.0.0.1:$CRIER_PORT"
  say "==> crier up: $CRIER_URL (pid $CRIER_PORT-pid:$CRIER_PID, own home, bearer auth ON, agent-sig OFF, guard OFF)"
}

stop_crier() {
  [ -n "$CRIER_PID" ] || return 0
  kill "$CRIER_PID" 2>/dev/null || true
  local i=0
  while [ "$i" -lt 20 ] && kill -0 "$CRIER_PID" 2>/dev/null; do
    sleep 0.25; i=$((i + 1))
  done
  kill -9 "$CRIER_PID" 2>/dev/null || true
  wait "$CRIER_PID" 2>/dev/null || true
  CRIER_PID=""
}

start_crier_again() { # restart crier on the SAME home + port (persistence leg)
  env -i \
    HOME="$HOME" PATH="$PATH" TERM=xterm LANG=C.UTF-8 \
    CRIER_PORT="$CRIER_PORT" \
    CR_REGISTRY_BACKEND=sqlite CR_REGISTRY_SQLITE_PATH="$WORK/crier-home/registry.sqlite" \
    CR_SESSION_BACKEND=sqlite CR_SESSION_SQLITE_PATH="$WORK/crier-home/sessions.sqlite" \
    CR_AUTH_TOKEN="$CRIER_TOKEN" \
    CR_REQUIRE_AGENT_SIG=false \
    CR_GUARD_ENABLED=false \
    "$WORK/bin/crier" >"$WORK/crier2.log" 2>&1 &
  CRIER_PID=$!
  wait_http_or_die "http://127.0.0.1:$CRIER_PORT/health" "$CRIER_PID" "$WORK/crier2.log" "crier-restart"
  assert_port_owned "$CRIER_PORT" "$CRIER_PID" "crier-restart"
  CRIER_URL="http://127.0.0.1:$CRIER_PORT"
}

# ── Hermes destination side ───────────────────────────────────────────────────
HERMES_BIN=""
detect_bind_host() {
  if [ -n "$BIND_HOST" ]; then
    printf '%s' "$BIND_HOST"; return 0
  fi
  local cand=""
  cand="$(ip -4 -o addr show scope global 2>/dev/null | awk '{print $4}' | cut -d/ -f1 | head -n 1)"
  printf '%s' "$cand"
}

start_hermes() {
  HERMES_BIN="$(command -v hermes || true)"
  if [ -z "$HERMES_BIN" ]; then
    cell D-boot SKIP "hermes CLI not on PATH — stock destination prerequisite missing; destination cells cannot run locally"
    return 1
  fi
  case "$HERMES_HOME" in
    "$HOME"/.hermes|"$HOME"/.hermes/*)
      echo "ERROR: refusing: HERMES_HOME ($HERMES_HOME) is under ~/.hermes — one-gateway-per-host rule" >&2
      exit 2 ;;
  esac
  select_scratch_port "" 28810 "hermes-harness" 20 "HERMES_HARNESS_PORT"
  HERMES_PORT="$PORT_GUARD_SELECTED"
  local bind
  bind="$(detect_bind_host)"
  if [ -z "$bind" ]; then
    if [ "$ALLOW_LOOPBACK" = "1" ]; then
      bind="127.0.0.1"
      note "BIND loopback requested/only-option: sign-in gate will be OFF (gate-sensitive cells mark themselves)"
    else
      cell D-boot SKIP "no non-loopback bind host available (and --allow-loopback not set) — real-network transport prerequisite missing"
      return 1
    fi
  fi
  BIND_USED="$bind"
  printf 'webapp:\n  enabled: true\n' >"$HERMES_HOME/config.yaml"
  D_TOKEN="$(openssl rand -hex 24)"
  note "hermes home: $HERMES_HOME (fresh, outside ~/.hermes) bind $bind:$HERMES_PORT (gate ON for non-loopback)"
  say "==> booting isolated stock gateway: $bind:$HERMES_PORT (home $HERMES_HOME, env -i scrubbed)"
  env -i \
    HOME="$HOME" PATH="$PATH" TERM=xterm LANG=C.UTF-8 \
    HERMES_HOME="$HERMES_HOME" \
    HERMES_DASHBOARD_SESSION_TOKEN="$D_TOKEN" \
    "$HERMES_BIN" gateway run --listen "$bind:$HERMES_PORT" \
    >"$WORK/hermes.log" 2>&1 &
  HERMES_PID=$!
  # Bounded boot poll (gateway is a python service; budget ~90s), then prove
  # the pid we started is the pid holding the port.
  local i=0 code=""
  while [ "$i" -lt 90 ]; do
    if ! kill -0 "$HERMES_PID" 2>/dev/null; then
      say "ERROR: gateway (pid $HERMES_PID) died during boot; log tail:" >&2
      tail -n 20 "$WORK/hermes.log" >&2 || true
      return 1
    fi
    code="$(http /dev/null "http://$bind:$HERMES_PORT/api/health")" || code="000"
    if [ "$code" = "200" ]; then break; fi
    sleep 1; i=$((i + 1))
  done
  if [ "$code" != "200" ]; then
    say "ERROR: gateway never answered /api/health (last code $code); log tail:" >&2
    tail -n 20 "$WORK/hermes.log" >&2 || true
    return 1
  fi
  assert_port_owned "$HERMES_PORT" "$HERMES_PID" "hermes-gateway"
  HERMES_URL="http://$bind:$HERMES_PORT"
  say "==> gateway up: $HERMES_URL (pid $HERMES_PID)"
}

stop_hermes() {
  [ -n "$HERMES_PID" ] || return 0
  kill "$HERMES_PID" 2>/dev/null || true
  local i=0
  while [ "$i" -lt 30 ] && kill -0 "$HERMES_PID" 2>/dev/null; do
    sleep 0.25; i=$((i + 1))
  done
  kill -9 "$HERMES_PID" 2>/dev/null || true
  wait "$HERMES_PID" 2>/dev/null || true
  HERMES_PID=""
}

start_hermes_again() {
  local bind="$BIND_USED"
  env -i \
    HOME="$HOME" PATH="$PATH" TERM=xterm LANG=C.UTF-8 \
    HERMES_HOME="$HERMES_HOME" \
    HERMES_DASHBOARD_SESSION_TOKEN="$D_TOKEN" \
    "$HERMES_BIN" gateway run --listen "$bind:$HERMES_PORT" \
    >"$WORK/hermes2.log" 2>&1 &
  HERMES_PID=$!
  local i=0 code=""
  while [ "$i" -lt 90 ]; do
    if ! kill -0 "$HERMES_PID" 2>/dev/null; then
      note "GATEWAY-RESTART-DIED pid $HERMES_PID; tail: $(tail -n 5 "$WORK/hermes2.log" 2>/dev/null | tr '\n' ' ')"
      return 1
    fi
    code="$(http /dev/null "http://$bind:$HERMES_PORT/api/health")" || code="000"
    if [ "$code" = "200" ]; then break; fi
    sleep 1; i=$((i + 1))
  done
  [ "$code" = "200" ] || { note "GATEWAY-RESTART-TIMEOUT last code $code"; return 1; }
  assert_port_owned "$HERMES_PORT" "$HERMES_PID" "hermes-gateway-restart"
  return 0
}

# ══════════════════════════════════════════════════════════════════════════════
# Destination cells
# ══════════════════════════════════════════════════════════════════════════════
run_destination_cells() {
  say ""
  say "── destination cells (profile=$PROFILE, destination=$HERMES_URL, board=$BOARD) ──"
  note "== destination phase profile=$PROFILE destination=$HERMES_URL board=$BOARD"

  # D0 — identity + public surface + route census (never assume; measure)
  local r
  r="$(req D0a "GET /api/health public" "$HERMES_URL/api/health")"
  case "$r" in 200*) cell D0a PASS "public health answered 200" ;;
    *) cell D0a FAIL "public /api/health answered '$r' — destination unusable"; return 0 ;; esac
  r="$(req D0b "GET /openapi.json route census" -H "Authorization: Bearer $D_TOKEN" "$HERMES_URL/openapi.json")"
  local ver=""
  ver="$(jq -r '.displayVersion // .version // "unknown"' "$WORK/body.D0a" 2>/dev/null || echo unknown)"
  local commit
  commit="$(jq -r '.commit // "unknown"' "$WORK/body.D0a" 2>/dev/null || echo unknown)"
  note "D0-VERSION $ver commit=$commit auth_required=$(jq -r '.auth_required // "?"' "$WORK/body.D0a" 2>/dev/null || echo '?')"
  case "$r" in
    200*)
      local mentions
      mentions="$(jq -r '[.paths | keys[] | select(startswith("/api/plugins/kanban/"))] | length' "$WORK/body.D0b" 2>/dev/null || echo 0)"
      cell D0b PASS "openapi served; version=$ver; kanban-plugin paths mounted=$mentions"
      note "OPENAPI-VERSION $ver KANBAN-PATHS $mentions"
      ;;
    302*|401*)
      cell D0b PASS "openapi gated on this bind ($r) — sign-in gate ON; version pinned from public /api/health: $ver @ $commit"
      ;;
    *) cell D0b FAIL "openapi.json answered '$r' — cannot census routes" ;;
  esac

  # Board discovery over HTTP (a fresh home has no harness board; stock has no
  # board-create route — measured). The harness always names the board
  # explicitly, so it must LEARN the existing slug first.
  r="$(req D-board "GET /boards (discover existing slug)" -H "Authorization: Bearer $D_TOKEN" "$HERMES_URL/api/plugins/kanban/boards")"
  if [ "${r%% *}" = "200" ]; then
    BOARD="$(jq -r '(.boards[]? | .slug? // .name? // empty) // (.[]? | .slug? // .name? // empty) // empty' "$WORK/body.D-board" 2>/dev/null | head -n 1)"
    if [ -z "$BOARD" ]; then
      note "D-BOARD-RAW $(head -c 400 "$WORK/body.D-board" 2>/dev/null)"
      cell D-board SKIP "boards route answered 200 but no slug could be parsed (raw shape in evidence) — destination cells need an explicit existing board"
      return 0
    fi
    cell D-board PASS "board discovered over HTTP: $BOARD (harness always names the board explicitly)"
  else
    cell D-board SKIP "boards enumeration answered '$r' — cannot discover an existing board over HTTP on this build"
    return 0
  fi

  # D0c — explicit board binding: an unknown board must be refused, never
  # silently created or defaulted.
  r="$(req D0c "create against UNKNOWN board" -X POST -H "Authorization: Bearer $D_TOKEN" -H 'Content-Type: application/json' \
    -d '{"title":"must not exist","idempotency_key":"h-unknown-board-1"}' \
    "$HERMES_URL/api/plugins/kanban/tasks?board=harness-does-not-exist")"
  case "$r" in
    404*|400*) cell D0c PASS "unknown board refused ($r) — explicit board binding enforced" ;;
    200*|201*) cell D0c FAIL "create against an unknown board was ACCEPTED — silent board creation/default" ;;
    *) cell D0c FAIL "unknown-board probe answered '$r'" ;;
  esac

  # D1 — machine authentication: denied, then accepted (both credential spellings)
  r="$(req D1a "board read, no credential" "$HERMES_URL/api/plugins/kanban/board?board=$BOARD")"
  case "$r" in 401*|403*) cell D1a PASS "no credential refused ($r)" ;;
    *) cell D1a FAIL "unauthenticated board read answered '$r' — denial broken" ;; esac
  r="$(req D1b "board read, wrong bearer" -H "Authorization: Bearer $(openssl rand -hex 24)" "$HERMES_URL/api/plugins/kanban/board?board=$BOARD")"
  case "$r" in 401*|403*) cell D1b PASS "wrong bearer refused" ;;
    *) cell D1b FAIL "wrong bearer answered '$r' — denial broken" ;; esac
  r="$(req D1c "board read, machine bearer (Authorization)" -H "Authorization: Bearer $D_TOKEN" "$HERMES_URL/api/plugins/kanban/board?board=$BOARD")"
  case "$r" in 200*) cell D1c PASS "machine bearer accepted" ;;
    *) cell D1c FAIL "machine bearer answered '$r'" ;; esac
  r="$(req D1d "board read, machine token via X-Hermes-Session-Token" -H "X-Hermes-Session-Token: $D_TOKEN" "$HERMES_URL/api/plugins/kanban/board?board=$BOARD")"
  case "$r" in 200*) cell D1d PASS "alternate machine header accepted" ;;
    *) cell D1d GAP "alternate machine header answered '$r' (stock: both spellings accepted; v2 contract pins Bearer)" ;;
  esac

  # D2 — create + EXACT readback
  local key2="h-$(date +%s)-d2" rid=""
  r="$(req D2a "create with full intent" -X POST -H "Authorization: Bearer $D_TOKEN" -H 'Content-Type: application/json' \
    -d "{\"title\":\"harness D2 intent card\",\"body\":\"create+readback matrix\",\"assignee\":\"harness-worker\",\"tenant\":\"tenant-a\",\"priority\":3,\"goal_mode\":true,\"goal_max_turns\":25,\"idempotency_key\":\"$key2\"}" \
    "$HERMES_URL/api/plugins/kanban/tasks?board=$BOARD")"
  case "$r" in
    200*|201*)
      rid="$(jq -r '.task.id // empty' "$WORK/body.D2a" 2>/dev/null)"
      if [ -n "$rid" ]; then CREATED_IDS="$CREATED_IDS $rid"; fi
      cell D2a PASS "create accepted (task $rid)"
      ;;
    *) cell D2a FAIL "create answered '$r'"; return 0 ;;
  esac
  r="$(req D2b "readback GET /tasks/{id}" -H "Authorization: Bearer $D_TOKEN" "$HERMES_URL/api/plugins/kanban/tasks/$rid?board=$BOARD")"
  if [ "${r%% *}" = "200" ]; then
    local ok=1 bad=""
    field_eq "$WORK/body.D2b" '.task.title' "harness D2 intent card" || { ok=0; bad="$bad title"; }
    field_eq "$WORK/body.D2b" '.task.body' "create+readback matrix" || { ok=0; bad="$bad body"; }
    field_eq "$WORK/body.D2b" '.task.assignee' "harness-worker" || { ok=0; bad="$bad assignee"; }
    field_eq "$WORK/body.D2b" '.task.tenant' "tenant-a" || { ok=0; bad="$bad tenant"; }
    field_eq "$WORK/body.D2b" '.task.priority' "3" || { ok=0; bad="$bad priority"; }
    field_eq "$WORK/body.D2b" '.task.goal_mode' "true" || { ok=0; bad="$bad goal_mode"; }
    field_eq "$WORK/body.D2b" '.task.goal_max_turns' "25" || { ok=0; bad="$bad goal_max_turns"; }
    field_eq "$WORK/body.D2b" '.task.idempotency_key' "$key2" || { ok=0; bad="$bad idempotency_key"; }
    field_eq "$WORK/body.D2b" '.task.completion_contract' "local-only" || { ok=0; bad="$bad completion_contract(default)"; }
    if [ "$ok" = "1" ]; then
      cell D2b PASS "readback preserved title/body/assignee/tenant/priority/goal fields/key; completion_contract forced server-default local-only"
    else
      cell D2b FAIL "readback mismatched:$bad"
    fi
    local cb
    cb="$(jq -r '.task.created_by // "?"' "$WORK/body.D2b" 2>/dev/null || echo ?)"
    note "D2-CREATED_BY $cb (stock hardcodes dashboard — caller identity absent)"
    if [ "$PROFILE" = "v2" ]; then
      if [ "$cb" = "dashboard" ]; then
        cell D2c FAIL "created_by is not the authenticated machine identity (got $cb)"
      else
        cell D2c PASS "created_by carries caller identity ($cb)"
      fi
    else
      cell D2c GAP "created_by='$cb' — HTTP creates carry no caller identity (stock)"
    fi
  else
    cell D2b FAIL "readback answered '$r'"
  fi

  # D3 — assignment + status verbs (scheduling census)
  local rid3="$rid"
  r="$(req D3a "PATCH assignee" -X PATCH -H "Authorization: Bearer $D_TOKEN" -H 'Content-Type: application/json' \
    -d '{"assignee":"harness-reassigned"}' "$HERMES_URL/api/plugins/kanban/tasks/$rid3?board=$BOARD")"
  r="$(req D3b "readback after PATCH" -H "Authorization: Bearer $D_TOKEN" "$HERMES_URL/api/plugins/kanban/tasks/$rid3?board=$BOARD")"
  if field_eq "$WORK/body.D3b" '.task.assignee' "harness-reassigned"; then
    cell D3b PASS "assignment persisted and read back over HTTP"
  else
    cell D3b FAIL "assignee readback: $(head -c 120 "$WORK/body.D3b" 2>/dev/null)"
  fi
  r="$(req D3c "PATCH status=running (dispatcher-only verb)" -X PATCH -H "Authorization: Bearer $D_TOKEN" -H 'Content-Type: application/json' \
    -d '{"status":"running"}' "$HERMES_URL/api/plugins/kanban/tasks/$rid3?board=$BOARD")"
  case "$r" in 400*) cell D3c PASS "status=running refused over HTTP ($r) — claim/dispatch path only" ;;
    200*) cell D3c FAIL "status=running accepted over plain PATCH — dispatcher fence absent" ;;
    *) cell D3c FAIL "status=running probe answered '$r' (expected 400)" ;; esac
  r="$(req D3d "PATCH status=scheduled" -X PATCH -H "Authorization: Bearer $D_TOKEN" -H 'Content-Type: application/json' \
    -d '{"status":"scheduled"}' "$HERMES_URL/api/plugins/kanban/tasks/$rid3?board=$BOARD")"
  r="$(req D3e "readback scheduled card" -H "Authorization: Bearer $D_TOKEN" "$HERMES_URL/api/plugins/kanban/tasks/$rid3?board=$BOARD")"
  if field_eq "$WORK/body.D3e" '.task.status' "scheduled" && field_eq "$WORK/body.D3e" '.task.scheduled_until' "null"; then
    cell D3e GAP "'scheduled' is a bare status verb with no not_before/scheduled_until semantics — timed scheduling unsupported (stock; v2 requires SCHEDULE_UNSUPPORTED refusal or atomic not_before)"
  else
    cell D3e FAIL "scheduled-verb readback unexpected: $(jq -c '{status:.task.status, scheduled_until:.task.scheduled_until}' "$WORK/body.D3e" 2>/dev/null)"
  fi

  # D4 — unknown-field silent drop (intent fields the contract needs)
  local key4="h-$(date +%s)-d4"
  r="$(req D4a "create carrying contract fields stock does not know" -X POST -H "Authorization: Bearer $D_TOKEN" -H 'Content-Type: application/json' \
    -d "{\"title\":\"harness D4 unknown-fields\",\"completion_contract\":\"contract-rev-B\",\"not_before\":\"2027-01-01T00:00:00Z\",\"intent_sha256\":\"deadbeef\",\"idempotency_key\":\"$key4\"}" \
    "$HERMES_URL/api/plugins/kanban/tasks?board=$BOARD")"
  local rid4=""
  rid4="$(jq -r '.task.id // empty' "$WORK/body.D4a" 2>/dev/null)"
  if [ -n "$rid4" ]; then CREATED_IDS="$CREATED_IDS $rid4"; fi
  r="$(req D4b "readback unknown-fields card" -H "Authorization: Bearer $D_TOKEN" "$HERMES_URL/api/plugins/kanban/tasks/$rid4?board=$BOARD")"
  if [ "${r%% *}" = "200" ]; then
    local kept=0
    jq -e '.task.completion_contract == "contract-rev-B" or .task.not_before != null or .task.intent_sha256 != null' \
      "$WORK/body.D4b" >/dev/null 2>&1 && kept=1
    if [ "$kept" = "0" ]; then
      cell D4 GAP "unknown create fields silently dropped (completion_contract/not_before/intent digest unsettable over HTTP) — the intent-bound create the contract requires cannot be expressed on stock"
    else
      if [ "$PROFILE" = "v2" ]; then cell D4 PASS "intent fields accepted"; else cell D4 FAIL "stock unexpectedly kept unknown fields"; fi
    fi
  else
    cell D4 SKIP "create/readback for unknown-fields probe answered '$r'"
  fi

  # D5 — sequential replay: dedupe semantics + changed-intent conflict
  local key5="h-$(date +%s)-d5" rid5=""
  req D5a "create key=$key5 v1" -X POST -H "Authorization: Bearer $D_TOKEN" -H 'Content-Type: application/json' \
    -d "{\"title\":\"harness D5 original title\",\"body\":\"original intent\",\"idempotency_key\":\"$key5\"}" \
    "$HERMES_URL/api/plugins/kanban/tasks?board=$BOARD" >/dev/null
  rid5="$(jq -r '.task.id // empty' "$WORK/body.D5a" 2>/dev/null)"
  if [ -n "$rid5" ]; then CREATED_IDS="$CREATED_IDS $rid5"; fi
  r="$(req D5b "replay same key, different title" -X POST -H "Authorization: Bearer $D_TOKEN" -H 'Content-Type: application/json' \
    -d "{\"title\":\"REPLAY-DIFFERENT-INTENT\",\"idempotency_key\":\"$key5\"}" \
    "$HERMES_URL/api/plugins/kanban/tasks?board=$BOARD")"
  local rid5b
  rid5b="$(jq -r '.task.id // empty' "$WORK/body.D5b" 2>/dev/null)"
  if [ "$rid5b" = "$rid5" ] && [ -n "$rid5" ]; then
    r="$(req D5c "readback replayed card" -H "Authorization: Bearer $D_TOKEN" "$HERMES_URL/api/plugins/kanban/tasks/$rid5?board=$BOARD")"
    if field_eq "$WORK/body.D5c" '.task.title' "harness D5 original title"; then
      cell D5a PASS "sequential same-key replay returned the ORIGINAL card (id $rid5), replayed intent ignored"
    else
      cell D5a FAIL "replay collapsed ids but original intent was overwritten"
    fi
    # changed intent must CONFLICT per contract — stock ignores it instead
    if [ "$PROFILE" = "v2" ]; then
      cell D5b FAIL "same key + different intent did not 409 INTENT_CONFLICT (answered '$r', id $rid5b)"
    else
      cell D5b GAP "same key + different intent silently accepted (no 409 INTENT_CONFLICT on stock) — intent-conflict guard absent [negative control]"
    fi
  else
    cell D5a FAIL "sequential replay created a second card (orig $rid5, replay $rid5b)"
  fi

  # D6 — concurrent same-key race (negative control on stock: duplicates expected)
  local key6="h-$(date +%s)-d6" i=0
  i=0
  local race_pids=""
  while [ "$i" -lt 5 ]; do
    curl -sS -m "$CURL_TIMEOUT" -o "$WORK/race.$i" -X POST \
      -H "Authorization: Bearer $D_TOKEN" -H 'Content-Type: application/json' \
      -d "{\"title\":\"harness D6 race $i\",\"idempotency_key\":\"$key6\"}" \
      "$HERMES_URL/api/plugins/kanban/tasks?board=$BOARD" >/dev/null 2>&1 &
    race_pids="$race_pids $!"
    i=$((i + 1))
  done
  # Wait ONLY the racing curls — a bare `wait` would also wait for the
  # gateway background job, which never exits (measured hang, run 3).
  for race_pid in $race_pids; do
    wait "$race_pid" 2>/dev/null || true
  done
  local race_ids
  race_ids="$(jq -r '.task.id // empty' "$WORK"/race.* 2>/dev/null | sort -u | grep -c . || true)"
  local census
  census="$(dst_census "$key6")"
  note "D6-RACE response-distinct-ids=$race_ids board-census=$census"
  if [ "$census" = "census-error" ] || [ "$census" = "parse-error" ]; then
    cell D6 SKIP "board census unavailable after race ($census)"
  elif [ "$census" -gt 1 ]; then
    if [ "$PROFILE" = "v2" ]; then
      cell D6 FAIL "concurrent same-key creates produced $census distinct cards — atomic intent-bound uniqueness violated"
    else
      cell D6 GAP "concurrent same-key POSTs produced $census distinct live cards (5 racing clients) — no atomic uniqueness on stock [negative control]"
    fi
  else
    if [ "$PROFILE" = "v2" ]; then
      cell D6 PASS "concurrent same-key creates serialized to exactly 1 card"
    else
      cell D6 PASS "5 concurrent same-key POSTs collapsed to 1 card (census=$census, response ids=$race_ids)"
    fi
  fi

  # D7 — retention: archive and hard delete end the dedup guarantee
  local key7="h-$(date +%s)-d7" rid7=""
  req D7a "create key=$key7" -X POST -H "Authorization: Bearer $D_TOKEN" -H 'Content-Type: application/json' \
    -d "{\"title\":\"harness D7 retention\",\"idempotency_key\":\"$key7\"}" \
    "$HERMES_URL/api/plugins/kanban/tasks?board=$BOARD" >/dev/null
  rid7="$(jq -r '.task.id // empty' "$WORK/body.D7a" 2>/dev/null)"
  if [ -n "$rid7" ]; then CREATED_IDS="$CREATED_IDS $rid7"; fi
  req D7b "bulk archive the card" -X POST -H "Authorization: Bearer $D_TOKEN" -H 'Content-Type: application/json' \
    -d "{\"ids\":[\"$rid7\"],\"archive\":true}" "$HERMES_URL/api/plugins/kanban/tasks/bulk?board=$BOARD" >/dev/null
  local after_archive
  after_archive="$(dst_census "$key7")"
  req D7c "replay key=$key7 after archive" -X POST -H "Authorization: Bearer $D_TOKEN" -H 'Content-Type: application/json' \
    -d "{\"title\":\"harness D7 replay-after-archive\",\"idempotency_key\":\"$key7\"}" \
    "$HERMES_URL/api/plugins/kanban/tasks?board=$BOARD" >/dev/null
  local rid7b
  rid7b="$(jq -r '.task.id // empty' "$WORK/body.D7c" 2>/dev/null)"
  if [ -n "$rid7" ] && [ -n "$rid7b" ] && [ "$rid7b" != "$rid7" ]; then
    if [ "$PROFILE" = "v2" ]; then
      cell D7a FAIL "key reuse after archive produced a second card ($rid7b vs archived $rid7) — retained lookup violated"
    else
      cell D7a GAP "archived rows are invisible to dedup: same key re-created a NEW card ($rid7b after $rid7 archived, live census=$after_archive) — no retained tombstone lookup on stock [negative control]"
    fi
  else
    cell D7a PASS "key survived archive (replay returned original)" 
  fi
  req D7d "DELETE the archived-original card" -X DELETE -H "Authorization: Bearer $D_TOKEN" \
    "$HERMES_URL/api/plugins/kanban/tasks/$rid7?board=$BOARD" >/dev/null
  r="$(req D7e "readback deleted card" -H "Authorization: Bearer $D_TOKEN" "$HERMES_URL/api/plugins/kanban/tasks/$rid7?board=$BOARD")"
  case "$r" in 404*) cell D7b PASS "DELETE is a hard delete (readback 404 — no soft-delete/restore by id)" ;;
    *) cell D7b FAIL "deleted card readback answered '$r'" ;; esac

  # D8 — tenant isolation census (filter works; authorization does not)
  r="$(req D8a "board read filtered tenant=tenant-b" -H "Authorization: Bearer $D_TOKEN" "$HERMES_URL/api/plugins/kanban/board?board=$BOARD&tenant=tenant-b")"
  local leaked=0
  if jq -e --arg id "$rid" '[.columns[].tasks[] | select(.id == $id)] | length > 0' "$WORK/body.D8a" >/dev/null 2>&1; then
    leaked=1
  fi
  if [ "$leaked" = "0" ]; then
    cell D8a PASS "tenant=tenant-b filter excludes the tenant-a card (filter semantics work)"
  else
    cell D8a FAIL "tenant filter leaked a tenant-a card into tenant-b view"
  fi
  r="$(req D8b "SAME credential reads tenant-a card" -H "Authorization: Bearer $D_TOKEN" "$HERMES_URL/api/plugins/kanban/tasks/$rid?board=$BOARD")"
  if [ "${r%% *}" = "200" ]; then
    if [ "$PROFILE" = "v2" ]; then
      cell D8b FAIL "a credential without tenant-a grant read the tenant-a card (200) — scoped authorization violated"
    else
      cell D8b GAP "same machine credential reads every tenant — tenant is a filter, no per-tenant authorization on stock [negative control]"
    fi
  else
    cell D8b PASS "tenant-a card refused to ungranted credential ($r)"
  fi

  # D9 — ambiguous outcome (SIGKILL window) + HTTP-only reconciliation
  local key9="h-$(date +%s)-d9"
  curl -sS -m "$CURL_TIMEOUT" -o "$WORK/amb.json" -X POST \
    -H "Authorization: Bearer $D_TOKEN" -H 'Content-Type: application/json' \
    -d "{\"title\":\"harness D9 ambiguous\",\"idempotency_key\":\"$key9\"}" \
    "$HERMES_URL/api/plugins/kanban/tasks?board=$BOARD" >/dev/null 2>&1 &
  local amb_pid=$!
  sleep 0.4                       # kill window: after POST dispatch, before/around commit — inherently racy
  note "D9-KILL window closed (gateway pid $HERMES_PID SIGKILL)"
  kill -9 "$HERMES_PID" 2>/dev/null || true
  wait "$amb_pid" 2>/dev/null || true
  stop_hermes
  if start_hermes_again; then
    local found
    found="$(dst_find "$key9")"
    case "$found" in
      census-error|parse-error)
        cell D9 SKIP "reconcile census failed ($found)" ;;
      MULTIPLE:*)
        if [ "$PROFILE" = "v2" ]; then
          cell D9 FAIL "reconciliation found ${found#MULTIPLE:} cards for one key — quarantine required"
        else
          cell D9 GAP "reconciliation census found ${found%%:*} duplicates for $key9 — outcome=DUPLICATE, quarantine per contract (stock cannot fence)"
        fi ;;
      "")
        if [ "$PROFILE" = "v2" ]; then
          cell D9 FAIL "no retained receipt resolved an ambiguous key — unknown must be resolvable by retained lookup"
        else
          cell D9 GAP "ambiguous key $key9 has NO live card and NO retained lookup exists (outcome=UNKNOWN; 404 is not proof of absence, stock has no tombstone/receipt API) — operator quarantine required"
        fi ;;
      *)
        CREATED_IDS="$CREATED_IDS $found"
        cell D9 PASS "outcome=COMMITTED-SURVIVED: reconcile census over HTTP found exactly 1 live card ($found) after SIGKILL + restart"
        ;;
    esac
  else
    cell D9 SKIP "gateway did not come back after SIGKILL (see hermes2.log)"
  fi

  # D10 — clean restart persistence (graceful TERM)
  stop_hermes
  if start_hermes_again; then
    r="$(req D10a "readback D2 card after clean restart" -H "Authorization: Bearer $D_TOKEN" "$HERMES_URL/api/plugins/kanban/tasks/$rid?board=$BOARD")"
    if field_eq "$WORK/body.D10a" '.task.idempotency_key' "$key2"; then
      cell D10 PASS "board + card state survived a clean gateway restart (HTTP readback identical)"
    else
      cell D10 FAIL "card lost or altered after restart: '$r'"
    fi
  else
    cell D10 SKIP "gateway restart failed"
  fi

  # D11 — harness guard liveness: destination DOWN must never look green
  stop_hermes
  r="$(req D11a "authed probe with destination stopped" -H "Authorization: Bearer $D_TOKEN" "$HERMES_URL/api/plugins/kanban/board?board=$BOARD")"
  case "$r" in
    000*) cell D11 PASS "probe against a stopped destination returns transport failure (000) — the harness cannot phantom-green a dead destination" ;;
    *) cell D11 FAIL "probe against a STOPPED destination answered '$r' — something else is answering; guards broken" ;;
  esac
  if start_hermes_again; then
    note "D11 destination restored"
  else
    cell D11 FAIL "destination could not be restored after guard-liveness stop"
  fi
}

# ══════════════════════════════════════════════════════════════════════════════
# Crier cells
# ══════════════════════════════════════════════════════════════════════════════
run_crier_cells() {
  say ""
  say "── crier cells (profile=$PROFILE, crier=$CRIER_URL, build $CR_COMMIT) ──"
  note "== crier phase build=$CR_COMMIT crier=$CRIER_URL"

  local r
  r="$(req C0a "GET /health (exempt path)" "$CRIER_URL/health")"
  case "$r" in 200*) cell C0a PASS "crier /health 200" ;;
    *) cell C0a FAIL "crier /health answered '$r'"; return 0 ;; esac
  r="$(req C0b "GET /status WITHOUT token (auth enabled)" "$CRIER_URL/status")"
  case "$r" in 401*) cell C0b PASS "unauthenticated /status refused 401 (bearer auth enforced)" ;;
    *) cell C0b FAIL "/status without token answered '$r' — deny-by-default broken" ;; esac
  r="$(req C0c "GET /status WITH bearer" -H "Authorization: Bearer $CRIER_TOKEN" "$CRIER_URL/status")"
  case "$r" in 200*) cell C0c PASS "bearer-authenticated /status 200" ;;
    *) cell C0c FAIL "authenticated /status answered '$r'" ;; esac
  r="$(req C0d "GET /agents with WRONG bearer" -H "Authorization: Bearer $(openssl rand -hex 24)" "$CRIER_URL/agents")"
  case "$r" in 401*|403*) cell C0d PASS "wrong bearer refused" ;;
    *) cell C0d FAIL "wrong bearer answered '$r'" ;; esac

  # C1 — register + readback
  local agent="harness-$(date +%s)"
  r="$(req C1a "register agent" -X POST -H "Authorization: Bearer $CRIER_TOKEN" -H 'Content-Type: application/json' \
    -d "{\"id\":\"$agent\",\"capabilities\":[\"harness\"]}" "$CRIER_URL/agents")"
  case "$r" in 200*|201*) cell C1a PASS "agent $agent registered" ;;
    *) cell C1a FAIL "register answered '$r'"; return 0 ;; esac
  r="$(req C1b "readback agents list" -H "Authorization: Bearer $CRIER_TOKEN" "$CRIER_URL/agents")"
  if printf '%s' "$r" | grep -q "200" && grep -q "\"$agent\"" "$WORK/body.C1b" 2>/dev/null; then
    cell C1b PASS "agent visible over authenticated read API"
  else
    cell C1b FAIL "agent readback: '${r%% *}' (body grep failed)"
  fi

  # C2 — deliver + retrieve roundtrip. TWO messages: the first is retrieved
  # here; the second is deliberately left UNCLAIMED for the restart leg (C3),
  # because an inbox read claims its message and would make the post-restart
  # retrieve empty for the wrong reason.
  r="$(req C2a "deliver message 1 (retrieved this run)" -X POST -H "Authorization: Bearer $CRIER_TOKEN" -H 'Content-Type: application/json' \
    -d '{"payload":{"harness":"roundtrip"}}' "$CRIER_URL/agents/$agent/inbox")"
  case "$r" in 200*|201*) cell C2a PASS "message delivered" ;;
    *) cell C2a FAIL "deliver answered '$r'" ;; esac
  req C2c "deliver message 2 (left for restart leg)" -X POST -H "Authorization: Bearer $CRIER_TOKEN" -H 'Content-Type: application/json' \
    -d '{"payload":{"harness":"persist-me"}}' "$CRIER_URL/agents/$agent/inbox" >/dev/null
  r="$(req C2b "retrieve message (GET inbox)" -H "Authorization: Bearer $CRIER_TOKEN" \
    "$CRIER_URL/agents/$agent/inbox")"
  # Inbox payloads come back base64-encoded — decode before matching.
  if printf '%s' "$r" | grep -qE '^(200|201)' && \
     jq -r '.messages[].payload' "$WORK/body.C2b" 2>/dev/null | base64 -d 2>/dev/null | grep -q 'roundtrip'; then
    cell C2b PASS "message retrieved over HTTP (payload base64-decoded and matched)"
  else
    cell C2b FAIL "retrieve answered '$r' (roundtrip payload not found after decode)"
  fi

  # C3 — durable restart persistence (own home sqlite), measured not assumed
  stop_crier
  start_crier_again
  r="$(req C3a "agent survives restart" -H "Authorization: Bearer $CRIER_TOKEN" "$CRIER_URL/agents")"
  local agent_alive=0 inbox_alive=0
  if grep -q "\"$agent\"" "$WORK/body.C3a" 2>/dev/null; then
    agent_alive=1
  fi
  r="$(req C3b "retrieve after restart" -H "Authorization: Bearer $CRIER_TOKEN" \
    "$CRIER_URL/agents/$agent/inbox")"
  # Retention is measured by the durable QUEUE (queue_depth survives the
  # restart), not by an immediate re-claim: the pre-restart retrieve LEASES
  # its batch, and leases survive the restart, gating re-claim until expiry.
  local qdepth
  qdepth="$(jq -r '.queue_depth // "0"' "$WORK/body.C3b" 2>/dev/null || echo 0)"
  if grep -q 'persist-me' "$WORK/body.C3b" 2>/dev/null; then
    inbox_alive=1
  fi
  if [ "$agent_alive" = "1" ] && { [ "$inbox_alive" = "1" ] || [ "${qdepth:-0}" -ge 1 ]; }; then
    cell C3 PASS "agent + durable inbox survived a crier restart on per-home sqlite storage (measured: queue_depth=$qdepth retained; leases also survive and gate re-claim until expiry)"
  elif [ "$agent_alive" = "1" ] && [ "${qdepth:-0}" = "0" ]; then
    cell C3 GAP "agent survived restart but the undelivered queue is EMPTY (queue_depth=0) — inbox retention NOT durable on this storage (measured)"
  else
    cell C3 FAIL "registered agent lost across restart (registry sqlite not durable?)"
  fi
}

# ══════════════════════════════════════════════════════════════════════════════
# E2E adapter cells (capability-gated)
# ══════════════════════════════════════════════════════════════════════════════
run_e2e_cells() {
  say ""
  say "── e2e adapter cells (capability-gated) ──"
  note "== e2e phase"
  # Route probe: POST /kanban/v2/cards (the clean-break v2 ingress). Nothing
  # here assumes the route is armed — it answers the router's 404 naming
  # CR_KANBAN_BRIDGE_ENABLED while the gate is unset.
  local r
  r="$(req E0 "adapter route probe POST /kanban/v2/cards" -X POST -H "Authorization: Bearer $CRIER_TOKEN" -H 'Content-Type: application/json' -d "{\"version\":\"crier.kanban.create.v2\"}" "$CRIER_URL/kanban/v2/cards")"
  case "$r" in
    404*)
      cell E0 SKIP "adapter route not armed in this run (answered '$r'; base $CR_COMMIT) — POST /kanban/v2/cards registers only while CR_KANBAN_BRIDGE_ENABLED=true AND a compliant crier-kanban-http/2 destination passes the capability gate at boot; E1-E6 defined in the spec, gated on that destination"
      note "E-CELLS E1=authn-denied-through-crier E2=create-readback E3=duplicate-serialize E4=intent-conflict E5=ambiguous-reconcile E6=restart-both — gated on a compliant crier-kanban-http/2 destination (§8 C1/C4 coordination blockers)"
      ;;
    401*|403*)
      cell E0 PASS "adapter ingress route armed and denies underprivileged POST (answered '$r')"
      # E1 is now executable without a destination effect: the route's own
      # mandatory body-bound proof refuses before any policy or destination
      # call, independent of CR_REQUIRE_AGENT_SIG.
      local e1
      e1="$(req E1 "unsigned POST /kanban/v2/cards (no body-bound proof)" -X POST -H "Authorization: Bearer $CRIER_TOKEN" -H 'Content-Type: application/json' -d "{\"version\":\"crier.kanban.create.v2\"}" "$CRIER_URL/kanban/v2/cards")"
      case "$e1" in
        401*) cell E1 PASS "authn denied through crier without the body-bound agent proof (answered '$e1' — mandatory proof independent of CR_REQUIRE_AGENT_SIG)" ;;
        *) cell E1 FAIL "unsigned POST answered '$e1', want 401 — the mandatory-proof contract regressed" ;;
      esac
      cell E2 SKIP "create+readback requires a compliant crier-kanban-http/2 destination (retained receipts, atomic intent create) — stock destinations are refused at boot by design (parent ruling 2026-12-25)"
      cell E3 SKIP "duplicate serialize gated on the same compliant destination"
      cell E4 SKIP "intent conflict gated on the same compliant destination"
      cell E5 SKIP "ambiguous reconcile gated on the same compliant destination"
      cell E6 SKIP "restart-both gated on the same compliant destination"
      ;;
    *)
      cell E0 FAIL "adapter route probe answered unexpected '$r' — inspect before proceeding"
      ;;
  esac
  # E0b — the ruling's negative control, executable whenever the destination
  # phase booted a STOCK gateway: arming the bridge against it must REFUSE
  # THE BOOT (capability gate fail-closed). A boot that succeeds over stock
  # is exactly the regression this contract exists to prevent.
  if [ -n "$HERMES_URL" ] && [ -n "$D_TOKEN" ]; then
    printf '%s\n' '{"version":"crier.kanban.policy.v1","revision":1,"grants":[]}' >"$WORK/bridge-policy.json"
    chmod 0600 "$WORK/bridge-policy.json"
    local bport blog bpid
    select_scratch_port "" 28710 "crier-harness-bridge" 20 "CRIER_HARNESS_BRIDGE_PORT"
    bport="$PORT_GUARD_SELECTED"
    blog="$WORK/crier-bridge-probe.log"
    env -i \
      HOME="$HOME" PATH="$PATH" TERM=xterm LANG=C.UTF-8 \
      CRIER_PORT="$bport" \
      CR_REGISTRY_BACKEND=sqlite CR_REGISTRY_SQLITE_PATH="$WORK/crier-bridge-probe-registry.sqlite" \
      CR_SESSION_BACKEND=sqlite CR_SESSION_SQLITE_PATH="$WORK/crier-bridge-probe-sessions.sqlite" \
      CR_AUTH_TOKEN="$CRIER_TOKEN" \
      CR_REQUIRE_AGENT_SIG=false \
      CR_GUARD_ENABLED=false \
      CR_KANBAN_BRIDGE_ENABLED=true \
      CR_KANBAN_BRIDGE_POLICY_FILE="$WORK/bridge-policy.json" \
      CR_KANBAN_BRIDGE_DESTINATION_URL="$HERMES_URL" \
      CR_KANBAN_BRIDGE_DESTINATION_TOKEN="$D_TOKEN" \
      CR_KANBAN_BRIDGE_LEDGER_PATH="$WORK/bridge-probe-ledger.jsonl" \
      CR_KANBAN_BRIDGE_AUDIT_FILE="$WORK/bridge-probe-audit.jsonl" \
      "$WORK/bin/crier" >"$blog" 2>&1 &
    bpid=$!
    local up=0
    local i=0
    while [ "$i" -lt 40 ]; do
      if ! kill -0 "$bpid" 2>/dev/null; then break; fi
      if curl -s -o /dev/null --max-time 1 "http://127.0.0.1:$bport/health"; then up=1; break; fi
      sleep 0.25; i=$((i + 1))
    done
    if [ "$up" = "0" ]; then
      cell E0b PASS "stock destination REFUSED by the bridge capability gate: boot with CR_KANBAN_BRIDGE_ENABLED=true over $HERMES_URL failed closed ($(tail -c 200 "$blog" | tr '\n' ' '))"
    else
      cell E0b FAIL "boot SUCCEEDED with the bridge armed over a STOCK destination — the fail-closed capability gate regressed; killing pid $bpid"
      kill "$bpid" 2>/dev/null || true
    fi
    kill "$bpid" 2>/dev/null || true
    wait "$bpid" 2>/dev/null || true
  else
    cell E0b SKIP "destination URL/token not established in this run (external destination mode requires --hermes-token)"
  fi
}

# ══════════════════════════════════════════════════════════════════════════════
# main
# ══════════════════════════════════════════════════════════════════════════════
say "remote-http-harness run $RUN_ID"
say "repo: $REPO_ROOT @ $CR_COMMIT  profile=$PROFILE phase=$PHASE"
note "== run $RUN_ID repo=$CR_COMMIT profile=$PROFILE phase=$PHASE"
guard_loopback_off_proxy

start_crier

if [ "$PHASE" = "all" ] || [ "$PHASE" = "crier" ]; then
  run_crier_cells
fi

if [ -n "$EXTERNAL_HERMES_URL" ]; then
  HERMES_URL="$EXTERNAL_HERMES_URL"
  D_TOKEN="$EXTERNAL_HERMES_TOKEN"
  [ -n "$D_TOKEN" ] || { echo "ERROR: --hermes-token required with --hermes-url" >&2; exit 2; }
  note "EXTERNAL-DESTINATION $HERMES_URL (two-machine mode; process-control cells will SKIP)"
  if [ "$PHASE" = "all" ] || [ "$PHASE" = "destination" ]; then
    run_destination_cells
  fi
elif [ "$PHASE" = "all" ] || [ "$PHASE" = "destination" ]; then
  HERMES_HOME="$WORK/hermes-home"
  if start_hermes; then
    run_destination_cells
  else
    note "destination phase unavailable (see SKIP/ERROR above)"
  fi
fi

if [ "$PHASE" = "all" ] || [ "$PHASE" = "e2e" ]; then
  run_e2e_cells
fi

say ""
say "════════ summary ════════"
say "PASS=$PASS_C GAP(confirmed stock gap)=$GAP_C SKIP(prerequisite)=$SKIP_C FAIL/ERROR=$FAIL_C"
note "== summary PASS=$PASS_C GAP=$GAP_C SKIP=$SKIP_C FAIL=$FAIL_C"
note "== cards created by this run (ids):$CREATED_IDS"
if [ -f "$WORK/body.D0b" ] || [ -n "$HERMES_URL" ]; then
  note "== destination: $HERMES_URL (board $BOARD)"
fi
if [ "$FAIL_C" -gt 0 ]; then
  say "RESULT: FAIL ($FAIL_C failed/error cells) — evidence: $EVID"
  exit 1
fi
say "RESULT: no FAIL cells — evidence: $EVID"
exit 0
