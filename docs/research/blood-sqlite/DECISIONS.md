# Integration decisions

- Use the MIT bloody-sqlite wrapper and official SQLite C engine. Keep the fork local to the QFA branch so driver and application changes can be tested and rolled back together. Preserve license and source provenance.
- Target the existing Go application. Blood owns the driver operations. Go retains database/sql, business logic, journal ownership checks and the existing market scorer integration. Avoid duplicate pools and caches.
- Start with a native ABI. The current CGO-disabled Linux release stays available as the fallback. Keep the candidate opt-in until the maintainer selects it for deployment.
- The research catalogue used schema v58. The implementation branch starts at dd34fecc with v59 and ADR 0023. Follow the code at the branch tip for current requirements.

Append evidence, rejected alternatives and implications when a task changes an assumption.

## S1 starting evidence

The serial smoke passed on macOS arm64 with Blood 0.0.25. The generated C header exposes thread enter/leave. The C shim keeps both calls and the Blood operation on one OS thread. The smoke uses an in-memory database with a new connection per call, so it says nothing about file durability, concurrency or realistic request latency.

On Linux, the pinned x86_64 **compiler binary** requires x86-64-v3 (readelf -n). BLOOD_CPU=generic controls generated code. The default Docker emulation on this Mac exposes only v2. For compatibility testing use an amd64 Debian bookworm container with Go 1.26.12, clang-16 and lld-16 on PATH. When emulating on arm64, set BLOOD_EMULATOR inside the container to the path of the arm64 Debian qemu-user-static package's qemu-x86_64-static executable. The spike passes -cpu max to this emulator for the compiler. Use native Linux for release measurements. Check the release artifact's own CPU requirements separately.

The Linux amd64 serial round trip also passed under emulation. On this Mac, running the amd64 Go 1.26.12 compiler under Docker emulation crashed in its package parser twice, including with GOMAXPROCS=1. For a repeat run on arm64, keep the intermediate outputs from spike.sh after the Blood build. Copy smoke.h, libsmoke.so, main.go and go.mod into /work in a native arm64 golang:1.26.12-bookworm container with gcc-x86-64-linux-gnu and libc6-dev-amd64-cross. Run the following in /work.

```sh
CGO_ENABLED=1 CC=x86_64-linux-gnu-gcc GOOS=linux GOARCH=amd64 go build -o smoke .
```

Copy smoke and libsmoke.so to /work in an amd64 bookworm container, make smoke executable and run ./smoke there. This exercises the actual amd64 application under emulation. Native Linux performance and thread behavior remain open. The v59 DDL also passed probe.c with FKs enabled, while probe.py reported unsupported on v59 with the pure-Blood engine.

## S1 • Go to Blood boundary

Run `bash tools/blood-sqlite/checks/S1.sh` from the root on Darwin arm64
with Xcode command line tools and local Docker with amd64 emulation.
The full gate requires both targets and fails on Linux because it cannot
run the macOS probe there. For a separate native diagnostic on Linux amd64,
run `bash tools/blood-sqlite/checks/S1.sh --linux-only` on a v3 builder
with clang/lld 16, binutils and a C compiler.

Both commands rebuild the pinned spike with two extra test exports and run
its original Go client before the extended probe. Install the README tools,
nm and diff. Allow GitHub for uncached archives and Docker Hub and Debian
for the containers.

Use a CGO-enabled executable and a private, release-matched Blood shared
library in the same trusted directory. Build with Blood 0.0.25,
`BLOOD_CPU=generic`, `--release --cdylib --emit-header` and Go 1.26.12.
The original absolute build rpath is unsuitable for packaging. Link via
`-L` and `-l` with an executable-relative search path. The relocated pair
worked from another working directory with search overrides unset. Hiding
the library produced a loader error before main on both platforms.

- Darwin arm64 used Apple clang 21.0.0, install name `@rpath/libsmoke.dylib`
  and rpath `@loader_path`.
