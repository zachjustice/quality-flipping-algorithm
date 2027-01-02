#!/usr/bin/env bash
# Builds the Blood SQLite library, the flip that uses it, and what Go needs to
# build or test more against it.
#   bash tools/blood-sqlite/build.sh OUTPUT_DIR
#   OUTPUT_DIR/bin/flip    finds ../lib from its own place, so move both together
#   source OUTPUT_DIR/go.env && go test -tags bloodsqlite ./internal/bloodsqlite
# --library or --flip before OUTPUT_DIR does only that half, for a flip that is
# compiled on another machine than its library. bundle.sh packs releases.
# Offline. BLOOD_ARCHIVE names the pinned Blood release if it is not staged in
# .scratch/blood-sqlite or installed by the worker image. Needs Clang, Go
# and a filled module cache. For local setup use tools/blood-sqlite/setup.sh.
set -euo pipefail
part=all
case ${1:-} in --library | --flip) part=${1#--}; shift ;; esac
[[ $# -ge 1 && -n "$1" ]] || { echo 'usage: build.sh [--library|--flip] OUTPUT_DIR [GO BUILD FLAGS...]' >&2; exit 2; }
root=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd -P)
source_dir=${FLIP_SOURCE_DIR:-$root}
# shellcheck source=tools/blood-sqlite/platform.sh
source "$root/tools/blood-sqlite/platform.sh"
mkdir -p "$1"
out=$(cd "$1" && pwd -P)
shift
case "$out" in *[\'\"]*) echo 'OUTPUT_DIR must not contain quotes' >&2; exit 2 ;; esac
# A failed build must not leave earlier output that looks current.
rm -f "$out/bin/flip"

if [[ $part != flip ]]; then
    command -v clang >/dev/null || { echo 'Missing Clang. Install Clang and run tools/blood-sqlite/setup.sh.' >&2; exit 1; }
    rm -f "$out/go.env" "$out/lib/libbsqlite_v1.$ext" "$out/lib/NOTICES"
    # Blood refuses to build inside a Git checkout.
    work=$(mktemp -d)
    work=$(cd "$work" && pwd -P)
    trap 'rm -rf "$work"' EXIT
    unpack_blood "$work"
    cp -R "$source_dir/third_party/bloody-sqlite" "$work/driver"
    (
        isolate_blood "$work"
        cd "$work/driver"
        "${blood[@]}" build capi --release --cdylib --emit-header "$work/bsqlite_v1.h" -o "$work/libbsqlite_v1.$ext" >&2
    )
    # Clients compile against the checked-in header.
    diff -u "$source_dir/third_party/bloody-sqlite/capi/bsqlite_v1.h" "$work/bsqlite_v1.h" >&2

    mkdir -p "$out/lib" "$out/include"
    cp "$source_dir"/third_party/bloody-sqlite/capi/*.h "$out/include/"
    cp "$work/libbsqlite_v1.$ext" "$out/lib/"
    {
        printf 'libbsqlite_v1\n\nA changed copy of github.com/cajasmota/bloody-sqlite\n\n'
        cat "$work/driver/LICENSE"
        printf '\nSQLite, in the public domain\n\n'
        sed -n '1,/never taking more than you give/s/^\*\* *//p' "$work/driver/vendor/sqlite/sqlite3.h"
        printf '\nBlood 0.0.25\n\n'
        cat "$work/tool/LICENSE" "$work/tool/THIRD-PARTY-NOTICES.md" "$work/tool/UNICODE-LICENSE.txt"
    } > "$work/NOTICES"
    grep -q 'never taking more than you give' "$work/NOTICES"
    cp "$work/NOTICES" "$out/lib/NOTICES"
    # Go's cache tracks cgo flags but misses changes to external headers and
    # shared libraries replaced in place.
    native=$(cat "$out/include/bsqlite_v1.h" "$out/include/bsqlite_client.h" \
        "$out/lib/libbsqlite_v1.$ext" | shasum -a 256 | cut -c1-16)
    # Resolve relative to this file when sourced so Clove can copy the library
    # from its golden image and use it from the clone's own path.
    cat > "$out/go.env" <<END
blood_go_dir=\$(cd "\$(dirname "\${BASH_SOURCE[0]}")" && pwd -P)
export CGO_ENABLED=1
export CGO_CFLAGS="-O2 -g '-I\$blood_go_dir/include' -DBSQLITE_NATIVE=0x$native"
export CGO_LDFLAGS="'-L\$blood_go_dir/lib' '-Wl,-rpath,\$blood_go_dir/lib'"
unset blood_go_dir
unset LD_LIBRARY_PATH DYLD_LIBRARY_PATH DYLD_FALLBACK_LIBRARY_PATH
END
fi

if [[ $part != library ]]; then
    [[ -f $out/lib/libbsqlite_v1.$ext && -f $out/go.env ]] || {
        echo "Missing Blood SQLite library or go.env in $out. Run tools/blood-sqlite/setup.sh or rebuild this directory with build.sh --library." >&2
        exit 1
    }
    # shellcheck disable=SC1091
    source "$out/go.env"
    export CGO_LDFLAGS="'-L$out/lib' '-Wl,-rpath,$here/../lib'"
    # Debug information and the build ID would hold OUTPUT_DIR.
    export CGO_CFLAGS=${CGO_CFLAGS/ -g / }
    export GOCACHE=${GOCACHE:-$root/.scratch/blood-sqlite/go-cache} GOFLAGS=${GOFLAGS:--mod=readonly} GOPROXY=off GOWORK=off
    cd "$source_dir"
    go build "$@" -trimpath -ldflags=-buildid= -tags "$(blood_go_tags)" -o "$out/bin/flip" ./cmd/flip
fi
