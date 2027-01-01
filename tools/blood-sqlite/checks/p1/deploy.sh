#!/usr/bin/env bash
# Rehearses docs/blood-sqlite-release.md: the unchanged deploy-release.sh
# installs the packed candidate, then the fallback over it, and takes an
# unhealthy candidate back by itself. Then the manual rollback of that document is
# run as it is written there, with the paths of the scratch host. The host is a scratch directory, and its
# services, Caddy and SQLite shell are stubs. The releases are real, but their
# programs are not started here.
#   deploy.sh BUNDLE_OUTPUT
set -euo pipefail
output=$1
root=$(cd "$(dirname "$0")/../../../.." && pwd -P)
deploy=$root/deploy
work=$(mktemp -d)
work=$(cd "$work" && pwd -P)
trap 'rm -rf "$work"' EXIT
host=$work/host
mkdir -p "$work/bin" "$host"/{releases,run,tmp,data,units,sysusers,tmpfiles,root/var/lib/flip}

stub() { { echo '#!/usr/bin/env bash'; cat; } > "$work/bin/$1"; chmod +x "$work/bin/$1"; }
stub systemctl <<'END'
echo "$* @$(basename "$(readlink "$FLIP_DEPLOY_CURRENT")")" >> "$CALLS"
case $1 in is-active) echo inactive; exit 3 ;; is-enabled) echo disabled; exit 1 ;; esac
END
stub curl <<'END'
if [[ $(basename "$(readlink "$FLIP_DEPLOY_CURRENT")") == "${UNHEALTHY:-}" ]]; then printf 503; else printf 200; fi
END
stub caddy <<'END'
if [[ $1 == version ]]; then echo "v$PINNED"; fi
END
stub sqlite3 <<< 'echo 59'
for name in runuser systemd-analyze systemd-sysusers systemd-tmpfiles chown; do stub "$name" <<< 'exit 0'; done

printf 'FLIP_WEB_ORIGIN=https://flip.example.com\n' > "$host/web.env"
printf 'FLIP_HOST=flip.example.com\n' > "$host/caddy.env"
cp "$deploy/Caddyfile" "$host/Caddyfile"
cp "$deploy"/systemd/* "$host/units/"
: > "$host/data/journal.db"
# A release as production runs it today, named by its commit.
serving=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
mkdir "$host/releases/$serving"
tar -xzf "$output/fallback/release.tar.gz" -C "$host/releases/$serving"
ln -s "$host/releases/$serving" "$host/flip"
PINNED=$(sed -n 's/^CADDY_VERSION=//p' "$deploy/validate-caddy.sh")
export PINNED CALLS=$work/calls PATH=$work/bin:$PATH
export FLIP_DEPLOY_RELEASES=$host/releases FLIP_DEPLOY_CURRENT=$host/flip FLIP_DEPLOY_LOCK=$host/run/lock \
    FLIP_DEPLOY_WEB_ENV=$host/web.env FLIP_DEPLOY_JOURNAL=$host/data/journal.db FLIP_DEPLOY_CADDY=$work/bin/caddy \
    FLIP_DEPLOY_CADDY_ENV=$host/caddy.env FLIP_DEPLOY_CADDYFILE=$host/Caddyfile FLIP_DEPLOY_UNIT_DIR=$host/units \
    FLIP_DEPLOY_SYSUSERS_DIR=$host/sysusers FLIP_DEPLOY_TMPFILES_DIR=$host/tmpfiles FLIP_DEPLOY_UNIT_ROOT=$host/root \
    FLIP_DEPLOY_HEALTH_TIMEOUT=1 FLIP_DEPLOY_HEALTH_INTERVAL=0.1 FLIP_DEPLOY_GENERATION_TIMEOUT=1

install_release() {
    local upload
    upload=$(mktemp -d "$host/tmp/flip-deploy.XXXXXXXX")
    cp "$output/$1/release.tar.gz" "$deploy/deploy-release.sh" "$upload/"
    : > "$CALLS"
    bash "$upload/deploy-release.sh" "$upload" "$(cat "$output/$1/RELEASE_ID")" > "$work/log" 2>&1
}
# The serving release must be the whole of the packed one. The deploy gives the
# units their own generation directory, so those differ.
serves() {
    [[ $(basename "$(readlink "$host/flip")") == "$(cat "$output/$1/RELEASE_ID")" ]]
    rm -rf "$work/expected"
    mkdir "$work/expected"
    tar -xzf "$output/$1/release.tar.gz" -C "$work/expected"
    for part in bin web BUILD COMMIT; do diff -r "$work/expected/$part" "$host/flip/$part"; done
    if [[ $1 == candidate ]]; then diff -r "$work/expected/lib" "$host/flip/lib"; else [[ ! -e $host/flip/lib ]]; fi
}
# Never call serves in a condition, where set -e would skip its failures.
failed() { cat "$work/log" >&2; echo "deploy rehearsal: $1" >&2; exit 1; }

install_release candidate || failed 'the candidate was not installed'
serves candidate
grep -q "^start flip-backup.service @$serving\$" "$CALLS" || failed 'no backup before the switch'
for unit in flip-scorer flip-web; do
    grep -q "^restart $unit.service @$(cat "$output/candidate/RELEASE_ID")\$" "$CALLS" || failed "$unit was not restarted"
done
# Rolling back is a deploy of the other archive.
install_release fallback || failed 'the fallback was not installed'
serves fallback
install_release candidate || failed 'the candidate was not installed again'
serves candidate
install_release fallback || failed 'the fallback was not installed again'

UNHEALTHY=$(cat "$output/candidate/RELEASE_ID")
export UNHEALTHY
if install_release candidate; then failed 'an unhealthy candidate was accepted'; fi
grep -q "rolled back to $(cat "$output/fallback/RELEASE_ID"), which is healthy" "$work/log" || failed 'no rollback'
serves fallback
unset UNHEALTHY

install_release candidate || failed 'the candidate was not installed before the manual rollback'
sed -n '/^<!-- checks\/p1\/deploy.sh runs this block/,/^)$/p' "$root/docs/blood-sqlite-release.md" | sed '1,2d' |
    sed -e "s|/opt/flip-releases/ID|$host/releases/$(cat "$output/fallback/RELEASE_ID")|; s|/opt/flip|$host/flip|g; s|/etc/systemd/system|$host/units|" > "$work/manual.sh"
grep -q "^ln -sfn .* $host/flip\$" "$work/manual.sh"
: > "$CALLS"
bash "$work/manual.sh" > "$work/log" 2>&1 || failed 'the manual rollback failed'
serves fallback
for unit in "$host"/flip/deploy/systemd/flip-*; do cmp "$unit" "$host/units/$(basename "$unit")"; done
switched=$(cat "$output/fallback/RELEASE_ID")
grep -q "^stop flip-web.service flip-scorer.service .* @$(cat "$output/candidate/RELEASE_ID")\$" "$CALLS"
grep -q "^start flip-scorer.service flip-web.service @$switched\$" "$CALLS"
# With a release that is no Go release it must stop before it touches a service.
install_release candidate || failed 'the candidate was not installed after the manual rollback'
echo 'sqlite blood' > "$host/releases/$switched/BUILD"
: > "$CALLS"
if bash "$work/manual.sh" > "$work/log" 2>&1; then failed 'the manual rollback accepted another candidate'; fi
[[ ! -s $CALLS ]]
serves candidate
echo 'deploy-release.sh installs both releases and rolls back, and so does the manual rollback.'
