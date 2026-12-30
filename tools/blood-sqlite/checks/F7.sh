#!/usr/bin/env bash
# Offline, with the same host prerequisites as S2.
set -euo pipefail
cd "$(dirname "$0")/../../.."
mkdir -p .scratch/blood-sqlite/F7
work=$(mktemp -d .scratch/blood-sqlite/F7/run.XXXXXXXX)
trap 'rm -rf "$work"' EXIT
src=third_party/bloody-sqlite/src/c
cc -O1 -pthread -c "$src/db_sqlite.c" -o "$work/sqlite.o"
for suite in sql values reuse; do
    cc -O1 -pthread -I"$src" "tools/blood-sqlite/checks/F7-$suite.c" "$work/sqlite.o" -lm -o "$work/$suite"
    (cd "$work" && "./$suite")
done
bash tools/blood-sqlite/checks/S2.sh
