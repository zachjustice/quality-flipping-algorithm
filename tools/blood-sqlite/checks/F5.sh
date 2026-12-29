#!/usr/bin/env bash
# S2 host prerequisites, a C compiler and the root and e2e Go modules.
set -euo pipefail
cd "$(dirname "$0")/../../.."
dir=.scratch/blood-sqlite/F5
mkdir -p "$dir"
work=$(mktemp -d "$dir/run.XXXXXXXX")
trap 'if [[ -d "$work/locked" ]]; then chmod 700 "$work/locked"; fi; rm -rf "$work"' EXIT
src=third_party/bloody-sqlite/src/c
cc -pthread -I"$src" tools/blood-sqlite/checks/F5.c "$src/db_sqlite.c" -lm -o "$work/modes"
(cd "$work" && ./modes)

# QFA still owns preview staging and the choice of a static market snapshot.
export CGO_ENABLED=0
tests=(TestReadOnlySnapshotRejectsWALChangeDuringCopy TestOpenExistingReadOnlyCreatesNothing)
pattern=$(IFS='|'; echo "${tests[*]}")
go test -count=1 -v ./internal/journal ./internal/datasummary -run "^($pattern)$" | tee "$work/go"
for test in "${tests[@]}"; do
    grep -Fq -- "--- PASS: $test (" "$work/go"
done

# Preview through the public CLI with a committed change still in the WAL.
preview=TestAccountsAdministerPreviewReadsWALWithoutChangingFiles
go build -buildvcs=false -o "$work/bin/flip" ./cmd/flip
FLIP_BIN="$PWD/$work/bin/flip" go -C e2e test -count=1 -v . -run "^$preview$" | tee "$work/preview"
grep -Fq -- "--- PASS: $preview (" "$work/preview"
bash tools/blood-sqlite/checks/S2.sh
