#!/usr/bin/env bash
# The Blood archive that S2 names, clang with sanitizers, and Go with the module cache
# filled per go.mod. Offline. Run on native macOS arm64 or Linux amd64.
set -euo pipefail
cd "$(dirname "$0")/../../.."
root=$(pwd -P)
case "$(uname -s)" in
    Darwin) ext=dylib; platform=macos-arm64; sha=d480f13c805a11a829297fd5dcc9cb0cef71fbcbbacae87725dd3edaabdbe566 ;;
    *) ext=so; platform=linux-x86_64; sha=0c5e90877eda2a174500dbe02f37b35b0c5e771a7e60919b3eb42cb517fd7e84 ;;
esac
work=$(mktemp -d)
work=$(cd "$work" && pwd -P)
trap 'rm -rf "$work"' EXIT

# The handle table alone, with the C code and SQLite instrumented.
src=$root/third_party/bloody-sqlite/src/c
for sanitizer in thread address,undefined; do
    dir=$work/$sanitizer
    mkdir "$dir"
    flags=(-O1 -g -pthread "-fsanitize=$sanitizer")
    clang "${flags[@]}" -Dmalloc=g1_malloc -Dcalloc=g1_calloc -Dfree=g1_free -c "$src/db_flat.c" -o "$dir/flat.o"
    clang "${flags[@]}" -I"$src" tools/blood-sqlite/checks/G1.c "$dir/flat.o" "$src/db_sqlite.c" -lm -o "$dir/handles"
    (cd "$dir" && TSAN_OPTIONS=halt_on_error=1:exitcode=66 UBSAN_OPTIONS=halt_on_error=1 ./handles)
done

# The shipped library, called from Go through the shipped client header.
archive=$root/.scratch/blood-sqlite/blood-0.0.25-$platform.tar.gz
printf '%s  %s\n' "$sha" "$archive" | shasum -a 256 -c -
mkdir "$work/tool" "$work/release" "$work/probe"
tar -xzf "$archive" -C "$work/tool"
cp -R third_party/bloody-sqlite "$work/driver"
build() (
    cd "$work/driver"
    export HOME=$work/home XDG_CACHE_HOME=$work/home/.cache BLOOD_CACHE_DIR=$work/home/blood
    export BLOOD_TOOLCHAIN=local BLOOD_OFFLINE=1 BLOOD_CPU=generic
    mkdir -p "$HOME"
    "$work/tool/blood" build capi --release --cdylib --emit-header "$work/$1/bsqlite_v1.h" \
        -o "$work/$1/libbsqlite_v1.$ext"
)
build release
capi=$root/third_party/bloody-sqlite/capi
# A difference means the ABI changed. Released signatures need a new version.
diff -u "$capi/bsqlite_v1.h" "$work/release/bsqlite_v1.h"
sed -n 's/^extern .*[ *]\(b[a-z0-9_]*\)(.*/\1/p' "$capi/bsqlite_v1.h" | LC_ALL=C sort > "$work/declared"
[[ $(grep -c '^bsqlite_v1_' "$work/declared") -ge 20 ]]
if [[ $ext == dylib ]]; then
    nm -gU "$work/release/libbsqlite_v1.$ext" | awk '{sub(/^_/, "", $NF); print $NF}'
else
    nm -D --defined-only "$work/release/libbsqlite_v1.$ext" | awk '{print $NF}'
fi | LC_ALL=C sort > "$work/exported"
diff -u "$work/declared" "$work/exported"

# Go does not notice a changed header at an unchanged include path.
mkdir "$work/include"
cp "$capi"/*.h "$work/include/"
GOTOOLCHAIN=$(go env GOVERSION)
export GOTOOLCHAIN GOWORK=off GOFLAGS=-mod=readonly GOPROXY=off CGO_ENABLED=1
export GOCACHE=$root/.scratch/blood-sqlite/go-cache CGO_CFLAGS="-Wall -Werror -I$work/include"
unset LD_LIBRARY_PATH DYLD_LIBRARY_PATH DYLD_FALLBACK_LIBRARY_PATH
run() {
    local dir=$work/$1 tags=$2
    shift 2
    export CGO_LDFLAGS="-L$dir"
    go vet -tags "$tags" ./tools/blood-sqlite/checks/g1
    go test -count=1 -tags "$tags" -ldflags "-extldflags=-Wl,-rpath,$dir" "$@" \
        ./tools/blood-sqlite/checks/g1 2>&1 | tee "$work/log"
    # A renamed test or a skip must not pass for a run.
    if grep -E 'no tests to run|^ *--- SKIP' "$work/log"; then exit 1; fi
}
run release bloodsqlite -race -v
# The regressions of B1, B2 and B3, which have no check of their own.
for name in TestRejectedRunWriteStoresNothing TestRunWriteAfterARejection TestRejectedRunWriteKeepsOtherWork \
    TestRunWriteCompletesAPausedWriteOnce TestEarlyResetKeepsThePausedWrite \
    TestUnknownClassUnbindsItsSlot TestUnknownClassKeepsOtherSlots TestUnknownClassStoresNothing TestUnknownClassOutOfPlace \
    TestStoppedRetryDeliversNothing TestStoppedRetryOfALaterRow TestRetryDeliversTheRowOnce TestStoppedRetryStoresNothing \
    TestStoppedRetryOfAPragma; do
    grep -q "^--- PASS: $name " "$work/log" || { echo "$name did not pass" >&2; exit 1; }
done
cp tools/blood-sqlite/checks/g1/probe.blood "$work/driver/capi/"
build probe
run probe bloodsqlite,g1probe -race -v -run '^TestTrapAfterWork$'
