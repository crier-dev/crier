# QA-CRIER-074 — agent-ecosystem echo sink: undeclared Python `requests` dependency

## Dependency route chosen

**Standard-library rewrite (no new dependency).** `echo_sink.py` now performs
all of its HTTP calls (`POST /agents`, `DELETE /agents/{id}`, `GET /agents/sink`)
through `urllib.request` via a small `_request()` helper plus a `_Resp` shim
that exposes exactly the `requests.Response` surface the sink used
(`.status_code`, `.text`, `.ok`). `requirements-ci.txt` and
`.github/workflows/ci.yml` are unchanged: the battery needs nothing beyond its
already-declared `pytest==9.1.1`. This was chosen over pinning `requests`
because it is the smallest hermetic fix — no new package to pin, no CI workflow
change, and AC2's bare `node --test` step passes as-is.

Behavior preserved: status-code handling (urllib's `HTTPError` is caught and
returned as a response, matching `requests`' return-a-response contract),
3s timeouts, the 409-replace registration flow (204/404 acceptance on DELETE),
`/ready` re-registration probing, `/health`, and the byte-identical
`X-Crier-Response-Token` echo on every reply shape.

## Files changed

- `examples/agent-ecosystem/sink/echo_sink.py` — removed `import requests`;
  added `urllib.error`/`urllib.request` imports, `_Resp` shim, `_request()`
  helper; converted 5 call sites (POST ×2, DELETE ×1, GET ×2).
- `.coding-hermes/evidence/QA-CRIER-074.md` — this file.

No other files touched. `requirements-ci.txt` still declares only
`pytest==9.1.1`; no ambient runner package is required.

## Gate 1 — pre-fix RED (exact AC2 command, clean venv, declared requirements only)

Setup:

    $ rm -rf /tmp/qa-requests-venv && python3 -m venv /tmp/qa-requests-venv
    $ /tmp/qa-requests-venv/bin/python -m pip install --disable-pip-version-check --quiet --requirement examples/agent-ecosystem/battery/requirements-ci.txt
    $ /tmp/qa-requests-venv/bin/pip list
    Package   Version
    --------- -------
    iniconfig 2.3.1
    packaging 26.4
    pip       26.2.2
    pluggy    1.7.0
    Pygments  2.21.0
    pytest    9.1.1

Run (from the pre-fix worktree at 01bd083a):

    $ env PATH=/tmp/qa-requests-venv/bin:$PATH node --test examples/agent-ecosystem/battery/execution.test.mjs
    ... exit code 1 ...

Result summary:

    # tests 87
    # pass 86
    # fail 1

Failing test output (real traceback, captured to red-output.txt):

    # Subtest: echo sink echoes the delivery token on every reply shape
    not ok 84 - echo sink echoes the delivery token on every reply shape
      ---
      duration_ms: 55.056957
      type: 'test'
      location: '/home/kara/worktrees/crier-QA-CRIER-074/examples/agent-ecosystem/battery/execution.test.mjs:719:1'
      failureType: 'testCodeFailure'
      error: |-
        Traceback (most recent call last):
          File "/mnt/ssd/tmp/crier-sink-pO3T1c/echo_sink.py", line 6, in <module>
            import requests
        ModuleNotFoundError: No module named 'requests'

## Gate 2 — fixed GREEN (venv recreated from scratch, same exact command)

    $ rm -rf /tmp/qa-requests-venv && python3 -m venv /tmp/qa-requests-venv
    $ /tmp/qa-requests-venv/bin/python -m pip install --disable-pip-version-check --quiet --requirement examples/agent-ecosystem/battery/requirements-ci.txt
    $ /tmp/qa-requests-venv/bin/pip list --format=freeze | grep -i requests
    (no output — requests absent from the venv)
    $ env PATH=/tmp/qa-requests-venv/bin:$PATH node --test examples/agent-ecosystem/battery/execution.test.mjs
    ... exit code 0 (GREEN_EXIT=0) ...

Result summary:

    # tests 87
    # pass 87
    # fail 0
    # duration_ms 46054.671875

The previously failing test now passes, and the token-echo contract is intact:

    # sink echo: blocking=9f2a1c4e5b6d7e8f90a1b2c3d4e5f607 wrong-shape=9f2a1c4e5b6d7e8f90a1b2c3d4e5f607 plain=null
    ok 84 - echo sink echoes the delivery token on every reply shape

## Gate 3 — Go test suite

    $ go test ./... -count=1
    ... exit code 0 (GO_TEST_EXIT=0); all packages ok, incl. internal/webhook 16.647s ...

## Gate 4 — whitespace/conflict check

    $ git diff --check
    (no output) DIFF_CHECK_EXIT=0

## Contradictions found

none — every verified fact in the brief re-checked true: `import requests` at
echo_sink.py:6; call sites at lines 41/53/59/143/149 (pre-fix numbering);
requirements-ci.txt declared only `pytest==9.1.1`; ci.yml provisions
`$RUNNER_TEMP/agent-ecosystem-battery-venv` and runs bare
`node --test examples/agent-ecosystem/battery/execution.test.mjs`;
execution.test.mjs:719 spawns `python3` inheriting ambient PATH.

ch:trace row=QA-CRIER-074 spec=specs/AGENT-ECOSYSTEM.md#echo-sink wave=.coding-hermes/waves/crier-foreman-2026-12-05-03-00-55.json test=examples/agent-ecosystem/battery/execution.test.mjs doc=examples/agent-ecosystem/sink/echo_sink.py prompt=brief-QA-CRIER-074 evidence=.coding-hermes/evidence/QA-CRIER-074.md verdict=none:foreman-owns-judge commit=none:self NOT in own commit memory=none:http-write-foreman
