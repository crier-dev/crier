#!/usr/bin/env bash
# Stage a fresh HEAD tree of crier into scratch and build it (no repo writes).
set -u
ROOT=/home/kara/.hermes/cache/scratch/crier-d10
REPO=/home/kara/crier
mkdir -p "$ROOT"
rm -rf "$ROOT/src"
git -C "$REPO" archive HEAD | tar -x -C "$ROOT" --one-top-level=src
echo "TREE_SHA=$(git -C "$REPO" rev-parse HEAD)"
echo "FILES=$(find "$ROOT/src" -type f | wc -l)"
cd "$ROOT/src" || exit 1
mkdir -p bin
START=$(date +%s.%N)
go build -trimpath -buildvcs=false -o bin/crier ./cmd/server 2> "$ROOT/build.err"
RC=$?
END=$(date +%s.%N)
echo "BUILD_RC=$RC"
echo "BUILD_S=$(echo "$END - $START" | bc)"
ls -l bin/crier 2>/dev/null | awk '{print "BINARY_BYTES="$5}'
if [ $RC -ne 0 ]; then tail -20 "$ROOT/build.err"; fi
go build -trimpath -buildvcs=false -o bin/crier-mcp ./cmd/crier-mcp 2>> "$ROOT/build.err"
echo "BUILD_MCP_RC=$?"
ls -l bin/crier-mcp 2>/dev/null | awk '{print "MCP_BYTES"=$5}'
./bin/crier -version 2>&1 | head -3
