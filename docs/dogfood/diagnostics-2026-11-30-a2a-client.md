# Crier dogfood diagnostics — 2026-11-30 (outbound A2A client)

Product tree: `0f33ee29a0d1e19d7735fb0b5918a9a97c7ce50b`, clean.
Binary: built from that tree; `go build -trimpath -buildvcs=false -o <scratch>/crier ./cmd/server`
(26.41 s, 42,179,186 bytes). Probe scripts and raw results are committed under
`.coding-hermes/evidence/crier-dogfood-2026-11-30-22-01-19/a2a/`.

Each script takes one argument: a scratch directory that already contains the built
`crier` binary. They write their JSON result beside themselves and use only throwaway
local servers and synthetic local bearer values.

## 1. Happy path against a crier peer

```bash
CR_A2A_ENABLED=true CR_AUTH_TOKEN=<synthetic> CR_REQUIRE_AGENT_SIG=true \
  ./crier -port 41601 &
./crier keygen -id agent-b -out peer-agent.key -server http://127.0.0.1:41601 -json
# POST the .registration body to /agents with "a2a":{"enabled":true}
printf '<synthetic>\n' > peer.token && chmod 0600 peer.token
./crier a2a-client card -url http://127.0.0.1:41601 -agent-id agent-b \
  -credential-file peer.token -json
./crier a2a-client send -url http://127.0.0.1:41601 -agent-id agent-b \
  -credential-file peer.token -text 'hello from the dogfood lane' \
  -message-id df-crier-20261130-a2aclient-a -json
```

Observed (raw step records in `real-use-results.json`):

- `card` exit 0, 50.488 ms, record written.
- `send` exit 0, 51.291 ms cold, task `e379919d56112568f62be69c`.
- same `-message-id` again: exit 0, 58.395 ms, SAME task, `"replayed": true`.
- new `-message-id`: exit 0, 62.705 ms, task `6b2c885b9f743a5509ba10d0`.
- `get` both tasks → `TASK_STATE_SUBMITTED`; `cancel` both → accepted; a later
  `get` was refused as documented.
- no credential → exit 5; wrong credential → exit 5, and the peer logged no send.
- all three fresh record files were mode 0600.
- server `/health` answered 200 104.181 ms after start.

## 2. Record artifact defects (`a2a_edge_use.py`)

Pre-existing record, mode 0644, umask 002:

```bash
printf '{}\n' > edge-existing-record.json && chmod 0644 edge-existing-record.json
./crier a2a-client card -url http://127.0.0.1:50923 -agent-id agent-edge \
  -record edge-existing-record.json -json
# exit 0, record valid, but stat stays 0644 (df-crier: DF-CRIER-524)
```

Raw check from `a2a-edge-results.json`:

```json
"record_mode": {"before":"0o644","after":"0o644","exit_code":0,"env_umask":"0o2"}
```

Unwritable record after a successful send:

```bash
./crier a2a-client send -url http://127.0.0.1:50923 -agent-id agent-edge \
  -record /proc/1/crier-dogfood-record.json -text 'record failure' \
  -message-id df-crier-20261130-record-edge -json
# exit 2, EMPTY stdout, stderr:
# crier a2a-client send: cannot write record /proc/1/crier-dogfood-record.json:
#   open /proc/1/crier-dogfood-record.json: no such file or directory
```

The peer had already created task `d777041a9609567e623e0b55`; rerunning the same
command with a writable `-record` and the SAME `-message-id` exited 0 and returned
the same task with `"replayed": true`. So the failure is in local record
persistence (`cmd/server/a2aclient.go:259-263`), not in the send, but the exit code
and empty stdout tell a script the opposite (DF-CRIER-520).

`writeA2ARecord` (`cmd/server/a2aclient.go:370-381`) does
`os.WriteFile(path, raw, 0o600)`; that mode applies only when the file is created,
so an existing 0644 file is never tightened.

## 3. Independent non-crier peer (`a2a_foreign_peer.py`)

The peer is a stdlib `ThreadingHTTPServer`; it is not a crier build. It serves one
card per `?agent_id=` and a JSON-RPC `/a2a` route. Steps and exit codes:

| step | exit | ms |
|---|---:|---:|
| plain_card | 0 | 113.1 |
| plain_send_direct_message | 0 | 146.8 |
| alt_bearer_send | 0 | 122.4 |
| api_key_send | 0 | 100.4 |
| empty_security_requirement | 7 | 93.0 |
| card_route_bearer_named_scheme | 5 | 133.1 |
| card_route_api_key | 5 | 130.9 |
| and_requirement_one_credential | 7 | 111.1 |
| alt_bearer_without_credential | 7 | 123.5 |
| malformed_card | 6 | 107.9 |
| card_404 | 3 | 99.2 |
| card_401 | 5 | 103.7 |
| card_500 | 9 | 91.5 |
| peer_rpc_error | 8 | 119.7 |
| invalid_jsonrpc_id | 4 | 110.1 |

Working interop: a plain card and a direct `Message` reply (`state=ANSWERED_INLINE`,
no task); a card naming `peerBearer` and a card naming `peerKey` both authenticate
for `/a2a` once the credential is supplied after discovery; `api_key_send` carried
the `foreign-api-key` header and created `peer-task-apikey`; `alt_bearer_send`
created `peer-task-altbearer`.

Defects, exact outputs:

```
empty_security_requirement:
  exit 7, "CREDENTIAL_REQUIRED: the agent card requires  and this client holds no credential for it"
card_route_bearer_named_scheme (-scheme peerBearer -credential-file …):
  exit 5, "UNAUTHENTICATED: the peer refused discovery with HTTP 401 — the card route is authenticated, so this client needs a credential before it can read one"
card_route_api_key (-scheme peerKey -credential-file …):
  exit 5, same detail
and_requirement_one_credential (-scheme peerBearer -credential-file …):
  exit 7, "CREDENTIAL_REQUIRED: the agent card requires peerBearer+peerKey and this client holds no credential for it"
```

