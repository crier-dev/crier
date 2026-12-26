# Crier-to-Hermes remote HTTP contract, v2 (revised)

**Status:** REVISED CONTRACT — design authority for the remote-HTTP transport; **PRODUCTION
DISABLED**. Supersedes the destination transport, local-board and CLI portions of
`CRIER-KANBAN-CREATE-V1.md` (Crier commit `acc54ea10010b1ca11901773935f5b1fe514f3a6`,
branch `wt/t_26ea2455`, unmerged) and subsumes the prior draft revisions of this file
(`c9ff90cc` → `ae635a31` → `b677db95`, branch `wt/t_0c0ce616`). Feature enablement stays
blocked on the acceptance battery in Appendix A and the coordination register in §8.
**Ticket:** kanban `crier` `t_1430d0ee` (revision child of `t_0c0ce616`; parents:
audit `t_a5a6223c`, capability verification `t_ae9eabd1`, verification harness `t_fcfcb0a3`).

> **Design ruling 2026-12-25 (owner, binding; resolves the §F1.3/§6 contradiction that
> blocked implementation in kanban `t_75ef9d6f`):**
> 1. The destination protocol is `crier-kanban-http/2` (§6). The production client
>    **refuses stock** — stock Hermes has no caller identity, no atomic intent-bound
>    create, no retained lookup and no per-board/tenant authorization (§2.2, §2.4) — so
>    §F1.3's stock-`POST /tasks` step is **stricken**: the adapter's only destination
>    surface is the §6 bridge (`capabilities` gate at boot, intent-bound `requests`
>    create, retained `requests/{key}` lookup). A destination that fails the capability
>    gate refuses the boot; the feature is never enabled against stock, and no stock-
>    HTTP degraded mode exists in the implementation.
> 2. `goal:false` / `goal_max_turns:null` on the Crier wire maps to the grant's
>    operator-configured `max_goal_turns` ceiling as the transmitted positive budget
>    (the §6 requirement that `goal_max_turns` be positive even when goal mode is off).
>    The mapping is deterministic from the grant, so replays derive the same intent
>    digest; a grant change that moves the ceiling changes the digest and surfaces as a
>    destination `INTENT_CONFLICT` — an uncertain outcome, never a silent second card.
> 3. All baked-in host/path/IP values are forbidden: the destination origin, board,
>    instance pin, policy, ledger, audit and credentials are configuration
>    (`CR_KANBAN_BRIDGE_*`, README env table); no install is hardcoded.
> Implementation status: the ingress route, JSONL coordination ledger, bridge client
> and gates/docs parity landed on Crier `main` (kanban `t_75ef9d6f`, branch
> `wt/t_75ef9d6f`); **production remains disabled** — enablement still requires the
> Appendix A battery on a real supported `crier-kanban-http/2` destination plus §9.
**Evidence pins used by this revision** (all re-verified this run unless quoted from a
cited parent):
- Destination source and binary: stock Hermes **1.0.2+10** @
  `4e6f471621fc4bfdabb18c76144c3c1828b8d857` (`hermes --version` on this host:
  `1.0.2+10.g4e6f471`, install dir `/home/kara/.hermes/hermes-agent`). Installed-tree
  line citations are `[SRC]` at that pin; live isolated-gateway observations are
  `[OBS]`; claims verified both ways are `[X]`.
- Crier base: `origin/main` `7e9b9fd0f7a2bb4d2074146247540f149d808ed7` (this branch adds
  documentation and the harness only; the Go tree is byte-identical to the base —
  `git diff --stat` over `*.go` between the previous base and this one is empty).
- No live deployment, no fork, and no manual edit of installed Hermes source is
  authorized or performed by this document or the tasks that produced it.

---

## 0. Supersession, inventory, and reading order

| Artifact | Location | Status under this revision |
|---|---|---|
| `crier.kanban.create.v1` wire (`CRIER-KANBAN-CREATE-V1.md` @ `acc54ea1`) | branch `wt/t_26ea2455`, unmerged, never deployed (no production config, route unregistered on main) | **SUPERSEDED as a destination transport.** Its Crier-side ingress identity model and ledger state machine remain the reference design (§3, §5, §6); its CLI-subprocess + destination-SQLite transport is **stricken** (§1.2). Disposition of the branch: §7.5. |
| `crier.kanban.selection.v1` (`CRIER-HERMES-SELECTION-V1.md` @ `68b065b5`) | branches `wt/t_ace8807d`, `wt/t_0c0ce616` | **UNCHANGED, still PROPOSED.** This contract keeps its `execution.mode` contract: `immediate` only; `{"mode":"at",…}` is recognized solely to answer `SCHEDULE_UNSUPPORTED` (§F5). |
| `crier-kanban-http/2` (THIS document) | this file | **The versioned remote HTTP contract.** Revision 2; production disabled pending Appendix A + §8. |
| `CRIER-HERMES-REMOTE-HTTP-VERIFICATION.md` + `scripts/remote-http-harness.sh` | this branch (cherry-picked from `wt/t_fcfcb0a3` `ce825b94`+`c5141e88`) | **The executable acceptance battery** for this contract. Appendix A embeds its normative sections; the source file remains authoritative for the harness. |

Reading order for an implementer: §1 (law) → §2 (what exists today, measured) → §3–§5
(normative behavior per concern) → §6 (the proposed destination protocol, not yet
implemented) → §7 (versioning/migration) → Appendix A (how this will be proven).

## 1. Transport law: remote-only, deny-by-default (normative)

### 1.1 The seven production flows

Every production flow below MUST operate through a **verified, authenticated remote
HTTP API to a Hermes gateway on the network**. The seven flows, and the section that
specifies each:

| # | Flow | Section |
|---|---|---|
| F1 | Card creation (authorized Crier agent → destination board card) | §5 F1 |
| F2 | Readback (exact-target confirmation of what the destination stored) | §5 F2 |
| F3 | Authorization (Crier ingress proof + destination boundary) | §5 F3 (also §3, §4) |
| F4 | Assignment (profile selection + stored-assignment confirmation) | §5 F4 |
| F5 | Scheduling (timed execution requests and their refusal) | §5 F5 |
| F6 | Idempotency (scoped keys, intent binding, replay/conflict) | §5 F6 |
| F7 | Uncertain-outcome reconciliation (ambiguity, restart, quarantine) | §5 F7 |

### 1.2 Forbidden dependencies (the stricken v1 set)

The v1 implementation (audit flags A/B/C, re-confirmed by source inspection this
revision cycle) contains three destination dependencies that **MUST NOT** exist in any
v2 implementation:

- **A — local Hermes CLI subprocess.** `CR_KANBAN_BRIDGE_HERMES_BIN`, argv construction,
  rc/stderr-prefix refusal classification, `--completion-contract`/`--created-by`/`--json`
  CLI-only flags: none of these exist in v2. There is no Hermes CLI call anywhere on the
  production create/readback/authorization/reconciliation path.
- **B — direct read of Hermes's board SQLite.** v1's `destination.go`
  (`readOnlyURI`/`ReadbackCards`/`DestinationHasUniqueKeyIndex`/`VerifyBoard`) opened the
  destination's database file `mode=ro` on a shared filesystem. This was the deepest
  violation of the remote requirement. v2 replaces all of it with HTTP readback (§F2)
  and an explicit-board precondition (§F1); the remote-replaceable parts of the v1
  unique-index precondition are re-derived in §F6 (over HTTP the index cannot be
  verified, which changes the exactly-once posture — see the stated consequence there).
- **C — shared-filesystem destination assumption.** `HERMES_KANBAN_HOME` as a local path,
  board identity via local `board.json` hashing, and any "prove exact board file
  selection" requirement: gone. v2 identifies the destination by network identity +
  measured version + explicit board name (§7.2, §F1).

### 1.3 Permitted local Crier state

Local Crier state MAY record reservations and audit but **is never evidence of
destination state** (the comment-thread rule from the audit handoff, retained verbatim
in law): local coordination state and destination-local SQLite/shared files are different
things, and only the latter is forbidden. Concretely:

- **Local policy file (audit flag E — stays local by design).** The administrator grant
  configuration (`CR_KANBAN_BRIDGE_POLICY_FILE` XOR `CR_KANBAN_BRIDGE_POLICY`, ownership/
  permission checked) remains a local Crier concern. What changes from v1: destination
  authorization is no longer *derived* from this local file alone — §4 defines what the
  destination side must independently satisfy.
- **Local audit file (flag F — stays).** `CR_KANBAN_BRIDGE_AUDIT_FILE`, fsync-before-effect,
  allow-path audit failure refuses the request: preserved from v1 unchanged.
