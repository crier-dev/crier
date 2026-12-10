# Addendum 1 — crier releng fire 06-27-00: the bunker gate recovered

- Tick: crier-releng-2026-12-10-06-27-00
- Measured at: 2026-12-10T06:56Z (UTC)
- Supersedes, for this arm only, the "gate UNRUNNABLE" classification in
  `docs/release-evidence/crier-releng-2026-12-10-06-27-00.md` (commit
  `f0e5eb30`). That body stays immutable; this file carries the terminal
  reading.

## What changed

The body was written while the bunkerd endpoint was refusing connections. While
this pass was landing its carriers, the next push-triggered bunker-e2e run
executed the FULL battery and passed:

- Run `48488918961` (push, `aca66bf1`, created 06:37:56Z, updated 06:41:24Z)
  → **success**. Job `Bunker config-matrix E2E` executed all four cells at
  06:39:46–06:41:19Z with one deploy attempt each and no transport retry:
  `PASS guard-on clean (HTTP 201)`, `PASS guard-on injection (HTTP 403)`,
  `PASS guard-off clean (HTTP 201)`, `PASS guard-off injection delivered
  (HTTP 201)`, `PASS fail-closed clean blocked (HTTP 403)`, `PASS fail-closed
  injection blocked (HTTP 403)`, `PASS blocking round-trip reply (HTTP 200)`.
  Same run: `Build & publish image (ghcr)` success,
  `Agent-ecosystem battery (compose stack)` skipped by design.
- The `f0e5eb30` bunker-e2e run `48488880955` is `cancelled` — superseded by
  the newer push under the workflow's concurrency group, not a failure.

Measured outage window: the arm was red at 06:18:12Z (`8655f28a`, run
`48485619992`) and again at 06:31:31Z on rerun, and green by 06:39:46Z. Roughly
25 minutes of refusal on the CI's bunkerd gRPC port, unattributed: no host or
daemon log is reachable from this verify-only lane, so the cause (crash, host
reboot, listener restart) is UNVERIFIED — recorded as an observation, not a
diagnosis.

## Effect on RELEASE-043

The row's release-blocking premise is retired by observation: the next cut can
earn the bunker gate again, and the current tip no longer carries the only red
on its tree. RELEASE-043 is re-scoped, not closed and not duplicated:

- Retained gap (still real, now narrow): a transient bunkerd outage turned
  every push on a product-identical tree red for ~25 minutes, spent the full
  transport-retry budget in each of two runs, and produced no fast,
  machine-readable "infra blocked" signal — the job failed as if the product
  were at fault. The durable fix is a preflight that detects an unreachable
  bunkerd endpoint and fails the job with a named infra-blocked reason before
  deploying containers (branch B of the row's acceptance criteria), so a blip
  like this is attributable in seconds instead of minutes.
- Priority dropped P1 → P3 and the title refreshed to state the recovery, so a
  foreman does not dispatch a restore of a service that is already serving.
- Recurrence risk is NOT closed: an unattributed daemon outage that self-heals
  can repeat, and the row's acceptance criteria already require the exact probe
  receipt on the next occurrence.

## Carrier CI at the time of writing

At `aca66bf1`: `Bunker config-matrix E2E` success, `pages` success, `Whole-board
validation` success, `deploy` success, `Build & publish image (ghcr)` success,
`Agent-ecosystem battery` skipped by design, `Build & Test (1.26.11)`
in progress at 06:56Z. The product-gate reading for this carrier is therefore
PENDING, not green; the ledger record and the delivery quote it as pending
rather than borrowing the bunker arm's success.

## Mutations in order

1. This addendum, committed from the same detached worktree at `8655f28a` and
   pushed to `origin/main`.
2. The RELEASE-043 board update (note, title, priority) and its audit event, in
   the same carrier set.
3. DuckBrain ledger record for this tick, minted after both carriers, carrying
   their SHAs and this addendum's digest.

No tag, Release object, asset or service was touched. No duplicate row filed.
