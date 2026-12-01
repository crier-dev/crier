# Crier — real-use report: the core HTTP path (inbox + registry + docs), delivery 10

Tick `crier-dogfood-2026-11-30-22-01-19`, delivery 10.
Measured tree: `596c82b7bb7ff5057587e6e3d7bfccab15ae48c0` (= `origin/main` at run time, clean checkout).
Run date: 2026-11-30 (host-local UTC-05:00).

## Why this arm exists

Deliveries 1–9 of this tick drove the **outbound A2A client** (`crier a2a-client`,
INT-A2A-007), the fresh-machine install battery, and records-only reconciliations.
None of them walked the product's *own* core surface: the thing a new user meets
first, `TESTERS.md` §1–§2 — boot the binary, `crier keygen` two agents, deliver a
message inbox-to-inbox, read it back signed, ack it, and check the API contract at
`/docs` and `/openapi.json`. That is the surface this arm walks, on a fresh build
of the current tip, in a scratch tree outside the repo.

## Promise under test

> A user can start one Go binary, register two agents with `crier keygen`, move a
> message from one agent's inbox to another's with an ed25519 proof of the sender,
> read and ack it, and read the API contract from `/docs` — on an in-memory demo
> backend, with every documented refusal reproduced.

## What actually happened (all numbers from this run)

| Step | Result |
|---|---|
| `git archive HEAD` → scratch tree | 1857 files, tree `596c82b7` |
| `go build ./cmd/server` (warm Go cache) | rc 0, **5.16 s**, binary **42,179,186 B** |
| `go build ./cmd/crier-mcp` | rc 0 |
| `make build` (documented build, in scratch copy) | rc 0, **43.0 s** (ldflags change the build id → full recompile) |
| boot → `/health` 200 | **116.5 / 162.9 / 186.0 ms** (three boots) |
| `GET /health` | 200 `{"status":"ok"}`, warm p50 **1.202 ms** |
| `GET /version` | 200 `{"version":"dev","commit":"unknown","build_time":"…","modified":false}` (local build; release builds stamp these) |
| `GET /docs` | 200, `text/html`, **14,272 B**, links `/openapi.json` + `/openapi.yaml` |
| `GET /openapi.json` | 200, **73 paths**, title `Crier — Agent Message Bus` |
| `crier keygen -out … -id alice|bob` | rc 0, key files mode **0600**, printed `POST /agents` body carries the derived pubkey |
| `POST /agents` ×2 | 201 both; `GET /agents` lists both |
| deliver (documented body `{"payload":{…}}`) | 201, **cold 3.58 ms**, warm p50 **2.618 ms** (min 1.965 / max 6.013, n=10) |
| retrieve (one call, signed) | 200, 10 messages + lease, **1.865 ms**; payload base64-decodes to the exact object sent |
| ack (signed, `lease_id` + `message_ids`) | 204 |
| unsigned retrieve | **401** `missing agent signature headers (X-Agent-ID, X-Agent-Ts, X-Agent-Sig)` |
| wrong-key retrieve (alice → bob's inbox) | **403** `agent "alice" may only access its own resources (target "bob")` |
| stale `X-Agent-Ts` (−120 s) | **401** `request timestamp outside allowed window (±30s)` |
| deliver to unregistered agent | **404** `agent not found: "nobody"` |
| body > 1 MiB | **413** `REQUEST_BODY_TOO_LARGE` |
| malformed JSON | **400** `invalid json` |
| missing `payload` key | **400** `payload is required` |
| ack without `message_ids` | **400** `message_ids is required (ack without message IDs is a silent no-op)` |
| body `sender` ≠ signed `X-Agent-ID` | **403** `delivery body sender must equal the signed X-Agent-ID` |
| unknown route | **404** `{"error":"not found"}`, `application/json` |
| DELETE /agents/{id} signed, then re-register | 204 then 201 |
| `clients/python/round_trip.py` (§0a copy-me path) | **rc 0**, all steps incl. both negative controls |
| `clients/python/two_agents.py` | **rc 0**, incl. bob acking and alice refused 403 on bob's inbox |
| `make docs-check` (prose claims vs a live server) | **rc 0**, `ok … 21.075s` |
| in-memory restart: deliver, restart, retrieve | **404 `agent not found`** — nothing kept, exactly as the docs say |
| leased-but-unacked message returns | **30.1 s** after the lease, matching the documented 30 s lease |

Nothing here failed that the documentation said would succeed. Every documented
refusal reproduced its documented status and error text.

## Where a real user stumbles (and what is actually by design)

Three things in the transcript above look like defects and are not. Each was
re-derived against source or spec before being discarded — the point of this
section is that the next agent does not re-file them:

1. **Local signed deliveries are audited as `federation inbound delivery` with
   `verdict=FED_TOKEN_ONLY`.** `internal/federation/deliveryauth.go:55` seeds the
   ingress verdict as `FedTokenOnly` whenever a keyed inbox route arrives without a
   federation peer header, and always emits the audit line. This is **specified**:
   `specs/CHAT-FEDERATION.md:15` — "every inbox POST (including unmarked
   local/legacy calls) still gets the verdict header and audit line … keyless
   compatibility requests record `FED_TOKEN_ONLY`". The word "keyless" there means
   *no federation hop proof*, not *no agent proof*. Not a finding.
