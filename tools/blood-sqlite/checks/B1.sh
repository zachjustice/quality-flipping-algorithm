#!/usr/bin/env bash
# A completion that run_write refuses must not commit the write it was asked to
# finish. Runs through the versioned ABI on the release library, then against
# the C code with SQLite's own assertions. Needs what build.sh and S2.sh need.
# Offline.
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
    names='TestRejectedRunWriteStoresNothing TestRunWriteAfterARejection TestRejectedRunWriteKeepsOtherWork TestRunWriteCompletesAPausedWriteOnce TestEarlyResetKeepsThePausedWrite'
    go vet -tags bloodsqlite ./tools/blood-sqlite/checks/g1
    go test -count=1 -v -race -tags bloodsqlite -run "^(${names// /|})\$" ./tools/blood-sqlite/checks/g1 2>&1 | tee "$work/log"
    # A renamed test or a skip must not pass for a run.
    if grep -E '^ *--- SKIP' "$work/log"; then exit 1; fi
    for name in $names; do
        grep -q "^--- PASS: $name " "$work/log" || { echo "$name did not pass" >&2; exit 1; }
    done
)

# The rest of the statement lifecycle. Ends with S2.
bash tools/blood-sqlite/checks/F8.sh