Source:

- `internal/a2a/client/discover.go:243-250` — `applyDiscoveryCredential` attaches
  ONLY a credential whose scheme is literally `bearerAuth`; a peer-declared
  `peerBearer` credential is held but not sent on discovery.
- `internal/a2a/client/authorize.go:55-58` — `matchedCredentials` silently skips a
  requirement with no schemes instead of treating it as satisfiable.
- `internal/a2a/client/authorize.go:44-82` — requirements are ORs of AND groups, but
  the caller can supply only one credential pair.
- `internal/a2a/client/discover.go:255-269` — `credentialRequired` joins names with
  `+`/`or`; when the scheme map is empty the joined string is blank, producing the
  doubled space above.

The reading is grounded in crier's own client contract: spec §5.7.2 defines
`securityRequirements` as OR-of-ANDs and says the client chooses the FIRST
satisfiable alternative, sending nothing when none is satisfiable. A2A's
`AgentCard` reuses OpenAPI Security Requirement Object semantics, where the
array is an OR of alternatives and a `schemes` map inside one alternative is an
AND; an empty map is therefore trivially satisfiable and asks for no credential
(corroborated by crewAI issue 9704 and a2a-rs issue 310). A2A spec §7.3 only
requires the client to discover the required schemes from `securitySchemes`;
it does not license refusing an empty requirement.

The peer counted 3 discovery requests and 0 `/a2a` POSTs for the
`CREDENTIAL_REQUIRED` steps, so these are refusals before send, not partial sends.

## 4. Fresh-machine install (`bunker-qa.sh`)

Target bind: `bunker-qa.sh __target-bind /home/kara/crier` →
`repo-identity=crier (source=origin-remote)`, `verdict=bound`.

First attempt, `bunker-las-03`, agent `5b604c5f`: launch, then the tool call timed out
at 425 s; collect aborted (`could not pull ~/qa-evidence.jsonl`, rc=1, 15 cells
NOT-COLLECTED; digest `d83335ce…`). The agent home had `qa-crier/` and
`qa-up-prev/` but no `qa-run.sh` and no ledger. Destroyed with
`bunker destroy 5b604c5f --force --server bunker-las-03` (444.5 MB home archived).

Retry, `bunker-mvp`, agent `0e984e6d`: battery started detached, ran to
`CELLS-DONE`, teardown removed the battery container. Collected:

```
EVIDENCE-DIR=/home/kara/.hermes/qa/evidence/crier/qa-20261130T223433Z
EVIDENCE-ROWS=28  EVIDENCE-SHA256=e1f5645ac53f50f745119e41c0f1101cec64bc8d01b5cce4982118753eaf13d6
```

Status counts: 20 OK, 2 SKIPPED, 3 UNVERIFIED, 2 INFO, 1 WARN.

- OK: target-binding, launch, 9 toolchain-bootstrap rows (Go 1.27.4; compose plugin;
  buildx v0.39.1; Node v22.15.0/npm 10.9.2), fresh-install, lint, tests,
  docker_build (`rc=0`, legacy builder, context 166,680,174 B), compose_config,
  upgrade v0.6.0 → HEAD, ui-probe, chaos-errorpath, collect.
- SKIPPED (safety gate; controller is the live Hermes host): `docker-deploy`,
  `chaos-shutdown`.
- UNVERIFIED: `ci-pass`, `ci-act` (act failed inside `Set up Go 1.26.11` with
  `/bin/sh: 1: version: not found` — the simulated hosted toolcache is absent), and
  `chaos-resource` (3 GiB `ulimit -v` killed `TestChatInFlightTruth`,
  `TestChatLateJoinTruth`, `TestChatLifecycleTruth`, `TestChatRefusalTruth`).
- INFO: `chaos-corruption`, `chaos-disconnect`.
- WARN: `evidence-outside-repo`, cleared by the committed evidence copy.

The collected ledger and its manifest are committed under
`.coding-hermes/evidence/crier-dogfood-2026-11-30-22-01-19/install/`; the per-cell
text logs are under `install/logs/` with the two 9.6 MB build binaries removed.

## 5. Performance

Measured while using the client, from `real-use-results.json`: server boot 104.181 ms;
card 50.488 ms; send cold 51.291 ms; replay 58.395 ms; warm 62.705 ms. Foreign-peer
steps 91.5–146.8 ms (a card fetch, plus one JSON-RPC POST for the send steps; the
card-only step is 113.1 ms); edge steps 55.1–60.0 ms. Build 26.41 s at host load ~20.

Nothing here is slow enough for a user to notice after the build, so no profiler was
run and no PERF row was filed. Do not cite these as quiet-host numbers.

## 6. Traps for the next runner

- `bunker destroy` has no `--yes`; use `--force --server <name>`.
- A launch that times out can leave an agent in `phase=running` with no `qa-run.sh`;
  collect first (it will abort honestly), then destroy, then relaunch on another host.
- Run the foreign-peer arm against an INDEPENDENT implementation, not crier with A2A
  on: crier's own card shape cannot expose the discovery-credential or empty-requirement
  defects.
- Pass `-json` when scripting: the human record print is prose; the JSON error object
  carries `name`, `status`, `detail` and `exit_code`.
- The default `-scheme` is `bearerAuth`. For a protected discovery route, setting
  `-scheme` to the peer's own name still does not authenticate discovery (DF-CRIER-521).
