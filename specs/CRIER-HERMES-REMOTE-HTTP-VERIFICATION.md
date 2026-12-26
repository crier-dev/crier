# Separate-home / separate-process remote HTTP verification harness

**Status:** DESIGN + RUNNABLE HARNESS (destination and crier phases executable
today against stock components; E2E adapter cells capability-gated).
**Ticket:** kanban `crier` task `t_fcfcb0a3`; evidence contract:
`specs/CRIER-HERMES-REMOTE-HTTP-V2.md` (branch `wt/t_0c0ce616`,
commit `b677db95`), section "Required real-network evidence before approval".
**Harness:** `scripts/remote-http-harness.sh` (single file; sources
`scripts/lib/port-guard.sh`; no Go code changes).

## 1. Purpose

Produce the reproducible, evidence-backed network battery the v2 contract
requires BEFORE any production enablement: Crier and Hermes run as **two
isolated OS processes with separate homes**, communicate **only over network
HTTP**, and every cell verdict is established **exclusively through
authorized HTTP reads** — no SQLite reads on either side, no shared files, no
Hermes CLI substitution, no live deployment. Cells are written so the same
battery runs unchanged against (a) today's stock destination, recording named
gaps, and (b) a future destination implementing `crier-kanban-http/2`,
where every stock-shaped answer to a required guarantee is a FAIL.

Non-goals: TLS termination (the contract requires validated TLS in production;
this harness measures the API layer over the test transport and records TLS as
an explicit gap), worker/dispatcher scheduling behavior (mutation routes that
spawn processes are never invoked), and any change to live services.

## 2. Isolation model (measured, not assumed)

Prior art: `t_6fce1cda` (isolated stock-gateway HTTP investigation). The
harness enforces every trap that investigation measured:

1. **Fresh homes per run.** `mktemp -d` creates `crier-home/` and
   `hermes-home/` under `$TMPDIR`. The Hermes home is asserted to be OUTSIDE
   `~/.hermes` (Hermes refuses a second gateway whose home is under `~/.hermes`
   — runtime-ownership reserve). Abort, never warn, on violation.
2. **Scrubbed environments.** Both processes launch under `env -i` with an
   explicit allowlist (`HOME PATH TERM LANG` + service vars). Worker shells
   leak `HERMES_KANBAN_DB`/`HERMES_KANBAN_BOARD`/`HERMES_KANBAN_TASK` and
   `HERMES_DELEGATED_CHILD_CONTEXT`; inherited verbatim they make the gateway
   read the live board and refuse every mutation (measured fail-closed fence).
3. **Scratch ports + ownership proof.** Ports are chosen by
   `select_scratch_port` (bounded rotation, every skip attributed); after each
   service answers its health endpoint, `assert_port_owned` proves the pid
   holding the port is the pid the harness started (CR-GAP-069 / QA-CRIER-9).
4. **Process lifecycle.** One EXIT trap kills both pids (TERM → bounded wait →
   KILL), re-asserts both ports are freed, deletes the secrets file, and
   removes the work dir (`--keep` preserves homes; secrets are always deleted).
5. **Secrets hygiene.** Machine tokens are generated per run
   (`openssl rand -hex 24`), written only to `$WORK/secrets.env` (0600 dir,
   deleted at exit), never echoed; every evidence line passes through a token
   mask. Credentials live only for the run.

Crier's durable state lives in per-home sqlite files
(`CR_REGISTRY_BACKEND=sqlite CR_REGISTRY_SQLITE_PATH`,
`CR_SESSION_BACKEND=sqlite CR_SESSION_SQLITE_PATH`) — this is **test-harness
storage inside the Crier home**, never a transport and never shared with the
destination; verdicts never read it.

## 3. Harness surface

```
scripts/remote-http-harness.sh [--phase all|crier|destination|e2e]
                               [--profile stock|v2]
                               [--bind HOST] [--allow-loopback]
                               [--hermes-url URL --hermes-token TOKEN]
                               [--keep] [-h]
```

