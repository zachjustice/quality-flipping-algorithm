#!/usr/bin/env bash
# The database/sql driver, then its benchmark against the reference driver.
# Needs what G1.sh needs. The benchmark needs an idle, native machine. Offline.
set -euo pipefail
cd "$(dirname "$0")/../../.."
root=$(pwd -P)
work=$(mktemp -d)
work=$(cd "$work" && pwd -P)
trap 'rm -rf "$work"' EXIT

# The packed calls alone, with the C code and SQLite instrumented.
src=$root/third_party/bloody-sqlite/src/c
for sanitizer in thread address,undefined; do
    dir=$work/$sanitizer
    mkdir "$dir"
    clang -O1 -g -pthread "-fsanitize=$sanitizer" -I"$src" tools/blood-sqlite/checks/G2.c "$src/db_sqlite.c" -lm -o "$dir/batches"
    (cd "$dir" && TSAN_OPTIONS=halt_on_error=1:exitcode=66 UBSAN_OPTIONS=halt_on_error=1 ./batches)
done

GOTOOLCHAIN=$(go env GOVERSION)
export GOTOOLCHAIN GOWORK=off GOFLAGS='-mod=readonly -buildvcs=false' GOPROXY=off
export GOCACHE=$root/.scratch/blood-sqlite/go-cache
# A renamed test or a skip must not pass for a run.
tested() {
    local wanted=$1
    shift
    go test -count=1 -v "$@" 2>&1 | tee "$work/log"
    if grep -E 'no tests to run|^ *--- SKIP|no test files' "$work/log"; then exit 1; fi
    [[ $(grep -c '^--- PASS' "$work/log") -ge $wanted ]] || { echo "Expected at least $wanted tests" >&2; exit 1; }
}

# The reference build needs neither cgo nor Blood.
(
    export CGO_ENABLED=0
    go vet ./cmd/... ./internal/... ./tools/...
    go build -o "$work/flip" ./cmd/flip
    go list -deps ./cmd/... ./internal/... > "$work/deps"
    if grep internal/bloodsqlite "$work/deps"; then exit 1; fi
    tested 5 -run '^TestStmtCache' ./internal/journal
    tested 3 ./tools/blood-sqlite/perf/compare
)

bash tools/blood-sqlite/build.sh "$work/blood"
(
    source "$work/blood/go.env"
    go vet -tags bloodsqlite ./internal/bloodsqlite ./internal/journal ./tools/blood-sqlite/perf/...
    tested 21 -race -tags bloodsqlite ./internal/bloodsqlite
    tested 6 -race -tags bloodsqlite -run '^TestStmtCache' ./internal/journal
    # Without the tag there is no driver to fall back to.
    if go build -o "$work/untagged" ./internal/bloodsqlite 2>"$work/refusal"; then exit 1; fi
    grep -q 'build constraints exclude all Go files' "$work/refusal"
)

bash tools/blood-sqlite/checks/S2.sh

# Keep this last. A failed or unresolved benchmark fails G2.
bash -euo pipefail tools/blood-sqlite/checks/G2-perf.sh
