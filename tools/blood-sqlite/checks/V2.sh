#!/usr/bin/env bash
# Crashes, power loss, full and failing disks and contention between processes
# of the reference and the Blood build on the same files. No acknowledged write
# may be lost and no part of another may show.
# Needs what build.sh, F4 and S2 need. Offline. Takes about two minutes.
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
    if ! go test -count=1 -v "$@" -run "^(${names// /|})\$" "$package" > "$work/log" 2>&1; then
        grep -vE '^ *(=== |--- PASS)' "$work/log" >&2
        exit 1
    fi
    if grep -E '^ *--- SKIP' "$work/log"; then exit 1; fi
    for name in $names; do
        grep "^--- PASS: $name " "$work/log" || { echo "$name did not pass" >&2; exit 1; }
    done
}
# A session or a restored copy that cannot be put right, on each driver.
restores() {
    named ./internal/journal 'TestSessionsReturnRestoredOrNotAtAll TestARestoredCopyNeedsItsWholeWALCheckpointed' "$@"
}

probe=./tools/blood-sqlite/checks/v1/probe
bash tools/blood-sqlite/build.sh "$work/blood"
(
    export CGO_ENABLED=0
    go vet "$probe"
    go build -o "$work/reference" "$probe"
    restores
)
(
    source "$work/blood/go.env"
    go vet -tags bloodsqlite "$probe" ./tools/blood-sqlite/checks/v2
    go build -tags bloodsqlite -o "$work/candidate" "$probe"
    restores -tags bloodsqlite
)
# Two builds of one driver would pass for two engines.
go version -m "$work/reference" > "$work/reference.txt"
go version -m "$work/candidate" > "$work/candidate.txt"
grep -q 'modernc.org/sqlite' "$work/reference.txt"
grep -q -- '-tags=bloodsqlite' "$work/candidate.txt"
if grep 'modernc.org/sqlite' "$work/candidate.txt"; then echo 'The candidate links the reference driver' >&2; exit 1; fi

shared=(-shared -fPIC -pthread -U_FORTIFY_SOURCE)
if [[ $(uname -s) == Darwin ]]; then shared=(-dynamiclib); fi
"${CC:-cc}" -O1 -Wall -Wextra -Werror "${shared[@]}" tools/blood-sqlite/checks/V2-fault.c -o "$work/fault"

export V2_REFERENCE=$work/reference V2_CANDIDATE=$work/candidate V2_INJECTOR=$work/fault
CGO_ENABLED=0 named ./tools/blood-sqlite/checks/v2 'TestEveryCrashPointKeepsWholeTransactions TestTheCrashCheckNoticesLosses TestAKillInsideACallLeavesTheOthersWorking TestAKilledTransactionLeavesNoTraceAndNoLock TestKilledApplicationsKeepWhatTheyAcknowledged TestAKilledUpgradeIsFinishedByTheNextStart TestARefusedWriteIsReportedAndTakenBack TestAFullDiskInsideATransaction TestAFailedCheckpointKeepsTheWAL TestAFailedReadIsReported TestTheJournalOutlivesAFailingDisk TestTheCollectorOutlivesAFailingDisk TestAFailedRestoreCheckLosesNothing TestALongReaderHoldsBackCheckpoints TestAStaleSnapshotCannotWrite TestAHeldWriteLock TestWritersReadersAndCheckpointsTogether TestSimultaneousStarts TestSimultaneousRecoveries' -tags bloodsqlite
grep ' changes: ' "$work/log"

# An open that meets another process converting the file to WAL.
bash tools/blood-sqlite/checks/F4.sh
