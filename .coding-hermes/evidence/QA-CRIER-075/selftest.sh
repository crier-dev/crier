#!/usr/bin/env bash
# QA-CRIER-075 (criterion 3) — regression wrapper for the bunker-qa.sh
# docker-lifecycle safety gate.
#
# Proves, with NO Docker and NO network:
#   (a) OVERRIDE ARMS THE CELLS: with BUNKER_QA_ENABLE_DOCKER_LIFECYCLE=1 and
#       BUNKER_QA_DOCKER_LIFECYCLE_HOST_BLOCK=0 the gate resolves
#       QA_DOCKER_LIFECYCLE_ENABLED=1 / QA_DOCKER_LIFECYCLE_HOST_BLOCK=0 —
#       the exact env a disposable-agent battery sets (QA tick
#       crier-qa-2026-12-05-02-45-29 proved those cells reach OK live).
#   (b) NO-OVERRIDE PATH IS AN ATTRIBUTABLE SKIPPED: with the vars unset /
#       HOST_BLOCK=auto the gate resolves ENABLED=0 plus a machine-readable
#       REASON and a HOST_KIND=controller|agent distinction, so a SKIPPED
#       docker-deploy/chaos-shutdown cell is attributable to "controller is
#       the live Hermes host" vs "disposable target, opt-in not given".
#   (c) NO DOCKER SIDE EFFECT: a PATH tripwire fails the run if anything
#       invoked `docker` at all.
#
# The self-test hook under test is env-only; this wrapper asserts its exact
# machine-readable fields and exits 0 only when every assertion holds.
set -uo pipefail

SCRIPT="${BUNKER_QA_SCRIPT:-/home/kara/.hermes/scripts/bunker-qa.sh}"
fails=0
say()  { printf '%s\n' "$*"; }
fail() { say "SELFTEST-FAIL: $*"; fails=$((fails + 1)); }

# assert_line <expected-full-line> <multiline-output> <label>
assert_line() {
  if printf '%s\n' "$2" | grep -qxF "$1"; then
    say "PASS: $3 ($1)"
  else
    fail "$3 — expected line '$1' not found"
  fi
}

# field <name> <multiline-output> — print the value of NAME=... (first match)
field() {
  printf '%s\n' "$2" | sed -n "s/^$1=//p" | head -1
}

[ -f "$SCRIPT" ] || { say "SELFTEST-FAIL: $SCRIPT not found"; exit 1; }

# ── docker tripwire: any docker invocation anywhere below fails the run ──────
TRIP="$(mktemp -d "${TMPDIR:-/tmp}/qa075-docker-tripwire.XXXXXX")"
mkdir -p "$TRIP/bin"
cat > "$TRIP/bin/docker" <<'TRIPEOF'
#!/usr/bin/env bash
echo "docker $*" >> "$QA075_DOCKER_TRIPWIRE_LOG"
exit 99
TRIPEOF
chmod +x "$TRIP/bin/docker"
export QA075_DOCKER_TRIPWIRE_LOG="$TRIP/docker-invocations.log"
export PATH="$TRIP/bin:$PATH"

say "== QA-CRIER-075 self-test: $SCRIPT --self-test-docker-lifecycle =="

# ── MODE A: override armed (the disposable-agent battery env) ────────────────
say "-- MODE A: BUNKER_QA_ENABLE_DOCKER_LIFECYCLE=1 BUNKER_QA_DOCKER_LIFECYCLE_HOST_BLOCK=0"
out_a="$(env -u BUNKER_QA_ENABLE_DOCKER_LIFECYCLE -u BUNKER_QA_DOCKER_LIFECYCLE_HOST_BLOCK \
  BUNKER_QA_ENABLE_DOCKER_LIFECYCLE=1 BUNKER_QA_DOCKER_LIFECYCLE_HOST_BLOCK=0 \
  bash "$SCRIPT" --self-test-docker-lifecycle 2>&1)"
rc_a=$?
printf '%s\n' "$out_a" | sed 's/^/  A| /'
[ "$rc_a" -eq 0 ] || fail "MODE A exit code $rc_a (want 0)"
assert_line "QA_DOCKER_LIFECYCLE_INPUT_ENABLE=1" "$out_a" "A raw override reached the gate"
assert_line "QA_DOCKER_LIFECYCLE_ENABLED=1" "$out_a" "A override arms the cells"
assert_line "QA_DOCKER_LIFECYCLE_HOST_BLOCK=0" "$out_a" "A host block stays 0"
assert_line "QA_DOCKER_LIFECYCLE_HOST_KIND=agent" "$out_a" "A host kind is agent"
assert_line "QA_DOCKER_LIFECYCLE_SELFTEST_RESULT=OK" "$out_a" "A self-test OK"

# ── MODE B: no override (vars unset, HOST_BLOCK=auto) ────────────────────────
say "-- MODE B: vars unset, BUNKER_QA_DOCKER_LIFECYCLE_HOST_BLOCK=auto"
out_b="$(env -u BUNKER_QA_ENABLE_DOCKER_LIFECYCLE \
  BUNKER_QA_DOCKER_LIFECYCLE_HOST_BLOCK=auto \
  bash "$SCRIPT" --self-test-docker-lifecycle 2>&1)"
rc_b=$?
printf '%s\n' "$out_b" | sed 's/^/  B| /'
[ "$rc_b" -eq 0 ] || fail "MODE B exit code $rc_b (want 0)"
assert_line "QA_DOCKER_LIFECYCLE_INPUT_ENABLE=unset" "$out_b" "B no raw override present"
assert_line "QA_DOCKER_LIFECYCLE_ENABLED=0" "$out_b" "B no-override path stays disabled (SKIPPED)"

kind_b="$(field QA_DOCKER_LIFECYCLE_HOST_KIND "$out_b")"
reason_b="$(field QA_DOCKER_LIFECYCLE_REASON "$out_b")"
case "$kind_b" in
  controller|agent) say "PASS: B host kind attributable ($kind_b)" ;;
  *) fail "B HOST_KIND missing or invalid ('$kind_b')" ;;
esac
case "$reason_b" in
  controller-is-live-hermes-host|default-off-opt-in-required)
    say "PASS: B machine-readable reason present ($reason_b)" ;;
  *) fail "B REASON missing or invalid ('$reason_b')" ;;
esac
# Attribution consistency: the reason must name the same host kind.
if [ "$kind_b" = "controller" ] && [ "$reason_b" != "controller-is-live-hermes-host" ]; then
  fail "B controller without controller-is-live-hermes-host reason"
fi
if [ "$kind_b" = "agent" ] && [ "$reason_b" != "default-off-opt-in-required" ]; then
  fail "B agent without default-off-opt-in-required reason"
fi
assert_line "QA_DOCKER_LIFECYCLE_SELFTEST_RESULT=OK" "$out_b" "B self-test OK"

# ── tripwire verdict ──────────────────────────────────────────────────────────
if [ -s "$QA075_DOCKER_TRIPWIRE_LOG" ]; then
  fail "docker was invoked during the self-test:"
  sed 's/^/  TRIPWIRE| /' "$QA075_DOCKER_TRIPWIRE_LOG"
else
  say "PASS: no docker invocation occurred (tripwire log empty)"
fi

if [ "$fails" -eq 0 ]; then
  say "SELFTEST_RESULT=OK"
  exit 0
fi
say "SELFTEST_RESULT=FAIL ($fails assertion(s) failed)"
exit 1
