#!/usr/bin/env bash
# Builds the Blood SQLite library and runs Go tests against it.
#   bash tools/blood-sqlite/test.sh                    all of ./internal/...
#   bash tools/blood-sqlite/test.sh -race ./internal/bloodsqlite
# Needs what build.sh needs, Go and a filled module cache. Offline.
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/../.."
root=$(pwd -P)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
bash tools/blood-sqlite/build.sh "$work"
# shellcheck disable=SC1091
source "$work/go.env"
export GOCACHE=${GOCACHE:-$root/.scratch/blood-sqlite/go-cache} GOFLAGS=-mod=readonly GOPROXY=off GOWORK=off
[[ $# -gt 0 ]] || set -- ./internal/...
go test -count=1 -tags bloodsqlite "$@"
