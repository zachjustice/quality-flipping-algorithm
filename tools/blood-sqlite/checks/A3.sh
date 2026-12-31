#!/usr/bin/env bash
# The journal's statement cache and the market's loops and scans on either
# driver, the unhardened bulk helpers of the fork, then a benchmark of the loops.
# Needs what build.sh needs. The benchmark needs an idle, native machine. Offline.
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
shared() {
    named ./internal/journal 'TestStmtCacheReusesAStatementOnItsConnection TestStmtCacheKeepsAtMostItsCapacityPerConnection TestStmtCacheRunsAQueryAgainWhileItsRowsAreOpen TestStmtCacheEvictsAStatementInUseOnceItsRowsClose TestStmtCacheReleasesStatementsOfAThrownAwayConnection TestStmtCacheAppliesARepeatedPragma TestStmtCacheFollowsSchemaChanges TestStmtCacheReleasesRowsLeftEarly TestStmtCacheKeepsAFailedWriteUsable TestStmtCacheBoundsAnOpenedJournal' "$@"
    named ./internal/store 'TestLoopsPrepareOnceAndBindEveryValue TestARefusedRowTakesItsWindowBack TestMarketReadsFollowTheKey TestStoppingAScanReleasesItsSnapshot TestAScanStreamsInBoundedMemory TestScanBucketVolumes TestHourlyMetricsForItemsMatchesWholeWindow TestHourlyMetricsRollupMatchesRawOverUnalignedWindows' "$@"
}

(
    export CGO_ENABLED=0
    go vet ./internal/journal ./internal/store ./tools/blood-sqlite/perf/...
    shared
    named ./tools/blood-sqlite/perf/compare 'TestEvaluate TestExitStatus TestStatistics'
)
bash tools/blood-sqlite/build.sh "$work/blood"
(
    source "$work/blood/go.env"
    go vet -tags bloodsqlite ./internal/bloodsqlite ./internal/journal ./internal/store ./tools/blood-sqlite/perf/...
    named ./internal/bloodsqlite 'TestRowsAcrossBatches TestFirstRowComesAlone TestRowsBeforeAnErrorAreDelivered TestNestedAndRecompiledStatements TestArguments TestRequestsAreReleased' -race -tags bloodsqlite
    shared -race -tags bloodsqlite
)

# The fork's bulk helpers ignore failed binds (README F9), so QFA must have no
# way to them. Its only C code is the driver's, which calls SQLite through the
# library alone.
(
    source "$work/blood/go.env"
    go list -deps -tags bloodsqlite -f '{{if and .CgoFiles (not .Standard)}}{{.ImportPath}}{{end}}' ./cmd/... > "$work/cgo"
)
[[ $(sort -u "$work/cgo") == github.com/zachjustice/quality-flipping-algorithm/internal/bloodsqlite ]] || { echo 'Unexpected C code:' >&2; cat "$work/cgo" >&2; exit 1; }
# The library must link without them.
case "$(uname -s)" in Darwin) ext=dylib platform=macos-arm64 ;; *) ext=so platform=linux-x86_64 ;; esac
mkdir "$work/tool"
# build.sh has checked this file.
tar -xzf "${BLOOD_ARCHIVE:-$root/.scratch/blood-sqlite/blood-0.0.25-$platform.tar.gz}" -C "$work/tool"
# Builds the library after taking the named functions out of db_flat.c and
# writes those it still wants to $work/wanted.
link_without() (
    rm -rf "$work/fork"
    cp -R third_party/bloody-sqlite "$work/fork"
    cd "$work/fork"
    for name in "$@"; do
        [[ $(grep -c "^uint32_t $name(" src/c/db_flat.c) -eq 1 ]] || { echo "db_flat.c does not define $name" >&2; exit 1; }
        sed "s/^uint32_t $name(/uint32_t removed_$name(/" src/c/db_flat.c > "$work/flat.c"
        cp "$work/flat.c" src/c/db_flat.c
    done
    export HOME=$work/home XDG_CACHE_HOME=$work/home/.cache BLOOD_CACHE_DIR=$work/home/blood
    export BLOOD_TOOLCHAIN=local BLOOD_OFFLINE=1 BLOOD_CPU=generic
    mkdir -p "$HOME"
    rm -f "$work/without.$ext"
    built=0
    "$work/tool/blood" build capi --release --cdylib -o "$work/without.$ext" > "$work/link" 2>&1 || built=$?
    # A shared library on Linux may link with names left open.
    if [[ $built -eq 0 ]]; then nm -u "$work/without.$ext" > "$work/link"; fi
    { grep -oE 'bsq_[a-z0-9_]+' "$work/link" || true; } | sort -u > "$work/wanted"
    if [[ $built -ne 0 && ! -s "$work/wanted" ]]; then cat "$work/link" >&2; exit 1; fi
)
link_without bsq_run_write
grep -qx bsq_run_write "$work/wanted" || { echo 'The control failed: the library links without bsq_run_write, which it should need' >&2; exit 1; }
link_without bsq_insert_u32 bsq_insert_i64 bsq_insert_text
if [[ -s "$work/wanted" ]]; then
    echo 'The library uses a bulk helper:' >&2
    cat "$work/wanted" >&2
    exit 1
fi
[[ -s "$work/without.$ext" ]]
echo 'The library links without the bulk helpers.'

# Keep this last. A failed or unresolved benchmark fails A3.
bash -euo pipefail tools/blood-sqlite/checks/G2-perf.sh loops
