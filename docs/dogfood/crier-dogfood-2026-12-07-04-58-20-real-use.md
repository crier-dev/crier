# Crier dogfood real-use — 2026-12-07 (fire of crier-dogfood-2026-12-07-04-58-20)

**Tree graded:** HEAD `b1a686ee` (main, clean, synced with origin/main) — extracted via
`git archive HEAD` into a scratch root, `make build` there. Nothing was probed from a
dirty checkout; the repo working tree stayed untouched except the records paths committed
at the end.

**Prior coverage this builds on:** the 2026-11-30 ladder (fires 1–30, log below) graded
the core path at `0f33ee29`. Product delta since that pin is non-empty —
`internal/relay/handler.go`, `internal/relay/keepalive.go`, the a2a client, and a NEW
documented surface: `scripts/with-ci-echo-sink.sh` + `deploy/crier-ci-sink.py`
(INT-CI-052, landed 2026-12-06). This fire drove the delta surfaces and one fresh surface.

## Promise statement (null hypothesis)

"a user can run a message bus for autonomous-agent communication: publish/subscribe over
HTTP+WebSocket on literal topics, direct mesh RPC, durable inboxes with leases and acks —
in one Go binary, self-hosted."

## Arm 1 — relay + inbox documented workflow (delta-touched code)

Driver: scratch `probe-relay-1207.py` (staged, kills its own server process group,
asserts the port answers nothing afterwards). Signed requests via the shipped
`clients/python` `SigningKey`; default config (`CR_GUARD_ENABLED=false`, in-memory
backend). Full results: `relay-arm-results-1207.json` (14/14 PASS).

| Probe | Expected | Got |
|---|---|---|
| cold boot to `/health` 200 | fast | 246–320 ms across 3 runs |
| keyless publish | refused | 401 `X-Agent-ID header required for rate-limited publish` |
| publish to topic with zero subscribers | 202, dropped, topic absent from `GET /relay/topics` | PASS (topics list stayed `[]`) |
| subscribe WS `/relay/subscribe/<topic>?agentID=…`, then 3 signed publishes | 3 frames `{"topic":"<literal topic>","event":{…}}` | PASS 3/3 |
| wildcard subscribe `<prefix>.*`, publish `<prefix>.fire` | frame names the literal matched topic | PASS |
| inbox deliver (cold) | 201 | 4–66 ms |
| inbox deliver ×10 (warm) | 201 | median ≈2.1–5.5 ms |
| retrieve `?max=50` | all 11 messages, base64 payload intact, `queue_depth: 11` | PASS |
| signed ack `{lease_id, message_ids:[…]}` | 204, queue drained | PASS |

Negative shapes (default config), driver `probe-sig-neg.py`, results
`sig-neg-results.json`:

- `X-Agent-ID` present, no `X-Agent-Sig` on an ordinary topic → **202** (signing is
  optional outside `a2a.task.*`; matches docs/openapi.yaml verbatim).
- Bogus signature → 401 `signature verification failed`.
- Timestamp outside ±30 s → named in the error body.
- **Every refusal message a new user hits is specific and actionable.** The one that
  looked like friction (the keyless 401 naming X-Agent-ID, not signatures) is accurate:
  the rate limiter needs the header; signatures only bind on `a2a.task.*` topics.

Probe-side learnings so you don't repeat them (NOT product defects):

- Topic charset is stricter than it looks: segments of letters/digits/`_`/`-`, single
  dots between segments, no leading/trailing/consecutive dots, ≤256 bytes
  (`internal/relay/relay.go:440-469`). A natural `dogfood/main` → 400
  `invalid topic`. The rules ARE documented in the served `/openapi.yaml`
  (`/relay/publish` → `topic` description) — read them there.
- The request signature signs the bare path: put query params in the URL, not in the
  signed `<METHOD>\n<path>\n<ts>` payload, or you get a 401 that is technically correct
  but easy to misread at 3am.
- Default retrieve batch is 10 (spec: `limit` default 10, cap 100). `queue_depth`
  in the body is how you discover the rest are still queued.

## Arm 2 — fresh surface: the CI echo-sink wrapper (INT-CI-052)

Driver: scratch `probe-cisink-1207.py` + `probe-cisink-advertise.py`; results
`cisink-results.json` and `cisink-advertise-results.json`. Documented command shape
(docs/AGENT-ECOSYSTEM.md):

```
SINK_URL=http://localhost:19012 scripts/with-ci-echo-sink.sh -- <cmd>
```

What real use proved at this HEAD:

1. **Dead-and-local SINK_URL** → wrapper starts a runner-local sink on the SAME port
   (`stderr: no live sink at http://127.0.0.1:19019/health — falling back`), rewrites
   `SINK_URL` env and every `--sink <value>` argv token, and the wrapped command receives
   the rewritten values. Setting `CI_SINK_ADVERTISE_HOST=localhost` makes the rewrite
   visible: `SINK=http://localhost:19023` printed inside the wrapped command, argv
   `--sink` rewritten to match.
2. **A real consumer works through it:** a wrapped `curl` posting a full OpenAI-shaped
   envelope to `$SINK_URL/hooks/blocking` got
   `{"choices":[{"message":{"content":"ECHO: hello sink"}}]}` — exactly the contract the
   matrix client checks.
3. **Teardown is airtight:** the sink runs with `CRIER_CI_SINK_PDEATHSIG=1`; after the
   wrapper exited, `ss` showed no listener on either probe port.
4. **Healthy reuse:** with a standalone sink already answering `/health`, the wrapper
   logs `sink alive at … — reusing it` and passes `SINK_URL` through UNCHANGED.

## Arm 3 — install leg (ephemeral bunker)

`bunker-qa.sh status`: `bunkerd=active docker=yes act=no uidmap=yes` on bunker-mvp.
Product moved since the covered battery pin (`0f33ee29`), so the leg was due; launched
`launch /home/kara/crier` (identity `crier` from origin remote — binding verified in
evidence row `target-binding`). Battery ran detached (agent 8a479047, ttl 4h) and this
fire collected phase B into
`.coding-hermes/evidence/crier-dogfood-2026-12-07-04-58-20/` (see the log entry for the
row tally and the head it graded).

## Value judgment

- **Does it work?** Yes — the whole documented relay+inbox workflow plus the fresh CI
  sink surface behaved as documented at this HEAD. Zero defects found.
- **Is it useful?** The CI-sink wrapper is exactly the operator tool the bunker-e2e
  matrix needed; relay semantics (literal-topic frames, wildcard naming, empty-topic
  drops documented in the response contract) are honest.
- **Is it usable?** Time-to-first-success ~5 min from binary to first signed publish.
  Two 3am-traps noted above (topic charset, signature-over-bare-path) are documented in
  `/openapi.yaml`; they need no fix.
- **Trustworthy?** Teardown guarantees hold (server process group, sink pdeathsig);
  refused requests never create evidence (publish validates BEFORE write-through).

**Verdict: SHIPPABLE** (first dogfood verdict that found zero product defects since the
core-path pass; the one finding filed is a docs gap: DF-CRIER-531).