2. **`inbox deliver accepted … sender=""` for a signed delivery.** The record's
   `sender` comes from the request body field (`deliverRequest.Sender`,
   `internal/registry/handler.go:91`), not from the verified `X-Agent-ID`. An
   omitted sender "makes no claim and stays omitted" — a deliberate decision,
   written down at `internal/registry/handler.go:1369-1372`. A body that claims a
   *different* sender is refused 403 at `handler.go:1373-1376`, so the field is
   never a spoofing vector. `TESTERS.md` shows the opt-in `sender` field on the
   paths that need attribution (dead-letter receipts, pool deliveries) and its §1
   retrieve output is consistent with omission. Documented behaviour, consistently
   documented.
3. **A retried retrieve returns `"messages":[]` while the message exists.** The
   first retrieve leases the whole batch for 30 s (`TESTERS.md:246-247`; usage
   skill pitfall 21). The response still reports `queue_depth` and `leased_count`,
   so the empty list is not silent: `{"messages":[],"lease_id":"","queue_depth":1,
   "leased_count":1}`. Re-proved in this run: immediate retry returned 0 messages,
   and the batch came back at **30.1 s**.

Rig disclosures (mine, not the product's):

- The first arm posted `{"hello":"bob"}`; the documented body is `{"payload":{…}}`.
  The server answered `400 payload is required` — a correct refusal to a malformed
  probe, not a product failure. Arm 2 fixed the body.
- Arm 2 measured five back-to-back retrieves and therefore leased the batch on the
  first call; the following four legitimately returned empty. Arm 3 spends a
  single retrieve.
- Arm 1's teardown check bound port 18767 without `SO_REUSEADDR` and reported
  "port still held" while `ss -tlnp` showed no listener and `ps` no process — 52
  `TIME_WAIT` sockets. Arm 2/3 re-check with `ss -tln` instead.
- Arm 3 guessed `{"lease_id","ids":[…]}` for the ack body; the field is
  `message_ids`, and the 400 said so in one line.

## Performance (Step 2b)

Headline operation: deliver a message to another agent's inbox and read it back.

| Measurement | Value |
|---|---|
| boot → first 200 on `/health` | 116.5 / 162.9 / 186.0 ms |
| deliver, cold (first signed write of the process) | 3.58 ms |
| deliver, warm p50 (n=10) | 2.618 ms (min 1.965, max 6.013) |
| retrieve, warm | 1.865 ms |
| `/health` warm p50 | 1.202 ms |
| lease recovery for an unacked batch | 30.1 s (the documented lease) |

**No PERF row and no profiler.** Every operation a user performs sits in the
single-digit-millisecond range and the only multi-second wait — 30 s for a leased
batch — is the documented lease contract, chosen by design, not a hot path. There
is no user-noticeable slowness to attribute, and the host was under load ~44/16
cores, so a profiler run would have measured the host. Build time (5.16 s warm /
43.0 s `make build`) is compile cost, not user-facing latency.

## Verdict

**SHIPPABLE for this surface.** The core documented workflow — build, boot, keygen,
register, deliver, retrieve, ack, contract browsing — works end to end on the
current tip, with honest error messages, spec-conformant audit vocabulary,
and a prose-claims verifier (`make docs-check`) that passes. Time to first success
on the §0a path (`make build` → boot → `round_trip.py`) is about one build plus a
few seconds. Zero new findings: the three candidate defects above are specified or
deliberate behaviour, and were checked against source and spec rather than filed as
taste.

## Reproduce

```bash
# 1. fresh tree + build (scratch, no repo writes)
git -C ~/crier archive HEAD | tar -x -C "$SCRATCH" --one-top-level=src
cd "$SCRATCH/src" && go build -trimpath -buildvcs=false -o bin/crier ./cmd/server

# 2. boot the demo backend on an ephemeral port (never 8767 — it may be the fleet bus)
CR_GUARD_ENABLED=false ./bin/crier -port 18767 -pidfile "$SCRATCH/crier.pid" &

# 3. the documented no-ceremony path
./bin/crier keygen -out alice.key -id alice
./bin/crier keygen -out bob.key   -id bob
python3 clients/python/round_trip.py --server http://127.0.0.1:18767 --id alice --key alice.key
python3 clients/python/two_agents.py --server http://127.0.0.1:18767 \
  --alice-id alice --alice-key alice.key --bob-id bob --bob-key bob.key

# 4. the project's own prose-claims gate
make docs-check
```

Evidence for every number above:
`.coding-hermes/evidence/crier-dogfood-2026-11-30-22-01-19/core-api/`
(`arm1-surfaces-results.json`, `arm2-inbox-results.json`,
`arm3-roundtrip-results.json`, `arm4-attribution-results.json`, `make-build.log`,
`make-docs-check.log`, and the four probe scripts that produced them).
