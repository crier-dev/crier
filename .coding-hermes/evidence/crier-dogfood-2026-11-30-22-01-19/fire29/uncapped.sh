#!/bin/bash
# Dogfood fire 29: uncapped control for the chaos-resource clause (four node-backed chat-truth tests).
cd /home/kara/.hermes/cache/scratch/crier-df29/tree || exit 1
out=/home/kara/.hermes/cache/scratch/crier-df29/uncapped.log
/usr/bin/time -f 'WALL=%e MAXRSS_KB=%M EXIT=%x' \
  go test ./cmd/server -run 'TestChat(InFlight|LateJoin|Lifecycle|Refusal)Truth' -count=1 -v >"$out" 2>&1
echo "rc=$?"
grep -E '^(--- )?(PASS|FAIL|ok )|RESULT [0-9]+/[0-9]+ passed' "$out" | grep -E 'RESULT|^--- |^ok ' | tail -20
tail -3 "$out"
