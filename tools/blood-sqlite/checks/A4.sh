#!/usr/bin/env bash
# The operator commands on journal.db: backup, restore, deletion, administration
# and the research export. Runs their tests on each driver, then the compiled
# journeys of e2e on the Blood flip with a trace of what reaches the library.
# Needs what build.sh needs, clang and the module cache of e2e. Offline.
set -euo pipefail
cd "$(dirname "$0")/../../.."
root=$(pwd -P)
umask 022 # one of the backup tests needs a public file
work=$(mktemp -d)
work=$(cd "$work" && pwd -P)
trap 'rm -rf "$work"' EXIT
GOTOOLCHAIN=$(go env GOVERSION)
export GOTOOLCHAIN GOWORK=off GOFLAGS='-mod=readonly -buildvcs=false' GOPROXY=off
export GOCACHE=$root/.scratch/blood-sqlite/go-cache

passed() {
    if grep -E 'no tests to run|^ *--- SKIP|no test files' "$work/log"; then exit 1; fi
    [[ $(grep -c '^--- PASS' "$work/log") -ge $1 ]] || { echo "Expected at least $1 tests" >&2; exit 1; }
}
# Runs exactly the named tests of a package. One that was renamed, skipped or
# left out must not pass for a run.
named() {
    local package=$1 names=$2 name
    shift 2
    go test -count=1 -v "$@" -run "^(${names// /|})\$" "$package" 2>&1 | tee "$work/log"
    passed 1
    for name in $names; do
        grep -q "^--- PASS: $name " "$work/log" || { echo "$name did not pass" >&2; exit 1; }
    done
}
# Those of whole areas, with the number there is today.
tested() {
    local wanted=$1
    shift
    go test -count=1 -v "$@" 2>&1 | tee "$work/log"
    passed "$wanted"
}
operations() {
    named ./internal/journal 'TestASnapshotHoldsTheWALWhateverItsPath TestASnapshotStopsWithItsContext TestDamagedCopiesFailTheirCheck TestARestoredCopyNeedsItsWholeWALCheckpointed TestAFailedResearchExportLeavesNothingOpen TestConcurrentOpensOfAnOlderJournalUpgradeItOnce TestBackupOfAJournalUpgradedMeanwhileIsDiscardedNotAnError TestPreexistingForeignKeyViolationDoesNotBlockUpgrade TestOpenOlderJournalBacksUpThenUpgrades' "$@"
    tested 67 "$@" -run '^Test(Snapshot|Eras|Reapply|Restore|CheckRestored|CheckBackup|Administration|.*Research|.*TestAccount)' ./internal/journal
    tested 21 "$@" -run '^Test(.*Backup|Restore|Promote|ReadArtifact|ReportBilling)' ./cmd/flip
}

(
    export CGO_ENABLED=0
    go vet ./internal/journal ./cmd/flip
    go build -trimpath -o "$work/reference" ./cmd/flip
    operations
)
bash tools/blood-sqlite/build.sh "$work/blood"
candidate=$work/blood/bin/flip
(
    source "$work/blood/go.env"
    go vet -tags bloodsqlite ./internal/journal ./cmd/flip ./tools/blood-sqlite/checks/a4
    operations -race -tags bloodsqlite
)

shared=(-shared -fPIC)
libs=(-ldl)
preload=LD_PRELOAD
if [[ $(uname -s) == Darwin ]]; then shared=(-dynamiclib) libs=() preload=DYLD_INSERT_LIBRARIES; fi
clang -O1 -Wall -Wextra -Werror "${shared[@]}" "-I$work/blood/include" tools/blood-sqlite/checks/A1-trace.c \
    "-L$work/blood/lib" -lbsqlite_v1 "-Wl,-rpath,$work/blood/lib" ${libs[@]+"${libs[@]}"} -o "$work/tracer"
cat > "$work/flip" <<END
#!/bin/sh
export BSQLITE_TRACE='$work/trace' $preload='$work/tracer'
exec '$candidate' "\$@"
END
chmod +x "$work/flip"
# The harness seeds and reads the same files with the reference driver.
(
    cd e2e
    export CGO_ENABLED=0 FLIP_BIN=$work/flip
    tested 29 -run '^Test(AccountsAdminister|AccountsList|Compiled(AccountDeletion|Restore|Recovery|MultiAccount)|JournalBackup|HybridJournalBackup|JournalExportResearch|HarnessJournal)' .
)
(
    source "$work/blood/go.env"
    export A4_REFERENCE=$work/reference A4_CANDIDATE=$candidate A4_TRACE=$work/trace
    named ./tools/blood-sqlite/checks/a4 'TestOperationsRunInTheBloodLibrary TestASignalStopsACopy' -tags bloodsqlite
    # Journeys that passed on another driver would leave no trace.
    : > "$work/empty"
    if A4_TRACE=$work/empty go test -count=1 -tags bloodsqlite -run '^TestOperationsRunInTheBloodLibrary$' ./tools/blood-sqlite/checks/a4 > "$work/log" 2>&1; then
        echo 'An empty trace passes' >&2
        exit 1
    fi
    grep -q 'snapshot: none of 0 such connections' "$work/log"
)