- **Coordination ledger (flag D — repositioned).** The v1 five-state reservation ledger
  (`reserved/invoking/committed/unknown/refused`, compare-and-set transitions, stale-
  invoking recovery) is retained as a **state machine** but demoted to coordination-only
  local state. Medium decision (audit open question 7): **JSONL append log**, aligned with
  Crier's canonical durable append-log pattern (`internal/ingress/idempotency.go` +
  `idempotency_jsonl.go`), with fsync-before-effect and file-lock-protected state
  transitions. **`modernc.org/sqlite` is dropped from the bridge dependency footprint**
  (audit migration concern 7 resolved); Crier's own registry/session backends are
  unaffected. Rationale: Crier's house rule is JSONL append logs for durable ledgers and
  SQLite only where a relational store is already owned; a coordination ledger that is
  explicitly *not* readback authority should not add a second storage engine.
- **No local Hermes state is read, written, or required.** No path under the destination
  home appears in any v2 configuration.

### 1.4 Isolation requirements (measured traps, carried into every harness and adapter)

- Destination processes (and any adapter-launched helper) launch with a **scrubbed
  environment** (`env -i` allowlist: `HOME PATH TERM LANG` + explicit service vars).
  Worker shells leak `HERMES_KANBAN_DB`/`HERMES_KANBAN_BOARD`/`HERMES_KANBAN_TASK` and
  `HERMES_DELEGATED_CHILD_CONTEXT`; inherited verbatim they make a gateway read the
  wrong board and refuse every mutation (measured fail-closed fence, `[X]`).
- **One gateway per host for isolated destinations:** an isolated test destination's
  `HERMES_HOME` MUST live **outside** `~/.hermes` (Hermes' runtime-ownership reserve
  refuses a second gateway under the native root; harness asserts and aborts) `[X]`.
- Secrets (`HERMES_DASHBOARD_SESSION_TOKEN`, Crier tokens) are provisioned per-run via
  env or `file:<path>`, never logged, never echoed, deleted with the run's work dir.

## 2. Verified stock destination surface (evidence inventory at the pin)

Everything in this section was verified by the parent tasks and re-cross-grounded this
revision; evidence classes: `[SRC]` installed-source line citations at `4e6f471621f`
(t_ae9eabd1 report §1–§6), `[OBS]` live isolated-gateway probes (t_6fce1cda, 67 probes),
`[X]` both. Nothing here is an assumption silently promoted: the `[A]` items are listed
in §9 and must be probed before enablement.

### 2.1 Endpoints and fields (verified)

- The card surface is the **bundled kanban plugin API** at
  `/api/plugins/kanban/{path}`, mounted by the web server and gated **after** auth — an
  unauthenticated caller receives auth's 401, never a plugin 404 (anti
  plugin-name-oracle ordering, `[X]`). A fresh home exposes **38 kanban-plugin paths**
  (harness D0b openapi census, `[OBS]`; 48 route decorators in source, `[SRC]`).
  Card-lifecycle subset, all `?board=` query-scoped: `GET /board`, `GET /tasks/{id}`,
  `POST /tasks`, `PATCH /tasks/{id}`, `DELETE /tasks/{id}`, `POST /tasks/bulk`
  (fields + `archive` + `reclaim_first`), `POST /tasks/{id}/comments`, `POST/DELETE
  /links`, `GET /boards`, attachments routes, `GET /diagnostics`, `GET /workers/active`,
  run-inspect/terminate, `reclaim`/`specify`/`reassign`, `POST /estimate` `[SRC]`;
  create/read/PATCH/DELETE/bulk/boards exercised live `[OBS]`.
- **Create body (`CreateTaskBody`, 18 fields)** — `title` (required; whitespace-only →
  400), `body`, `assignee` (lowercased by destination), `tenant`, `priority`,
  `workspace_kind` (`scratch|dir|worktree`), `workspace_path`, `parents` (unknown parent
  → 400), `triage`, `idempotency_key`, `max_runtime_seconds`, `skills`, `goal_mode`,
  `goal_max_turns`, `model_override`, `provider_override`, `reasoning_effort`,
  `project_id` `[SRC+OBS]`. Goal fields round-trip verbatim through create + readback;
  goal engine default budget when unset is **20 turns** `[SRC]`.
- **Unknown fields are silently dropped** (pydantic `extra="ignore"`, no error):
  `completion_contract`, `not_before` and any intent digest cannot be expressed over
  stock HTTP `[X]`. Every HTTP-created card carries the server default
  `completion_contract: "local-only"` `[OBS]`.
- **No caller identity:** HTTP creates hardcode `created_by: "dashboard"` `[X]`.
- **PATCH verbs:** status accepts done/blocked/scheduled/review/ready/todo/triage;
  **`running` is refused 400 (claim path only)** `[X]`; `scheduled` is a bare status verb
  with **no `not_before` semantics** `[OBS]` (harness D3e GAP). Last-write-wins: no
  revision/ETag `[X]`.
- **Board lifecycle:** there is **no board-create route** (`POST /boards` is a
  rename/metadata editor) `[X]`; a fresh home's existing slug is discoverable over HTTP
  via `GET /api/plugins/kanban/boards` (harness D-board, `[OBS]`); a create against an
  unknown board is **refused 404** — never silently created or defaulted (harness D0c
  PASS `[OBS]`).

### 2.2 Machine authentication (verified)

- Credential provider: `HERMES_DASHBOARD_SESSION_TOKEN` (env or `file:<path>`)
  provisions **one shared machine secret**; constant-time compare; accepted as
  `Authorization: Bearer` and `X-Hermes-Session-Token` (and `?token=` on `/api/ws`) on
  the gated listener `[X]`. No credential and wrong bearer are refused 401 `[X]`.
- Non-loopback bind engages the sign-in gate; the loopback webapp token and browser
  cookies are **refused across the gate** `[OBS]`; authenticated requests with a foreign
  `Host` header are refused 400 `[SRC+OBS]`; public unauthenticated paths are exactly
  `/api/health`, `/api/status`, `/api/config/defaults`, `/api/config/schema`,
  `/api/model/info`, `/api/dashboard/themes`, `/api/dashboard/plugins`, `/api/cron/fire`
  `[SRC]`.
- **Auth is listener-surface-wide: there is no per-route, per-board, per-tenant or
  per-plugin authorization on this surface** `[X]`. `?tenant=` is a filter, not a
  boundary: the same credential reads every tenant's cards by id (harness D8b GAP
  `[OBS]`). Blast radius of a leaked webapp token includes file upload/download, git,
  config-env editing, gateway ops/restart, run termination, and all kanban mutations
  including hard delete `[SRC]`.

### 2.3 Destination transaction and retention internals (verified)

- Durability posture `[SRC]`: WAL re-enabled on every connect; `PRAGMA synchronous=FULL`;
  `busy_timeout` default **120 000 ms**; `wal_autocheckpoint=100`; `journal_size_limit`
  8 MiB; delegated descendants forced `mode=ro`; a missing board slug raises at connect
  (dead-board resurrection refused). A committed card survives a clean gateway restart
  with identical HTTP readback (harness D10 PASS `[OBS]`) and survived a SIGKILL-restart
  window in the recorded run (harness D9 COMMITTED-SURVIVED `[OBS]`, inherently racy).
- **Create idempotency is application-level and racy** `[X]`: the
  `SELECT … WHERE idempotency_key=? AND status != 'archived'` lookup runs **outside**
  the write transaction; `idx_tasks_idempotency` is a **plain non-unique index**.
  Measured consequences: 10 concurrent same-key POSTs produced 10 distinct cards
  (t_6fce1cda, DB-confirmed) and 5 concurrent same-key POSTs produced 5 distinct live
  cards in the harness (D6 GAP `[OBS]`); sequential replay returns the **original card
  ignoring replayed intent** (D5a PASS, no 409 INTENT_CONFLICT — D5b GAP `[OBS]`);
  archived rows are invisible to dedup so the key is reusable (D7a GAP `[OBS]`);
  `DELETE` is a hard delete (row + links + attachments) that ends the key's dedup
  entirely (D7b PASS `[X]`); no TTL on tasks; events GC defaults to 30 days and applies
  only to done/archived tasks `[SRC]`.
- **Claim/dispatch (destination-side CAS):** `claim_task` is an atomic `ready → running`
  transition inside `BEGIN IMMEDIATE` with parents-gating, leak close, claim TTL,
  `expect_assignee` guard; stale running cards are reclaimed after
  `dispatch_stale_timeout_seconds` = **14 400 s** (4 h) with heartbeat + PID liveness +
  orphan reconciliation `[SRC]`. `kanban.dispatch_profiles` names the profiles this
  home's dispatcher may claim; unset = any existing profile; **empty list = claims
  nothing (fail-closed)** `[SRC]`. The dispatcher config table (interval 60 s,
  in-gateway default, failure_limit 2, caps) is stock behavior Crier does not control
  and MUST NOT assume beyond this inventory `[SRC]`.
