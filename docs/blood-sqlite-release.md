# Releases with the Blood SQLite driver

Production runs flip with the Go SQLite driver. The candidate described here runs
the same source on the Blood SQLite library, for `journal.db` and `market.db`. It
is not selected anywhere: merging, `release.yml` and the deploy workflow keep
building the Go flip. Reasons and evidence are in
[DECISIONS.md](research/blood-sqlite/DECISIONS.md) under P1.

**Do not activate it yet.** All of these come first:

- [ ] The performance comparison (V4) passes on an idle **native Linux amd64** host:
  `bash tools/blood-sqlite/checks/V4.sh`. So far it has [run on macOS arm64
  only](../tools/blood-sqlite/perf/README.md#releases). The speed and memory of the
  candidate on Linux amd64 are unmeasured, and timings under emulation do not count.
- [ ] The packaged rehearsal (P2) passes on a **native Linux amd64** host, with the
  commit to be installed: `bash tools/blood-sqlite/rehearse.sh`. On a Mac it runs the
  whole e2e module on macOS archives, but on the Linux archives only the journeys of
  [Rehearse](#rehearse), under emulation.

## Build

```sh
bash tools/blood-sqlite/bundle.sh OUTPUT_DIR
```

This needs Linux amd64 with Clang 16 or later, a C compiler, Go, Node 22, Python 3,
a filled module cache and the Blood archive that `build.sh` names. It writes two
releases of the checkout:

| | `candidate/` | `fallback/` |
| --- | --- | --- |
| SQLite | `lib/libbsqlite_v1.so`, in Blood | modernc.org/sqlite, inside flip |
| `bin/flip` | needs that library and glibc | static, built as `release.yml` does |
| `flip-score`, `web/dist`, `deploy/` | the same | the same |
| Notices | `bin/*.NOTICES`, `lib/NOTICES` | `bin/*.NOTICES` |

Each directory has `release.tar.gz` and `RELEASE_ID`. In the archive, `BUILD` names
the driver, the commit and the compilers, and `SHA256SUMS` lists every file. The
same sources and compilers give the same bytes anywhere. Other compiler versions
do not, so install the archives that were tested. Unlike today's release, neither
flip carries the VCS stamp, so `flip compare` reports `(devel)`. `COMMIT` has the revision.

The [Blood SQLite candidate](../.github/workflows/blood-sqlite.yml) workflow builds
both twice, checks them and keeps them for seven days as `blood-sqlite-releases`.
It has no secrets and cannot deploy. `bash tools/blood-sqlite/checks/P1.sh` does the
same locally, on a Mac through Docker.

## Rehearse

```sh
bash tools/blood-sqlite/rehearse.sh
```

This packs both releases afresh and runs them on synthetic databases. It needs what
the build and [e2e](../e2e/README.md) need, and Docker on a Mac. The releases take
over the same files from each other six times, twice after a kill, with the web
server, the scorer and commands. The candidate must fail to start without its
library, and either release must finish an upgrade that was killed. The e2e module
then runs once on each release. The archives it packs are deleted. The same commit
and compilers give the same `RELEASE_ID`, which `releases.txt` beside the logs in
`.scratch/blood-sqlite/P2/` records. Compare it with that of the archives to install.

## Activate

Both releases must come from one commit whose journal schema is the one in
production or newer. The deploy script installs them as they are.

1. Pause the Deploy workflow in Actions. Otherwise the next merge to `main`
   installs the Go flip again.
2. Install `fallback` first, then `candidate`, each with the commands below. The
   fallback makes any schema upgrade and becomes the predecessor. The script can
   then take the candidate back by itself, and both keep reading the journal.

   ```sh
   kind=fallback   # then: kind=candidate
   (
     set -e
     id=$(cat "$kind/RELEASE_ID")
     upload=$(ssh deploy@HOST mktemp -d /tmp/flip-deploy.XXXXXXXX)
     scp "$kind/release.tar.gz" deploy/deploy-release.sh "deploy@HOST:$upload/"
     ssh deploy@HOST sudo -n systemd-run --unit="flip-deploy-$kind-$(date +%s)" \
       --service-type=exec --wait --collect --pipe --property=RuntimeMaxSec=40min \
       /bin/bash "$upload/deploy-release.sh" "$upload" "$id"
   )
   ```

   Use `RELEASE_ID`, never the commit. The script takes a second release of the
   same name for a retry and keeps the flip that is installed.
3. On the host, check which driver runs. The first command must say
   `sqlite blood`, the second must name the library for both services.

   ```sh
   head -n 1 /opt/flip/BUILD
   for unit in flip-web flip-scorer; do
     grep -m 1 -o '/[^ ]*libbsqlite_v1.so' "/proc/$(systemctl show -p MainPID --value "$unit")/maps"
   done
   systemctl start flip-backup.service   # the candidate can back up
   ```

`GOMEMLIMIT` does not see the memory of the library. Watch the resident memory of
both services against the [host's limits](deployment.md#memory).

## Roll back

Both drivers use the same files, schema and WAL. Nothing is converted, and writes
that the candidate made stay. Never copy `journal.db` without its `-wal` file.

**Usually** install `fallback` again with the commands of step 2. The archive on
the build machine is enough. Resuming the Deploy workflow and dispatching it does
the same with the Go flip of `main`, if its schema is not older.

**If the candidate cannot back up or start**, the script refuses, because it takes a
backup first. Run this as root in Bash on the host. It uses the retained
predecessor and stops if that is not a Go release.

<!-- checks/p1/deploy.sh runs this block. -->
```bash
(
set -e
fallback=/opt/flip-releases/$(cat /opt/flip/.previous-release)
grep -qx 'sqlite modernc' "$fallback/BUILD"
systemctl stop flip-collect.timer flip-backup.timer
systemctl stop flip-web.service flip-scorer.service flip-collect.service flip-backup.service
install -m 644 "$fallback"/deploy/systemd/flip-* /etc/systemd/system/
systemctl daemon-reload
ln -sfn "$fallback" /opt/flip
systemctl start flip-scorer.service flip-web.service
systemctl start flip-collect.timer flip-backup.timer
curl -fsS --retry 35 --retry-all-errors --retry-delay 5 --retry-max-time 180 --max-time 10 https://HOST/health
systemctl start flip-backup.service
)
```

**If a release dies during a schema upgrade**, start either release again. The upgrade
is one transaction, so the journal has the old version or the new one, and the next
start finishes it. `journal.db.vOLD-pre-vNEW-*` beside it is a complete backup of the
old version. Do not delete `journal.db-wal`, which can hold the whole upgrade.

If the predecessor is a release from before these bundles, use the
[manual release rollback](deployment-recovery.md#manual-release-rollback), and
stop `flip-scorer.service` before it and start it after. If the journal is
damaged, [restore a backup](account-deletion.md#restoring-a-journal-backup). Either
build reads the backups of the other.
