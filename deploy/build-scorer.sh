#!/usr/bin/env bash
# Build and verify the worker on the target architecture. BLOOD_ARCHIVE may
# point to an offline copy of the same pinned release archive.
set -euo pipefail

[[ $# -eq 1 ]] || { echo "usage: build-scorer.sh OUTPUT" >&2; exit 2; }
repo="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
version=0.0.25
case "$(uname -s)/$(uname -m)" in
  Linux/x86_64)
    platform=linux-x86_64
    verify=(sha256sum -c -)
    sha256=0c5e90877eda2a174500dbe02f37b35b0c5e771a7e60919b3eb42cb517fd7e84
    ;;
  Darwin/arm64)
    platform=macos-arm64
    verify=(shasum -a 256 -c -)
    sha256=d480f13c805a11a829297fd5dcc9cb0cef71fbcbbacae87725dd3edaabdbe566
    ;;
  *) echo "build-scorer: no pinned Blood $version for this platform" >&2; exit 1 ;;
esac

work="$(mktemp -d)"
work="$(cd "$work" && pwd -P)"
trap 'rm -rf "$work"' EXIT
asset="blood-$version-$platform.tar.gz"
if [[ -n "${BLOOD_ARCHIVE:-}" ]]; then
  cp "$BLOOD_ARCHIVE" "$work/$asset"
else
  curl --fail --silent --show-error --location --retry 3 --output "$work/$asset" \
    "https://github.com/anomalyco/blood/releases/download/v$version/$asset"
fi
(
  cd "$work"
  printf '%s  %s\n' "$sha256" "$asset" | "${verify[@]}"
  tar -xzf "$asset"
)

# Target the host CPU baseline, regardless of the runner's instruction set.
(
  cd "$repo/internal/bloodscore/worker"
  export BLOOD_TOOLCHAIN=local BLOOD_OFFLINE=1 BLOOD_CPU=generic
  "$work/blood" test --engine native --release --frozen
  "$work/blood" build --release --frozen -o "$work/flip-score"
  {
    cat NOTICE
    printf '\nGo license\n\n'
    cat GO-LICENSE
    printf '\nBlood %s\n\n' "$version"
    cat "$work/LICENSE" "$work/THIRD-PARTY-NOTICES.md" "$work/UNICODE-LICENSE.txt"
  } > "$work/flip-score.NOTICES"
)
(
  cd "$repo"
  CGO_ENABLED=0 FLIP_BLOOD_SCORER="$work/flip-score" go test -count=1 ./internal/bloodscore
)
mkdir -p "$(dirname "$1")"
install -m 0644 "$work/flip-score.NOTICES" "$1.NOTICES"
install -m 0755 "$work/flip-score" "$1"