- Default mode boots both processes locally. The gateway binds the first
  global IPv4 address (non-loopback → sign-in gate ON, real network
  transport); `--bind HOST` overrides; loopback requires `--allow-loopback`
  and marks gate-dependent observations.
- `--hermes-url/--hermes-token` is the **two-machine acceptance path**: the
  harness drives an already-running gateway on another host (operator-provided
  isolated instance, never a live deployment); process-control cells SKIP.
- `--profile stock` (default): cells record stock-shaped answers to required
  guarantees as `GAP` (named, confirmed absent guarantee — a negative control,
  never a PASS). `--profile v2`: the same observations are FAIL. A PASS in
  either profile means the cell's expectation held.
- Exit codes: `0` no FAIL/ERROR; `1` at least one FAIL/ERROR; `2` misuse or
  missing hard dependency (named).

Prerequisites: bash 4+, curl, jq, openssl, ss (iproute2), go (builds crier
from the worktree), `hermes` CLI on PATH for the destination phase (stock
install; the harness forks no Hermes source). No PostgreSQL, no Docker.

## 4. Cell registry

Mapping: v2-contract requirement → cell id → expectation on stock (`stock`)
and on a compliant destination (`v2`). All destination verdicts are HTTP-only.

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

## 5. Unsupported / prerequisite register (fail-closed)

Recorded as named gaps, never smoothed over:

1. `SCHEDULE_UNSUPPORTED` — stock has no `not_before`; `scheduled` is a bare
   status verb; `status=running` is claim-path-only. Timed scheduling is
   unsupported (D3e).
2. No atomic intent-bound create — concurrent same-key duplicates observed
   (D6); no intent conflict (D5b); unknown fields silently dropped (D4).
3. No retained key lookup — dedup excludes archived rows; DELETE hard-deletes
   (D7); no receipt/tombstone API to resolve an ambiguous key (D9).
4. No per-board/per-tenant authorization — one listener-wide machine token
   reaches every board and tenant (D8b); no board-create route over HTTP.
5. No caller identity on HTTP creates (`created_by=dashboard`) and
   `completion_contract` not settable (D2c/D4).
6. No optimistic concurrency (no revision/ETag on PATCH — last-write-wins).
7. TLS, credential rotation, revocation ordering: not measurable by this
   harness in stock mode; production remains gated on the v2 transport
   requirements (validated TLS, scoped credentials, destination-transaction
   revocation checks).
8. E2E adapter leg requires the HTTP client (`crier-kanban-http/2` or the v1
   route behind `CR_KANBAN_BRIDGE_ENABLED` on a later base) — SKIP until it
   exists; cells are defined and capability-gated (E0–E6).

## 6. Exact commands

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

Evidence lands in `$TMPDIR/crier-remote-http.XXXXXX/evidence.log` (one `REQ`
line per probe with masked credentials, one `CELL <id> <verdict>` line per
cell, census counts, cleanup-leak warnings if any) and the cell table on
stdout. `--keep` preserves the whole work dir for inspection.

## 7. Recorded run

Appended below after execution. Format: run id, build commit, destination
version, per-cell verdicts, gap list.

<!-- RECORDING-RUN -->

### Run 20261214T015546Z (full battery, `--phase all`, profile stock)

- Crier: built from this repo at `7e9b9fd0f7a2bb4d2074146247540f149d808ed7`;
  own home, bearer auth ON, per-home sqlite registry/sessions.
- Destination: **stock Hermes 1.0.2 (1.0.2+10) @ `4e6f471621fc4bfdabb18c76144c3c1828b8d857`**,
  fresh home under `$TMPDIR`, `env -i` scrubbed launch, gated non-loopback
  bind `192.168.123.147:28810` (`auth_required:true` — real network
  transport), machine credential via `HERMES_DASHBOARD_SESSION_TOKEN` bearer,
  board discovered over HTTP: `default`. 38 kanban-plugin paths mounted.
