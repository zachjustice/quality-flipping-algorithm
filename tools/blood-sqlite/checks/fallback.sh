#!/usr/bin/env bash
# Recovery must work even when P1 fails on the Blood SQLite driver.
set -euo pipefail
cd "$(dirname "$0")/../../.."
out=.scratch/blood-sqlite/rollback
bash tools/blood-sqlite/bundle.sh fallback "$out"
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
tar -xzf "$out/fallback/release.tar.gz" -C "$work"
cd "$work"
mkdir state
printf 'db_path: state/market.db\njournal_path: state/journal.db\n' > config.yaml
bin/flip accounts create-test --count 1 > /dev/null
bin/flip accounts list --json | grep -q user_id
