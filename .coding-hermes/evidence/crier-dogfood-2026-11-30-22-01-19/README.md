# Committed evidence — crier dogfood tick 2026-11-30-22-01-19

Product tree measured: `0f33ee29a0d1e19d7735fb0b5918a9a97c7ce50b` (clean checkout at measurement).
Binary used by the real-use arms: built in scratch from that tree with
`go build -trimpath -buildvcs=false -o crier ./cmd/server` (26.41 s wall, 42,179,186 bytes).

Everything a closeout reader needs is in this directory. External scratch paths are
provenance only and are not required to re-read a result.

## Leg manifest (one JSON object per line)

```
{"leg":"real-use-crier-peer","command":"python3 a2a/a2a_real_use.py <scratch>","result":"12/12 checks true; card 50.5 ms, send cold 51.3 ms, replay 58.4 ms, warm 62.7 ms; exit codes 0 and 5 as documented","artifact":"a2a/real-use-results.json","sha256":"13cf436648d673113bc08df6911a83792cfef2f4e6b0a55e4f9391c75b03c9db"}
{"leg":"real-use-record-edge","command":"python3 a2a/a2a_edge_use.py <scratch>","result":"pre-existing record stays 0644 (exit 0); unwritable -record exits 2 with empty stdout after the peer accepted the task, replayable by -message-id","artifact":"a2a/a2a-edge-results.json","sha256":"dba3b5e9054899c7ec09a2b2e0ef8807634687b25b502f6409a90e18e279e403"}
{"leg":"foreign-a2a-peer","command":"python3 a2a/a2a_foreign_peer.py <scratch>","result":"15 JSON-RPC steps against an independent non-crier peer; all documented exit codes reproduced; four interop gaps: empty security requirement exit 7, card-route bearer exit 5, card-route apiKey exit 5, two-scheme AND requirement exit 7","artifact":"a2a/a2a-foreign-peer-results.json","sha256":"dd231392249a21db5ab68da0c0879731e5d6bc5fd8d4f68c80a989dc9d1d9255"}
{"leg":"fresh-machine-install","command":"BUNKER_QA_SERVER=bunker-mvp ~/.hermes/scripts/bunker-qa.sh launch --target /home/kara/crier ... ; bunker-qa.sh collect --evidence install/install-evidence-retry.jsonl","result":"agent 0e984e6d on bunker-mvp, 28 evidence rows: 20 OK, 2 SKIPPED (live-host safety gate), 3 UNVERIFIED (act toolcache race; 3G-capped chaos-resource), 2 INFO, 1 WARN (evidence-outside-repo, cleared by this committed copy)","artifact":"install/evidence.jsonl","sha256":"e1f5645ac53f50f745119e41c0f1101cec64bc8d01b5cce4982118753eaf13d6"}
{"leg":"performance","command":"timings embedded in a2a/real-use-results.json; no profiler run","result":"card 50.5 ms, send cold 51.3 ms, replay 58.4 ms, warm 62.7 ms, foreign-peer steps 91.5-146.8 ms, build 26.41 s; nothing user-noticeable, so no profile and no PERF row","artifact":"a2a/real-use-results.json","sha256":"13cf436648d673113bc08df6911a83792cfef2f4e6b0a55e4f9391c75b03c9db"}
```

## Directory layout

- `install/evidence.jsonl` — the collected 28-row install battery ledger.
- `install/manifest.json` — collector manifest for that ledger (tick `qa-20261130T223433Z`).
- `install/install-evidence-retry.jsonl` — byte-identical local copy of the ledger
  (`e1f5645a…`); kept so the row digest in the report is checkable without the collector.
- `install/logs/qa-logs-2951865/` — per-cell text logs, with the two 9.6 MB
  `corr-torn/app` and `corr-mal/app` build binaries and the temporary repo copies
  excluded. No credentials are present.
- `a2a/a2a_real_use.py`, `a2a/a2a_edge_use.py`, `a2a/a2a_foreign_peer.py` — the three
  probe scripts, copied verbatim except that the synthetic local bearer constants were
  replaced with `SYNTHETIC-LOCAL-TOKEN-REDACTED`; the scripts are not credentials and
  the runs used throwaway local values.
- `a2a/real-use-results.json`, `a2a/a2a-edge-results.json`,
  `a2a/a2a-foreign-peer-results.json` — raw step records (commands, exit codes,
  stdout/stderr, millisecond timings).
- `a2a/peer.stderr.log`, `a2a/edge-peer.stderr.log` — scratch peer server logs.
- `a2a/edge-good-record.json`, `a2a/edge-existing-record.json`,
  `a2a/task-a.json`, `a2a/task-b.json` — the record artifacts the client wrote.

## Provenance

Original scratch directory (deletable, not required):
`/home/kara/.hermes/cache/scratch/crier-dogfood-20261130-220119/`.
Collected install evidence directory (also outside the checkout):
`/home/kara/.hermes/qa/evidence/crier/qa-20261130T223433Z/`.

## Known gaps in this evidence set

- The first install attempt on `bunker-las-03` (agent `5b604c5f`) produced no ledger and
  was destroyed; its `install-evidence.jsonl` and `d83335ce…` digest are provenance only
  and are not part of the pass above.
- `ci-pass` and `ci-act` are UNVERIFIED, not failures: the act cell died in
  `Set up Go 1.26.11` because the simulated hosted toolcache is absent.
- `chaos-resource` is UNVERIFIED: its 3 GiB `ulimit -v` cap killed three `cmd/server`
  tests before they could report a product verdict.
- `docker-deploy` and `chaos-shutdown` are SKIPPED by the harness safety gate because the
  controller is the live Hermes host.
- Docker lifecycle and restart durability were not exercised in the real-use arms; both
  peers were scratch in-memory servers.
