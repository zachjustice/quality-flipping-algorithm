#!/usr/bin/env bash
# A C compiler. F2 races eight first opens of one file.
set -euo pipefail
cd "$(dirname "$0")/../../.."
dir=.scratch/blood-sqlite/F4
mkdir -p "$dir"
work=$(mktemp -d "$dir/run.XXXXXXXX")
trap 'rm -rf "$work"' EXIT
src=third_party/bloody-sqlite/src/c
cc -pthread -I"$src" tools/blood-sqlite/checks/F4.c "$src/db_sqlite.c" -lm -o "$work/session"
(cd "$work" && ./session)
