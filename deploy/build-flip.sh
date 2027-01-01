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

[[ $# -eq 1 && -n "$1" ]] || { echo "usage: build-flip.sh OUTPUT_DIR" >&2; exit 2; }
root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd -P)"
# shellcheck source=tools/blood-sqlite/platform.sh
source "$root/tools/blood-sqlite/platform.sh"
[[ -n "$platform" ]] || { echo "build-flip: no pinned Blood for this platform" >&2; exit 1; }
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
if [[ -z "${BLOOD_ARCHIVE:-}" ]]; then
  export BLOOD_ARCHIVE="$work/blood.tar.gz"
  curl --fail --silent --show-error --location --retry 3 --output "$BLOOD_ARCHIVE" \
    "https://github.com/anomalyco/blood/releases/download/v0.0.25/blood-0.0.25-$platform.tar.gz"
fi

# build.sh is offline and would keep a Go build cache of its own.
(cd "$root" && go mod download)
GOCACHE="$(go env GOCACHE)"
export GOCACHE
bash "$root/tools/blood-sqlite/build.sh" "$work/build"

mkdir -p "$1/bin" "$1/lib"
install -m 0755 "$work/build/bin/flip" "$1/bin/flip"
install -m 0644 "$work/build/lib/libbsqlite_v1.$ext" "$work/build/lib/NOTICES" "$1/lib/"
{
  echo 'sqlite blood'
  echo "platform $(go env GOOS)-$(go env GOARCH)"
  echo "go $(go env GOVERSION)"
  echo 'blood 0.0.25'
  clang --version | sed -n '1s/^/clang /p'
  "${CC:-cc}" --version | sed -n '1s/^/cc /p'
} > "$1/BUILD"
# The loader must find the library in its final place.
"$1/bin/flip" --help > /dev/null
