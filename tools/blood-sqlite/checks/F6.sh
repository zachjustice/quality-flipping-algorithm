#!/usr/bin/env bash
# S2 host prerequisites plus clang with the ThreadSanitizer runtime.
set -euo pipefail
cd "$(dirname "$0")/../../.."
dir=.scratch/blood-sqlite/F6
mkdir -p "$dir"
work=$(mktemp -d "$dir/run.XXXXXXXX")
trap 'rm -rf "$work"' EXIT
src=third_party/bloody-sqlite/src/c
clang -O1 -g -pthread -fsanitize=thread -I"$src" tools/blood-sqlite/checks/F6.c \
    "$src/db_sqlite.c" -lm -o "$work/stress"
(cd "$work" && TSAN_OPTIONS=halt_on_error=1:exitcode=66 ./stress)
bash tools/blood-sqlite/checks/F4.sh
