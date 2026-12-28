#!/usr/bin/env bash
# Reject an altered toolchain before unpacking, even for an offline build.
set -euo pipefail

script="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/build-scorer.sh"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
cat > "$work/tar" <<'STUB'
#!/bin/sh
touch "$TMPDIR/extracted"
STUB
chmod +x "$work/tar"
printf 'tampered archive\n' > "$work/archive"
if PATH="$work:$PATH" BLOOD_ARCHIVE="$work/archive" TMPDIR="$work" \
    "$script" "$work/flip-score" > "$work/log" 2>&1; then
  echo 'build-scorer: accepted an unverified archive' >&2
  exit 1
fi
grep -q 'FAILED' "$work/log" || { cat "$work/log" >&2; exit 1; }
[[ ! -e "$work/extracted" && ! -e "$work/flip-score" ]] || {
  echo 'build-scorer: used an unverified archive' >&2
  exit 1
}
