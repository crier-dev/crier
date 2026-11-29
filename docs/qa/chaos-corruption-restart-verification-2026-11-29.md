# QA-CRIER-071 — chaos-corruption restart verification on real referenced append-log surfaces

Branch: `wt/QA-CRIER-071`. Base: `8e8ce9ae` (origin/main). Date: 2026-11-29.

## Why this row exists

The clean QA battery cell `chaos-corruption` (tick `crier-qa-2026-11-29-19-44-00`, run
`qa-20261129T203453Z`) selected `./docs/dogfood/crier-dogfood-2026-11-12-qa-evidence.jsonl` — a
tracked text file **not referenced by any source file** — then its torn-line and malformed-line
controls both exited rc=1 WITHOUT mentioning corruption, because the process the battery started
was `crier-front`, which refused to boot:

```
2026/11/29 20:31:02 crier-front: CR_AUTH_TOKEN is empty: an auth-enabled relay needs the shared bearer token, and the front will not start without it
```

The battery classified this INFO with restart behavior UNVERIFIED. This row closes the remaining
PRODUCT behavior gap: corrupt the REAL append-log surfaces the product reads, restart the product
against them, and record what actually happens. Per the row: a `CR_AUTH_TOKEN` startup refusal is
not corruption evidence.

## Surfaces used (both referenced by product source)

| Surface | Source | File layout | Read path |
|---|---|---|---|
| Per-session append log | `internal/session/jsonl_store.go` (`JSONLStore`) | `<CR_SESSION_LOG_ROOT>/<session_id>.jsonl` | `Records` → `bufio.Scanner` → `ParseRecord` per non-empty line; `internal/session/http.go` `loadScoped` on `GET /sessions/{id}/messages` |
| Named-group roster log | `internal/session/groups.go` (`JSONLGroupStore`) | `<CR_GROUP_ROOT>/groups.jsonl` | `readAll` → `bufio.Scanner` + `json.Unmarshal`; `HandleListGroups` on `GET /groups` |

The dogfood evidence jsonl was NOT used.

## Configuration used (valid startup, documented no-auth mode)

Binary: `go build -o <scratch>/bin/crier-server ./cmd/server` (the relay itself; `crier-front` is
only an authenticating reverse proxy and touches no append log). State roots pointed at a private
scratch dir (`$S=/home/kara/.hermes/cache/scratch/qa-crier-071`), never the canonical checkout's
live state dirs:

```sh
CRIER_PORT=18771
CR_REQUIRE_AGENT_SIG=false
CR_SESSION_LOG_ROOT="$S/state/sessions"
CR_GROUP_ROOT="$S/state/groups"
# CR_AUTH_TOKEN left UNSET = the documented auth-disabled mode
#   ("CR_AUTH_TOKEN  bearer token required on all requests (empty = auth disabled)")
```

Startup succeeded — explicit product log lines (boot 1, healthy):

```text
level=INFO msg="session api enabled" backend=jsonl detail="GET/POST /sessions, ..."
level=INFO msg="named group api enabled" store_dir=.../state/groups detail="POST/GET /groups, ..."
level=INFO msg="crier starting" port=18771 services=relay+mesh+registry version=dev
```

Healthy seed (before any corruption), all through the real API:

```text
POST /sessions                        → 201 (id qa071-sess)
POST /sessions/qa071-sess/messages    → 201 (message seq 2, retried by the dispatcher → 6 log lines)
POST /groups                          → 201 (qa071team)
GET  /sessions/qa071-sess/messages    → 200
GET  /groups                          → 200
```

The server was then stopped with SIGTERM (clean: `msg="shutdown signal received" signal=terminated`),
the log files were inspected, corruption was appended per case, and the process was RESTARTED
against the corrupted state with the same configuration. Every case: fresh boot from the
corrupted state, then a read of the corrupted surface.

Seeded state before corruption (session log, 6 valid lines — create + 5 keep-LAST message
versions; groups.jsonl, 1 valid line).

## Case A — session log, torn final line

Append (half a JSON record, NO trailing newline — the crash-mid-append artifact):

```sh
printf '%s' '{"v":1,"type":"session.messa' >> "$state/sessions/qa071-sess.jsonl"
```

Restart: **boot succeeded** (`/health` → 200; same "session api enabled" / "crier starting" lines).
First read reaches the corrupted input and REFUSES LOUDLY:

```text
GET /sessions/qa071-sess/messages → 500
{"detail":"invalid session record: .../sessions/qa071-sess.jsonl line 7: invalid session record: unexpected end of JSON input","error":"STORE_ERROR"}
```

Server log (request line + survival proof):

```text
level=INFO msg=request method=GET path=/sessions/qa071-sess/messages status=500 duration=412.063µs request_id=f9018410aa1bef4b910cf756
level=INFO msg=request method=GET path=/health status=200 duration=18.304µs request_id=19a161abbbe7395fb1753930
level=INFO msg="shutdown signal received" signal=terminated port=18771 version=dev
```

Process state after the corrupt read: ALIVE (`/health` 200); exits cleanly on SIGTERM (exit via
graceful shutdown, no panic anywhere in the log).

