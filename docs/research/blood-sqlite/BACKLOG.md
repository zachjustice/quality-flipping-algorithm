# Ordered backlog

The loop takes the first eligible row. Dependencies are space-separated IDs.
Each row includes the corresponding README criteria where an ID matches.
Each task ships its own repeatable check under tools/blood-sqlite/checks/ID.sh.
Those of S1, B1, B2 and B3 were retired when the queue was complete (DECISIONS.md, Trimmed checks).
Apply SPEC.md to every row. Completion lives in PROGRESS.md.

| ID | Needs | Deliverable |
| --- | --- | --- |
| S1 | - | Reproduce spike.sh on macOS arm64 and Linux amd64. Verify thread entry, exit, traps, exported symbols and library lookup. Measure serial call overhead vs a native loop. Run concurrent calls only with the SQLite section serialized until F2. Record viable release linkage, toolchain and measured limits in DECISIONS.md. |
| S2 | - | Import the pinned wrapper as a local source fork with license, provenance and reproducible offline builds. Keep a clean diff from upstream. Run upstream tests without changing QFA's default. No GitHub publication. |
| F1 | S2 | Pin a patched official SQLite and verify compiler flags and linked runtime. |
| F2 | F1 | Make concurrent connections safe and replace global errors. |
| F3 | F2 | Preserve extended codes and original errors through cleanup. |
| F4 | F3 | Set and verify session configuration on every connection. |
| F5 | F4 | Implement existing-only, static, live and create modes. |
| F6 | F2 | Implement bounded, request-scoped cancellation including late cancellation races. |
| F7 | F3 | Enforce statement, bind and typed result contracts. |
| F8 | F7 | Track transaction and child resource lifetimes through completion. |
| G1 | S1 F5 F6 F8 | Export versioned Blood C ABI for the fork. Test real concurrent file handles, invalid and stale IDs, traps, buffer ownership, shutdown and repeated Go thread transitions. |
| G2 | G1 | Implement database/sql driver and connector satisfying internal/journal/stmt_cache.go sqliteConn. Test rows, results, context, savepoints, scripts, prepared bindings, errors and cancellation from Go. Finish G2.sh with the mandatory driver benchmark in SPEC.md before A1. |
| A1 | G2 | Add explicit build selection for journal, administration, snapshot, preview, migration and market opens. Reuse database/sql pooling and journal FIFO. Prove real Blood calls on both paths and no implicit fallback. |
| A2 | A1 | Port scoped transaction and session cleanup behavior. Exercise zero-wait, rollback, cancellation, restore failure and snapshot isolation. |
| A3 | A2 | Validate statement cache and streaming. Benchmark prepared loops. Keep F9 helpers unreachable from QFA unless hardened and measured in this task. |
| A4 | A2 | Exercise the operations and export paths through the Blood build. |
| B1 | A3 | Prevent a rejected write completion from committing a paused write. Through the versioned ABI, step INSERT ... RETURNING once, then call run_write with one result slot instead of two. Require BAD_ARG and verify after reopening that no row persisted. Cover an explicit transaction, a valid completion that commits exactly once and ordinary early reset semantics per F8. |
| B2 | A3 | Invalidate a bound slot when a rebind supplies an unknown storage class. Through the versioned ABI, prepare SELECT ?, bind 42, then rebind slot 1 with class 99. Require BAD_ARG and refuse to step until rebound. Verify a valid rebind returns only the new value and leaves other slots intact. |
| B3 | A3 | Honor cancellation before delivering a pending row on a fetch retry. Through the versioned ABI, fetch SELECT 33 with a one-byte buffer and max=1, cancel the same request, then retry with enough space and max=1. Require cancellation and zero rows. Verify an uncancelled retry delivers the row exactly once and the statement remains reusable after cancellation. |
| V1 | A3 | Differential SQL and schema parity, all retained goldens including v59 and later, supported migrations, owner isolation and full Go reference vs candidate tests. |
| V2 | A3 | Crash, contention, WAL interoperability and fault-injection suite. |
| V3 | A4 | Backup, restore, account deletion and privacy parity suite. |
| P1 | V1 V2 V3 B1 B2 B3 | Produce reproducible Linux amd64 candidate and Go fallback bundles, CI matrix, notices and rollback instructions. Run the driver and CLI checks on Linux amd64, using a local container if needed. Workers without Docker report that step as not run and leave it to the controller's P1.sh. Keep current deployment selection unchanged. |
| V4 | P1 | Compare release builds under equal durability per README, natively on a host SPEC.md allows. Commit reproducible data and enforce the SPEC.md thresholds. Fix regressions and rerun correctness checks. |
| P2 | V4 | Run the packaged web and CLI journeys, verify actual backend selection and exercise rollback on shared synthetic databases. Add the release rehearsal required by SPEC.md. |
| END | P2 | Audit from a clean build. Close outstanding findings, provide a release runbook with evidence, and pass every distinct check again including both full suites. Stop before publishing or deploying. |
