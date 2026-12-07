# Diagnostics — dogfood fire 2026-12-07-04-58-20 (relay + CI-sink fresh surface)

How this run was built, the errors hit along the way, and the right way, so a later
agent can reproduce or extend it.

## Build

1. Scratch root OUTSIDE the repo:
   `mkdir -p $SCRATCH/df-crier-1207 && git -C /home/kara/crier archive HEAD | tar -x -C $SCRATCH/df-crier-1207`
   — `git archive` excludes `.git`, so the tree you build is byte-exactly the committed
   HEAD (`b1a686ee`), not the checkout's mood.
2. `make build` in the scratch root → `bin/crier`. No build errors; Go 1.26.
3. Keep servers per-arm: each staged probe script spawns its server with
   `subprocess.Popen(..., start_new_session=True)`, polls `/health`, and in a `finally`
   kills the process GROUP, waits, SIGKILLs, then asserts `ss -tln` shows no listener.
   This is the pattern that prevents the boot-timing traps (wrapper-pid kills, TIME_WAIT
   listeners) the fleet has hit before.

## Errors hit while probing (all probe-side, fixed before recording)

- `websockets.sync.client` needs `ws://…` for a local server, not `http://…`
  (`InvalidURI('…', "scheme isn't ws or wss")`). First probe died on this.
- Signed-request helper must EXCLUDE query strings from the signature payload:
  signing `/agents/sub/inbox?max=50` gets a 401; sign the bare path, put the query in
  the URL. (docs/openapi.yaml and docs/mesh-protocol.md define the payload as
  `<METHOD>\n<path>\n<ts>` — path only.)
- Topic `dogfood/main` → 400 `invalid topic`: `/` is not in the charset (segments of
  letters/digits/`_`/`-`, single dots, ≤256 bytes). Renamed to `dogfood-main`.
- Retrieve without `?max=50` returned 10 of 11 messages — the documented default
  (`limit` default 10, max 100), not a loss: `queue_depth: 11` named it.
- Ack body field is `message_ids` (the 400 names it: "message_ids is required (ack
  without message IDs is a silent no-op)") — an earlier fire's probe used `ids`;
  TESTERS.md §2.1 and openapi.yaml say `message_ids`.
- The wrapper assertions had to be written against the wrapper's actual mechanics:
  with the default `CI_SINK_ADVERTISE_HOST=127.0.0.1` the env rewrite is invisible
  (same value), so the advertise-rewrite pass sets the host to `localhost`.

## Perf protocol notes (Step 2b, no PERF row)

- Cold/warm measured with the SAME driver: cold = first signed request on a
  freshly-booted server; warm = 10 distinct-message samples each. Timings:
  boot 246–320 ms; inbox deliver warm median 2.1–5.5 ms; publish POST warm 2–15 ms.
  First signed deliver can carry a 30–66 ms cold spike (first TLS-free connection +
  first sigcheck) — normal, users never feel it.
- Process startup is not a user-visible wait; the relay publish fanout itself sits at
  single-digit milliseconds at scratch volume. Nothing a user would notice → no PERF
  row, per the rule that a win nobody can feel is not a finding.
- `relay-arm-results-1207.json` carries the raw sample arrays so a later fire can
  re-derive medians with `jq` instead of re-measuring.

## Fresh-surface probe fidelity (with-ci-echo-sink.sh)

- The wrapper manages its own sink child (pdeathsig binding); the probe only needs to
  verify POST-state: `ss -ltnH sport = :PORT` empty 1 s after wrapper exit, on BOTH
  arms, in the same script that ran the wrapper.
- The healthy-reuse arm starts its own standalone sink
  (`python3 deploy/crier-ci-sink.py <port>`, service mode, no pdeathsig env) and kills
  the process group it owns after the wrapper exits — never wrap a foreign sink you
  don't own and then blame the wrapper for its lifetime.
- Sink contract for a consumer probe: POST an OpenAI-shaped envelope
  `{"model":…,"messages":[{"role":"user","content":…}]}`; the reply's
  `choices[0].message.content` begins with `ECHO:` and uppercases the content.
  Path-agnostic — any path answers.

## Records discipline this fire used

- One row via the id minter (`board_next_id.py`, DF-CRIER-531), created with
  `boardctl create`, then verified with `boardctl show` + a jq field query (never a
  literal grep on row text) and `boardctl validate` re-run on the target board.
- Memory record written via `scripts/http_remember_post.py` (token read at runtime,
  never echoed): exact-key pre-read gate (404 → POST 201) → namespaced read-back
  (200, id match) → default-ns control (404) → `_audit` ledger grep naming
  `event/2026-12/current.jsonl` and the one key row on disk.
- Log entry appended with the skill's guarded append helper, marker checked for
  placement; commit path-limited; push verified by remote blob/read-back.
