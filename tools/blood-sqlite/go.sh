#!/usr/bin/env bash
# Run a root-module Go command with the production SQLite driver.
set -euo pipefail
[[ $# -gt 0 ]] || { echo 'usage: tools/blood-sqlite/go.sh COMMAND [ARGUMENTS...]' >&2; exit 2; }
root=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd -P)
source "$root/tools/blood-sqlite/platform.sh"
dir=$root/.scratch/blood-sqlite/dev
if [[ ! -f $dir/go.env || ! -f $dir/lib/libbsqlite_v1.$ext || ! -f $dir/include/bsqlite_client.h || ! -f $dir/include/bsqlite_v1.h ]]; then
    echo 'Blood SQLite build inputs are missing. Run tools/blood-sqlite/setup.sh.' >&2
    exit 1
fi
source "$dir/go.env"
command=$1
shift
exec go "$command" -tags "$(blood_go_tags)" "$@"
