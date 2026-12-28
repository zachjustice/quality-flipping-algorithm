#!/usr/bin/env bash
# F2 prerequisites (Clang with ThreadSanitizer and S2's pinned Blood archive).
set -euo pipefail
cd "$(dirname "$0")/../../.."
dir=.scratch/blood-sqlite/F4
mkdir -p "$dir"
work=$(mktemp -d "$dir/run.XXXXXXXX")
trap 'rm -rf "$work"' EXIT
src=third_party/bloody-sqlite/src/c
cc -pthread -I"$src" tools/blood-sqlite/checks/F4.c "$src/db_sqlite.c" -lm -o "$work/session"
(cd "$work" && ./session)
# Includes eight simultaneous first opens and the Blood session tests.
bash tools/blood-sqlite/checks/F2.sh
