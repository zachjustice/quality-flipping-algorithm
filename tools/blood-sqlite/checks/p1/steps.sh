#!/usr/bin/env bash
# One step of P1.sh, on the machine or in the container that can run it.
#   steps.sh STEP DIR [PREFIX]
# DIR holds two copies of the sources, first/source and another/place/source.
set -euo pipefail
step=$1 dir=$2 prefix=${3:-}
source=$dir/first/source
builds=("$dir/first" "$dir/another/place")
tests=$dir/tests
# On the host nothing else removes this. The Go caches of a run take 1 GB.
scratch=$(mktemp -d)
scratch=$(cd "$scratch" && pwd -P)
trap 'rm -rf "$scratch"' EXIT

bundle() {
    local build
    for build in "${builds[@]}"; do bash "$build/source/tools/blood-sqlite/bundle.sh" "$1" "$build/out"; done
}

checksums() { if command -v sha256sum > /dev/null; then sha256sum "$@"; else shasum -a 256 "$@"; fi; }

step_blood() { BLOOD_ARCHIVE=$dir/blood.tar.gz bundle blood; }

step_web() { bundle web; }

# The flips, then the test programs, so that the target needs no compiler.
step_go() {
    # Separate caches, or the second build would only repeat what the first found.
    local build
    for build in "${builds[@]}"; do
        GOCACHE=$(mktemp -d "$scratch/cache.XXXXXXXX") bash "$build/source/tools/blood-sqlite/bundle.sh" go "$build/out"
    done
    mkdir "$tests"
    export GOFLAGS='-mod=readonly -buildvcs=false' GOPROXY=off GOWORK=off
    export GOCACHE=$scratch/cache
    cd "$source"
    CGO_ENABLED=0 go test -c -o "$tests/bloodscore" ./internal/bloodscore
    source "$dir/first/out/stage/blood/go.env"
    go vet -tags bloodsqlite ./internal/bloodsqlite ./internal/sqlitedriver ./tools/blood-sqlite/checks/{a1,g1}
    go test -c -tags bloodsqlite -o "$tests/bloodsqlite" ./internal/bloodsqlite
    go test -c -tags bloodsqlite -o "$tests/sqlitedriver" ./internal/sqlitedriver
    go test -c -tags bloodsqlite -o "$tests/a1" ./tools/blood-sqlite/checks/a1
    go test -c -tags bloodsqlite -o "$tests/g1" ./tools/blood-sqlite/checks/g1
    local shared=(-shared -fPIC) libraries=(-ldl)
    if [[ $(go env GOOS) == darwin ]]; then
        shared=(-dynamiclib)
        libraries=("-L$dir/first/out/stage/blood/lib" -lbsqlite_v1
            '-Wl,-rpath,@executable_path/../lib' "-Wl,-rpath,$dir/first/out/stage/blood/lib") # the fallback has none
    fi
    "${CC:-cc}" -O1 -Wall -Wextra -Werror "${shared[@]}" "-I$dir/first/out/stage/blood/include" \
        tools/blood-sqlite/checks/A1-trace.c "${libraries[@]}" -o "$tests/trace"
}

step_pack() {
    bundle pack
    local kind name
    for kind in candidate fallback; do
        for build in "${builds[@]}"; do tar -xOzf "$build/out/$kind/release.tar.gz" SHA256SUMS > "$build/$kind.sums"; done
        diff -u "${builds[0]}/$kind.sums" "${builds[1]}/$kind.sums"
        cmp "${builds[0]}/out/$kind/release.tar.gz" "${builds[1]}/out/$kind/release.tar.gz"
        for name in bin/flip-score bin/flip-score.NOTICES bin/flip.NOTICES; do grep -q "  $name\$" "${builds[0]}/$kind.sums"; done
    done
    grep -q '  lib/NOTICES$' "${builds[0]}/candidate.sums"
    # Else one would be installed as a retry of the other, which keeps its flip.
    if cmp -s "${builds[0]}/out/candidate/RELEASE_ID" "${builds[0]}/out/fallback/RELEASE_ID"; then exit 1; fi
    echo 'Two builds of each release are the same.'
}

