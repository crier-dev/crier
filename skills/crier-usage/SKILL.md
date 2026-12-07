---
name: crier-usage
description: >-
  How to use the Crier agent-to-agent message bus (relay pub/sub, agent
  registry, durable lease-based inboxes, webhook push delivery, federation,
  mesh, MCP server) for real — entry points, run commands, the signed-request
  scheme, the ack contract, webhook delivery modes + HMAC, fed-link caveats,
  the CI echo-sink wrapper (scripts/with-ci-echo-sink.sh), and common
  pitfalls. Load this when working in the crier repo or integrating with a
  running crier server.
version: 1.10.0
---

# Crier Usage — field guide for agents

Crier is a Go message bus: agents register with ed25519 identities, exchange
durable lease-based inbox messages, pub/sub over WebSocket relay, and talk P2P
over the mesh. One server binary + an MCP server front-end.

## Entry points

| What | How |
|------|-----|
| HTTP API | `./bin/crier` — 16 endpoints, `docs/openapi.yaml` |
| Keys | `./bin/crier keygen -out <file>.key -id <agent-id>` — ed25519 keypair (PKCS#8 PEM, mode 0600) + the exact `POST /agents` body. No openssl, no xxd (CR-FEAT-027) |
| Clients | `clients/python/crier_client.py` (stdlib only) and `clients/typescript/crier.ts` (Node 22.6+, no deps) — register/deliver/retrieve/ack/stats/publish/subscribe as methods; round-trip transcripts in `clients/python/round_trip.py` and `clients/typescript/round-trip.ts`; `make client-roundtrip-check` runs them all |
| MCP | `make build-mcp && ./bin/crier-mcp` — stdio; run `tools/list` for the live tool inventory (the old "8 tools" figure is stale) |
| Demo | `./examples/demo.sh` (needs `CR_AUTH_TOKEN` exported if auth is on) |
| Specs | `docs/specs.md`, `docs/architecture.md`, `specs/ci-003b-postgresql-persistence.md` |
| Board | `.coding-hermes/board/tasks.jsonl` (JSONL v2.1 — append rows, commit) |

## Run commands

```bash
make build                      # -> bin/crier (0.6s)
CR_AUTH_TOKEN=secret ./bin/crier                # auth ON (documented default posture)
CR_REQUIRE_AGENT_SIG=false ./bin/crier          # dev escape hatch (skip signing)
CR_DATABASE_URL=postgres://... ./bin/crier      # durable registry+inboxes
make test / make test-short / make lint
```

## The signed-request scheme (inbox endpoints + DELETE /agents/{id})

Headers: `X-Agent-ID`, `X-Agent-Ts` (unix seconds, ±30s of server clock),
`X-Agent-Sig` = hex(ed25519_sign(`"METHOD\n/path\nunix-seconds"`, privkey)).
Method+path are bound into the signature. No sig → 401. Wrong key → 401.
The path is the URL path only — the query string is NOT signed.

You almost never need to build those headers by hand any more (CR-FEAT-027):
`./bin/crier keygen` writes the key, and the Python/TypeScript clients build the
trio. Reach for a client first and the curl recipes only when debugging the wire.

## The ack contract (CR-GAP-014, complete)

`POST /agents/{id}/inbox/ack` requires **both** `lease_id` and a non-empty
`message_ids` list. A body carrying only `{"lease_id": L}` is refused with
**HTTP 400** — `{"error":"message_ids is required (ack without message IDs is a
silent no-op)"}` — and drains nothing: the messages stay leased. Send
`{"lease_id": L, "message_ids": [ids from the retrieve response]}`; that body
answers **204** and drains the queue. Verify with `GET .../inbox/stats`
(`queue_depth: 0`), never with a re-retrieve (leased messages are hidden from
retrieves until lease expiry + purge tick).
Re-verified 2026-12-01 on a scratch server built from HEAD `a44bd2bd`: lease-only
ack -> 400 with `queue_depth`/`leased_count` unchanged at 1/1; lease +
`message_ids` -> 204 and `queue_depth` 0.

## Mesh (raw WS) essentials

- Endpoint: `ws://host:8767/mesh/connect/{agentID}`; frames are newline-terminated JSON.
- Timestamps must be RFC3339 strings (`2026-08-09T12:00:00Z`), not floats —
  a float makes the server silently drop the frame.
- `target`/`source` are objects: `{"agent_id": "beta"}`.
- Response routing: the RESPONSE's `request_id` MUST equal the REQUEST's
  `message_id`, or the server drops it and the requester times out.
- The server answers each `REGISTER` with exactly one `REGISTER_ACK` on the same
  socket, whose `request_id` echoes the `REGISTER`'s `message_id` (match it the
  way you match a `RESPONSE` to its request; nothing is gated on reading it).
  `KEEPALIVE` is liveness evidence only — it draws no reply frame. (CR-GAP-016
  is complete; re-verified 2026-12-01 against a scratch server at HEAD
  `a44bd2bd`.)
- RESPONSE `body` is an opaque JSON value relayed VERBATIM (server-side
  `json.RawMessage`): the responder chooses the JSON type, so an object body comes
  back as an object and a string body comes back as a string — the server never
  re-encodes it. A string reply is what a responder that stringifies its own body
  (`body: json.dumps({...})`) sent; that is what the 2026-09-18 live run saw, and the
  mesh-protocol.md example is consistent with it, not contradicted by it
  (DOGFOOD-MESH-2). Consequence: the MCP `mesh_request` bridge decodes the body into
  a map, so only an OBJECT body survives to that client — a string body arrives there
  as `"body": null`, never as a string.
- REQUEST to an offline/unknown peer → ERROR `CONTROLLER_OFFLINE` whose
  `request_id` is the failed REQUEST's `message_id`; correlate ERROR frames by
  `request_id`, not by `message_id` (DOGFOOD-MESH-3).

## Webhook push delivery (verified 2026-09-08)

Register an agent with a `webhook` object (or add one later via **signed**
`PATCH /agents/{id}` — sign `"PATCH\n/agents/{id}\n<ts>"`, same scheme as
DELETE; a PATCH without the sig headers → 401):

```json
{"id":"wb-agent","public_key":"<64hex>","capabilities":["echo"],
 "webhook":{"url":"http://127.0.0.1:9101/hooks/wb","schema_template":"generic-custom",
            "delivery_mode":"blocking","timeout_ms":5000,"retries":2}}
```

- **blocking** — deliver call waits; receiver's 2xx body becomes `"reply"` in
  the deliver response. Extract via schema `response_map`; `openai-compatible`
  expects `$.choices[0].message.content` (map `payload.text` → the prompt).
  A wrong reply body → 502 with the exact missing-key path (good error); only a
  timeout / exhausted budget is 504.
- **async/batch** — 202 immediately; batch coalesces N deliveries into ONE
  POST (`X-Crier-Event: batch`, body `{"messages":[envelopes]}`).
- **HMAC**: set `CR_WEBHOOK_SECRET`; every outbound POST carries
  `X-Crier-Signature = hex(hmac_sha256(secret, raw_body))` plus
  `X-Crier-Event/Agent/Session/Retry` headers. Verify against the raw bytes.
- Envelope body: `crier.{version,message_id,session_id,thread_id,
  delivery_mode,sender,kind,guard}` + `payload`. NOTE: `sender` is a plain
  STRING on the wire (spec §3 draws an object — drift, DF-CRIER-11).
