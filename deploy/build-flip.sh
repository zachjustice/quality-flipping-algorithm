#!/usr/bin/env bash
# Builds the flip that production runs, on the Blood SQLite library, for the
# platform this runs on:
#   OUTPUT_DIR/bin/flip   finds ../lib from its own place, so move both together
#   OUTPUT_DIR/lib/       the library and its notices
#   OUTPUT_DIR/BUILD      names the driver and the compilers
# release.yml ships this build and PR CI runs e2e on it. BLOOD_ARCHIVE may point
# to an offline copy of the pinned compiler, which tools/blood-sqlite/platform.sh
# verifies before it is unpacked. Needs Clang, a C compiler and Go.
set -euo pipefail

[[ $# -ge 1 && -n "$1" ]] || { echo "usage: build-flip.sh OUTPUT_DIR [GO BUILD FLAGS...]" >&2; exit 2; }
out=$1
shift
root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd -P)"
# shellcheck source=tools/blood-sqlite/platform.sh
source "$root/tools/blood-sqlite/platform.sh"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
if [[ -z ${BLOOD_ARCHIVE:-} && ! -f $blood_archive ]]; then
  fetch_blood "$staged_archive" || {
    echo 'Could not fetch the Blood compiler. Run tools/blood-sqlite/setup.sh.' >&2
    exit 1
  }
fi

# build.sh is offline and would keep a Go build cache of its own.
(cd "${FLIP_SOURCE_DIR:-$root}" && go mod download)
GOCACHE="$(go env GOCACHE)"
export GOCACHE
bash "$root/tools/blood-sqlite/build.sh" "$work/build" "$@"

# Benchmarks can build a different revision with this script. A revision
# predating driver selection can accept the tag and still link the Go driver.
modules=$(go version -m "$work/build/bin/flip")
if grep -Eq '^[[:space:]]+dep[[:space:]]+modernc\.org/sqlite([[:space:]]|$)' <<< "$modules"; then
  echo 'build-flip: the requested revision links modernc.org/sqlite. Use a revision with Blood SQLite support.' >&2
  exit 1
fi

mkdir -p "$out/bin" "$out/lib"
install -m 0755 "$work/build/bin/flip" "$out/bin/flip"
install -m 0644 "$work/build/lib/libbsqlite_v1.$ext" "$work/build/lib/NOTICES" "$out/lib/"
{
  echo 'sqlite blood'
  echo "platform $(go env GOOS)-$(go env GOARCH)"
  echo "go $(go env GOVERSION)"
  echo 'blood 0.0.25'
  clang --version | sed -n '1s/^/clang /p'
  "${CC:-cc}" --version | sed -n '1s/^/cc /p'
} > "$out/BUILD"
# The loader must find the library in its final place.
env -u FLIP_CPUPROFILE -u FLIP_MEMPROFILE -u FLIP_MEMSTATS "$out/bin/flip" --help > /dev/null
