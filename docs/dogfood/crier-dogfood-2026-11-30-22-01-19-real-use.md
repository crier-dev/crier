# Crier dogfood 2026-11-30 — outbound A2A client against a foreign peer

Measured product tree: `0f33ee29a0d1e19d7735fb0b5918a9a97c7ce50b` (clean checkout at measurement).

Promise under test: a crier agent can act as an A2A client against another agent —
discover the peer's AgentCard, send a message, get and cancel the task, and leave a
record carrying the peer task id and the card digest — without its own relay's A2A
server being switched on.

Real-use result: **PROMISING-BUT-ROUGH**. Against a crier peer the shipped
`crier a2a-client` surface did the whole documented job (12/12 checks). Against an
independent, non-crier A2A JSON-RPC peer the basic paths worked and every
documented failure code was reproduced, but four protocol-shape cases were
unsatisfiable and the `-record` artifact has two defects, one of which turns a
send the peer already accepted into an exit-2 usage failure with empty stdout.

## What worked, measured

Built from the measured tree with
`go build -trimpath -buildvcs=false -o crier ./cmd/server`: 26.41 s wall at host
load ~20, 42,179,186 bytes.

Against a scratch crier server (auth on, agent signatures required, `agent-b`
opted into A2A, `CR_A2A_ENABLED=true`):

- `crier a2a-client card -url … -agent-id agent-b -credential-file …` exited 0 and
  wrote a record in 50.5 ms.
- `send -text … -message-id <fixed>` exited 0 in 51.3 ms cold, returned task
  `e379919d56112568f62be69c`; a second send with the same `-message-id` returned the
  SAME task and `"replayed": true` in 58.4 ms; a new id returned a different task
  (`6b2c885b9f743a5509ba10d0`) in 62.7 ms warm.
- `get` and `cancel` both accepted the task ids and reported the expected states;
  a `get` after cancel was refused as documented.
- No credential and a wrong credential both exited 5 without the peer receiving a
  send. New record files were mode 0600.
- Every successful operation fits in 50–63 ms; the scratch server answered `/health`
  104 ms after start.

Against an independent non-crier peer (`a2a_foreign_peer.py`, a stdlib
`ThreadingHTTPServer` serving `/.well-known/agent-card.json` and `/a2a` JSON-RPC;
not a crier build):

- A plain card and `SendMessage` answered with a direct Message exited 0 and
  reported `ANSWERED_INLINE` with no task.
- A card naming an alternative bearer scheme, and a card naming an `apiKey` scheme,
  both authenticated and created tasks (exit 0) once the credential was supplied
  after discovery.
- The documented failure contract held: card 404 → 3, malformed card → 6, card 401
  → 5, card 500 → 9, JSON-RPC peer error → 8, mismatched JSON-RPC id → 4.
- `CREDENTIAL_REQUIRED` sent nothing: the peer counted exactly the three discovery
  requests and no `/a2a` POST.

Time to first success: 26.41 s build + 104 ms server boot + 50.5 ms card on this
loaded host; once built, every headline verb is a few dozen milliseconds.

## What broke (board rows filed, not fixed)

1. **DF-CRIER-520 (P1, bug)** — a send the peer already accepted is reported as a
   usage failure when `-record` cannot be written. Exact run: `send` to a reachable
   peer with `-record /proc/1/crier-dogfood-record.json` created peer task
   `d777041a9609567e623e0b55`, then exited **2** with **empty stdout** and stderr
   `cannot write record …: no such file or directory`. Only a retry with the same
   `-messageId` recovered the task id (`"replayed": true`). A script that treats a
   non-zero exit as "not sent" will duplicate work or lose the handle.
2. **DF-CRIER-521 (P2, bug)** — a protected discovery route cannot be read unless
   the peer names its bearer scheme exactly `bearerAuth`. Cards naming
   `peerBearer` (a bearer scheme) and `peerKey` (an apiKey scheme) both made
   `card` exit **5** with `UNAUTHENTICATED … the card route is authenticated`, even
   with a correct credential available. Discovery is the one request that must
   work before the card's own scheme names are known.
3. **DF-CRIER-522 (P2, bug)** — an empty `securityRequirements` entry is refused
   rather than treated as "no authentication required", and the message is blank:
   exit **7**, `CREDENTIAL_REQUIRED: the agent card requires  and this client holds
   no credential for it`. Crier's client spec §5.7.2 treats requirements as an
   OR-of-ANDs and makes an empty requirement satisfiable trivially; a blank scheme
   name gives the user nothing to fix.
