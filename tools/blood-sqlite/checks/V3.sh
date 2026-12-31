#!/usr/bin/env bash
# Backup, restore, account deletion and the research export with the reference
# and the Blood flip on the same journals: the same files, reports and refusals,
# and nothing private where it must not be.
# Needs what build.sh needs and an unprivileged user. Offline. Takes about 90
# seconds.
set -euo pipefail
cd "$(dirname "$0")/../../.."
root=$(pwd -P)
umask 022 # so that a private file is private because flip made it so
work=$(mktemp -d)
work=$(cd "$work" && pwd -P)
trap 'rm -rf "$work"' EXIT
GOTOOLCHAIN=$(go env GOVERSION)
export GOTOOLCHAIN GOWORK=off GOFLAGS='-mod=readonly -buildvcs=false' GOPROXY=off
export GOCACHE=$root/.scratch/blood-sqlite/go-cache

# Runs exactly the named tests of a package. One that was renamed, skipped or
# left out must not pass for a run. Flags follow the package, since go test reads
# no package after a flag of the test itself.
named() {
    local package=$1 names=$2 name
    shift 2
    if ! go test -count=1 -v -run "^(${names// /|})\$" "$package" "$@" > "$work/log" 2>&1; then
        grep -vE '^ *(=== |--- PASS)' "$work/log" >&2
        exit 1
    fi
    if grep -E '^ *--- SKIP' "$work/log"; then exit 1; fi
    for name in $names; do
        grep "^--- PASS: $name " "$work/log" || { echo "$name did not pass" >&2; exit 1; }
    done
}
# What one process does to itself: upgrades that race, copies that fail their
# check and are kept or removed, exports that fail half way.
operations() {
    named ./internal/journal 'TestSnapshotDuringConcurrentWritesIsAConsistentPrefix TestSnapshotRefusesAMissingJournalWithoutCreatingOne TestASnapshotHoldsTheWALWhateverItsPath TestDamagedCopiesFailTheirCheck TestConcurrentOpensOfAnOlderJournalUpgradeItOnce TestBackupOfAJournalUpgradedMeanwhileIsDiscardedNotAnError TestARestoredCopyNeedsItsWholeWALCheckpointed TestCheckRestoredCopyRequiresIntegrityForeignKeysAndCurrentSchema TestEraseAccountFailureLeavesTheJournalUnchanged TestRestoreRefusesItselfAsEvidenceAndRollsBackRecoveryFailure TestAFailedResearchExportLeavesNothingOpen' "$@"
}

probe=./tools/blood-sqlite/checks/v1/probe
bash tools/blood-sqlite/build.sh "$work/blood"
mkdir -p "$work/reference" "$work/upgrades"
(
    export CGO_ENABLED=0
    go vet "$probe"
    go build -trimpath -o "$work/reference/flip" ./cmd/flip
    go build -trimpath -o "$work/reference/probe" "$probe"
    operations
    # Leaves a backup of a populated journal of every older version.
    named ./internal/journal TestUpgradeFromEveryGolden "-keep-golden-upgrades=$work/upgrades"
)
(
    source "$work/blood/go.env"
    go vet -tags bloodsqlite "$probe" ./tools/blood-sqlite/checks/v3
    go build -trimpath -tags bloodsqlite -o "$work/blood/bin/probe" "$probe"
    operations -tags bloodsqlite
)
# Two builds of one driver would pass for two engines.
for name in flip probe; do
    go version -m "$work/reference/$name" > "$work/reference.txt"
    go version -m "$work/blood/bin/$name" > "$work/candidate.txt"
    grep -q 'modernc.org/sqlite' "$work/reference.txt"
    grep -q -- '-tags=bloodsqlite' "$work/candidate.txt"
    if grep 'modernc.org/sqlite' "$work/candidate.txt"; then echo "The candidate $name links the reference driver" >&2; exit 1; fi
done

export V3_REFERENCE=$work/reference V3_CANDIDATE=$work/blood/bin V3_UPGRADES=$work/upgrades
source "$work/blood/go.env"
named ./tools/blood-sqlite/checks/v3 'TestDeletionRemovesOneAccountAndNothingElse TestBackupsRestoreOnEitherBuild TestOldBackupsRestoreOnEitherBuild TestDeletedPagesAreTreatedAlike TestExportsKeepTheRecordsAndNobodysIdentity TestRefusalsMatch TestABackupDuringWritesIsAPrefix TestOperationsWhileAnotherProcessHoldsTheJournal' -tags bloodsqlite