# What the files ask of the host. Only for Linux bundles.
step_inspect() {
    local file newest extra
    for kind in candidate fallback; do
        mkdir "$scratch/$kind"
        tar -xzf "$dir/first/out/$kind/release.tar.gz" -C "$scratch/$kind"
    done
    local flip=$scratch/candidate/bin/flip library=$scratch/candidate/lib/libbsqlite_v1.so
    needed() { readelf -dW "$1" | sed -n 's/.*(NEEDED).*\[\(.*\)\]/\1/p'; }

    needed "$flip" | tee "$scratch/needed"
    [[ $(grep -cx 'libbsqlite_v1.so' "$scratch/needed") == 1 ]]
    readelf -dW "$flip" | sed -n -E 's/.*\((RPATH|RUNPATH)\).*\[(.*)\]/\2/p' > "$scratch/search"
    diff -u <(echo '$ORIGIN/../lib') "$scratch/search"
    for file in "$flip" "$library" "$scratch/candidate/bin/flip-score"; do
        readelf -hW "$file" | grep -q 'X86-64'
        # Everything else is part of glibc, which Ubuntu 24.04 has at 2.39.
        extra=$(needed "$file" | grep -vxE 'libbsqlite_v1\.so|lib(c|m)\.so\.6|lib(pthread|dl)\.so\.[0-9]+|ld-linux-x86-64\.so\.2' || true)
        [[ -z $extra ]] || { echo "$file needs $extra" >&2; exit 1; }
        newest=$(readelf -VW "$file" | grep -oE 'GLIBC_[0-9.]+' | sort -Vu | tail -n 1)
        echo "$(basename "$file") needs $newest"
        [[ -n $newest && $(printf '%s\nGLIBC_2.39\n' "$newest" | sort -V | tail -n 1) == GLIBC_2.39 ]]
        readelf -nW "$file" > "$scratch/notes"
        if grep -E 'x86-64-v[2-4]' "$scratch/notes"; then echo "$file needs a newer CPU" >&2; exit 1; fi
    done
    sed -n 's/^extern .*[ *]\(b[a-z0-9_]*\)(.*/\1/p' "$source/third_party/bloody-sqlite/capi/bsqlite_v1.h" | LC_ALL=C sort > "$scratch/declared"
    [[ $(grep -c '^bsqlite_v1_' "$scratch/declared") -ge 20 ]]
    readelf --dyn-syms -W "$library" | awk '$1 ~ /^[0-9]+:$/ && $5 != "LOCAL" && $7 != "UND" {sub(/@.*/, "", $8); print $8}' | LC_ALL=C sort > "$scratch/exported"
    diff -u "$scratch/declared" "$scratch/exported"

    # The fallback asks nothing of the host, as today.
    readelf -lW "$scratch/fallback/bin/flip" > "$scratch/segments"
    if grep -E 'INTERP|DYNAMIC' "$scratch/segments"; then echo 'The fallback is not static' >&2; exit 1; fi
    go version -m "$scratch/fallback/bin/flip" > "$scratch/fallback.txt"
    go version -m "$flip" > "$scratch/candidate.txt"
    grep -q 'CGO_ENABLED=0' "$scratch/fallback.txt"
    grep -q 'modernc.org/sqlite' "$scratch/fallback.txt"
    grep -q -- '-tags=bloodsqlite,netgo,osusergo' "$scratch/candidate.txt"
    if grep 'modernc.org/sqlite' "$scratch/candidate.txt"; then echo 'The candidate links the reference driver' >&2; exit 1; fi
    for name in candidate fallback; do grep -q 'GOAMD64=v1' "$scratch/$name.txt"; done
}

step_install() {
    local kind id
    mkdir -p "$prefix/releases"
    for kind in candidate fallback; do
        id=$(cat "$dir/first/out/$kind/RELEASE_ID")
        mkdir "$prefix/releases/$id"
        tar -xzf "$dir/first/out/$kind/release.tar.gz" -C "$prefix/releases/$id" --no-same-owner
        (cd "$prefix/releases/$id" && checksums -c SHA256SUMS > /dev/null)
        # Services reach a release through a link, as through /opt/flip.
        ln -s "releases/$id" "$prefix/$kind"
    done
    # The checksums must notice a library of another build.
    cp -R "$prefix/candidate/" "$prefix/damaged"
    printf x >> "$(echo "$prefix"/damaged/lib/libbsqlite_v1.*)"
    if (cd "$prefix/damaged" && checksums -c SHA256SUMS > /dev/null 2>&1); then echo 'A changed library passes' >&2; exit 1; fi
    rm -rf "$prefix/damaged"
    chmod -R a-w "$prefix/releases"
}

