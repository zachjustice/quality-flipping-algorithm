#!/usr/bin/env bash
# A row that did not fit must not reach a caller whose request has stopped since.
# Runs through the versioned ABI on the release library, then races the C code
# under sanitizers and repeats the cancellation checks. Needs what build.sh and
# F6.sh need. Offline.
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
    names='TestStoppedRetryDeliversNothing TestStoppedRetryOfALaterRow TestRetryDeliversTheRowOnce TestStoppedRetryStoresNothing TestStoppedRetryOfAPragma'
    go vet -tags bloodsqlite ./tools/blood-sqlite/checks/g1
    go test -count=1 -v -race -tags bloodsqlite -run "^(${names// /|})\$" ./tools/blood-sqlite/checks/g1 2>&1 | tee "$work/log"
    # A renamed test or a skip must not pass for a run.
    if grep -E '^ *--- SKIP' "$work/log"; then exit 1; fi
    for name in $names; do
        grep -q "^--- PASS: $name " "$work/log" || { echo "$name did not pass" >&2; exit 1; }
    done
)

src=$root/third_party/bloody-sqlite/src/c
for sanitizer in thread address,undefined; do
    dir=$work/$sanitizer
    mkdir "$dir"
    clang -O1 -g -pthread "-fsanitize=$sanitizer" -I"$src" tools/blood-sqlite/checks/G2.c "$src/db_sqlite.c" -lm -o "$dir/batches"
    (cd "$dir" && TSAN_OPTIONS=halt_on_error=1:exitcode=66 UBSAN_OPTIONS=halt_on_error=1 ./batches)
done

# The rest of cancellation. Ends with S2.
bash tools/blood-sqlite/checks/F6.sh