4. **DF-CRIER-523 (P2, feat)** — a requirement naming two schemes together (AND) is
   unsatisfiable from the CLI because only one credential can be supplied; exact
   run exit **7**, `CREDENTIAL_REQUIRED: … requires peerBearer+peerKey`. Only one
   credential flag pair exists, so a card using AND can never be addressed.
5. **DF-CRIER-524 (P3, bug)** — the record file is documented as mode 0600 but a
   pre-existing 0644 record is left at 0644. Measured `{"before":"0o644",
   "after":"0o644","exit_code":0,"umask":"0o2"}`; a fresh record is correctly 0600.
   The client opens the existing file without applying the documented mode.

## Useful? Usable? Trustworthy?

- **Useful: yes.** The client does real work with a real peer, carries idempotency
  through `-message-id`, distinguishes failure classes by exit code, and records
  the exact card digest it addressed.
- **Usable: mostly.** Happy paths are one command each and the help is honest about
  required flags. The damage is concentrated in failure handling and in cards that
  do not look like crier's own.
- **Trustworthy: not yet for a stranger's peer.** Three protocol-shape cases fail
  closed with misleading codes, and the record-write failure can hide a successful
  send. For a first-party crier peer with a `bearerAuth` card and a writable record
  path, the run was clean.

## Performance

No user-noticeable performance finding, so no PERF row was filed. Every measured
verb is 50–147 ms; foreign-peer steps were 91.5–146.8 ms (they include a cold card
fetch and one HTTP round trip) and the edge cases 55–60 ms. Build time (26.41 s) is
the dominant cost of getting started, not an operation a user repeats. The numbers
are host-contended observations at load ~20, not quiet-host capacity claims; no
profile was justified.

## Fresh-machine install leg

Proven on a throwaway bunker, not inferred from the local build:

- Agent `0e984e6d` on `bunker-mvp`, target bound to `repo-identity=crier
  (source=origin-remote)`, head `0f33ee29…`.
- The battery ran to `CELLS-DONE` and was collected into
  `qa-20261130T223433Z`; 28 evidence rows, SHA-256
  `e1f5645ac53f50f745119e41c0f1101cec64bc8d01b5cce4982118753eaf13d6`.
- Statuses: 20 OK, 2 SKIPPED, 3 UNVERIFIED, 2 INFO, 1 WARN (the WARN was
  `evidence-outside-repo`, cleared by the committed copy in
  `.coding-hermes/evidence/crier-dogfood-2026-11-30-22-01-19/`).
- OK included fresh install, lint, native tests, Docker build, compose config,
  upgrade v0.6.0 → HEAD, and the native HTTP UI probe.
- UNVERIFIED: `ci-pass`/`ci-act` (act died in `Set up Go 1.26.11` because the
  simulated hosted toolcache is absent) and `chaos-resource` (a 3 GiB `ulimit -v`
  cap killed three `cmd/server` tests). SKIPPED: `docker-deploy` and
  `chaos-shutdown`, by the harness's live-host safety gate.
- The first attempt on `bunker-las-03` (agent `5b604c5f`) never produced a ledger;
  it was destroyed and the run repeated on `bunker-mvp`. That failed attempt is
  provenance, not a pass.

## What a new user needs to know

Use `crier a2a-client card` first and read the card's `securitySchemes` before
sending; keep `-message-id` stable across retries; treat a non-zero exit from
`send` as "unknown", not "not sent", until DF-CRIER-520 is fixed; avoid `-record`
on a path that may be unwritable; and do not expect a peer whose discovery route
is protected, or whose card uses an empty requirement or an AND of two schemes, to
be reachable until 521–523 land. The happy path against another crier agent is
fast and complete.

## Left in the repository

- Board rows `DF-CRIER-520` … `DF-CRIER-524`, committed as
  `77030628434c31fa386f5c70ee7539b28596c948` (5 pending rows, 5 `task_created`
  events, `boardctl validate` OK at the 137-warning baseline).
- This report and `docs/dogfood/diagnostics-2026-11-30-a2a-client.md`.
- Committed evidence: `.coding-hermes/evidence/crier-dogfood-2026-11-30-22-01-19/`
  (28-row install ledger + manifest + per-cell text logs, the three probe scripts,
  their raw result JSON, peer logs and record artifacts).
- Updated `skills/crier-usage/SKILL.md` with the outbound-client section and the
  four new pitfalls.
- The dogfood-log entry for this tick.
