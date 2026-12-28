#!/bin/bash
# bench/run.sh   Builds and runs the same SQLite workload with bloody_sqlite and bsqlite in a temporary workspace.
set -euo pipefail

here=$(cd "$(dirname "$0")/.." && pwd)
BLOOD="${BLOOD:-blood}"
tmp=$(mktemp -d "${TMPDIR:-/tmp}/bloody-sqlite-bench.XXXXXX")
trap 'rm -rf "$tmp"' EXIT

mkdir -p "$tmp/bloody-sqlite/vendor"
cp "$here/db.blood" "$here/package.blood" "$tmp/bloody-sqlite/"
cp -R "$here/src" "$here/tools" "$tmp/bloody-sqlite/"
cp -R "$here/vendor/sqlite" "$tmp/bloody-sqlite/vendor/"
cp -R "$here/bench/ours" "$tmp/ours"
cp -R "$here/bench/bsqlite" "$tmp/bsqlite_bench"

cat > "$tmp/workspace.blood" <<'EOF'
Workspace {
    members: ["bloody-sqlite", "ours", "bsqlite_bench"]
    toolchain: "0.0.23"
}
EOF

if ! (cd "$tmp" && "$BLOOD" pkg lock) > "$tmp/lock.log" 2>&1; then
    echo "bench/run.sh: bsqlite cannot be fetched (blood pkg lock failed); exiting 3" >&2
    cat "$tmp/lock.log" >&2
    exit 3
fi

now_ns() {
    if command -v python3 > /dev/null 2>&1; then
        python3 -c 'import time; print(time.time_ns())'
    elif command -v perl > /dev/null 2>&1; then
        perl -MTime::HiRes=time -e 'printf "%.0f\n", time()*1e9'
    else
        echo "$(date +%s)000000000"
    fi
}

build_one() {
    local entry=$1 bin=$2 log=$3 start end
    start=$(now_ns)
    if ! (cd "$tmp" && "$BLOOD" build "$entry" -o "$bin") > "$log" 2>&1; then
        echo "bench/run.sh: build failed: $entry" >&2
        cat "$log" >&2
        exit 1
    fi
    end=$(now_ns)
    echo $((end - start))
}

bloody_build_ns=$(build_one ours.main "$tmp/bloody_bin" "$tmp/build_bloody.log")
bsqlite_build_ns=$(build_one bsqlite_bench.main "$tmp/bsqlite_bin" "$tmp/build_bsqlite.log")

run_dir="$tmp/run"
mkdir -p "$run_dir"

clean_db() {
    rm -f "$run_dir/$1" "$run_dir/$1-wal" "$run_dir/$1-shm" "$run_dir/$1-journal"
}

run_one() {
    local label=$1 bin=$2 out=$3 time_log=$4 err_log=$5
    local flag peak
    case $(uname -s) in
        Darwin) flag=-l ;;
        *) flag=-v ;;
    esac
    if ! (cd "$run_dir" && /usr/bin/time "$flag" -o "$time_log" "$bin" > "$out" 2> "$err_log"); then
        echo "bench/run.sh: run failed: $label" >&2
        cat "$out" "$err_log" >&2
        exit 1
    fi
    if [ -s "$err_log" ]; then
        echo "bench/run.sh: $label wrote to stderr:" >&2
        cat "$err_log" >&2
    fi
    if [ "$(uname -s)" = "Darwin" ]; then
        peak=$(awk '/maximum resident set size/ { print $1; exit }' "$time_log")
    else
        peak=$(awk -F: '/Maximum resident set size/ { gsub(/ /, "", $2); print $2 * 1024; exit }' "$time_log")
    fi
    if [ -z "$peak" ]; then
        echo "bench/run.sh: could not read peak memory for $label" >&2
        cat "$time_log" >&2
        exit 1
    fi
    echo "$peak"
}

# A short seed run of the fast program leaves ours.db for bsqlite to cross-read.
clean_db ours.db
run_one "bloody_sqlite seed" "$tmp/bloody_bin" "$tmp/bloody_seed.out" "$tmp/bloody_seed.time" "$tmp/bloody_seed.err" > /dev/null

clean_db bsqlite.db
bsqlite_peak=$(run_one "bsqlite" "$tmp/bsqlite_bin" "$tmp/bsqlite.out" "$tmp/bsqlite.time" "$tmp/bsqlite.err")

clean_db ours.db
bloody_peak=$(run_one "bloody_sqlite" "$tmp/bloody_bin" "$tmp/bloody.out" "$tmp/bloody.time" "$tmp/bloody.err")

extract_checks() {
    grep -E '^(rows|sum_k|sum_n|lookup_sum|group_count|group_rows|group_sum|other_rows)=' "$1"
}

for f in "$tmp/bloody.out" "$tmp/bsqlite.out"; do
    if [ "$(extract_checks "$f" | wc -l | tr -d ' ')" -ne 8 ]; then
        echo "bench/run.sh: missing check values in $f" >&2
        cat "$f" >&2
        exit 1
    fi
done

if ! diff -u <(extract_checks "$tmp/bloody.out") <(extract_checks "$tmp/bsqlite.out") > "$tmp/checks.diff"; then
    echo "bench/run.sh: check values differ" >&2
    cat "$tmp/checks.diff" >&2
    echo "--- bloody_sqlite output ---" >&2
    cat "$tmp/bloody.out" >&2
    echo "--- bsqlite output ---" >&2
    cat "$tmp/bsqlite.out" >&2
    exit 1
fi

if grep -q '^other_rows=-1$' "$tmp/bloody.out" "$tmp/bsqlite.out"; then
    echo "bench/run.sh: a program did not find the other program's file" >&2
    exit 1
fi

bloody_bytes=$(wc -c < "$tmp/bloody_bin" | tr -d ' ')
bsqlite_bytes=$(wc -c < "$tmp/bsqlite_bin" | tr -d ' ')

echo "== bloody_sqlite =="
cat "$tmp/bloody.out"
echo "== bsqlite =="
cat "$tmp/bsqlite.out"
echo "== build, size, memory =="
echo "bloody_build_ns=$bloody_build_ns"
echo "bsqlite_build_ns=$bsqlite_build_ns"
echo "bloody_binary_bytes=$bloody_bytes"
echo "bsqlite_binary_bytes=$bsqlite_bytes"
echo "bloody_peak_rss_bytes=$bloody_peak"
echo "bsqlite_peak_rss_bytes=$bsqlite_peak"