- **No outbound push on card events.** Completion/block notifications go to the
  subscribing gateway session's messaging channel, not to arbitrary URLs; the webhook
  platform delivers agent replies, not card events `[SRC]`. Remote reconciliation is
  **poll-only** (§F7).
- Capability flags **advertise, they do not enforce**: `/v1/capabilities` reports
  `jobs_admin: false` while `/api/jobs` is live under key auth `[SRC]`. Never treat a
  capability flag as an authorization statement; probe the endpoint.
- **`/v1/runs` has a real durable idempotency store** (`runs_idempotency.db`:
  `PRIMARY KEY (scope, key)`, `BEGIN IMMEDIATE` around reservation/lookup/close, 24 h
  terminal-only retention, closed-key tombstones, honest `durable:false` fallback)
  `[SRC]`. **This is NOT kanban-create uniqueness and MUST NOT be substituted for it or
  cited as evidence of scoped authorization** (review-thread rule, retained): the runs
  store scopes by credential, lives on a different surface, and covers run admission
  only.

### 2.4 What stock verifiably does NOT provide (measured absences)

The harness battery records each of these as a named GAP (negative control) on stock
and as a FAIL on a claimed-compliant destination (Appendix A §4/§5):

1. No atomic intent-bound create — concurrent same-key duplicates (D6), no intent
   conflict (D5b), unknown fields silently dropped (D4).
2. No retained key lookup — dedup excludes archived rows (D7a); DELETE hard-deletes
   (D7b); no receipt/tombstone API to resolve an ambiguous key (D9-empty case).
3. No caller identity on HTTP creates (D2c) and `completion_contract` not settable (D4).
4. No per-board/per-tenant authorization (D8b); no board-create route; `scheduled` is a
   bare verb with no `not_before` (D3e).
5. No optimistic concurrency (no revision/ETag).
6. TLS termination, credential rotation, and revocation ordering: not measurable by the
   harness in stock mode; production enablement remains gated on §3/§4 requirements.
7. No outbound card-event push (§2.3).

## 3. Machine authentication requirements (normative)

Deny-by-default is the law for every credential decision on both sides:

