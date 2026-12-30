#!/usr/bin/env bash
# Offline, with the same host prerequisites as S2.
set -euo pipefail
cd "$(dirname "$0")/../../.."
mkdir -p .scratch/blood-sqlite/F8
work=$(mktemp -d .scratch/blood-sqlite/F8/run.XXXXXXXX)
trap 'rm -rf "$work"' EXIT
src=third_party/bloody-sqlite/src/c
# SQLITE_DEBUG adds the engine's own checks, such as statement savepoint order.
for option in -USQLITE_DEBUG -DSQLITE_DEBUG; do
    mkdir "$work/$option"
    cc -O1 -pthread "$option" -I"$src" tools/blood-sqlite/checks/F8.c "$src/db_sqlite.c" -lm -o "$work/lifetime"
    (cd "$work/$option" && ../lifetime)
done
bash tools/blood-sqlite/checks/S2.sh
