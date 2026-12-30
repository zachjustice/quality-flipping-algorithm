#!/usr/bin/env bash
# Builds the Blood SQLite library, the flip that uses it, and what Go needs to
# build or test more against it.
#   bash tools/blood-sqlite/build.sh OUTPUT_DIR
#   OUTPUT_DIR/bin/flip    finds ../lib from its own place, so move both together
#   source OUTPUT_DIR/go.env && go test -tags bloodsqlite ./internal/bloodsqlite
# Offline. BLOOD_ARCHIVE names the pinned Blood release if it is not staged in
# .scratch/blood-sqlite (see DECISIONS.md, S2). Needs a C compiler, Go and a
# filled module cache.
set -euo pipefail
[[ $# -eq 1 && -n "$1" ]] || { echo 'usage: build.sh OUTPUT_DIR' >&2; exit 2; }
root=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd -P)
case "$(uname -sm)" in
    'Darwin arm64') ext=dylib; here=@loader_path; platform=macos-arm64; sha=d480f13c805a11a829297fd5dcc9cb0cef71fbcbbacae87725dd3edaabdbe566 ;;
    'Linux x86_64') ext=so; here='$ORIGIN'; platform=linux-x86_64; sha=0c5e90877eda2a174500dbe02f37b35b0c5e771a7e60919b3eb42cb517fd7e84 ;;
    *) echo 'Need Darwin arm64 or Linux amd64' >&2; exit 1 ;;
esac
archive=${BLOOD_ARCHIVE:-$root/.scratch/blood-sqlite/blood-0.0.25-$platform.tar.gz}
mkdir -p "$1"
out=$(cd "$1" && pwd -P)
case "$out" in *[\'\"]*) echo 'OUTPUT_DIR must not contain quotes' >&2; exit 2 ;; esac
# A failed build must not leave earlier output that looks current.
rm -f "$out/go.env" "$out/lib/libbsqlite_v1.$ext" "$out/bin/flip"

# Blood refuses to build inside a Git checkout.
work=$(mktemp -d)
work=$(cd "$work" && pwd -P)
trap 'rm -rf "$work"' EXIT
printf '%s  %s\n' "$sha" "$archive" | shasum -a 256 -c - >&2
mkdir "$work/tool" "$work/home"
tar -xzf "$archive" -C "$work/tool"
cp -R "$root/third_party/bloody-sqlite" "$work/driver"
(
    cd "$work/driver"
    export HOME=$work/home XDG_CACHE_HOME=$work/home/.cache BLOOD_CACHE_DIR=$work/home/blood
    export BLOOD_TOOLCHAIN=local BLOOD_OFFLINE=1 BLOOD_CPU=generic
    "$work/tool/blood" build capi --release --cdylib --emit-header "$work/bsqlite_v1.h" -o "$work/libbsqlite_v1.$ext" >&2
)
# Clients compile against the checked-in header.
diff -u "$root/third_party/bloody-sqlite/capi/bsqlite_v1.h" "$work/bsqlite_v1.h" >&2

mkdir -p "$out/lib" "$out/include"
cp "$root"/third_party/bloody-sqlite/capi/*.h "$out/include/"
cp "$work/libbsqlite_v1.$ext" "$out/lib/"
# Go caches cgo results by flags, not by the headers they find. The define
# makes a changed header a changed flag.
headers=$(cat "$out/include/bsqlite_v1.h" "$out/include/bsqlite_client.h" | shasum -a 256 | cut -c1-16)
cat > "$out/go.env" <<EOF
export CGO_ENABLED=1
export CGO_CFLAGS="-O2 -g '-I$out/include' -DBSQLITE_HEADERS=0x$headers"
export CGO_LDFLAGS="'-L$out/lib' '-Wl,-rpath,$out/lib'"
unset LD_LIBRARY_PATH DYLD_LIBRARY_PATH DYLD_FALLBACK_LIBRARY_PATH
EOF

(
    # shellcheck disable=SC1091
    source "$out/go.env"
    export CGO_LDFLAGS="'-L$out/lib' '-Wl,-rpath,$here/../lib'"
    export GOCACHE=${GOCACHE:-$root/.scratch/blood-sqlite/go-cache} GOFLAGS=${GOFLAGS:--mod=readonly} GOPROXY=off GOWORK=off
    cd "$root"
    go build -trimpath -tags bloodsqlite -o "$out/bin/flip" ./cmd/flip
)
