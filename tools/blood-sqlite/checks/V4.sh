#!/usr/bin/env bash
# Times the candidate release against the Go fallback, both packed by bundle.sh
# from this checkout, and fails unless the candidate stays inside the budget of
# SPEC.md. Then evaluates the kept results again. See tools/blood-sqlite/perf/README.md.
#   V4.sh           everything, 40 to 60 minutes on an idle machine
#   V4.sh --kept    only the tests of the evaluator and the client, and the kept results
# Needs what bundle.sh needs except npm, 4 GB of free disk space for temporary
# files, and for the timing a native macOS arm64 or Linux amd64 machine. Offline.
# New results stay in .scratch/blood-sqlite/V4/perf-*.
set -euo pipefail
case "${1-}" in '' | --kept) kept=${1-} ;; *) echo 'usage: V4.sh [--kept]' >&2; exit 2 ;; esac
cd "$(dirname "$0")/../../.."
root=$(pwd -P)
work=$(mktemp -d)
work=$(cd "$work" && pwd -P)
trap 'rm -rf "$work"' EXIT
GOTOOLCHAIN=$(go env GOVERSION)
export GOTOOLCHAIN GOWORK=off GOFLAGS='-mod=readonly -trimpath -buildvcs=false' GOPROXY=off
export GOCACHE=$root/.scratch/blood-sqlite/go-cache
client=./tools/blood-sqlite/perf/client

# A budget that cannot fail would prove nothing, nor would a client that hangs
# on a wrong result.
CGO_ENABLED=0 go vet -tags release ./tools/blood-sqlite/perf/...
names='TestEvaluate TestExitStatus TestStatistics TestReleaseRules TestReleaseFacts TestKeptResults TestMixedFailureEndsClient TestFailuresEndTheServer'
CGO_ENABLED=0 go test -count=1 -v -tags release -run "^(${names// /|})\$" ./tools/blood-sqlite/perf/compare "$client" > "$work/log" 2>&1 || { cat "$work/log" >&2; exit 1; }
if grep -E '^ *--- SKIP' "$work/log"; then exit 1; fi
for name in $names; do grep "^--- PASS: $name " "$work/log" || { echo "$name did not pass" >&2; exit 1; }; done

CGO_ENABLED=0 go build -o "$work/compare" ./tools/blood-sqlite/perf/compare
again() {
    local results found=
    for results in tools/blood-sqlite/perf/release/*/; do
        [[ -d $results ]] || break
        found=1
        echo "kept results: $results"
        "$work/compare" -suite release -evaluate "$results" > "$work/again" || { cat "$work/again" >&2; return 1; }
        tail -n 3 "$work/again"
    done
    [[ -n $found ]] || { echo 'No kept results' >&2; return 1; }
}
if [[ -n $kept ]]; then again; exit; fi

# shellcheck source=tools/blood-sqlite/perf/host.sh
source tools/blood-sqlite/perf/host.sh
mkdir "$work/databases" "$work/site" "$work/releases"
mkdir -p "$root/.scratch/blood-sqlite/V4"
out=$(mktemp -d "$root/.scratch/blood-sqlite/V4/perf-$(date +%Y%m%d-%H%M%S)-XXXX")

# The releases as P1 packs them, apart from the website, which nothing here loads.
echo '<!doctype html>' > "$work/site/index.html"
WEB_DIST=$work/site bash tools/blood-sqlite/bundle.sh "$work/bundles" > "$out/build.log" 2>&1 || { cat "$out/build.log" >&2; exit 1; }
for kind in candidate fallback; do
    mkdir "$work/releases/$kind"
    tar -xzf "$work/bundles/$kind/release.tar.gz" -C "$work/releases/$kind"
done
library=$work/releases/candidate/lib/libbsqlite_v1.$ext
# Two builds of one driver would pass for two engines.
go version -m "$work/releases/candidate/bin/flip" > "$work/candidate.txt"
go version -m "$work/releases/fallback/bin/flip" > "$work/fallback.txt"
grep -q 'modernc.org/sqlite' "$work/fallback.txt"
grep -q 'CGO_ENABLED=0' "$work/fallback.txt"
grep -q -- '-tags=bloodsqlite' "$work/candidate.txt"
if grep 'modernc.org/sqlite' "$work/candidate.txt"; then echo 'The candidate links the reference driver' >&2; exit 1; fi

# The clients that call internal/store and internal/journal, built as the flips
# are, and once more with perf/traced in place of internal/sqlitedriver.
traced=()
for file in blood reference traced; do
    traced+=("\"$root/internal/sqlitedriver/$file.go\": \"$root/tools/blood-sqlite/perf/traced/$file.go\"")
done
(IFS=,; echo "{\"Replace\": {${traced[*]}}}") > "$work/overlay.json"
CGO_ENABLED=0 go build -tags release -o "$work/reference" "$client"
CGO_ENABLED=0 go build -tags release -overlay "$work/overlay.json" -o "$work/reference-traced" "$client"
(
    source "$work/bundles/stage/blood/go.env"
    export CGO_LDFLAGS="'-L$work/releases/candidate/lib' '-Wl,-rpath,$work/releases/candidate/lib'"
    go vet -tags bloodsqlite,release ./tools/blood-sqlite/perf/...
    go build -tags bloodsqlite,release -o "$work/candidate" "$client"
    go build -tags bloodsqlite,release -overlay "$work/overlay.json" -o "$work/candidate-traced" "$client"
) 2>&1 | tee -a "$out/build.log"
cc=${CC:-cc}
"$cc" -O2 -DSQLITE_ENABLE_STMT_SCANSTATUS -Ithird_party/bloody-sqlite/src/c tools/blood-sqlite/checks/V4-visits.c -lm -lpthread -o "$work/visits"

describe_host "$library" 'bash tools/blood-sqlite/checks/V4.sh' | tee "$out/host.txt"
for kind in candidate fallback; do echo "$kind: release $(cat "$work/bundles/$kind/RELEASE_ID")"; done | tee -a "$out/host.txt"
status=0
timed "$out" "$work/compare" -suite release -rounds 9 -out "$out" -scratch "$work/databases" \
    -reference "$work/reference" -candidate "$work/candidate" \
    -reference-traced "$work/reference-traced" -candidate-traced "$work/candidate-traced" \
    -reference-flip "$work/releases/fallback/bin/flip" -candidate-flip "$work/releases/candidate/bin/flip" \
    -visits "$work/visits" || status=$?
echo "results: $out"

# Without the library neither candidate program may work. This also shows that the
# timed runs called into it.
mv "$library" "$work/hidden"
refused() {
    if "$@" > /dev/null 2> "$work/refusal"; then echo "$1 ran without the Blood library" >&2; exit 1; fi
    grep -q libbsqlite_v1 "$work/refusal"
}
refused "$work/candidate" -mode stored -workload lookup -dir "$work/databases"
refused "$work/releases/candidate/bin/flip" --help
"$work/releases/fallback/bin/flip" --help > /dev/null
again || status=1
exit "$status"
