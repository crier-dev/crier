# Crier — Agent-to-Agent Message Bus

[![Go Version](https://img.shields.io/badge/Go-1.26.11%2B-00ADD8?logo=go)](https://go.dev)
[![CI](https://github.com/crier-dev/crier/actions/workflows/ci.yml/badge.svg)](https://github.com/crier-dev/crier/actions/workflows/ci.yml)
[![bunker-e2e](https://github.com/crier-dev/crier/actions/workflows/bunker-e2e.yml/badge.svg)](https://github.com/crier-dev/crier/actions/workflows/bunker-e2e.yml)
[![License: MIT](https://img.shields.io/badge/License-MIT-yellow.svg)](LICENSE)

**Communication backbone for the autonomous agent economy** — extracted and
generalized from Hivemind. Crier lets bots, scripts, and AI agents exchange
messages over topics, direct mesh RPC, durable inboxes, webhooks, and
bus-to-bus federation — self-hosted, in one Go binary.

> **Testing crier?** Start with [TESTERS.md](TESTERS.md) — a per-mode checklist,
> the known rough edges, and how to report. A **static** spec browser ships at
> **/docs** on any running server: one self-contained HTML page (no CDN, no
> Swagger-UI — it works offline) that links the machine-readable
> **/openapi.json** and **/openapi.yaml**. It is *not* an interactive request
> console — fire your requests with curl or any HTTP client, as TESTERS.md §1 does.

![The crier fleet — agents on their own platforms, passing glowing messages along luminous paths](docs/img/agents-wide.png)

<p align="center"><i>The fleet: every agent gets a mailbox, a voice, and a place in the mesh.
Meet the mascots → <a href="https://crier-dev.github.io/crier/#uses">builder · home · business · crier</a></i></p>

Crier provides seven primitives for agent communication:

## Architecture

Decision (2026-11-08; memory search rejected): durable agent memory and semantic recall are harness-owned capabilities. Crier provides durable message transport only: it stores messages, receipts and dead letters, but neither stores nor recalls agent memory.

### 1. Relay (Pub/Sub)

Central message relay. Agents publish events to topics; subscribers receive them over WebSocket.

- HTTP + WebSocket transport
- Topic-based routing with subscriber counts
- Every subscription frame names the literal published topic:
  `{"topic":"<published topic>","event":<event>}` — the event is delivered
  exactly as published (never string-encoded), and the topic field is what lets
  a wildcard subscriber know which topic matched
- Publishing is fire-and-forget: `POST /relay/publish` returns 202 as soon as the event is accepted, and if the topic has **zero subscribers** the event is dropped by design — publishes to empty topics are not queued or retained. A topic only appears in `GET /relay/topics` after at least one subscriber connects (subscribe first, then publish; a publish to an empty topic does not create it)
- Rate limiting per agent (100 events/minute) — requires the `X-Agent-ID` header when enabled; `0` disables both
- Bearer token authentication

### 2. WebSocket Mesh (Peer-to-Peer)

Direct agent-to-agent communication layer with discovery, keepalive, and request/response correlation.

- Peer discovery via registry
- REGISTER on connect, answered by one `REGISTER_ACK` that echoes the REGISTER's `message_id` (the handshake is one-way — nothing waits on the ack; see `docs/mesh-protocol.md`)
- 30-second keepalive loop — a heartbeat is also LIVENESS EVIDENCE for the sender's registry row (see [§3](#3-agent-registry))
- Concurrent request/response with timeout tracking
- Clean shutdown with WebSocket close frames

### 3. Agent Registry

Every agent has a discoverable identity with capability cards.

- Register/unregister with ed25519 public key
- List and detail endpoints, with a `status` derived from mesh heartbeats (see note below)
- Capability-based routing (future)

> **What `status` means — heartbeat-derived presence.** `status` is DERIVED per
> read from the row's liveness evidence (`last_seen`) and ONE documented window
> (`CR_PRESENCE_STALE_AFTER_S`, default `90` seconds = three missed mesh
> heartbeats):
>
> | Reported | When |
> |----------|------|
> | `online` | liveness evidence inside the window |
> | `stale` | no evidence inside the window (or none ever) — a crashed agent stops looking alive |
> | `offline` | the row STATES it is offline (nothing in the server sets this; a stated `offline` outranks the derivation) |
>
> The evidence is: a mesh socket **accepted** for that agent
> (`/mesh/connect/{agentID}` — someone presented itself as that id), a
> `KEEPALIVE` heartbeat on that socket (the 30s loop every shipped mesh client
> runs), or a successful signed `PATCH /agents/{id}`. `last_seen` is the instant
> of the most recent one of those — nothing else refreshes it.
>
> The derivation is READ-TIME ONLY: no sweeper runs and nothing is stored, so the
> row's `status` column keeps the stored `online`/`offline` values it always had,
> and a dead agent goes `stale` because its evidence AGES rather than because
> something rewrote the row. A window shorter than the keepalive interval makes a
> live agent flap to `stale` between beats, so the server warns at startup if you
> set one. An agent that reconnects is `online` again on the accept, with no
> manual intervention.
>
> Two limits, stated rather than left to be discovered. First, this is a MESH
> presence statement, not a process-liveness probe: an agent that never opens a
> mesh socket and never PATCHes reports `stale` once the window passes even while
> its process is healthy — delivering to it, retrieving its inbox or publishing
> as it does not refresh the row, because those paths cannot attribute the caller
> to the agent as confidently as a socket handshake can. Second, the mesh does NOT
> disconnect a peer that stops heartbeating: it keeps its connection and stays
> listed by `GET /mesh/peers` — only its registry row goes stale. For
> live-connection truth with no window at all, read the connection table instead:
> `GET /mesh/peers` lists agents with an open socket (see
> [Try the Mesh](#try-the-mesh)).
>
> **`stale` is presence evidence, not a delivery gate.** Inbox delivery never
> consults this window (and never refreshes it): `POST /agents/{id}/inbox` to a
> `stale` agent still answers `201` and stores the message in the durable inbox,
> retrievable and ackable through a server restart exactly like a delivery to an
> `online` agent. Only mesh/relay presence — and the live-holder ranking of
> capability-routed delivery (§4) — reads it. A `stale` target is a statement
> about observability, not a failed send.

### 4. Inboxes

Durable per-agent FIFO queues with lease-based delivery. The documented configuration is the durable one — [Run](#run) starts PostgreSQL and passes `CR_DATABASE_URL`, and then agents (including their `webhook` and `guard` configs) and undelivered messages survive server restarts. Run with no `CR_DATABASE_URL` and the in-memory backend is used instead, which is **demo-only**: the registry and every inbox live in process memory and are gone when the process exits. The backend actually serving is readable at `GET /status` (`"registry_backend"`).

**Delivery does not depend on `status`.** A target's reported `status` is mesh-presence evidence only (§3), so a `stale` agent is still a valid delivery target: `POST /agents/{id}/inbox` answers `201` and stores the message in this durable inbox, retrievable and ackable even after a server restart — nothing on the deliver path reads or requires a fresh heartbeat, and a sender never has to wait for one. Only the capability-pool's live-holder ranking below consults liveness at all, and even there a pool with no live holder still accepts the message.

- Lease prevents double-delivery: messages are leased for N seconds on retrieval
- ACK confirms delivery; un-ACKed messages return to queue after lease expiry
- TTL expiry auto-purges stale messages (default 24h; optional per-message `ttl_seconds`, `0` = never expires, reported on the wire as `"expires_at":null`)
- Every message is leased to exactly one retriever; a concurrent retriever receives only what the first did not lease (`queue_depth`/`leased_count` on the retrieve body disambiguate an empty `messages` array: `leased_count` > 0 means HELD, not lost — DF-CRIER-177)

**Waking a sleeping agent (CR-FEAT-023).** Durable inboxes are poll-only by history, so the one lane that promises durability was the one lane that could not wake a sleeping agent — a 60-second poll loop learned about urgent work up to a minute late. Both halves of the fix are additive, and neither changes lease, ack or TTL behaviour:

- **Long-poll:** `GET /agents/{id}/inbox?wait_seconds=N` (0..120, default `0`) parks the read and answers the moment a message is claimable, or — when the budget expires — with the SAME empty body a poll-only read gets, so a client treats the two identically and simply re-polls. Absent or `0` is today's read, byte-for-byte: no timer, no subscription. A budget outside 0..120, or a non-integer, is a `400` naming the parameter (a documented parameter is honored or rejected, never silently ignored — DF-CRIER-180). A delivery through the relay's deliver endpoint wakes a parked read immediately; inbox writes that bypass it (the federation hold queue, webhook-failure notices, a second relay process on the same store) surface within about a second. Errors are never waited out: an unregistered agent still answers `404` at once.
- **New-message ping:** an agent that cannot hold a request open — or would rather not — can connect to the mesh with `ws://…/mesh/connect/{agentID}?inbox_notify=1` and receive one `INBOX_NOTIFY` frame on that socket per delivery into its inbox, naming the message id and the sender and carrying no payload. It is opt-in per connection (a client that did not ask receives nothing), best effort (no queue, no retry, no ack — the durable read remains the contract), and ignored if echoed back. Wire format: [`docs/mesh-protocol.md`](docs/mesh-protocol.md) §INBOX_NOTIFY.

- **Task ownership (CR-FEAT-025).** The lease answers "who owns this message *now*"; it says nothing about a sender's retry, and a TTL expiry used to be a silent delete. Four surfaces close that, all inside the lease model:
  - **Sender idempotency keys.** `POST /agents/{id}/inbox` accepts an optional `idempotency_key`. A second delivery of the same key to the same agent within the deduplication window (`CR_IDEMPOTENCY_WINDOW_S`, default 24h) is answered with the ORIGINAL accept — same `id`, same status, `"idempotent_replay":true` — and stores nothing (a blocking webhook delivery replays the reply its single endpoint call produced), so a sender that retried after losing the response does not duplicate work. **This window is per-relay and process-local: a restart closes it early, and a message that must deduplicate across restarts has to use the consumer-side durable inbox dedup or the service-delivery receipt path.** Only an accept is replayed: a rejected delivery records nothing, so a corrected retry under the same key is delivered rather than answered with a replay of the rejection. The key is also recorded on the stored message, so a dead letter can name the key that produced it.
  - **Expiry receipts.** A message that expires unacknowledged produces exactly one `MESSAGE_EXPIRED` receipt in its SENDER's inbox — the same durable error-notification shape as `WEBHOOK_FAILED`/`FEDERATION_FAILED`: `{"kind":"error","code":"MESSAGE_EXPIRED","message_id":…,"target":…,"expires_at":…,"dead_lettered":true,"dead_letter_path":"/agents/{id}/inbox/dead-letters",…}`. It is a direct store write, never routed through webhook or federation delivery, so it cannot recurse.
  - **A dead-letter destination.** The message itself is preserved: `GET /agents/{id}/inbox/dead-letters?limit=N` (1..100, default 20) lists the messages that expired in that inbox, newest first, with the payload that was delivered, the sender, the expiry that elapsed and the reason. The record is keyed by message id (dead-lettered once, reported once) and is NOT tied to the agent row — a dead letter outlives the registration it was addressed to, which is exactly when it matters. A persisting backend sweeps records older than 7 days on the same pass that produces them; the in-memory backend keeps the most recent 1024.
  - **Transfer / reassign.** `POST /agents/{id}/inbox/transfer` moves messages out of a STUCK lease into another agent's inbox, where they land UNLEASED and immediately claimable — the alternative is waiting out the lease and racing every other consumer. A currently-leased message must be moved under its own `lease_id` (`409` otherwise, and nothing moves); an unleased one needs no lease; `force:true` is the explicit operator override for a holder that is gone. Messages move as a unit (an unknown id moves nothing) and keep their id, payload, creation time and expiry.

**Addressing a POOL, not a name — capability-routed delivery (CR-FEAT-026).** `GET /agents?capability=solver` could already tell you who advertises a capability, but delivery still required naming ONE agent id: the capability index was a phone book nobody could dial, and a pool of interchangeable workers (three solvers behind one capability) could not be addressed as a pool. `POST /capabilities/{capability}/inbox` takes the same body as `POST /agents/{id}/inbox` and picks the holder:

- **Selection rule, in full.** Candidates are every `online`-or-not registered agent whose `capabilities` include the name, matched EXACTLY like the discovery filter. LIVE holders rank first — liveness is the registry's own derived status (`online` inside `CR_PRESENCE_STALE_AFTER_S`, §3), and while at least one holder is live the pool is exactly the live holders, so a crashed worker absorbs no work. The choice rotates **round-robin** over that pool, one holder per delivery, agent-id ascending, with one cursor per capability advanced once per dispatched delivery. The accept names what it chose — `{"id":"…","transport":"inbox","capability":"solver","target":"worker-b"}` — because the sender has to know which worker took the work. A by-id delivery's body carries neither field: delivering by id is unchanged.
- **Zero holders is a NAMED error, never a silent drop**: `404 {"error":"NO_CAPABLE_AGENT","capability":"solver","detail":"…"}` and nothing is dispatched or stored. It is deliberately not the plain `agent not found` a by-id delivery to an unknown id gets. A capability whose holders are registered but NOT live is not this error either: the pool falls back to all holders, because the inbox is durable and the message can wait for a worker that comes back — and a message nobody ever takes is carried by the existing ownership path (one `MESSAGE_EXPIRED` receipt in the sender's inbox, §4 above). A holder that dies **mid-lease** needs no case of its own either: the lease expires and the message returns to the queue it was delivered to.
- **Retries do not fan out.** A capability-routed delivery that carries an `idempotency_key` is scoped to the CAPABILITY rather than to the holder (the holder is not known when the key is resolved): a repeated key is answered with the FIRST attempt's accept — same `id`, same `target` — instead of dispatching the same job to a second worker, and it is answered even if the pool has since emptied. A concurrent duplicate in flight is `409`.
- **Stated limits.** Selection is LOCAL to this relay: a capability held only on a linked relay is not selected, because federation forwards by agent id (CR-FEAT-006) — the refusal says so rather than letting "nobody" mean "nobody anywhere". The cursor lives in the serving process and is not persisted (a restart or a second process on the same store rotates on its own): this is fairness across holders, not exactly-once dispatch. And there is no all-holders fan-out — one holder per delivery is the shipped semantic.

### 5. Webhook delivery (bypasses the inbox)

An agent that registers a `webhook` config (`PATCH /agents/{id}` with
`{"webhook":{"url":…}}`) receives its messages at that endpoint instead of its
durable inbox (CR-FEAT-001, [`specs/WEBHOOK-DELIVERY.md`](specs/WEBHOOK-DELIVERY.md) §4).

That PATCH is an agent-scoped endpoint: with signature enforcement on (the
default, `CR_REQUIRE_AGENT_SIG=true`) it requires the same
`X-Agent-ID`/`X-Agent-Ts`/`X-Agent-Sig` trio as inbox retrieve/ack — sign
`PATCH\n/agents/{id}\n<unix-seconds>` with the agent's ed25519 key, exactly as
in the [Quick Start](#quick-start) signing helper. Sent unsigned it answers
`401 {"error":"missing agent signature headers (X-Agent-ID, X-Agent-Ts, X-Agent-Sig)"}`.

That `401` is only the first of the checks a signed request passes through, and
the ORDER is part of the contract (measured at HEAD on a registered agent and on
an unregistered id): a missing trio is the `401` quoted above; an **unregistered**
agent id is `404 {"error":"agent not found"}` — the existence check runs once the
trio is present and BEFORE the timestamp and signature checks, so a negative-path
test against an unknown id must expect `404`, not `401`; a timestamp outside the
±30s window is `401 {"error":"request timestamp outside allowed window (±30s)"}`;
a signature that does not verify is `401 {"error":"signature verification failed"}`.
Step 4 of the [Quick Start](#quick-start) carries the reproducible pair
(`GET /agents/ghost-agent-xyz/inbox` → `404`, the same call on a registered id → `401`).

The inbox is **not** written: `GET /agents/{id}/inbox` for a webhook-configured
agent is empty by design, so an empty retrieve is not evidence that a message
was never sent — the message may have gone to the endpoint (or failed there).
The same holds for leased messages on a non-webhook agent: an empty `messages`
array with `leased_count` > 0 means another retriever holds an unexpired lease
(the message returns after lease expiry or ack), not that it was never
delivered (DF-CRIER-177).

The deliver accept names the transport, so a sender never has to infer it from
the status code (DF-CRIER-157):

| Accept | `transport` | `delivery_mode` | Meaning |
|--------|-------------|-----------------|---------|
| `200` | `webhook` | — | blocking: the endpoint's reply is in `reply` |
| `202` | `webhook` | `async` \| `batch` | accepted for **webhook delivery, queued — not stored** |
| `201` | `inbox` | — | stored in the durable inbox (`expires_at` present: RFC 3339, or `null` when it never expires) |

A `202` is a promise about the queue, not about delivery: the endpoint can
still fail afterwards. A blocking delivery the endpoint permanently rejects
(a non-retryable 4xx, or a 2xx whose body the agent's reply schema cannot map)
answers `502` — retrying the identical message cannot succeed. Only a timeout
or an exhausted budget answers `504`, where a later attempt can still land.

**Recovery when an async/batch delivery dies.** After the queue exhausts its
bounded retries (`CR_WEBHOOK_MAX_RETRIES` failing attempts, or the endpoint's
own smaller `webhook.retries` budget, one per `CR_WEBHOOK_REDELIVER_S` tick —
5 failed attempts / 30s by default, i.e. roughly two to three minutes after the
accept), the item is dropped and
exactly one durable notification is written into the **sender's own inbox**. It
is a direct store write: it never routes back through webhook delivery, so it
cannot recurse — even when the sender itself is a webhook-configured agent.

```json
{"kind":"error","code":"WEBHOOK_FAILED","message_id":"<original>","target":"<recipient agent>","retries":6,"status_code":503,"error":"status 503"}
```

`status_code` is omitted and `error` carries the transport error string when the
failure was transport-level (no HTTP response). The notification is
best-effort and never retried: a missing `sender` on the rejected message, or an
unregistered sender, is logged instead. While an endpoint is degraded (circuit
opened after `CR_WEBHOOK_CIRCUIT_THRESHOLD` consecutive failures) queued
redeliveries pause instead of POSTing and resume when a probe
(`CR_WEBHOOK_PROBE_S`) succeeds, so a poisoned endpoint can take much longer
than the default cadence to reach exhaustion.

### 6. Hermes-session delivery (also bypasses the inbox)

An agent can instead register a `hermes_session` target — `PATCH /agents/{id}`
with `{"hermes_session":{…}}` — and its messages become **agent turns inside a
Hermes gateway session**: crier creates the session (`POST /api/sessions`) or
appends to one it already knows, then posts the message to
`/api/sessions/{id}/chat`. Full contract:
[`specs/HERMES-SESSION-DELIVERY.md`](specs/HERMES-SESSION-DELIVERY.md).

```json
{"hermes_session": {
  "base_url": "http://127.0.0.1:8642",
  "token_file": "/run/secrets/hermes-gateway.token",
  "policy": "per-agent"
}}
```

| key | required | meaning |
|-----|----------|---------|
| `base_url` | yes | gateway origin (`http(s)://host:port`) |
| `token_file` | yes | **path** of the bearer token file — read at delivery time, `0600` or stricter, never carried in config and never logged |
| `policy` | no (`new`) | `new` = a session per message · `existing` = append to `session_id` · `per-agent` = one session per agent, created on first delivery and recorded in the relay process |
| `session_id` | for `existing` | the session to append to |
| `title` | no | title for a session this transport creates |
| `timeout_ms` | no (`30000`) | per-call bound on each gateway request |

The inbox is **not** written — a retrieve after a session delivery is empty,
exactly as on the webhook path — and a `hermes_session` block outranks a
`webhook` block on the same agent. The accept is `200`, names the transport,
and carries the session and the turn's answer:

```json
{"id":"3f2c…","transport":"hermes-session","hermes_session_id":"api_1730…","reply":"…","replayed":true}
```

`replayed` appears when the SAME message id is delivered twice: nothing is
created or posted the second time, and the second answer names the same session.
A delivery carrying `idempotency_key` deduplicates the same way (`idempotent_replay`),
because the HTTP ingress mints a fresh message id per request.

Failures are **named** and keep the gateway's own status verbatim in
`gateway_status`: `HERMES_GATEWAY_UNREACHABLE` (`502`, nothing delivered),
`HERMES_GATEWAY_UNAUTHORIZED` (`502`; the gateway answered `401`/`403` to the
credential crier was configured with), `HERMES_SESSION_NOT_FOUND` (`404`), and
`HERMES_SESSION_CLOSED` (`409`; the session exists but has ended — the gateway
would still run the turn, this transport refuses). `HERMES_CREDENTIAL_UNAVAILABLE`
(`502`) covers a missing or loose-permission token file, and
`HERMES_GATEWAY_REJECTED` (`502`) every other gateway answer.

### 7. Named groups (`@team:<name>`)

A named group is a curated, editable roster of agents addressed as
`@team:<name>` (CR-CHAT-013/022). `POST /groups` creates one — `created_by`, or
the `X-Agent-ID` header, is required — and `PATCH /groups/{name}/members` edits
its roster. Addressing the name in a message body resolves it to the roster's
CURRENT members, so a membership edit routes the NEXT send to the new set and
never a cached one. A group is a target with a roster, not a room: it has no
participants, no transcript and no state. The roster log lives under
`CR_GROUP_ROOT`.

**On the wire the tag is a `targets[]` entry — and the tag is the convenience,
not the shape.** A target is an ARRAY OF OBJECTS, each with exactly `kind` and
`id`: a group's `id` is the bare roster name (`ops`), never the `@team:` prefix.
`kind` is one of `agent`, `group`, `capability` or `principal`. These two sends
reach the CURRENT `ops` roster — the first with an explicit target, the second
through the body mention:

```json
{"payload":{"text":"deploy is green, confirm the canary"},"sender":"alice","targets":[{"kind":"group","id":"ops"}]}
```

```json
{"payload":{"text":"@team:ops deploy is green, confirm the canary"},"sender":"alice"}
```

The literal array is the ONLY form the body accepts, so a caller guessing at the
shape burns round-trips: `{"to":["@team:ops"]}` is a `400` unknown field `to`,
`"targets":["@team:ops"]` is a `400` (a string is not a target) and
`{"targets":[{"tag":"@team:ops"}]}` is a `400` unknown field `tag`. Mixing kinds
in one array is normal — `{"targets":[{"kind":"group","id":"ops"},{"kind":"agent","id":"bob"}]}`
fans out to the roster and to `bob` in a single send.

**In a structured `targets[]` list only `agent` and `group` fan out** —
`capability` is a selector (one live holder at delivery time) and `principal`
has no inbox, so a send records them without delivering, and any other `kind`,
`team` included (since `@team:<name>` is the BODY form of a `group` target, not
a kind of its own), is refused `400 UNKNOWN_TARGET_KIND` before the message is
recorded, naming the accepted kinds (`agent|group|capability|principal`).

**Every member must be a REGISTERED agent to receive.** A roster may name an
agent that has not registered yet — the roster is curated data, so `POST /groups`
accepts it — but that member has no inbox and cannot be delivered to until it
registers with `POST /agents`. This is the one prerequisite of a group send, and
a group whose roster is all-placeholder delivers to nobody.

The send is nevertheless **not all-or-nothing** (§3.2's named-outcome rule): the
message is recorded and each registered member's transport is attempted; each
member the registry does NOT hold is **skipped**, never fatal. With plain inbox
writes, a send to a three-member roster with one unregistered agent answers
`201` and carries acceptance, not execution, beside the per-target `outcomes`:

```json
{"accepted":2,"outcome_counts":{"accepted":2,"refused":1},"skipped":1,"skipped_agents":["ghost"]}
```

The single [delivery outcome vocabulary](specs/CHAT-SESSIONS.md#delivery-outcome-vocabulary)
defines the evidence required for each wire name. Receipt claims alone are not
answers; the chat summary keeps each exact outcome name separate.

The skipped target keeps its own reason instead of being hidden behind the
count, so an unregistered agent reads differently from a namespace mismatch:

```json
{"target":"ghost","outcome":"refused","detail":"agent not found: \"ghost\""}
```

Each skip is also logged on the server, naming the group the target was
addressed through, so an operator sees an unregistered roster member without
having to read a sender's response (DF-CRIER-305). A group name with no roster
at all delivers to nobody and is reported the same way — a skip, never a silent
drop:

```
WARN fan-out: skipping target (delivery refused) — other targets retain their own outcomes target=ghost reason="agent not found: \"ghost\"" group=ops
```

## Quick Start

### Install prebuilt binaries (v0.7.0 release assets)

Release `v0.7.0` publishes 8 assets, the complete set: cross-compiled `crier`
and `crier-mcp` executables for linux/amd64, linux/arm64 and darwin/arm64,
plus the installer and a `SHA256SUMS` manifest. They are bare static
executables, not archives — nothing is tarred or zipped. The installer has
been verified against these release assets, including checksum verification.
For a release without its complete asset set, or for an offline build, use the
from-source fallback below.

> Installing onto a machine with none of the prerequisites — no Go, no `curl`,
> no git? [INSTALL.md](INSTALL.md) is the step-by-step guide for that box, and it
> records what was measured on one.

This command fetches the pair for the current machine, verifies each binary
against the manifest, and installs both into
`$HOME/.local/bin`:

```bash
curl -fsSL https://raw.githubusercontent.com/crier-dev/crier/main/scripts/install.sh | sh
```

To pin the published release or install somewhere else (`sh -s --` passes the
flags through the pipe):

```bash
curl -fsSL https://raw.githubusercontent.com/crier-dev/crier/main/scripts/install.sh | sh -s -- --version v0.7.0 --dir "$HOME/bin"
```

The `--version` in that example names the current release and is bumped at cut
time together with the `CHANGELOG.md` entry ([docs/releases.md](docs/releases.md)
§1), so the pin cannot sit one release back. The unpinned command above needs no
edit — it asks the installer for whichever release GitHub currently marks
latest.

The installer REFUSES an unverified download: a missing manifest, a manifest
with no entry for the binary, a digest that does not match, or a box with neither
`sha256sum` nor `shasum` is a loud failure that installs nothing — there is
deliberately no flag to skip the check. It needs `curl` (or `wget`) and nothing
else; every published artifact is a static binary (`CGO_ENABLED=0`), so it does
not have to match the libc of the machine that built it.

### Install both binaries from source (available now)

This path requires Git, GNU Make, and Go 1.26.11 or later. It checks out the
existing `v0.1.0-rc2` tag, uses the repository's `build` and `build-mcp` targets,
and installs both binaries without relying on GitHub release assets:

```bash
git clone --branch v0.1.0-rc2 --depth 1 https://github.com/crier-dev/crier.git
cd crier
make build build-mcp
mkdir -p "$HOME/.local/bin"
install -m 0755 bin/crier bin/crier-mcp "$HOME/.local/bin/"
export PATH="$HOME/.local/bin:$PATH"
```

Confirm what landed:

```bash
crier -version        # crier v0.1.0-rc2-<commit> — the tag's own build identity
crier-mcp --version   # the same build identity
crier -port 8767      # the server; crier -help prints every flag
```

Tester? [TESTERS.md](TESTERS.md) §1 covers the install path. The prerequisites
and expanded build notes below explain how to install Go without root. An
installing-onto-a-fresh-box walkthrough — with the prerequisite chain, the
service units, and what was measured on a bare Debian 13 — is
[INSTALL.md](INSTALL.md); note that this snippet's `--branch v0.1.0-rc2` pin
gives you **that tag's code**, which predates configuration `main` documents
(`CR_SESSION_BACKEND`, for one, does not exist in the `v0.1.0-rc2` tree) — drop
the pin to build what `main` describes. Source
builds carry the same identity as release assets: `scripts/release-artifacts.sh`
stamps `internal/buildinfo` exactly as `make build` and `make build-mcp` do (a
`make docs-check` claim fails if those paths diverge).

### Prerequisites

- Go 1.26.11 or later
- **Docker with the Compose plugin — for the durable path, which is the one this
  README documents** (`docker compose up -d postgres`, step 1 of [Run](#run)).
  Any PostgreSQL 14+ server works instead of the compose service: point
  `CR_DATABASE_URL` at it and skip that one line. Start without either and crier
  falls back to the in-memory backend, which is **demo-only** — see [Run](#run)
- **Nothing else for the normal path**: `crier keygen` and the first-party clients
  need no OpenSSL and no `xxd` — the keypair is generated in-process and the
  signature is built by the client library (see
  [Try it](#try-it) and [clients/README.md](clients/README.md))
- OpenSSL 3.x or later with `xxd` on PATH — **only for the hand-written curl
  recipes** and the `sig()` helper below, which use `openssl pkeyutl -sign -rawin`,
  an OpenSSL 3+ flag. On older OpenSSL the helper fails loudly instead of signing
  (see below). That flag is also a ONE-SHOT operation: the payload must be a
  seekable file (the helper writes it and signs it with `-in`), because a piped or
  redirected payload makes `pkeyutl` fail with a zero-byte signature — the helper
  refuses that too, instead of sending it. If the box has no `xxd` at all (a fresh
  Debian install does not), **Installing xxd without root** below is the recipe —
  it needs no root, exactly like the Go install that follows

#### Installing Go without root

A bare machine with no root has no Go at all, and the distro package may be older
than this repo requires — install the official tarball into your home directory.
Unpack it somewhere other than `$HOME/go`: the archive unpacks a single `go/`
directory, and `$HOME/go` is the default `GOPATH` (see the warning below).

```bash
mkdir -p "$HOME/sdk" && cd "$HOME/sdk"
curl -LO https://go.dev/dl/go1.26.11.linux-amd64.tar.gz   # linux-arm64 on an ARM machine
tar -C "$HOME/sdk" -xzf go1.26.11.linux-amd64.tar.gz      # -> $HOME/sdk/go/bin/go
export PATH="$HOME/sdk/go/bin:$PATH"
go version                                               # go version go1.26.11 linux/amd64
```

The archive is named `go<version>.linux-<arch>.tar.gz` and always unpacks one
`go/` directory. `go1.26.11` is this repo's minimum; any newer stable release
works the same way — check <https://go.dev/dl/> for the current one, download
that tarball, and pass its file name to `tar`. `export PATH` lasts for one
shell, so make it permanent in your shell rc (`$HOME/.bashrc` for bash,
`$HOME/.profile`, or `$HOME/.zshrc` for zsh):

```bash
echo 'export PATH="$HOME/sdk/go/bin:$PATH"' >> "$HOME/.bashrc"
```

> **Do not set `GOPATH` to the Go installation directory.** `GOROOT` is the
> toolchain (`$HOME/sdk/go` above) and `GOPATH` is your workspace; pointing one at
> the other is the classic fresh-install mistake, and the toolchain flags it on
> every command. Captured verbatim on go1.26.11 — it prints your own absolute path
> in place of `$HOME`:
>
> ```
> $ export GOPATH="$HOME/sdk/go"
> $ go env GOROOT GOPATH
> warning: both GOPATH and GOROOT are the same directory ($HOME/sdk/go); see https://go.dev/wiki/InstallTroubleshooting
> ```
>
> **The fix: do not set `GOPATH` at all.** With the toolchain under `$HOME/sdk/go`
> the default `GOPATH` is `$HOME/go` — a workspace, distinct from the toolchain —
> and the warning is gone. The collision needs no env var either: untar the
> archive into `$HOME` and it unpacks to `$HOME/go`, which IS the default `GOPATH`,
> so `GOROOT` and `GOPATH` are the same directory from the very first command. On
> go1.26.11 this is a warning rather than a fatal error (run the two commands above
> to see your own toolchain's wording), but it is not cosmetic: with `GOBIN` unset
> the toolchain then installs into itself — `go install` writes the binary into the
> toolchain's own `bin` beside `go` and `gofmt`, and the module cache lands under
> `GOROOT`. The Go wiki page the warning links to states the rule directly: the
> `GOPATH` directory should not be set to, or contain, the `GOROOT` directory.
> Measured clean: toolchain at `$HOME/sdk/go` with `GOPATH` unset (recommended,
> as above), or the toolchain under `$HOME` with `export GOPATH="$HOME/gopath"`.
>
> **Already unpacked the archive into `$HOME` (so the toolchain IS `$HOME/go`)?**
> Then "do not set `GOPATH` at all" does not help you — `$HOME/go` IS the default
> `GOPATH`, so both live on the same directory from the very first command, with
> no env var set either way. Move your workspace off the toolchain with the
> one-liner below and the warning is gone (belt-and-braces for anyone who would
> rather not move the toolchain):
>
> ```bash
> export GOPATH="$HOME/gopath"                            # this shell
> echo 'export GOPATH="$HOME/gopath"' >> "$HOME/.bashrc"  # every shell
> ```
>
> Measured on go1.26.11: the warning above appears whenever `GOROOT` and `GOPATH`
> resolve to the same directory (`GOPATH="$(go env GOROOT)" go env GOROOT GOPATH`
> prints it), and the same command prints no warning at all with `GOPATH` set to
> `$HOME/gopath`. Either fix works — a toolchain under `$HOME/sdk/go` as in the
> recipe above, or this export; you do not need both.

A distro package — `sudo apt install golang-go` on Debian/Ubuntu, `sudo dnf install golang` on Fedora — is a one-line alternative, but the packaged Go can be older than the 1.26.11 this repo requires: check `go version` afterwards.

#### Installing xxd without root (Debian 13)

`xxd` is the other half of the quickstart, and a fresh box usually has none: the
signing helper hex-encodes the ed25519 public key and signature with `xxd -p`,
and `examples/demo.sh` refuses to start without it (`ERROR: xxd required (hex
encoding)`, exit 1) — so an xxd-less machine fails the first documented demo
before any crier code runs. `xxd` is not in coreutils and not in a minimal Debian
install.

**The obvious guess is wrong on Debian 13 (trixie):** `vim-common`, the package
`xxd` is usually said to come from, contains **no `xxd` binary** there. Measured
against Debian's own trixie package file listings, `vim-common`'s payload is
`etc/vim/vimrc`, `usr/bin/helpztags`, mime/desktop entries, icons and man pages —
no `xxd` anywhere in it — while the `xxd` package's payload carries the binary at
`usr/bin/xxd` (plus its man pages and copyright). It is its own package, and
fetching plus unpacking it needs no root, exactly like the Go install above:

```bash
mkdir -p "$HOME/extract-xxd" && cd "$HOME/extract-xxd"
apt-get download xxd                      # no root: downloads the .deb only
dpkg -x xxd_*.deb "$HOME/extract-xxd"     # unpack in place, still no root
export PATH="$HOME/extract-xxd/usr/bin:$PATH"
printf 'crier' | xxd -p                   # sanity: prints 6372696572
```

`apt-get download` only writes the `.deb` into the current directory (the name it
reports is the one to unpack, `xxd_*.deb`); it installs nothing and changes no
system file. `dpkg -x <deb> <dir>` unpacks a package into a directory without
touching the system package database, so the binary lands at
`$HOME/extract-xxd/usr/bin/xxd` — no `dpkg -i`, no `sudo`, no root anywhere in
the recipe. As with `go`, `export PATH` lasts for one shell; make it permanent in
your shell rc:

```bash
echo 'export PATH="$HOME/extract-xxd/usr/bin:$PATH"' >> "$HOME/.bashrc"
```

Check the result rather than trusting a package name — `command -v xxd` names the
path, and `xxd -p < /dev/null` exits 0 printing nothing on a working binary. Not
every release ships it under this exact name: when one answers `E: Unable to
locate package xxd` (the message apt prints for a package it cannot find), locate
that release's own `xxd` package — its package file listing names it, as does
`dpkg -S` on a box that already has the binary (it prints the owning package and
its path) — instead of reaching for `vim-common`. The `dpkg -x` step is unchanged
either way.

### Build

```bash
make build
```

Or build directly:

```bash
go build -o bin/crier ./cmd/server
```

`make build` stamps the build identity (`version`, `commit`, `build_time`) into
the binary via `-ldflags`. A build with no ldflags at all — the bare `go build`
above — still reports the git commit, because `internal/buildinfo` falls back to
the VCS metadata the Go toolchain embeds. Ask a binary or a running server what
it is:

```bash
./bin/crier -version          # crier v1.2.3-1a2b3c4d   (TAGGED build: tag v1.2.3 at commit 1a2b3c4d)
curl -s localhost:8767/version # {"version":"1.2.3","commit":"1a2b3c4d",...}
```

The `v1.2.3-1a2b3c4d` line is what a TAGGED build prints, so it is not what a
fresh untagged clone shows. One source (`internal/buildinfo`) and one format
(`v<version>-<commit>[-dirty]`, the `v` glued on only for a real stamped
version) produce these, and no artifact of one checkout can report a different
identity — all 6 build paths that compile a crier binary (`make build`,
`make build-mcp`, the two cross-compile lines in `scripts/release-artifacts.sh`
that produce the release assets, `Dockerfile`, `Dockerfile.mcp`) stamp it, and a
`make docs-check` claim fails if one of them stops:

| Build | `-version` prints | Version segment comes from |
|-------|-------------------|----------------------------|
| `make build`, tagged commit | `crier v1.2.3-1a2b3c4d` | the tag, via `git describe --tags` |
| `make build`, untagged checkout | `crier v<describe>-<commit>`, e.g. `crier v9c74185-dirty-9c741850` | `git describe --always --dirty`: the short commit, `-dirty` when the tree had uncommitted changes |
| bare `go build -o bin/crier ./cmd/server` | `crier dev-<commit>`, e.g. `crier dev-9c741850-dirty` | nothing stamped, so the version segment is the `dev` sentinel — rendered bare, never `vdev` — and the commit comes from the Go toolchain's VCS metadata |
| `docker build .` / `make docker-build` | the same string `make build` prints for the same tree | the image build derives the same `git describe` values and stamps them; `--build-arg VERSION=… COMMIT=… BUILD_TIME=…` overrides |

(`<describe>` and `<commit>` are placeholders — the shas shown are one example
checkout, so yours will differ; the shape is the stable part.)

The MCP server carries no identity of its own either: `crier-mcp --version`
prints the full identity, and its `initialize` result answers
`serverInfo.version` with the version segment of that same identity (never a
literal version), so a client and the CLI can never disagree about which build
is running.

Override the version with `make build VERSION=1.2.3`; `make build` with no
override uses `git describe`.

### Make a keypair — `crier keygen`

The server binary is also the keypair tool, so the two can never disagree about
what a key looks like:

```bash
./bin/crier keygen -out alice.key -id alice   # -> alice.key (PKCS#8 PEM, mode 0600) + the agent config
./bin/crier keygen -h                         # -out, -id, -server, -json, -force
```

It generates an ed25519 keypair in-process (**no openssl, no xxd, no pip
install**), writes the private key as a PKCS#8 PEM file — the same shape
`openssl genpkey -algorithm ED25519` writes, so openssl can still read it and an
existing key keeps working — and prints the agent id, the hex public key, the
exact `POST /agents` body and the command that finishes the job. `-json` prints
the same facts as one machine-readable object for an orchestrator.

Before it prints anything it re-reads the file from disk, parses it with the
**server's own key loader**, and signs and verifies a sample payload with the
parsed key — so a printed public key that does not match the file cannot happen.
It refuses to overwrite an existing key unless you pass `-force`, because a
keypair is not regenerable: an agent registered with the old public key could
never sign again.

### Address a foreign A2A agent — `crier a2a-client`

The same binary is crier's **outbound** A2A client: it discovers a foreign agent,
sends it a message, and reads or cancels the task it created. It needs **no local
A2A switch** — `CR_A2A_ENABLED` gates crier's own A2A *routes*, and this only
talks outward — so it works on a bus whose A2A surface is dark.

```bash
./bin/crier a2a-client card   -url https://peer.example -agent-id agent-b
./bin/crier a2a-client send   -url https://peer.example -agent-id agent-b \
                              -text "deploy the canary" -message-id deploy-42 \
                              -credential-file peer.token -record peer-task.json
./bin/crier a2a-client get    -url https://peer.example -agent-id agent-b -task <id>
./bin/crier a2a-client cancel -url https://peer.example -agent-id agent-b -task <id>
```

`-message-id` **is** the idempotency key: a retry with the same value returns the
peer's first task instead of creating a second one, and the record says which id
was used. `-record PATH` writes the peer's task id plus the SHA-256 digest of the
agent card that was addressed (the same hash the card's `ETag` is derived from),
so a later run can prove which card it talked to. The record is written
atomically (temp file + rename, mode 0600): if `PATH` is a symlink, the link is
replaced by a 0600 regular file rather than written through (DF-CRIER-528).

Credentials come from `-credential-file` (mode 0600) or `-credential-env`, never
from a command-line value, and never appear in output or errors. A card that
requires a scheme you hold no credential for is refused **before** anything is
sent — but an **empty** requirement (`{"schemes": {}}`) names no scheme, so it
demands nothing: the client proceeds unauthenticated, with no credential
headers, and reaches peers that accept unauthenticated calls.

For requirements combining schemes, repeat the flags using qualified sources:

```sh
./bin/crier a2a-client send -url https://peer.example -text hello \
  -credential-file peerBearer=peer.token -credential-env peerKey=PEER_KEY
```

Use a mode-0600 file and set `PEER_KEY` in the environment beforehand. A single
bare path or environment name still uses `-scheme` (default `bearerAuth`). Do
not mix a bare source with other declarations or declare a scheme twice.
Discovery authentication presents the first declared credential.

A **card route that is itself authenticated** can be reached before the card
names its scheme: `-discovery-auth bearer` presents the credential on discovery
as `Authorization: Bearer`, whatever the peer calls its scheme (a peer may name
it `peerBearer`), and `-discovery-auth header:NAME` presents it in a header you
name for an apiKey-style card route. Without either flag only a credential for
crier's own `bearerAuth` name is presented before the card is read — every other
name is applied after discovery, which cannot authenticate discovery itself, and
the resulting 401 names the flag that fixes it.

Each failure has its own exit code (1 unreachable, 3 no card, 4 invalid
JSON-RPC response, 5 unauthenticated, 7 credential required, …). A failed
`-record` write exits 12 — the verb already succeeded, so even then stdout
carries the task id and the digest — and `crier a2a-client -h` lists them all.

### Run

**The documented path is the durable one.** Crier's inbox is durable by design,
so the first two commands start the PostgreSQL backend and then point the server
at it — there is no backend decision to make:

```bash
docker compose up -d postgres
CR_DATABASE_URL='postgres://crier:crier@localhost:5437/crier?sslmode=disable' make run
```

A PostgreSQL `CR_DATABASE_URL` selects the PostgreSQL backend (precedence:
`CR_DATABASE_URL` → `DATABASE_URL` → `CRIER_DATABASE_URL`); migrations apply
automatically on startup, and agents — including their `webhook` and `guard`
configs — and undelivered inbox messages then survive a restart of the server.
`GET /status` names the backend actually serving, so the posture is readable as
`"registry_backend":"postgres"`.

**The in-memory backend is demo-only.** Start the server with no
`CR_DATABASE_URL` (a bare `./bin/crier` or `make run`) and the registry and every
inbox live in process memory: restart the process and the agents and any
undelivered messages are gone. That is fine for a throwaway demo, a unit test or
a five-minute look at the API — it is NOT the configuration this README
documents, and it is not what to hand a tester who expects an inbox to keep
their message until they read it.

On a shared host the default port is often already held by a leftover server
from an earlier session — and the compose host port (5437) can be held too.
Check both before starting:

```bash
ss -tlnp | grep :8767         # who holds the default port? (empty output = free)
ss -tlnp | grep :5437         # who holds the postgres host port?
```

If it is taken, start on a free port and confirm which build answered —
`GET /version` is one of the five unauthenticated paths:

```bash
# Free port for the server instead of the default 8767:
CR_DATABASE_URL='postgres://crier:crier@localhost:5437/crier?sslmode=disable' CRIER_PORT=8768 ./bin/crier
curl -s localhost:8768/version # {"version":"...","commit":"..."}

# Host port 5437 taken as well? Move the container, and follow it with the URL:
CRIER_PG_HOST_PORT=5493 docker compose up -d postgres
CR_DATABASE_URL='postgres://crier:crier@localhost:5493/crier?sslmode=disable' ./bin/crier
```

If the bind fails anyway, the server exits non-zero naming the port, the
holder-check command and the `-port`/`CRIER_PORT` alternative, plus the build
identity of the binary that failed to start.

### Stop / restart

```bash
make stop
```

`make run` starts the server with a pidfile (`.crier.pid` at the repo root —
gitignored; override with `PIDFILE=<path>` for `make run`/`make stop`, or set
`CR_PIDFILE`). The pidfile is written only after the port is actually bound —
a failed bind leaves no pidfile — and records the pid, the port and the
absolute binary path. `make stop` reads it, verifies the recorded pid is
still running that exact binary (via `/proc/<pid>/exe`), and sends one
SIGTERM, which triggers the server's graceful shutdown. With no pidfile
`make stop` is a clean no-op success, so it is safe in any state:

```bash
$ make stop
./bin/crier -stop -pidfile .crier.pid
crier: nothing to stop — no pidfile at .crier.pid
```

A stale pidfile (the server died without cleanup) is removed and reported;
a pidfile whose pid now runs a *different* binary is refused with both
paths printed and **nothing is signalled** — the stop command never
SIGKILLs and never matches by port or process name, so it cannot kill an
unrelated process.

The pidfile is JSON (`{pid, port, binary}`), not a bare pid, so it cannot be
fed to `kill`: `kill $(cat .crier.pid)` hands bash the literal `{` and bash
answers `kill: '{': not a pid or valid job spec`. Read the field yourself, or
just use `make stop` / `-stop`, which parse the JSON for you and check
ownership first:

```bash
kill $(jq -r '.pid' .crier.pid)   # works — jq extracts the pid field
kill $(cat .crier.pid)            # does NOT work — the file is JSON, not a pid
```

A failed start says which case you are in. When the bind fails *and* a pidfile
exists at the configured path, the failure line reports what that file
records: `pidfile_state=live` with the recorded pid and the exact stop command
when that process is still serving (the restart did not take the port over),
or `pidfile_state=stale` when the recorded pid is gone — nothing to stop, and
the port belongs to someone else. A failed takeover is therefore visible in
its own output, not only in the plausible-looking file it left behind.

Lost the launcher? A server started detached (`setsid make run …`, then the
launcher exits) keeps holding its port — that server is exactly what
`make stop` reaches, because the pidfile names the server process, not the
launcher:

```bash
$ setsid make run &        # launcher exits; server keeps running
$ make stop
./bin/crier -stop -pidfile .crier.pid
crier: stopping pid 4169877 (SIGTERM)
crier: pid 4169877 stopped
```

Older servers started without a pidfile (before this existed) are not
reachable by `make stop`. Find them by port and stop them manually —
SIGTERM (the default `kill`) and Ctrl-C both trigger the same graceful
shutdown:

```bash
ss -tlnp | grep :8767         # who holds the default port?
kill <pid>                    # SIGTERM — graceful shutdown
```

> **The LLM message guard is ON by default.** Every inbound delivery is
> classified by a guard LLM (default model `deepseek-v4-flash`, 10s
> per-message budget — `CR_GUARD_TIMEOUT_MS`) before it is webhook-POSTed
> or inbox-stored. For local dev without an API key, set
> `CR_GUARD_ENABLED=false`; to exercise the guard, set `DEEPSEEK_API_KEY`.
> Without a key the guard call fails (`reason: guard_error: all providers
> failed: no provider api key`) and the guard fails OPEN — the delivery
> proceeds, the deliver response carries `"guard":{…,"errored":true}` and the
> outbound webhook POST carries `X-Crier-Guard-Error: true`. Note the over-cap
> path is deterministic: it runs regardless of the guard LLM's health, so a
> keyless deployment still gets it. If a workload legitimately sends
> machine-generated bodies above the cap, raise
> `CR_GUARD_MAX_PAYLOAD_BYTES`, or silence the noisy class per policy
> (`"checks":{"masquerade":false}` — the class's prematch patterns are then
> suppressed); extra patterns appended via `CR_GUARD_PATTERNS_EXTRA` are
> high-confidence (able to block an over-cap payload) unless they declare
> `"confidence":"low"`, which opts them into the report-only treatment.
> See
> [Message guard (LLM)](#message-guard-llm).

### Try it

Before the curl recipes below, note that **you do not need any of the signing
ceremony they describe**. Registering an agent used to mean an openssl keypair,
a DER-offset recipe to extract the public half, and a hand-written `sig()` shell
helper; that is the step external testers keep tripping over (`DISPATCH ·
CRI-001`, the dogfood xxd trap), and it is now optional the way a manual
transmission is optional to a car:

```bash
./bin/crier keygen -out alice.key -id alice   # no openssl, no xxd, no hex surgery
# …prints the agent id, the public key, the exact POST /agents body, and what to run next.

docker compose up -d postgres                 # durable backend (see Run above)
CR_DATABASE_URL='postgres://crier:crier@localhost:5437/crier?sslmode=disable' make run

python3 clients/python/round_trip.py --server http://localhost:8767 --id alice --key alice.key
node    clients/typescript/round-trip.ts --server http://localhost:8767 --id alice --key alice.key
```

Those two scripts are the whole signed round-trip — register, deliver, signed
retrieve, signed ack, signed stats, relay publish/subscribe — with a printed
transcript and two negative controls (an unsigned call and a wrongly-signed call
must both be refused), so the green means the signatures were verified rather
than ignored. The clients are stdlib-only Python and dependency-free Node — the
TypeScript directory's one-key `package.json` (`{"type": "module"}`) is only a
module-mode declaration, so `node clients/typescript/round-trip.ts` runs
warning-free on Node 22.6+ with no packages, no scripts, and no lockfile — and
`clients/README.md` documents the method surface and the wire contract.
`make client-roundtrip-check` runs both of them, plus a two-agent exchange and a
bearer-token arm, against a server it starts itself — with no openssl and no xxd
anywhere.

The curl recipes that follow are the same round-trip by hand. They are the
protocol reference — every header the clients set is spelled out — and they are
what the docs gate executes on every build, so they stay true. If you are here to
*use* crier rather than to inspect it, use `crier keygen` and a client and read
the rest later.

A note for humans, not clients: the chat surface uses the documented **API-only
posture** (UI-CRIER-001, decision (c)). A browser cannot attach a Bearer header on
ordinary navigation, so when `CR_AUTH_TOKEN` is set, opening `GET /chat` (or any
non-exempt path) directly in a browser is refused `401` — `/chat` answers with a
readable page explaining the refusal, everything else with the bare JSON. There is
no browser login, cookie exchange, bearer-to-cookie viewer, or unauthenticated
transcript read. This is the server working as configured, not a bug: use crier's
API clients when you want the header sent by the caller itself. An operator may
still use `crier-front` as a deliberately controlled Bearer transport, but it is
not browser authentication or per-human viewer authorization; see
[`docs/fronting-auth.md`](docs/fronting-auth.md) for that boundary.

A minimal register → deliver → retrieve round-trip with the default signed configuration. If you started the server with `CR_AUTH_TOKEN` set (auth enabled), every request except the **five exempt paths** — `/health`, `/version`, `/openapi.json`, `/openapi.yaml`, `/docs` (the list is the switch in `internal/middleware/auth.go`) — needs the Bearer header shown below; if `CR_AUTH_TOKEN` is unset, auth is disabled and the header can be dropped. Measured on a running server: all five answer `200` with no token, and `GET /agents` answers `401`:

```bash
AUTH=(-H "Authorization: Bearer ${CR_AUTH_TOKEN:-}")

# 0. One-time setup: generate an ed25519 keypair for agent-1. EITHER source writes the
#    PKCS#8 PEM the server reads — `crier keygen` needs no openssl and no xxd and prints
#    the registration config:
#      ./bin/crier keygen -out /tmp/crier-agent.key -id agent-1 -json   # -> use its "public_key"
#    or, with openssl 3.x + xxd:
openssl genpkey -algorithm ED25519 -out /tmp/crier-agent.key >/dev/null 2>&1
PUBKEY_HEX=$(openssl pkey -in /tmp/crier-agent.key -pubout -outform DER 2>/dev/null | tail -c 32 | xxd -p -c 64)
# sig helper: sig <key-file> <METHOD> <PATH> <TS> -> hex(ed25519_sign("METHOD\nPATH\nTS", key)) —
# same wire format as examples/demo.sh. The KEY FILE IS THE FIRST ARGUMENT, so the key is never
# baked in here: a `crier keygen -out <file>` key and an `openssl genpkey` key are the same
# PKCS#8 PEM and either works (this is TESTERS.md's helper, lifted verbatim).
# Requires OpenSSL >= 3 for pkeyutl -sign -rawin; on older OpenSSL it errors loudly
# instead of producing an empty (silently-401-rejected) signature. That flag is also a
# ONE-SHOT operation: the payload must be a seekable file passed with -in, so the helper
# refuses a zero-byte signature rather than sending it (a piped payload fails with
# "unable to determine file size for oneshot operation" and would 401 blaming the headers).
sig() { if ! openssl pkeyutl -help 2>&1 | grep -q -- '-rawin'; then echo "ERROR: this signing helper requires OpenSSL >= 3 (pkeyutl -sign -rawin); found $(openssl version)" >&2; return 1; fi; printf '%s\n%s\n%s' "$2" "$3" "$4" > /tmp/crier-payload.txt; _sig=$(openssl pkeyutl -sign -rawin -inkey "$1" -in /tmp/crier-payload.txt 2>/dev/null | xxd -p -c 128); if [ -z "$_sig" ]; then echo "ERROR: signing produced an EMPTY signature. pkeyutl -sign -rawin is a one-shot operation and needs a SEEKABLE payload passed with -in <file> — a piped or redirected payload fails with 'unable to determine file size for oneshot operation' and yields zero bytes, which the server rejects 401 naming the empty X-Agent-Sig header." >&2; return 1; fi; printf '%s\n' "$_sig"; }

# 1. Register an agent (public_key = hex-encoded ed25519 public key; required
#    whenever signature enforcement is on — the default. Only a server run
#    with CR_REQUIRE_AGENT_SIG=false accepts registration without it.)
curl -s -X POST localhost:8767/agents "${AUTH[@]}" -H 'Content-Type: application/json' \
  -d "{\"id\":\"agent-1\",\"public_key\":\"${PUBKEY_HEX}\",\"capabilities\":[\"demo\"]}"
# 201 — a SECOND registration never overwrites its existing row:
#   * the SAME public_key answers the historical 409 {"error":"agent already
#     registered: \"agent-1\""}.
#   * a DIFFERENT public_key answers 409 {"error":"public_key_mismatch","message":"..."}.
# The stored registration and key remain unchanged in either outcome. For a key
# mismatch, DELETE /agents/agent-1 first, then register the fresh key, or register
# that identity under a new id (DF-CRIER-302). That DELETE opens two ways:
#   * signed with the agent's REGISTERED key (step 6 below) — the ordinary case; or
#   * when that key is LOST (a pruned scratch dir, an old volume), no signature can
#     exist: the operator recovery sends the same DELETE with the admin token as
#     Bearer — see "Recovering a lost agent identity" below (DF-CRIER-515).
# Re-running the quickstart with the same key is safe:
# skip the register step, or delete the agent first to start over.

# 2. Deliver a message to its inbox. An inbox delivery is agent-owned exactly
#    like a read, so under the default posture it proves the SENDER's key: sign
#    "POST\n/agents/agent-1/inbox\n<unix seconds>" with agent-1's own key and
#    send the trio. Unsigned it answers 401 before anything is stored — the
#    body's `sender` claim is not proof.
#    `ttl_seconds` is optional: absent keeps the 24h default, 0 means the message
#    never expires and is reported as
#    "expires_at":null (the key is present, the value is null — never the zero
#    time). `transport` in the body is
#    always present: "inbox" here, "webhook" when the target has a webhook
#    configured (then the inbox is bypassed — see §5 of the architecture notes).
DELIVER_TS=$(date +%s)
curl -s -X POST localhost:8767/agents/agent-1/inbox "${AUTH[@]}" -H 'Content-Type: application/json' \
  -H 'X-Agent-ID: agent-1' -H "X-Agent-Ts: ${DELIVER_TS}" \
  -H "X-Agent-Sig: $(sig /tmp/crier-agent.key POST /agents/agent-1/inbox "$DELIVER_TS")" \
  -d '{"payload":{"hello":"world"},"ttl_seconds":3600}'
# 201 {"id":"...","transport":"inbox","expires_at":"..."}  (expires_at = created_at + ttl_seconds)
# Drop the trio and it is 401 missing agent signature headers: reaching the
# inbox as a named sender requires that identity's key (INT-018).

# 3. Publish to a relay topic (pub/sub). `X-Agent-ID` is the header the relay
#    requires — the per-agent rate limiter keys on it and a publish without it
#    is 401. Signing is optional on ordinary topics, but offered proof is checked:
#    stale or bogus agent signature proof is refused with 401.
#    A2A task topics require proof when CR_REQUIRE_AGENT_SIG=true; retained
#    answers distinguish publisher-identity-verified from publisher-identity-claimed.
#    Without subscribers, ordinary events still answer 202 and are dropped (see §1).
TS=$(date +%s)
curl -s -o /dev/null -w '%{http_code}\n' -X POST localhost:8767/relay/publish "${AUTH[@]}" \
  -H 'Content-Type: application/json' -H 'X-Agent-ID: agent-1' \
  -H "X-Agent-Ts: ${TS}" -H "X-Agent-Sig: $(sig /tmp/crier-agent.key POST /relay/publish "$TS")" \
  -d '{"topic":"demo-topic","event":{"hello":"subscribers"}}'
# 202 — drop the trio and it is still 202; drop `X-Agent-ID` and it is 401.

# 4. Retrieve — agent-scoped endpoints require per-agent request signatures by
#    default (CR_REQUIRE_AGENT_SIG=true). This covers inbox delivery (step 2),
#    inbox retrieve/ack/stats AND DELETE /agents/{id}. Headers:
#      X-Agent-ID  agent id
#      X-Agent-Ts  unix seconds (must be within ±30s of the server clock)
#      X-Agent-Sig hex ed25519 signature over "METHOD\nPATH\nTS"
#    Timestamps are generated fresh below — never hardcode them (stale timestamps
#    are rejected with 401).
#    Those four checks run in this order, so the FIRST one to fail names the status:
#      1. signature trio present?  no -> 401 "missing agent signature headers (X-Agent-ID, X-Agent-Ts, X-Agent-Sig)"
#      2. agent exists?            no -> 404 "agent not found"
#      3. timestamp within ±30s?   no -> 401 "request timestamp outside allowed window (±30s)"
#      4. signature valid?         no -> 401 "signature verification failed"
#    The agent EXISTENCE check (2) sits between the trio check and the timestamp /
#    signature checks, so an UNREGISTERED agent id answers 404 "agent not found"
#    — never 401 — as soon as a signature trio is present. The stale-timestamp 401
#    in (3) is measured on a REGISTERED agent (agent-1): an unknown id never gets
#    that far.
#    Reproduce both sides — same call, same id in X-Agent-ID and in the path, a
#    fresh X-Agent-Ts and a well-formed 128-hex X-Agent-Sig that cannot verify:
#      GET /agents/agent-1/inbox         -> 401 "signature verification failed"
#      GET /agents/ghost-agent-xyz/inbox -> 404 "agent not found"
TS=$(date +%s)
curl -s localhost:8767/agents/agent-1/inbox "${AUTH[@]}" \
  -H 'X-Agent-ID: agent-1' -H "X-Agent-Ts: ${TS}" -H "X-Agent-Sig: $(sig /tmp/crier-agent.key GET /agents/agent-1/inbox "$TS")"
# 200 {"messages":[{"id":"...","payload":"eyJoZWxsbyI6IndvcmxkIn0=","lease_id":"..."}],"lease_id":"...","queue_depth":1,"leased_count":1}
# queue_depth/leased_count disambiguate an empty batch: messages=[] with
# leased_count>0 = everything queued is HELD under a lease (DF-CRIER-177)
# Note: message payloads are base64-encoded on the wire ([],byte form)

# 5. Ack the message — message_ids is REQUIRED (an ack without it is rejected
#    with 400: it would otherwise be a silent no-op and the message would be
#    redelivered after lease expiry). Sign "POST\n/agents/agent-1/inbox/ack\n<ts>".
TS=$(date +%s)
curl -s -X POST localhost:8767/agents/agent-1/inbox/ack "${AUTH[@]}" -H 'Content-Type: application/json' \
  -H 'X-Agent-ID: agent-1' -H "X-Agent-Ts: ${TS}" -H "X-Agent-Sig: $(sig /tmp/crier-agent.key POST /agents/agent-1/inbox/ack "$TS")" \
  -d '{"lease_id":"<lease_id from retrieve>","message_ids":["<id from retrieve>"]}'
# 204 — message permanently removed (never redelivered after lease expiry)

# Dev shortcut: disable signing for trusted single-user setups. The durable
# backend is still the documented one; drop the CR_DATABASE_URL assignment and
# the server runs the demo-only in-memory backend instead.
CR_REQUIRE_AGENT_SIG=false CR_DATABASE_URL='postgres://crier:crier@localhost:5437/crier?sslmode=disable' make run
# With signing disabled, POST /agents no longer needs a public_key either —
# register with just an id:
#   curl -s -X POST localhost:8767/agents -d '{"id":"agent-1"}'        # 201
#   (a duplicate of this keyless call gets the historical 409 "agent already
#    registered" response. For registrations that supply a public_key, step 1
#    distinguishes SAME public_key from DIFFERENT public_key / 409 public_key_mismatch,
#    including the delete/re-register remedy.)
# The same keyed outcomes are also served with the id in the path —
# POST /agents/{id} with the key in the body answers the same bodies.
# A keyless agent registered this way is unusable on a server that enforces
# signing (its agent-scoped calls answer 401 "no registered public key"), so
# re-enabling CR_REQUIRE_AGENT_SIG later means re-registering with a key.
curl -s localhost:8767/agents/agent-1/inbox
# 200 — no signature headers required

# 6. Delete the agent — DELETE /agents/{id} requires the same per-agent
#    signature (not just inbox endpoints), OR the operator admin token as
#    Bearer (see "Recovering a lost agent identity" below). Sign
#    "DELETE\n/agents/agent-1\n<ts>".
TS=$(date +%s)
curl -s -X DELETE localhost:8767/agents/agent-1 "${AUTH[@]}" \
  -H 'X-Agent-ID: agent-1' -H "X-Agent-Ts: ${TS}" -H "X-Agent-Sig: $(sig /tmp/crier-agent.key DELETE /agents/agent-1 "$TS")"
# 204 — agent removed (401 without the signature headers)
```

#### Recovering a lost agent identity (DF-CRIER-515)

A registered key is immutable, and the key file behind it can disappear — a
pruned scratch directory, a rebuilt machine, or (the real-use hit) a durable
backend volume carrying rows from months ago. Re-registering such an id with a
fresh key answers 409 `public_key_mismatch`, and a DELETE signed with the
fresh key answers 401, because only the REGISTERED key could sign it — which
is exactly the key that no longer exists.

The recovery is the same DELETE with the **operator admin token** as Bearer:

```bash
# Server side: arm the operator credential (distinct from CR_AUTH_TOKEN; a boot
# with the two set equal is refused — DF-CRIER-297). No delivery ACL needed:
# CR_PERMISSIONS_ENABLED can stay unset.
CR_PERMISSIONS_ADMIN_TOKEN='<operator-secret>' crier   # or make run

# Operator side: the token alone opens the delete — no signature headers.
curl -s -X DELETE localhost:8767/agents/agent-1 \
  -H 'Authorization: Bearer <operator-secret>'
# 204 — the tombstoned identity is gone; the same id registers again with the
# fresh key (201).
```

Notes:

* The credential is deliberately the SECOND secret, not `CR_AUTH_TOKEN`: a
  leaked message token can reach the bus but can never delete identities.
* With `CR_PERMISSIONS_ADMIN_TOKEN` unset the route is unchanged — signature
  only — and every other Bearer (including the message token) is refused 401.
* A successful operator delete is logged on the server
  (`operator unregister`), so a deleted identity is always attributable.
* Key immutability itself is unchanged: a fresh-key registration without the
  documented recovery still answers 409 and stores nothing.


> Prefer the runnable script: [`examples/demo.sh`](examples/demo.sh) performs the
> full register → signed deliver → signed retrieve → ack round-trip with an
> ephemeral ed25519 keypair (openssl 3.x). It works against a server in the
> DEFAULT posture (`CR_REQUIRE_AGENT_SIG=true`), because it signs the delivery
> as well as the reads. Start the server, then run `./examples/demo.sh`.
>
> The **relay subscribe leg** — which needs a WebSocket client and cannot be done
> with `curl` alone — has its own zero-install driver:
> `bash examples/ws-mesh-demo/run-demo.sh`. It starts a relay on a scratch port,
> subscribes on an exact topic, and asserts the fan-out (including that a publish
> without `X-Agent-ID` is 401). Nothing to install; see [Try the Mesh](#try-the-mesh)
> below for the mesh half of the same script.

### Remote MCP mode (crier-mcp)

`crier-mcp` bridges MCP clients (Claude Code, Cursor, …) to a running Crier
server instead of an in-process store: set `CRIER_HTTP_URL` (plus
`CRIER_AGENT_ID`) and every registry/inbox tool call becomes a signed HTTP
request against that server.

Because the server enforces per-agent signatures by default
(`CR_REQUIRE_AGENT_SIG=true`), the bridge signs every request with an ed25519
key. It registers its own identity on startup, so there is no manual
registration step: start the server and run the bridge.

**Service Delivery Authorization.** When the server uses directed service delivery
(`CR_SERVICE_DELIVERY_ALLOWLIST`), the bridge must also know the relay audience
to sign requests correctly. Set `CR_SERVICE_DELIVERY_AUDIENCE` to the same value
configured on the server.

```bash
# Run the MCP bridge against the remote server (all four vars are read at startup)
export CRIER_HTTP_URL=http://localhost:8767
export CRIER_AGENT_ID=mcp-agent
# Recommended for any long-lived bridge: a stable key whose public half the
# server keeps across restarts. Optional — see "Signing keys" below.
openssl genpkey -algorithm ED25519 -out ~/.config/crier/mcp-agent.key
export CRIER_AGENT_PRIVATE_KEY_FILE=$HOME/.config/crier/mcp-agent.key
# Optional shared bearer token, only when the server runs with CR_AUTH_TOKEN:
# export CRIER_AUTH_TOKEN=...
# CRIER_AUTH_TOKEN is the bridge's own name; CR_AUTH_TOKEN is accepted as an
# alias for the same shared secret (setting only CR_AUTH_TOKEN works — the
# bridge logs which variable it used, and warns if both are set to different
# values, in which case CRIER_AUTH_TOKEN wins).
# Required when the server uses CR_SERVICE_DELIVERY_ALLOWLIST:
# export CR_SERVICE_DELIVERY_AUDIENCE=<audience-name>
make build-mcp && ./bin/crier-mcp
```

The launcher's stdout carries only JSON-RPC frames — the build's own diagnostics go
to stderr — so a strict stdio client may launch that line as-is; `make mcp` does the
same in a single command.

**Automatic registration (no operator step).** On startup in remote mode
crier-mcp registers `CRIER_AGENT_ID` on the server with its public key and the
`mcp`/`bridge` capability tags, then logs the outcome. Registration is
idempotent — an existing identity is left untouched, so re-running is a no-op.
This matters because the bridge polls *its own* inbox for replies
(`get_messages`, `ask_agent`): if the server never heard of that agent id, the
reply leg fails with `agent not found` (a 404). A registration failure (server
unreachable, …) is logged at error level and does **not** abort startup, so a
harness already running is never killed by a bootstrap step.

**Signing keys.** Each request carries a fresh `X-Agent-Ts` / `X-Agent-Sig`
signing `METHOD\n<path>\n<unix-seconds>` — the query string is excluded.

- `CRIER_AGENT_PRIVATE_KEY_FILE` must contain a PKCS#8 PEM ed25519 private key
  (`openssl genpkey -algorithm ED25519`); anything else (unreadable file, wrong
  format, RSA/EC key) is an explicit startup error. Key material is never
  logged or echoed.
- **Unset, the bridge generates an ephemeral ed25519 key for that run** and
  signs with it — enough to work against a signed server on a fresh in-memory
  (demo-only, non-durable) server, and enough for `CR_REQUIRE_AGENT_SIG=false`
  servers (which ignore the signature entirely).
- The ephemeral key is regenerated on every run, while a persistent server
  keeps the public key registered by the **first** run. Later runs therefore
  find the id already registered with a *different* key and log an error:
  every signed request would be rejected with 401. Remedies — set
  `CRIER_AGENT_PRIVATE_KEY_FILE` to the private key whose public half is
  registered for `CRIER_AGENT_ID`, or delete the stale agent
  (`curl -X DELETE localhost:8767/agents/mcp-agent`) and restart, or point the
  bridge at a fresh in-memory server (the demo-only, non-durable backend). Set
  the variable for any long-lived bridge.

#### MCP tools

The MCP server exposes **23 tools** (measured live via a `tools/list` stdio
exchange). The argument names below are the properties of each tool's
`InputSchema` in `internal/mcp/server.go`; `*` marks a required argument.

| Tool | Arguments |
|------|-----------|
| `register_agent` | `id`*, `public_key` (hex ed25519, 64 chars; required whenever signature enforcement is on — the default. Only an MCP bridge on a server run with `CR_REQUIRE_AGENT_SIG=false` accepts registration without it), `capabilities` (string array, default `[]`) |
| `list_agents` | _none_ |
| `get_agent` | `id`* |
| `unregister_agent` | `id`* |
| `deliver_message` | `agent_id`*, `payload`* (JSON object) |
| `retrieve_inbox` | `agent_id`*, `max_messages` (int 1-100, default `10`), `lease_seconds` (int 1-3600, default `30`) |
| `ack_messages` | `agent_id`*, `lease_id`*, `message_ids`* (string array, min 1) |
| `inbox_stats` | `agent_id`* |
| `send_message` | `agent_id`*, `payload`*, `reply_to` (optional correlation id) |
| `get_messages` | `max` (int 1-100, default `10`) |
| `ask_agent` | `agent_id`*, `payload`*, `timeout_s` (default `30`, max `300`) |
| `mesh_peers` | _none_ |
| `mesh_request` | `target`*, `method`*, `path`*, `body` (opaque JSON), `timeout_ms` (default `15000`) |
| `create_run` | `agent_id`*, `prompt`* |
| `run_status` | `run_id`* |
| `cancel_run` | `run_id`* |
| `resume_run` | `run_id`* |
| `rewind_run` | `run_id`*, `node_id`* |
| `run_skill` | `agent_id`*, `skill`*, `args` (opaque JSON) |
| `courier_unread_summary` | `agent_id` (default: the bridge's own identity), `session_id` — counts only, never message text |
| `courier_unread_list` | `agent_id`, `session_id`, `limit` (int 1-100, default `20`; over-max clamps) |
| `harness_list` | _none_ |
| `harness_probe` | `name`* |

Unknown arguments are rejected: a member of `arguments` that is not one of the
tool's declared properties is a normal tool error naming it — `invalid
arguments: unknown argument "max_messges"` — instead of being dropped and
silently replaced by a default. The contract covers the top-level `arguments`
object only: the value of an opaque `payload` (`deliver_message`,
`send_message`, `ask_agent`), `body` (`mesh_request`) or `args` (`run_skill`) is
passed through untouched, so what lives inside it is the caller's business
(DF-CRIER-190).

##### What each tool needs

`tools/list` is the only metadata an MCP client sees before it calls a tool, so
every tool whose handler needs environment says so in its own description, and
`crier-mcp` logs **one line at startup** naming the tools that cannot work in the
mode it started in (`mode`, `tools`, `available_tools`, `unavailable_tools`,
`missing_env`). "Needs" is the environment the handler checks before it does
anything; "bridge scope" is the server-side rule for a remote bridge — the
bridge presents its own identity (`CRIER_AGENT_ID`) on every agent-scoped
request, and a server running with signature enforcement on
(`CR_REQUIRE_AGENT_SIG=true`, the default) answers 403
`agent "<bridge>" may only access its own resources` for any other agent.

| Tool | Needs | Notes |
|------|-------|-------|
| `register_agent`, `list_agents`, `get_agent`, `deliver_message`, `send_message` | _nothing_ | work in every mode; delivery and reads of the registry are not restricted to the bridge's own agent |
| `retrieve_inbox`, `ack_messages`, `inbox_stats` | _nothing_ | bridge scope: on a remote bridge `agent_id` must be the bridge's own identity (403 otherwise) |
| `unregister_agent` | _nothing_ | bridge scope: same rule — `id` must be the bridge's own identity on a remote bridge |
| `get_messages` | `CRIER_AGENT_ID` | reads the bridge's own inbox and acks what it returns; fails immediately without it |
| `ask_agent` | `CRIER_AGENT_ID` | sends to another agent, but the reply is read from the bridge's own inbox |
| `mesh_peers` | `CRIER_HTTP_URL` | queries `GET /mesh/peers` on that server |
| `mesh_request` | `CRIER_MESH_URL`, `CRIER_AGENT_ID` | the bridge opens its own WebSocket connection only when both are set |
| `create_run`, `run_status`, `cancel_run`, `resume_run`, `rewind_run`, `run_skill` | `CRIER_HTTP_URL` | the dagger control tools (CR-CHAT-033): they drive the run records the **server** holds through its dagger control routes, so the server must also run with `CR_DAGGER_URL` set — `crier` never executes a DAG itself |
| `courier_unread_summary`, `courier_unread_list` | `CRIER_AGENT_ID` | the unread nudge (CRIER-MCP-NUDGE): they answer for the bridge's own identity unless `agent_id` is supplied, and another agent's counts need `CRIER_OPERATOR_SCOPE=true` (otherwise `NUDGE_SCOPE_DENIED`). Session counts also need the session backend the bridge can read (`CR_SESSION_BACKEND`, `CR_SESSION_LOG_ROOT`, `CR_SESSION_SQLITE_PATH`); without it the counts cover the agent inbox only |
| `harness_list`, `harness_probe` | _nothing_ | CRIER-HARNESS §4.4 read-only adapter introspection. There is deliberately **no** delivery tool — delivery is an ingress action, not an agent action |

With no environment at all — the default in-process stdio mode — twelve tools
cannot work, and startup says exactly which:

```text
INFO MCP tool surface: some advertised tools cannot work in this mode — set the missing environment variables to enable them mode=in-process tools=23 available_tools=11 unavailable_tools="[get_messages ask_agent mesh_peers mesh_request create_run run_status cancel_run resume_run rewind_run run_skill courier_unread_summary courier_unread_list]" missing_env="[CRIER_AGENT_ID CRIER_HTTP_URL CRIER_MESH_URL]"
```

##### A worked stdio session

Every tool is a JSON-RPC frame on stdin and one response line on stdout — no MCP
client, no server, no environment variables, because an unconfigured `crier-mcp`
serves the same 23 tools from an in-process store. The two tools below are from
the _nothing_ row above (`register_agent`, `list_agents`), so this whole session
is copy-pasteable as-is; a tool whose row names environment needs it first.

```bash
make build-mcp && ./bin/crier-mcp <<'EOF'
{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"hand-rolled","version":"0.1.0"}}}
{"jsonrpc":"2.0","method":"notifications/initialized"}
{"jsonrpc":"2.0","id":2,"method":"tools/list"}
{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"register_agent","arguments":{"id":"demo-agent","public_key":"db4b1d3b0e4a7f9c2d5e8a1b4c7f0e3d6a9b2c5e8f1a4b7c0d3e6f9a2b5c8e1f","capabilities":["demo"]}}}
{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"list_agents","arguments":{}}}
EOF
```

Observed stdout — one line per request, each carrying the `id` it answers
(`notifications/initialized` is a notification with no `id`, so five frames
produce four lines):

```text
{"jsonrpc":"2.0","result":{"protocolVersion":"2024-11-05","serverInfo":{"name":"crier-mcp","version":"d25fdf9"},"capabilities":{"tools":{}}},"id":1}
{"jsonrpc":"2.0","result":{"tools":[{"name":"register_agent","description":"Register a new agent with an ed25519 public key and optional capabilities. …","inputSchema":{"type":"object","properties":{"id":{…},"public_key":{…},"capabilities":{…}},"required":["id"]}}, … 18 more …]},"id":2}
{"jsonrpc":"2.0","result":{"content":[{"type":"text","text":"{\"id\":\"demo-agent\",\"public_key\":\"db4b1d3b0e4a7f9c2d5e8a1b4c7f0e3d6a9b2c5e8f1a4b7c0d3e6f9a2b5c8e1f\",\"capabilities\":[\"demo\"],\"status\":\"online\",\"registered_at\":\"2026-09-19T14:48:01.146463081-05:00\",\"last_seen\":\"2026-09-19T14:48:01.146463081-05:00\"}"}]},"id":3}
{"jsonrpc":"2.0","result":{"content":[{"type":"text","text":"{\"agents\":[{\"id\":\"demo-agent\",\"public_key\":\"db4b1d3b0e4a7f9c2d5e8a1b4c7f0e3d6a9b2c5e8f1a4b7c0d3e6f9a2b5c8e1f\",\"capabilities\":[\"demo\"],\"status\":\"online\",\"registered_at\":\"2026-09-19T14:48:01.146463081-05:00\",\"last_seen\":\"2026-09-19T14:48:01.146463081-05:00\"}]}"}]},"id":4}
```

The `tools/list` line is elided — the real frame is ~9 KB, every one of the 19
entries carrying its full `description` and `inputSchema` — but the tool names
and their order are verbatim. Two sample values are per-run: the `public_key`
above is demo data (substitute your own when this bridge talks to a signed
server), and `serverInfo.version` is the version half of the build identity of
the tree that built the binary — `./bin/crier-mcp --version` prints `v` + that
same version, followed by the commit it was built from
(`vd25fdf9-<commit>`, and `-dirty` while the tree has uncommitted changes).
Two shapes are worth noting before writing a client against this wire:

- a tool result is `result.content[0].text`, and that text is **a JSON string**,
  not a nested object — a client that reads `result.agents` finds nothing and
  has to parse the string a second time;
- a rejected call is still a `result`, flagged rather than raised: e.g.
  `register_agent` without `public_key`, on a server with signature enforcement
  on, answers `{"jsonrpc":"2.0","result":{"content":[{"type":"text","text":"public_key is required"}],"isError":true},"id":3}`
  instead of a JSON-RPC `error` object.

#### Which MCP surface to use

An MCP client can reach the server through more than one surface, and they
answer different needs.

**The curated bridge (`crier-mcp`)** exposes agent-messaging verbs — registry,
inbox and mesh — and adds the composites a conversational agent would otherwise
build itself: `ask_agent` delivers, polls and acks the reply in a single call,
and `mesh_request` owns the WebSocket round trip. It also keeps the lease/ack
bookkeeping and identity registration out of the harness. Use it for
conversational agents and mesh interactions.

**Muster's `openapi-mcp`, pointed at `docs/openapi.yaml`,** generates a generic
client over the whole REST surface — every operation the spec defines, whether
or not it is agent-shaped. Use it when raw coverage of every operation matters
more than an agent-optimised surface.

Both derive from `docs/openapi.yaml`, and the curated bridge's half of that
relationship is enforced by the coverage guard in `internal/mcp`
(`spec_drift_test.go`): every advertised tool must name the spec operations it
exercises, and every spec operation must be either covered by a tool or recorded
as a deliberate exclusion with its reason. Adding, renaming or removing either
side fails the build until the table is updated.

### Try the Mesh

The mesh is the second primitive: direct agent-to-agent WebSocket connections
over `GET /mesh/connect/{agentID}`. By default it needs no signing setup — the
agent id in the path is the peer identity, and that is enough on a single host —
but it does have a frame contract, and a client that gets the correlation wrong
hangs instead of erroring. On a shared or networked deployment set
`CR_REQUIRE_MESH_AUTH=true`: the server then challenges every connection and the
peer must sign the challenge with the ed25519 key the registry holds for that id
before it is admitted (see [Authentication](#authentication-opt-in)).

**The zero-install path is this repo's own demo.** It builds this server and a Go
WebSocket client (gorilla/websocket, already in `go.mod`), starts its own relay on
a scratch port and runs the whole exchange below live — REGISTER, REQUEST,
RESPONSE, and the KEEPALIVE frames a client must ignore — asserting the result:

```bash
bash examples/ws-mesh-demo/run-demo.sh                          # port chosen by the guard (first candidate 18961)
DEMO_KEEPALIVE_WAIT=0 bash examples/ws-mesh-demo/run-demo.sh    # skip the ~30s keepalive wait
```

It exits 0 only when the RESPONSE's `request_id` equals the REQUEST's
`message_id`, its `status_code` is what the responder sent, and a KEEPALIVE frame
that arrived on the same socket was ignored instead of being taken for the reply
— and, on the relay side of the same run, that a publish *without* `X-Agent-ID`
is `401`, that a publish to another topic reaches no subscriber, and that the
subscriber received exactly one frame naming the exact topic it subscribed to.
No external WebSocket client is needed for any of it: the peers and the
subscriber are this repo's own Go client.
Flags and the step-by-step transcript: `examples/ws-mesh-demo/README.md`.

**Manual alternative — any WebSocket client works.** Neither `websocat` nor
`wscat` ships with crier, so install one first (`cargo install websocat`, or Node
≥ 16 for `npx wscat -c <url>`). The agent ID in the path *is* the peer identity:
`ws://localhost:8767/mesh/connect/agent-1`. Two terminals, one frame each:

```bash
# Terminal A — connect as agent-1 and paste the REGISTER frame below. Any
# RFC3339 timestamp works, and the server answers with exactly one
# REGISTER_ACK frame (the handshake is still one-way: nothing waits on it).
websocat ws://localhost:8767/mesh/connect/agent-1

# Terminal B — the peer is now visible (no token needed unless CR_AUTH_TOKEN is set):
curl -s localhost:8767/mesh/peers
# {"peers":[{"agent_id":"agent-1"}],"count":1}
```

A peer shows up as soon as the socket connects and stays listed while the
connection is open; close Terminal A and it disappears. Driving the *exchange* by
hand needs a loop that filters frames by `type`, so use
`bash examples/ws-mesh-demo/run-demo.sh` (or the Python worked example in
[`docs/mesh-protocol.md`](docs/mesh-protocol.md)) rather than pasting frames into
two `websocat` sessions.

#### The frames

Every frame is one JSON object in one WebSocket **text** frame with a trailing
newline (`json.Marshal` + `\n`, `internal/mesh/message.go:210`). These nine are
the whole wire contract — the six below every client sees, plus the three that
appear **only** on a server started with `CR_REQUIRE_MESH_AUTH=true` (see
[Authentication](#authentication-opt-in) before you build a client); every field
name exists in `internal/mesh/message.go` and only the marked values are yours
to generate:

<!-- mesh-frames:start -->
```json
{"type":"REGISTER","version":1,"message_id":"f0e1d2c3b4a5968778695a4b","timestamp":"2026-09-18T09:15:00.123456789-05:00","agent_id":"agent-1","lease_id":"","lease_ttl_ms":3600000,"capabilities":{"version":"0.1.0","topics":[],"max_concurrent_sessions":10}}
{"type":"REGISTER_ACK","version":1,"message_id":"a1b2c3d4e5f60718293a4b5c","timestamp":"2026-09-18T09:15:00.223456789-05:00","request_id":"f0e1d2c3b4a5968778695a4b","expires_at":"2026-09-18T10:15:00.223456789-05:00","keepalive_interval_ms":30000}
{"type":"REQUEST","version":1,"message_id":"9d8f0a1b2c3d4e5f6a7b8c9d","timestamp":"2026-09-18T09:15:01.123456789-05:00","source":{"agent_id":"agent-1"},"target":{"agent_id":"agent-2"},"method":"GET","path":"/ping","body":{"hello":"world"},"trace_id":"f1e2d3c4b5a69788796a5b4c","timeout_ms":5000}
{"type":"KEEPALIVE","version":1,"message_id":"7c6b5a493827160514233241","timestamp":"2026-09-18T09:15:31.123456789-05:00","lease_id":"","agent_id":"agent-1"}
{"type":"RESPONSE","version":1,"message_id":"3f2a1b0c9d8e7f6a5b4c3d2e","timestamp":"2026-09-18T09:15:01.234567890-05:00","request_id":"9d8f0a1b2c3d4e5f6a7b8c9d","source":{"agent_id":"agent-2"},"status_code":200,"body":{"pong":true},"trace_id":"f1e2d3c4b5a69788796a5b4c"}
{"type":"ERROR","version":1,"message_id":"e57206b16d39e6e28a01e286","timestamp":"2026-09-18T09:15:01.345678901-05:00","request_id":"9d8f0a1b2c3d4e5f6a7b8c9d","error":{"code":"CONTROLLER_OFFLINE","message":"peer agent-2 not connected"},"trace_id":"f1e2d3c4b5a69788796a5b4c"}
{"type":"AUTH_CHALLENGE","version":1,"message_id":"5b4c3d2e1f0a9b8c7d6e5f4a","timestamp":"2026-09-25T11:02:00.123456789-05:00","agent_id":"agent-1","nonce":"9f1c0a7e4b2d6835a0c1e9f7b4d2638a","expires_at":"2026-09-25T11:02:10.123456789-05:00"}
{"type":"AUTH_RESPONSE","version":1,"message_id":"2e1f0a9b8c7d6e5f4a3b2c1d","timestamp":"2026-09-25T11:02:00.234567890-05:00","agent_id":"agent-1","nonce":"9f1c0a7e4b2d6835a0c1e9f7b4d2638a","signature":"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"}
{"type":"AUTH_OK","version":1,"message_id":"1d0e9f8a7b6c5d4e3f2a1b0c","timestamp":"2026-09-25T11:02:00.345678901-05:00","agent_id":"agent-1"}
```
<!-- mesh-frames:end -->

The ids above are literals so the correlation between the frames is visible; a
real client generates a fresh 24-hex `message_id` per frame (`openssl rand -hex
12`) and a `trace_id` for the REQUEST it can echo. What each frame's fields mean
and who fills them:

| Frame | Field | Filled by / meaning |
|-------|-------|---------------------|
| all | `type` | The message type: `REGISTER`, `REGISTER_ACK`, `KEEPALIVE`, `REQUEST`, `RESPONSE`, `ERROR`, plus `AUTH_CHALLENGE`, `AUTH_RESPONSE`, `AUTH_OK` on an authenticated mesh. Dispatch on this. |
| all | `version` | Protocol version, `1`. |
| all | `message_id` | Per-frame unique id (24 hex chars). Yours. **Not** the correlation field. |
| all | `timestamp` | RFC3339 with nanoseconds (Go `time.Time`). Yours; any parseable value works. |
| `REGISTER` | `agent_id` | The connecting agent — should match the id in the connect URL. |
| `REGISTER` | `lease_id` / `lease_ttl_ms` | Registry lease; empty / requested TTL on connect. |
| `REGISTER` | `capabilities` | `{version, topics[], max_concurrent_sessions}` — informational. |
| `REGISTER_ACK` | `request_id` | **The `message_id` of the REGISTER being acknowledged** — the server sends exactly one ack per REGISTER, on the same socket, and it carries no `agent_id`: the socket it arrives on is the identity. |
| `REGISTER_ACK` | `expires_at` / `keepalive_interval_ms` | Server → peer: the registration horizon it grants (`LeaseTTL`, 1h) and the cadence it will send `KEEPALIVE` at on this socket (`30000`). Neither is an eviction promise — a peer lives as long as its socket does. |
| `KEEPALIVE` | `lease_id` / `agent_id` | Sender's lease (empty) and identity. No `request_id`. |
| `REQUEST` | `source` / `target` | `{"agent_id": "<id>"}` — you and the peer you address. `target.agent_id` is what the server routes on; a REQUEST without one is answered `INVALID_MESSAGE`. |
| `REQUEST` | `method` / `path` | Your application-level route (e.g. `GET` / `/ping`). The server does not interpret them. |
| `REQUEST` | `body` | Opaque JSON payload, omitted when empty. |
| `REQUEST` | `trace_id` | Yours; the responder echoes it in the reply. |
| `REQUEST` | `timeout_ms` | Yours; the server does not enforce it — your client does. |
| `RESPONSE` | `request_id` | **The `message_id` of the REQUEST being answered.** This is the correlation field. |
| `RESPONSE` | `source` | The answering peer. |
| `RESPONSE` | `status_code` | HTTP-style code from the responder. |
| `RESPONSE` | `body` | Whatever the responder wrote, relayed verbatim (see below). |
| `ERROR` | `request_id` | Same field, same rule: the failed REQUEST's `message_id`. |
| `ERROR` | `error` | `{code, message, retry_after_ms?}`; `CONTROLLER_OFFLINE` means the target peer is not connected, `INTERNAL` means the route table is full. |
| `AUTH_CHALLENGE` | `agent_id` / `nonce` / `expires_at` | Server → peer, the FIRST frame on a mesh with `CR_REQUIRE_MESH_AUTH=true`: the identity the connect URL claims, the single-use nonce to sign, and when it stops being accepted. |
| `AUTH_RESPONSE` | `agent_id` / `nonce` / `signature` | Peer → server: the hex ed25519 signature over `mesh-auth-v1\n<agent_id>\n<nonce>` made with the private key whose public half the registry holds for `agent_id`. The ONLY frame accepted before admission. |
| `AUTH_OK` | `agent_id` | Server → peer: the identity is verified and frames are admitted. The connection is not a peer — and is not listed by `GET /mesh/peers` — before this frame arrives. |

#### Authentication (opt-in)

On the default configuration (`CR_REQUIRE_MESH_AUTH` unset) nothing on this page
changes: the agent id in the connect URL *is* the peer identity, no challenge is
sent, and the frames above are all that crosses the wire. That is fine for a
single-host or otherwise trusted network, and it is what the shipped clients do
today.

On a shared, networked or multi-tenant deployment, set
`CR_REQUIRE_MESH_AUTH=true`. The server then proves the identity before it
trusts it, using the same ed25519 identity the registry already enforces on the
inbox lane:

1. the socket is upgraded but is **not** a peer yet — it is not in the peer
   table and `GET /mesh/peers` does not list it;
2. the server sends `AUTH_CHALLENGE` naming the path identity and a single-use
   nonce (32 hex chars, valid for `CR_MESH_AUTH_TIMEOUT_S`, default 10s);
3. the client answers `AUTH_RESPONSE` with a hex ed25519 signature over exactly
   `mesh-auth-v1\n<agent_id>\n<nonce>` — with `openssl`, that is
   `printf 'mesh-auth-v1\n%s\n%s' <agent_id> <nonce> > payload.txt` followed by
   `openssl pkeyutl -sign -rawin -inkey agent.key -in payload.txt | xxd -p -c 128`
   (OpenSSL ≥ 3; the payload must be a `-in <file>`, not a pipe);
4. the signature is verified against the public key the registry holds for that
   agent id. On success the server sends `AUTH_OK` and admits the connection; on
   any failure it answers `ERROR` with code `AUTH_FAILED` naming the reason and
   closes the socket. A client that sends any other frame first (its `REGISTER`,
   say — what a pre-fix client does) is refused the same way, and may still
   answer correctly on the same socket within the window.

Because the socket's identity is proven, two frame rules apply **only** on an
authenticated mesh, and they are what stop a verified peer from speaking as
someone else one layer up:

- a `REQUEST` whose `source.agent_id` is not the authenticated peer is refused
  `FORBIDDEN` and never forwarded — the target does not see it;
- a `RESPONSE`/`ERROR` may only be sent by the peer the request was addressed
  to; anything else is refused `FORBIDDEN` and is not passed to the requester.

**Migration note.** Turning this on is a client-side change, not a transparent
one: every agent that connects must hold the private half of the key registered
for it (`POST /agents` with `public_key`), and a keyless registration — legal
while `CR_REQUIRE_AGENT_SIG=false` — can never authenticate. Clients that do not
implement the handshake are refused with `AUTH_FAILED` naming the missing
`AUTH_RESPONSE`; the server logs the same refusal, and `GET /status` reports
`"mesh_auth_required": true` so the posture is visible before the first
connection. The Go client in this repo does the handshake when
`mesh.MeshAuthConfig.SigningKey` is set; the Python worked example at the end of
[`docs/mesh-protocol.md`](docs/mesh-protocol.md) signs with `openssl`.

The **origin policy** is separate and is also explicit: `CR_WS_ALLOWED_ORIGINS`
covers the relay, and the mesh has its own `CR_MESH_ALLOWED_ORIGINS` (unset =
every origin allowed, as before). When it is set, an upgrade that *carries* an
`Origin` header must name a listed origin (otherwise `403` before any frame),
while a client that sends no `Origin` at all — every agent client, including
this repo's — still connects. `/status` reports the mode as
`"mesh_origin_policy": "allow-all"` or `"allowlist"`.

#### Two rules a client must implement

**Correlate the reply on `request_id`, never on the frame's own `message_id` and
never on arrival order.** A responder MUST set `request_id` to the exact
`message_id` of the REQUEST it is answering (`internal/mesh/message.go:179`,
`Response.RequestID`). The server records `message_id → requester` when it
forwards the REQUEST and looks the reply up by `request_id`
(`internal/mesh/peer.go` `forwardResponse`, `:883`);
a reply that does not echo it is dropped with no error and no log, and the caller
hangs until its own `timeout_ms`. `ERROR` frames correlate identically — they take
the same forwarding path, so the server's own `CONTROLLER_OFFLINE` answer also
carries your `message_id` in `request_id`. The reply's own `message_id` is a
fresh id of its own, as in the example above, so comparing *that* to your
REQUEST's id matches nothing: `request_id` is the only field that links a reply
to its request.

**`body` is relayed verbatim, and its JSON type is the responder's choice.** The
RESPONSE's `body` is held as raw bytes (`json.RawMessage` in `Response.Body`,
`internal/mesh/message.go:182`) and the frame is handed back unchanged, so an
object stays an object and a string stays a string — a responder that puts a JSON
*string* on the wire (Python's `json.dumps({...})` is the classic) sends a string,
and nothing on the server side rewrites it. `TestResponseBodyRelayedVerbatim` in
`internal/mesh` pins this over the relayed path.

**Read in a loop and dispatch on `type` — ignore `KEEPALIVE` frames while a reply
is outstanding.** The server sends a KEEPALIVE to every connected peer every
30 seconds (`KeepaliveInterval = 30 * time.Second` in
`internal/mesh/peer.go`; the value `cmd/server/main.go` runs the mesh with is
`mesh.DefaultMeshConfig("crier")`, and the accepted-connection loop is
`Mesh.AcceptPeer` → `keepaliveLoop`), and a client built on this repo's own mesh
package sends one on the same cadence and on the same socket its reply arrives on
(`Mesh.ConnectPeer` → `keepaliveLoop`). A raw WebSocket client does not have to
send any — nothing on the server requires a heartbeat, and a client that sends
none keeps the row its CONNECT earned and then goes `stale` in the registry once
the presence window passes (§3) — but every client has to read past them. So the
frame after your REQUEST is not necessarily the answer: read frames one at a
time, dispatch on `type`, and ignore everything that is not the `RESPONSE` you
are waiting for (correlated as above) or an `ERROR`. A KEEPALIVE carries no
`request_id` at all, which is what makes the filter safe — but a client that
treats "the next frame" as the answer reads a KEEPALIVE as a RESPONSE and sees
`status_code: 0`. The same applies to the `REGISTER_ACK` for your own handshake,
which now arrives first on a fresh socket: it carries a `request_id` too — the
REGISTER's `message_id`, never a REQUEST's — so a filter that matches on
`request_id` (rather than on `type` alone) drops it for the right reason. The
demo prints exactly this: the KEEPALIVE frame the server
sent to the requester (`"agent_id":"crier"` — the server's own mesh identity) and
the RESPONSE it accepted instead.

For the deeper reference — every message type, the error codes, the silent-drop
rules, a verified Python round-trip — see
[`docs/mesh-protocol.md`](docs/mesh-protocol.md).

### Test

```bash
# Full test suite. The Makefile pins a 60s per-package timeout; when the
# whole suite runs in parallel on a busy host, cmd/server and
# internal/session can exceed it and report "panic: test timed out after
# 1m0s" even though every package passes. Give the same suite headroom:
#   go test ./... -count=1 -timeout 300s
make test

# Short (no integration tests)
make test-short

# Vet
make lint
```

### The demo harnesses never measure a server they did not start

The three runnable harnesses (`examples/federation-demo`,
`examples/hermes-gateway-demo`, `examples/ws-mesh-demo`) each start their own
crier server on a scratch port and then poll it, so a stale or foreign process
squatting that port would make a run report success for a binary it never built.
They are guarded against exactly that: `federation-demo` and
`hermes-gateway-demo` refuse to start while anything already listens on their
ports — naming the holder's pid, its command line and the `ss -tlnp | grep :<port>`
audit command — and, once a server answers `/health`, they assert that the process
holding the port is the pid they started; `ws-mesh-demo` refuses the same way and
additionally requires an empty peer list at startup. A started process that dies
before answering aborts the run with the tail of its log instead of being papered
over. Which build is answering can be confirmed at any time — `GET /version`
returns the running server's identity (version, commit, build time, dirty). The
three guards live in `scripts/lib/port-guard.sh`; `make port-guard-selftest`
exercises all of them on a port the selftest picks as free itself, and CI runs
that selftest on every push.

The two llm-mesh lanes (`examples/llm-mesh/run-demo.sh` and its `mesh/` sibling)
add the second remedy for that class: their scratch port is CHOSEN from a
bounded candidate list instead of being hard-coded, so an unrelated listener
already holding the first candidate makes the run rotate on to the next one
instead of skipping it — every skipped candidate is reported with its holder's
pid, its command line and the audit command. An explicit `CRIER_PORT` is still
honored literally and fails closed when that port is occupied, and an exhausted
candidate list is a named failure that starts nothing (QA-CRIER-10).

### A leaked server set is visible from inside the repo

The port guards above decide whether a harness measures the server it started.
They cannot see a server nobody in this process started — and on 2026-11-04 that
gap cost the host a real incident: a server-spawning run under a transient
worker scope leaked 361 crier servers (one per port, `LISTEN` on `:19001..:19273`,
`~24 MB` RSS each — 7.84 GB resident) which reparented to the user systemd
manager, so no live spawner could be named from the process table. Every gate
that ran during the window was green; a foreman census found it 20+ minutes
later and reaped it by exact pid. The spawner was an ad-hoc harness outside this
repository, so it cannot be fixed here — what lives here is the check that makes
the class visible on the next run: `scripts/lib/orphan-server-guard.sh` counts
crier-server-shaped processes (`crier`, `crier-mon`, `crier-server`, or a
`cmd/server` binary under one of those names) whose parent is gone — pid 1, a
`systemd --user` manager, or a pid that no longer exists — and fails at a
threshold (default 10, `ORPHAN_SERVER_THRESHOLD`) naming the count, every pid,
its age and RSS, and the `--list` / `ss -tlnp` / `ps` audit commands. It never
signals a process: reaping stays an exact-pid operator action (`kill <pid>`),
never `pkill -f`, which also matches the shell that runs it. `make
orphan-guard-selftest` proves it — PASS at a host's baseline, FAIL over the
threshold on a seeded orphan set the selftest detaches with `setsid --fork` so it
reparents to `systemd --user` exactly like the incident's 361, exact-pid cleanup,
and a fail-closed exit 2 on a process table it cannot read. The E2E battery runs
the same assert at its teardown, so a leaked set fails the battery instead of
being reported green.

## Web chat client (CR-CHAT-009)

`GET /chat` serves the web client MVP: a self-contained (embedded, asset-free, no build step) HTML page that is a **client of the public API** — every UI action is a documented public REST call, the same way `/docs` is served. It provides:

- **Session list** — `GET /sessions` (with a `POST /sessions` create button), plus an **unread pill** per session from the caller's own row of `GET /sessions/{id}/reads`
- **Transcript view** — `GET /sessions/{id}/messages`, with threaded replies rendered via each message's `parent_id`/`parent_resolvable` (a broken thread is flagged, never hidden) and any `findings` shown
- **Message send** — `POST /sessions/{id}/messages` (`{"payload":{"text":…},"sender":…,"parent_id":…}`), including reply-to-threading
- **Destination control (CRIER-UI-1)** — the composer selects one of the three `POST /ingress/messages` modes. **This session** keeps the existing session send path unchanged; **New session** collects title, kind and members and posts `mode=new_session`, showing the created `session_id` in the outcome line; **Agent inbox** collects an agent id and posts `mode=inbox`
- **Tag chips and tag filter (CRIER-UI-1)** — tags are added as chips before send and validated client-side against the CRIER-TAGS §2.1 grammar (same sentences, same order as `internal/tags`); the same `tags` array rides both write paths. A chip in the filter bar or on a message re-reads the transcript with `?tag=<tag>` (a server-side read, never a client-side hide), and Clear restores the full read
- **Read state (CRIER-UI-1)** — `GET /sessions/{id}/reads` renders `seen by N/M` per message group (N = cursors at or past the group's last seq, M = the session's participant count). A response that omits participants — a caller without `session.read_state.all` sees only its own row — renders **nothing**, because an absent denominator is not `0/M`
- **Permission/grant badges** — `GET /sessions/{id}/permissions` renders each participant's role, allowed actions and `source: grant` cells as badges

Endpoints called (all declared in [`docs/openapi.yaml`](docs/openapi.yaml)): `GET /sessions`, `POST /sessions`, `GET /sessions/{id}/messages`, `POST /sessions/{id}/messages`, `POST /ingress/messages`, `GET /sessions/{id}/reads`, `GET /sessions/{id}/permissions`. An optional `X-Agent-ID` header can be typed in for private-session access. Guard verdicts are **not** exposed by the public API on transcript records (`TranscriptMessage` in the spec carries no guard field), so each message renders an explicit "guard verdict: not exposed by API" placeholder instead of a fake verdict. The page is proven served by `TestChatClientRouteServesHTML` (`cmd/server/chatclient_test.go`); the courier surfaces above are driven in real Chromium by `scripts/chat-courier-ui.cjs` (screenshots at 390 / 768 / 1280, zero JS console errors).

Two limits are stated rather than papered over. **(a)** Read state is a claim by each member about its own progress: this page displays it and never marks it, so `seen by` reflects whatever cursors the members' own clients recorded. **(b)** The harness badge consumes `harness` / `harness_session_id` from the session object; the server's `sessionView` does not carry those two fields today, so the badge renders nothing until they are exposed (the page's renderer is proven against a labelled intercepted response, not against live data).

### Session audiences — what a `201` does and does not mean (DF-CRIER-479)

`POST /sessions` records the room; it does **not** add the creator as a member
(§1.4: creating does not imply inviting), so a freshly created session with no
`members` has **zero participants**. `POST /sessions/{id}/messages` with no
`targets` addresses the session default — every active participant except the
author — which for that room resolves to nobody. The send is still recorded and
still answers `201`.

That is the ordinary create-then-send order: a send made before any member
joins delivers to zero participants at send time, and joining afterwards does
not retroactively deliver it. Join first (`POST /sessions/{id}/participants`),
or name `targets` explicitly, if anyone is expected to receive the message.

The response states it rather than leaving it to be inferred from two empty
arrays: each `dispatch_evidence` attempt carries an audience summary —
`audience_rule` (the rule that resolved the audience: `session` for the
participant default, `explicit` for a caller-named `targets` list) and
`resolved_target_count` (how many targets it resolved to for that pass). A
zero-participant send reads:

```json
{"audience":{"rule":"session","targets":null},
 "outcomes":[],
 "dispatch_evidence":[{"attempt":1,"audience_rule":"session","resolved_target_count":0,
                       "targets":[],"receipts":[],"outcomes_recorded":true,"completed_at":"…"}]}
```

`resolved_target_count: 0` with `outcomes_recorded: true` and a `completed_at`
is the PROVEN zero-delivery pass — nothing was dispatched because nobody was
enrolled, not because the pass was cut short. A non-empty audience reports the
same fields with the real count and the per-target `outcomes` beside it.

### Session webhook budgets and retries

Session recipients default to a `30000` ms blocking delivery budget
(`CR_SESSION_DELIVERY_TIMEOUT_MS`, integer `1..30000`). The ecosystem runtime
budget is declared by `RUNTIME_TIMEOUT_MS` (default `20000`, integer `1..25000`).
Startup refuses `runtime >= session`, reporting both numbers. Keep this runtime
declaration identical on the server and every consumer; a server cannot discover
a remote process's environment. The invariant is `runtime < session <= 30000` ms;
transport/queue work consumes the remaining headroom. The session budget is not
a whole-request deadline, and the browser's shorter wait is not a refusal.
HTTP inbox and A2A budgets are unchanged.

A cut answer is recorded as `budget_cut`, not `delivered` or `refused`. The outcome
shows the attempt count, delivery budget and exhaustion, explains that no complete
answer arrived in time and partial/late answers are discarded, and names the two
timeout settings or retry. A 503 refusal stays `refused`, with attempts and budget
exhaustion visible even when retries consume the full wait. Complete live answers
stay `delivered` and appear as same-thread bubbles; cuts never produce a bubble.
These details remain visible on transcript refresh.

Retry `POST /sessions/{id}/messages` with the same `idempotency_key`:

- If ALL recorded outcomes are `refused`, `failed` or `budget_cut`, a real delivery attempt
  runs using the original payload and resolved targets, same message ID, sequence,
  thread and operator row. Its outcomes replace the previous outcomes. The reply
  says `replay_action: "redelivered"` (an attempt, not a promise of success).
- Any delivered target (including mixed success), canned verdict, empty or
  incomplete outcome set stays a side-effect-free replay:
  `replay_action: "replayed"`. Successful recipients are never invoked twice.
- An original send omits `replay_action`. Retrying does not create another branch.
  A changed key means a new message; changing only the retry body does not alter
  the recorded intent. A timeout can have reached a remote runtime before its
  response was lost: retries guarantee one operator row, not exactly-once remote
  execution. Use the stable message ID at the consumer if work requires deduping.

The page stops waiting after 12 seconds without aborting a session-message POST;
the server can finish and the next transcript refresh shows its answer. Other
requests retain their existing abort deadlines. The page keeps the draft and
request key after an all-refused/failed/budget_cut result.
Click Send again unchanged to re-attempt delivery and update that same row.

## Message guard (LLM)

Every inbound delivery is classified by an LLM message guard before it reaches the receiver (CR-FEAT-010..014). The guard sits at ONE choke point in `POST /agents/{id}/inbox` — after the deliver request is decoded, before BOTH downstream branches (webhook POST and inbox store) — so webhook (blocking/async/batch) and inbox deliveries get identical treatment. The verdict is computed exactly once per message; redelivery and batch flush never re-run the guard.

- **Prompt-injection screening** — the guard LLM inspects the payload for four attack classes: instruction injection, jailbreak, masquerade (obfuscated/hidden instructions), and structured-object attacks (payloads that could be interpreted as control data). A deterministic pattern pre-scan runs first over the RAW payload; its matches enrich the LLM prompt and are merged into the final verdict. JSON payloads are shown to the LLM as a schema-aware text projection, non-JSON as a text envelope (both bounded by `CR_GUARD_RENDER_MAX_BYTES`).
- **Structured verdicts** — the LLM answers with exactly one JSON object: `{decision, risk_level, reason, matched_patterns}`, where `decision` is `allow` | `block` | `sanitize` and `risk_level` is `low` | `medium` | `high`. A deterministic escalation table guarantees the LLM can never under-block below the policy's `block_risk` threshold (default `high`).
- **allow** — delivery proceeds as-is; the verdict still rides on the envelope / inbox entry and the outbound POST headers.
- **block** — uniform `403 GUARD_BLOCKED` with the full verdict; the message is never queued, never stored, never POSTed.
- **sanitize** — the guard LLM REWRITES the payload with a fixed neutralization prompt and the **rewritten payload is delivered in place of the original** (validated before delivery: valid JSON, pattern-clean, size-capped). The original rides in `crier.guard.quarantined_payload` (base64) for provenance — the original is never delivered on a sanitize verdict. If the rewrite is unavailable: fail-closed policies block, fail-open policies deliver a deterministic quarantine notice.
- **Fail-open by default** — an LLM error (provider down, timeout, missing API key) resolves to `allow` with `errored: true`; per-policy `fail_closed: true` flips this to the policy's error action (default `block`). The deterministic pre-scan is the exception and is never disabled by an LLM outage: if it matched a **high-confidence** pattern (explicit injection/jailbreak text, control keys, structural escapes), the fail-open outcome escalates to `block`/`high` with `reason: "guard_error: …; deterministic prematch block: <names>"` — the same evidence that blocks an over-cap payload without any LLM call. Its matches (empty, or low-confidence shape hits only) otherwise ride along in `matched_patterns` instead of being discarded.
- **Outcome on the wire** — the outbound webhook POST carries `X-Crier-Guard-*` headers: `X-Crier-Guard-Decision`, `X-Crier-Guard-Risk`, `X-Crier-Guard-Reason` (percent-encoded), `X-Crier-Guard-Patterns` (comma-joined), `X-Crier-Guard-Policy`, `X-Crier-Guard-Provider`, `X-Crier-Guard-Model`, and `X-Crier-Guard-Error: true` on the error path. A header whose verdict value is empty is omitted rather than sent blank (`Patterns`/`Policy`/`Provider`/`Model`), and `-Error` appears only when the guard errored. Blocked messages never POST. Inbox entries and deliver responses carry the same verdict as `crier.guard` metadata — on a deliver response the `guard` object is omitted only for a **clean** allow (no error, risk `low`, no `matched_patterns`); an allow that carries any risk marker is surfaced so it can't be mistaken for a clean pass.
- **Per-agent policy** — guard policy is configured at agent registration: `"guard":{"policies":[{"id":"default"}]}` (at least one policy required; invalid config → 400). A bare id resolves to the built-in named policy; inline policies (`{model, base_url, api_key_ref, fail_closed, action, providers, ...}`) are accepted, and `channel_match` globs (`session:*`, `thread:*`) scope a policy to specific channels. Agents without a guard config use the server-wide default (`CR_GUARD_DEFAULT_POLICY`, built-in `default` when unset).
- **Providers** — each policy declares a failover chain (`providers`, implicit `[deepseek]` when omitted). Presets: `deepseek` (default, model `deepseek-v4-flash`, thinking disabled — the preset hard-rejects `thinking_enabled`), `groq` (default `openai/gpt-oss-120b`), `nvidia` (default `google/gemma-4-31b-it`), or `custom` (requires `base_url` + `api_key_ref`). Model ids are the providers' own qualified ids, vendor prefix included — both free-limit lanes reject the bare id with 404 `model_not_found`. API keys are referenced as `env:VAR` and never stored inline (deepseek preset → `DEEPSEEK_API_KEY`). The router takes the first healthy provider: one retry (250ms backoff) on 429/5xx/network errors, a per-endpoint circuit breaker (`CR_GUARD_CIRCUIT_*`), a concurrency cap (`CR_GUARD_MAX_CONCURRENT`), and one per-message time budget across the whole chain (`CR_GUARD_TIMEOUT_MS`, default 10s). A degraded lane is visible in the server log: every provider the router skips (no key, open circuit, unknown preset, permanent rejection) or that exhausts its attempts — including a provider whose attempt the per-message budget cut off (`reason: per-message budget exhausted`) and one the chain never reached because the budget was already spent (`reason: per-message budget exhausted before attempt`) — emits one `guard router: provider skipped` / `guard router: provider failed` line naming provider, model and reason — plus the provider's HTTP status and error code on a failure — and a chain that lands on a fallback adds one `guard router: failover landed on a later provider` line (`from` → `to`). Keys and payloads are never logged.
- **Kanban output (opt-in)** — a policy can enable fire-and-forget kanban cards (`"kanban":{"enabled":true,"on":"block"|"all","assignee":...,"board_url":...}`): each scoped verdict posts a card (`[crier-guard] <agent> <decision>: <reason>`, full verdict metadata, sender, truncated payload excerpt) through the `hermes kanban create` CLI or an HTTP sink (`CR_GUARD_KANBAN_URL`). Writes are bounded (queue `CR_GUARD_KANBAN_QUEUE`, default 100; 10s per card) and never fail the delivery — full queue drops + counts, write failures log + count.
- Payloads above `CR_GUARD_MAX_PAYLOAD_BYTES` (default 65536) skip the LLM entirely — the deterministic pre-scan is the only verdict source. Only **high-confidence** prematch hits (explicit injection text, control keys, structural escapes) block; a hit from a low-confidence shape pattern (currently `b64_blob`, an 80+ char alphanumeric/base64-like run that ordinary machine-generated bodies trip) is reported as evidence but not blocked: delivery is allowed with `risk_level: medium` and `reason: payload_exceeds_guard_cap: low-confidence prematch only`. No hit at all → allow, risk medium, `reason: payload_exceeds_guard_cap`, `patterns: ["oversize"]`.

Full spec: [`specs/LLM-MESSAGE-GUARD.md`](specs/LLM-MESSAGE-GUARD.md) (CR-SPEC-002).

## Agent Ecosystem

The [`examples/agent-ecosystem/`](examples/agent-ecosystem/) directory is a runnable
reference stack that demonstrates Crier as the message bus between **popular agent systems**:
Pi Agent, OpenCode, Claude Code, Codex, Aider, Goose, Hermes, plus a plain webhook echo sink
and a full battery of tests. Every agent self-registers with Crier at boot and answers
through the bus (blocking webhook round-trips, async fire-and-forget, the LLM message guard
with real DeepSeek verdicts when `DEEPSEEK_API_KEY` is set).

```bash
cd examples/agent-ecosystem

# 1. the long-lived stack only — crier + the agent consumers. The battery is
#    profile-gated, so `up` never runs it (DF-CRIER-88/90).
docker compose up -d --build

# 2. the battery is a ONE-SHOT, explicit command: it runs exactly once, builds its
#    own image if it is missing, and never rebuilds or recreates the stack — so
#    re-running it leaves crier's container (and every agent registration) intact.
docker compose --profile battery run --rm battery
```

The two steps are independent: step 1 starts the stack and never runs the battery,
step 2 is the only thing that runs it. After editing `battery/battery.sh`, rebuild
just that image with `docker compose --profile battery build battery` — never add
`--build` to the `run` command, which rebuilds the whole dependency graph and
recreates the crier container (`docs/AGENT-ECOSYSTEM.md` §3, §6.2).

Setup, per-harness walkthroughs, battery guide, bunker deployment, CI ops and
troubleshooting: [`docs/AGENT-ECOSYSTEM.md`](docs/AGENT-ECOSYSTEM.md) (CR-FEAT-022). The
normative design authority is [`specs/AGENT-ECOSYSTEM.md`](specs/AGENT-ECOSYSTEM.md)
(CR-SPEC-003).

## Detection & containment (CR-FEAT-030)

Crier could always tell you **who** sent what — after the fact. Per-agent
ed25519 identity, one delivery choke point, durable failure receipts: that is
attribution. This is the other half: seeing an intrusion **while it is
happening**, and ending it in one call. The normative design is
[`specs/DETECTION.md`](specs/DETECTION.md).

It is opt-in (`CR_DETECT_ENABLED`, default `false`). With the flag unset, none
of the routes below is registered, no file is written and the delivery path is
byte-identical to a build without this feature.

**1. An append-only, signed delivery log.** Every delivery outcome — who sent
what to whom, when, and the verdict the bus reached — is appended to
`CR_DETECT_LOG` and signed with the server's ed25519 key (`CR_DETECT_KEY`,
created `0600` on first boot, so the log stays verifiable across restarts).
Each record carries the hash of the one before it, so editing, deleting or
reordering a record breaks verification from that point on, and the server
**refuses to start** on a log it cannot verify rather than appending to a
history that no longer means anything. `GET /delivery-log` answers a bounded
page of the in-memory window plus the honest total; `GET /delivery-log/verify`
re-reads the file and reports the first record that does not verify.

**2. Behaviour baselines, with documented alerts.** Three signals, each one
alert per agent per window (a signal that fires once per message is a signal
nobody reads). `GET /alerts` returns them, with the thresholds that are in
force:

| Signal | Severity | Trips when | Default |
|--------|----------|------------|---------|
| `fanout_spike` | critical | one sender reaches N **distinct** targets inside the window | 5 targets in 60s (`CR_DETECT_FANOUT_MIN_TARGETS`, `CR_DETECT_FANOUT_WINDOW_S`) |
| `new_peer_burst` | critical | one sender opens N first-ever conversations inside the window | 3 in 60s (`CR_DETECT_NEWPEER_MIN_TARGETS`, `CR_DETECT_NEWPEER_WINDOW_S`) |
| `odd_hour_volume` | warning | one sender delivers N messages inside the quiet window | 3 in 01:00-05:00 UTC (`CR_DETECT_QUIET_MIN_MESSAGES`, `CR_DETECT_QUIET_HOURS`; `0-0` disables it) |
| `canary_trip` | critical | a delivery is addressed to a canary id, or carries a canary token in its payload | any single occurrence |

**3. The kill-switch — one call, four actions.** `POST /agents/{id}/kill-switch`
pauses the agent's outbound webhook lane (dropping what it had queued), releases
the leases it held so its unacked messages go back on the queue, quarantines it
(the delivery path then refuses both sends **from** it and deliveries **to** it
with `403 AGENT_QUARANTINED`) and removes its registry row. The response reports
every action separately, so a partial containment cannot read as a clean one.

**4. Canary tokens.** At boot the server plants canary tokens (`CR_CANARY_TOKENS`,
or two generated ones, logged and readable at `GET /canaries`) — strings an
operator puts where an exfiltrating agent would pick them up. Any delivery whose
payload carries one, or that is addressed to a canary's id, trips
`canary_trip`.

### Catching and containing a compromised agent

**A keyless agent cannot be watched.** Detection attributes behaviour per sender
and per target, so the registry refuses an identity that carries no public key:
under the default posture (`CR_REQUIRE_AGENT_SIG` on) a keyless registration —
`-d '{"id":"peer-1"}'` — answers `400 {"error":"public_key is required"}`, so the
agent never becomes a row the detection layer could see. `crier keygen` is what
closes that gap (see [Make a keypair](#make-a-keypair--crier-keygen)): it writes
the private key and prints the exact `POST /agents` body for the identity it just
made — public key included.
**Every registration below carries a public key `crier keygen` printed.**

```bash
BASE=http://127.0.0.1:8767
# detection on, log into a file you keep
export CR_DETECT_ENABLED=true
export CR_DETECT_LOG=delivery.jsonl     # signed with delivery.jsonl.key

# One keypair per agent in the scenario (peer-1 .. peer-5, the compromised
# sender, the operator). Each keygen writes <id>.key (PKCS#8 PEM, mode 0600) and
# prints that identity's registration body:
#   {"id":"peer-1","public_key":"<ed25519 public key — 64 hex characters>"}
for id in peer-1 peer-2 peer-3 peer-4 peer-5 compromised ops; do
  ./bin/crier keygen -out "$id.key" -id "$id"
done
```

Then the scenario, against a running server. `make docs-check` (CR-GAP-062)
replays every `curl` line of the marked blocks below against its own server, so
each `# -> NNN` verdict is measured rather than asserted (the setup lines above
are yours to run — the gate boots its own server). The `public_key` values are
the ones a recorded run of that loop printed: paste the hex your own run printed
into the same field and every status below is identical.

**This walkthrough starts Crier with `CR_REQUIRE_AGENT_SIG=false`**, and each
block below says so in its opening comment: the subject here is detection and
containment, not sender proof, so the deliveries it makes carry no signature.
That is a deliberate posture, not an omission — on a server with the gate on (the
default) an unsigned delivery is refused `401` before the detection layer sees
it, because ordinary inbox delivery now proves the sender's key too (INT-018).
A deployment that keeps the gate on signs these same deliveries with the
`peer-N.key` files the loop above wrote; this walkthrough trades that signature
for the raw unsigned traffic the detectors are easiest to read on.

The cast — seven agents, each registered with the public half of its own keygen
key:

<!-- doccheck -->
```bash
# Server posture for this walkthrough: CR_REQUIRE_AGENT_SIG=false (see above).
curl -s -X POST $BASE/agents \
     -d '{"id":"peer-1","public_key":"f746c357e41d2cfa1da2ef87943af5beac435ef339de65a85b57d86338fc2e65"}'   # -> 201
curl -s -X POST $BASE/agents \
     -d '{"id":"peer-2","public_key":"c249729cd8b1d15384a2ffcb40bf1ffbc451d05e5aa066441587f127acc5f4a2"}'   # -> 201
curl -s -X POST $BASE/agents \
     -d '{"id":"peer-3","public_key":"669013c1bd2e29a5956fba27727f3f07f14f958cfcb70df955a6d67006cc4cd2"}'   # -> 201
curl -s -X POST $BASE/agents \
     -d '{"id":"peer-4","public_key":"28a0982c04c46d24a91a5fb8f4275d1d1d96fcb03d04ce53779bfaefbaaa36d3"}'   # -> 201
curl -s -X POST $BASE/agents \
     -d '{"id":"peer-5","public_key":"76ea9f493808d219794002651d8fd7e63dd4807f5f258c3e42dc176f349d7e3b"}'   # -> 201
curl -s -X POST $BASE/agents \
     -d '{"id":"compromised","public_key":"5de92dca98d1e9fba715e7a42f62dc4c4c5a1a4a49e8bf62313d48f3ffd12304"}'   # -> 201
curl -s -X POST $BASE/agents \
     -d '{"id":"ops","public_key":"9bfb5ff47dcef6d26461b8adf678065cb53b4e17ee3ff54bd2d42cf4fc8f9774"}'   # -> 201
```

The compromise — the same sender fans out to five peers it had never written to
before, which is exactly what the documented `fanout_spike` (5 distinct targets
in 60s) and `new_peer_burst` (3 first-ever pairs in 60s) thresholds measure:

<!-- doccheck -->
```bash
# Server posture for this walkthrough: CR_REQUIRE_AGENT_SIG=false (see above).
curl -s -X POST $BASE/agents/peer-1/inbox \
     -d '{"sender":"compromised","payload":{"x":1}}'   # -> 201
curl -s -X POST $BASE/agents/peer-2/inbox \
     -d '{"sender":"compromised","payload":{"x":1}}'   # -> 201
curl -s -X POST $BASE/agents/peer-3/inbox \
     -d '{"sender":"compromised","payload":{"x":1}}'   # -> 201
curl -s -X POST $BASE/agents/peer-4/inbox \
     -d '{"sender":"compromised","payload":{"x":1}}'   # -> 201
curl -s -X POST $BASE/agents/peer-5/inbox \
     -d '{"sender":"compromised","payload":{"x":1}}'   # -> 201
```

The alert it trips, with the thresholds that are in force and the evidence behind
them — then the single containment call, whose four actions are each reported
separately:

<!-- doccheck -->
```bash
# Server posture for this walkthrough: CR_REQUIRE_AGENT_SIG=false (see above).
curl -s $BASE/alerts     # -> 200
curl -s -X POST $BASE/agents/compromised/kill-switch \
     -d '{"reason":"fan-out to 5 new peers"}'   # -> 200
```

Containment is enforced in **both** directions — a send *from* the contained
agent and a fresh delivery *to* it are both refused, and the body names the side
that refused:

<!-- doccheck -->
```bash
# Server posture for this walkthrough: CR_REQUIRE_AGENT_SIG=false (see above).
curl -s -X POST $BASE/agents/peer-1/inbox \
     -d '{"sender":"compromised","payload":{"x":1}}'   # -> 403
curl -s -X POST $BASE/agents/compromised/inbox \
     -d '{"sender":"ops","payload":{"x":1}}'   # -> 403
```

And the signed log the operator keeps still verifies end to end:

<!-- doccheck -->
```bash
# Server posture for this walkthrough: CR_REQUIRE_AGENT_SIG=false (see above).
curl -s $BASE/delivery-log/verify     # -> 200
```

That run is executed as a test against the real server —
`TestDetectionCatchesAndContainsACompromisedAgent` in
`cmd/server/crfeat030_test.go` — which delivers to five new peers, captures the
alert it trips, contains the agent in one call and then proves the enforcement,
the log and the restart survival. The capture is in the test's own output, and
`make docs-check` replays the same script, so the prose and the two executions
cannot drift apart.

## Priority lanes & real backpressure (CR-FEAT-035)

The external review (`DISPATCH · CRI-001`, Carter, via Bane, 2026-09-25) named
three gaps in passing: **no priority lanes**, the per-agent 100/min publish cap
as **the only backpressure**, and **no visibility into how deep a queue was** —
so a steady stream of low-value messages could starve an urgent one, and a
runaway producer either got 429ed per agent id or pushed every inbox deeper with
nothing to stop it and nothing to read. All three are addressed below, and an
existing deployment is unaffected: **a delivery that names no priority is the
FIFO message it always was, and an unconfigured server sheds nothing at all.**

### Priority — an optional `priority` on a delivery

`POST /agents/{id}/inbox` accepts an optional `priority`, integer **0..9**
(default `0`). `GET /agents/{id}/inbox` hands back the **highest** priority
claimable messages first; messages of equal priority keep arrival order, and the
default queue is plain FIFO — so a client that never sends the field sees exactly
the ordering it saw before the field existed (`"priority":0` is not even on the
wire: the key is omitted at the default).

None of the deliveries below carries a signature — with the sender gate on (the
default) each one is refused `401` before the priority is even read, so the
statuses shown are what a **signed** delivery gets. Run the block against a
server started with `CR_REQUIRE_AGENT_SIG=false` to see them unsigned, or add
the trio from the [quickstart](#quick-start) (`X-Agent-ID` = the sender, whose
key signs `POST\n/agents/{id}/inbox\n<ts>`).

```bash
BASE=http://127.0.0.1:8767
# A low-value backlog, then one urgent message BEHIND it.
curl -s -X POST $BASE/agents/agent-1/inbox -d '{"payload":{"batch":1}}'                 # 201 (priority 0)
curl -s -X POST $BASE/agents/agent-1/inbox -d '{"payload":{"batch":2}}'                 # 201 (priority 0)
curl -s -X POST $BASE/agents/agent-1/inbox -d '{"payload":{"alert":"disk"},"priority":9}'  # 201
# The urgent message comes back FIRST, wherever it arrived.
curl -s "$BASE/agents/agent-1/inbox?max=1"      # -> the {"alert":"disk"} message, "priority":9
# Out of range is refused, never clamped, and stores nothing:
curl -s -X POST $BASE/agents/agent-1/inbox -d '{"payload":{},"priority":10}'
# 400 {"error":"priority must be 0..9"}
```

- **It is a preference within ONE inbox, not a priority queue across the bus.**
  A higher-priority message is chosen among the messages *claimable at that
  moment* (unacked, unexpired, unleased), and each retrieve returns at most
  `limit` of them — it cannot pre-empt a lease already handed out, and it never
  reorders across agents.
- **The ordering survives a restart on the durable backend**: the priority is
  stored on the message (PostgreSQL migration 007 adds
  `inbox_entries.priority`, `NOT NULL DEFAULT 0`, range-checked), so every
  message a pre-existing database already holds reads back at priority 0 — the
  order it has always had.
- **The MCP bridge does not expose it yet**: `deliver_message` sends no
  priority, so bridge-delivered messages are the FIFO default. Named here rather
  than left to be discovered.

### Backpressure — a global ingest budget, and a `Retry-After` on every 429

`CR_RATE_LIMIT_GLOBAL_PER_MINUTE` (default **0 = no budget**) is a shed on the
delivery path itself, across every agent and every sender. Set it and a delivery
over budget is refused before any transport, guard call or store write:

The same posture applies here: an unsigned delivery is refused `401` at the
sender gate, which runs before this budget, so the `201`/`429` pair below is what
**signed** deliveries get (or what any delivery gets on a server started with
`CR_REQUIRE_AGENT_SIG=false`).

```bash
export CR_RATE_LIMIT_GLOBAL_PER_MINUTE=3
curl -si -X POST $BASE/agents/agent-1/inbox -d '{"payload":{"n":1}}'   # 201, 201, 201 …
# …the fourth delivery inside the minute:
# HTTP/1.1 429 Too Many Requests
# Retry-After: 60
# {"error":"RATE_LIMITED_GLOBAL","scope":"global","limit_per_minute":3,"retry_after_s":60}
```

- The error is **named** (`RATE_LIMITED_GLOBAL`) so a client branches on a code,
  not on prose; `Retry-After` (whole seconds, never below 1) and the body's
  `retry_after_s` carry the same wait, so a client that logs only one of them
  still learns it.
- The wait is honest: it is the time until enough of the current window has aged
  out that a retry is admitted, if no one else has spent the budget meanwhile.
- **Both 429s carry `Retry-After` now** — the pre-existing per-agent publish cap
  (`CR_RATE_LIMIT_PER_MINUTE`, `POST /relay/publish`) gained the header too,
  with its body and its per-agent scope unchanged.
- The budget is checked **after** the request is decoded, validated and the
  containment decision made, and **before** idempotency bookkeeping, federation
  forwarding, the guard call and the store write — so a malformed delivery still
  answers 400 and a contained agent still answers 403 `AGENT_QUARANTINED`; a 429
  never masks either.
- **Per-namespace budgets are not here yet** — that is CR-FEAT-029's half, and
  today every delivery counts against the one global key. The counter is already
  labelled by scope, so that change adds series rather than renaming them.

### Depth — where operators already look

`GET /status` carries the live store-wide queue beside the budget that protects
it, and `GET /metrics` exposes the same three numbers as gauges:

```json
{
  "global_rate_limit_per_minute": 3,
  "queue_depth": { "pending": 41, "leased": 3, "oldest_age_s": 12 }
}
```

```
# TYPE crier_inbox_queue_depth gauge
crier_inbox_queue_depth 41
# TYPE crier_inbox_queue_leased gauge
crier_inbox_queue_leased 3
# TYPE crier_inbox_queue_oldest_age_seconds gauge
crier_inbox_queue_oldest_age_seconds 12
# TYPE crier_inbox_shed_total counter
crier_inbox_shed_total{scope="global"} 7
```

- `pending` counts un-acknowledged, un-expired messages across **all** inboxes
  (a leased message is still queued); it is the sum of the per-agent counters
  `GET /agents/{id}/inbox/stats` already reports.
- A store that cannot report a depth renders `"queue_depth": null` in `/status`
  and `NaN` on the gauges — "empty" and "unavailable" are never the same
  reading.
- `crier_inbox_shed_total` counts what the budget refused, by scope.

All of the above is executed as a test against the real server —
`TestCRFEAT035_*` in `cmd/server/crfeat035_test.go` (priority beats arrival
order, absent priority is FIFO, the budget sheds with 429 + `Retry-After` + the
named error, the depth is readable in `/status` and `/metrics`, and an
unconfigured server refuses nothing).

### Federation peer authentication (CR-CHAT-024)

Relay-to-relay federation can authenticate peers with per-peer ed25519 identities instead of (or alongside) the shared `CR_FED_TOKEN` secret. Set `CR_FED_AUTH_FILE` to a JSON document listing each peer's public key and an optional `revoked` list; a federation request that announces a peer identity (`X-Crier-Fed-Peer`) must then sign the request transcript (`<METHOD>\n<path>\n<unix-seconds>`) and send it as `X-Fed-Ts`/`X-Fed-Sig` — an unproven announcement is refused 401, a revoked peer 403 `FED_PEER_REVOKED`. The document is re-read when it changes on disk, so revoking a peer is a file edit, not a restart. Set `CR_FED_SELF_KEY_FILE` (a PKCS#8 PEM from `crier keygen`) to sign your own outbound forwards so the other side can prove your identity too. Per-peer authorization (which namespaces and agents a peer may reach) is the existing `CR_FED_PEERS_FILE` policy layer (CR-CHAT-023), which now consults a proven identity. Unset, both env vars leave federation auth exactly as before — the shared-secret mode keeps working unchanged. Details and the wire contract: `specs/FEDERATION-AUTH.md`. The hands-on recipe — making the keys, the copy-paste `printf`/`openssl` sign command, every refusal body, and the offline verify one-liner: [`docs/federated-peer-auth.md`](docs/federated-peer-auth.md).

## Namespaces (realms) — per-realm policy (CR-FEAT-029)

Before this, crier had exactly one of everything: one registry, one relay topic
space, one inbox namespace, one rate-limit counter per agent id and one
process-wide guard budget. The consequence was one noisy neighbour with one
shared fate — a flood anywhere could cost another agent its publish budget, and
could trip the shared guard circuit so that *nobody's* deliveries were checked.
The normative design is [`specs/NAMESPACES.md`](specs/NAMESPACES.md), and it
takes its shape from WAMP's realms (an isolated routing and administrative
domain: *"WAMP messages are only routed within a Realm"*).

A **namespace** is a realm dimension on agents and messages with per-realm
policy. It is **opt-in and additive**: with `CR_NAMESPACES` unset nothing is
declared, every agent is in the one implicit namespace, and every wire surface —
agent rows, inbox entries, webhook envelopes, relay frames, `/relay/topics` — is
byte-identical to a build without this feature.

```bash
export CR_NAMESPACES='{"namespaces":[
  {"name":"acme","rate_limit_per_minute":240,"retention_seconds":86400,
   "guard_policy":{"id":"acme-default","thresholds":{"block_risk":"high"}}},
  {"name":"batch","guard_enabled":false,"rate_limit_per_minute":0}
]}'
# … or CR_NAMESPACES_FILE=/etc/crier/namespaces.json (set at most one of the two)
```

Per-realm policy — every axis is **inherited when unset**, so a namespace that
declares nothing behaves exactly like a namespace that does not exist:

| Axis | Field(s) | Unset means |
|------|----------|-------------|
| Auth posture | `auth` (`shared`\|`token`), `token_ref` (`env:VAR`) | `shared` — the deployment's bearer token + per-agent signature gate |
| Rate limit | `rate_limit_per_minute` | `CR_RATE_LIMIT_PER_MINUTE`, counted per **(realm, agent)** |
| Guard settings | `guard_enabled`, `guard_policy` | `CR_GUARD_ENABLED` / `CR_GUARD_DEFAULT_POLICY` |
| Retention | `retention_seconds` | 24h (`registry.DefaultMessageTTL`) |

The two isolation properties are the point, and both are measured:

- **A message cannot cross namespaces implicitly.** Its realm is the TARGET
  agent's stored realm, never the sender's claim: `POST /agents/{id}/inbox` with
  a `namespace` that is not the target's answers `403 NAMESPACE_MISMATCH` and
  stores nothing; an inbox transfer between two realms is refused; a relay
  publish reaches only subscribers of its own realm, even on an identical topic
  name and through a wildcard; and a name the server does not declare is a `400`
  on every lane — **never** a silent fallback to the default realm.
- **Two realms do not interfere.** The relay's rate-limit counter is keyed by
  `(realm, agent)`, so one realm's flood cannot spend another's budget and the
  same agent id has one budget per realm. A realm that declares
  `guard_enabled: false` never reaches the guard choke point at all, so its
  traffic cannot consume the process-wide guard concurrency or trip the shared
  circuit for the realms that are guarded.

Both deliveries here are ordinary inbox deliveries, so with the sender gate on
(the default) they must be signed by the sender they name; unsigned they answer
`401` before the namespace field is read, and the `403 NAMESPACE_MISMATCH` below
is what a signed crossing attempt gets. Run the block with
`CR_REQUIRE_AGENT_SIG=false` to see it unsigned.

```bash
BASE=http://127.0.0.1:8767
# register into a realm (a realm the server does not declare is refused)
curl -s -X POST $BASE/agents -d '{"id":"alice","public_key":"<64 hex>","namespace":"acme"}'
# deliver: the realm is implied by the target, and recorded with the message
curl -s -X POST $BASE/agents/alice/inbox -d '{"payload":{"hello":"acme"}}'
# a crossing attempt is refused, and nothing is stored
curl -s -X POST $BASE/agents/alice/inbox -d '{"payload":{},"namespace":"batch"}'   # 403 NAMESPACE_MISMATCH
# publish inside a realm (the realm is a HEADER — the per-realm limit is evaluated first)
curl -s -X POST $BASE/relay/publish -H 'X-Crier-Namespace: acme' -H 'X-Agent-ID: alice' \
     -d '{"topic":"orders.created","event":{"n":1}}'
# what is actually enforced, with a live per-realm agent census (no secrets)
curl -s $BASE/namespaces
```

A realm can also demand its own credential (`"auth":"token"`, resolved from an
`env:VAR` reference — never an inline secret): registration into it, delivery
into it and relay publish/subscribe in it then require
`X-Crier-Namespace-Token`. A realm that declares that posture but resolves to an
empty secret is refused at boot.

The acceptance run is executed against the real server —
`cmd/server/crfeat029_test.go` (`TestCRFEAT029TwoNamespacesDoNotShareFate`,
`TestCRFEAT029MessageCannotCrossNamespaces`,
`TestCRFEAT029SingleNamespaceIsByteIdentical`) — plus the relay and handler
suites in `internal/relay/namespace_test.go` and
`internal/registry/namespace_test.go`.

## Configuration

All configuration is via environment variables (defaults shown):

| Variable | Default | Description |
|----------|---------|-------------|
| `CRIER_PORT` | `8767` | Server listen port |
| `CR_PIDFILE` | _(unset — no pidfile)_ | Pidfile path. When set (or `-pidfile <path>` is passed, or `make run`'s default `.crier.pid` is used), the server writes `{pid, port, binary}` to this file **after** the port is bound and removes it on graceful shutdown; `-stop`/`make stop` read it to stop that exact process safely (ownership-checked against `/proc/<pid>/exe`; a mismatch is refused without signalling). See [Stop / restart](#stop--restart). |
| `CR_DATABASE_URL` | _(unset — the demo-only in-memory backend; [Run](#run) sets it)_ | PostgreSQL connection — **the backend the documented path uses**. When set, the registry and inboxes use the durable PostgreSQL backend (migrations applied automatically on start). Unset, the in-memory backend serves instead: process-lifetime only, so agents and undelivered messages are lost on restart — demo-only, never the configuration to hand a tester. Precedence: `CR_DATABASE_URL` → `DATABASE_URL` → `CRIER_DATABASE_URL`. Example: `postgres://crier:crier@localhost:5437/crier?sslmode=disable`. See [Durable backend (PostgreSQL)](#durable-backend-postgresql) for the runnable compose path. |
| `CR_AUTH_TOKEN` | _(unset — auth disabled)_ | Bearer token for API authentication. When set, all requests **except the five exempt paths** (`/health`, `/version`, `/openapi.json`, `/openapi.yaml`, `/docs` — see `internal/middleware/auth.go`) require `Authorization: Bearer <token>`; unset = no auth (local dev). |
| `CR_SERVICE_DELIVERY_ALLOWLIST` | _(unset — legacy delivery)_ | Exact directed `sender>recipient,...` pairs. Every listed recipient mandates registered-sender Ed25519 proof over method/path/time plus the exact raw-body SHA-256, within ±30s. Body sender must match signed X-Agent-ID; human fields/reply_to cannot grant service authority. See [signed service deliveries](docs/service-delivery-auth.md). |
| `CR_SERVICE_DELIVERY_AUDIENCE` | _(unset — required iff the allowlist is nonempty)_ | Relay audience for [signed service deliveries](docs/service-delivery-auth.md) — **required when `CR_SERVICE_DELIVERY_ALLOWLIST` is nonempty** (startup fails without it) and ignored when the allowlist is empty/unset. Clients send it as the `X-Crier-Audience` header on every protected delivery; a missing or mismatched value is refused `401` before the allowlist pair is consulted, and signing clients (crier-mcp bridge, Python client) fold it into the signature transcript. Pick one stable opaque name per relay and share it with every service client, e.g. `internal` or `partner-integrators` — it identifies the intended relay, it is not a secret. |
| `CR_REGISTRY_SEED_IDENTITIES` | _(unset — nothing seeded)_ | The operator's boot-time identity declaration: comma-separated `id=<64-hex ed25519 public key>` entries seeded into the registry store **before** the service-delivery policy is validated, so `CR_SERVICE_DELIVERY_ALLOWLIST` can be exercised on the default in-memory backend, whose store otherwise starts empty and makes the boot refuse with `service identity "<id>" is not pre-provisioned`. It is a DECLARATION, not auto-registration: each identity is named explicitly (no wildcards, no "seed the allowlist"), only PUBLIC keys are given, the delivery guard is unchanged — a pair naming an identity the operator did not declare still refuses the boot with that same error — and the declaration is refused outright on a durable backend (`sqlite`/`postgres`), which keeps its own agents across restarts. Malformed entries (missing id, non-hex or wrong-length key, duplicate id, empty entry) fail the boot. Dev recipe: [Service delivery on the in-memory backend](#service-delivery-on-the-in-memory-backend-dev-recipe). |
| `CR_REQUIRE_AGENT_SIG` | `true` | Enforce per-agent ed25519 request signing on agent-scoped endpoints: inbox **delivery** (the sender the body names must prove that key — INT-018), inbox retrieve/ack/stats, DELETE /agents/{id}, and PATCH /agents/{id}. Set `false` only for trusted single-user dev setups. |
| `CR_RELAY_ENABLED` | `true` | The relay pub/sub surface's own gate (INT-022, [`specs/CRIER-PROTOCOLS.md`](specs/CRIER-PROTOCOLS.md) §3): set `false` and the three relay routes (`POST /relay/publish`, `GET /relay/subscribe/{topic}`, `GET /relay/topics`) are **not registered at all** — they answer the router's JSON `404`, and the boot logs one `protocol disabled protocol=relay` line. Default **on** because every release before this gate mounted them unconditionally, so an unset variable changes nothing. A value that is not a boolean (`true/1/yes`, `false/0/no`) fails the boot naming the variable. |
| `CR_MESH_ENABLED` | `true` | The mesh surface's own gate (INT-022, [`specs/CRIER-PROTOCOLS.md`](specs/CRIER-PROTOCOLS.md) §3): set `false` and `GET /mesh/connect/{agentID}` + `GET /mesh/peers` are not registered (JSON `404`). Default **on**, like the relay. This is the SURFACE switch only — `CR_REQUIRE_MESH_AUTH` (the connect handshake) and `CR_MESH_ALLOWED_ORIGINS` (the upgrade's Origin policy) keep constraining a mounted mesh and are unaffected. |
| `CR_REQUIRE_MESH_AUTH` | `false` | Require the ed25519 challenge/response handshake on `GET /mesh/connect/{agentID}` (DF-CRIER-287): a connecting peer must sign a single-use nonce with the private key whose public half the registry holds for that agent id, and is not admitted (and not listed by `GET /mesh/peers`) until the signature verifies. **Default off, deliberately** — existing single-host clients do no handshake, and turning it on requires every connecting agent to hold its key. With it on, a `REQUEST` whose `source.agent_id` is not the authenticated peer is refused `FORBIDDEN` and a reply may only come from the peer the request was addressed to. See [Authentication (opt-in)](#authentication-opt-in) for the migration note. |
| `CR_MESH_AUTH_TIMEOUT_S` | `10` | How long a mesh connect challenge stays valid — the client must answer with `AUTH_RESPONSE` inside this window, after which the server answers `AUTH_FAILED` and closes the socket. Only read when `CR_REQUIRE_MESH_AUTH=true`. |
| `CR_MESH_ALLOWED_ORIGINS` | _(unset — all origins allowed)_ | The **mesh's own** WebSocket `Origin` allowlist (`scheme://host:port`, comma-separated; `*` allows all), separate from `CR_WS_ALLOWED_ORIGINS` — which keeps covering the relay. When set, a mesh upgrade that *carries* an `Origin` header must name a listed origin (otherwise `403` before any frame), while a client that sends no `Origin` at all — every agent client, including this repo's — still connects. `GET /status` reports the mode as `mesh_origin_policy`. |
| `CR_PRESENCE_STALE_AFTER_S` | `90` | How long a registry row may go without **liveness evidence** — a mesh connect accepted for it, a `KEEPALIVE` heartbeat on that socket, or a signed `PATCH /agents/{id}` — before the `status` reported for it becomes `stale` (CR-FEAT-024; see [§3](#3-agent-registry)). The default is three missed mesh heartbeats (3 × 30s), so one dropped tick can never flip a live agent. It is a READ-TIME window: nothing is stored, no sweeper runs, and the stored `status` column keeps its `online`/`offline` values. Setting it below the 30s keepalive interval makes a healthy agent flap to `stale` between beats — the server warns at startup, and `GET /status` reports the effective window as `presence_stale_after_s`. A non-positive or non-integer value is a startup error, never a silently ignored setting. |
| `CR_LOG_LEVEL` | `info` | Log level. One of `debug`, `info`, `warn`, `error`. |
| `CR_LOG_FORMAT` | `text` | Log format. One of `text`, `json`. |
| `CR_RATE_LIMIT_PER_MINUTE` | `100` | Per-agent publish rate limit (events/minute), keyed on the `X-Agent-ID` header. `0` disables rate limiting and the identity requirement. The 429 carries a `Retry-After` header in whole seconds (CR-FEAT-035) and the budget is PER AGENT — for the delivery path's global budget see `CR_RATE_LIMIT_GLOBAL_PER_MINUTE` below. |
| `CR_RATE_LIMIT_GLOBAL_PER_MINUTE` | `0` (disabled) | Global inbox-ingest budget, in deliveries/minute across **every** agent and sender (CR-FEAT-035). `0` — the default — means no global budget exists: no delivery is ever refused by it and the delivery path is byte-identical to a build without the feature. When set, a delivery over budget is refused `429 {"error":"RATE_LIMITED_GLOBAL","scope":"global","limit_per_minute":N,"retry_after_s":N}` with a matching `Retry-After` header, before any transport, guard call or store write — so a runaway producer cannot push every inbox deeper without limit, which the per-agent publish cap alone could not do (a flood from many ids spends every agent's own budget). Checked after decode/validation/containment and before idempotency, federation, the guard and the store: a malformed delivery still answers 400 and a contained agent still answers 403 `AGENT_QUARANTINED`. Per-namespace budgets are CR-FEAT-029's half. |
| `CR_INBOX_MAX_BODY_BYTES` | `1048576` (1 MiB) | Maximum raw HTTP request body accepted by `POST /agents/{id}/inbox` and `POST /capabilities/{capability}/inbox`. It must be a positive integer; invalid values fail startup. Content-Length and chunked requests are checked before decoding, capability selection, guard, transport, federation or store work. An over-cap request returns `413 {"error":"REQUEST_BODY_TOO_LARGE"}` with no delivery side effects. |
| `CR_INGEST_SWEEP_ENABLED` | `false` | Opt-in reconciliation sweep for registered-board rows missing from the ingest delivery ledger. Unset means the sweep reads no board and enqueues nothing; `/status` reports `ingest_sweep_enabled=false`. Enabling it without `CR_INGEST_WEBHOOK_ENABLED=true` fails startup, so the sweep cannot claim to be armed without the ingest store it drains. The cadence defaults to 600 seconds and the board root to `.` (override with `CR_INGEST_SWEEP_INTERVAL_SECS` and `CR_INGEST_SWEEP_BOARD_DIR`). |
| `CR_INGEST_RSS_ENABLED` | `false` | Enable the RSS/Atom poller. Disabled is reported as `rss_poll_enabled=false` and `rss_poll_status=disabled`, never as healthy. When enabled, `CR_INGEST_RSS_CONFIG_FILE` is required. |
| `CR_INGEST_RSS_CONFIG_FILE` | `config/rss-feeds.json` | Strict JSON array of feeds with `id`, HTTPS `url`, `interval_secs` (default 300, minimum 60), `deliver_to`, and `tags`. The checked-in local deployment config contains a Go blog feed and GitHub releases Atom feed. Conditional validators and the bounded per-feed seen-id ledger are persisted in the RSS state database. |
| `CR_INGEST_RSS_MAX_ITEM_BYTES` | `4096` | Maximum rendered feed item size; summaries are truncated while titles remain intact. |
| `CR_INBOX_CONTRACT_TTL_S` | `86400` (24h) | Deployment default for an agent's inbox **consumer contract** (INBOX-CRIER-001): the maximum time an unacknowledged message may sit before the expiry sweep promotes it into the dead-letter destination and writes one `MESSAGE_EXPIRED` receipt to its sender. An agent overrides it with `consumer.ttl_seconds` on registration/PATCH; `ttl_seconds: 0` is the per-agent opt-out (`contract_ttl_secs: 0`, never stale). An explicit env `0` disables the default bound for every agent that declares no override. Unset keeps 24h — the message lifetime that already applied, so existing agents change no behaviour. Negative or non-integer values fail startup. |
| `CR_WS_ALLOWED_ORIGINS` | _(unset — all origins allowed)_ | Comma-separated list of allowed WebSocket `Origin` headers (`scheme://host:port`). `*` allows all origins. |
| `CR_FED_LINKS` | _(unset — federation disabled)_ | Comma-separated base URLs of linked relays (relay-to-relay federation, CR-FEAT-006). When set, deliveries to agents unknown on this relay are forwarded to each linked relay in order (first non-404, non-retryable answer wins and is relayed back verbatim — a blocking webhook reply returns to the original sender), and `GET /fed/peers` lists the linked relays with their agents. A transient link outage (unreachable link, or a retryable 5xx/408/429) is held and retried instead of answering `404` (`202 Accepted {"status":"held",…}`) — but only when the request names a `sender`; a sender-less request is never held and answers `502 {"error":"FEDERATION_FAILED",…}` immediately, because the terminal notification is addressed to the sender and could never reach an inbox (DF-CRIER-129). A definitive all-links-404 still answers `404` immediately. Example: `http://localhost:18772`. |
| `CR_FED_NAME` | _(unset — `localhost:<port>`)_ | Optional display name for this relay in the `GET /fed/peers` listing. |
| `CR_FED_TOKEN` | _(unset — no link auth)_ | Shared secret for federation link authentication. When set, every request this relay sends to a linked relay (deliver forwards and `/agents` discovery) carries `Authorization: Bearer <token>`, so an auth-enabled destination relay accepts the forward instead of returning 401. The linked relay must share the value: set the source relay's `CR_FED_TOKEN` equal to the destination relay's `CR_AUTH_TOKEN`. The secret is never logged, echoed, or included in `GET /fed/peers` output. |
| `CR_FED_MAX_HOLD_S` | `300` | How long a federated delivery is held at this relay and retried when every link fails transiently, before the sender gets an explicit terminal outcome (DF-CRIER-7, `specs/WEBHOOK-DELIVERY.md` §8.1). Only the transient case is held, and only when the request names a `sender` — an unreportable delivery is answered synchronously with `502 FEDERATION_FAILED` instead of being held (DF-CRIER-129). A hold **recovered** by a later successful retry logs the linked relay's reply but routes it nowhere — the sender's request already answered `202` — so a sender that needs that reply polls the peer's inbox or supplies its own correlation (a `request_id` echoed by the peer's webhook reply path; DF-CRIER-282, `specs/WEBHOOK-DELIVERY.md` §8.1). |
| `CR_FED_QUEUE_FILE` | _(unset — memory queue)_ | Path of the durable hold-queue document. When set, held deliveries survive a source-relay restart (one atomically rewritten JSON document, `0600`, recovered from `<path>.bak` after a crash). Unset keeps the queue process-lifetime only — held deliveries are lost on restart, the same demo-only, process-lifetime contract the in-memory registry backend documents for inboxes. A delivery this queue recovers (a retry that later succeeds) logs the linked relay's reply but drops it — the sender already got its `202` — so a sender that needs that reply polls the peer's inbox or supplies its own correlation (DF-CRIER-282, `specs/WEBHOOK-DELIVERY.md` §8.1). |
| `CR_FED_REQUIRE_PEER` | `false` | Refuse token-only inbound inbox POSTs with `403 FED_NO_LINK` when the `CR_FED_RECORDS_FILE` lifecycle store contains peers, including requests with no federation headers. Also applies to local HTTP inbox clients; an empty/disabled store retains legacy bearer behavior. Startup names the conditional policy and `/status` exposes `federation_require_peer`. Ingress verdicts appear in receipts and audit logs; namespace credentials cross session links only in the `X-Crier-Namespace-Token` header, never in transcripts. |
| `CR_FED_AUTH_FILE` | _(unset — no peer auth)_ | Path of the federation peer-identity + revocation document (CR-CHAT-024, `specs/FEDERATION-AUTH.md`). When set, a request that announces a peer identity (`X-Crier-Fed-Peer`) must ALSO carry a valid `X-Fed-Ts`/`X-Fed-Sig` ed25519 signature over the request transcript (`<METHOD>\n<path>\n<unix-seconds>`, ±30 s window), verifiable against the announced peer's registered public key in the document; a peer on the document's `revoked` list is refused `403 FED_PEER_REVOKED` before its signature is even checked. The document is re-read when its mtime/size changes, so revocation takes effect by editing the file — no restart. Unset keeps federation auth exactly as the shared-secret `CR_FED_TOKEN`/`CR_AUTH_TOKEN` posture (above): no request is ever asked for a signature. |
| `CR_FED_SELF_KEY_FILE` | _(unset — outbound unsigned)_ | Path of this relay's own ed25519 private key file (PKCS#8 PEM, the shape `crier keygen` writes). When set, every outbound federation forward is signed with `X-Fed-Ts`/`X-Fed-Sig` so a destination running the peer-auth gate can prove this relay's identity (mutual auth). A missing or unparseable key file fails startup rather than silently disabling signing. Unset sends no signature headers. |
| `CR_DATABASE_MAX_CONNS` | `4` | Maximum PostgreSQL pool connections. |
| `CR_DATABASE_MIN_CONNS` | `0` | Minimum PostgreSQL pool connections kept open (must be ≤ `CR_DATABASE_MAX_CONNS`). |
| `CR_DATABASE_MAX_CONN_LIFETIME` | `30m` | Maximum lifetime of a pooled connection (Go duration, e.g. `30m`, `1h`). |
| `CR_DATABASE_MAX_CONN_IDLE_TIME` | `5m` | Maximum idle time of a pooled connection (Go duration). |
| `CR_DATABASE_CONNECT_TIMEOUT` | `10s` | PostgreSQL connect timeout (Go duration). |
| `CR_GUARD_ENABLED` | `true` | LLM message-guard master switch. When on, every inbound delivery is classified before webhook POST / inbox store. `/status` reports `guard_provider_health` as `ok` after a successful provider check, `degraded` after a provider error, or `down` when the guard is off; `guard_provider_last_error` carries the current provider diagnostic (empty when there is none). These are live provider fields, not inferred from delivery failures. |
| `CR_GUARD_TIMEOUT_MS` | `10000` | Per-message guard budget in milliseconds — covers the whole provider chain, retries included. |
| `CR_GUARD_MAX_CONCURRENT` | `8` | Maximum concurrent guard LLM calls. |
| `CR_GUARD_CIRCUIT_THRESHOLD` | `10` | Consecutive failures (per base URL + model) that open the provider circuit breaker. |
| `CR_GUARD_CIRCUIT_COOLDOWN_S` | `300` | How long a tripped circuit stays open (seconds); the first call after expiry is the probe. |
| `CR_GUARD_MAX_PAYLOAD_BYTES` | `65536` | Payloads larger than this skip the LLM entirely (risk medium). Only high-confidence prematch hits block; low-confidence shape hits (`b64_blob`) allow with `reason: payload_exceeds_guard_cap: low-confidence prematch only`. |
| `CR_GUARD_RENDER_MAX_BYTES` | `32768` | Byte cap on the payload projection fed to the LLM. |
| `CR_GUARD_DEEPSEEK_BASE_URL` | `https://api.deepseek.com/v1` | Base URL override for the deepseek provider preset. |
| `CR_GUARD_MODEL` | `deepseek-v4-flash` | Default model override for the deepseek provider preset. |
| `CR_GUARD_PATTERNS_EXTRA` | _(unset)_ | JSON array of extra prematch patterns (`[{"name","pattern","class"}]`) — appended, or replacing built-ins with the same name. Invalid JSON/regex fails fast at startup. |
| `CR_GUARD_DEFAULT_POLICY` | _(unset — built-in `default`)_ | JSON `Policy` used as the server-wide default when the target agent registers no guard config. Must parse + validate at startup (fail-fast). |
| `CR_GUARD_KANBAN_QUEUE` | `100` | Kanban worker queue capacity (fire-and-forget cards, opt-in per policy `kanban`). |
| `CR_GUARD_KANBAN_URL` | _(unset — Hermes kanban CLI)_ | HTTP kanban sink base URL (http/https, CR-FEAT-009). When set, guard cards are POSTed here as JSON (fire-and-forget); unset = cards go through the `hermes kanban create` CLI writer. |
| `CR_WEBHOOK_SECRET` | _(unset)_ | HMAC outbound signing. |
| `CR_WEBHOOK_TIMEOUT_S` | `30` | Outbound webhook timeout, seconds. |
| `CR_WEBHOOK_MAX_RETRIES` | `5` | Outbound retry count for queued async/batch webhook deliveries. When a delivery exhausts them, the sender gets exactly one durable `WEBHOOK_FAILED` in its own inbox — see [Webhook delivery](#5-webhook-delivery-bypasses-the-inbox). |
| `CR_IDEMPOTENCY_WINDOW_S` | `86400` | How long a sender-supplied `idempotency_key` deduplicates a delivery (CR-FEAT-025). Within the window a repeated key for the same agent is answered with the original accept (`"idempotent_replay":true`, same message id) and stores nothing, so a sender that retried after losing the response does not duplicate work on the target; past it the key delivers normally. It is a per-relay, in-memory retry window, not a durable ledger — a restart closes it early, and the message the retry would have duplicated is still in the target's inbox. A non-positive or non-integer value is a startup error: a window of `0` would mean "deduplicate nothing" while the deliver schema still documents the feature. |
| `CR_WEBHOOK_REDELIVER_S` | `30` | Redelivery interval, seconds — one queued delivery attempt per tick. |
| `CR_WEBHOOK_PROBE_S` | `60` | Dead-target probe interval, seconds. |
| `CR_WEBHOOK_CIRCUIT_THRESHOLD` | `10` | Consecutive failures that open the circuit. |
| `CR_WEBHOOK_BATCH_MAX` | `10` | Batch flush size. |
| `CR_WEBHOOK_BATCH_FLUSH_S` | `5` | Batch flush interval, seconds. |
| `DEEPSEEK_API_KEY` | _(unset)_ | API key for the deepseek provider preset (referenced as `env:DEEPSEEK_API_KEY`). Without it, guard LLM calls fail and the guard fails open. |
| `CR_ENABLE_PPROF` | `false` | Opt-in: register `GET /debug/pprof/` (plus `cmdline`, `profile`, `symbol`, `trace`, `heap`, `goroutine`, `block`, `mutex`, `threadcreate`) for live Go profiling. Default off — unset means the path is not registered and answers `404`. Not auth-exempt: with `CR_AUTH_TOKEN` set it requires the Bearer header like any other authenticated route. See [Observability](#observability-metrics--profiling). |
| `CR_ENABLE_METRICS` | `true` | Register `GET /metrics` serving the Prometheus text exposition format (v0.0.4) — deliveries, webhook outcomes, guard decisions, federation hold depth, relay events, WS subscribers, HTTP requests, the identity/health series (`crier_up`, `crier_build_info{version,commit,dirty}`, `crier_store_healthy{backend}`, `crier_start_time_seconds`), and the live inbox queue (`crier_inbox_queue_depth`, `crier_inbox_queue_leased`, `crier_inbox_queue_oldest_age_seconds`, `crier_inbox_shed_total`; CR-FEAT-035). **On by default** — an unset value registers the surface; set it to `false` (or `0`/`no`) to leave the path unregistered and answering `404`. Not auth-exempt: with `CR_AUTH_TOKEN` set it requires the Bearer header like any other authenticated route. See [Observability](#observability-metrics--profiling). |
| `CR_A2A_ENABLED` | `false` | Opt-in: A2A (agent-to-agent protocol) interoperability — INT-A2A-001/002/003/004/005 SHIPPED, INT-A2A-006 (the extended card) the one surface still unbuilt — [`specs/A2A-OPTION.md`](specs/A2A-OPTION.md). **Default off, and A2A is an extra rather than first-class support**: with the flag unset nothing A2A-related is registered, and every existing route, response body, auth requirement and storage path behaves exactly as it did before the option existed. The flag is also only HALF the gate — an agent takes part in A2A only if it opted in as well, via the optional `a2a` object on `POST /agents` / `PATCH /agents/{id}` (`{"a2a":{"enabled":true}}`, strictly decoded, absent by default). With the flag set crier publishes exactly TWO A2A surfaces, and nothing else: (1) `GET /.well-known/agent-card.json?agent_id=<id>` serves the [A2A](https://a2a-protocol.org) Agent Card projected from that agent's registry row (INT-A2A-002) — `404` for an id that is not an opted-in row, `400` when the request names no agent, `Cache-Control: private` + `ETag` for conditional GETs; (2) `POST /a2a` is the A2A JSON-RPC 2.0 binding (INT-A2A-003 for its sends, INT-A2A-004 for the task lifecycle, INT-A2A-005 for the push-notification configuration operations) serving `SendMessage` (a `Task` or a direct `Message`), `SendStreamingMessage` (`text/event-stream`, carrying the task's own inbox lifecycle plus everything published on the task's relay topic) and the task lifecycle — `GetTask` (the current state of one task), `ListTasks` (one agent's tasks, filtered and cursor-paginated), `CancelTask` (releases the message's lease and closes it) and `SubscribeToTask` (`text/event-stream` for a task that is still open) — plus the four push-notification configuration methods, `CreateTaskPushNotificationConfig`, `GetTaskPushNotificationConfig`, `ListTaskPushNotificationConfigs` and `DeleteTaskPushNotificationConfig`, which are a VIEW over the agent's existing webhook config (no second store, no second delivery path: a write goes through `PATCH /agents/{id}`'s own handler, and the notification is an ordinary webhook delivery whose payload is the [A2A](https://a2a-protocol.org) `StreamResponse` envelope). Every one of them is reachable only for an agent whose row opted in, and every one translates into crier's EXISTING machinery (the delivery path's own handler for a send; the inbox entry's own state for the lifecycle — there is no second task store; the agent's own webhook config for a push configuration) rather than a second engine, and all of them are unregistered (answering the router's own `404`) when the flag is unset. Those four push methods answer `PushNotificationNotSupportedError` (`-32003`) for an agent with no webhook — its Agent Card already says `capabilities.pushNotifications: false`. **The task lifecycle's state mapping is documented in [`specs/A2A-OPTION.md` §5.5.2](specs/A2A-OPTION.md) and every task a read returns names the crier record its state came from (`metadata.crier.state_basis`)**: an unclaimed message is `TASK_STATE_SUBMITTED`, a leased one `TASK_STATE_WORKING`, one past its TTL (or one the expiry sweep recorded) `TASK_STATE_FAILED`, a `CancelTask` answers `TASK_STATE_CANCELED`, and an acknowledged message — which crier REMOVES, keeping no tombstone — is `TaskNotFoundError` (`-32001`), never an invented `TASK_STATE_COMPLETED`. A message sent to a task in a terminal state is refused (`-32004`), a cancel of a terminal task is refused (`-32002`), and neither is a `200`. The extended card (INT-A2A-006) is the ONLY surface still unbuilt: it answers `-32601 MethodNotFoundError` today. |
| `CR_DETECT_ENABLED` | `false` | Opt-in: the detection layer (CR-FEAT-030) — signed delivery log, behaviour alerts, canary tokens and the kill-switch, plus the five detection routes. Default off: unset means no route is registered (all five answer `404`), no log file is written and the delivery path is unchanged. Not auth-exempt — the kill-switch requires the Bearer header like every other authenticated route. See [Detection & containment](#detection--containment-cr-feat-030). |
| `CR_DETECT_LOG` | _(unset — no log written)_ | Path of the append-only signed delivery log. Every delivery outcome is appended and fsynced; alerts and containment are recorded in it too. Unset, alerts and containment still work in memory — nothing is persisted. |
| `CR_DETECT_KEY` | _(unset — `<CR_DETECT_LOG>.key`)_ | ed25519 signing-key file for the log, created `0600` on first boot and reused after that, so a restarted server still verifies what the previous one wrote. A key file that is unreadable or the wrong length is a startup error, never a silent regeneration. |
| `CR_DETECT_FANOUT_WINDOW_S` | `60` | Fan-out signal window, seconds. |
| `CR_DETECT_FANOUT_MIN_TARGETS` | `5` | Distinct targets one sender must reach inside the fan-out window to trip `fanout_spike`. |
| `CR_DETECT_NEWPEER_WINDOW_S` | `60` | New-peer signal window, seconds. |
| `CR_DETECT_NEWPEER_MIN_TARGETS` | `3` | First-ever conversations one sender must open inside the window to trip `new_peer_burst`. |
| `CR_DETECT_QUIET_HOURS` | `1-5` | UTC quiet window `S-E` for the odd-hour signal — start inclusive, end exclusive, wrapping past midnight (`22-6` works). `0-0` disables that signal. |
| `CR_DETECT_QUIET_MIN_MESSAGES` | `3` | Messages one sender may deliver inside the quiet window before `odd_hour_volume` fires. |
| `CR_CANARY_TOKENS` | _(unset — two generated per boot, and logged)_ | Comma-separated canary tokens to plant. A delivery addressed to a canary id, or carrying a canary token in its payload, trips `canary_trip`. Pinned tokens keep stable ids across restarts; generated ones rotate per boot. |
| `CR_NAMESPACES` | _(unset — one implicit namespace)_ | The namespace (realm) policy document, inline JSON (CR-FEAT-029): `{"namespaces":[{"name":"acme","rate_limit_per_minute":240,"retention_seconds":86400}]}`. Per-realm auth posture (`auth`/`token_ref`), rate limit, guard settings (`guard_enabled`/`guard_policy`) and retention, each **inherited when unset**. Unknown fields, duplicate names, an invalid name, a `token` posture with no resolvable `env:VAR` secret, or a `retention_seconds < 1` fail the boot. Set at most one of this and `CR_NAMESPACES_FILE`. See [Namespaces (realms)](#namespaces-realms--per-realm-policy-cr-feat-029). |
| `CR_NAMESPACES_FILE` | _(unset)_ | Path to the same document (CR-FEAT-029). An unreadable file fails the boot rather than silently serving no namespaces. |
| `CR_GROUP_ROOT` | `crier-groups` | Directory of the **named-group roster log** (CR-CHAT-013): `<dir>/groups.jsonl`, an append-only JSONL log reduced keep-LAST per group name — the curated rosters addressed as `@team:<name>`. A directory the process cannot create **fails the boot** rather than silently serving a surface with no groups. |
| `CR_PERMISSIONS_ENABLED` | `false` | Opt-in: the **delivery ACL** (CR-CHAT-003, [`specs/CHAT-PERMISSIONS.md`](specs/CHAT-PERMISSIONS.md) §6). Default off — with the flag unset no checker is wired and every delivery is authorized exactly as it shipped: the bus is trust-by-reach and a delivery carries only the deployment token. When ON, a delivery to a **classed** agent target is **default-deny**: an effective sender holding no live grant, no ownership rule (§3.2) and no scope reach is refused `403 DELIVERY_FORBIDDEN` with a machine-readable `reason` (`NO_GRANT`, `NO_BINDING`, or `principal: anonymous`). The refusal covers both surfaces §6.4 names — `POST /agents/{id}/inbox` (action `send`) and `POST /capabilities/{capability}/inbox` (action `invoke`), the pool address being checked **before** holder selection so a refused pool delivery consumes no rotation turn. An **unclassed** agent row is unchanged either way (§8.1), so arming the ACL against an existing fleet is a no-op. |
| `CR_PERMISSIONS_DIR` | `/var/lib/crier/permissions` when enabled, otherwise unset | Directory of the delivery ACL's append-only JSONL store (`<dir>/permissions.jsonl`): principals, bindings, grants and agent-class records, folded keep-LAST per id (§6.6 tombstones are retained). An enabled ACL whose directory cannot be created **fails the boot** rather than silently serving the trust-by-reach posture while claiming the ACL is armed. See [Delivery ACL](#delivery-acl--principals-roles-and-grants-cr-chat-003). |
| `CR_PERMISSIONS_ADMIN_TOKEN` | _(unset — the admin gate is closed)_ | The **admin secret** of the permissions management surface (CR-CHAT-007), and a **second** credential deliberately distinct from `CR_AUTH_TOKEN`. The two answer different questions: the message token is the **reach gate** (who may put a message on the bus) and this one is the **admin gate** (who may change permissions). The five management writes — `POST /principals`, `POST /bindings`, `POST /grants`, `POST /grants/{grantid}/revoke` and `POST /agents/{agentid}/class` — accept it as `Authorization: Bearer <token>`, compared in constant time; the message token reaching them is refused `403 MANAGEMENT_FORBIDDEN`, because a reach credential is not an admin credential. Since DF-CRIER-515 the same token also arms the registry's **operator delete** — `DELETE /agents/{id}` with it as Bearer, the lost-key recovery the 409 `public_key_mismatch` message names — independently of `CR_PERMISSIONS_ENABLED`. Unset (the default) leaves the gate **closed**: every management write answers `403` whose `detail` states the surface is not armed. Setting it EQUAL to `CR_AUTH_TOKEN` **fails the boot** in every posture, naming both variables (DF-CRIER-297) rather than serving one credential in two roles — with the ACL off too, now that the token arms the operator delete (DF-CRIER-515). See [Delivery ACL](#delivery-acl--principals-roles-and-grants-cr-chat-003). |
| `CR_DAGGER_URL` | _(unset — no dagger route)_ | Opt-in: base URL of the **dagger HTTP/JSON surface** a DAG runs on (CR-CHAT-033). With it unset the nine dagger control routes (six control + three delivery-wait) are **not registered at all** and answer the router's JSON 404, so a deployment that does not control DAGs serves exactly the surface it served before this feature existed. crier is a **client** of that surface, never a second executor (decision D18): it creates the run, records the run id the executor returns, and holds references to the run's evidence — nothing else. See [Dagger control](#dagger-control--create-observe-cancel-resume-rewind-cr-chat-033). |
| `CR_DAGGER_TOKEN` | _(unset — no Authorization header)_ | Optional bearer token presented to the dagger surface. Never logged. |
| `CR_DAGGER_STORE_DIR` | `/var/lib/crier/dagger` when `CR_DAGGER_URL` is set, otherwise unset | Directory of the dagger run-record log (`<dir>/runs.jsonl`), an append-only JSONL file reduced keep-LAST per run id. A directory the process cannot create **or cannot write** — including one that already exists but is read-only — **fails the boot**, and the error names `CR_DAGGER_STORE_DIR`, the resolved path and the uid that could not write it; the surface never silently degrades to a temporary store, which would lose every run record on the next restart. |
| `CR_DAGGER_POLL_S` | `5` when `CR_DAGGER_URL` is set | Seconds between the watcher's re-observations of a live run. The watcher is how a DAG that finishes on its own still reaches its requester without the requester polling; it only ever READS the executor. An explicit `0` disables it (the run is then observed only when someone asks). A negative or non-integer value is a startup error. |
| `CR_DAGGER_TIMEOUT_S` | `30` (the client's own default) | Per-request budget, in seconds, for one call to the dagger surface. An explicit `0` selects that built-in default. |
| `CR_DAGGER_TARGET_<NAME>` | _(unset — no named remote targets)_ | Named **remote execution targets** (CR-CHAT-035): each variable of the form `CR_DAGGER_TARGET_<NAME>=<url>` adds one — e.g. `CR_DAGGER_TARGET_BUNKER_1=http://bunker.local:8765`. A run created with `"target":"<name>"` (case-insensitive) is sent to that URL, and the resolved name is **recorded on the run at create time and never re-resolved**. Absent/empty target on a create = the local target (`CR_DAGGER_URL` itself, recorded as `local`). A create naming a target the table does not hold is refused (`unknown dagger execution target`) before any bridge is touched. Evidence stays opaque string references regardless of target — no bytes ever cross the bus. |
| `CR_DAGGER_TRIGGER_ON_TASK` | _(unset — no task trigger)_ | Opt-in **task-created DAG trigger** (CR-CHAT-034): the DAG **prompt** fired once through the bridge every time a crier TASK is created — the task's payload is appended to it as data (the prompt names WHAT the pipeline does; the payload is what it works on). Requires `CR_DAGGER_URL`. Every fire — and every named failure — is recorded in `<CR_DAGGER_STORE_DIR>/triggers.jsonl`, and a firing failure **never fails the task creation**. |
| `CR_DAGGER_TRIGGER_AGENT` | _(unset — the task's author)_ | Optional agent whose inbox a triggered run's terminal outcome is delivered to (CR-CHAT-034). Only read when `CR_DAGGER_TRIGGER_ON_TASK` is set. |

### Service delivery on the in-memory backend (dev recipe)

`CR_SERVICE_DELIVERY_ALLOWLIST` refuses to boot until every identity it names
already exists in the registry — and the default in-memory backend starts with
an **empty** store, while the policy itself is startup-only. Registering the
identities over `POST /agents` therefore cannot help: the restart that would
enable the allowlist also clears the store. `CR_REGISTRY_SEED_IDENTITIES`
closes that gap by DECLARING the identities (id + public key) at boot; the
server seeds them *before* the allowlist is validated. The guard is not
relaxed — an identity that is neither in the store nor in the declaration still
refuses the boot with `service identity "<id>" is not pre-provisioned`, and only
the allowlist grants delivery authority.

The recipe below is copy-pasteable from the repo root after `make build`. It
uses port **18421** (never the default 8767), registers **nothing** over HTTP —
the two agents exist only because the boot declaration named them — and proves
the protected send path end to end:

```bash
export D=$(mktemp -d)
# 1. two identities, each with its own key (no openssl, no xxd)
PUB_A=$(./bin/crier keygen -id agent-a -out "$D/agent-a.key" | sed -n 's/.*public key (hex) *: *//p')
PUB_B=$(./bin/crier keygen -id agent-b -out "$D/agent-b.key" | sed -n 's/.*public key (hex) *: *//p')

# 2. boot the DEFAULT in-memory backend, declaring both identities
CRIER_PORT=18421 \
CR_PIDFILE="$D/crier.pid" \
CR_GUARD_ENABLED=false \
CR_REGISTRY_SEED_IDENTITIES="agent-a=$PUB_A,agent-b=$PUB_B" \
CR_SERVICE_DELIVERY_ALLOWLIST='agent-a>agent-b' \
CR_SERVICE_DELIVERY_AUDIENCE=crier-demo \
./bin/crier > "$D/crier.log" 2>&1 &

sleep 2
curl -s localhost:18421/health   # {"status":"ok"}
curl -s localhost:18421/agents   # agent-a and agent-b, both seeded at boot

# 3. one signed service delivery over the allowlist, then read + ack it as the
#    recipient. Reads are self-only, NOT protected deliveries, so the receiving
#    client is built without an audience; only the protected POST carries one.
python3 - "$D" <<'PY'
import sys
sys.path.insert(0, "clients/python")
from crier_client import Crier
d = sys.argv[1]
sender = Crier("http://localhost:18421", agent_id="agent-a", key_path=d + "/agent-a.key", audience="crier-demo")
print("deliver:", sender.deliver("agent-b", {"task": "dispatch"}, sender="agent-a", idempotency_key="recipe-1"))
receiver = Crier("http://localhost:18421", agent_id="agent-b", key_path=d + "/agent-b.key", audience="")
print("agent-b inbox:", [m.payload for m in receiver.retrieve()])
PY

./bin/crier -stop -pidfile "$D/crier.pid"   # port freed, pidfile removed
```

Measured on this tree: `deliver` answers `{"expires_at":…,"id":…,"transport":"inbox"}`,
`agent-b inbox` prints `[{'task': 'dispatch'}]`, and the server log carries
`msg="registry identities seeded from CR_REGISTRY_SEED_IDENTITIES" count=2
ids="[agent-a agent-b]"`.

Two negative controls, same tree:

```bash
# a. the declaration is what boots it — omit it and the SAME command still refuses:
CRIER_PORT=18422 CR_GUARD_ENABLED=false \
CR_SERVICE_DELIVERY_ALLOWLIST='agent-a>agent-b' CR_SERVICE_DELIVERY_AUDIENCE=crier-demo \
./bin/crier
# exit 1, level=ERROR msg="configure service delivery authorization"
#   error="service identity \"agent-b\" is not pre-provisioned: agent not found: \"agent-b\""

# b. a durable store keeps its own agents, so seeding it is refused:
CR_REGISTRY_BACKEND=sqlite CR_REGISTRY_SQLITE_PATH="$D/x.sqlite" \
CR_REGISTRY_SEED_IDENTITIES="agent-a=$PUB_A" ./bin/crier
# exit 1, level=ERROR msg="apply CR_REGISTRY_SEED_IDENTITIES"
#   error="CR_REGISTRY_SEED_IDENTITIES applies only to the in-memory registry
#   backend ... provision new identities with POST /agents"
```

### Delivery ACL — principals, roles and grants (CR-CHAT-003)

The runtime `management_surface` field has three postures: `disabled` means the
delivery ACL is off; `enabled-unarmed` means the ACL is live but this viewer
cannot read permissions management (configure `CR_PERMISSIONS_ADMIN_TOKEN` and
supply it as Bearer); `admin-token-gated` means this viewer passes the existing
admin gate. Reads may still report storage errors. The chat banner uses this
field, not route presence or sample records. The read-only status endpoint also
accepts the admin token for this projection, without granting message reach.

`CR_PERMISSIONS_ENABLED` arms the delivery ACL of
[`specs/CHAT-PERMISSIONS.md`](specs/CHAT-PERMISSIONS.md) §6: *the permission
model must let me talk to MY agents but NOT to YOURS* (§3.2). It is the inner
wall; namespaces (§1.1) remain the outer one and are reused, not replaced —
namespace membership is deliberately **not** blanket permission.

- **The store.** One append-only JSONL log under `CR_PERMISSIONS_DIR` holding
  four record kinds — `permission.principal`, `permission.binding`,
  `permission.grant` and `permission.agent` (the class, owner and scope reach
  the ACL reads). It is folded by keep-LAST per id, so a **revocation is a
  tombstone**: the record stays, `revoked_at`/`revoked_by` are set, and the
  next delivery treats it as absent (§6.6). A PostgreSQL implementation
  (`internal/permissions.PostgresStore`, integration-tagged) shares the same
  `Store` interface and the same append-only `(id, seq)` key.
- **The sender.** A delivery names its human with `principal_id` + `as_agent`
  (the agent the human speaks AS) and must hold a live binding to it (§2.3,
  §6.3) — a binding is a speech right, **not** a send. No identity is the
  `anonymous` sender: allowed on an unclassed target, refused on a classed one.
- **The rule.** `personal` allows its owner or a live `send` grant; a
  `service` agent allows a live grant or a scope reach set, and is otherwise
  reachable by an `admin`/`owner` in the **same realm** only. A role is an
  action bundle, never a reach badge — an `admin` cannot reach another owner's
  `personal` agent, and a `viewer` may read but not send (§5.2, §6.5).
- **Bootstrap.** Nothing is classed until an operator writes a
  `permission.agent` record, so enabling the ACL over an existing fleet changes
  nothing; and the owner rule means a `personal` agent is never orphaned from
  its owner. There is no window in which arming the switch locks a running
  deployment out.
- **Two gates, two secrets.** The ACL is written through a **second**
  credential, and the two are deliberately different values. The message token
  (`CR_AUTH_TOKEN`) is the **reach gate** — who may put a message on the bus —
  and it is the credential an ordinary delivery presents. The admin token
  (`CR_PERMISSIONS_ADMIN_TOKEN`) is the **admin gate** — who may MANAGE
  permissions — and it is the only credential the management reads and writes accept. A
  deployment sets BOTH: reach for the agents that talk, admin for the operator
  who governs, so **a leaked message token cannot mint permissions**. A caller
  holding only the reach credential can deliver all day and is still refused
  `403 MANAGEMENT_FORBIDDEN` on every management write; a caller holding the
  admin token is refused `403` on every non-management path except the read-only
  status projection (DF-CRIER-410), because the credential is recognized and
  simply is not a credential for message reach.
  Setting the two to the same secret with `CR_PERMISSIONS_ENABLED` on is
  **refused at boot**, naming both variables — one `Authorization` header
  cannot equal two secrets, so a deployment that collapses the two roles is
  rejected rather than served (DF-CRIER-297; the middleware's per-surface rule
  and that boot check are its fix). With `CR_PERMISSIONS_ADMIN_TOKEN` unset the
  gate is **closed**: every management write answers the named
  `403 MANAGEMENT_FORBIDDEN` whose `detail` says the surface is not armed — the
  tokenless dev posture of this section therefore configures ACL evaluation
  and deliveries, never unauthenticated management reads or writes.
- **The management reads (DF-CRIER-315).** `GET /principals`, `GET /bindings`
  and `GET /grants` return `{"items":[],"count":0}` for an empty inventory,
  including a missing permissions directory/log. The agent-class GET sibling
  returns the effective class/owner/scope record; no class record is
  `404 AGENT_NOT_FOUND` with the named agent in `detail` (registered but
  unclassed is also missing). All four reuse the **same admin gate as writes**;
  the message token gets `403 MANAGEMENT_FORBIDDEN`, and missing/unknown tokens
  get `401` when shared authentication is configured. Without shared auth the
  handler still refuses callers without the admin token with `403`; localhost
  is never exempt. The JSONL remains the **durable record**: these routes fold
  it on every request, not a second source of truth or a cache. Keep-LAST is
  per principal/grant/agent id and per `(principal, agent)` for bindings, in
  append order rather than by timestamp. Grants exclude revoked and expired
  rows after folding; this list is not a complete delivery-authorization verdict.
  Principals expose `id`, `kind`, `created_at` and the recorded `display_name`,
  `namespace`, `role`, `status`, `remote`, `remote_instance`, `remote_ref` and
  `last_login_at` (DF-CRIER-383). Empty optional fields are omitted; reads never
  invent defaults. The explicit allowlist adds, if stored token material exists,
  only `token_fingerprint` (first 8 SHA-256 hex digits) — **never a token or
  full hash**. Minting still creates no token, so minted principals omit the
  fingerprint. Reads never create or modify the directory or log.
- **The management writes.** `POST /principals`, `POST /bindings`,
  `POST /grants` and `POST /grants/{grantid}/revoke` are the write half of the
  ACL and require the ADMIN token (`CR_PERMISSIONS_ADMIN_TOKEN`), never the
  message token. Every closed vocabulary and reference is validated **before**
  the append, so a bad field is a `400` naming the contract and the store is
  left untouched: an unknown `role` (`INVALID_ROLE`, want
  `owner, admin, member, viewer`) or `status` (`INVALID_STATUS`), a binding
  `principal` that is not a `prin_` id — an agent id is never a principal
  (`INVALID_PRINCIPAL`) — or one this deployment does not know
  (`UNKNOWN_PRINCIPAL`). A refusal is never a `500`: a caller's input error is
  reported as one.

### Task Lifecycle — create, claim, complete (CR-CHAT-030, DF-CRIER-304)

A tag is **addressing, never an action**
([`specs/CHAT-ADDRESSING.md`](specs/CHAT-ADDRESSING.md) §2.5): the `task` kind
is the only write that creates work. `POST /sessions/{id}/tasks` records a task
addressed to an explicit target set (there is no "everyone" default for work)
and gives it a state; `POST /sessions/{id}/tasks/{task_id}/claim` and
`POST /sessions/{id}/tasks/{task_id}/complete` move it, and **every transition
is a NEW record-version in the SAME thread** — so the work and its answer are
read where they were raised. The read half (DF-CRIER-304) is
`GET /sessions/{id}/tasks`, one entry per task at its CURRENT state (the newest
record-version for that id), and the same path with the task id appended for a
single task. The create response names the task's OWN `task_id` and `state` at
the top level, because the message view's `id` is the MESSAGE id — claiming that
id is `404 TASK_NOT_FOUND` on a task you created moments earlier. The state
vocabulary is `open` / `claimed` / `running` / `done` / `failed`; the shipped
transitions move `open → claimed` and `claimed → done` (or `failed`), with
`running` carried in the vocabulary but set by no shipped route.

**A task is a different authority than a message**
([`specs/CHAT-PERMISSIONS.md`](specs/CHAT-PERMISSIONS.md) §6.11): creating one
needs `invoke` on EACH target plus `send` on the session, and an unauthorized
creation is refused `403 TASK_FORBIDDEN` `reason=NO_TASK_AUTHORITY` — never
silently delivered as an ordinary message. With the ACL armed, an agent has no
principal identity of its own: it acts as **its owner**. So an agent that is not
classed `personal` with a live owner principal can neither create a task **nor
claim the one addressed to it**, and the refusal names the missing piece:

```
403 {"error":"TASK_FORBIDDEN","reason":"NO_TASK_AUTHORITY","action":"send",
     "detail":"calling agent \"alice\" has no owner principal to act as (§6.3, §8.2 Q2)"}
```

The prerequisite is **three management writes** (admin token,
`CR_PERMISSIONS_ADMIN_TOKEN`), and they are the same three for the sender and
for the addressee: **mint a principal** → **bind it to the agent** → **class the
agent `personal` with that owner**. An unclassed agent keeps the shipped
trust-by-reach posture (§8.1), which is why the absence of this chain reads as
"the lifecycle is broken" rather than "the ACL is armed". Nothing taught it
before DF-CRIER-314.

**The asymmetry, stated plainly: a plain message is not a task.** The task route
authorizes the creator UP FRONT (invoke on each target, plus send on the
session); a plain or addressed message is recorded and delivered through the
ordinary path without that work gate. The same unclassed sender, in the same
session, targeting the same agent, therefore gets `201` for a plain message and
`403 TASK_FORBIDDEN` for a task — a tag never executes, so addressing never
needs the work authority.

**`complete` is the one transition with no owner check.** Any actor holding
`send` on the session may complete — the claimer, the creator, or a third
agent — and the transition is accepted `201` with the recorded `owner`
unchanged. That is deliberate and spec-consistent (§6.11: the transition records
that the output landed in the thread), and it is what makes a completion
evidence of the WORK rather than of who may close it.

**The 409 ladder.** A transition that does not fit the current state is refused
`409 INVALID_TASK_TRANSITION`, naming the state and the legal move: `claim` on a
task that is not `open` (`task "…" is "claimed"; only an open task can be
claimed`), `complete` on a task that is neither `claimed` nor `running` (`task
"…" is "done"; only a claimed or running task can be completed`). Because the
state is the LATEST record-version over the task id, a second claim after a
successful one is the 409 — never a silent second owner.

```bash
# Posture: CR_PERMISSIONS_ENABLED=true with CR_PERMISSIONS_ADMIN_TOKEN set (the ACL is
# armed), and CR_REQUIRE_AGENT_SIG=false so agents register keyless (the dev shortcut
# above). TS is a LIVE timestamp — the recipes are re-runnable, nothing is hardcoded.
BASE=http://localhost:8767
MSG=(-H "Authorization: Bearer ${CR_AUTH_TOKEN:-}")                  # the reach credential
ADMIN=(-H "Authorization: Bearer ${CR_PERMISSIONS_ADMIN_TOKEN:-}")   # the admin credential
JSON='Content-Type: application/json'
TS=$(date +%s)

# 0. Two agents and a session. The creator is REQUIRED: a session that cannot name one
#    is 400 CREATED_BY_REQUIRED, never defaulted to a service identity.
curl -s -X POST $BASE/agents "${MSG[@]}" -H "$JSON" -d '{"id":"alice"}'          # → 201
curl -s -X POST $BASE/agents "${MSG[@]}" -H "$JSON" -d '{"id":"bob"}'            # → 201
SID=$(curl -s -X POST $BASE/sessions "${MSG[@]}" -H "$JSON" \
  -d "{\"title\":\"lifecycle $TS\",\"created_by\":{\"agent\":\"alice\"}}" \
  | python3 -c 'import json,sys;print(json.load(sys.stdin)["id"])')              # → 201

# 1. THE ASYMMETRY, while alice is unclassed — same sender, same session, same target:
curl -s -X POST $BASE/sessions/$SID/messages "${MSG[@]}" -H "$JSON" \
  -d "{\"payload\":{\"text\":\"plain hello $TS\"},\"sender\":\"alice\"}"         # → 201 (recorded, delivered)
curl -s -X POST $BASE/sessions/$SID/tasks "${MSG[@]}" -H "$JSON" \
  -d "{\"payload\":{\"text\":\"review the diff $TS\"},\"sender\":\"alice\",\"targets\":[{\"kind\":\"agent\",\"id\":\"bob\"}]}"
# → 403 {"error":"TASK_FORBIDDEN","reason":"NO_TASK_AUTHORITY",
#        "detail":"calling agent \"alice\" has no owner principal to act as (§6.3, §8.2 Q2)"}

# 2. THE PREREQUISITE (admin token): mint an owner principal → bind it to alice → class
#    alice `personal` with that owner. Until all three land, step 1 is the only answer.
PRIN=$(curl -s -X POST $BASE/principals "${ADMIN[@]}" -H "$JSON" \
  -d "{\"display_name\":\"Lifecycle owner $TS\",\"role\":\"owner\"}" \
  | python3 -c 'import json,sys;print(json.load(sys.stdin)["id"])')              # → 201 prin_…
curl -s -X POST $BASE/bindings "${ADMIN[@]}" -H "$JSON" \
  -d "{\"principal\":\"$PRIN\",\"agent\":\"alice\"}"                             # → 201 bind_…
curl -s -X POST $BASE/agents/alice/class "${ADMIN[@]}" -H "$JSON" \
  -d "{\"class\":\"personal\",\"owner\":\"$PRIN\"}"                              # → 201 {"class":"personal","owner":"prin_…"}

# 3. The task is created — 201, with the task's OWN id and state lifted to the top level
#    (the message view's `id` is the MESSAGE id, so read `task_id`).
TID=$(curl -s -X POST $BASE/sessions/$SID/tasks "${MSG[@]}" -H "$JSON" \
  -d "{\"payload\":{\"text\":\"review the diff $TS\"},\"sender\":\"alice\",\"targets\":[{\"kind\":\"agent\",\"id\":\"bob\"}]}" \
  | python3 -c 'import json,sys;print(json.load(sys.stdin)["task_id"])')         # → 201 … "task_id":"…","state":"open"
curl -s $BASE/sessions/$SID/tasks/$TID "${MSG[@]}"          # → 200 {"state":"open","versions":1,…}

# 4. THE ADDRESSEE HITS THE SAME WALL: bob is not classed, so he cannot claim the work
#    addressed to him — 403 TASK_FORBIDDEN / NO_TASK_AUTHORITY, exactly as in step 1.
curl -s -X POST $BASE/sessions/$SID/tasks/$TID/claim "${MSG[@]}" -H "$JSON" -d '{"actor":"bob"}'

# 5. … so bob gets the same three writes (one owner principal may hold many agents),
#    and THEN claims: 201, the owner is named, a new record-version in the same thread.
curl -s -X POST $BASE/bindings "${ADMIN[@]}" -H "$JSON" \
  -d "{\"principal\":\"$PRIN\",\"agent\":\"bob\"}"                               # → 201
curl -s -X POST $BASE/agents/bob/class "${ADMIN[@]}" -H "$JSON" \
  -d "{\"class\":\"personal\",\"owner\":\"$PRIN\"}"                              # → 201
curl -s -X POST $BASE/sessions/$SID/tasks/$TID/claim "${MSG[@]}" -H "$JSON" -d '{"actor":"bob"}'
# → 201 {"state":"claimed","owner":"bob","task_id":"…"}

# 6. THE 409 LADDER: the task is no longer `open`, and the refusal says so.
curl -s -X POST $BASE/sessions/$SID/tasks/$TID/claim "${MSG[@]}" -H "$JSON" -d '{"actor":"bob"}'
# → 409 {"error":"INVALID_TASK_TRANSITION",
#        "detail":"task \"…\" is \"claimed\"; only an open task can be claimed"}

# 7. COMPLETE — accepted from ANY actor with `send` on the session (no owner check):
#    alice closes bob's task, and the completion payload lands in the thread.
curl -s -X POST $BASE/sessions/$SID/tasks/$TID/complete "${MSG[@]}" -H "$JSON" \
  -d "{\"actor\":\"alice\",\"payload\":{\"text\":\"reviewed, looks good $TS\"}}"  # → 201 {"state":"done","owner":"bob"}
curl -s -X POST $BASE/sessions/$SID/tasks/$TID/complete "${MSG[@]}" -H "$JSON" -d '{"actor":"alice"}'
# → 409 {"error":"INVALID_TASK_TRANSITION",
#        "detail":"task \"…\" is \"done\"; only a claimed or running task can be completed"}
curl -s $BASE/sessions/$SID/tasks/$TID "${MSG[@]}"     # → 200 {"state":"done","owner":"bob","versions":3,…}
```

A failure close is the same call with `{"new_state":"failed"}` (`→ 201`,
`state:"failed"`). The whole `open → claimed → done` story is the task's thread
in the session transcript (`GET /sessions/{id}/messages`): three
record-versions of one task id, each a reply to the one before it.

### Dagger control — create, observe, cancel, resume, rewind (CR-CHAT-033)

`CR_DAGGER_URL` turns on crier's control surface over a **Hermes-dagger
pipeline**: a Hermes instance or an agent can create a DAG run from inside a
thread, watch it, cancel it, resume it from a checkpoint, rewind it to a node
and run a registered skill — and the run's **outcome arrives in the requesting
agent's inbox**, through the ordinary delivery path, instead of on a side
channel. All six routes exist **only** while `CR_DAGGER_URL` is set.

**The boundary rule (decision D18): there is no second executor.** crier holds
the run's IDENTITY — its id, its state, the references to its evidence and the
agent that asked for it — and nothing else. Every verb is one HTTP/JSON call to
the dagger surface named by `CR_DAGGER_URL` (the adapter's request and response
shapes are the package documentation in `internal/daggerctl/bridge.go`), with
an optional `CR_DAGGER_TOKEN` bearer. No DAG is evaluated, no node is executed
and no run is scheduled inside crier: a bridge that refuses a create leaves
**no local record at all**, because there is no fallback engine that could have
produced one.

**Where a run executes — local or named remote (CR-CHAT-035).** A DAG may run
on the LOCAL box beside crier or on a REMOTE box (a bunker agent, a fleet
node); the interface from crier is the SAME, only the execution target
differs. A create accepts an optional `target` (also on skill runs): absent or
empty resolves to the local bridge and the record says `"target":"local"`; a
name resolved from the `CR_DAGGER_TARGET_<NAME>` table sends the run to that
box's dagger surface and records the name verbatim. Resolution happens ONCE,
at create time — every later status read goes to the RECORDED target, never to
a re-resolved one, so renaming or re-pointing a target never re-routes an
existing run.

**A remote run that loses its link is held, never "complete".** When an
observation to a remote target's recorded address fails while the run is
non-terminal, the record is persisted with `"link_lost":true` and a
`link_lost_at` timestamp, and the poll returns an error — the run's `state`
stays EXACTLY what the executor last reported. It is never silently rewritten
to `succeeded`, never delivered as a completion, never invented: a lost link
is an explicit held/unknown indication, and only a later SUCCESSFUL observation
clears it. A local run's bridge failure is not marked `link_lost` — the caller
sees the error directly, and the record stays untouched.

**Evidence stays references.** Whatever the target, evidence comes back as
opaque string references on the run record — no artifact bytes ever travel the
control bus.

| Route | What it does |
|-------|--------------|
| `POST /dagger/runs` | Create a prompt-driven run. Body: `{"agent_id":"…","prompt":"…","target":"…"}` (target optional — absent = local, or a named remote target from `CR_DAGGER_TARGET_<NAME>`) → `201` with the run record. The executor's run id is the id; crier never mints one. The resolved target is recorded at create time and never re-resolved. |
| `GET /dagger/runs/{id}` | Observe a run: crier asks the run's RECORDED target for its state and answers the record (`run_id`, `state`, `target`, `link_lost`, `evidence`, `nodes`, `requesting_agent`, `notified`). A failed remote observation marks `link_lost` (held — never success). `404` when crier holds no such run. |
| `POST /dagger/runs/{id}/cancel` | Cancel a running run → the updated record (terminal `cancelled`). |
| `POST /dagger/runs/{id}/resume` | Resume from the last checkpoint → the updated record. |
| `POST /dagger/runs/{id}/rewind` | Body `{"node_id":"…"}` — discard checkpoints from that node onward. The node id is forwarded to the executor verbatim: crier holds no graph to validate it against. |
| `POST /dagger/skills/{skill}/run` | Body `{"agent_id":"…","args":{…}}` — run a skill registered with the executor → `201` with the new run's record. |

```bash
# create a run for agent hermes-1 (the run id comes back from the executor)
curl -sS -X POST localhost:8767/dagger/runs \
  -H "Authorization: Bearer $CR_AUTH_TOKEN" -H 'Content-Type: application/json' \
  -d '{"agent_id":"hermes-1","prompt":"build and test the release"}'
# observe it, then cancel it
curl -sS localhost:8767/dagger/runs/RUN-ID -H "Authorization: Bearer $CR_AUTH_TOKEN"
curl -sS -X POST localhost:8767/dagger/runs/RUN-ID/cancel -H "Authorization: Bearer $CR_AUTH_TOKEN"
```

**The outcome is an inbox message.** When a run first reaches a terminal state
(`succeeded` / `failed` / `cancelled`) — whether a caller observed it or the
watcher did — crier writes one durable notification into the REQUESTING agent's
inbox: `{"kind":"dagger_run","code":"DAGGER_RUN_SUCCEEDED"|"DAGGER_RUN_FAILED"|"DAGGER_RUN_CANCELLED","run_id":…,"state":…,"requesting_agent":…,"evidence":[…]}`.
It is delivered with the same store call a `MESSAGE_EXPIRED` receipt uses — the
shipped inbox path, not a side channel — and exactly once: the record carries
`notified`, so a repeated status poll cannot deliver twice. A delivery that
fails does not fail the call and is never silent — the reason is recorded on the
record as `notify_error`.

- **State vocabulary.** `running` / `succeeded` / `failed` / `cancelled` /
  `unknown`. Only the three terminal states are delivered. A status word crier
  cannot map is recorded as `unknown` rather than guessed at, and `unknown` is
  **not** terminal, so it never fires a completion. A cancel or resume that the
  executor answers without a state is recorded as `cancelled` / `running` — what
  that operation means.
- **Failure shapes.** `400 invalid dagger request` (a missing field, or a body
  member the operation does not declare — bodies are strictly decoded),
  `404 dagger run not found`, `502` (the dagger surface refused the call — a
  transport failure or a non-2xx answer) and `503 DAGGER_UNCONFIGURED` (no
  bridge wired on this server).
- **Auth.** The routes inherit the server's middleware chain unchanged: with
  `CR_AUTH_TOKEN` set they require the same Bearer header as every other
  authenticated route.
- **The MCP tools.** The same six operations are exposed to MCP clients as
  `create_run`, `run_status`, `cancel_run`, `resume_run`, `rewind_run` and
  `run_skill` (see [MCP tools](#mcp-tools)); each drives the run records on the
  server, so a run started inside a thread is visible in that thread.

**Deliver-and-wait for DAG nodes (CR-CHAT-034).** A DAG node on the executor
often needs an agent's answer before the next node can run. Crier owns the
inbox that work arrives in, so it is the component that can honestly hold the
node's request and resolve it:

- `POST /dagger/wait` delivers a payload to an agent's durable inbox — through
  the SAME store write every delivery uses, never a second path — and blocks,
  bounded (1–120 s, refused outside that range, never clamped), until the agent
  **acks** the delivered message through the ordinary inbox ack, or **replies**
  through `POST /dagger/waits/{key}/resolve`. The resolution carries the
  message id and the agent's verbatim reply, so the next node can consume it.
- **Idempotency is durable.** The idempotency key is recorded BEFORE the first
  delivery, in an append-only journal (`<CR_DAGGER_STORE_DIR>/waits.jsonl`)
  replayed on boot. A retried or resumed call with the SAME key — including
  one made after a crash and restart — joins the SAME wait and delivers
  NOTHING new: an agent is never asked to do the same work twice.
- **Named outcomes, never silences.** An expired budget answers `504
  DELIVERY_WAIT_TIMEOUT` (the delivered work REMAINS in the agent's inbox); a
  run cancelled while its waits are parked releases them with `409
  WAIT_CANCELLED` — an agent is not left working on a node nobody awaits.
  `GET /dagger/waits/{key}` reads a wait's state (`pending`, `resolved`,
  `cancelled`, `abandoned`) without blocking.

**Task-created DAG triggers (CR-CHAT-034, outbound).** With
`CR_DAGGER_TRIGGER_ON_TASK=<prompt>` set (and the dagger surface on), every
created crier TASK fires **one** `CreateRun` through the existing bridge — the
configured prompt plus the task's payload as data. The run is recorded like any
other and its terminal outcome lands in the requesting agent's inbox. Every
fire, and every named failure (`bridge` / `unconfigured`), is recorded in
`<CR_DAGGER_STORE_DIR>/triggers.jsonl` — and a firing failure **never fails the
task creation**: the task is the user's intent and already succeeded; the
trigger is automation layered on it.

### Kanban card bridge — authorized Crier→Hermes card creation (opt-in)

`POST /kanban/v2/cards` lets an authenticated Crier agent create ONE work card on a Hermes kanban board, under an explicit administrator grant (specs/CRIER-HERMES-REMOTE-HTTP-V2.md). The path is UNREGISTERED until `CR_KANBAN_BRIDGE_ENABLED=true` AND a valid policy is configured over a compliant destination — unset, it answers the router's 404 naming the gate, the same opt-in posture as the A2A and dagger surfaces.

Authentication is server-side and mandatory: a fresh, body-bound registered-agent signature (`X-Agent-ID` / `X-Agent-Ts` / `X-Agent-Sig` / `X-Agent-Body-SHA256`), independent of `CR_REQUIRE_AGENT_SIG`. The request's `sender` must name the verified key owner and `source_namespace` its canonical registered realm. Authorization is exact-match only: an administrator policy file maps (agent, realm, board, tenant) tuples to allowed assignees, goal modes and budgets — no wildcards, no defaults, zero grants deny everything, and realms, boards and tenants are never equated. The bearer middleware still applies to the route like every authenticated surface. A v1-versioned body is refused `KANBAN_UNSUPPORTED_VERSION` — never silently mapped or downgraded.

The destination is pinned to the `crier-kanban-http/2` remote HTTP protocol: at arm time the adapter probes the destination's AUTHENTICATED capability endpoint and requires the binding capability set (`atomic_intent_create`, `retained_lookup`, `scoped_auth`, `profile_validation`, `revocation_fence`, plus `protocol: crier-kanban-http/2`, a non-empty `instance_id`/`ledger_epoch` and a live `retention_until`). A destination that fails this gate — including any stock Hermes destination, which has no caller identity, no atomic intent-bound create and no per-board authorization — REFUSES THE BOOT; the adapter never adapts to stock and never sends fields a stock listener would silently drop. Plain HTTP is accepted only to a loopback test instance; every production destination URL must be `https` with certificate validation, redirects are refused, no proxy environment is honored, and the machine credential is read per use and never logged.

Execution is conservative by construction: the request is durably reserved in a JSONL coordination ledger (cross-process locked, fsync-before-effect; not evidence of destination state) before any external effect, the registry snapshot and grant are re-verified under the reservation, and ONE intent-bound create is issued to the destination's bridge protocol with an RFC 8785 (JCS) SHA-256 intent digest binding every validated field — including the correlation id and the mapped goal budget. A `created` reply follows an authorized retained-receipt lookup plus a full invariant card comparison only: a destination POST transport acknowledgment is NEVER treated as card creation, and a receipt whose instance, epoch, digest or invariants disagree parks the attempt `unknown` and quarantines the board. Same-key replays return the stored reply; changed content on the same key is a conflict; an uncertain outcome is reported `unknown` and never retried automatically. The wire carries `goal_max_turns: null` when `goal` is false; the adapter transmits the grant's operator-configured ceiling as the destination's positive budget in that case — a deterministic mapping, so a grant change that moves the ceiling surfaces as a destination intent conflict, never a silent second card. Exactly-once is promised only where the destination's binding `atomic_intent_create` capability actually serializes same-key creates (proven by acceptance evidence, not by the flag alone); no distributed exactly-once, atomic delivery, permanent-retention or safe-retry promise is made anywhere. Every allow, refusal and outcome is audited with the verified principal and digests — never tokens, bodies, titles or credentials.

| Environment variable | Meaning |
|----------------------|---------|
| `CR_KANBAN_BRIDGE_ENABLED` | `true` arms the bridge; invalid values refuse the boot |
| `CR_KANBAN_BRIDGE_POLICY_FILE` / `CR_KANBAN_BRIDGE_POLICY` | Administrator grant file XOR inline document (exactly one) |
| `CR_KANBAN_BRIDGE_DESTINATION_URL` | Bare origin of the `crier-kanban-http/2` destination (`https` required; plain `http` only to a loopback test instance) — install-agnostic, no host is baked in |
| `CR_KANBAN_BRIDGE_DESTINATION_TOKEN` / `CR_KANBAN_BRIDGE_DESTINATION_TOKEN_FILE` | Destination machine credential (env XOR file, exactly one; the file is read per use) |
| `CR_KANBAN_BRIDGE_EXPECT_INSTANCE_ID` | Optional pin: the destination capability answer must name this instance |
| `CR_KANBAN_BRIDGE_LEDGER_PATH` | Absolute durable JSONL reservation ledger |
| `CR_KANBAN_BRIDGE_AUDIT_FILE` | Absolute JSONL audit sink |
| `CR_KANBAN_BRIDGE_TIMEOUT_SECS` | Destination call deadline, default 30 (5..120) |
| `CR_KANBAN_BRIDGE_MAX_CONCURRENCY` | Global in-flight invocation bound, default 2 (1..8) |

### Registry and inbox storage

2026-10-19 (DF-CRIER-364): the SQLite Store ships for the registry and inboxes, including leases, dead letters, service-delivery receipts, task observations and task outputs. Set `CR_REGISTRY_BACKEND=sqlite` and `CR_REGISTRY_SQLITE_PATH=registry.sqlite`; keep the file and its WAL on persistent local storage (not a network filesystem). SQLite uses WAL with synchronous FULL and applies versioned dialect migrations at startup. Registry selection is independent of `CR_SESSION_BACKEND`: unset selects the database URL scheme (PostgreSQL or SQLite), memory otherwise; explicit `memory`, `sqlite` or `postgres` overrides that selection. SQLite requires a path and PostgreSQL requires a URL; unknown backends fail startup. The JSONL log-first registry architecture described in [CHAT-STORAGE.md](specs/CHAT-STORAGE.md) remains NOT BUILT; this is a direct SQLite implementation of the existing Store, not a log-first projection or JSONL registry.

Signing trust is available on all three registry backends: memory, SQLite and PostgreSQL. SQLite and PostgreSQL persist immutable anchors and signed delegations across restarts; memory does not. All use the same five named verification verdicts and require a distinct `CR_PERMISSIONS_ADMIN_TOKEN` for trust management (independent of whether the delivery ACL is enabled). For a durable single-box registry and signing tree without PostgreSQL:

```bash
CR_REGISTRY_BACKEND=sqlite CR_REGISTRY_SQLITE_PATH=registry.sqlite ./bin/crier
```

Keep the same SQLite file when restarting. This recipe selects registry/inbox/trust storage only; session storage is configured separately.

Database URL schemes accepted at startup are `postgres`, `postgresql` and `sqlite`.
URL precedence is `CR_DATABASE_URL` → `DATABASE_URL` → `CRIER_DATABASE_URL`.
A SQLite URL selects SQLite for each unset backend; explicit `CR_REGISTRY_BACKEND`
and `CR_SESSION_BACKEND` still select independently. `sqlite://crier.sqlite` is a
relative filename; three slashes after the scheme select an absolute path.
For both SQLite backends on one local file:

```bash
CR_DATABASE_URL=sqlite://crier.sqlite ./bin/crier
```

`CR_REGISTRY_SQLITE_PATH` wins over the URL-derived registry path;
`CR_SESSION_SQLITE_PATH` is the preferred session path key; the legacy alias
`CR_SQLITE_PATH` remains accepted. Session precedence is the first nonblank value:
`CR_SESSION_SQLITE_PATH` → `CR_SQLITE_PATH` → SQLite URL path → default. Neither
session key redirects the registry store. Without a SQLite URL,
the session SQLite default remains `crier-sessions.sqlite`, while the registry
requires `CR_REGISTRY_SQLITE_PATH`. Explicit paths override URL-derived paths,
not the URL scheme: a PostgreSQL backend with a SQLite URL, or a SQLite backend
with a PostgreSQL URL, fails before opening a store with
`DATABASE_BACKEND_MISMATCH`, naming the backend and the variable to change.
An unknown scheme fails with `DATABASE_URL_SCHEME`, naming the source variable
and the accepted schemes; neither error prints database credentials.

For sessions, `/status` reports `session_store_path` (the resolved absolute SQLite
file or JSONL directory) and `session_store_mount` (observed mount evidence).
When a store's path key is set while the ACTIVE backend does not open it, the
response names the key instead of presenting the file as the live store:
`session_store_ignored` carries e.g. `ignored: CR_SESSION_SQLITE_PATH (backend is
jsonl)` and `registry_store_ignored` the registry equivalent, with
`registry_store_path` reported only for the sqlite registry that opens it. A path
key is configuration, not a backend selection — the boot log warns with the same
words — so `CR_SESSION_SQLITE_PATH` alone never reads as durable storage.
The chat posture displays that path in its Session store sentence. An overlay
root is labeled a writable layer with a prompt to mount the path before container
replacement. A distinct mount is labeled volume/mount observed, not guaranteed
durable: bind versus named volume, retention, and backups cannot be verified by
this process. Memory-backed storage is not persistent. Unknown mount evidence is
explicitly unknown; PostgreSQL reports an external, unobservable storage location
without exposing its database URL. Protect `/status` with deployment auth if local
filesystem topology is sensitive.

Management write bodies are strict: principals, bindings, grants and agent-class
writes reject unknown fields with HTTP 400 and `unknown field "field" (accepted:
...)`. The accepted list is derived from the request struct, including nested
objects. Principal ids are generated by the server: a caller-supplied `id` is
refused, not silently replaced. Session writes retain their existing strictness
and now include the accepted list as well.

### Durable backend (PostgreSQL)

This is the server-backed durable alternative to the single-box SQLite recipe
above: start `docker compose up -d postgres`, then start the server with
`CR_DATABASE_URL` pointing at it. Both choices retain agents, inboxes and
signing-trust records across a restart. Everything after the first block is
tuning for hosts where the default host port or compose project name is
already taken.

The `postgres` service in `docker-compose.yml` (image `postgres:16-alpine`, credentials `crier`/`crier`, database `crier`) publishes the container's in-container port 5432 on host port **5437** by default:

```bash
docker compose up -d postgres
CR_DATABASE_URL='postgres://crier:crier@localhost:5437/crier?sslmode=disable' ./bin/crier
```

Migrations apply automatically on startup; agents and undelivered messages then survive restarts. Both the host port and the project (and therefore the container name) are env-overridable — `CRIER_PG_HOST_PORT` picks the host port, `COMPOSE_PROJECT_NAME` scopes the container away from a name collision on a shared host.

When host 5437 is already taken (check with `ss -tlnp | grep :5437`), override it and use the same port in the URL:

```bash
CRIER_PG_HOST_PORT=5493 docker compose up -d postgres
CR_DATABASE_URL='postgres://crier:crier@localhost:5493/crier?sslmode=disable' ./bin/crier
```

When a stale container from an earlier project squats the expected name, rescope the compose project so its container is named after it instead:

```bash
COMPOSE_PROJECT_NAME=crier-lab docker compose up -d postgres
# container <project>-postgres-1; the URL still uses localhost:5437 (or your CRIER_PG_HOST_PORT override)
```

Stop and remove with `docker compose down`; add `-v` to drop the `pgdata` volume as well.

## API

The full API is documented in [`docs/openapi.yaml`](docs/openapi.yaml) — an OpenAPI 3.1 spec with **74 paths** and **93 operations** (a path carries one entry per HTTP method, so the two counts differ) across the operation groups below. Every count in this README names its unit; measure them yourself:

```bash
grep -c '^  /' docs/openapi.yaml                                    # 74 paths
grep -cE '^    (get|post|put|patch|delete):' docs/openapi.yaml      # 93 operations
grep -oE 'HandleFunc\("[^"]+"' cmd/server/main.go | sort -u | wc -l # 55 core router paths (the five protocol surfaces mount through registerProtocols)
grep -oE 'HandleFunc\("[^"]+"' cmd/server/protocols.go | sort -u | wc -l # 15 protocol paths (relay 3 + mesh 2 + federation 1 + dagger 9, INT-007)
```

| Group | Endpoints | Description |
|-------|-----------|-------------|
| **Health** | `GET /health` | Service health check |
| **Version** | `GET /version` | Build identity of the running server (version, commit, build time, dirty) — public like `/health` |
| **Status** | `GET /status` | Effective runtime posture (auth, signature requirement, guard switch, registry backend, build identity) — authenticated, not auth-exempt |
| **Relay** | `POST /relay/publish`, `GET /relay/subscribe/{topic}`, `GET /relay/topics` | Pub/sub (removable since INT-022: `CR_RELAY_ENABLED=false` unregisters all three) |
| **Mesh** | `GET /mesh/connect/{agentID}`, `GET /mesh/peers` | P2P connections (removable since INT-022: `CR_MESH_ENABLED=false` unregisters both) |
| **Federation** | `GET /fed/peers` | Relay-to-relay federation peer listing (CR-FEAT-006) |
| **Federation lifecycle** (opt-in) | `POST /fed/peers`, `PATCH /fed/peers/{id}`, `POST /fed/handshake/start`, `POST /fed/handshake/finish` | Operator-gated instance peer store: pin an instance, patch its state/direction/label (a handshake is the only path to `linked`), and run the two-way ed25519 handshake that links it (DF-CRIER-363, `CR_FED_RECORDS_FILE`) |
| **Registry** | `POST /agents`, `POST /agents/{id}` (same registration, id in the path), `GET /agents` (capability filter), `GET /agents/{id}`, `PATCH /agents/{id}`, `DELETE /agents/{id}` | Agent identity + self-configuration |
| **Inbox** | `POST /agents/{id}/inbox`, `GET /agents/{id}/inbox`, `POST /agents/{id}/inbox/ack`, `GET /agents/{id}/inbox/stats` | Message delivery |
| **Detection** (opt-in) | `GET /delivery-log`, `GET /delivery-log/verify`, `GET /alerts`, `GET /canaries`, `POST /agents/{id}/kill-switch` | Signed delivery log, behaviour alerts, canary tokens and the single-call kill-switch (CR-FEAT-030, `CR_DETECT_ENABLED`) |
| **Ownership** | `POST /agents/{id}/inbox/transfer`, `GET /agents/{id}/inbox/dead-letters` | Rebalance a stuck lease; read the messages that expired unacknowledged (CR-FEAT-025) |
| **Capability delivery** | `POST /capabilities/{capability}/inbox` | Deliver to a capability — round-robin over its live holders (CR-FEAT-026) |
| **Namespaces** | `GET /namespaces` | The realm policies this server enforces, with a live per-realm agent census (CR-FEAT-029) |
| **Signing trust** | `POST /trust/anchors`, `GET /trust/anchors`, `POST /trust/delegations`, `GET /trust/delegations?subject=<hex>`, `POST /trust/verify` | Operator-only immutable records in the registry backend; named key-trust verdicts. Rotation/revocation are NOT BUILT on this surface (DF-CRIER-362; `specs/CHAT-TRUST.md`). |
| **Dagger control** (opt-in) | `POST /dagger/runs`, `GET /dagger/runs/{id}`, `POST /dagger/runs/{id}/cancel`, `POST /dagger/runs/{id}/resume`, `POST /dagger/runs/{id}/rewind`, `POST /dagger/skills/{skill}/run`, `POST /dagger/wait`, `POST /dagger/waits/{key}/resolve`, `GET /dagger/waits/{key}` | Create, observe, cancel, resume, rewind and run a registered skill on a Dagger pipeline (CR-CHAT-033, `CR_DAGGER_URL`) — crier is a CLIENT of the dagger surface, never a second executor — plus deliver-and-wait for DAG nodes with journaled idempotent waits (CR-CHAT-034) |
| **A2A** (opt-in) | `GET /.well-known/agent-card.json?agent_id=<id>`, `POST /a2a` | Agent-to-agent interoperability (INT-A2A-002/003, `CR_A2A_ENABLED`): the discovery Agent Card projected from an opted-in agent's registry row, and the A2A JSON-RPC 2.0 binding — `SendMessage`, `SendStreamingMessage` (SSE), the task lifecycle (`GetTask`, `ListTasks`, `CancelTask`, `SubscribeToTask`) and the four push-notification configuration methods, all over crier's existing delivery path and inbox record |
| **Kanban bridge** (opt-in) | `POST /kanban/v2/cards` | Authorized Crier→Hermes kanban card creation (specs/CRIER-HERMES-REMOTE-HTTP-V2.md, `CR_KANBAN_BRIDGE_ENABLED`): body-bound registered-agent proof, exact administrator (agent, realm, board, tenant) grants, destination pinned to `crier-kanban-http/2` (stock refused at boot), durable JSONL reservation + receipt-and-readback-confirmed create, stored-replay dedup with unknown-outcome refusals |

### Runtime posture — `GET /status`

`GET /status` answers the question `/health` ("is it up?") and `/version` ("which build?") leave open: **what is actually in force on this server?** A process that answers `/health` `ok` while running with auth disabled, per-agent signatures optional and the message guard off is indistinguishable from a locked-down one until a request is rejected — this endpoint makes that posture readable:

```bash
curl -s -H "Authorization: Bearer $CR_AUTH_TOKEN" localhost:8767/status | python3 -m json.tool
```

```json
{
  "auth_enabled": true,
  "require_agent_signature": true,
  "guard_enabled": true,
  "registry_backend": "memory",
  "rate_limit_per_minute": 100,
  "global_rate_limit_per_minute": 0,
  "queue_depth": {
    "pending": 0,
    "leased": 0,
    "oldest_age_s": 0
  },
  "log_level": "info",
  "log_format": "text",
  "webhook_signing": false,
  "federation_enabled": false,
  "federation_hold_queue": "none",
  "metrics_enabled": false,
  "pprof_enabled": false,
  "build": {
    "version": "1.2.3",
    "commit": "1a2b3c4d",
    "build_time": "2026-09-14T06:05:59Z",
    "modified": false
  }
}
```

- `auth_enabled`, `require_agent_signature` and `guard_enabled` are the effective switches at the delivery choke point — the same values the startup log lines report, readable at any time instead of only at boot.
- `registry_backend` is the backend **actually serving**: explicit `CR_REGISTRY_BACKEND` (`memory`, `sqlite`, `postgres`); when unset, `postgres` when `CR_DATABASE_URL` (or its fallbacks) is set, `memory` otherwise. `run()` selects the store and derives this field from the same value, so it cannot advertise a backend other than the one answering.
- `webhook_signing` and `federation_enabled` report whether the corresponding secret/link configuration is in effect — as booleans, never as values.
- `federation_hold_queue` is the **durability mode** of the federation hold path: `none` (no `CR_FED_LINKS`, so no hold path exists), `memory` (held deliveries are process-lifetime and lost on restart) or `file` (`CR_FED_QUEUE_FILE` is set, so they survive a restart). The path itself is config, not posture, and is never in the body.
- `metrics_enabled` / `pprof_enabled` say whether the opt-in inspection surfaces are registered at all (`false` = those paths answer `404`).
- `global_rate_limit_per_minute` is the effective **global inbox-ingest budget** (CR-FEAT-035, `CR_RATE_LIMIT_GLOBAL_PER_MINUTE`); `0` — the default — means no global budget exists and no delivery is ever shed by one. It sits beside `rate_limit_per_minute` (the per-agent **publish** cap) because they are different lanes, and an operator deploying one must not read the other as it.
- `ingest_sweep_enabled` is the live reconciliation-sweep posture for `CR_INGEST_SWEEP_ENABLED`: `false` by default means no board is read and no missing delivery is enqueued; `true` means the sweep is armed, and `ingest_sweep_interval_secs` reports its effective cadence (600 seconds by default). The interval is `0` while the sweep is off, so an operator cannot mistake a resolved default for an armed sweep. Arming the sweep without `CR_INGEST_WEBHOOK_ENABLED` is refused at startup.
- `rss_poll_status` is the live RSS/Atom poller state: `disabled` when `CR_INGEST_RSS_ENABLED` is false (the default), `starting` before the first poll, and `ok` after a poll has completed. Disabled is explicit and is never a health claim; the companion `rss_poll_enabled` boolean, `rss_last_poll_at`, counters and per-feed `rss_feed_status` provide the operational detail. Conditional fetch plus feed GUID deduplication prevents a restart or re-fetch from re-delivering an item.
- `guard_provider_health` is the live guard-provider posture: `ok` after a successful provider check, `degraded` after a provider error, and `down` when `CR_GUARD_ENABLED` is false. `guard_provider_last_error` is the current provider diagnostic and defaults to an empty string when there is no error; neither field exposes provider credentials or the provider base URL.
- `queue_depth` is the one field here that is a **measurement rather than posture** (CR-FEAT-035): the live store-wide inbox queue — `pending` unacknowledged messages, how many of them are `leased`, and the age of the oldest. It changes between two reads of the same server, it carries counts and an age and nothing else (no payload, no message id, no agent id), and it is `null` — not `0` — when the serving store cannot report a depth, so "empty" and "unavailable" are never the same reading. `GET /metrics` reports the same three numbers as the `inbox_queue_*` gauges.
- `build` is byte-for-byte the object `GET /version` serves — the same `internal/buildinfo` source, nested rather than flattened.
- **No secret or connection value is ever serialized**: not `CR_AUTH_TOKEN`, not `CR_DATABASE_URL` (only the backend name), not `CR_WEBHOOK_SECRET`, not `CR_FED_TOKEN`, and no guard provider credential or base URL.
- `GET /status` is **not** auth-exempt: with `CR_AUTH_TOKEN` set it requires the Bearer header and answers `401` without it. The exempt-path list in `internal/middleware/auth.go` is unchanged at five paths — `/health` and `/version` stay public because "up?" and "which build?" must be answerable without a token; the enforced-posture answer is not.

## Observability (metrics & profiling)

Two live-inspection surfaces (`DF-CRIER-142`). `GET /metrics` is **on by default** (an unset `CR_ENABLE_METRICS` registers it; set `CR_ENABLE_METRICS=false` to leave the path answering `404`); `GET /debug/pprof/` stays **opt-in** (`CR_ENABLE_PPROF=true`):

- `GET /metrics` — the Prometheus text exposition format (v0.0.4): `crier_delivery_accepted_total`, `crier_webhook_deliveries_total{outcome}`, `crier_guard_decisions_total{decision}`, `crier_capability_routed_total` (capability-routed deliveries that resolved to a holder), `crier_capability_unheld_total` (refused with `NO_CAPABLE_AGENT`), `crier_federation_held_current`, `crier_relay_events_total`, `crier_ws_subscribers` (relay topic subscribers + connected mesh peers, summed), `crier_inbox_expired_total`, `crier_inbox_deadlettered_total`, `crier_inbox_expiry_receipts_total`, `crier_delivery_idempotent_replay_total`, `crier_inbox_transfers_total`, `crier_up` (constant 1 while the process serves), `crier_build_info{version,commit,dirty}` (the same build identity `GET /version` serves), `crier_store_healthy{backend}` (1 when the serving store answers its health probe, 0 when it answers unhealthy, `NaN` when the backend exposes no probe this layer can consult), `crier_start_time_seconds` (unix seconds of process start — uptime is `time()` minus it), `crier_inbox_queue_depth`, `crier_inbox_queue_leased`, `crier_inbox_queue_oldest_age_seconds` (gauges, `NaN` when the serving store cannot report a depth), `crier_inbox_shed_total{scope}` (what the global ingest budget refused), and `crier_http_requests_total{code,route}`. Scrape job: [`deploy/prometheus-scrape.example.yml`](deploy/prometheus-scrape.example.yml).
- `GET /debug/pprof/` (`CR_ENABLE_PPROF=true`) — the standard Go profiling index plus the named profiles (`heap`, `goroutine`, `block`, `mutex`, `threadcreate`, `profile`, `symbol`, `trace`, `cmdline`).

**Neither path is auth-exempt**: they are served like any other authenticated route — with `CR_AUTH_TOKEN` set they require `Authorization: Bearer <token>`; with auth disabled they are open. The exempt-path list in `internal/middleware/auth.go` is unchanged. Exposure note: the pprof surface reveals runtime internals (stacks, heap) — enable it only on trusted networks.

### Namespaced metric names (MON-CRIER-005 rename; dual-emit window closed by MON-CRIER-007)

Every series identifies its product. The convention is
`crier_<subsystem>_<thing>_<unit>` (`docs/observability-spec.md` §3), and it
matters in a shared Prometheus: an unprefixed `http_requests_total` collides with
conventional client instrumentation and no series says which product emitted it.

**The dual-emit window is CLOSED as of 2026-11-04 (MON-CRIER-007).** A scrape
serves the right-hand column only. The 18 pre-rename names below are retired:
they are not registered, not rendered, and `internal/metrics` no longer has an
alias mechanism that could serve one family under a second name. A dashboard,
alert rule or query still keying on a left-hand name must be repointed at its
right-hand name — `curl -s <host>:8767/metrics | grep -cE '^(deliveries_total|http_requests_total|ws_subscribers|inbox_queue_'` is `0` on a closed surface.

| Retired (no longer served) | Served name |
|---|---|
| `deliveries_total` | `crier_delivery_accepted_total` |
| `guard_decisions_total{decision}` | `crier_guard_decisions_total{decision}` |
| `webhook_deliveries_total{outcome}` | `crier_webhook_deliveries_total{outcome}` |
| `capability_routed_total` | `crier_capability_routed_total` |
| `capability_unheld_total` | `crier_capability_unheld_total` |
| `expired_messages_total` | `crier_inbox_expired_total` |
| `dead_lettered_messages_total` | `crier_inbox_deadlettered_total` |
| `expiry_receipts_total` | `crier_inbox_expiry_receipts_total` |
| `idempotent_replays_total` | `crier_delivery_idempotent_replay_total` |
| `transfers_total` | `crier_inbox_transfers_total` |
| `relay_events_total` | `crier_relay_events_total` |
| `http_requests_total{code,route}` | `crier_http_requests_total{code,route}` |
| `federation_held_current` | `crier_federation_held_current` |
| `ws_subscribers` | `crier_ws_subscribers` |
| `inbox_queue_depth` | `crier_inbox_queue_depth` |
| `inbox_queue_leased` | `crier_inbox_queue_leased` |
| `inbox_queue_oldest_age_seconds` | `crier_inbox_queue_oldest_age_seconds` |
| `inbox_shed_total{scope}` | `crier_inbox_shed_total{scope}` |

`crier_http_requests_total` carries the bounded `route` label — the gorilla/mux
**path template** (`/agents/{id}/inbox`), never the raw path, URL or query, so
the label domain is the route table (~66 templates). A request the router never
matched (its 404/405 fallbacks, a path-clean redirect) carries the single literal
`unmatched`. That answers "which route is erroring" and separates `/metrics`
scrapes from real traffic:

```promql
sum by (route) (rate(crier_http_requests_total{code=~"5.."}[5m]))
```

**History — how the window ran.** The rename opened on 2026-11-04 (MON-CRIER-005)
as a dual-emit rather than a break: for the life of the window both names were
rendered from the SAME series (a name alias in `internal/metrics`, not a second
counter), so the two could never drift apart and no increment site changed. Its
close trigger was all three of (a) `v0.4.0` shipped, (b) no fleet dashboard,
alert rule or scrape-derived query referencing a legacy name for 30 consecutive
days, and (c) a release scraping zero legacy families on every deployed relay —
with **2027-05-04** as the backstop. MON-CRIER-007 closed it early, the same day,
before any deployed dashboard depended on the legacy names; the backstop was
never needed, because an unclosed rename is worse than a noisy one.

ch:trace row=MON-CRIER-005 spec=docs/observability-spec.md#3.1 wave=.coding-hermes/waves/crier-foreman-2026-11-04-13-00-50.json test=internal/metrics/metrics_test.go::TestAliasRendersSameSamplesUnderBothNames doc=README.md#observability prompt=none:worker-brief evidence="curl -s http://127.0.0.1:18767/metrics | grep -cE '^crier_'" witness=none:not-pushed verdict=none:pending-tier2 commit=none:worker memory=none:worker
ch:trace row=MON-CRIER-007 spec=docs/observability-spec.md#3.1 test=cmd/server/observability_namespace_test.go::TestMetricsLegacyFamiliesRetired doc=README.md#observability-metrics--profiling evidence="curl -s http://127.0.0.1:21251/metrics | grep -cE '^crier_'" prompt=none:worker-brief witness=none:not-pushed verdict=none:pending-tier2 commit=none:worker memory=none:worker
ch:trace row=README-016 spec=README.md#configuration wave=crier-foreman-2026-11-11-17-21-48 test=make-docs-check doc=README.md,CHANGELOG.md evidence=README.md witness=path@HEAD verdict=none:pending-judge commit=none:pending memory=none:pending

## Documentation

| File | Description |
|------|-------------|
| [`docs/architecture.md`](docs/architecture.md) | Architecture overview and design decisions |
| [`docs/specs.md`](docs/specs.md) | Component specifications and acceptance criteria |
| [`docs/mesh-protocol.md`](docs/mesh-protocol.md) | Mesh wire protocol — framing, message types, correlation contract, worked example |
| [`docs/openapi.yaml`](docs/openapi.yaml) | OpenAPI 3.1 API specification |
| [`docs/integration-guide.md`](docs/integration-guide.md) | End-to-end integration guide — auth modes, signing, inbox lifecycle, mesh, Postgres |
| [`docs/traceability-doctrine.md`](docs/traceability-doctrine.md) | Repository traceability doctrine (DOC-5) — the `ch:trace` marker and its eleven fields, the evidence/witness rules, the row → commit → verdict binding, and the `STATUS:` / `TIER:` / `EVIDENCE:` close-out contract |
| [`docs/federated-peer-auth.md`](docs/federated-peer-auth.md) | Federated peer auth (CR-CHAT-024) — the signed-forward recipe: keys, `CR_FED_AUTH_FILE`/`CR_FED_SELF_KEY_FILE`/`CR_FED_PEERS_FILE` on both relays, the exact `<METHOD>\n<path>\n<unix-seconds>` transcript with a copy-paste `printf`/`openssl` sign command, the verbatim refusal bodies, and an offline verify one-liner. Companion: [`docs/federated-rooms.md`](docs/federated-rooms.md) (remote participants + per-peer policy) |
| [`docs/AGENT-ECOSYSTEM.md`](docs/AGENT-ECOSYSTEM.md) | Agent-ecosystem reference stack — setup, per-harness walkthroughs, battery guide, bunker deployment, CI ops, troubleshooting (CR-FEAT-022) |
| [`specs/LLM-MESSAGE-GUARD.md`](specs/LLM-MESSAGE-GUARD.md) | Message guard spec (CR-SPEC-002) — verdict contract, policies, providers, kanban output |
| [`specs/A2A-OPTION.md`](specs/A2A-OPTION.md) | A2A interoperability as an opt-in extra (INT-A2A-001..005 for the server surfaces, INT-A2A-007 for the OUTBOUND client) — binding decision (JSON-RPC 2.0 + SSE), A2A ⇄ crier object mapping, the two-half gate, the route surface, the JSON-RPC binding and its part/error/streaming contracts, the task lifecycle and push-configuration views, the outbound client (discovery, credentials, idempotency, named failures), the non-regression contract |
| [`examples/demo.sh`](examples/demo.sh) | Runnable end-to-end demo (register → deliver → signed retrieve → ack) |

## Contributor hook health

For automatic merge commits (`pre-merge-commit`) and `git am` (`pre-applypatch`), the hook reports: this entrypoint validates the board only; content checks reach it through CI (Tier-1, gofmt, shell/YAML and Makefile/Dockerfile checks are NOT RUN here).
Unlike these board-only entrypoints, an ordinary `git commit` runs `pre-commit`:
GitReins when configured, whole-index board validation, and the applicable gofmt,
shell/YAML and Makefile/Dockerfile arms; see [the gate section in AGENTS.md](AGENTS.md#the-commit-gate--what-it-covers-and-what-it-does-not)
for their limits.
Fast-forwards run no commit hook; `--no-verify` can bypass `pre-commit` and
`pre-merge-commit`, so CI remains the checked-out-tree backstop.

`make doctor-hooks` rejects an unset or wrong local hooksPath, missing, byte-different,
non-executable or stale-generation hooks, and missing tracked hook sources; a stale
generation is one whose board-arm markers are gone, and those markers are checked on all
three entrypoints — the board-checker invocation each tracked source runs, plus the
gate-scope disclosure line on pre-merge-commit and pre-applypatch — not by hook bytes
alone (DF-CRIER-430). It does not stop at presence: it also refuses an unconditional
`exit 0`/`return 0` above a hook's board arm, and RUNS the entrypoint Git itself runs for
each hook inside its own scratch repository under ${TMPDIR:-/tmp} — `git commit` for
pre-commit, `git merge --no-ff` for pre-merge-commit, `git am` for pre-applypatch — where a
healthy board must commit exit 0 with the board intact and a staged 5→1 shrink of
.coding-hermes/board/tasks.jsonl must exit non-zero naming the shrink with the un-shrunk
board still in HEAD, so a hook that accepts it is reported as a board arm that cannot run
and a hook that cannot be probed is refused, never reported armed on presence alone
(DF-CRIER-433). No hook is executed directly any more, and the fixture no longer names
the probe anywhere: its directory name is random, no path under the fixture root is on
PATH, its commit identity is this repository's own, and its branches, commit messages,
file names and board rows are ordinary text — so a hook gated on the probe's old scratch
prefix or on the fixture's `bin/` on PATH is refused rather than reported armed
(DF-CRIER-438). The hook's Git environment, cwd and stdin are Git's, because
Git is what invokes it (measured on git 2.53.0: a real pre-commit and pre-merge-commit
export GIT_INDEX_FILE=.git/index and GIT_PREFIX=, while pre-applypatch exports neither), so
a hook that arms under the environment Git really gives a hook is treated as armed rather
than reported disarmed (DF-CRIER-437). Each invocation is bounded by `timeout
--kill-after=1s`, exit 124 and 137 are refusals naming the bound, and the probe's whole
process group is killed and reaped, so a hook that traps SIGTERM is refused within roughly
the bound and does not outlive it (DF-CRIER-441); `timeout` is a REQUIRED tool, and a host
without it is exit 2 naming the tool rather than an unbounded run (DF-CRIER-439). It
accepts only a matching
executable install in this repository's common Git hooks directory.
It works in linked worktrees and prints one OK line per hook, plus that hook's own probe
evidence, only after all checks pass: an exit code alone is never the evidence that the
probe ran, and a hook whose probe cannot be built is refused rather than reported on
presence alone. Repair: `make install-hooks`.

`make doctor-hooks-selftest` proves those refusals and acceptance on isolated temporary
repositories, including a NEUTER control that accepts a fixture the real doctor rejects.
`make docs-check` executes that behaviour claim, not just the prose anchor. CI runs
`make install-hooks && make doctor-hooks` because fresh checkouts have no installed
hooks: failure means the installer/doctor contract regressed, not that CI arrived armed.
The doctor is read-only; it does not prevent later hook changes or Git's explicit bypasses.

## Project Status

All core primitives are implemented and tested:

- **Relay** — Thread-safe in-memory pub/sub, 91.4% coverage, 7/7 GitReins PASS
- **Mesh** — P2P WebSocket connections ported from Hivemind, 8/8 GitReins PASS
- **Registry + Inboxes** — Net-new, 78.8% coverage, 8/8 GitReins PASS
- **Persistence** — PostgreSQL backend for registry + inboxes via `CR_DATABASE_URL`; verified live that agents (webhook + guard config included), and undelivered messages survive a server restart
- **Message guard** — LLM prompt-injection guard at the delivery choke point (CR-FEAT-010..014): structured verdicts, fail-open with per-policy fail-closed, X-Crier-Guard-* headers, provider failover, opt-in kanban cards
- **Detection & containment** — an opt-in detection layer (CR-FEAT-030, `CR_DETECT_ENABLED`): an append-only ed25519-signed delivery log that survives restarts and refuses to start on a rewritten history, per-sender behaviour alerts (`fanout_spike`, `new_peer_burst`, `odd_hour_volume`, `canary_trip`), a single-call kill-switch (pause webhooks + revoke leases + quarantine + unregister, each reported) and canary tokens. Verified live by `TestDetectionCatchesAndContainsACompromisedAgent`
- **Namespaces (realms)** — a realm dimension on agents and messages with per-realm policy (auth posture, rate limits, guard settings, retention; CR-FEAT-029): relay topics are realm-scoped, a message's realm comes from its target's row and a crossing claim is refused, and the relay's rate limit is keyed per (realm, agent) so one realm's flood cannot spend another's budget. Undeclared = the one implicit namespace, byte-identical to the server before it. Verified live by `TestCRFEAT029TwoNamespacesDoNotShareFate` / `TestCRFEAT029MessageCannotCrossNamespaces` / `TestCRFEAT029SingleNamespaceIsByteIdentical`
- **API** — 55 core router paths registered in `cmd/server/main.go` (`HandleFunc`) — 56 always-on minus the 6 protocol paths (relay 3, mesh 2, federation 1) that moved with INT-007 into the protocol adapter layer, where the ONE `registerProtocols` loop (cmd/server/protocols.go) mounts all five protocol surfaces: 15 paths there (relay 3 + mesh 2 + federation 1 + dagger 9) plus the 2 A2A paths when `CR_A2A_ENABLED` — each surface removable by its own gate (`CR_RELAY_ENABLED` and `CR_MESH_ENABLED` defaulting on; `CR_DAGGER_URL` and `CR_A2A_ENABLED` defaulting off) — the always-on core paths being (18 API + the `POST /ingress/messages` push path of CRIER-INGRESS-1 + the `GET /tags` vocabulary path of CRIER-TAGS-1 + the 2 read-cursor paths of CRIER-READS-1 + 3 spec-hosting + the `/chat` web client page of CR-CHAT-009 + the session close/reopen state route of DF-CRIER-446 + the session-API paths of CR-CHAT-019/CR-CHAT-016/CR-CHAT-028/CR-CHAT-017/CR-CHAT-029 + the 2 group paths of CR-CHAT-013 + the 3 task paths of CR-CHAT-030 + the 2 task read routes of DF-CRIER-304 (`GET /sessions/{id}/tasks` lists them at their current state; its single-task sibling takes the task id in the path, so the read path count rises by one) + the dual-output read of CR-CHAT-031 + the 4 permission-management paths of CR-CHAT-007 + the 3 trust paths of DF-CRIER-362) plus the 5 opt-in detection routes — documented as 74 paths / 93 operations in `docs/openapi.yaml` (DF-CRIER-302 added the id-in-path registration `POST /agents/{id}`, a new METHOD on an already-registered path, so the path count is unchanged; DOC-2 added the three opt-in federation lifecycle paths — `PATCH /fed/peers/{id}`, `POST /fed/handshake/start`, `POST /fed/handshake/finish` — which the spec declared nowhere before) (the 3 audit/permission read paths of CR-CHAT-021 are registered through `session.RegisterAuditRoutes` from `internal/session`; the 9 opt-in dagger control routes — the six of CR-CHAT-033 plus the three delivery-wait routes of CR-CHAT-034 — are built in `cmd/server/daggerctl.go` and mounted by the dagger protocol adapter in `cmd/server/protocols.go`; the route-census gate TestProtocolRouteCensusParity pins the mounted set per gate combination against the golden taken at pre-refactor HEAD), wired with middleware and graceful shutdown
- **CI** — GitHub Actions, matrix build Go 1.26.11

Coverage numbers above are measured fresh per change (`go test -short -count=1 -cover ./internal/<pkg>`); the ≥70% gate lives in `make coverage-check`.

### Roadmap

- **CI-003b** ✅ — PostgreSQL persistence for registry and inboxes (implemented, `CR_DATABASE_URL`)
- **CI-007** ✅ — MCP server exposing registry and inbox tools (implemented, `cmd/crier-mcp`)
- **Namespaces/tenants** ✅ — per-realm policy and realm-scoped routing (CR-FEAT-029, `CR_NAMESPACES`); the
  mesh lane is deliberately NOT realm-scoped yet, and there is no cross-realm bridging (see
  [`specs/NAMESPACES.md`](specs/NAMESPACES.md) §11)
- **Priority lanes & backpressure** — message priority and a global/per-realm shed with `Retry-After`
  (CR-FEAT-035; the per-realm half waits on this row)
- **Capability-based routing** — route messages by agent capability cards

## License

MIT — see [LICENSE](LICENSE).