## Case B — session log, malformed complete record

Append (complete line, valid write, not a valid record — not even JSON):

```sh
printf 'not json at all\n' >> "$state/sessions/qa071-sess.jsonl"
```

Restart: **boot succeeded**. First read refuses:

```text
GET /sessions/qa071-sess/messages → 500
{"detail":"invalid session record: .../sessions/qa071-sess.jsonl line 7: invalid session record: invalid character 'o' in literal null (expecting 'u')","error":"STORE_ERROR"}
```

```text
level=INFO msg=request method=GET path=/sessions/qa071-sess/messages status=500 duration=359.385µs request_id=57497af789132f74a916642e
level=INFO msg=request method=GET path=/health status=200 duration=3.276µs request_id=055bc79d569c37a583354ff4
```

Process state after the corrupt read: ALIVE; clean SIGTERM exit, no panic.

## Case C — groups roster log, torn final line

Append (half a group snapshot, NO trailing newline):

```sh
printf '%s' '{"v":1,"group":{"name":"ha' >> "$state/groups/groups.jsonl"
```

Restart: **boot succeeded**. First read of the roster refuses:

```text
GET /groups → 500
{"detail":"group store: corrupt line 2: unexpected end of JSON input","error":"STORE_ERROR"}
```

```text
level=INFO msg=request method=GET path=/groups status=500 duration=141.151µs request_id=4288e2144b3f22355220ce07
level=INFO msg=request method=GET path=/health status=200 duration=19.146µs request_id=6302d3395c3e05ec90a9bf69
```

Process state after the corrupt read: ALIVE; clean SIGTERM exit, no panic.

## Case D — groups roster log, malformed complete record

Append (complete line, valid JSON but not a group record):

```sh
printf '"just a bare string"\n' >> "$state/groups/groups.jsonl"
```

Restart: **boot succeeded**. First read refuses:

```text
GET /groups → 500
{"detail":"group store: corrupt line 2: json: cannot unmarshal string into Go value of type session.groupLine","error":"STORE_ERROR"}
```

```text
level=INFO msg=request method=GET path=/groups status=500 duration=168.512µs request_id=994165a6ca623ca2217c26d4
level=INFO msg=request method=GET path=/health status=200 duration=4.809µs request_id=576a6d2977ca823030e340c1
```

Process state after the corrupt read: ALIVE; clean SIGTERM exit, no panic.

## Verdict per case

| Case | Surface | Corruption | Boot after restart | Observed handling | Verdict |
|---|---|---|---|---|---|
| A | session log (`jsonl_store.go`) | torn final line, no newline | OK | 500 `STORE_ERROR`, detail names file + line + parse error; process stays up; clean exit on SIGTERM | VERIFIED — explicit refusal |
| B | session log (`jsonl_store.go`) | complete line, not a record | OK | 500 `STORE_ERROR`, same explicit shape | VERIFIED — explicit refusal |
| C | groups log (`groups.go`) | torn final line, no newline | OK | 500 `STORE_ERROR` "group store: corrupt line 2: unexpected end of JSON input"; process stays up | VERIFIED — explicit refusal |
| D | groups log (`groups.go`) | complete line, valid JSON, not a record | OK | 500 `STORE_ERROR` "group store: corrupt line 2: json: cannot unmarshal string into session.groupLine" | VERIFIED — explicit refusal |

**Restart handling is already explicit and correct; no product fix was needed.** The policy is the
stores' documented one — an unknown/corrupt line is unknown state and is REFUSED, never silently
skipped (`internal/session/jsonl_store.go` Import comment, "an unknown line is unknown state and
is refused rather than skipped (§6.3 rule 5)"; `internal/session/groups.go` readAll, "A corrupt
line is a finding, not a silent skip"). Observed behavior matches it exactly in all four cases:

- the restarted process BOOTS (corruption does not prevent startup — the state root opens fine);
- the corrupted input is provably REACHED at the first read of the affected surface (the 500
  detail quotes the exact file, line number, and parse error from the corrupt bytes);
- the response is corruption-specific (`STORE_ERROR` naming file/line), not a generic failure and
  not a silent drop;
- the process never panics and never exits from the corruption: it keeps serving (`/health` 200
  after every corrupt read) and still shuts down cleanly on SIGTERM.

Notably, a torn final line is ALSO refused rather than healed (no trailing-newline special case):
that is the store's documented keep-the-log-honest policy, not a defect — an operator must
explicitly repair the log (truncate the torn tail) before the surface serves again.

The original battery finding was a harness artifact: it started `crier-front` (a reverse proxy
with no state root) without `CR_AUTH_TOKEN`, so no append-log surface was ever involved. With a
valid startup configuration against the real surfaces, restart behavior is fully explicit.

Raw probe artifacts (boot logs, request logs, corrupt-file copies, curl bodies) preserved at
`/home/kara/.hermes/cache/scratch/qa-crier-071/cases/{session-torn,session-malformed,groups-torn,groups-malformed}/`.

## Gates

```sh
go vet ./...           → clean, exit 0 (no output)
go test ./... -count=1 → exit 0, 47 packages "ok", 0 FAIL
```
