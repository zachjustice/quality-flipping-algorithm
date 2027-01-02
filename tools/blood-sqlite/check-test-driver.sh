#!/usr/bin/env bash
# Check the actual test build graph, including test-only dependencies.
set -euo pipefail
root=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd -P)
cd "$root"
packages=$(tools/blood-sqlite/go.sh list "$@" -deps -test -f '{{.ImportPath}}' ./internal/... ./cmd/...)
if grep -Eq '^modernc\.org/sqlite([ /]|$)' <<< "$packages"; then
    echo 'Go test binaries must not link modernc.org/sqlite.' >&2
    exit 1
fi
if ! grep -Fxq 'github.com/zachjustice/quality-flipping-algorithm/internal/bloodsqlite' <<< "$packages"; then
    echo 'Go test binaries must include the Blood SQLite driver.' >&2
    exit 1
fi
