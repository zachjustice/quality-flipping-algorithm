# Verified work

The loop appends a section after independent review and successful checks.
Find the corresponding code with git log --grep='blood-sqlite TASK'.

## S1 — Completed S1 and fixed the skipped-coverage issue. The full gate requires both targets and fails on Linux when macOS coverage is unavailable. A separate --linux-only diagnostic remains available. Recorded linkage, toolchain requirements and both measurement runs in DECISIONS.md. No Git writes.

Checks — bash docs/research/blood-sqlite/spike.sh passed on macOS. bash tools/blood-sqlite/checks/S1.sh passed on macOS arm64 and emulated Linux amd64. Both verified thread entry and exit, trap isolation and recovery, 300 serialized concurrent SQLite calls, exact exports, relocation and missing-library rejection. Repeat median Go versus native per-call costs were 37.19 versus 12.70 ns on macOS and 300.09 versus 125.55 ns on emulated Linux. Linux default invocation correctly failed. Partial-mode dispatch, missing-input rejection, shell syntax and git diff HEAD --check passed.

Review — S1 passes independent review. The previous skipped-coverage finding is resolved. No blocking standards or specification issues remain.

Risks — Native Linux performance and thread behavior remain unverified. Linux execution used amd64 emulation and cross-compiled Go clients. Echo measurements exclude SQLite and row decoding. Concurrent SQLite operations remain serialized until F2.

## S2 — Completed S2 and fixed the symlink failure path. The integrity check rejects symlink roots before entering them and verifies both copies before modification. Added a regression test. The pinned local fork, license, provenance and offline build remain intact. QFA’s default is unchanged. No Git writes or publication.

Checks — Reproduced the previous symlink acceptance using a disposable fixture. The fixed gate rejected the copied absolute symlink and left its target unchanged. bash tools/blood-sqlite/checks/S2.sh passed on macOS arm64 with all 22 upstream tests passing, zero skips and two byte-identical offline builds. Both examples passed. diff -ru against the verified upstream archive was clean. Both compiler archive digests matched. The offline CGO_ENABLED=0 Go build succeeded with modernc.org/sqlite v1.57.0. Shell syntax and git diff HEAD --check passed.

Review — S2 passes independent review. The previous symlink failure is resolved. No blocking standards or specification findings remain.

Risks — Linux amd64 execution remains unverified for S2. Offline builds require the pinned compiler archive and native toolchain. The imported SQLite 3.45.1 wrapper remains unsuitable for concurrent production use pending F1 and F2.

## F1 — Completed F1. Vendored official SQLite 3.53.3 matching the Go control, pinned Blood 0.0.25, preserved licensing, documented provenance and updates, and added runtime assertions for the linked version, source ID and all seven SQLite compile options. No Git writes.

