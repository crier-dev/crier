#!/bin/bash
# Probe the minimum virtual-address-space cap at which Node 22 (undici llhttp wasm) can run.
# Answers the chaos-resource clause mechanism without mutating the repo.
cd /home/kara/.hermes/cache/scratch/crier-df29/tree || exit 1
for kib in 3145728 3407872 3670016 4194304; do
  out=$(bash -c "ulimit -v $kib; echo cap_saw=\$(ulimit -v); node -e \"fetch('http://127.0.0.1:1/').catch(()=>process.exit(0))\" 2>&1" )
  rc=$?
  echo "kib=$kib giB=$((kib/1048576)) rc=$rc :: $(echo "$out" | tr '\n' '|' | cut -c1-160)"
done