# Runs a compiled test in the directory of its package. The named tests must be
# among those that passed, and none may be skipped.
tested() {
    local names=$1 program=$2 package=$3 name
    shift 3
    if ! (cd "$source/$package" && ${EMULATED:+"$EMULATOR"} "$tests/$program" -test.v -test.timeout 20m "$@") > "$scratch/log" 2>&1; then
        cat "$scratch/log" >&2
        exit 1
    fi
    if grep -E '^ *--- SKIP' "$scratch/log"; then exit 1; fi
    grep '^--- PASS' "$scratch/log"
    for name in $names; do
        grep -q "^--- PASS: $name " "$scratch/log" || { echo "$name of $package did not pass" >&2; exit 1; }
    done
}

step_run() {
    if touch "$prefix/candidate/bin/written" 2> /dev/null; then echo 'The release is writable' >&2; exit 1; fi
    # Go's garbage collector and preemption signals crash under Docker's amd64
    # emulation (DECISIONS.md, S1). Neither is under test.
    if [[ -n ${EMULATED:-} ]]; then
        export GOGC=off GODEBUG=asyncpreemptoff=1
        # Docker's own QEMU 7.0.0 crashes at random with either flip, so every flip
        # and test runs on the staged one (DECISIONS.md, END).
        export A1_EMULATOR=$EMULATOR
        "$EMULATOR" --version | sed -n 1p
        # Whether a crash without a word can be one of the program.
        ("$EMULATOR" "$BASH" -c 'kill -SEGV $$' || true) > "$scratch/killed" 2>&1
        if grep -q 'uncaught target signal' "$scratch/killed"; then
            echo 'The emulator reports a program that a signal ends. A silent crash is its own.'
        else
            echo 'The emulator does not report a program that a signal ends. A silent crash can be of either.'
        fi
    fi

    # The packaged library goes before the one the tests were linked with.
    (
        export LD_LIBRARY_PATH=$prefix/candidate/lib DYLD_LIBRARY_PATH=$prefix/candidate/lib
        tested 'TestTransactions TestCancellation TestTrap TestConcurrentUse' bloodsqlite internal/bloodsqlite
        tested TestABuildRegistersOneDriver sqlitedriver internal/sqlitedriver
        # Threads that end after a trap or an error, and traps beside working calls.
        names='TestTraps TestThreadTransitions TestUnlockedGoroutines'
        tested "$names" g1 tools/blood-sqlite/checks/g1 -test.run "^(${names// /|})\$"
    )
    # Every command that opens a database, traced. Then without the library.
    A1_REFERENCE=$prefix/fallback/bin/flip A1_CANDIDATE=$prefix/candidate/bin/flip A1_TRACER=$tests/trace \
        tested 'TestEveryOpenPathReachesOnlyTheSelectedDriver TestTheTracerReportsAFaultOutsideGo TestTheCandidateNeedsItsLibrary' \
        a1 tools/blood-sqlite/checks/a1
    # The rest of deploy/build-scorer.sh.
    cmp "$prefix/fallback/bin/flip-score" "$prefix/candidate/bin/flip-score"
    FLIP_BLOOD_SCORER=$prefix/candidate/bin/flip-score tested 'TestBloodGenerationMatchesGo TestBloodLargeSparseMarket TestBloodMatchesHostAtQuantileTie' bloodscore internal/bloodscore -test.run '^TestBlood'

    [[ -n ${EMULATOR:-} ]] || { echo 'NOT RUN: the baseline CPU'; return; }
    # The first amd64 CPU, without SSE4 or AVX. The fallback reads the result.
    mkdir "$scratch/site" "$scratch/site/state"
    printf 'db_path: state/market.db\njournal_path: state/journal.db\n' > "$scratch/site/config.yaml"
    cd "$scratch/site"
    "$EMULATOR" -cpu qemu64 "$prefix/candidate/bin/flip" accounts create-test --count 1 > "$scratch/created"
    "$EMULATOR" -cpu qemu64 "$prefix/candidate/bin/flip" accounts list --json > "$scratch/candidate.json"
    "$EMULATOR" -cpu qemu64 "$prefix/fallback/bin/flip" accounts list --json > "$scratch/fallback.json"
    grep -q user_id "$scratch/candidate.json"
    cmp "$scratch/candidate.json" "$scratch/fallback.json"
    echo 'The candidate works on the baseline CPU.'
}

"step_$step"