- Debian bookworm amd64 used clang/lld 16, ELF RUNPATH `$ORIGIN` and
  `libsmoke.so`. The emulated Go compiler failed during GC, so Linux arm64
  Go and GCC 12.2 cross-linked the amd64 clients. Only the Blood compiler
  needed QEMU `-cpu max`. The pair imports through GLIBC_2.34 and depends
  on libc, libm and the ELF loader. The executable declares x86-64-baseline.
  The library has no ISA note. The release probe also passed under
  `qemu-x86_64-static -cpu qemu64`. This covers only the executed paths.
  Verify the final Ubuntu 24.04 build separately.
- Both libraries exported exactly `qfa_roundtrip`, test-only `qfa_echo` and
  `qfa_slice`, `blood_thread_enter`, `blood_thread_leave`,
  `blood_last_trap_code`, `blood_last_trap_msg` and `blood_cdylib_last_trap`.
  SQLite symbols stayed private. Use a unique ABI-versioned library name
  for packaging. A generic name could resolve to another installed copy.

Keep entry, call, immediate trap inspection and leave in one C shim.
Check entry status and copy any diagnostic before leaving. Zero alone is
ambiguous. A null one-byte slice returned zero with assertion trap 9, which
survived 300 successful round trips on three other locked OS threads.
A valid empty slice cleared it and re-entry succeeded. Sixteen additional
pthreads each entered and left twice and joined. This exercises thread exit
without proving arena reclamation. A mutex covered every concurrent SQLite
operation from open through close because this wrapper has THREADSAFE=0
and shared error state. Keep that restriction until F2.

Serial echo cost in ns per call, median of five rotating-order runs of
200,000 checked calls after 10,000 warmups per mode. Each loop sums the same
integer sequence and checks trap status after each export. The C loops
cross cgo once per run. The last column subtracts the two per-call medians.

| Target | C, enter once | C, enter/leave each | Go, enter/leave each | Added Go crossing |
|---|---:|---:|---:|---:|
| Darwin 25.6 arm64 | 3.06 | 11.50 | 29.49 | 17.99 |
| Darwin 25.6 arm64, repeat | 3.57 | 12.70 | 37.19 | 24.49 |
| Linux amd64 under Docker emulation | 37.92 | 125.54 | 299.54 | 174.00 |
| Linux amd64 under Docker emulation, repeat | 37.60 | 125.55 | 300.09 | 174.54 |

These measurements exclude SQLite, locking, allocation and row decoding.
The Go loop ranged from 27.70 to 52.55 ns on this Mac across both runs. Linux timings are
emulator observations only. Native Linux thread behavior and performance
remain unverified. Measure real rows before deciding batch sizes.

## S2 • Local wrapper baseline

