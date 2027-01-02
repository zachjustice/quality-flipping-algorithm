#!/usr/bin/env bash
# Prepare the native library used by tools/blood-sqlite/go.sh.
set -euo pipefail
root=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd -P)
source "$root/tools/blood-sqlite/platform.sh"
if [[ -z ${BLOOD_ARCHIVE:-} && ! -f $blood_archive ]]; then
    fetch_blood "$staged_archive"
fi
bash "$root/tools/blood-sqlite/build.sh" --library "$root/.scratch/blood-sqlite/dev"
