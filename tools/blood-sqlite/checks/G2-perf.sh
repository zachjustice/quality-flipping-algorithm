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
# Timing under emulation proves nothing.
case "$(uname -sm)" in
    'Darwin arm64') ext=dylib; cpu=$(sysctl -n machdep.cpu.brand_string) ;;
    'Linux x86_64')
        ext=so
        cpu=$(sed -n 's/^model name[^:]*: //p' /proc/cpuinfo | head -1)
        if grep -Eqi 'qemu|virtualapple' /proc/cpuinfo; then echo 'Refusing an emulated CPU' >&2; exit 1; fi
        ;;
    *) echo 'Need native macOS arm64 or Linux amd64' >&2; exit 1 ;;
esac
[[ -n "$cpu" ]] || { echo 'Unknown CPU' >&2; exit 1; }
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

{
    date -u +%Y-%m-%dT%H:%M:%SZ
    echo "host: $(uname -srm), $cpu"
    # A Mac on a nearly empty battery took twice as long, for either engine.
    if [[ $ext == dylib ]]; then echo "power: $(pmset -g batt | tr -s '\n\t' '  ')"; fi
    go version
    clang --version | head -1
    echo "reference: $(go list -m modernc.org/sqlite)"
    echo "library: $(shasum -a 256 < "$work/blood/lib/libbsqlite_v1.$ext" | cut -d' ' -f1)"
    echo "source: $(git rev-parse HEAD) and $(git --no-optional-locks status --porcelain | wc -l | tr -d ' ') uncommitted paths"
    echo "command: bash tools/blood-sqlite/checks/G2-perf.sh $suite"
} | tee "$out/host.txt"

# SPEC.md asks for an idle machine. The builds and tests before this load it, so
# wait for them to settle. If other work keeps it busy, nothing measured here
# would count.
cores=$(getconf _NPROCESSORS_ONLN)
load() { LC_ALL=C uptime | sed 's/.*averages*: *//; s/[, ].*//'; }
# Whether the load is below a third of the cores plus $1.
idle() { awk -v l="$(load)" -v c="$cores" -v own="$1" 'BEGIN {exit !(l != "" && l < c / 3 + own)}'; }
settled=
for _ in $(seq 60); do
    if idle 0; then settled=1; break; fi
    sleep 5
done
echo "load at the start: $(load) on $cores cores" | tee -a "$out/host.txt"
if [[ -z "$settled" ]]; then
    echo 'verdict: inconclusive, the machine is not idle. Nothing was measured.' | tee "$out/verdict.txt"
    echo "results: $out"
    exit 1
fi

status=0
"$work/compare" -reference "$work/reference" -candidate "$work/candidate" \
    -suite "$suite" -rounds "$rounds" -out "$out" -scratch "$work/databases" | tee "$out/verdict.txt" || status=$?
echo "load at the end: $(load)" | tee -a "$out/host.txt"
# The benchmark itself keeps one core busy.
if ! idle 1; then
    echo 'verdict: inconclusive, the machine did not stay idle' | tee -a "$out/verdict.txt"
    status=1
fi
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