`third_party/bloody-sqlite` is the complete, unmodified contents of
[cajasmota/bloody-sqlite at a2a4a360babb37e6cf5af8cf574471c9108d0306](https://codeload.github.com/cajasmota/bloody-sqlite/tar.gz/a2a4a360babb37e6cf5af8cf574471c9108d0306)
with the archive's outer directory stripped. The archive SHA-256 is
`1b6dff29f63ec7134e401cd4bb8032d9134d2fe61abea687388bf897e7045e05`.
Keep the MIT LICENSE and the public-domain SQLite notices. The included
SQLite 3.45.1 comes from the wrapper, with the provenance caveat recorded
in vendor/sqlite/README.md. Its version test has an empty body. F1 must
verify the replacement engine independently. Keep this baseline out of
the default Go build and away from real databases.

For a fresh checkout, install Bash, tar, shasum, diff, cmp, standard Unix
tools and the S1 native build tools. Stage the matching archive from
[Blood v0.0.25](https://github.com/anomalyco/blood/releases/tag/v0.0.25)
in `.scratch/blood-sqlite/` as `blood-0.0.25-macos-arm64.tar.gz` or
`blood-0.0.25-linux-x86_64.tar.gz`. Use a v3 compiler host on Linux.
Run `bash tools/blood-sqlite/checks/S2.sh` offline from the root.
Only the compiler archive is needed. The check validates its digest,
overrides the upstream 0.0.23 request with the local compiler, disables
downloads and verdict reuse, and runs the upstream check, tests and
example in disposable copies with isolated caches.

Keep `tools/blood-sqlite/upstream.sha256` as the import baseline. To audit
future edits, extract the verified archive with `tar -xzf driver.tar.gz
--strip-components=1 -C "$clean"` into an empty directory and run
`diff -ru "$clean" third_party/bloody-sqlite`. Account for intentional
fork changes separately when extending the gate.

On Darwin arm64 the two example binaries differed with different output
names. Keeping the basename `example` fixed gave byte-identical binaries
across independent directories and caches. Both printed `count=3`.

## F1 • Official SQLite pin

Use the [official 3.53.3 amalgamation](https://sqlite.org/releaselog/3_53_3.html)
to match the Go control and include the WAL reset fix. The release log's
source ID and SHA3-256 of sqlite3.c matched the extracted source.
See third_party/bloody-sqlite/vendor/sqlite/README.md for the archive,
digests, flags and update procedure. Blood 0.0.25 is now pinned in the
fork workspace. S2 overlays fork.sha256 on the original import checksums
for the six changed files. The MIT license and bridge remain unchanged.

Run `bash tools/blood-sqlite/checks/F1.sh` on macOS arm64 with Xcode CLI
tools, both S2 compiler archives, Docker with amd64 emulation and access
to Docker Hub and Debian packages. It runs S2 on the host and in an
amd64 bookworm container with clang/lld 16 and QEMU for the compiler.
Use S2.sh alone for a single native host.

The Blood test queries the linked engine through a disposable connection.
It failed on the old 3.45.1 engine and separately on a 3.53.3 build with
TEMP_STORE changed to 2. Retain all seven current options for this step.
THREADSAFE=0 still requires process-wide serialization until F2.

## F2 • Concurrent connections and error ownership

Build serialized SQLite and request FULLMUTEX on each open. Keep one
owner for a connection and its statements through transaction, row reads
and cleanup. The recursive connection mutex covers multi-call bridge
operations including the diagnostic copy. Close and finalize require
exclusive lifetime ownership. Raw handles must stay inside that scope.

ThreadSanitizer reported a cold WAL index initialization write in
walIndexReadHdr racing a read in walTryBeginRead on simultaneous opens.
Keeping a seed connection live hid the report. Keep the cold test and use
SQLite's application mutex APP1 around the initial setup script. This
orders setup even across files, so a busy setup may delay another open.
Existing sessions run independently. Revisit startup waits with F4/F6.

Each fallible private bridge call accepts caller-owned storage for a native
32-bit code and 512 bytes of NUL-terminated text. Read it on failure only,
before reusing that storage. Blood copies the text into DbError. Thread
local storage would still lose earlier results on the same thread.
The original research probe targets the upstream ABI. Use checks/F2.c
for the fork. Extended error classification remains F3.

Run `bash tools/blood-sqlite/checks/F2.sh` with S2 host prerequisites
and Clang with ThreadSanitizer. The check instruments both the bridge
and amalgamation, stresses eight separate handles on one synthetic file,
then runs the offline Blood gate.

## F3 • Extended results and cleanup

Before F3 a duplicate UNIQUE insert returned 19 in both the bridge result
and snapshot while SQLite held 2067. Request SQLITE_OPEN_EXRESCODE on
every open. Use the operation's own return value, since a later call can
replace the connection diagnostic. Preserve F2's 516-byte snapshot.
For SQLite failures the full word is the extended code and its low byte
is the primary code (bsq_error_primary in C, primary_code in Blood).
Use exact codes for constraints and the primary code for BUSY and LOCKED.

Bit 31 distinguishes wrapper errors from SQLite's nonnegative signed
results. The previous threshold of 1001 misclassified UNIQUE and PK.
Use wrapper_code to recover the local ID. The wrapper's interpretation
of quick_check rows and allocations outside SQLite also carry this tag.
Only SQLite failures should implement the future Go driver's Code()
contract. Keep identity errors redacted at the existing journal boundary.

Keep the first failure across cleanup. Each rollback gets separate
storage, including after SQLite has already rolled back. A failed close
or integrity check takes precedence over failure to remove the part file.

Run `bash tools/blood-sqlite/checks/F3.sh` with S2 host prerequisites
and the repository Go toolchain and modules. The gate uses synthetic
files and the Go reference backend for journal redaction. Shared cache
is disabled, so exercise extended LOCKED classification with code 262
in Blood and provoke primary LOCKED with an active reader in C.

## F4 • Physical connection settings

Use Db.open_with and OpenOptions for explicit session settings. The
journal profile and open_edit request WAL, FULL, foreign keys and 5000 ms.
Market requests the same durability and timeout with foreign keys disabled.
Read-only opens require unchanged journal mode. Only the internal disposable
part mode selects journal and synchronous OFF. The default edit previously
returned synchronous 1 on a fresh file.

Reserve the .part suffix in a caller-controlled build directory. Reject
NUL before stale part removal and again at the bridge. For disposable
opens require the suffix, SQLite NOFOLLOW and a singly linked regular
file before disabling durability. A caller resuming an existing part
must own it exclusively. These checks cannot establish the provenance
of an ordinary file placed at the reserved name.

Check WAL assignment results and read back each setting on the same
connection after schema access. A missing or conflicting result fails
with wrapper error 1009. SQLite errors keep their extended code. A WAL
conversion can persist even if a subsequent session check fails.

Keep F2's startup mutex for cold WAL initialization. Use a monotonic
budget for mutex admission and BUSY/LOCKED retries together. Disable
SQLite waits during setup, release the mutex before sleeping and install
the requested timeout before handoff. Zero allows one attempt. Keep
intermediate errors private so a successful retry leaves caller diagnostics
untouched. The budget bounds retry waits, not filesystem operations.

Run `bash tools/blood-sqlite/checks/F4.sh` with F2 prerequisites. It races
six processes on a new database, exercises lock expiry and injects ignored
PRAGMAs with SQLite's authorizer before the threaded and Blood gates.

## F5 • File access

Pass literal paths to `Db.open_with`. Choose one `OpenOptions.mode`.

| OpenMode | File and journal behavior |
| --- | --- |
| Create | Open read/write or create. Only this mode accepts `wal: true`. |
| ExistingReadWrite | Open read/write without CREATE and preserve the journal mode. |
| LiveReadOnly | Follow committed WAL frames. SQLite may use sidecars. |
| Immutable | Read a self-contained, static file without locking or sidecars. |

`open_edit` defaults to Create with WAL and `open_read` to LiveReadOnly.
The disposable part mode stays private. SQLite can report a successful
read/write open after falling back to read-only. Check the main file,
`sqlite3_db_readonly` and the immutable parameter before and after session
setup. Reading page one can reveal a newer write format even when the VFS
granted write access. Close on mismatch and report wrapper error 1009.
Keep SQLite's own failed-open and setup codes.

With a read-only WAL, SQLite 3.53.3 returned zero from `sqlite3_db_readonly`
but rejected the first insert with SQLITE_READONLY. While the connection
is private, `db_sqlite.c` checks the WAL and shared-memory access flag used
by `sqlite3WalBeginWriteTransaction`. This avoids taking a writer lock
during open. Recheck this private field when updating the SQLite pin.

SQLite defers rollback journal creation until the first write. On macOS
and Linux, check write and search access to the resolved journal directory
after verifying rollback mode. Use `lstat` to require an absent entry or
a readable, writable regular journal. SQLite opens it with `O_NOFOLLOW`,
so even a dangling symlink blocks creation. This avoids a test write.
Permissions and directory entries can still change after open.

Encode every path byte in the immutable URI. Other modes use ordinary
filenames, prefixing a literal relative `file:` with `./`. Leave symlinks
and `..` in order for SQLite's VFS. A file symlink hid an active WAL in
the probe, returning 17 instead of the committed 19. Refuse immutable
opens unless the WAL at SQLite's resolved path is absent. This check
cannot guarantee stability. The caller must exclude changes through close.
QFA still owns journal permissions, path validation and staging of the main
file with its WAL for live reads of the private copy.

Run `bash tools/blood-sqlite/checks/F5.sh` as an unprivileged user with
the F3 prerequisites and the e2e Go modules. The native harness checks
rollback permissions against SQLITE_READONLY_DIRECTORY and forces
main-file, WAL and deferred read-only fallback. The preview test runs a
freshly built Go CLI through a symlink to a database with a committed WAL
change and checks the journal and WAL byte for byte.
The Go tests also cover staging races and static market reads. S2 runs the
Blood mode tests, including deletion between preview and writable open.

## F6 • Request cancellation

Start a linear Blood Request with a monotonic millisecond budget. Zero
expires immediately. Use the same request for open, exec, prepare and
each step. Share only its cancel_id with the signaller. Release after
the last call. Reset, finalize and roll back independently of cancellation.
Keep F2's exclusive ownership through cleanup and close.

A process-local registry pins requests while callbacks can refer to them.
IDs never repeat. The signaller publishes a stop time without accessing
SQLite. The first published stop wins, even if a signaller sampled the
clock earlier and then stalled. Check before dispatch, between statements
and rows, at progress callbacks (512 VM instructions) and during 1 ms
contention retries.

Optimized COUNT(*) and WAL backfill can scan a whole file in a single
opcode, and the parser can compile a long statement before any opcode
runs. All three poll SQLite's interrupt flag. One timer checks active
steps, compilation and connection setup at 1 ms intervals and reasserts
sqlite3_interrupt since parser or VM entry can clear the flag. Setup also
checks progress on every VM instruction because its statements are short.
Count a connection from before its setup so a concurrent last close
cannot retire the timer. The registry mutex protects the target through the
interrupt call. The owner withdraws it and restores the prior flag under
the connection mutex before another statement can run. A paused reader
can otherwise keep an interrupt alive. The timer sleeps when idle and
the last close joins it. Failure to start it fails the step with wrapper
error 1009. These are cooperative bounds. Scheduling, filesystem stalls
and user functions can delay observation.

DROP TABLE and a DELETE without WHERE free the whole B-tree in one opcode
that never polls the flag. Cancellation takes effect only after it. The Go
reference runs the same engine code. Leave it, since disabling the truncate
optimization would make every such DELETE visit each row. A DELETE with a
WHERE clause stops normally. An autocheckpoint runs after its commit is
durable, so cancellation stops the copy and the write still succeeds.

Simultaneous first request opens exposed ThreadSanitizer reports in
SQLite mutex initialization and the Unix VFS's randomnessPid. One opener
initializes SQLite and requests a random byte before publishing readiness.
Other openers wait within the same budget as session setup. Use nanosleep
for retries because sqlite3_sleep can itself initialize SQLite.

Explicit cancellation returns SQLITE_INTERRUPT. Request expiry returns
wrapper error 1010. Compare absolute cutoffs before and after each retry
sleep. Sample the clock before loading the request cutoff. A published
cancellation has already happened even when its timestamp is newer than
the sample. An earlier session limit preserves SQLite's contention result,
including the busy row of a WAL checkpoint. The request wins ties.

SQLite 3.53.3 can run a final progress callback after a commit or while
a VM still holds a lock or deferred constraint error. Preserve the result.
SQLITE_SCHEMA is provisional because sqlite3_step can recompile the
statement. Keep cancellation active during that work. After a cancelled
COMMIT that succeeded, ignore empty statements and comments. Skip an empty
tail without preparing it, since an interrupted tokenizer would report the
completed commit as a failure. Stop before preparing further SQL. Never retry a script automatically. A prefix may
already have committed.

Reset or finalize can commit a write paused on a RETURNING row. When
cancellation is observed there, the owner interrupts and resumes that
statement under the connection mutex so SQLite aborts the write before
cleanup. SQLite can roll back an entire explicit transaction on write
interruption. After a RETURNING row, continue Request.step until DONE
or the first error, even if cancelled between calls. Ordinary cleanup
alone does not check the request.

SQLite can change session settings during compilation. A scoped authorizer
chains the original authorizer and saves the affected setting before the
change. Request.prepare restores it immediately and expires the assignment
so SQLite recompiles its saved SQL on the first step. A failed step restores
its entry state. The first ROW or DONE accepts the change. Prepare each
assignment afresh and keep transaction and session state stable until step.

Cover busy_timeout, synchronous (including the pager flags), cache size,
wal_autocheckpoint and flag PRAGMAs such as query_only, foreign_keys and
defer_foreign_keys. Disabling deferral also clears two constraint counts.
Preserve them even when the flag already matched. Request operations
reject unsupported assignments with SQLITE_AUTH before they can change
the session. For example, changing temp_store can destroy temporary
tables. Ordinary Db operations retain SQLite's setup capabilities.

SQLite marks a WAL checkpoint writable and reports contention in a row.
When another checkpoint holds the lock, SQLite skips the busy handler.
Interrupt on leaving a cancelled busy wait so a blocked TRUNCATE cannot
fall back to copying the WAL in PASSIVE mode. If the session limit won
and a subsequent interruption stopped backfill before SQLite produced a
row, report SQLITE_BUSY. Preserve a completed checkpoint or journal mode
result through the final progress callback and halt, even if cancellation
arrives at the row. For read-only PRAGMAs allow the final halt only after
delivering the row. Check the next opcode so cancellation still stops
additional rows and pending writes.

On SQLite upgrades recheck the pinned tokenizer, Vdbe result, expiration
and halt checks, authorizer, PRAGMA definitions, saved settings and
u1.isInterrupted in db_sqlite.c. Installing a busy handler clears the
timeout. Preserve readback and rearm after script preparation since a
busy_timeout assignment can replace the handler. Restore SQLite's own
handler on exit. S2 overlays fork.sha256 on the import manifest, including
the private db_request.h header.

Run `bash tools/blood-sqlite/checks/F6.sh` with F4 prerequisites. It uses
synthetic files, a separate writer process, controlled clock samples and
2,000 cancel/release races under ThreadSanitizer. It observes page I/O,
WAL syncs and actual lock waits to check results independently of PRAGMA
readback. It then runs F4, F2 and the offline Blood gate.

## F7 • Statements and values

Use prepare for one statement, exec for trusted scripts. Reject embedded
NULs before preparing a prefix. SQLite parses trigger bodies and identifies
the tail. Its tokenizer checks the tail without preparing it. Check PRAGMA
tails before compilation because compilation itself can change the session.
This includes EXPLAIN. SQLite still applies a PRAGMA assignment while
parsing, so `PRAGMA foreign_keys=OFF SELECT 2` through Db.prepare reports a
syntax error and leaves foreign keys off, as does its EXPLAIN form. Preparing
the valid assignment applies it before any step. Request.prepare restores the
setting in all three cases, so keep using it for guarded assignments.

A statement handle now points to a bridge struct, not a sqlite3_stmt. It
owns the VM and tracks its phase and bound slots. Bind every slot through
SQLite's highest parameter index, including gaps, as required by positional
callers. A repeated index shares one slot. Bind NULL explicitly. A failed
rebind leaves its slot unbound. Reset clears bindings even when returning
a previous execution error, so prepared loops rebind every slot per row.
After completion or a step error, reset before executing again.

Read storage class before conversion. Column getters require a current row
and a valid zero-based index. The Blood methods propagate errors using a
fresh diagnostic buffer per call. Preserve raw BLOB and TEXT bytes with
column_bytes. Use column_text for validated UTF-8. Check BLOB size before
requesting its pointer because an empty BLOB can return a null pointer
while the connection still holds an unrelated allocation error. column_f64
copies BLOB and unterminated or UTF-16 TEXT before parsing it, and SQLite
returns 0.0 if that copy fails. Report NOMEM from the statement's own result
for that call, never from the connection. NaN still binds as NULL, as in
SQLite. The bulk insert helpers share the single-statement check. Their
ignored bind results remain F9.

Run `bash tools/blood-sqlite/checks/F7.sh` with S2 prerequisites. It runs
the native statement, conversion and reuse cases and the offline Blood gate.

## F8 • Completion and close

Before F8, closing under a paused UPDATE RETURNING reported success while
its writer lock stayed held. The orphaned statement could still be stepped,
and that committed the update. Close now consumes the connection on every
path. It aborts paused writes, retires each remaining statement, frees the
locks and then reports SQLITE_BUSY. Idle statements count too, so finalize
every statement first. A retired handle only accepts finalize, which
returns the statement's own last error. Handles are still raw pointers.
Use after finalize or a second close remains undefined until G1.

The bridge keeps its own list of statements in SQLite client data, since
sqlite3_next_stmt also returns internal FTS5 statements. If code outside
the bridge still holds a statement or backup on the raw handle, close
reports BUSY and SQLite frees the connection, with its locks, only when
that object ends.

Before returning a connection to a pool, check both in_transaction and
has_active_statements. The first reads SQLite's autocommit state. A failed
COMMIT leaves it true. A cancelled write can turn it false because SQLite
rolls back the whole transaction. The second covers paused statements,
which hold locks outside a transaction too. Reset cached statements are idle.

Use run_write for a prepared write that will be bound again and finish_write
to finalize it. Both step through DONE, copy changes and rowid before
cleanup and report the first error. last_rowid belongs to the connection, so
an ignored insert returns the previous one with zero changes. They accept only
INSERT, UPDATE and DELETE, and refuse a statement that step already
finished, without running it again. Without a request, stopping early keeps
SQLite's behavior. Reset or finalize commits a write paused on a row outside
a transaction. If completion was requested but rejected, for example by a
released request ID, the write is rolled back, including any enclosing
transaction.

A connection runs one write at a time. Overlapping writes could report DONE
and still disappear, in two ways:

- In autocommit SQLite delays the second write's commit until the first ends.
  Aborting the first loses both.
- In a transaction each write can hold a statement savepoint, which SQLite
  only supports closing last in, first out. Finishing them in another order
  left a stale savepoint. The next constraint failure rolled back to it, and
  COMMIT then succeeded without the lost rows. A paused write that failed later
  could likewise undo a write made after it.

The bridge reads SQLite's own count of active writes and refuses to start
another until it is zero, on every path and for each statement of a script.
Transaction state is not enough. After a rollback it says no write is open while
a paused one still counts, as does a write that failed with BUSY before it
began. BEGIN, CREATE and DROP are refused too, even where SQLite calls them
read-only. A deferred BEGIN would leave the paused write uncommitted, and
conditional trigger DDL can turn into a write when its first step recompiles it.
Reads, ROLLBACK and ROLLBACK TO still run. SQLite itself refuses COMMIT,
SAVEPOINT and RELEASE. Drivers must drain or close RETURNING rows before the
next write. The current QFA callers do, since they all read one row through
QueryRow.

A rollback does not stop a paused RETURNING write. SQLite kept returning its
rows, then reported success with a change count for work that was gone. Aborting
it later rolled back whichever transaction was open by then. So the bridge ends
paused writes as soon as a rollback has undone them, before the next statement
of a script. Whichever call ends the handle, including finalize, reports
SQLITE_ABORT_ROLLBACK (516), or its own argument error if that comes first.
A rollback hook covers explicit rollbacks and those SQLite starts itself. It
does not fire for ROLLBACK TO, which is recognized when it succeeds. SQLite
refuses to open a savepoint under an active write, so ROLLBACK TO always undoes
all of them. Other C code on the raw handle must not replace the hook, or run
ROLLBACK TO or start a write while a bridge write is paused. The guard does
not run for writes made there, so they can overlap and be lost as above. It may
run ROLLBACK, even followed by BEGIN. The bridge then ends the paused write
inside the new transaction, so that cleanup must not lower SQLite's savepoint
count, which ROLLBACK already zeroed. Below zero, the next failed statement
would keep its partial rows.

SQLite marks DML with changeCntOn but clears it when a schema check fails,
so record the kind at prepare. Recheck this private field, nVdbeWrite and the
fields bsq_discard_write touches on upgrades.

Part files have no journal. finish used to publish a file whose transaction
was still open, without its rows. finish and close_keep now fail with wrapper
error 1012 in that case. finish removes the part. close_keep leaves it, but
it may be damaged and must not be reopened.

Run `bash tools/blood-sqlite/checks/F8.sh` with S2 prerequisites. It checks
locks and stored rows from a second connection, repeats that with SQLite's
internal assertions enabled, then runs the offline Blood gate.

## G1 • C ABI

`third_party/bloody-sqlite/capi` builds `libbsqlite_v1`. Clients include
`bsqlite_client.h`, whose wrappers pair each export with thread entry, the trap
check and leave. The version is in the library and symbol names, so a client of
another version fails to link or load. Changing a released signature needs v2.
`bsqlite_revision` tells compatible builds apart. The gate compares the
generated header with the checked-in one and the exported symbols with both.

Blood has no global mutable state and an export cannot keep a linear Db between
calls, so the handle table is in C, in `src/c/db_handle.c`. The exports are thin.
Db and Stmt keep their raw pointers, since the Blood compiler already prevents
their misuse.

- **Handles** are numbers that are looked up, never dereferenced. A slot's
  44-bit generation makes each number unique for the life of the process. A slot
  that runs out is retired. The table holds 262,144 live handles.
- **One call per connection.** A second one gets wrapper error 1014 at once and
  does nothing. Waiting would hide a client bug. database/sql already
  serializes, so G2 should never see it. Requests stay the way to cancel from
  another thread.
- **Close** ends the connection's statements too, so their handles return 1013
  afterwards. That differs from the Blood API, where a retired statement still
  has to be finalized. Statements left open still make close report SQLITE_BUSY.
- **Results.** A trapped export returns 0, so 0 never means success here.
  Success is 101, or 100 for a row. A trap becomes wrapper error 1016 with an
  unknown outcome. Treat the connection as bad and never repeat the call. The
  busy mark is set and cleared inside one C call, so a trap cannot leave a
  connection stuck, and closing it still rolls back and frees its locks.
- **Buffers** belong to the caller and are used only during the call. SQL, paths
  and bindings are copied. A short output buffer gets what fits and the whole
  length. No pointer into SQLite crosses the boundary.
- **Shutdown** is final for the process. It refuses new calls, cancels all
  requests, waits for running calls up to a limit and closes everything. Calls
  without a request cannot be stopped, so give each long call one. Pools close
  their own connections and do not need it.

The private mode without durability has no number in the ABI. A column call
returns storage class and value together. Fetching several cells or rows per call
was left out, G2 should measure crossings first.

Two SQLite copies in one process drop each other's POSIX file locks. Tests that
read a file with modernc must first close every Blood handle on it. The same
holds for any process that links both drivers.

20,000 to 50,000 calls, each on a new OS thread and half of them trapping, left
peak RSS at about 22 MB. It was the same without the leave call, so this shows no
leak but does not prove that leave frees anything.

Run `bash tools/blood-sqlite/checks/G1.sh` with the F2 prerequisites, Go and the
module cache. It stresses the table under ThreadSanitizer and AddressSanitizer,
runs the Go tests in `checks/g1` against the release library, repeats a trap
after SQLite's work in a test-only build and ends with S2.
