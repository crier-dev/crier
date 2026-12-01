# Diagnostics — how the core inbox path is built, and how to probe it without fooling yourself

Companion to `crier-dogfood-2026-11-30-22-01-19-d10-core-api.md` and
`diagnostics-2026-11-30-a2a-client.md`. This is not a log dump: it explains the
mechanism behind each observation so the next agent does not have to re-derive it
from source.

## 1. Request path for `POST /agents/{id}/inbox`

```
DeliveryAuth (internal/federation/deliveryauth.go:44)
  └─ keyedInboxRoute? no  → run the rest unchanged
     yes → read associate peer header; verdict = FedTokenOnly unless a peer
           header verifies (FedAllowed / FedBadSignature / FedPeerRevoked /
           FedNoLink when require-peer is effective)
        → buffer the response in inboundReceipt
        → defer: ALWAYS emit `federation inbound delivery` audit line
        → v != FedAllowed && v != FedTokenOnly ? RefuseDelivery : pass on
  └─ agent-signature gate (internal/registry/agentsig.go)
        verifies X-Agent-ID / X-Agent-Ts / X-Agent-Sig over
        "<METHOD>\n<PATH>\n<ts>" (+ "\nsha256:<hex>" when X-Agent-Body-SHA256 is sent)
        unsigned → 401; id ≠ path target → 403 (agentsig.go:212)
  └─ handler (internal/registry/handler.go ~1360)
        body may not claim a sender other than the signed X-Agent-ID → 403 (1373)
        payload required → 400 (1390, DF-CRIER-112)
        store → 201 {id, transport, expires_at}
```

Consequences worth knowing before probing:

- **The audit line is federation vocabulary on every inbox POST.** A local signed
  delivery logs `msg="federation inbound delivery" peer="" verdict=FED_TOKEN_ONLY`.
  That is specified (`specs/CHAT-FEDERATION.md:15`), where "keyless" means *no
  federation hop proof*. Do not file it as auth bypass; the agent-signature gate is
  a separate layer and still refuses unsigned senders with 401.
- **`sender` is body metadata, not the verified identity.** `deliverRequest.Sender`
  (`handler.go:91`) is stored and logged as-is; the security check is only that it
  does not contradict `X-Agent-ID` (`handler.go:1373`). Omission stays omission by
  decision (`handler.go:1369-1372`). A recipient that needs attribution must either
  opt in to `sender` or read it from the payload.
- **Delivery to an unregistered agent is 404 at the handler, after the signature
  gate.** A probe that sends a malformed body to a missing agent gets the *body*
  error first — arm 1 learned this the hard way (`400 payload is required`, not
  404). Validate the body shape before concluding anything about the target.

## 2. Lease semantics — why a second retrieve looks empty

`GET /agents/{id}/inbox` leases the whole batch it returns (`lease_seconds`
default 30). A retry inside that window returns
`{"messages":[],"lease_id":"","queue_depth":N,"leased_count":N}` — empty list, but
the counters say the message still exists and is leased. Ack with
`{"lease_id":…,"message_ids":[…]}` (204); never ack with `lease_id` alone, which is
a 400 by design ("ack without message IDs is a silent no-op"). An unacked batch
returns after the lease: measured **30.1 s** in this run.

**Probing rule:** measure retrieve latency ONCE per message, or deliver one message
per measurement. A timing loop over `GET /agents/{id}/inbox` measures the lease, not
the read.

## 3. Backends and what survives a restart

Unset `CR_DATABASE_URL` → in-memory (demo) registry + inbox; the server says so
loudly at boot:

```
level=WARN msg="registry backend is the in-memory store — DEMO-ONLY and non-durable …
  Set CR_REGISTRY_BACKEND=sqlite with CR_REGISTRY_SQLITE_PATH, or CR_DATABASE_URL …"
type=memory durable=false
```

Restart on that backend loses agents and undelivered messages: a retrieve after
restart answered `404 agent not found`. Durable paths: `CR_REGISTRY_BACKEND=sqlite`
+ `CR_REGISTRY_SQLITE_PATH`, or `CR_DATABASE_URL` (Postgres). Probe the backend
question on whichever one the claim is about — the API surface is identical.

The boot log also states the posture in plain words (mesh auth off = anyone who can
reach the port may speak as any registered agent; guard on/off; federation
require-peer configured vs effective). Read it before concluding a security
finding: several "surprising" behaviours are announced there.

## 4. Port discipline on a shared host

Port 8767 is the documented default and on this host it is **already held by the
fleet's own crier** (`ss -tlnp | grep :8767` → pid 1292866). Never bind it for a
probe. Use a high ephemeral port and pass `-pidfile` so a stop is unambiguous.

Teardown: kill the process **group** you created (`start_new_session=True` +
`os.killpg`), then prove quiet with `ss -tln` — not with a bind. A bind without
`SO_REUSEADDR` fails on `TIME_WAIT` sockets left by your own probes and reads as
"the server is still up" when no process exists.

## 5. Reading the build identity

`go build` without ldflags reports `{"version":"dev","commit":"unknown"}` from
`/version` and `crier dev` from `-version`. `make build` injects
`internal/buildinfo` values from the Makefile (still `dev`/`unknown` for a local
tree, with a real `build_time`). Treat "dev/unknown" as "this is a source build",
not as a broken version endpoint; a release binary stamps version and commit.

## 6. The project's own gate is the cheapest acceptance arm

`make docs-check` executes the prose claims in `docs/claims.yaml` against a live
in-process server; `make build` + `make docs-check` together took 43.0 s + 38.8 s
and returned rc 0 at `596c82b7`. When you need an honest "are the docs still true"
answer without designing a probe, run those two first — they fail closed on prose
drift, and they are far more sensitive to a doc edit than a hand-run happy path.

## 7. Reproducing this arm

Scripts are committed next to the evidence:
`.coding-hermes/evidence/crier-dogfood-2026-11-30-22-01-19/core-api/`
— `build.sh` (archive + build), `make-arms.sh` (make build + docs-check),
`probe-surfaces.py` (surfaces, keygen, clients, restart), `probe-inbox.py`
(inbox lifecycle + negative controls), `probe-roundtrip.py` (single-retrieve
round trip, ack, lease recovery), `probe-attribution.py` (sender-claim matrix).
Run them against a scratch tree only; they write nothing into the repo and never
touch port 8767.
