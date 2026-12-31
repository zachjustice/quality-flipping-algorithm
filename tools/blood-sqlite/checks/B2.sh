#!/usr/bin/env bash
# A rebind with an unknown storage class must not leave the slot's old value to
# run. Runs through the versioned ABI on the release library, then the C checks
# of the statement contracts. Needs what build.sh and S2.sh need. Offline.
set -euo pipefail
cd "$(dirname "$0")/../../.."
root=$(pwd -P)
work=$(mktemp -d)
work=$(cd "$work" && pwd -P)
trap 'rm -rf "$work"' EXIT
GOTOOLCHAIN=$(go env GOVERSION)
export GOTOOLCHAIN GOWORK=off GOFLAGS='-mod=readonly -buildvcs=false' GOPROXY=off
export GOCACHE=$root/.scratch/blood-sqlite/go-cache

bash tools/blood-sqlite/build.sh "$work/blood"
(
    source "$work/blood/go.env"
    names='TestUnknownClassUnbindsItsSlot TestUnknownClassKeepsOtherSlots TestUnknownClassStoresNothing TestUnknownClassOutOfPlace'
    go vet -tags bloodsqlite ./tools/blood-sqlite/checks/g1
    go test -count=1 -v -race -tags bloodsqlite -run "^(${names// /|})\$" ./tools/blood-sqlite/checks/g1 2>&1 | tee "$work/log"
    # A renamed test or a skip must not pass for a run.
    if grep -E '^ *--- SKIP' "$work/log"; then exit 1; fi
    for name in $names; do
        grep -q "^--- PASS: $name " "$work/log" || { echo "$name did not pass" >&2; exit 1; }
    done
)

# The rest of the statement and bind contracts. Ends with S2.
bash tools/blood-sqlite/checks/F7.sh
