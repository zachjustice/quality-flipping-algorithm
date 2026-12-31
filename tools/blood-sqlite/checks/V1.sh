#!/usr/bin/env bash
# The Blood driver does what the reference driver does: the same results, errors
# and files from the same SQL, migrations of every retained schema, Accounts
# that share ids, market data and the whole Go suite.
# Needs what build.sh needs and an unprivileged user. Offline. Takes about five
# minutes.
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
upgrades=$work/upgrades
mkdir -p "$upgrades"/{reference,candidate,candidate-from-reference,reference-from-candidate}

# upgrade RUN FROM [FLAG...] upgrades every golden and keeps the journals. FROM is
# the run whose backups to start from, or empty for journals of its own.
upgrade() {
    local flags=("-keep-golden-upgrades=$upgrades/$1")
    if [[ -n $2 ]]; then flags+=("-golden-backups=$upgrades/$2"); fi
    shift 2
    go test -count=1 -v "$@" -run '^TestUpgradeFromEveryGolden$' ./internal/journal "${flags[@]}" > "$work/log" 2>&1 || { cat "$work/log" >&2; exit 1; }
    grep -c '^    --- PASS: TestUpgradeFromEveryGolden/v' "$work/log"
}
# Every test and subtest, for the comparison of the two runs.
suite() {
    local out=$1
    shift
    if ! go test -count=1 -json "$@" ./internal/... ./cmd/... > "$out"; then
        grep -E '"Action":"(fail|build-fail)"|"Output":".*(FAIL|panic|_test\.go:)' "$out" >&2 || true
        echo "The suite failed: $*" >&2
        exit 1
    fi
}

probe=./tools/blood-sqlite/checks/v1/probe
bash tools/blood-sqlite/build.sh "$work/blood"
(
    export CGO_ENABLED=0
    go vet ./internal/journal "$probe"
    go build -o "$work/reference" "$probe"
    upgrade reference ''
)
(
    source "$work/blood/go.env"
    go vet -tags bloodsqlite ./internal/journal ./tools/blood-sqlite/checks/v1/...
    go build -tags bloodsqlite -o "$work/candidate" "$probe"
    upgrade candidate '' -race -tags bloodsqlite
    upgrade candidate-from-reference reference -race -tags bloodsqlite
)
CGO_ENABLED=0 upgrade reference-from-candidate candidate
CGO_ENABLED=0 suite "$work/reference.json"
(
    source "$work/blood/go.env"
    suite "$work/candidate.json" -tags bloodsqlite
)

export V1_REFERENCE=$work/reference V1_CANDIDATE=$work/candidate V1_UPGRADES=$upgrades
export V1_REFERENCE_SUITE=$work/reference.json V1_CANDIDATE_SUITE=$work/candidate.json
# The comparison itself links no driver.
CGO_ENABLED=0 go test -count=1 -v -tags bloodsqlite ./tools/blood-sqlite/checks/v1 2>&1 | tee "$work/log"
if grep -E '^ *--- SKIP|no tests to run' "$work/log"; then exit 1; fi
for name in TestTheProbesUseDifferentDrivers TestUpgradesFromEveryGoldenMatch TestTheSameStatementsReturnTheSame TestOwnersThatShareIdsStayApart TestTheMarketMatches TestMixedProcessesServeOneAnswerForAKey TestBothSuitesRanAndPassedTheSameTests; do
    grep -q "^--- PASS: $name " "$work/log" || { echo "$name did not pass" >&2; exit 1; }
done
