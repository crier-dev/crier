#!/usr/bin/env bash
# Documented build + prose-claims verifier, run inside the SCRATCH copy of HEAD
# (never the repo checkout). Captures rc, timing, and the tail of each output.
set -u
SRC=/home/kara/.hermes/cache/scratch/crier-d10/src
OUT=/home/kara/.hermes/cache/scratch/crier-d10
cd "$SRC" || exit 1

echo "=== make build ==="
S=$(date +%s.%N)
make build > "$OUT/make-build.log" 2>&1
RC=$?
E=$(date +%s.%N)
echo "MAKE_BUILD_RC=$RC"
echo "MAKE_BUILD_S=$(echo "$E - $S" | bc)"
tail -5 "$OUT/make-build.log"
echo "--- version after make build ---"
./bin/crier -version 2>&1 | head -3

echo "=== make docs-check ==="
S=$(date +%s.%N)
make docs-check > "$OUT/make-docs-check.log" 2>&1
RC=$?
E=$(date +%s.%N)
echo "DOCS_CHECK_RC=$RC"
echo "DOCS_CHECK_S=$(echo "$E - $S" | bc)"
tail -25 "$OUT/make-docs-check.log"
