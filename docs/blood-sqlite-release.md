# Releases with the Blood SQLite driver

Production runs flip on the Blood SQLite library, for `journal.db` and `market.db`.
[`deploy/build-flip.sh`](../deploy/build-flip.sh) builds it, `release.yml` ships that
build and PR CI tests it. The build tag `bloodsqlite` selects the driver for
local builds and Go unit tests. The [rollback release](#roll-back) uses
the Go driver, modernc.org/sqlite. Reasons are in
[DECISIONS.md](research/blood-sqlite/DECISIONS.md).

`candidate` below is a release on Blood, `fallback` the same commit on the Go driver.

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
| `bin/flip` | needs that library and glibc | static |
| `flip-score`, `web/dist`, `deploy/` | the same | the same |
| Notices | `bin/*.NOTICES`, `lib/NOTICES` | `bin/*.NOTICES` |

Each directory has `release.tar.gz` and `RELEASE_ID`. In the archive, `BUILD` names
the driver, the commit and the compilers, and `SHA256SUMS` lists every file. The
same sources and compilers give the same bytes anywhere. Other compiler versions
do not, so install the archives that were tested. Neither
flip carries the VCS stamp, so `flip compare` reports `(devel)`. `COMMIT` has the revision.

The [Blood SQLite candidate](../.github/workflows/blood-sqlite.yml) workflow builds
both twice, checks them and keeps them for seven days as `blood-sqlite-releases`.
It has no secrets and cannot deploy. It runs on pull requests that touch the driver,
on Linux only. V1 and END, which compare the two drivers, run only when it is dispatched:
`gh workflow run blood-sqlite.yml --ref BRANCH`. `bash tools/blood-sqlite/checks/P1.sh`
does the same as the workflow's packaging job locally, on a Mac through Docker.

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

## Collect the evidence

This is for a change to the driver, the library or its compiler. Use a clean checkout
of the commit to install. Archives of an uncommitted tree say
`-dirty` in `COMMIT` and have another `RELEASE_ID`.

1. On an Apple silicon Mac with Docker, idle and on mains power, run every distinct
   check, both suites and the rehearsal. The benchmarks are about 50 minutes of it.

   ```sh
   (
     set -e
     for id in S2 F1 F2 F3 F4 F5 F6 F7 F8 G1 G2 A1 A2 A3 A4 V1 V2 V3 V4 P2 END; do
       bash -euo pipefail "tools/blood-sqlite/checks/$id.sh"
     done
   )
   ```

2. On native Linux amd64, with what [Build](#build) and [e2e](../e2e/README.md) need and
   `qemu-user-static`, as an unprivileged user. F1 needs the Mac.

   ```sh
   (
     set -e
     for id in S2 F2 F3 F4 F5 F6 F7 F8 G1 G2 A1 A2 A3 A4 V1 V2 V3 P1 V4 P2 END; do
       bash -euo pipefail "tools/blood-sqlite/checks/$id.sh"
     done
   )
   ```

   A benchmark that ends `unresolved` is not a pass. Find what kept the machine or its
   disk busy, free disk space if it is nearly full, and run it again. Do not change a limit.
3. Copy the results of V4 from `.scratch/blood-sqlite/V4/perf-*` to
   `tools/blood-sqlite/perf/release/linux-x86_64/`, add them to the
   [table](../tools/blood-sqlite/perf/README.md#releases) and commit both. That commit changes no program, but it changes `COMMIT` and so
   the `RELEASE_ID`. Install the archives that were tested.
4. Keep `.scratch/blood-sqlite/P1/releases-linux-x86_64/` of the Linux host, which holds
   the archives to install, and `.scratch/blood-sqlite/END/evidence.md`, which has their
   names and checksums. END fails if the archives or the rehearsal are of another commit.
   The file always says that it is not enough to activate, since the results of step 3
   are committed after it.

What is known. The Linux results are of commit `3b8c315f` on native Ubuntu 24.04:

| Question | Check | macOS arm64 | Linux amd64 |
| --- | --- | --- | --- |
| Both drivers give the same results, errors and files | V1, V3 | passed | passed |
| Crashes, lost power, disk faults, contention | V2 | passed | passed |
| Both suites from a clean checkout, every statement suits Blood | END | passed | passed, `--host` |
| Two builds give the same bytes, the driver works, `deploy-release.sh` installs and goes back | P1 | passed | passed |
| Web, scorer and commands on the packed releases, taking over from each other, missing library, killed upgrade | P2 | passed | passed |
| All of e2e on each release | P2 | passed, 885 tests and subtests | passed, 885 |
| p95, p99 and peak memory at most 1.10, throughput at least 0.95 of the Go flip | V4 | passed, closest 1.093 of 0.95 | **no verdict**, see below |
| On the production host | [Activate](#activate) | - | passed, see below |

G2 and A3, which end in benchmarks, have not run on Linux.

**V4 on the production host**, Jan 1, 2027, with its services running. It was stopped after
one of nine rounds, because it slowed the live scorer from about 12 to 35 seconds a
cycle. In that round `rollup` p95 (1.15) and p99 (1.11) and `web` peak memory (1.13) were over
their limits, and no other valid metric was. Repeated alone, their medians
were within them:

| Workload | Pairs | p95 | p99 | Requests/s | Peak RSS |
| --- | ---: | ---: | ---: | ---: | ---: |
| rollup | 5 | 0.781 | 0.870 | 1.291 | 0.977 |
| web | 3 | 0.707 | 0.646 | 1.342 | 1.078 |

On Linux, V4's peak memory is wrong for a workload that needs less than `compare`
itself: a child process starts with the peak of its parent. Equal peaks of both engines
(200,496 KB here) are that. The repeated pairs were started from a shell instead.

**Under load there**, 25 Test Accounts for 12 minutes with a backup meanwhile: 7,268
requests, none failed, p95 from 32 to 104 ms, journal integrity ok. `flip web` and the
scorer together peaked at 389 MiB while the Accounts signed in and then held 178 MiB.

## Activate

Merging to `main` [deploys](deployment.md#pushed-deploys) a release on Blood. These
steps install archives of `bundle.sh` by hand, which a rollback needs.

Both releases must come from one commit whose journal schema is the one in
production or newer. The deploy script installs them as they are. Before anything
else, compare the archives with `evidence.md` and with the commit:

```sh
for kind in candidate fallback; do
  cat "$kind/RELEASE_ID"
  shasum -a 256 "$kind/release.tar.gz"
  tar -xzOf "$kind/release.tar.gz" BUILD | head -n 3   # the driver, linux-amd64, the commit without -dirty
done
```

1. Pause the Deploy workflow in Actions. Otherwise the next merge to `main`
   replaces what you install.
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

Go back if a service keeps restarting or health fails. Look into every line that this
finds. `bloodsqlite:` means that the driver refused a call, `blood sqlite:` that the
library did, and `connection is unusable` that a call into it failed with an unknown
outcome and the connection was dropped.

```sh
journalctl -u flip-web -u flip-scorer -u flip-collect -u flip-backup --since -1h | grep -E 'blood ?sqlite:'
```

## Roll back

Both drivers use the same files, schema and WAL. Nothing is converted, and writes
that the candidate made stay. Never copy `journal.db` without its `-wal` file.

**A bad release, with a sound driver**, needs no change of driver. See
[failed deploys](deployment-recovery.md#failed-deploys).

**To go back to the Go driver**, first pause the Deploy workflow, since every merge
installs Blood again. Build and download the Go release from `main` **before
reverting** the pull request that made `release.yml` call `build-flip.sh`. The
revert removes the `fallback` job that builds and smoke-tests the Go archive.
This job runs independently of P1. Run these commands from the repository root.

```sh
gh workflow run blood-sqlite.yml --ref main
gh run list --workflow blood-sqlite.yml --branch main --limit 1   # wait for the fallback job
gh run download RUN_ID --name go-sqlite-rollback --dir fallback
```

Check that the Go release's schema is at least as new as the journal's, then
install `fallback` with the commands in step 2 above. To stay on Go, merge the
revert before resuming Deploy.

**If the installed release cannot back up or start**, the script refuses, because it
takes a backup first. Copy that `fallback/release.tar.gz` to the host and unpack it as
root, with `ID` from its `RELEASE_ID`:

```sh
mkdir /opt/flip-releases/ID
tar -xzf release.tar.gz -C /opt/flip-releases/ID --no-same-owner
chmod -R u=rwX,go=rX /opt/flip-releases/ID
```

Then run this as root in Bash. It stops if that is not a Go release.

<!-- checks/p1/deploy.sh runs this block. -->
```bash
(
set -e
fallback=/opt/flip-releases/ID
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

To return to a release that has no `BUILD` file, use the
[manual release rollback](deployment-recovery.md#manual-release-rollback), and
stop `flip-scorer.service` before it and start it after. If the journal is
damaged, [restore a backup](account-deletion.md#restoring-a-journal-backup). Either
build reads the backups of the other.
