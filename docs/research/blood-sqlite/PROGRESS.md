# Verified work

The loop appends a section after independent review and successful checks.
Find the corresponding code with git log --grep='blood-sqlite TASK'.

## S1 — Completed S1 and fixed the skipped-coverage issue. The full gate requires both targets and fails on Linux when macOS coverage is unavailable. A separate --linux-only diagnostic remains available. Recorded linkage, toolchain requirements and both measurement runs in DECISIONS.md. No Git writes.

Checks — bash docs/research/blood-sqlite/spike.sh passed on macOS. bash tools/blood-sqlite/checks/S1.sh passed on macOS arm64 and emulated Linux amd64. Both verified thread entry and exit, trap isolation and recovery, 300 serialized concurrent SQLite calls, exact exports, relocation and missing-library rejection. Repeat median Go versus native per-call costs were 37.19 versus 12.70 ns on macOS and 300.09 versus 125.55 ns on emulated Linux. Linux default invocation correctly failed. Partial-mode dispatch, missing-input rejection, shell syntax and git diff HEAD --check passed.

Review — S1 passes independent review. The previous skipped-coverage finding is resolved. No blocking standards or specification issues remain.

Risks — Native Linux performance and thread behavior remain unverified. Linux execution used amd64 emulation and cross-compiled Go clients. Echo measurements exclude SQLite and row decoding. Concurrent SQLite operations remain serialized until F2.
