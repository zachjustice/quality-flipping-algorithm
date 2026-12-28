#!/usr/bin/env bash
# S2 host prerequisites, a C compiler and the repo's Go toolchain and modules.
set -euo pipefail
cd "$(dirname "$0")/../../.."
dir=.scratch/blood-sqlite/F3
mkdir -p "$dir"
work=$(mktemp -d "$dir/run.XXXXXXXX")
trap 'rm -rf "$work"' EXIT
src=third_party/bloody-sqlite/src/c
cc -pthread -I"$src" tools/blood-sqlite/checks/F3.c "$src/db_sqlite.c" -lm -o "$work/errors"
(cd "$work" && ./errors)
tests=(TestBusyErrorClassifiesOnlyLockCodes TestRegisterStorageFailureIsTypedAndRedacted
       TestUpdateDisplayNameStorageFailureIsTypedAndRedacted)
pattern=$(IFS='|'; echo "${tests[*]}")
CGO_ENABLED=0 go test -count=1 -v ./internal/journal -run "^($pattern)$" | tee "$work/journal"
for test in "${tests[@]}"; do
    grep -Fq -- "--- PASS: $test (" "$work/journal"
done
bash tools/blood-sqlite/checks/S2.sh