| Probe | Required verdict (both surfaces) | Verified stock basis |
|---|---|---|
| No credential | refused **401** before any route/plugin logic | harness D1a PASS `[OBS]`; 401-before-404 anti-oracle `[X]` |
| Wrong/expired credential | refused **401** | harness D1b PASS `[OBS]` |
| Valid machine credential, forbidden action | refused **403** (or the endpoint's named refusal) | §4 posture; stock has no scoped refusal — see §9 gap 3 |
| Valid machine credential, granted action | only then processed | harness D1c PASS `[OBS]` |

Normative requirements for the production transport:

1. **One canonical spelling:** the v2 client sends `Authorization: Bearer <machine
   token>`. Stock also accepts `X-Hermes-Session-Token` (harness D1d) — acceptance is
   recorded, but v2 pins the Bearer spelling and MUST NOT rely on the alternate.
2. **TLS:** production traffic uses TLS with server-name and certificate validation.
   The acceptance battery may run plain HTTP only between isolated processes on a
   non-loopback interface, recording TLS as an explicit gap (Appendix A §8.1).
3. **Credential handling:** provisioned via env or `file:<path>`; read per use; never
   logged, echoed, or embedded in request bodies or receipts; deleted with the run in
   test contexts; rotation = re-provision + restart of the destination (the session-
   token provider's cookie binding signs browser sessions out on rotation `[SRC]`).
4. **Not a machine API:** browser OAuth sessions, loopback exemptions, and query-token
   file tickets are not machine credentials for this contract; the client MUST refuse
   to configure them.
5. **Redirects refused** (house rule inherited from `internal/hermesession`); strict
   JSON response decoding (duplicate keys rejected); bounded response sizes; no proxy
   environment honored for destination calls.
6. **Crier ingress identity (unchanged from v1, still normative):** the Crier-side
   `POST /kanban/v2/cards` service ingress verifies a direct registered Crier agent's
   Ed25519 signature over the exact raw body in **mandatory-body mode** (method, path,
   timestamp, raw-body SHA-256) against a single trusted registry snapshot, binds
   payload `sender`/`source_namespace` to the verified key owner's registered realm,
   and denies federated, anonymous, in-process-translated, human-principal and legacy
   unbound requests — enforced independently of `CR_REQUIRE_AGENT_SIG`. A bearer token,
   inbox row, relay publish or caller-supplied `verified` field is not proof.

## 4. Authorization boundaries (normative + verified limits)

- **Crier-side grant tuple (local policy, v1 semantics retained):** exact match on
  `(verified agent, canonical realm, destination board, tenant, allowlisted assignee
  profile(s), goal budget ceiling, mode flags, quota)` — no wildcards, no fallback, no
  auto-provisioning. Re-checked before reservation and again immediately before any
  uncommitted create. Revoked grants refuse; a post-revocation replay denies access
  without revealing or deleting a prior card. Rate/quota limits are explicit operator
  settings with hard implementation maxima.
- **Destination-side reality (verified):** stock has **no destination-scoped
  authorization** (§2.2). The v2 contract therefore defines the boundary posture:
  - The webapp machine token is handled as a **root-equivalent secret** for the
    destination home (§3.3 handling rules are mandatory, not advisory).
  - Production enablement requires the destination to sit behind a **separately secured,
    explicitly recorded service boundary** (dedicated host/container, network policy
    restricting who can reach the listener, secret distribution isolated from Crier's
    other credentials). The deployment record MUST name the boundary.
  - Listener-wide reach is **not** per-board/tenant authorization. Any multi-tenant
    enablement additionally requires a scoped destination credential (§8, coordination
    item C4) or a destination-side grant mechanism that does not exist at the pin —
    until then, all tenants on one board share one boundary and this residual risk is
    recorded, not papered over.
  - **Revocation ordering MUST be specified and demonstrated before enablement** (§9
    gap 4): operations committed before revocation may have happened; requests after
    revocation must fail. Stock offers no test seam for destination-transaction
    revocation ordering; this remains a gate, not a checked box.
- **Dispatch containment ≠ authorization:** `kanban.dispatch_profiles` (empty = claims
  nothing) is the only destination-side scoping primitive (§2.3). The contract uses it
  to bound which profiles the destination's dispatcher may claim on shared boards; it
  does not scope the HTTP credential and MUST NOT be described as if it did.

## 5. The seven production flows — normative behavior

Codes in `code` font are the Crier ingress reply codes (v1 vocabulary, unchanged);
HTTP statuses shown are the Crier ingress's own replies to its authenticated callers.

### F1 — Create

1. The Crier ingress accepts the **v1 field set verbatim, re-versioned**
   (`crier.kanban.create.v2`): `version`, `sender`, `source_namespace`, `destination
   {board, tenant}`, `title`, `body`, `assignee`, `goal` (bool), `goal_max_turns`
   (1–20 and ≤ grant ceiling when `goal:true`; MUST be null otherwise), `key`,
   `correlation_id` — strict JSON, no duplicate/unknown keys, sizes as v1 (title 1–200
   bytes, body ≤ 16384 bytes, whole request ≤ 32768 bytes, `key`/`correlation_id`
   grammar as v1). The field set is deliberately IDENTICAL to v1 so the implemented and
   reviewed ingress validation ports unchanged; only the transport and wire version
   change (§7.1). [Ruling 2026-12-25: the null wire budget for `goal:false` maps to the
   grant's `max_goal_turns` ceiling as the transmitted positive destination budget —
   see the ruling block at the top of this document.]
2. The adapter derives the **destination key** from the full scope digest
   `(protocol version, verified agent, canonical realm, board, tenant, key)` — never
   the caller key alone — and computes an **intent digest** over every validated field
   including `correlation_id`.
3. **[AMENDED by the 2026-12-25 ruling — the stock step is stricken.]** The adapter
   POSTs to the §6 destination protocol: `POST /api/plugins/kanban/bridge/v2/requests`
   with exactly `protocol: crier-kanban-http/2`, `instance_id`, `board`, `tenant`,
   `key` (the destination key), `intent_sha256` (RFC 8785 JCS SHA-256 of the
   transmitted `intent`), and `intent{source_principal, source_realm, correlation_id,
   title, body, assignee, goal_mode, goal_max_turns, completion_contract:"local-only",
   not_before:null}`. The destination is chosen ONCE at boot through the authenticated
   `capabilities` gate and MUST implement the binding capability set; a stock
   destination — or any destination failing the gate — refuses the boot, so no stock
   `CreateTaskBody` POST, no fields stock silently drops, and no `workspace_*` pins
   over stock are ever sent. The wire grants no `model_override`, `provider_override`,
   `priority`, `skills`, `project_id`, `parents`, `max_runtime_seconds`, `triage` or
   expandable workspace kinds (§F4.3): they are refused `INVALID_REQUEST` at ingress,
   never a silent passthrough.
4. The board is **always named explicitly**: it is a REQUIRED request field on the
   bridge protocol (`board` inside the `requests` body and on the retained lookup)
   and in the grant tuple — the destination never infers a "current" board (`[SRC]`;
   forbidden). The board MUST already exist (administrator precondition); an unknown
   board is refused by the destination (stock analog measured 404, harness D0c).
   Crier never creates boards.
5. Refusals before any effect (no destination call): `INVALID_REQUEST` 400 (malformed,
   unknown version → `UNSUPPORTED_VERSION`), `UNAUTHENTICATED` 401, `NOT_AUTHORIZED`
   403 (no matching grant), `RATE_LIMITED` 429 (quota), `UNAVAILABLE` 503 (board not
   verified reachable/granted, policy invalid, audit failure). A **timed** request is
   refused per F5 without reservation or card.

### F2 — Readback

1. A `created` reply is emitted **only after** an exact-target authorized readback on
   the SAME connection discipline (bounded timeout, strict decode) — on the bridge
   protocol, the retained receipt lookup `GET
   /api/plugins/kanban/bridge/v2/requests/{key}?board=…&tenant=…` (a separate
   authorized GET from the create POST), whose receipt must bind the same key, intent
   digest, instance and epoch, and whose card snapshot must match every invariant
   below. [AMENDED 2026-12-25: this is the §6 lookup, not the stock
   `GET /api/plugins/kanban/tasks/{task_id}` route.]
2. The readback compares the full invariant set — idempotency key, title, body,
   assignee, tenant, goal fields, `workspace_kind` — ignoring mutable dispatcher state
   (status/claim/timestamps), exactly the v1 `CardMatches` discipline, now over HTTP.
3. Readback failure, mismatch, timeout, or a non-200 is an **ambiguous outcome** (F7),
   never a `created`.
4. The POST response body alone is **never** sufficient: with `created_by` hardcoded
   and unknown fields dropped, only a readback proves what the destination stored.

### F3 — Authorization

1. Crier ingress proof (§3.6) → grant match (§4) → destination authorization evidence
   (§4 posture) — in that order, each failing closed.
2. The destination credential authorizes the **machine at the destination**; a shared
   network location or a bearer used only at Crier is not destination authorization.
3. Authorization is re-checked under the reservation before the uncommitted create
   (v1 discipline, preserved); audit allow-path failures refuse the request before any
   effect (v1 discipline, preserved).

### F4 — Assignment

1. `assignee` is an explicit, operator-allowlisted destination profile name. The four
   dimensions (verified Crier **principal**; destination **board namespace** =
   board+tenant, never a realm; Hermes **profile** = `assignee`; **model/provider**)
   must never conflate — the coordination note `eac52a18` rule, retained verbatim.
2. The adapter verifies the **stored** assignment, tenant, goal flag and bounded turn
   budget via readback before reporting `created` (F2). Assignment is not evidence a
   worker started, that a particular model ran, or that anything completed; a `created`
   reply confirms stored card state only.
3. Model/provider/priority/skills/workspace-kind-expandability are **not representable
   in this wire version** (refused `INVALID_REQUEST` at ingress), even though stock
   HTTP would accept several of them (§2.1). Granting them is a future wire version
   with its own grant schema — never a silent passthrough.
4. **Profile validation is readback-only at the pin — measured.** Stock records
   whatever `assignee` string it is given (lowercased) and performs **no
   installed-profile validation at create**: this task's isolated-gateway probe
   (Appendix B, run 2, cell P2) POSTed `assignee:"harness-no-such-profile-xyz"` and
   the destination answered **200, stored the label verbatim, status `ready`**.
   `PROFILE_UNAVAILABLE` is therefore **not answerable over stock HTTP**; the
   destination-side claim gate (`kanban.dispatch_profiles`, §2.3) and Crier's own
   allowlist are the only profile fences. Readback proves the stored label, never
   profile availability or execution (audit open question 10 resolved as a measured
   limitation, not an assumption).
   This task's probe (Appendix B, run 2, cell P1) also measured the workspace pin:
   explicit `workspace_kind:"scratch"` + `workspace_path:""` round-trips verbatim with
   `project_id:null` — no project inheritance attached (audit open question 5
   resolved: expressible and verified by readback).

### F5 — Scheduling

1. **`SCHEDULE_UNSUPPORTED` (422) is retained for every timed request** — all three
   prior documents agree and this revision does not soften it (audit open question 9).
   `{"mode":"at",…}` / any `not_before`-shaped request is recognized, refused 422,
   and produces **no reservation, no card, no job**.
2. Verified basis: stock has no `not_before`; `scheduled` is a bare status verb with no
   timing semantics (harness D3e GAP `[OBS]`); `status=running` is refused over HTTP
   (harness D3c PASS `[OBS]` — claim path only); `kanban_schedule` parks an existing
   task and is not atomic with create, so **create-then-park is unsafe** and forbidden.
3. Enablement of timed execution requires a supported **atomic no-early-execution
   destination operation** (§6 `atomic_schedule`) or an equivalent upstream-supported
   capability — a coordination prerequisite (§8, C-item), never an adapter-side
   workaround.

### F6 — Idempotency

1. **Key scope** (v1, retained): `(protocol version, verified agent, canonical realm,
   board, tenant, key)`; destination key = scope digest; **intent digest** binds every
   validated wire field including `correlation_id`.
2. **Crier-side ledger** (coordination-only, §1.3): persist `reserved(scope,digest)`
   before the HTTP call, `invoking` durably before issuing it; same key + different
   intent → `KEY_CONFLICT` 409, never created; concurrent same-key requests serialize
   across every adapter instance via the ledger's cross-process lock; identical replay
   returns the stored reply.
3. **Destination idempotency (stock, measured — §2.3)** is a best-effort duplicate
   damper, not a guarantee: pre-transaction lookup, non-unique index, archived-skip,
   hard-delete-ends-dedup, replay-ignores-intent. Consequences, stated as law:
   - **The v1 unique-index precondition cannot be satisfied remotely.** v1 verified a
     UNIQUE index over `tasks.idempotency_key` via local `pragma_index_list`; over
     HTTP there is no such probe. **[Amended by the 2026-12-25 ruling: the stock-HTTP
     posture no longer exists in the implementation — the adapter refuses stock and
     the only destination surface is the §6 bridge, where exactly-once rests on the
     binding `atomic_intent_create` + `retained_lookup` capabilities verified at
     boot.]** The adapter still sends the destination key (it is the reconciliation
     handle, F7) and MUST NOT describe it as a uniqueness guarantee beyond what the
     destination's binding capabilities enforce.
   - Enabling any exactly-once claim requires the proposed destination protocol's
     `atomic_intent_create` + `retained_lookup` capabilities (§6) or an equivalent
     **upstream-supported** mechanism (§8 C1) — an isolated/laboratory index on stock
     is explicitly not a supported remote API and cannot establish it (draft rule,
     retained verbatim in law).
4. Never reissue a create after an uncertain outcome merely because a timeout, a 404 or
   a list response shows no result (v1 law, retained).

### F7 — Uncertain-outcome reconciliation

1. Everything after `invoking` that is not a confirmed exact readback is **`unknown`**:
   terminal for automation, never auto-retried, persisted across restarts (v1 law,
   retained). A clean pre-write refusal (validation/authorization before any
   destination effect) may be rejected and the reservation removed; a destination
   refusal observed **before** any card could exist is recorded `refused` only if
   provably zero-side-effect — over HTTP, a 4xx on POST is treated as refused-with-
   readback-check (zero-row census for the key) before parking; anything else is
   unknown.
2. **Reconciliation is poll-only** (§2.3): authorized HTTP census of the scoped key on
   the explicit board (harness `dst_census` pattern — live cards carrying the
   destination key), then exact-target readback + full invariant compare on a match.
   - exactly one matching card with matching invariants → commit after readback;
   - zero matches → **remains unknown**: 404 is not proof of absence (no retained
     lookup/tombstone exists at the pin, §2.4 item 2) and a delayed writer or an
     archive event can hide a committed card from the live census (archived-skip is
     measured, D7a);
   - multiple or mismatched → the board is **quarantined** until a human clears it
     (v1 law, retained; stock cannot fence, D9).
3. Restart reconciliation re-acquires the ledger lock and reconciles `invoking`/`unknown`
   reservations exactly as v1 specified — census over HTTP, never SQLite, never the
   CLI. Pre-release ledgers are not migrated (recreated); old reservations are never
   auto-replayed into a new destination (§7.3).
4. **No distributed exactly-once, atomic delivery, permanent retention or safe retry is
   promised** anywhere in this contract, in any mode (draft law, retained verbatim).
   Even a single-match reconciliation cannot prove no future duplicate while other
   in-flight creates are unfenced. Inability to establish required uniqueness keeps the
   feature **disabled**, not silently degraded (draft law, retained).

## 6. Proposed destination protocol `crier-kanban-http/2` (compatibility target)

**This section is a proposed compatibility target, not an assertion that any endpoint
exists today.** At the pin, none of these routes exist; implementing them requires an
**upstream-supported Hermes change** — no fork, no installed-source patch, no proxy
that merely forwards to today's unsafe POST (draft law, retained). The production
client MUST refuse stock 1.0.2+10, missing capabilities, unrecognized versions,
redirects, and an unauthenticated or mismatched instance. The draft's §6 specification
is retained in full as the normative proposal — operations table, exact POST body
(`protocol`, `instance_id`, `board`, `tenant`, `key`, `intent_sha256`, `intent{...}`,
all required; RFC 8785 JCS hashing verified by recompute, not trust), receipt semantics
(immutable binding of scope+key+intent+card id over the advertised retention window),
error codes (`INTENT_CONFLICT` 409, `INVALID_REQUEST` 400, `PROFILE_UNAVAILABLE` 422,
`SCHEDULE_UNSUPPORTED` 422, `UNAVAILABLE` 503), retention/restore fencing
(`instance_id`/`ledger_epoch`/`retention_until`; restore without the ledger changes the
instance id and fences old requests), and the rule that capability endpoint flags gate
create (missing/false required capability → refuse; `atomic_schedule:false` additionally
refuses scheduled requests).

Additions locked by this revision:

- The capability endpoint is **authenticated** like every other operation (draft rule,
  restated as a MUST).
- Capabilities are **binding, not advertisement**: unlike stock `/v1/capabilities`
  (advertise-not-enforce, §2.3), a v2 destination that answers `atomic_intent_create:
  true` must actually serialize concurrent same-key creates; the acceptance battery
  (Appendix A D6) proves it under `--profile v2`, where a stock-shaped answer FAILs.
- `/v1/runs` durable idempotency (§2.3 do-not-substitute rule) is not a substitute for
  any operation in this protocol.

## 7. Versioning and migration from v1

### 7.1 Wire-version inventory and `UNSUPPORTED_VERSION`

| Version | Surface | Status |
|---|---|---|
| `crier.kanban.create.v1` / `.reply.v1` | Crier ingress (route `POST /kanban/v1/cards`, unmerged) | **Retired.** A v1-versioned request to the v2 route answers **400 `UNSUPPORTED_VERSION`** — never silently mapped, never downgraded (clean break; audit migration concern 2 verifies no production v1 clients exist: the feature is default-off, route unregistered on main, no config anywhere; "no deployment has it set" remains unverifiable from the repo and is checked operationally at enablement, §7.3 step 0). |
| `crier.kanban.create.v2` / `.reply.v2` | Crier ingress **route `POST /kanban/v2/cards`** (audit open question 11 resolved: new path, clean break, deprecation shims unnecessary) | This contract's Crier wire. Field set identical to v1 (§F1.1); reply vocabulary unchanged (`created`/`rejected`/`in_progress`/`unknown` + stable `code`, bounded generic `message`; HTTP mapping unchanged from v1). |
| `crier.kanban.selection.v1` | selection design (proposed) | Unchanged (§0). |
| `crier-kanban-http/2` | destination protocol (proposed, §6) | Not implemented at the pin; production client refuses stock. |

### 7.2 Version pinning (installed vs running)

- Every deployment record pins the **running** destination version + commit as measured
  over HTTP (`/api/health` → `displayVersion`/`commit`, harness D0a) and the Crier build
  commit; the installed tree is separately pinned for source citations. The two are
  distinct facts and both are recorded (audit migration concern 4).
- Behavior of Hermes versions newer than the pin is unverified (§9 gap 9); the client
  treats an unexpected version as a configuration error, not an automatic pass.

### 7.3 Migration steps (draft steps, completed with this revision's decisions)

0. **Operational pre-check (audit open question 14's residual):** confirm no deployment
   carries `CR_KANBAN_BRIDGE_ENABLED` before the first v2 enablement; the repo cannot
   prove a negative, so the check is a named step, not an assumption.
1. **Keep the v1 branch disabled and prevent its deployment as the v2 bridge**
   (§7.5); preserve old records and unknown outcomes; never auto-replay or migrate them
   into a new destination.
2. **Inventory** destination identity, old key scopes, outstanding reservations and
   retention/restore history; **quarantine** ambiguous entries (pre-release ledgers are
   recreated, not migrated — v1 law).
3. **Agree and version** a supported destination HTTP capability contract and
   authorization with its owners (§8) — stock gaps C1–C7 are coordination
   prerequisites, not implementation details.
4. **Implement** the remote client (Crier ingress v2 route + JSONL coordination ledger +
   HTTP adapter) per §1–§5, with the gates-parity work of §7.6.
5. **Enable only after** every Appendix A cell passes on the exact supported versions
   (profile `v2` for a compliant destination; profile `stock` runs are diagnostic, never
   release green — review-thread rule), including the two-machine acceptance path
   (Appendix A §6), and old ledger state has been explicitly reconciled by remote
   evidence.

### 7.4 Rollback

Rollback disables new creates (feature gate off), preserves all reservations and
tombstones for operator reconciliation, and performs **no** CLI fallback and **no**
retry of ambiguous writes (v1 law, retained verbatim).

### 7.5 Disposition of the v1 branch (audit open question 14 — resolved)

`wt/t_26ea2455` stays **unmerged** as the reference implementation of the Crier-side
ingress identity model and ledger state machine. Its destination transport (CLI
subprocess, destination SQLite reads, `HERMES_KANBAN_HOME`) is stricken by §1.2 and the
branch MUST NOT be deployed as the v2 bridge; any future integration lifts the ingress
validation and ledger semantics onto the v2 transport, it does not merge the branch.

### 7.6 Docs/gates parity duties for the implementing task (audit concern 6)

Registering `POST /kanban/v2/cards` requires, at the implementing task's own base:
`cmd/server/main.go` HandleFunc + gate wiring, the gates parity table
(`cmd/server/gates.go` + `gates_test.go`), `docs/openapi.yaml` (+ `make generate` for
the embedded copy; path/operation counts and the `internal/mcp/spec_drift_test.go`
operation classification), README env/table claims if printed, and `docs/claims.yaml`
route probes booted with temp dirs — `make docs-check` and the full suite green before
merge. (Counts are not quoted here because they are measured at the implementer's
base, not this one.)

### 7.7 Dependency footprint (audit concern 7 — resolved)

The v2 bridge drops `modernc.org/sqlite` (§1.3 ledger decision). No new dependency is
introduced by this contract; the HTTP client uses the standard library consistent with
`internal/hermesession` patterns.

## 8. Coordination register (missing capabilities → owners / blockers)

The draft named scheduler cards `t_a5fcb267` and `t_851cf927` and Operator card
`t_eb53d696` as the coordination owners. **This revision verified on 2026-12-13 that
none of those cards is reachable from the crier kanban board** (`kanban_show` for each
id returns "task not found") — the same outcome as the audit's prior cross-board
comment attempt (open question 13). Coordination with those owners is therefore
**recorded as actionable blockers below**, per the task directive ("coordinate … where
possible; otherwise record actionable blockers without inventing APIs or exactly-once
guarantees"). Each item names the verified absence (§2), the required capability, and
the fail-closed consequence. Enabling stock built-ins is allowed when verified; **no
fork and no installed-source editing is authorized** (audit open question scope, draft
law).

| # | Missing capability (verified absence) | Required for | Owner / status |
|---|---|---|---|
| C1 | Atomic intent-bound unique create with retained lookup + tombstones (§2.4 items 1–2) | Any exactly-once claim; safe unknown-resolution | Upstream (scheduler/Operator). Blocker recorded. Without it: unknown = terminal, no exactly-once, ever (§F6.3). |
| C2 | `completion_contract` (and any non-`CreateTaskBody` field) settable over HTTP (§2.4 item 3) | Intent contracts beyond `local-only` | Upstream. Interim: server default `local-only` + verified readback (§F1.3, §10/OQ3). |
| C3 | Caller identity on machine writes (§2.4 item 3) | Audit attribution at the destination | Upstream. Interim: Crier-side digest-only audit + accepted residual risk (§10/OQ4). |
| C4 | Destination-scoped per-board/tenant authorization + revocation ordering test seam (§2.2, §2.4 item 4) | Multi-tenant enablement; enablement generally (§4) | Operator. Blocker recorded: webapp token = root-equivalent; scoped credential must be coordinated upstream. |
| C5 | Board lifecycle over HTTP (§2.1) | Self-service provisioning | Operator runbook keeps provisioning an ops step; contract requires existing board + remote discovery (§F1.4). |
| C6 | Optimistic concurrency on cards (§2.4 item 5) | Conflict-safe external mutation | N/A for v2 (reconciliation uses readback + invariant compare, never compare-and-set — §F7). |
| C7 | Retention regime for adapter-owned boards (no TTL; hard delete ends dedup; archive breaks lookup visibility) (§2.3) | Any retention/`retention_until` promise | Operator must commit the regime before enablement; until then the contract promises none. |
| C8 | Capability flags that bind (§2.3 advertise-not-enforce) | Trustworthy gating | Upstream; §6 makes v2 capability answers binding; stock flags are never authorization statements. |
| C9 | Outbound card-event push (§2.3) | Push-based reconciliation | Upstream. Interim: poll-only reconciliation (§F7.2). |
| C10 | Two-machine transport proof (§9 gap 1) | Final acceptance | Operator-run acceptance configuration (Appendix A §6 `--hermes-url/--hermes-token`); harness supports it; not executed by this revision (recorded limitation, Appendix B). |
| C11 | Destination process ops requirements (scrubbed env, one gateway per host + home outside `~/.hermes`, secret provisioning, restart for config) (§1.4) | Any isolated destination | Operator runbook; enforced by the harness (Appendix A §2). |
| C12 | Remote work execution alternative (stock `/v1/runs` durable admission, steer/approval/stop/resolve-unknown) | Optional future channel | Recorded as an **addition** to the adapter story, not a replacement — it provides no card identity, board scoping, or kanban dedup-key semantics (§2.3 do-not-substitute rule). |

## 9. Explicit unverified gaps (each blocks enablement until proven)

1. **Two-machine transport**: every live observation to date is same-host separate
   processes over a non-loopback interface; the true two-machine path is harness-
   supported but not yet executed (C10).
2. **TLS**: no TLS termination/validation measured (Appendix A §8.1); production
   requires it (§3.2).
3. **Destination-scoped authorization**: absent at the pin (§2.2); posture §4 is the
   compensation, not a replacement (C4).
4. **Revocation ordering**: not demonstrable on stock; gate stays closed (§4).
5. **Credential rotation**: provider supports re-provisioning (`[SRC]` cookie-binding
   sign-out); end-to-end rotation under the v2 client is unmeasured.
6. **Workspace scratch semantics over HTTP**: measured by this task (Appendix B run 2,
   P1): explicit `workspace_kind:"scratch"` + empty `workspace_path` round-trip with
   `project_id:null` — expressible and verified. Unmeasured residual: behavior when a
   project-bound board default could interact with an omitted workspace field — the
   contract removes the question by always sending explicit values (§F1.3).
7. **Destination-side profile validation**: measured absent at create (Appendix B run
   2, P2: unknown assignee accepted and stored verbatim); `PROFILE_UNAVAILABLE` is not
   answerable over stock HTTP (§F4.4).
8. **Basic-provider lockout internals and 429-on-wrong-password**: only 401 observed;
   rate-limit internals untested (`[OBS]` limitation, inherited from the capability
   report).
9. **Behavior of Hermes versions newer than the pin** (`4e6f471621f`): unverified;
   upstream `main` (`5bbe43864e` at check time) was behaviorally identical for
   dedup-critical code — re-verify at any deployment pin (§7.2).
10. **Goal-judge auto-pause on budget exhaustion**: judge constants verified; the pause
    transition itself unexercised (inherited `[A]`).
11. **E2E adapter leg (Appendix A E0–E6)**: the Crier route does not exist on this
    base (E0 SKIP at `7e9b9fd0f7a2`); the full Crier→Hermes acceptance battery runs at
    the implementing task.

## 10. Audit open-question resolution ledger (t_a5a6223c OQ1–15 → this revision)

| OQ | Resolution (section) |
|---|---|
| 1 destination instance identity | No stock concept; pin by URL+credential+measured version; `instance_id`/`ledger_epoch` only via §6; restore = operator quarantine until then. (§7.2, §6, §F7.2) |
| 2 credential/authorization boundary | Listener-wide acceptable ONLY behind separately secured recorded boundary, token = root-equivalent; scoped auth is a hard prerequisite for multi-tenant enablement (C4); revocation ordering gate stays closed. (§4) |
| 3 completion_contract | Rely on server default `local-only` + verified readback; other value at readback = refusal. (§F1.3, §2.1) |
| 4 adapter-write proof | Idempotency-key + full-field readback compare IS the proof; `created_by=dashboard` residual risk (unfenced native dashboard writers are indistinguishable) accepted and recorded; Crier audit stays digest-only. (§F2.4, §F4) |
| 5 workspace pinning | Probed by this task (Appendix B run 2, P1); normative rule: explicit `scratch` + empty path + readback verify. (§F1.3, §F4.4, §9.6) |
| 6 board provisioning | Administrator precondition + remote discovery; unknown board refused (verified D0c). (§F1.4) |
| 7 reservation medium | JSONL append log; `modernc.org/sqlite` dropped. (§1.3, §7.7) |
| 8 archive/delete without tombstones | Quarantine-first; live-only census measured; 404 ≠ absence; no invented query. (§F7.2, §2.4) |
| 9 scheduling | `SCHEDULE_UNSUPPORTED` retained without softening. (§F5) |
| 10 profile validation remotely | Readback-only; unknown-assignee behavior probed (Appendix B run 2, P2); `PROFILE_UNAVAILABLE` only if probed refusal exists, else gap. (§F4.4) |
| 11 route/version surface | New path `POST /kanban/v2/cards`, wire `.v2`; clean break, no shims; parity duties named. (§7.1, §7.6) |
| 12 two-machine evidence | Harness supports it; operator-run acceptance path documented; this revision executed same-host separate-processes only (Appendix B limitation). (§8 C10, §9.1) |
| 13 coordination routing | Owner cards verified unreachable from this board on 2026-12-13 → blockers recorded (§8). |
| 14 v1 disposition | `wt/t_26ea2455` stays unmerged as reference; transport stricken; never deployed as v2 bridge. (§7.5) |
| 15 negative controls | Stock-profile GAP cells + `--profile v2` FAIL mode + D11 guard liveness retained as the negative-control requirement. (Appendix A §4, §9) |

---

## Appendix A — Acceptance battery (embedded from `CRIER-HERMES-REMOTE-HTTP-VERIFICATION.md`)

> Provenance: sections 3, 4, 5, 6 and 8 of
> `specs/CRIER-HERMES-REMOTE-HTTP-VERIFICATION.md` (this branch, cherry-picked from
> `wt/t_fcfcb0a3` `ce825b94` + `c5141e88`), embedded verbatim per the harness task's
> handoff ("embed spec sections 3/4/5/6/8 as the acceptance appendix; section 7 is the
> recorded stock run"). **The source file is authoritative**; if it and this appendix
> ever disagree, the source file wins and this appendix must be re-synced. Section 7
> (recorded runs) is Appendix B below.

### A.1 Harness surface (source §3)

The harness drives: `scripts/remote-http-harness.sh [--phase all|crier|destination|e2e]
[--profile stock|v2] [--bind HOST] [--allow-loopback] [--hermes-url URL --hermes-token
TOKEN] [--keep]`.

- Default mode boots both processes locally. The gateway binds the first global IPv4
  address (non-loopback → sign-in gate ON, real network transport); `--bind HOST`
  overrides; loopback requires `--allow-loopback` and marks gate-dependent observations.
- `--hermes-url/--hermes-token` is the **two-machine acceptance path**: the harness
  drives an already-running gateway on another host (operator-provided isolated
  instance, never a live deployment); process-control cells SKIP.
- `--profile stock` (default): cells record stock-shaped answers to required
  guarantees as `GAP` (named, confirmed absent guarantee — a negative control, never a
  PASS). `--profile v2`: the same observations are FAIL. A PASS in either profile means
  the cell's expectation held.
- Exit codes: `0` no FAIL/ERROR; `1` at least one FAIL/ERROR; `2` misuse or missing
  hard dependency (named).

Prerequisites: bash 4+, curl, jq, openssl, ss (iproute2), go (builds crier from the
worktree), `hermes` CLI on PATH for the destination phase (stock install; the harness
forks no Hermes source). No PostgreSQL, no Docker.

### A.2 Cell registry (source §4)

Mapping: v2-contract requirement → cell id → expectation on stock (`stock`) and on a
compliant destination (`v2`). All destination verdicts are HTTP-only.

| Cell | Contract requirement | stock expectation | v2 expectation |
|---|---|---|---|
| D0a/D0b | pin exact destination identity + route census | PASS when health/openapi answer; version + kanban-path count recorded | PASS; version must satisfy the version pin gate |
| D1a–D1d | no/wrong/correct machine credentials | no-credential and wrong-bearer refused 401/403 (PASS); machine bearer accepted (PASS); alternate header recorded | same, plus refusal of any non-scoped credential class |
| D2a–D2c | exact create + authorized readback | field matrix (title/body/assignee/tenant/priority/goal_mode/goal_max_turns/idempotency_key) verified verbatim; `completion_contract` forced to server default; `created_by` recorded (`dashboard` = GAP: no caller identity) | PASS incl. caller-bound `created_by` and settable completion contract |
| D3a–D3e | assignment + scheduling readback | assignee PATCH persists + reads back (PASS); `status=running` refused 400 (PASS: dispatcher fence); `status=scheduled` is a bare verb with no `not_before` semantics (GAP: SCHEDULE_UNSUPPORTED) | scheduling requests either atomic or refused 422 SCHEDULE_UNSUPPORTED |
| D4 | intent-bound create expressible over HTTP | unknown create fields (`completion_contract`, `not_before`, intent digest) silently dropped → GAP | intent fields accepted and read back |
| D5a/D5b | duplicate requests: sequential replay + intent conflict | replay returns the ORIGINAL card (PASS); same key + different intent silently accepted → GAP (negative control: no INTENT_CONFLICT) | replay 200/201 with original receipt; changed intent 409 INTENT_CONFLICT |
| D6 | concurrent same-key serialize | 5 racing same-key POSTs → census counts distinct live cards; >1 → GAP (negative control: uniqueness absent) | exactly 1 |
| D7a/D7b | retention: archive/delete must not enable key reuse | archive makes the key reusable (new id) → GAP; DELETE is a hard delete, readback 404 (PASS: recorded honestly) | retained tombstone lookup keeps the key reserved |
| D8a/D8b | cross-tenant denial | `?tenant=` filter excludes other tenant's card from the list (PASS); the SAME credential reads the other tenant's card by id → GAP (negative control: no per-tenant authorization) | read of an ungranted tenant's card refused 403 |
| D9 | ambiguous outcome + reconciliation | POST in flight; gateway SIGKILLed mid-flight; gateway restarted from the same home; reconcile by HTTP census of the key. Outcome recorded: single match = COMMITTED-SURVIVED; multiple = DUPLICATE (GAP); none = UNKNOWN with no retained lookup (GAP: stock has no receipt/tombstone API) | unknown resolves via retained receipt exactly once; mismatches quarantine |
| D10 | restart persistence | graceful restart, HTTP readback of D2 card identical (PASS) | same |
| D11 | harness guard liveness (negative control) | destination STOPPED → probe returns transport failure 000 → PASS (a dead destination can never look green); destination restored after | same |
| C0a–C0d | Crier-side authn/deny (separate home/process) | `/health` public 200; `/status` no token 401; with bearer 200; wrong bearer refused (all PASS) | same |
| C1a/C1b | Crier register + authenticated readback | PASS | same |
| C2a–C2c | Crier deliver/retrieve roundtrip over HTTP | PASS (two messages: one retrieved, one left unclaimed for C3; inbox payloads are base64-encoded and are decoded before matching — measured) | same |
| C3 | Crier durable restart persistence (measured, not assumed) | agent + durable queue survive a restart on per-home sqlite; retention is measured via `queue_depth` in the retrieve response because the pre-restart retrieve LEASES its batch and leases survive the restart, gating re-claim until expiry (measured: queue_depth=2 retained) — if the queue came back empty → GAP recording the measured retention boundary | same |
| D-board / D0c | explicit board + instance binding | a fresh home has no harness board and stock has no board-create route, so the harness DISCOVERS the existing slug over HTTP (`GET /api/plugins/kanban/boards`, measured slug `default`) and always names it explicitly; a create against an unknown board must be refused (measured 404) — never silently created or defaulted | same, plus instance binding per the v2 capability endpoint |
| E0–E6 | Crier→Hermes through the adapter, over HTTP | `POST /kanban/v2/cards` probed with a `.v2` body (t_75ef9d6f implementation: the route registers only while `CR_KANBAN_BRIDGE_ENABLED=true` AND a compliant `crier-kanban-http/2` destination passes the boot capability gate). 404 (gate unset) → SKIP-PREREQUISITE naming the gate; 401/403 → route armed and denies, and E1 (unsigned POST → 401) executes; E2–E6 stay gated on a compliant destination — stock is refused at boot by design (parent ruling 2026-12-25). E0b records the stock-boot-refusal negative control whenever a stock destination URL/token is available | full acceptance battery (E1 authn/deny through Crier, E2 create+readback, E3 duplicate serialize, E4 intent conflict, E5 ambiguous reconcile, E6 restart both) |

### A.3 Unsupported / prerequisite register (source §5, fail-closed)

Recorded as named gaps, never smoothed over:

1. `SCHEDULE_UNSUPPORTED` — stock has no `not_before`; `scheduled` is a bare status
   verb; `status=running` is claim-path-only. Timed scheduling is unsupported (D3e).
2. No atomic intent-bound create — concurrent same-key duplicates observed (D6); no
   intent conflict (D5b); unknown fields silently dropped (D4).
3. No retained key lookup — dedup excludes archived rows; DELETE hard-deletes (D7); no
   receipt/tombstone API to resolve an ambiguous key (D9).
4. No per-board/per-tenant authorization — one listener-wide machine token reaches
   every board and tenant (D8b); no board-create route over HTTP.
5. No caller identity on HTTP creates (`created_by=dashboard`) and `completion_contract`
   not settable (D2c/D4).
6. No optimistic concurrency (no revision/ETag on PATCH — last-write-wins).
7. TLS, credential rotation, revocation ordering: not measurable by this harness in
   stock mode; production remains gated on the v2 transport requirements (validated
   TLS, scoped credentials, destination-transaction revocation checks).
8. E2E adapter leg requires the HTTP client (`crier-kanban-http/2` or the v1 route
   behind `CR_KANBAN_BRIDGE_ENABLED` on a later base) — SKIP until it exists; cells are
   defined and capability-gated (E0–E6).

### A.4 Exact commands (source §6)

```bash
# full battery, local boot (default): builds crier, boots both isolated
# processes, runs crier + destination + e2e-gated cells
scripts/remote-http-harness.sh

# phases separately
scripts/remote-http-harness.sh --phase destination
scripts/remote-http-harness.sh --phase crier

# two-machine acceptance path (operator starts the isolated gateway on the
# remote host first; never a live deployment):
#   remote$ HERMES_HOME=/tmp/iso-home hermes gateway run \
#             --listen 0.0.0.0:28810   # with HERMES_DASHBOARD_SESSION_TOKEN set
scripts/remote-http-harness.sh --phase destination \
  --hermes-url http://<remote-host>:28810 --hermes-token <machine-token>

# future destination implementing crier-kanban-http/2: stock-shaped answers FAIL
scripts/remote-http-harness.sh --profile v2

# pin the transport endpoint; keep homes/evidence for inspection
scripts/remote-http-harness.sh --bind 100.x.y.z --keep
```

Evidence lands in `$TMPDIR/crier-remote-http.XXXXXX/evidence.log` (one `REQ` line per
probe with masked credentials, one `CELL <id> <verdict>` line per cell, census counts,
cleanup-leak warnings if any) and the cell table on stdout. `--keep` preserves the
whole work dir for inspection.

### A.5 Limitations (source §8)

1. **Same-host network transport.** The default run binds a non-loopback interface of
   one host (sign-in gate ON, real socket path) — the same shape `t_6fce1cda` measured.
   True two-machine transport is exercised via `--hermes-url` and is the operator-run
   acceptance configuration; the harness supports it but the recorded runs did not
   execute it.
2. **Ambiguity cell is windowed, not deterministic.** D9 SIGKILLs the gateway on a
   timer (0.4 s) after dispatching the POST; which side of the destination transaction
   the kill lands on is genuinely racy. The cell therefore asserts the RECONCILIATION
   observation is self-consistent and HTTP-only, and records the outcome class; it does
   not (and must not) pretend to force a specific outcome. Both windows (post-commit
   and pre-commit) are valuable; run-to-run variation is expected and is the point.
3. **Stock-only execution.** Cells marked GAP ran against stock Hermes 1.0.2+10; a GAP
   confirms an absent guarantee on that version and does not predict any other build.
   The v2 profile exists so the same battery becomes the acceptance gate when a
   compliant destination exists.
4. **sqlite in the Crier home is test storage.** Production Crier durability
   requirements (PostgreSQL per ci-003b) are unchanged; the harness measures flows, not
   the production storage backend.
5. **Gateway boot environment.** The isolated gateway installs its default plugins on
   first boot like any fresh home; the harness does not disable that (stock behavior)
   and the boot poll tolerates it (90 s budget, then fail-closed with the log tail).
6. **Gate tooling note for gate owners (not this spec's scope):**
   `scripts/check-demo-cleanup.sh` crashes (`F[2]: unbound variable`, its line 682)
   when a trap-named function contains a blank or comment-only line — empty TRAPBODY
   records lose their third tab field. This harness's `cleanup()` deliberately contains
   no blank/comment lines to keep the gate green; a one-line `${F[2]:-}` hardening in
   the checker would remove the trap for future authors.

---

## Appendix B — Recorded runs

> Format per the verification spec §7: run id, build commit, destination version,
> per-cell verdicts, gap list. **A `stock`-profile run with GAP/SKIP cells and exit 0
> is diagnostic evidence of measured absences — it is NOT a release green**
> (review-thread rule). Enablement gates are §7.3 step 5 + §9.

### Run 20261214T015546Z (harness task t_fcfcb0a3; full battery, `--phase all`, profile stock)

Recorded verbatim from `specs/CRIER-HERMES-REMOTE-HTTP-VERIFICATION.md` §7 at
`c5141e88` (the count correction commit):

- Crier: built from the repo at `7e9b9fd0f7a2bb4d2074146247540f149d808ed7`; own home,
  bearer auth ON, per-home sqlite registry/sessions.
- Destination: **stock Hermes 1.0.2 (1.0.2+10) @
  `4e6f471621fc4bfdabb18c76144c3c1828b8d857`**, fresh home under `$TMPDIR`, `env -i`
  scrubbed launch, gated non-loopback bind `192.168.123.147:28810`
  (`auth_required:true` — real network transport), machine credential via
  `HERMES_DASHBOARD_SESSION_TOKEN` bearer, board discovered over HTTP: `default`.
  38 kanban-plugin paths mounted.
- Verdicts: **PASS 27 · GAP 7 · SKIP 1 · FAIL 0 — exit 0** (35 cells). PASS 27 is the
  reconciled count (9 crier + 18 destination); the harness task's original summary
  said 28 and was corrected by `c5141e88`.
  - Crier C0a–C3: 9 PASS (bearer deny/accept, register/readback, deliver/retrieve with
    base64 payload decode, durable restart with `queue_depth=2` retained).
  - Destination PASS: D0a/D0b, D-board, D0c, D1a–D1d, D2a/D2b, D3b/D3c, D5a, D7b, D8a,
    D9 (SIGKILL ambiguity → reconcile census found exactly 1 live card,
    COMMITTED-SURVIVED), D10, D11 (stopped destination probes 000 — guard liveness).
  - GAP (confirmed stock gaps, negative controls): D2c (`created_by=dashboard` — no
    caller identity), D3e (`scheduled` bare verb, no `not_before`), D4 (unknown create
    fields silently dropped), D5b (same key + different intent silently accepted — no
    409 INTENT_CONFLICT), D6 (5 concurrent same-key POSTs → 5 distinct live cards),
    D7a (archive hides the key from dedup — new id after archive), D8b (one machine
    token reads every tenant — no per-tenant authorization).
  - SKIP: E0 (adapter ingress route absent at base `7e9b9fd0`; remote-HTTP client v2
    unimplemented — E1–E6 gated on that route).
- Limitations: same-host separate processes on a non-loopback interface (not
  two-machine); stock destination only; the ambiguity cell is windowed/racy by design.

### Run t_1430d0ee (this revision; full battery re-execution + gap-closing probes)

**Run 2a — harness re-execution, `--phase all`, profile stock (2026-12-14T02:05:45Z):**

- Crier: built from this branch at `b361cc62fa02bc33aa686a251099dd319ba3972a`
  (base `7e9b9fd0f7a2` + the harness/verification cherry-picks; Go tree byte-identical
  to the base — documentation/script deltas only, verified by empty `git diff --stat`
  over `*.go` between the bases).
- Destination: stock Hermes 1.0.2+10 @ `4e6f471621fc4bfdabb18c76144c3c1828b8d857`
  (`hermes --version` re-verified this run), fresh home under `$TMPDIR` outside
  `~/.hermes`, `env -i` scrubbed launch, gated non-loopback bind `192.168.123.147:28810`
  (sign-in gate ON), machine bearer credential generated per run, board discovered
  over HTTP: `default`, 38 kanban-plugin paths mounted (openapi census).
- Verdicts: **PASS 27 · GAP 7 · SKIP 1 · FAIL 0 — exit 0** (35 cells) — same totals as
  run 1, independently re-measured on this branch. Per-cell: C0a–C3 9 PASS (including
  C3 durable restart, `queue_depth=2` retained); destination PASS D0a/D0b, D-board,
  D0c (unknown board 404), D1a–D1d, D2a/D2b (exact readback; `completion_contract`
  forced server-default `local-only`), D3b/D3c (`running` refused 400), D5a (replay
  returns original, replayed intent ignored), D7b (hard delete), D8a (tenant filter),
  D9 (SIGKILL ambiguity → reconcile census found exactly 1 live card,
  COMMITTED-SURVIVED), D10 (clean-restart readback identical), D11 (stopped
  destination probes 000 — guard liveness). GAP 7, identical set to run 1 (negative
  controls): D2c (`created_by=dashboard`), D3e (`scheduled` bare verb), D4 (unknown
  fields silently dropped), D5b (no INTENT_CONFLICT), D6 (concurrent duplicates), D7a
  (archive hides key from dedup), D8b (no per-tenant authorization). SKIP 1: E0
  (adapter ingress route absent at base `b361cc62`; E1–E6 gated on the implementing
  task).
- Honest run-to-run variation (expected per Appendix A.5 limitation 2 and the race
  window): D6's census produced **4** distinct live cards from 5 racing clients
  (run 1: 5; sibling t_6fce1cda: 10) — a GAP either way; D9 again landed
  COMMITTED-SURVIVED. Variation between runs of the same battery is the point of the
  windowed cells, not noise to be averaged away.
- Evidence: the per-cell transcript captured from the run's stdout is kept as
  `harness-t1430d0ee.log` (task attachment); the harness's own `evidence.log` was
  pruned with its work dir because this re-execution ran without `--keep` — the
  stdout CELL transcript is the kept evidence for run 2a, and run 1's full REQ-level
  transcript remains attached to task `t_fcfcb0a3`. Future runs SHOULD pass `--keep`.

**Run 2b — gap-closing probes, isolated stock gateway (2026-12-14T02:09:35Z):**

Same isolation recipe as the harness (fresh home outside `~/.hermes`, `env -i` scrub,
gated non-loopback bind `192.168.123.147:28910`, per-run bearer credential,
`assert_port_owned` port-ownership proof, secrets deleted at exit). Two probe cells
closing audit open questions 5 and 10 (§F4.4, §9.6, §9.7):

- **P1 PASS** — create with explicit `workspace_kind:"scratch"` +
  `workspace_path:""`: accepted (task `t_18ede5f7`); readback `workspace_kind:"scratch"`,
  `workspace_path:""`, `project_id:null`, `completion_contract:"local-only"` — the
  explicit scratch pin is expressible over HTTP and no project inheritance attached.
- **P2 MEASURED GAP** — create with `assignee:"harness-no-such-profile-xyz"`:
  **200 accepted (task `t_a047022e`), stored verbatim, status `ready`** — no
  destination-side installed-profile validation at create; `PROFILE_UNAVAILABLE` is
  not answerable over stock HTTP. Recorded as a named stock absence (negative
  control), never a pass.
- Evidence: `probe-t1430d0ee-evidence.log` (task attachment).

**Net for this revision:** run 2a re-confirms every verdict class of run 1 on the same
pins; run 2b upgrades two `[A]` items to measurements (one satisfied — the workspace
scratch pin is expressible and verified; one confirmed absent — destination-side
profile validation). **Neither run is a release green**: E0–E6 remain gated on the
implementing task, the two-machine transport path (C10) was not executed, and §9's
remaining gaps (TLS, scoped authorization, revocation ordering, rotation) are
untouched by construction.

<!-- Spec suite: CRIER-HERMES-REMOTE-HTTP family. Normative contract: this file.
     Acceptance battery: CRIER-HERMES-REMOTE-HTTP-VERIFICATION.md (authoritative for
     the harness). Selection design: CRIER-HERMES-SELECTION-V1.md (proposed). -->
