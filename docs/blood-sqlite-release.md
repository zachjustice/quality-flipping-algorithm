# Releases with the Blood SQLite driver

Production runs flip with the Go SQLite driver. The candidate described here runs
the same source on the Blood SQLite library, for `journal.db` and `market.db`. It
is not selected anywhere: merging, `release.yml` and the deploy workflow keep
building the Go flip. Reasons are in
[DECISIONS.md](research/blood-sqlite/DECISIONS.md), mostly under P1 and END.

**Do not activate it yet.** All of these come first, on a **native Linux amd64** host
and with the commit to be installed ([how](#collect-the-evidence)):

- [ ] The performance comparison passes on that host while it is idle:
  `bash tools/blood-sqlite/checks/V4.sh`. So far it has [run on macOS arm64
  only](../tools/blood-sqlite/perf/README.md#releases). The speed and memory of the
  candidate on Linux amd64 are unmeasured, and timings under emulation do not count.
- [ ] The packaged rehearsal passes: `bash tools/blood-sqlite/checks/P2.sh`. On a Mac it
  runs the whole e2e module on macOS archives, but on the Linux archives only the
  journeys of [Rehearse](#rehearse), under emulation.
- [ ] The correctness checks pass. On Linux amd64 only P1 and those journeys have run on
  the finished candidate, under emulation and without Go's garbage collector. The
  [workflow](../.github/workflows/blood-sqlite.yml) for the others has never run.

A crash of the candidate in P1 on emulated Linux amd64 on Dec 31, 2026 is explained and no
longer on this list. The emulator in Docker's machine, QEMU 7.0.0, crashed. It did the same
with the Go flip, and QEMU 7.2 did not in 4,200 runs. P1 and P2 now use the latter.
[DECISIONS.md](research/blood-sqlite/DECISIONS.md#end--final-audit) has the numbers and says
how to read another crash. None of this replaces the native runs above.

## What merging does

Merging deploys the Go flip, not the candidate, but it is not a no-op. `cmd` and
`internal` open databases through `internal/sqlitedriver`, and the Go flip gets the
fixes of A2: a failed or cancelled `BEGIN IMMEDIATE` no longer returns a connection
that holds the write lock to the pool, and an upgrade checks that foreign keys are
off. The schema stays at version 59, so the release before it can still be restored.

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

## Collect the evidence

Use a clean checkout of the commit to install. Archives of an uncommitted tree say
`-dirty` in `COMMIT` and have another `RELEASE_ID`.

1. On an Apple silicon Mac with Docker, idle and on mains power, run every check, both
   suites and the rehearsal. This takes two to three hours, of which the
   benchmarks are about 50 minutes.

   ```sh
   docs/research/blood-sqlite/ralph.sh --verify
   ```

2. On native Linux amd64, with what [Build](#build) and [e2e](../e2e/README.md) need and
   `qemu-user-static`, as an unprivileged user. S1 and F1 need the Mac.

   ```sh
   for id in S2 F2 F3 F4 F5 F6 F7 F8 G1 G2 A1 A2 A3 A4 B1 B2 B3 V1 V2 V3 P1 V4 P2 END; do
     bash -euo pipefail "tools/blood-sqlite/checks/$id.sh" || { echo "$id failed"; break; }
   done
   ```

   A benchmark that ends `unresolved` is not a pass. Find what kept the machine or its
   disk busy, free disk space if it is nearly full, and run it again. Do not change a limit.
3. Copy the results of V4 from `.scratch/blood-sqlite/V4/perf-*` to
   `tools/blood-sqlite/perf/release/linux-x86_64/`, add them to the
   [table](../tools/blood-sqlite/perf/README.md#releases) and commit both. `V4.sh --kept`
   evaluates them again. That commit changes no program, but it changes `COMMIT` and so
   the `RELEASE_ID`. Install the archives that were tested.
4. Keep `.scratch/blood-sqlite/P1/releases-linux-x86_64/` of the Linux host, which holds
   the archives to install, and `.scratch/blood-sqlite/END/evidence.md`, which has their
   names and checksums. END fails if the archives or the rehearsal are of another commit.
   The file always says that it is not enough to activate, since the results of step 3
   are committed after it. Judge by the list at the top of this page.

What is known so far:

| Question | Check | macOS arm64 | Linux amd64 |
| --- | --- | --- | --- |
| Both drivers give the same results, errors and files | V1, V3 | passed | not run |
| Crashes, lost power, disk faults, contention | V2 | passed | not run |
| Both suites from a clean checkout, every statement suits Blood | END | passed | not run |
| Two builds give the same bytes, the driver works, `deploy-release.sh` installs and goes back | P1 | passed | passed, emulated, before the change of emulator |
| Web, scorer and commands on the packed releases, taking over from each other, missing library, killed upgrade | P2 | passed | passed, emulated, before the change of emulator |
| All of e2e on each release | P2 | passed, 885 tests and subtests | not run |
| p95, p99 and peak memory at most 1.10, throughput at least 0.95 of the Go flip | V4 | passed, closest 1.093 of 0.95 | **not measured** |
| The candidate on the production host | [Activate](#activate) | - | not run |

## Activate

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
both services against the [host's limits](deployment.md#memory). On macOS arm64 the web
server of the candidate peaked at 0.87 of the Go flip's memory in V4.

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
