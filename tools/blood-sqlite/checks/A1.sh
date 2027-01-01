#!/usr/bin/env bash
# The build tag alone selects the SQLite driver of journal.db and market.db.
# Checks both builds of flip, traces every kind of open into the Blood library
# and runs the tests of those opens on each driver.
# Needs what build.sh needs and clang. Offline.
set -euo pipefail
cd "$(dirname "$0")/../../.."
root=$(pwd -P)
work=$(mktemp -d)
work=$(cd "$work" && pwd -P)
trap 'rm -rf "$work"' EXIT
GOTOOLCHAIN=$(go env GOVERSION)
export GOTOOLCHAIN GOWORK=off GOFLAGS='-mod=readonly -buildvcs=false' GOPROXY=off
export GOCACHE=$root/.scratch/blood-sqlite/go-cache
blood=github.com/zachjustice/quality-flipping-algorithm/internal/bloodsqlite
# A skip or a pattern that finds nothing must not pass for a run.
tested() {
    go test -count=1 -v "$@" 2>&1 | tee "$work/log"
    if grep -E 'no tests to run|^ *--- SKIP|no test files' "$work/log"; then exit 1; fi
}
# Connections and the write queue, administration, snapshots, previews and
# migrations, then the CLI over them.
opens() {
    tested "$@" -run '^Test(StmtCache|Readers|CloseDrains|ReplacedSessions|ANoWait|Writers|AWriter|.*WriteLock|Administration|Snapshot|ReadOnly|.*Upgrade|.*Backup|.*Schema|.*Research|CheckReady|Concurrent.*Open)' ./internal/journal
    tested "$@" ./internal/store ./internal/datasummary ./internal/sqlitedriver
    tested "$@" -run '^Test(.*Backup|Restore|.*Delet)' ./cmd/flip
}

# The default stays the reference driver, without cgo.
(
    export CGO_ENABLED=0
    go vet ./cmd/... ./internal/... ./tools/...
    go build -trimpath -o "$work/reference" ./cmd/flip
    go list -deps -test ./cmd/... ./internal/... > "$work/deps"
    grep -qx modernc.org/sqlite "$work/deps"
    if grep -x "$blood" "$work/deps"; then echo 'The reference links Blood' >&2; exit 1; fi
    opens
    # Asking for Blood where it cannot be built must not yield the reference.
    if go build -tags bloodsqlite -o "$work/fallback" ./cmd/flip 2> "$work/refusal"; then
        echo 'The tag was ignored without cgo' >&2
        exit 1
    fi
    grep -q internal/bloodsqlite "$work/refusal"
)

bash tools/blood-sqlite/build.sh "$work/blood"
candidate=$work/blood/bin/flip
go version -m "$candidate" > "$work/settings"
grep -q -- '-tags=bloodsqlite' "$work/settings"
grep -q 'CGO_ENABLED=1' "$work/settings"
if grep 'modernc.org/sqlite' "$work/settings"; then echo 'The candidate links the reference driver' >&2; exit 1; fi
(
    source "$work/blood/go.env"
    # Tests are included, so none of them can pass on the reference driver.
    go list -deps -test -tags bloodsqlite ./cmd/... ./internal/... > "$work/deps"
    grep -qx "$blood" "$work/deps"
    if grep '^modernc\.org/' "$work/deps"; then echo 'The tagged build links the reference driver' >&2; exit 1; fi
    go vet -tags bloodsqlite ./cmd/... ./internal/... ./tools/blood-sqlite/checks/a1

    shared=(-shared -fPIC)
    libs=(-ldl)
    if [[ $(uname -s) == Darwin ]]; then shared=(-dynamiclib) libs=(); fi
    clang -O1 -Wall -Wextra -Werror "${shared[@]}" "-I$work/blood/include" tools/blood-sqlite/checks/A1-trace.c \
        "-L$work/blood/lib" -lbsqlite_v1 "-Wl,-rpath,$work/blood/lib" ${libs[@]+"${libs[@]}"} -o "$work/trace"
    export A1_REFERENCE=$work/reference A1_CANDIDATE=$candidate A1_TRACER=$work/trace
    tested -tags bloodsqlite ./tools/blood-sqlite/checks/a1
    for name in TestEveryOpenPathReachesOnlyTheSelectedDriver TestTheTracerReportsAFaultOutsideGo TestTheCandidateNeedsItsLibrary; do
        grep -q "^--- PASS: $name " "$work/log" || { echo "$name did not pass" >&2; exit 1; }
    done
    opens -race -tags bloodsqlite
)