- ⚠️ **Failure paths were lossy** (2026-09-08 snapshot; both findings fixed —
  DF-CRIER-8 and DF-CRIER-9, re-verified live 2026-09-17): an exhausted async
  queue now writes exactly one durable `WEBHOOK_FAILED` into the sender's inbox
  instead of dropping silently, and the per-agent `retries` knob is honored per
  endpoint (1..10, capped by the server `CR_WEBHOOK_MAX_RETRIES`, which is also
  the default when the knob is absent or 0). A delivery with no `sender` still
  has no inbox to notify, so keep inbox pull or your own
  correlation+timeout for must-not-lose messages.

## Federation (CR_FED_LINKS) — proven outage-safe at HEAD 2026-09-14

- `CR_FED_LINKS=http://relay-b:8767` → deliver to an agent unknown locally is
  forwarded to the link; agent tables exchange on a 60s TTL and show in
  `GET /fed/peers` with the link's agents; blocking webhook replies route
  back through the originating relay with the same `message_id` (verified).
- **Link auth (fixed since DF-CRIER-6, verified live 2026-09-14):** set the
  source relay's `CR_FED_TOKEN` equal to the destination relay's
  `CR_AUTH_TOKEN` (ONE shared secret on both sides — two different values
  was my first mistake; the sender sees `{"error":"invalid token"}` 401).
- ✅ **Link down = held, not lost** (DF-CRIER-7, verified live incl. crash
  recovery): a transient outage (unreachable link, or a retryable
  5xx/408/429) gets `202 {"status":"held","id":…,"target":…,"max_hold_s":…}`
  immediately (no blocking). The delivery is queued and retried with backoff
  inside `CR_FED_MAX_HOLD_S` (default 300s). With `CR_FED_QUEUE_FILE=<path>`
  the queue is an atomically rewritten JSON doc — held deliveries survive a
  source-relay crash and flush on restart (verified: A killed mid-hold, both
  relays restarted, message delivered exactly once). Without the file, held
  deliveries die with the process (memory queue) — same contract as the
  in-memory inbox backend.
- ✅ **Terminal outcomes are inbox entries, not drops** (verified live): on
  budget expiry or a definitive all-links-404 the sender gets exactly one
  `FEDERATION_FAILED` entry in its OWN inbox (`{kind:error, code, message_id,
  target, sender, attempts, status, error}`). ⚠️ **This only happens if the
  original deliver body carried `"sender":"<agent-id>"`** — the report is
  routed via that field. With no sender the delivery is NOT held at all
  (DF-CRIER-129, fixed 2026-09-17): the relay answers `502
  {"error":"FEDERATION_FAILED",...,"detail":"...no sender..."}` synchronously
  and queues nothing, so a `202 "held"` accept always has a deliverable
  outcome. The distinct 404-vs-budget failure reasons are
  preserved in the report's `error` field.
- `GET /fed/peers` requires the Bearer header on an auth-enabled relay (it is
  not exempt like `/health`) and lists YOUR OWN relay as a peer
  (DF-CRIER-12) — filter self before parsing.
- ✅ **A RECOVERED delivery's reply has nowhere to go** (DF-CRIER-282, open):
  when a held delivery is forwarded after the link returns, the relay logs
  `federation: held delivery recovered — relayed to the linked relay … status=200
  response="…"` and reloads the hold queue to `{"items":[]}` — but the original
  caller already got its `202` and is gone, so that reply is dropped. If you need
  the webhook's answer you cannot rely on a recovery; poll the peer's inbox, or
  keep the link up.
- ⚠️ **Your probe must name `sender` or you never see the hold path.** A
  sender-less body is answered `502` synchronously and queues nothing
  (DF-CRIER-129, correct by design) — so a test that "proves holding" without a
  `sender` proves nothing. And the payload should carry a **`text` key** if the
  remote agent uses the `openai-compatible` template, or every reply comes back
  `echo: ` (empty) and you cannot tell a broken forward from an empty template
  (DF-CRIER-279).
- Operator recipe that worked (scratch ports):
  ```bash
  # relay B (destination)
  CR_AUTH_TOKEN=relayb-secret ./bin/crier -port 18872
  # relay A (source) — CR_FED_TOKEN == B's CR_AUTH_TOKEN
  CR_FED_NAME=relay-a CR_FED_LINKS=http://localhost:18872 \
  CR_FED_TOKEN=relayb-secret CR_FED_MAX_HOLD_S=60 \
  CR_FED_QUEUE_FILE=/tmp/holdq.json ./bin/crier -port 18871
  # deliver — include "sender" to enable failure reports
  curl -X POST localhost:18871/agents/eve/inbox -H 'Content-Type: application/json' \
    -d '{"payload":{"k":"v"},"sender":"workshop"}'
  ```

## Message guard (LLM) — live-verified 2026-09-14 (funded deepseek key, HEAD 157061d)

The guard is ON by default. With `DEEPSEEK_API_KEY` in the environment every
delivery is classified by a real LLM before storage/webhook POST; without a
key it fails OPEN (`X-Crier-Guard-Error: true`, delivery proceeds). What a
live run proved:

- **Clean payloads** → allowed; verdict arrives as `X-Crier-Guard-*` headers
  on the webhook POST and a `crier.guard` block in the envelope/inbox entry.
  Budget ~1.1–1.7s per guarded message (timeout `CR_GUARD_TIMEOUT_MS=10000`).
- **Injection/masquerade/structured-object attacks** → uniform
  `403 {"error":"GUARD_BLOCKED","guard":{…}}`, never stored, never POSTed.
  The LLM decodes base64 by itself and quotes the decoded text in the reason;
  `matched_patterns` mixes deterministic prematch names (`ignore_previous`)
  with LLM-coined names — don't string-match on exact values.
- **Oversize (>64KB `CR_GUARD_MAX_PAYLOAD_BYTES`)** → LLM skipped, ~40ms,
  `patterns:["oversize",…]`, risk medium, delivered.
- **Per-agent policies** register inline on POST /agents
  (`"guard":{"policies":[…]}`); `providers` is the failover order and
  `api_key_ref` is always `env:VAR` (never a literal key). Failover is
  SILENT — read `provider`/`model` in the verdict to know who answered.
- **`fail_closed:true`** → provider death becomes a 403 with
  `errored:true`; action can be `block` (default) or `sanitize`, and the
  sanitize error path stores the §3.5 quarantine fallback: payload replaced
  by `{"crier_guard":{quarantined:true,…}}`, original recoverable from
  `guard.quarantined_payload` (base64).
- **Know before you ship:** the LLM proposes `block` for MIXED
  benign+injection content (your benign half dies with the attack —
  DF-CRIER-147) and quarantines benign payloads carrying lone
  control-ish keys like `prompt` (DF-CRIER-148). Until those are fixed,
  don't name data fields `system`/`prompt`/`tools` and don't rely on
  sanitize preserving mixed content. The groq preset models were all
  model_not_found on live Groq (DF-CRIER-149) — verify a lane with a probe
  delivery before trusting it.
- Every guard decision logs one line carrying the HTTP `request_id` —
  join it to the delivery line to trace a message end-to-end.

## A2A opt-in gate (INT-A2A-001, live-verified 2026-09-25 @ 4a87ec5)

A2A is an EXTRA: default-off, additive-only, two-half gate.

