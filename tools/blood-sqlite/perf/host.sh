# shellcheck shell=bash disable=SC2034
# Sourced by the benchmarks. Refuses a host whose timings prove nothing, and
# waits for an idle one as SPEC.md asks. Sets ext, the suffix of a shared library.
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

# describe_host LIBRARY COMMAND
describe_host() {
    date -u +%Y-%m-%dT%H:%M:%SZ
    echo "host: $(uname -srm), $cpu"
    # A Mac on a nearly empty battery took twice as long, for either engine.
    if [[ $ext == dylib ]]; then echo "power: $(pmset -g batt | tr -s '\n\t' '  ')"; fi
    # Storage stalls, which the journal workload feels, were more frequent on a full disk.
    echo "disk: $(df -Pk . | awk 'NR == 2 {printf "%.0f GB free, %s used", $4 / 1048576, $5}')"
    go version
    clang --version | head -1
    echo "reference: $(go list -m modernc.org/sqlite)"
    echo "library: $(shasum -a 256 < "$1" | cut -d' ' -f1)"
    echo "source: $(git rev-parse HEAD) and $(git --no-optional-locks status --porcelain | wc -l | tr -d ' ') uncommitted paths"
    echo "command: $2"
}

cores=$(getconf _NPROCESSORS_ONLN)
load() { LC_ALL=C uptime | sed 's/.*averages*: *//; s/[, ].*//'; }
# Whether the load is below a third of the cores plus $1.
idle() { awk -v l="$(load)" -v c="$cores" -v own="$1" 'BEGIN {exit !(l != "" && l < c / 3 + own)}'; }

# timed OUT COMMAND... runs a benchmark on an idle machine, with its output in
# OUT/verdict.txt, and returns its status. The builds and tests before it load the
# machine, so it waits for them to settle. If other work keeps the machine busy,
# nothing measured here would count.
timed() {
    local out=$1 settled= status=0
    shift
    for _ in $(seq 60); do
        if idle 0; then settled=1; break; fi
        sleep 5
    done
    echo "load at the start: $(load) on $cores cores" | tee -a "$out/host.txt"
    if [[ -z "$settled" ]]; then
        echo 'verdict: inconclusive, the machine is not idle. Nothing was measured.' | tee "$out/verdict.txt"
        return 1
    fi
    "$@" | tee "$out/verdict.txt" || status=$?
    echo "load at the end: $(load)" | tee -a "$out/host.txt"
    # The benchmark itself keeps one core busy.
    if ! idle 1; then
        echo 'verdict: inconclusive, the machine did not stay idle' | tee -a "$out/verdict.txt"
        status=1
    fi
    return "$status"
}