- Verdicts: **PASS 27 · GAP 7 · SKIP 1 · FAIL 0 — exit 0** (35 cells).
  - Crier C0a–C3: 9 PASS (bearer deny/accept, register/readback,
    deliver/retrieve with base64 payload decode, durable restart with
    `queue_depth=2` retained).
  - Destination PASS: D0a/D0b (health + authed openapi census), D-board
    (discovery), D0c (unknown board 404), D1a–D1d (no/wrong credential
    refused; machine bearer + alternate header accepted), D2a/D2b (create +
    exact field readback), D3b/D3c (assignee persists; `running` refused 400),
    D5a (replay returns original), D7b (hard delete), D8a (tenant filter
    works), D9 (SIGKILL ambiguity → reconcile census found exactly 1 live
    card, COMMITTED-SURVIVED), D10 (clean-restart readback identical), D11
    (stopped destination probes 000 — guard liveness).
  - GAP (confirmed stock gaps, negative controls): D2c (`created_by=dashboard`
    — no caller identity), D3e (`scheduled` bare verb, no `not_before`),
    D4 (unknown create fields silently dropped — completion contract,
    not-before and intent digest unsettable), D5b (same key + different intent
    silently accepted — no 409 INTENT_CONFLICT), D6 (5 concurrent same-key
    POSTs → 5 distinct live cards — no atomic uniqueness), D7a (archive
    hides the key from dedup — new id after archive), D8b (one machine token
    reads every tenant — no per-tenant authorization).
  - SKIP: E0 (adapter ingress route absent at base `7e9b9fd0`; remote-HTTP
    client v2 unimplemented — E1–E6 gated on that route).
- Evidence: full `REQ`/`CELL` transcript preserved in the task attachments
  (`harness-final-run.log`, `harness-evidence.log`); per-run work dirs
  auto-prune with the session scratch dir.
- These observations are on stock `1.0.2+10` and do not certify any other
  build; the feature remains disabled per the v2 contract's gates.

## 8. Limitations

1. **Same-host network transport.** The default run binds a non-loopback
   interface of one host (sign-in gate ON, real socket path) — the same shape
   `t_6fce1cda` measured. True two-machine transport is exercised via
   `--hermes-url` and is the operator-run acceptance configuration; the
   harness supports it but this task did not execute it.
2. **Ambiguity cell is windowed, not deterministic.** D9 SIGKILLs the gateway
   on a timer (0.4 s) after dispatching the POST; which side of the
   destination transaction the kill lands on is genuinely racy. The cell
   therefore asserts the RECONCILIATION observation is self-consistent and
   HTTP-only, and records the outcome class; it does not (and must not)
   pretend to force a specific outcome. Both windows (post-commit and
   pre-commit) are valuable; run-to-run variation is expected and is the point.
3. **Stock-only execution.** Cells marked GAP ran against stock Hermes
   1.0.2+10; a GAP confirms an absent guarantee on that version and does not
   predict any other build. The v2 profile exists so the same battery becomes
   the acceptance gate when a compliant destination exists.
4. **sqlite in the Crier home is test storage.** Production Crier durability
   requirements (PostgreSQL per ci-003b) are unchanged; the harness measures
   flows, not the production storage backend.
5. **Gateway boot environment.** The isolated gateway installs its default
   plugins on first boot like any fresh home; the harness does not disable
   that (stock behavior) and the boot poll tolerates it (90 s budget, then
   fail-closed with the log tail).
6. **Gate tooling note for gate owners (not this spec's scope):**
   `scripts/check-demo-cleanup.sh` crashes (`F[2]: unbound variable`, its line
   682) when a trap-named function contains a blank or comment-only line —
   empty TRAPBODY records lose their third tab field. This harness's
   `cleanup()` deliberately contains no blank/comment lines to keep the gate
   green; a one-line `${F[2]:-}` hardening in the checker would remove the
   trap for future authors.