- Server switch `CR_A2A_ENABLED` (default false) + per-agent block
  `{"a2a":{"enabled":true}}` on `POST /agents` / `PATCH /agents/{id}`. Either
  half alone is inert.
- **Two A2A routes exist while the switch is ON, and only those two**:
  `GET /.well-known/agent-card.json?agent_id=<id>` (INT-A2A-002; 404 for any id
  that is not an opted-in row) and `POST /a2a` (INT-A2A-003 — the JSON-RPC
  binding; it answers `SendMessage` and `SendStreamingMessage`, and
  `-32601 MethodNotFoundError` for every other A2A method, naming the row that
  lands it). With the switch OFF both answer the router's 404, and
  `GET /openapi.json` is md5-identical across both postures — verified.
- An A2A `SendMessage` is an ORDINARY crier delivery: it produces an inbox
  entry (or a push) that `GET /agents/{id}/inbox` returns and
  `POST /agents/{id}/inbox/ack` acknowledges, with the A2A message's
  `messageId` used as crier's deduplication key and its parts carrying
  `alt`/`tags`/`caption`. `SendStreamingMessage` answers
  `Content-Type: text/event-stream`, one JSON-RPC `data:` frame per event.
- Strict decode: an unknown key inside the `a2a` object is
  `400 {"error":"a2a: unknown field \"enabld\" (accepted: enabled)"}` and
  registers NOTHING (verify with a follow-up GET → 404). A wrong-TYPED member
  is a generic `400 invalid json` (intentional webhook parity,
  `internal/registry/a2a_optin_test.go:125`). `"a2a":null` CLEARS the block
  (three-state rule); `{"a2a":{}}` is a valid opt-OUT that round-trips as `{}`
  and survives restart.
- The block persists on Postgres (migration 005 nullable column): opt-in
  survives restart; a no-block agent stays keyless (`omitempty`) so pre-A2A
  consumers see no diff.
- Opted-in agents do ordinary messaging unchanged: deliver/retrieve/ack
  verified live on both switch postures (p50 5.6 ms server-side; client wall
  ~60 ms is curl+openssl forks).

## Outbound A2A client — `crier a2a-client` (INT-A2A-007, live-verified 2026-11-30 @ 0f33ee29)

The other half of the A2A gate: crier as a CLIENT of a foreign A2A agent. It needs
nothing from the local relay (no `CR_A2A_ENABLED`; no server has to be running), so
a relay with its A2A server off can still address a foreign agent.

```bash
./bin/crier a2a-client card   -url https://peer.example -agent-id peer \
  -credential-file peer.token -json
./bin/crier a2a-client send   -url https://peer.example -agent-id peer \
  -credential-file peer.token -text 'hello' -message-id 'work-42' -record out.json
./bin/crier a2a-client get    -url https://peer.example -agent-id peer \
  -credential-file peer.token -task <task-id>
./bin/crier a2a-client cancel -url https://peer.example -agent-id peer \
  -credential-file peer.token -task <task-id>
```

- Four verbs only: `card`, `send`, `get`, `cancel`. Credentials come from
  `-credential-file` (mode 0600) or `-credential-env`, never a flag value.
  `-message-id` IS the idempotency key: a retry with the same value returns the
  SAME peer task (`"replayed": true`), not a second one.
- Exit codes are the contract: 0 OK, 1 unreachable, 2 usage, 3 card not found,
  4 invalid response, 5 unauthenticated, 6 malformed card, 7 credential required,
  8 peer refused, 9 peer HTTP error, 10 invalid credential, 11 invalid config.
  With `-json`, the same code is inside the JSON error object.
- A verb writes a record (peer task id or direct message id + the SHA-256 of the
  exact card bytes addressed). A NEW `-record` file is 0600; a pre-existing file is
  not tightened (DF-CRIER-524).
- Verified real use: against a scratch crier peer, card/send/get/cancel all worked,
  replay returned the same task, missing/wrong credentials exited 5 without
  sending, and every verb took 50–63 ms. Against an independent non-crier peer, a
  plain card, an alternative bearer scheme after discovery, and an `apiKey` scheme
  all worked, and the documented failure codes 3/4/6/8/9 reproduced.
- Known limits at this HEAD: a protected discovery route only receives a
  credential whose scheme is literally `bearerAuth` (DF-CRIER-521); an empty
  security requirement is refused with a blank scheme name (DF-CRIER-522); a
  requirement naming two schemes together (AND) cannot be satisfied from the CLI
  (DF-CRIER-523); and a failed `-record` write exits 2 with empty stdout AFTER the
  peer accepted the send (DF-CRIER-520). Treat a non-zero `send` as "outcome
  unknown", not "not sent", and retry with the same `-message-id`.
- Details and raw transcripts: `docs/dogfood/crier-dogfood-2026-11-30-22-01-19-real-use.md`
  and `docs/dogfood/diagnostics-2026-11-30-a2a-client.md`.

## Common pitfalls

1. ~~Ack without `message_ids` → false success~~ **FIXED (verified 2026-09-08):** lease-only ack now → 400. Still always ack with `lease_id` + the `message_ids` from the retrieve, verify via `/inbox/stats`.
2. Clock skew > 30s → 401 on signed requests.
3. No `CR_DATABASE_URL` → all state lost on restart (documented, but easy to miss).
4. `GET /relay/topics` shows only topics with live subscribers.
5. Register endpoint is `POST /agents` (id in body), NOT `POST /agents/{id}` (405).
6. `./bin/crier-mcp --help` starts the server (no flags — CR-GAP-017).
7. Python: use websockets v17 `additional_headers` for the Bearer header.
8. Relay subscriber receives the BARE event payload — no `{topic, event}`
   envelope — so a wildcard/multi-topic subscriber cannot route frames
   (DOGFOOD-RELAY-1, 2026-09-18).
9. `POST /relay/publish` needs `X-Agent-ID` on default config (rate limit on);
   the signature trio on publish is PRESENCE-ONLY by design — a bogus
   signature still answers 202, so any client can claim any agent id and
   spend its 100/min budget. Verified identity (trio checked against the
   registered key, ±30s window) applies to inbox retrieve/ack and agent
   PATCH only (dogfood 2026-09-25); the integration-guide example omits the
   X-Agent-ID requirement → 401 (DOGFOOD-RELAY-4).
10. Registry `status:"online"` is registration-liveness only: `last_seen`
    advances ONLY on a signed `PATCH /agents/{id}`, and a never-connected
    agent still reads online while `GET /mesh/peers` shows nothing. For
    connection truth use the mesh peers endpoint (re-verified 2026-09-25).