Checks — Verified the official archive and extracted files against the [SQLite release hashes](https://sqlite.org/releaselog/3_53_3.html). The new test rejected SQLite 3.45.1 and a separate build with TEMP_STORE=2. bash tools/blood-sqlite/checks/F1.sh passed on macOS arm64 and emulated Linux amd64, with 22/22 tests passing, zero skips and two byte-identical offline example builds per platform. S2, shell syntax checks and git diff HEAD --check passed.

Review — F1 passes independent read-only review. No blocking standards or specification findings across all ten changed and new files.

Risks — Linux testing used amd64 emulation. Native Linux remains unverified. THREADSAFE=0 and shared error state remain unchanged pending F2. The production Go backend is unchanged.

## F2 — Completed F2. Enabled serialized SQLite, replaced global errors with operation-owned snapshots, protected diagnostic capture, removed the shared copy buffer and synchronized cold WAL initialization. Added a repeatable ThreadSanitizer gate. No Git writes.

Checks — Reproduced the baseline error overwrite and THREADSAFE=0. The initial stress test exposed a cold WAL initialization race. After the fix, bash tools/blood-sqlite/checks/F2.sh and three additional native stress runs passed 8,000 total rounds across eight concurrent connections without reported races or error cross-talk. bash tools/blood-sqlite/checks/F1.sh passed on macOS arm64 and emulated Linux amd64 with 22/22 Blood tests, zero skips and byte-identical offline builds on both platforms. Shell syntax and git diff HEAD --check passed.

Review — F2 passes independent read-only review. No blocking standards or specification findings across all ten changed and new files.

Risks — Initial connection setup is serialized across files, so a busy setup may delay another open. ThreadSanitizer ran on macOS arm64. Linux regression coverage used amd64 emulation. Extended error classification remains F3.

## F3 — F3 preserves extended SQLite codes and original errors through cleanup and rollback. Corrected the wrapper test to independently expect 0x800003eb and removed the static-message assertion. No Git writes.

Checks — A scratch mutation moving the wrapper tag to bit 30 passed the old test and failed the corrected test. F3.sh passed all five constraint types, cleanup, deferred COMMIT, rollback, contention and Go redaction checks. F2.sh passed 2,000 ThreadSanitizer rounds. Both gates passed 25/25 Blood tests with zero skips and reproducible offline builds. Fork checksums, shell syntax and git diff HEAD --check passed.

Review — F3 passes independent read-only review. The previous wrapper-test finding is resolved. No blocking standards or specification findings remain.

Risks — Verified on macOS arm64 only. Extended LOCKED classification uses synthetic code 262. Identity redaction was exercised through the Go reference backend. Part-file removal failure after an integrity failure lacks direct regression coverage.

## F4 — Completed F4 and addressed all review findings. Every connection verifies its session settings before handoff. Disposable opens reject embedded NULs, symlinks, hard links and non-part paths. Contention timing is measured independently, and each expected failure uses a fresh diagnostic snapshot. No Git writes.

Checks — Reproduced both reported disposable-open bypasses before fixing them. bash tools/blood-sqlite/checks/F4.sh passed six simultaneous process opens, injected PRAGMA failures, 50.14 ms elapsed against a 50 ms budget, 2,000 ThreadSanitizer rounds and 27/27 Blood tests with zero skips. Scratch mutations confirmed detection of a tenfold clock error and a missing diagnostic. F3.sh and S2.sh passed, including reproducible offline builds. Fork checksums, shell syntax and git diff HEAD --check passed.

Review — F4 passes independent read-only review. All previous findings are resolved. No blocking standards or specification issues remain.

Risks — Verified on macOS arm64 only. Resuming a disposable part requires an exclusively owned build directory. The retry budget bounds contention waits, not filesystem latency. WAL conversion can persist if a subsequent session check fails.

## F5 — Completed F5 with Create, ExistingReadWrite, LiveReadOnly and Immutable modes. Fixed the rollback journal symlink defect using lstat(). Both writable modes reject dangling symlinks and nonregular journals before returning a handle. Added regression coverage and updated the fork checksum. No Git writes.

Checks — Reproduced both writable-mode failures before the fix. Independent SQLite control returned SQLITE_CANTOPEN on the first insert. F5.sh, F4.sh and F3.sh passed on macOS arm64, including 30/30 Blood tests, zero skips, reproducible offline builds, CLI preview and 2,000 ThreadSanitizer rounds. The F5 C harness passed on emulated Linux amd64 and under AddressSanitizer and UndefinedBehaviorSanitizer on macOS. Fork checksums, shell syntax and git diff HEAD --check passed. Logs are in .scratch/blood-sqlite/F5/nofollow.3EtseSK3.

Review — F5 passes independent read-only review. All previous findings are resolved. No blocking standards or specification issues remain.

Risks — Linux testing used emulation. Filesystem permissions and directory entries can change after open. WAL writability detection relies on a private SQLite field that requires rechecking when updating the engine pin. Immutable callers must guarantee snapshot stability through close. Production backend selection remains unchanged.
