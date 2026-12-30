# Definition of done

Ship a **local, production-capable candidate** that runs the existing flip CLI and web server through a Blood SQLite driver for both databases. Leave the current production selection and deployment untouched. A benchmark, a scorer invocation or an adapter that forwards operations directly to C from Go cannot satisfy this goal.

## Required contracts

- Keep existing DSNs or implement equivalent typed opens at every call site. Respect journal boundaries, user/Character isolation, all retained migrations, error redaction, statement caching and the market scan order. Use generated synthetic fixtures only. Preserve existing deployment, web, Plugin and CLI contracts.
- Keep SQLite and its connection and statement lifetimes behind Blood. Validate and version handles. Copy input before retaining it across FFI. Enter and leave the runtime on the same OS thread. Ensure a trap, cancellation or poisoned connection cannot affect another request or retry a possibly committed write. Measure per-row crossing cost before choosing batch sizing.
- Keep the Go reference build working with CGO_ENABLED=0. Provide an explicit candidate build with CGO_ENABLED=1 and tag bloodsqlite. Both must run from clean checkouts. Preserve release-matched flip-score, architecture and CPU baseline, host library compatibility, notices, service permissions and rollback. See deploy/build-scorer.sh, .github/workflows/release.yml, docs/deployment.md and ADR 0023.
- Introduce tools/blood-sqlite/build.sh OUTPUT_DIR by G2. Build the native dependencies, expose a repeatable way to run tagged Go tests, and by A1 emit OUTPUT_DIR/bin/flip. Provide tools/blood-sqlite/test.sh for the full tagged suite. Run go test -count=1 -tags bloodsqlite ./internal/... with required linker settings and include the driver tests. Keep this reproducible on macOS arm64 and Linux amd64.
- P2 adds tools/blood-sqlite/rehearse.sh. Build fresh release layouts for both backends with web/dist, scorer and Caddy. Run the full e2e module twice per e2e/README.md. Prove selection through actual Blood-only activity on both files, including CLI and web paths. A missing candidate library must fail closed. Start the old build on the candidate's files after writes, verify data, then switch back. Exercise an interrupted migration and recovery. Verify Linux amd64 artifacts on Linux amd64, using a local container if needed.
- Run all gates locally or in disposable test environments. Never use customer data or live credentials. No push, PR, merge, host access, service restart or deploy. Document exact manual activation and rollback steps for the maintainer.

## Driver benchmark before A1

After the G2 functional tests, run `bash -euo pipefail tools/blood-sqlite/checks/G2-perf.sh` as the final required step of G2.sh. Implement both scripts in G2. The reviewer must verify that a failed benchmark fails G2. A1 depends on a passing G2. Keep the check in END and --verify.

- Build optimized Go reference and Blood candidate clients from this checkout. Use the same Go database/sql workload against each real driver. Prove the candidate reaches Blood. Run separate fresh processes on the same idle native macOS arm64 or Linux amd64 machine. Emulation cannot establish timing.
- Generate identical disposable file databases with matching WAL, FULL sync, cache, pool limits, transaction boundaries and warmup. Time a prepared single-row lookup, a bounded ordered range scan with typed decoding, a prepared batch insert in one transaction and a small journal-style read/update/commit. Include all row consumption and commits. Check results and persisted state against expected values outside timing.
- Apply the paired runs, sample minima and per-workload limits below. Record fixture sizes, commands, host, versions, raw timings and peak RSS per process under .scratch. Commit a compact table of paired results and reproduction steps with the harness. Report the worst ratios and workload names in G2 evidence.
- Test the evaluator with synthetic passing, failing and incomplete measurements. On regression, profile and fix the driver, rerun correctness and repeat the comparison. If still over budget or inconclusive, report blocked with evidence. Never skip a workload or weaken a limit. V4 remains a separate release requirement.

## Proposed performance budget

Run README V4 natively on an idle macOS arm64 or Linux amd64 host with identical durability, preload, concurrency and limits. Alternate the order over at least five paired runs after warmup. Record raw results, sample counts and host details. Use at least 1,000 requests per measured latency distribution. Compare median paired ratios per workload. Fail on p95 or p99 latency or peak RSS above 1.10 times reference, throughput below 0.95 times reference, incorrect results or unbounded growth. Treat an unavailable or noisy baseline as unresolved. These are starting budgets chosen for this project. Record changes with maintainer approval, never loosen them to clear a failure.

The maintainer approved macOS arm64 as a V4 host on Dec 30, 2026. The limits did not change. On macOS, time optimized builds of the same source as the Linux bundles. Linux amd64 correctness must still pass, in a local container if needed, but timings taken under emulation are not evidence. Native Linux amd64 speed stays unmeasured until V4 also passes on an idle native Linux amd64 host. That pass is required before the candidate is used in production. Say so in the V4 report and list it as an activation prerequisite in the release runbook.

## Verification protocol

Each task adds a durable tools/blood-sqlite/checks/ID.sh runnable with bash from the repository root, including prerequisites for a fresh checkout. Fail on missing inputs, skipped required scenarios or unexpected outcomes. Assert behavior and include a negative control where meaningful. Retain test evidence in the task report. Do not rely on a previously built binary or a success marker. END and --verify rerun every task check, the untagged internal suite, the candidate suite and the release rehearsal. Missing checks fail closed. Release acceptance requires the actual host evidence above.
