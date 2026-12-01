#!/bin/bash
# Find the minimum VA cap (GiB) at which the shipped chat-inflight-truth client harness exits 0.
cd /home/kara/.hermes/cache/scratch/crier-df29/tree || exit 1
for kib in 5242880 6291456 7340032 8388608 12582912; do
  log=/home/kara/.hermes/cache/scratch/crier-df29/capfind-$kib.log
  bash -c "ulimit -v $kib; go test ./cmd/server -run '^TestChatInFlightTruth\$' -count=1" >"$log" 2>&1
  echo "kib=$kib giB=$((kib/1048576)) rc=$? wasm_oom=$(grep -c 'Cannot allocate Wasm memory' "$log") result_line=$(grep -o 'RESULT [0-9]*/[0-9]* passed; 0 failed' "$log" | head -1)"
done