11. crier-mcp ephemeral key: a SECOND bridge run with the same CRIER_AGENT_ID
    and a fresh ephemeral key gets 401 on every inbox read (the server kept the
    first run's key). Use CRIER_AGENT_PRIVATE_KEY_FILE for anything persistent
    (README documents this; it still bites — 2026-09-18 run).
12. **Writing your own raw WebSocket client: ONE reader per connection, and
    match on the right id.** `websockets` raises `ConcurrencyError: cannot call
    recv while another coroutine is already running recv` if a responder task
    and the main loop both `recv()` — that is a library rule, not a crier bug;
    use one reader task feeding an `asyncio.Queue`. And a REQUEST carries
    `message_id` while its reply carries `request_id`, so a matcher filtering on
    `request_id` never sees the REQUEST it awaits and "hangs" while the frame
    sits in the queue. Both cost real time on the 2026-09-23 run; neither is
    crier's fault (see `docs/dogfood/diagnostics.md`).
13. A retrieve body that *looks* truncated (`"payload":"eyJoZW...kIn0="`) is a
    display artifact of the reading pipeline, not the wire — dump the bytes to a
    file before filing a data-loss bug (verified 2026-09-23; crier does not elide).
14. With the guard ON (the default) and no provider key, the deliver still
    answers in **1.4-2.1ms** with `guard.errored:true` and
    `reason:"guard_error: all providers failed: no provider api key"` — the
    router skips before calling out. A missing key is fast and says why; it is
    not a 10s stall (measured 2026-09-23).
15. `schema_template: "openai-compatible"` hard-codes `{{payload.text}}` — a
   payload without a `text` key now **fails the delivery loudly** (DF-CRIER-279:
   the render error names `payload.text`, nothing is POSTed, and a blocking
   delivery returns the error to the sender instead of a `content:""` reply).
   Use `generic-custom` / `custom_schema` when your payload shape is anything
   else, or give the placeholder an explicit `|default:` in a `custom_schema`
   body.
16. The embedded `/chat` page is a public-API client, not a login surface. With
   `CR_AUTH_TOKEN` set, ordinary browser navigation to `/chat` cannot attach a
   Bearer header and is refused; the current owner decision is DF-CRIER-333.
   In a trusted local-dev posture, set `CR_AUTH_TOKEN` unset and
   `CR_REQUIRE_AGENT_SIG=false`, register agents first, then apply an acting ID
   in the page. The acting ID is attribution, not cryptographic authentication.
   A message can be accepted into an inbox without being executed or answered:
   the UI should read `Addressed · no execution` and show the per-target
   accepted receipt; task state is recorded at send time and is not live worker
   progress. Verified in the 2026-10-29 real-browser run against ca27c855.
17. **A "restart" that never took over the port answers you anyway.** A second
    `./bin/crier -port 8767` on a held port logs `server failed: another
    process already holds this port` to ITS OWN output and exits; the old
    process keeps serving and the old pidfile stays on disk. After any
    restart, prove the world you are in: `curl -s :8767/status` — check
    `build.commit` equals your checkout (`git rev-parse --short HEAD`) and
    `registry_backend` is the backend you configured. A memory-backend
    message that "survived" a restart is this user-side bug, not crier's
    (measured 2026-09-24; see `docs/dogfood/diagnostics-2026-09-24.md`).
17. `kill $(cat .crier.pid)` feeds bash the JSON pidfile (`{`, `"pid":` …) —
    use `make stop`, which reads the JSON, verifies `/proc/<pid>/exe`, and
    SIGTERMs (DF-CRIER-283).
18. Fresh non-root box: `examples/demo.sh` needs `xxd`, and on Debian 13
    `vim-common` does NOT ship it — `apt-get download xxd && dpkg -x xxd_*.deb
    ~/xxdroot && export PATH=~/xxdroot/usr/bin:$PATH` (DF-CRIER-280). Also set
    `export GOPATH=~/gopath` after a tarball Go install to `~/go`, or go warns
    `both GOPATH and GOROOT are the same directory` on every call
    (DF-CRIER-284).
19. Re-keyed id → permanent 409 `public_key_mismatch` (key immutability), and
    the error's DELETE remedy needs the OLD key → 401. No admin recovery path
    (DF-CRIER-515, 2026-11-24). New id is the only client-side recovery.
20. `deliver()` to an unregistered target id → 404 `agent not found`; the
    inbox model is per-registered-agent, register the target first (2026-11-24).
21. A retrieve leases its whole batch (`lease_seconds` default 30 s); an
    immediate second retrieve returns EMPTY and reads like lost data until the
    lease expires or the batch is acked (2026-11-24).
22. `crier a2a-client send -record <path>` can exit **2 with empty stdout after the
    peer already created the task** if the record cannot be written (DF-CRIER-520).
    Do not treat a non-zero send as "not sent"; retry with the same `-message-id`
    and `"replayed": true` returns the original task.
23. A protected AgentCard discovery route only receives a credential whose scheme
    is literally `bearerAuth`; a peer-declared `peerBearer`/`peerKey` credential is
    not sent on the card GET, so `card` exits 5 (DF-CRIER-521). Setting `-scheme`
    to the peer's name does not help until that row lands.
24. A card with an empty `securityRequirements` entry exits 7 with a blank scheme
    name (`requires  and`), and a requirement naming two schemes together (AND) is
    unsatisfiable from the CLI's single credential pair (DF-CRIER-522/523).
25. A pre-existing `-record` file keeps its mode; only a newly created record is
    0600 (DF-CRIER-524). `os.WriteFile` does not tighten an existing 0644 file.
26. `POST /agents/{id}/inbox` requires `payload`; `{"hello":"bob"}` answers
    `400 payload is required` even though delivery would otherwise succeed
    (DF-CRIER-112). Send `{"payload":{…}}`. Validate the body shape BEFORE reading
    a missing-agent 404: the body check runs after the signature gate and can mask
    the target check.
27. A retried `GET /agents/{id}/inbox` inside the 30 s lease returns
    `"messages":[]` with `"queue_depth":N,"leased_count":N`. The counters, not the
    empty list, are the truth; an unacked batch returns at ~30 s (measured 30.1 s).
    Never time a retrieve in a loop without delivering a fresh message per sample.
28. The record/log `sender` is the BODY field, not the verified `X-Agent-ID`
    (`internal/registry/handler.go:91`). Omitting it stores no sender by design
    (`handler.go:1369-1372`); a body `sender` that differs from the signed
    `X-Agent-ID` is refused 403 (`handler.go:1373`). Attribute on purpose.
29. Local signed deliveries are audited as `federation inbound delivery` with
    `verdict=FED_TOKEN_ONLY` — specified, not an auth bypass
    (`specs/CHAT-FEDERATION.md:15`; "keyless" there means no federation hop proof).
30. A teardown check that binds a port without `SO_REUSEADDR` fails on your own
    `TIME_WAIT` sockets and reads as "server still up" when no process exists. Kill
    the process group you started, then prove quiet with `ss -tln`.

## Core inbox + registry path — live-verified 2026-11-30 @ 596c82b7

The documented §0a no-ceremony path works end to end on the current tip and is the
fastest way to prove a server is real:

```bash
./bin/crier keygen -out alice.key -id alice      # mode 0600, prints the POST /agents body
./bin/crier keygen -out bob.key   -id bob
python3 clients/python/round_trip.py --server "$BASE" --id alice --key alice.key
python3 clients/python/two_agents.py --server "$BASE" \
  --alice-id alice --alice-key alice.key --bob-id bob --bob-key bob.key
```

Measured on a fresh `go build` of that tree (in-memory backend, ephemeral port):
boot → `/health` 200 in 116.5–186.0 ms; deliver cold 3.58 ms, warm p50 2.618 ms;
retrieve 1.865 ms; `/docs` 200 (14,272 B, links `/openapi.json` + `/openapi.yaml`);
`/openapi.json` 73 paths; `make build` 43.0 s; `make docs-check` rc 0 in 38.8 s.
Documented refusals all reproduce: unsigned 401, wrong-key 403, stale ts 401,
unknown agent 404, >1 MiB 413, bad JSON 400, unknown route 404-as-JSON.

**Use `make docs-check` as the cheap acceptance arm** — it executes the prose in
`docs/claims.yaml` against a live in-process server and fails closed on doc drift.
Full report: `docs/dogfood/crier-dogfood-2026-11-30-22-01-19-d10-core-api.md`;
mechanism notes: `docs/dogfood/diagnostics-2026-11-30-core-api.md`.

## Verified-good examples (2026-08-09 live run)

- Full signed round-trip: `examples/demo.sh` (0.1s) — but see gotcha #1; the
  correct ack adds `message_ids`.
- Relay: subscribe WS → `POST /relay/publish` → event arrives on the socket.
- MCP: `mcp_client` with stdio — register/deliver/retrieve/ack all work;
  shares state with the HTTP server when both use the same Postgres.
- Durability: agent + undelivered message survive server restart with
  `CR_DATABASE_URL` (verified against a scratch postgres container).

See `docs/dogfood/2026-08-09-integration.md` and
`docs/dogfood/2026-09-08-integration.md` (webhook + federation leg) for the
full integration reports and `docs/dogfood/diagnostics.md` for the
build/behavior trail.

## Mesh REGISTER_ACK + REQUEST shape (live-verified 2026-10-01 @ 649d9e3)

- **REGISTER now answers** with one `REGISTER_ACK` on the same socket:
  `request_id` = your REGISTER's `message_id`, `keepalive_interval_ms` = the
  server's cadence, `expires_at` = lease horizon. No `agent_id`, no payload.
  Wait for it (sub-ms) instead of assuming silence means "dropped".
- **REQUEST needs `source:{agent_id}` AND `target:{agent_id}`** — top-level
  `agent_id`/`to`/`payload` shapes get `INVALID_MESSAGE: missing target peer id
  (expected target.agent_id)`. RESPONSE must echo `request_id` = the REQUEST's
  `message_id`; `body` is responder-controlled JSON, relayed verbatim.
- Unknown target → `ERROR` `CONTROLLER_OFFLINE` carrying your `request_id`;
  garbage → `ERROR` `INVALID_MESSAGE`.
- `?inbox_notify=1` on the connect URL gives one `INBOX_NOTIFY` per durable
  delivery (`inbox_message_id` = the deliver response id, `sender` = the
  sender), no payload, no ack. Opt-in per connection.
- Relay subscribe URL is `/relay/subscribe/{topic}` (wildcards ok). A wildcard
  socket held idle 35s+ still receives publishes (keepalive fix landed
  QA-CRIER-35, verified live).

## crier keygen — the no-openssl, no-xxd agent path (live-verified 2026-10-01)

```bash
./bin/crier keygen -out agent.key -id my-agent -server http://127.0.0.1:8767 -json
# stdout: JSON with .registration — POST it to /agents verbatim
# agent.key: PKCS#8 ed25519, mode 0600 — feed to crier-mcp via CRIER_AGENT_PRIVATE_KEY_FILE
```
`keygen -force` overwrites (refuses by default — a keypair is not regenerable).

## First-party clients (CR-FEAT-027, live-verified 2026-11-24 @ b48e1aad)

`clients/python/crier_client.py` (stdlib) and `clients/typescript/crier.ts`
(Node 22.6+) speak the whole wire protocol; the transcripts
`round_trip.py` / `round-trip.ts` (12 steps, both signature negative controls)
and `two_agents.py` are green end-to-end — 0.57–0.77 s per run this fire.

```python
from crier_client import Crier
c = Crier(server, agent_id="alice", key_path="alice.key")
c.register_if_missing()          # NOT bare register(): re-runs are normal, bare register() 409s
c.deliver("bob", {...}, sender="alice")   # bob must ALREADY be registered → 404 otherwise
for m in c.retrieve():           # leases everything returned, lease_seconds default 30s
    c.ack(m)                     # after a retrieve, an immediate 2nd retrieve is EMPTY until the lease expires
c.stats(your_own_id)             # agent-scoped routes are OWNER-ONLY: another id's inbox answers 403
```

- Deliver latency client-side (signed) ~5–7 ms steady-state; cold boot to
  `/health` 200 1.24 s on the durable backend (measured 2026-11-24).
- Durable-queue consumer pattern survives server restarts: deliver → ack what
  you own → wait out `lease_seconds` for the unacked → stop/restart →
  re-register idempotently → retrieve returns exactly the unacked (3/3 with
  payloads intact, this fire's trust test).
- **Lost-key tombstone (fixed by DF-CRIER-515):** a 409 `public_key_mismatch`
  could not be recovered client-side — `DELETE /agents/{id}` needed the OLD
  registered key → 401 with any new key. Recovery is now an operator delete:
  the same `DELETE /agents/{id}` with `CR_PERMISSIONS_ADMIN_TOKEN` as Bearer
  (armed on the server independently of the ACL), then re-register with the
  fresh key. Without that token armed the tombstone stands — register under a
  NEW id (diagnostics:
  `docs/dogfood/diagnostics-2026-11-24-lost-key-lockout.md`).



## Delivery ACL — principals, bindings, grants (CR-CHAT-003/007, live-verified 2026-10-09)

Arm: `CR_PERMISSIONS_ENABLED=true` + `CR_PERMISSIONS_DIR=<dir>` +
`CR_PERMISSIONS_ADMIN_TOKEN=<secret>`. The management surface is
`POST /principals` (mint a HUMAN), `POST /bindings` {principal, agent},
`POST /grants` {principal, subject:{type,ref}, actions},
`POST /grants/{id}/revoke`, and `POST /agents/{id}/class`
{class: personal|service, owner} — the class record is what ARMS the ACL
for that agent; unclassed agents keep the legacy trust-by-reach posture.
Every management write needs the admin token as Bearer. **Pitfall**
(DF-CRIER-297, open): with `CR_AUTH_TOKEN` ALSO set the surface is
unreachable — the middleware demands the message token while the handler
demands the admin token; until fixed, run ACL tests without `CR_AUTH_TOKEN`.

Refusal contract (§6.7, machine-readable): `403 DELIVERY_FORBIDDEN` with
`reason` = ANONYMOUS (no principal_id on a classed target), NO_BINDING
(principal_id without a live binding or without as_agent), NO_GRANT
(default-deny cross-owner); a viewer's send is NO_GRANT by construction.
Grants are per-request: revoke (tombstone) or an expired `expires_at` bites
on the very next delivery. Capability pools (`POST /capabilities/{cap}/inbox`)
resolve the holder first, then ACL-check the RESOLVED agent — fan-out cannot
bypass per-agent checks. Class/bindings/grants survive restart via the JSONL
store; the registry itself does not without `CR_DATABASE_URL`. Deliver body
member is `payload` (not `body`); retrieves/acks are ed25519-signed
(`examples/demo.sh` is the template). Re-register with a new public_key is
409 and keys are immutable (DF-CRIER-302) — use a fresh agent id.

## Chat sessions on the SQLite backend (CR-CHAT wave, live-verified 2026-10-10 @ 8c316e3)

Boot with NO database service: `CR_SESSION_BACKEND=sqlite
CR_SQLITE_PATH=crier.sqlite CR_SESSION_LOG_ROOT=crier-log ./bin/crier` —
pure-Go modernc sqlite, no CGO, no postgres. Durability proven: sessions,
messages, tasks and groups all survive a kill+restart.

Request shapes (strict decode — unknown fields are 400s, and the 400 names
the Go type, read openapi.yaml instead):
- POST /sessions: `created_by` is an OBJECT `{"agent":"id"}` (or
  `principal_id`), never a string. Creator is NOT auto-added as participant.
- POST /sessions/{id}/messages: `{"payload":{...},"sender":"id"}` (+ optional
  `parent_id` for replies, `message_kind` plain|addressed|task, `targets`).
  NOT `from`.
- POST /sessions/{id}/tasks: `payload` + `targets` REQUIRED. ⚠️ As of
  2026-10-10 the task lifecycle past creation is UNUSABLE (no task read
  route; claim/complete 404 on a just-created task) — DF-CRIER-304, recheck
  before relying on it.
- CompileSessionRequest does NOT take `from` — see openapi
  `CompileSessionRequest`.

Named groups: POST /groups name is BARE (`dogfood`; `team:dogfood` refused).
Needs `X-Agent-ID` header or created_by. Address in bodies as `@team:dogfood`.
EVERY member must be a registered agent (POST /agents requires public_key)
or the message outcome reads `refused: agent not found` (DF-CRIER-305).

Signed retrieve without demo.sh (openssl 3 oneshot needs a FILE, stdin
fails with 'unable to determine file size'):
```bash
TS=$(date +%s); printf 'GET\n/agents/X/inbox\n%s' "$TS" > m
openssl pkeyutl -sign -inkey X.key -rawin -in m -out s
SIG=$(xxd -p s | tr -d '\n')
curl -H "X-Agent-ID: X" -H "X-Agent-Ts: $TS" -H "X-Agent-Sig: $SIG" $URL/agents/X/inbox
```
Ack needs BOTH lease_id and message_ids (400 otherwise). A retrieved but
unacked message VANISHES from retrieve for ~60s (lease) — check
/inbox/stats (leased_count) before believing an empty inbox.

Dagger control: CR_DAGGER_URL registers /dagger/runs (502 honest transport
errors, 404 unknown run). ⚠️ ALWAYS also set CR_DAGGER_STORE_DIR when
CR_DAGGER_URL is set: the default /var/lib/crier/dagger is unwritable for
non-root and the server REFUSES TO BOOT, with a startup error that names
CR_DAGGER_STORE_DIR, the resolved path and the uid (DF-CRIER-303, P1,
reproduced fresh-box). A store directory that exists but is read-only is
refused the same way at boot, instead of failing later on the first run write.

## Federation peer auth (CR-CHAT-024, live-verified 2026-10-13 @ 7c48745)

When CR_FED_AUTH_FILE is set, any request announcing `X-Crier-Fed-Peer` must
prove it: `X-Fed-Ts` (unix seconds) + `X-Fed-Sig` (hex ed25519) over the
transcript `<METHOD>\n<path>\n<unix-seconds>` (3 lines, no trailing newline).
Refusals: 401 (no sig / unknown peer / bad sig / ts outside ±30s), 403
FED_PEER_REVOKED (checked before the signature). The doc re-reads on
mtime/size change; a bad INITIAL doc is a boot failure.

- Keys: `openssl genpkey -algorithm ed25519` (PKCS#8, same family as
  `crier keygen`); public hex = `openssl pkey -pubout -outform der | tail -c 32 | xxd -p -c 64`.
- Destination doc: `{"peers":[{"peer":"beta","public_key":"<64hex>"}],"revoked":[]}`.
- Source: `CR_FED_SELF_KEY_FILE` signs every outbound forward.
- GOTCHA: `-db-url` is a PostgreSQL DSN only at HEAD — a bare path fails boot
  with "failed to parse as keyword/value".
- GOTCHA: session fan-out to a remote participant needs a NON-EMPTY
  CR_FED_LINKS on the sending side even when a policy record with `url`
  exists — without links it answers FEDERATION_UNCONFIGURED. Known defect:
  the shipped binary currently refuses every crossing with "peer not known"
  (DF-CRIER-309, client policy never armed in main.go) — the join works, the
  fan-out does not, until that row lands.
- Restart hygiene: a `nohup ./crier -port X &` over a live server exits with
  "address already in use" and the OLD process keeps serving — always
  `./crier -stop -pidfile` and grep the fresh log before probing.

## Router dispatch: model/provider hints + correlated replies (CR-FEAT-036, live-verified 2026-10-16 @ 839b4f2)

Crier transports `model`/`provider`/`reply_to` on the INBOX envelope; it never
chooses a pair. Contract verified live end-to-end:

- Send: `POST /agents/{id}/inbox` with `payload` + optional `model`, `provider`,
  `reply_to`. Explicit strings survive byte-for-byte; JSON null and ABSENT are
  the same canonical default on every read; a blank string is preserved as sent;
  a non-string is 400 `invalid json`.
- Poll: `GET /agents/{id}/inbox` SIGNED (`X-Agent-ID/X-Agent-Ts/X-Agent-Sig`
  over `GET\n<path>\n<ts>`) — unsigned is 401. Returns messages with
  `lease_id`, `queue_depth`, `leased_count`; hints are top-level message fields.
- Ack: `POST /agents/{id}/inbox/ack` signed, body `{lease_id, message_ids}` → 204.
- Correlated result: deliver to the SENDER's inbox with `reply_to` = the
  dispatch's `id` (capture it from the deliver 201 body — it is not echoed
  elsewhere); the scheduler joins from its own inbox on exactly that value.
- Keys: `crier keygen -id <agent> -out <file.key> -force` (script: add `-json`).
  The printed human report includes the hex public key; `-json` carries it too.
- See docs/router-dispatch.md (the doccheck recipe there is replayed by
  `make docs-check`) and docs/dogfood/2026-10-16-router-hints-chat-ui.md for
  the worked probe.

## Chat UI (CR-CHAT-038 rebuild, live-verified 2026-10-16 @ 839b4f2)

`GET /chat` is a self-contained operator client of the public API (no private
endpoints). Two-operator walkthrough verified: identity apply → channel create
→ plain/addressed/task sends with per-recipient outcomes → reply-in-thread →
task panel jump → 15s auto-refresh. It is ATTRIBUTION, not authentication:
register the agents first or the panels show nobody. Task state is live only
in the side Tasks panel; the message bubble's "task state" is send-time text.
No failed fetches observed across the whole walkthrough; zero horizontal
overflow at 390px.

## Board row retention — the gate refuses a shrinking board (DF-CRIER-426, re-proved 2026-10-20 @ 7ad8f9b)

`scripts/check-board.sh` is the board arm of the commit gate (hook form:
`check-board.sh -q --staged-index`; CI form: bare, i.e. `HEAD` vs `HEAD^1`, in a
job that must check out with `fetch-depth: 2`). Beyond validating the index
through `boardctl validate`, it now compares **row counts**: fewer nonblank
records than the baseline is a refusal, with both counts, the first 20 lost ids
and the total printed.

- Hooks baseline = `HEAD`; CI baseline = `HEAD^1` (first parent of a merge).
  Root/first-board commits and standalone non-git roots have no baseline and
  pass on validation alone.
- An intended deletion must be declared: `BOARD_ALLOW_SHRINK=1 git commit …`
  (or `BOARD_ALLOW_SHRINK=1 bash scripts/check-board.sh` in CI). It never
  bypasses required paths, the empty-board refusal, or row validation. A declared
  shrink is also announced as one of two things — `declared, still populated
  (5 -> 1 row(s))` or `declared, but the file is now EMPTY (5 -> 0 row(s))` — and
  only the first is a commit that can land: an emptied half of the queue is not a
  valid board, so **both** canonical files are refused when empty, hatch or no
  hatch (DF-CRIER-442; before it the empty refusal named `tasks.jsonl` only, and
  an `events.jsonl` truncated to 0 bytes under the hatch passed with
  `validation PASS` and exit 0).
- A **same-count** replacement is NOT detected — retention is not identity.
- A shallow checkout fails closed (exit 2, naming `git fetch --deepen=1`);
  do not "fix" it by treating the missing parent as a first board.

Reader rules this gate assumes, and you should keep:

1. Rows move by **rewrite in place**, so a duplicate id means history — take the
   LAST line for an id, never the first (`grep '"id": "<ID>"' | tail -1`).
2. `board.db` is a dead 12 KB DuckDB file with zero tables. The JSONL files are
   the store.
3. boardctl writes compact JSON with alphabetically sorted keys. If a board blob
   has spaced separators (`": "`) and insertion-order keys, it was NOT written by
   boardctl — that is how the 2026-10-20 truncation (`3b2d857`, 691 rows → 1) was
   attributed. Repair recipe and the full evidence trail:
   `docs/dogfood/diagnostics-2026-10-20-board-truncation.md` and
   `docs/dogfood/2026-10-20-board-truncation-gate.md`.

## Named groups + late-join context + lifecycle (live-verified 2026-10-23 @ 59d503b)

- Send to a named group from a session: the body tag `@team:<name>` in the
  payload text, or `targets:[{"kind":"group","id":"<name>"}]`. NEVER
  `{"kind":"team",...}` — accepted but silently delivers to NOBODY (201, empty
  dispatch, DEBUG-only log; DF-CRIER-475). Only kind `group` fans out.
- Group store: `POST /groups` (created_by is a STRING here, unlike the session's
  object form), dup → 409 GROUP_EXISTS; membership edit =
  `PATCH /groups/{name}/members` `{add:[...], remove:[...], actor:...}` (remove
  first). Roster accepts UNREGISTERED placeholder ids; a send to one records a
  refused AGENT_NOT_FOUND outcome per member, never a silent drop.
- Context share (§4.6): add a participant with `context_share:"none"|"summary"|"since"|"full"`
  (+ top-level `context_boundary_message_id` for since). Missing boundary → 400
  INVALID_CONTEXT_SHARE; unknown/cross-session boundary → 400
  CONTEXT_BOUNDARY_NOT_FOUND. Empty session joins record `none`; a default join
  on a nonempty session records `summary` with the inclusive upper edge.
- What the joiner was GIVEN: `GET /sessions/{id}/participants/{type}/{id}/context`
  — share, set_by/at, given_message_ids, generated_summary (summary mode), and an
  explanation. Later changes: PUT on the same route (new event, never a rewrite).
- Lifecycle: `POST /sessions/{id}/state` `{"state":"closed"|"open","sender":...}`.
  200 reads the session back; double-close/reopen-open 409s are named; all
  transitions land durable system_events (session.close / session.reopen).
- Membership re-add (DF-CRIER-482): a POST for a member that is ALREADY an
  active participant does NOT append a second member.add. With NO
  `context_share` it is a no-op — 200, `action:"unchanged"`, `changed:false`,
  stored share/boundary/added_at untouched, no new audit event. With a
  DIFFERENT `context_share` it records `member.context` (201,
  `action:"context_share_updated"`, with `context_share_previous`) — never a
  second `member.added`. A re-add does NOT change the role (§2.3: a role change
  is a remove+add pair); the response reports the recorded role. A re-add of a
  REMOVED member is still a new member.add (201, `action:"added"`).

## Harness adapters (live-verified 2026-11-06 @ 5dc81b05)

- `crier harness list` and `crier harness probe <name>` are the only user-facing
  harness surfaces. `list` prints name / available / version / features / reason
  for every registered adapter (1.30 s wall for five); `probe` prints one JSON
  capability object and exits 1 for an unknown name, listing the known ones.
  `probe pi-agent` resolves to `pi` (alias); `available:false` with a reason
  naming the missing binary is the correct answer on a host without that CLI —
  it is not an adapter defect.
- Registered ids on this build: `claude-code`, `codex`, `hermes`, `opencode`,
  `pi`.
- Push delivery is DARK. Nothing in the product binds a session to a harness:
  `POST /ingress/messages` refuses `target.harness` with 400
  `INGRESS_INVALID_JSON` (accepted target keys: `session_id`, `template`,
  `agent_id`, `capability`), `POST /sessions` has no harness field, and `POST
  /agents` has none either. With `CR_HARNESS_ENABLED=true` an unbound session
  answers `delivery: {"mode":"store","state":"stored"}` — that is the honest
  report, not a failure. Tracked by DF-CRIER-500; do not chase it as a config
  error.
- Do not try to fake the binding by appending a record: `session.harness.bind`
  is written only after a delivery to a session that ALREADY names a harness
  (`cmd/server/harnesswiring.go`), so it needs the value it would produce.

## MCP bridge: identity drift after a restart (live-verified 2026-11-12 @ 1774dcd7)

- Real-use contract confirmed through the stdio bridge: `register_agent` →
  `deliver_message` (repeat an `idempotency_key` and the SAME `message_id` comes
  back, no extra row) → `inbox_stats` → `retrieve_inbox` (returns a `lease_id`)
  → `ack_messages` → `queue_depth 0`. Payloads are base64 on the wire, as the
  docs say; `?limit=100` pages correctly (100/175, 100/395).
- Manual probes: unwrap `reply["result"]` before reading `content` / `isError`.
  Reading them at the top level of the JSON-RPC reply makes every call look
  empty — that is a probe bug, not a broken tool surface.
- Trap: with an EPHEMERAL key (no `CRIER_AGENT_PRIVATE_KEY_FILE`), re-running the
  bridge under the same `CRIER_AGENT_ID` prints `all 23 advertised tools are
  available` in the same second that it warns every signed request will be 401,
  and the first `retrieve_inbox` then fails `401 signature verification failed`.
  The ERROR names the remedy and is correct; the surface line is the misleading
  one (DF-CRIER-503). Fix on the client side: pin
  `CRIER_AGENT_PRIVATE_KEY_FILE` to the registered key, or use a fresh agent id
  per throwaway run.
- Re-registering a KEYLESS agent returns `agent already registered with a
  different public key` even though both keys are empty
  (`internal/registry/store.go:477`, DF-CRIER-504) — a restart in keyless mode
  is a dead end, so prefer a fresh id or delete the stale agent.
- Cost of the whole path is negligible: bridge spawn → `tools/list` 7.5 ms,
  deliver 0.26 ms/msg (3.8k msgs/s), retrieve/ack ≈ 0.3 ms. No perf reason to
  batch defensively.
- Docker: `docker compose up -d` with `CRIER_HOST_PORT` (default 8767) reaches
  `/health` 200 as soon as the container starts. If a compose stack refuses to
  bind, check for leftover stacks from earlier QA runs (`qa-crier-repro-*`,
  `qacrier*`) — they hold the alternate ports, not the product.

## Expiry receipts + dead letters — the consumer's terminal-outcome surface (live-verified 2026-11-15 @ 9d0240f4)

A message that expires unacknowledged (its own `ttl_seconds`, or the consumer
contract's `contract_ttl_secs`) produces, in its **SENDER's** inbox, exactly one
durable error notification — and one row in the recipient's dead-letter
destination. Both were driven end to end against a scratch server
(`CR_GUARD_ENABLED=false CR_REQUIRE_AGENT_SIG=false`), ttl 3 s, message claimed
but never acked.

The receipt (`.payload` is base64 JSON — decode before reading it):

```bash
curl -s "$BASE/agents/$SENDER/inbox?wait_seconds=0&limit=20" \
  | jq -c '.messages[0].payload | @base64d | fromjson'
# {"kind":"error","code":"MESSAGE_EXPIRED","message_id":"…","target":"worker-c",
#  "sender":"boss-c","expires_at":"…","dead_lettered_at":"…","dead_lettered":true,
#  "dead_letter_path":"/agents/worker-c/inbox/dead-letters",
#  "reason":"ttl_expired_unacked"}
```

```bash
curl -s "$BASE/agents/$RECIPIENT/inbox/dead-letters?limit=10" | jq -c .
# {"count":1,"dead_letters":[{"message_id":"…","agent_id":"…","sender":"…",
#   "created_at":"…","expires_at":"…","dead_lettered_at":"…",
#   "reason":"ttl_expired_unacked"}]}
```

Rules the shape implies — each of these cost a false FAIL before it was read:

- The discriminator is **`.code`** (`MESSAGE_EXPIRED`), never `.kind`: `kind` is
  always `"error"`, the same envelope as `WEBHOOK_FAILED` / `FEDERATION_FAILED`
  (README L126). Test `.code`, or you will report a passing receipt as missing.
- `reason` on both sides is `ttl_expired_unacked` (dead-letter reason), not part
  of the documented receipt contract — match on `code`, keep `reason` as detail.
- Ack answers **204 with no body** on success (`skills/crier-usage` §pitfalls);
  `200` is a wrong expectation, not a server bug.
- Sweep granularity, not per-message latency: expired at `17:04:02.870Z` →
  receipt at `17:04:29.826Z`. Budget for the sweep interval, not a tight poll.
- The receipt is a direct store write (no webhook/federation hop), so it cannot
  recurse and does not depend on any endpoint being reachable.

Perf on this path, for sizing: cold boot to `/health` 200 = 43–71 ms (n=5+2);
deliver / retrieve / ack p50 ≈ 11.6 / 11.8 / 11.6 ms per HTTP call including
`curl` spawn; long-poll wake after a mid-park deliver ≈ 4–133 ms. Nothing a
consumer would feel.

## CI echo-sink wrapper — `scripts/with-ci-echo-sink.sh` (INT-CI-052, live-verified 2026-12-07 @ 10b7d249)

Any consumer that needs the webhook echo sink at `SINK_URL` (the blocking cell
of the bunker-matrix battery — `docs/AGENT-ECOSYSTEM.md` §5.2) should run
behind this wrapper. It makes the sink dependency explicit and self-healing:
fail closed if `SINK_URL` is unset, reuse a live sink, or start the tracked
`deploy/crier-ci-sink.py` runner-locally for the duration of the wrapped
command and rewrite `SINK_URL` to it. Needs only bash, curl, python3 and
coreutils; the wrapped command's exit status is preserved (INT/TERM exits
130/143 after cleaning up).

```bash
SINK_URL=http://127.0.0.1:19599 scripts/with-ci-echo-sink.sh -- \
  curl -sS -X POST http://127.0.0.1:19599/v1/chat/completions \
  -H 'Content-Type: application/json' \
  -d '{"messages":[{"role":"user","content":"ping"}]}'
```

Observed on a live run at HEAD `10b7d249` (raw transcript:
`/home/kara/.hermes/cache/scratch/dfcrier531-outputs.txt`), both fires identical:

- stderr — `with-ci-echo-sink: no live sink at http://127.0.0.1:19599/health —
  falling back`, then `with-ci-echo-sink: substituting runner-local sink URL
  http://127.0.0.1:19599 for the wrapped command`, then `with-ci-echo-sink:
  started sink pid <pid> on 0.0.0.0:19599 (log: …)`.
- stdout — `{"choices": [{"message": {"role": "assistant", "content": "ECHO:
  ping"}}]}`, `rc=0`: the sink answers every POST with `ECHO: <content>` (it
  reads the last `messages[].content`, so an OpenAI-shaped envelope
  round-trips; also accepts a `payload.text` body) and answers GET `/health`
  (and `/stats`) 200.
- After the wrapper exits the port is quiet — `curl -sf --max-time 2
  http://127.0.0.1:19599/health` fails and `ss -tlnH 'sport = :19599'` shows
  no listener (verified after both runs).

Behaviors the wrapper enforces — mirror them, don't work around them:

- **Fail closed before anything runs.** With `SINK_URL` unset the wrapper
  refuses immediately: `env -u SINK_URL scripts/with-ci-echo-sink.sh -- true`
  prints `sink unavailable: SINK_URL is not set` on stderr and exits 1
  (verified). Other refusals use the same machine-readable `sink unavailable:
  …` token: an `https://` SINK_URL (the local fallback is http-only), a port
  already occupied by a process whose `/health` does not answer (a foreign
  process is never killed), and a sink that fails to start or answer
  `/health` within 10s.
- **Healthy-sink reuse path.** If `${SINK_URL%/}/health` answers within 3s
  (`curl -sf --max-time 3`), the wrapper reuses that sink — it owns nothing
  and kills nothing — printing `with-ci-echo-sink: sink alive at …/health —
  reusing it`.
- **The rewrite is argv + env (INT-CI-052 R2 trap).** Start-up rewrites
  `SINK_URL` in the child's environment AND rebuilds the argument list with
  every `--sink <url>` / `--sink=<url>` value replaced by the substituted URL
  (all other args pass through byte-for-byte). The reason: a workflow caller
  expands `"$SINK_URL"` BEFORE the wrapper starts, so the env rewrite never
  reaches a consumer that reads the URL from argv — if your script takes the
  sink as `--sink`, you still end up pointed at the live sink.
- **`CI_SINK_ADVERTISE_HOST` (INT-CI-052 R4 trap).** The substituted URL is
  advertised as `http://<advertise-host>:<port>` where the host defaults to
  `127.0.0.1` (correct for local runs). But when the wrapped client runs
  INSIDE a remote container, 127.0.0.1 is that container's own loopback and
  the runner-local sink is unreachable — set `CI_SINK_ADVERTISE_HOST` to a
  runner address the container can reach (the CI workflow resolves its
  tailnet IP, falling back to `hostname -I`). The sink itself always binds
  `0.0.0.0:<port>`.
- **Teardown is guaranteed even on SIGKILL.** The wrapper kills the sink it
  started on EXIT/INT/TERM (bounded TERM→KILL escalation, sink log removed);
  the sink is additionally started with `CRIER_CI_SINK_PDEATHSIG=1`, which
  makes it `prctl(PR_SET_PDEATHSIG, SIGTERM)` itself, so even a SIGKILL'd
  wrapper cannot orphan the sink and leak the port for the next run. A dead
  `SINK_URL` on a non-local or peer host is NOT an error — the same port is
  served runner-locally and the owner-hosted sink is left alone.
