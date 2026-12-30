#!/usr/bin/env bash
# Transactions and session settings end cleanly on either driver: no-wait
# writers, rollback, cancellation, failed restores and snapshot isolation.
# Needs what build.sh needs. Offline.
set -euo pipefail
cd "$(dirname "$0")/../../.."
root=$(pwd -P)
work=$(mktemp -d)
work=$(cd "$work" && pwd -P)
trap 'rm -rf "$work"' EXIT
GOTOOLCHAIN=$(go env GOVERSION)
export GOTOOLCHAIN GOWORK=off GOFLAGS='-mod=readonly -buildvcs=false' GOPROXY=off
export GOCACHE=$root/.scratch/blood-sqlite/go-cache

# Runs exactly the named tests of a package. One that was renamed, skipped or
# left out must not pass for a run.
named() {
    local package=$1 names=$2 name
    shift 2
    go test -count=1 -v "$@" -run "^(${names// /|})\$" "$package" 2>&1 | tee "$work/log"
    if grep -E '^ *--- SKIP' "$work/log"; then exit 1; fi
    for name in $names; do
        grep -q "^--- PASS: $name " "$work/log" || { echo "$name did not pass" >&2; exit 1; }
    done
}
# The application's transactions, the same tests on each driver.
shared() {
    named ./internal/journal 'TestSessionsReturnRestoredOrNotAtAll TestUpgradeNeedsForeignKeysOff TestTransactionsThatFailLeaveNothingBehind TestARefusedCommitRollsBack TestWritersFacingAnotherProcess TestAPanickingTransactionRollsBack TestAFailedSessionCommitLeavesNothingBehind TestStmtCacheAppliesARepeatedPragma TestANoWaitWriterDoesNotOvertakeAnAdmittedOne TestANoWaitWriterDoesNotQueueBehindAHolder TestAWriterQueuedForTheWriteLockStopsWithItsContext TestReadersRunBesideEachOtherAndAWriter TestReplacedSessionsAreConfiguredAgain TestPluginCredentialsTouchLastSeenNeverWaitsForTheWriteLock TestStepMayRebuildAParentTableWithoutCascadingToChildren TestUpgradeThatLeavesAnOrphanRollsBack TestFailingStepLeavesJournalUntouchedAndKeepsBackup' "$@"
    named ./internal/store 'TestHourlySnapshotIgnoresAConcurrentCollector TestAFailedRollUpReleasesTheCollector TestHourlyMetricsRetriesHourChangedAfterRollup TestHourlyMetricsRetriesQuantileChangedAfterRollup' "$@"
}

(
    export CGO_ENABLED=0
    go vet ./internal/journal ./internal/store
    shared
)
bash tools/blood-sqlite/build.sh "$work/blood"
(
    source "$work/blood/go.env"
    go vet -tags bloodsqlite ./internal/bloodsqlite ./internal/journal ./internal/store
    # What SQLite ends by itself, which the application cannot see.
    named ./internal/bloodsqlite 'TestStatementsAfterALostTransaction TestStatementsAfterALostStatementTransaction TestFailuresOutsideATransaction TestPoolRefusesUnacknowledgedLostTransactions TestPoolRefusesOpenTransactions TestTransactions TestCancellation TestLateCancellation TestKeptPragmaAppliesEveryTime TestTrap' -race -tags bloodsqlite
    named ./internal/journal TestABodyCannotOutliveItsTransaction -race -tags bloodsqlite
    shared -race -tags bloodsqlite
)
