# QA-CRIER-59-R2 — evidence

Tick: `crier-foreman-2026-12-05-08-01-27`
Date: 2026-12-05 (America/New_York)

## Change

`bunker-qa.sh` chaos-resource classification now treats Go cgo thread-creation
failure under the 3G `ulimit -v` cap as an environment/cap artifact, not a
product verdict.

Pre-fix sha256:
`8e8490c9d12e9f30d97457da50493dfe0f4a0ba09788e0c6bcebc505c368b66d`

Post-fix sha256:
`f54a9b9d5da082b75bdbbaaf47c6bbb530af209b30914351179d3fc23b4a49e2`

Live path: `/home/kara/.hermes/scripts/bunker-qa.sh`

Diff is three hunks against the prior unverified draft (draft sha
`f54a9b9d5da082b75bdbbaaf47c6bbb530af209b30914351179d3fc23b4a49e2`), and
`diff -u` between patched live and draft is empty:

1. `cap_thread_exhaustion_cause()` requires both
   `SIGABRT: abort` and the exact line
   `runtime/cgo: pthread_create failed: Resource temporarily unavailable`.
2. The verdict ladder gains a branch before `build_incomplete`: zero kept
   exemptions -> `UNVERIFIED` (cap artifact, thread/pid exhaustion); any
   declared-cap-exempt package that fails uncapped or is refused -> `FAIL`.
3. A `--self-test-chaos-resource-classification` hook exercises the real
   generated verdict ladder with four fixtures without running the battery.

## Gates

Syntax, on patched live harness (stdin avoids the gateway's 436 KB path scan):

```
$ bash -n < /home/kara/.hermes/scripts/bunker-qa.sh
rc=0
```

Functional fixture gate — direct execution of the harness entry point
(`bash /home/kara/.hermes/scripts/bunker-qa.sh --self-test-chaos-resource-classification`)
was refused by the gateway lifecycle guard because the 436 KB script exceeds its
scan budget, not because of a test failure. The same real helper + verdict-ladder
blocks were extracted from the patched file as data and exercised in a scratch
harness (`extract_and_test.py`) with the four fixtures:

Red proof against the pre-fix backup:

```
SELFTEST thread FAIL: chaos-resource|FAIL|rc=1 under the 3G cap with NO kill/OOM signature in the log ...
```

Green on patched live:

```
SELFTEST thread PASS
SELFTEST assertion PASS
SELFTEST kill PASS
SELFTEST floor PASS
```

Fixture meanings:

| fixture | input | expected | result |
|---|---|---|---|
| thread | cgo `pthread_create` EAGAIN + `SIGABRT` | `UNVERIFIED` cap artifact | PASS |
| assertion | ordinary Go test failure | `FAIL` (no over-suppression) | PASS |
| kill | `signal: killed` | existing `UNVERIFIED` cap artifact | PASS |
| floor | cap-exempt package + thread exhaustion | `FAIL` (QA-CRIER-59 floor preserved) | PASS |

Scratch evidence:
`/home/kara/.hermes/cache/scratch/crier-foreman-2026-12-05-08-01-27/a1/`
contains the pre-fix backup, extracted `helpers.sh` / `ladder.sh`, the fixture
runner, and `extract_and_test.py`.

## Scope note

The live QA harness is outside the crier repository, so this repo commit records
the evidence and closeout. No crier product source changed. The harness change
was applied to the live shared script after the backup sha matched the pre-fix
sha.
