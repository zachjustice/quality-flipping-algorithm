#!/usr/bin/env bash
# Times the Blood driver against the reference driver and fails unless it stays
# inside the budget of SPEC.md. Takes about ten minutes.
#   G2-perf.sh          the driver benchmark of SPEC.md, results in .scratch/blood-sqlite/G2/perf-*
#   G2-perf.sh loops    the loops of internal/store, results in .scratch/blood-sqlite/A3/perf-*
# Offline.
set -euo pipefail
case "${1-driver}" in
    driver) suite=driver task=G2 rounds=15 ;;
    loops) suite=loops task=A3 rounds=5 ;;
    *) echo 'usage: G2-perf.sh [driver|loops]' >&2; exit 2 ;;
esac
cd "$(dirname "$0")/../../.."
root=$(pwd -P)
# shellcheck source=tools/blood-sqlite/perf/host.sh
source tools/blood-sqlite/perf/host.sh
work=$(mktemp -d)
work=$(cd "$work" && pwd -P)
trap 'rm -rf "$work"' EXIT
mkdir "$work/databases"
mkdir -p "$root/.scratch/blood-sqlite/$task"
out=$(mktemp -d "$root/.scratch/blood-sqlite/$task/perf-$(date +%Y%m%d-%H%M%S)-XXXX")

GOTOOLCHAIN=$(go env GOVERSION)
export GOTOOLCHAIN GOWORK=off GOFLAGS='-mod=readonly -trimpath -buildvcs=false' GOPROXY=off
export GOCACHE=$root/.scratch/blood-sqlite/go-cache
client=./tools/blood-sqlite/perf/client
CGO_ENABLED=0 go build -o "$work/compare" ./tools/blood-sqlite/perf/compare
CGO_ENABLED=0 go build -o "$work/reference" "$client"
bash tools/blood-sqlite/build.sh "$work/blood"
(
    source "$work/blood/go.env"
    go build -tags bloodsqlite -o "$work/candidate" "$client"
    # The candidate has no other SQLite to fall back to.
    go list -deps -tags bloodsqlite "$client" > "$work/deps"
)
grep -qx github.com/zachjustice/quality-flipping-algorithm/internal/bloodsqlite "$work/deps"
if grep -E '^modernc\.org/' "$work/deps"; then echo 'The candidate links the reference driver' >&2; exit 1; fi
# V4's part of the client. Its pages would count as memory, more so for the reference.
if grep -E '^net/http$|/internal/journal$' "$work/deps"; then echo 'The client links more than these suites use' >&2; exit 1; fi

describe_host "$work/blood/lib/libbsqlite_v1.$ext" "bash tools/blood-sqlite/checks/G2-perf.sh $suite" | tee "$out/host.txt"
status=0
timed "$out" "$work/compare" -reference "$work/reference" -candidate "$work/candidate" \
    -suite "$suite" -rounds "$rounds" -out "$out" -scratch "$work/databases" || status=$?
echo "results: $out"

# Without the library the candidate must not work. This also shows that the
# timed runs called into it.
mv "$work/blood/lib/libbsqlite_v1.$ext" "$work/hidden"
if "$work/candidate" -mode generate -workload lookup -db "$work/databases/none.db" > /dev/null 2>"$work/refusal"; then
    echo 'The candidate ran without the Blood library' >&2
    exit 1
fi
grep -q libbsqlite_v1 "$work/refusal"
exit "$status"
