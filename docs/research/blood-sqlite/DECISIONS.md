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

The check of this task was retired once the shipped library existed (see
[Trimmed checks](#trimmed-checks)). It rebuilt the pinned spike with two extra
test exports on macOS arm64 and emulated Linux amd64, and ran its original Go
client before an extended probe. `spike.sh` still runs that client.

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
tools and a C compiler. Stage the matching archive from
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
WHERE clause stops normally. The last phase of a VACUUM, which copies the new
file back, does not stop either and then reports success. An autocheckpoint runs
after its commit is durable, so cancellation stops the copy and the write still succeeds.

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
after SQLite's work in a test-only build.

## G2 • database/sql driver

`internal/bloodsqlite` is the driver, behind the tag `bloodsqlite`. The untagged
build does not see it and stays free of cgo. Selecting it in the application is
A1. `tools/blood-sqlite/build.sh OUT` builds the library and writes `OUT/go.env`
with the linker settings, `tools/blood-sqlite/test.sh` runs the tagged suite.

**Batches.** One crossing costs 34 ns on an M4, reading a connection's state
163 ns and starting and releasing a request 116 ns. One call per cell made a
1,000-row scan take 1,354 µs against 493 µs for the whole reference scan, and a
lookup 2.80 µs against 2.71 µs. So the ABI got `bsqlite_v1_fetch` and
`bsqlite_v1_execute`, which bind, step and read in one call. Values are packed as
a storage class and its bytes. The additions raise the library revision to 2 and
the driver refuses to compile against 1. The first batch is one row, because a
caller may want no more and the next can be costly to find. The second is 32
rows, later ones fill 32 KB. A row that an endless search finds late can
therefore reach the caller later than it was found.

**Differences from modernc.org/sqlite**, all of which turn a silent mistake into
an error or keep one from happening:

- Unknown DSN parameters, `time.Time`, named arguments, a wrong number of
  arguments and arguments to a script are errors. A script with parameters is
  refused by the library, where SQLite would read them as NULL. A1 has to check
  the DSNs of every call site against `parseDSN`.
- A statement that can write runs to its end before its query returns. Its rows
  are buffered, so a RETURNING row is never of a write that failed later, and
  closing the rows early or a context that ends does not decide its outcome.
- When SQLite itself rolls a transaction back, for example after a cancelled
  write, the `sql.Tx` refuses further statements and Commit with code 516.
  Otherwise they would commit one by one. This covers `BeginTx` only. Code that
  sends BEGIN through a `sql.Conn` has no such guard, which A2 must look at.
- A connection that is still in a transaction does not go back to the pool.

**Failures.** SQLite's are `*Error` with `Code()`, like the reference. The
library's own are `*LibraryError` without `Code()`, so that they never pass for a
SQLite code. After a trap, or an unexpected handle error, the outcome is unknown.
The call returns the error and never `driver.ErrBadConn`, because database/sql
would repeat it. Only the check before the next use returns that.

**Settings.** The library gives each connection 8 MiB of page cache. The driver
sets SQLite's default of 2,000 KiB, as the reference has, since pools hold many
connections. Durability is always synchronous=FULL.

A kept PRAGMA statement takes effect every time it runs, although SQLite's
program for it runs once, because SQLite compiles it again. The statement cache
needs no exception.

**Benchmark.** SPEC.md treats a noisy baseline as unresolved. `perf/compare`
calls the reference noisy if the quartiles of its own rounds are more than a
factor of 1.5 apart in any limited metric, whatever the ratio is. An interim
version let such a metric pass if the 95% interval of its ratio was inside the
limit. That was a loosening without the maintainer's approval and is gone.
There are 15 paired rounds, SPEC.md asks for five. The script measures nothing
unless the load falls below a third of the cores within five minutes, and at the
end it may be at most one above that, for the benchmark's own process. A journal
run is 60,000 requests. With 10,000 it took 0.6 seconds, and a few storage
stalls decided its throughput. Memory growth fails if the peak at the end of a
run is more than 1.10 times the peak at half.

**On the maintainer's Mac the benchmark depends on the disk.** Of 17 runs eight
passed, eight were unresolved and one failed with journal requests/s at 0.733.
After the maintainer freed disk space it was seven passes and two unresolved, and
three passes in five for the whole G2.sh. The last two of those were made in a
row under a rule set before them, that both had to pass. The other 15 limited
metrics are well inside their limits.

The cause is fsync calls that stall for about 300 ms. Both engines make the same
number of fsyncs and writes, but Blood stalls more often. Two thirds of that goes
away when Blood is slowed to the reference's pace, the rest is unexplained. While
the disk stalls, Blood's journal throughput is about 0.96 of the reference, so a
run can land on either side of 0.95. Without stalls it is about 1.15, as in the
last two runs. More rounds would not help, because the reference's spread does
not shrink with them. Slowing the
driver down or syncing less would clear the gate for the wrong reason, so
neither was done. An END or `--verify` run on this Mac can therefore be
unresolved or fail with unchanged code. The runs and experiments are in the README below.

Run `bash tools/blood-sqlite/checks/G2.sh` with G1's prerequisites on an idle
native machine. The results of its benchmark and how to repeat only that are in
`tools/blood-sqlite/perf/README.md`. Linux amd64 has not been measured.

## A1 • Build selection

`internal/sqlitedriver` picks the driver of both database files by build tag.
Without a tag it is modernc.org/sqlite, with `bloodsqlite` the Blood driver. A
build links and registers only that one. Everything in `cmd` and `internal`
opens databases through it, tests too, so a tagged test cannot pass on the
reference engine. An environment variable or a config key was rejected. Both
drivers would have to be linked, a wrong value would need a fallback or an
error, and two SQLite copies in one process drop each other's file locks.

**Failing closed.** The tag without cgo does not compile. A tagged flip without
`libbsqlite_v1` stops in the loader, before main, and creates no file. An open
that names `"sqlite"` in a tagged build is an unknown driver.

**DSNs are unchanged.** G2 left it to A1 to compare them with `parseDSN`. As the
library sees them:

| Open | Mode | WAL | Foreign keys |
| --- | --- | --- | --- |
| journal, also while migrating | create | set | on |
| version check, backup and snapshot copy, their checks | create | unchanged | off |
| administration | existing | unchanged | on |
| preview, no WAL beside the file | immutable | unchanged | off |
| preview of a staged copy with its WAL | live read-only | unchanged | off |
| market | create | by a later PRAGMA | off |
| market read-only | immutable, or live read-only beside a WAL | unchanged | off |

All wait up to 5,000 ms for locks. "Create" for the checks is what the reference
does too. Their callers make or stat the file first.

**The application needed no changed statement.** Seven test fixtures passed one
argument list to several statements, some of which take fewer. modernc.org/sqlite
ignores the surplus, the Blood driver refuses it. The fixtures were corrected and
the driver was not loosened. No production statement hit this in the suites, but
one that no test reaches could.

**Pools and the write queue** are the existing ones, one `sql.DB` per file and
`writeQueue` for the journal. `connections_test.go` adds what no test covered,
on both drivers: readers beside each other and a writer, draining at Close,
settings of a replaced session, and a no-wait writer against an admitted one.

`build.sh` now also writes `OUT/bin/flip`, which finds `../lib` relative to
itself. Packaging it is P1.

**Proof.** `checks/A1.sh` runs the same commands with both builds under a
preloaded tracer of the library's open, exec and prepare exports. It compares the
opens with the table above except the live market read, which has a test in
`internal/store`, and requires a statement of the application on each, since the
driver itself runs one PRAGMA. The reference must leave the trace empty, both must
print the same, and each must read the other's files. flip web is not started
there. Its handlers run in the tagged suite, the packaged server in P2. The Linux
variant of the tracer, with LD_PRELOAD, has not been run.

## A2 • Transactions and sessions

The journal opens its transactions with `BEGIN IMMEDIATE` on a `sql.Conn`, not
with `BeginTx`. The runners in `internal/journal/scoped.go`, the migration, the
session commit and the market roll-up stay as they were, on one pinned
connection each. A2 closes the gaps in how they end.

**A transaction SQLite ends by itself.** It rolls back everything when it
interrupts a write, for example. G2 guarded only `sql.Tx`. After a statement had
opened the transaction, whatever the body did next was committed on its own. The
Blood driver now refuses every statement with code 516 until the owner sends
`ROLLBACK`, which then succeeds. `ROLLBACK TO` and `COMMIT` do not count. A
connection returned without that ROLLBACK is closed.

To know that a transaction was open, the driver reads SQLite's state after each
script, each failure and each prepared statement that does not start with a
keyword known to leave transactions alone. A comment in front of BEGIN therefore
costs a call and hides nothing. Ordinary prepared statements cost nothing more.
One script that both opens and loses a transaction is reported as failed, but
what follows it is not refused. One that commits and then fails does stop the
connection until ROLLBACK, although its commit stands. No caller sends either.

**Faults in the shared code**, which both builds had:

- A failed `ROLLBACK` was ignored. The reference driver then put the connection
  back into the pool with the write lock held. Now the connection is discarded,
  and closing it rolls back. The Blood driver already refused such a connection.
  On the reference a transaction that SQLite had ended also reports an error
  here, which now costs it a connection.
- An error from `BEGIN IMMEDIATE` was taken to mean that no transaction was open.
  The reference driver reports a context that ends during the call even if BEGIN
  has succeeded. The connection then went back with the write lock held, and
  stopped every later writer. A browser that disconnects can cause this, most
  easily in the no-wait runner, whose next PRAGMA clears the interrupt flag that
  makes the driver drop a connection. Now a failed BEGIN is rolled back too. A
  BEGIN that never ran makes that ROLLBACK fail, which costs the connection. The
  journal skips it for SQLite's busy, which comes before a transaction opens and
  is routine for no-wait writers. The roll-up does not, since busy there means
  five seconds of waiting. Blood reports a completed BEGIN as a success.
  `BeginTx` is not affected on either driver.
- The restore of `busy_timeout` and `foreign_keys` was only set up after the
  change had reported success. A change that applied and then reported an error
  left the pool with no timeout, or with foreign keys off. It is set up first now.
- The migration did not check that foreign keys were off. With them on, a step
  that rebuilds a parent table deletes its children. It now reads the setting
  back before BEGIN and stops if it is still on.

These change the production build too, but only after such a failure, except that
opening a journal reads one more PRAGMA.

**Not changed.** A commit whose answer is lost is reported once as a failure and
never repeated. The reference driver has no guard for transactions SQLite ended,
and its writers wait out the busy timeout when another process holds the lock,
whatever their context says. Blood stops at the deadline. The market's
snapshot reads needed no change. Their new test commits a collector's writes
between the reads of one transaction.

Run `bash tools/blood-sqlite/checks/A2.sh` with G2's prerequisites, without the
idle machine. It runs the same named tests on both drivers, with `-race` on
Blood, then those of the driver.

## A3 • Statement cache and loops

The cache in `internal/journal/stmt_cache.go` and the loops of `internal/store`
stay as they were. Both already did what the README asks on both drivers. A3
adds the proof, the benchmark and the check of the bulk helpers.

**Cache.** 128 statements a connection, the same number as before. A kept
statement follows schema changes from any connection, survives its own failures
and ends its snapshot when rows are left early. Without the cache two small
journal-like queries take about 1.5 to 2.1 times as long on the reference and
1.7 to 2.1 times on Blood (`BenchmarkStmtCache`, three runs), so it earns its
place on Blood too.

**Loops.** `InsertWindow` and `rollUpHour` compile their insert once and bind
every value of every row, so a missing price is never the one of the row before.
A refused row takes the whole window back. The market-wide reads follow the
primary key without a sort. A one-item read does sort, but only the rows of that
item. A scan ten times as long needs no more memory.

**The bulk helpers of F9 stay as they are, unused.** They ignore failed binds and
cannot store a missing price. The loops are faster than the reference without
them. What a helper could still save was not measured. `checks/A3.sh` builds the
library without their C code. It links, so nothing in it can call them, and the
library is the only C code in QFA. Enabling them needs the work of F9 first.

**Rewriting a row with the same values** writes nothing on Blood but one page on
the reference. SQLite skips the write unless it is built with
SQLITE_ENABLE_PREUPDATE_HOOK, which modernc.org/sqlite is. Changed rows are
written by both. Tests and benchmarks that need a write must change a value.

**Benchmark.** `G2-perf.sh loops` runs the loops of `internal/store` with the
harness, limits and noise rule of G2, with five pairs. That is SPEC.md's minimum,
and the ratios are far from the limits. The reference takes four times as long
for a window. About half of that gap comes from the trigger on `five_minute`,
for which its allocator asks the system for memory on every row.

Run `bash tools/blood-sqlite/checks/A3.sh` with G2's prerequisites on an idle
native machine. Its last step takes five to ten minutes. Results and rules are in
`tools/blood-sqlite/perf/README.md`. Linux amd64 has not been run.

## A4 • Operations and export

Backup, restore, deletion, administration and the research export needed no
change. Their SQL runs through Blood as it is, on the connections A2 left
pinned. A4 adds tests of what they had left to chance, on both drivers, and
runs the compiled commands.

**Copies.** `internal/journal/operations_test.go` damages, cancels and blocks
real copies where earlier tests injected an error. A snapshot has the commits
that are only in the WAL, which a copy of the main file lacks. The target of
`VACUUM INTO` stays a bound value, so quotes in its path are harmless. A copy
that ends early or fails quick_check is removed if it is a snapshot and kept if
it is the backup of an upgrade. A restored copy fails its check while a reader
keeps frames in the WAL, after the busy timeout of five seconds.

**A failed export** closes its connection, and that is what ends the attachment
and the temporary tables. The DROP and DETACH before it are best effort. When a
context ends inside the transaction, database/sql may still be rolling back
while they run, and then they can fail. Nobody else gets that connection, so this was
left as it is. The test counts open files instead of looking for the tables. A
snapshot beside an open journal cannot be tested that way, because SQLite keeps
the file open for as long as another connection holds a lock on it.

**The journeys of `e2e`** for these commands need no Caddy and no network, so
the gate runs all 32 on the Blood flip. The harness writes and reads the same
files with the reference driver. They would pass on either, so A1's tracer runs
along, and `checks/a4` requires one connection per operation that was opened the
right way and compiled its statements in order. An empty trace must fail. The
other e2e tests, and the packaged layout, stay with P2.

**Signals.** SIGTERM during the copy stops both builds with exit code 1 and
takes the plaintext along. The Blood runtime does not get in the way of Go's
handler.

Comparing the results of both builds row by row, and restoring one build's
backup with the other, is V3.

Run `bash tools/blood-sqlite/checks/A4.sh` with G2's prerequisites, clang and the
module cache of `e2e`. It needs no idle machine and takes under two minutes.
Linux amd64 has not been run.

## V1 • Parity of SQL, schema and migrations

No production code changed and no difference between the drivers was found. Two
copies of SQLite in one process drop each other's file locks, so
`checks/v1/probe` is built once with each driver and `checks/v1` compares what
the two programs print. A dump has every schema object, every row with the type
the driver gave it, integrity_check and foreign_key_check. Each build also dumps
the other's files.

**Migrations.** `TestUpgradeFromEveryGolden` in `internal/journal` takes a
populated journal of every retained version, v13 to v59, through all its steps
at once. Until now some steps had tests of their own, and only the last one was
checked against the whole journal. It runs in both suites and compares schema,
rows and AUTOINCREMENT counters with what the steps promise. Values that a step
drops or changes on purpose are listed in `upgradeRewrites`, which the test of
the last step shares. The gate keeps the files and repeats the upgrade on the
backups of the other build, which is what happens when Blood first opens a
production journal, or the reference an older one that Blood wrote. All four
results are the same, with one clock and one source of ids.

**Statements.** `testdata/journal.sql` covers the README's list on the current
schema. Each statement states its result, so two builds that are wrong together
fail as well. Extended codes and SQLite's own messages are the same. Only the
prefix that a driver puts in front of a message differs, and nothing reads it.

**Owners.** Two Accounts with two Characters each reuse every id through the
public API of `internal/journal`. Each Portfolio reads only its own numbers, and
deleting one Account leaves the other's rows as they were.

**Races.** Two processes of each build ask for the same request keys on one
journal. One answer is stored for each key and all four processes give it. This
also shows that the two copies of SQLite respect each other's locks.

**The whole suite** runs on both drivers in END, and the outcomes are compared down to
the subtest. The candidate has one more test in `internal/journal`, for a
guard that the reference lacks (see A2), and its own package. The 15 skipped
tests are listed by name in `checks/end/suites`. They need an environment variable
and none is about storage. Another skip fails the gate.

**Not covered.** The seeded journals have one trading Account, so a migration
that mixes up Accounts would not show. The steps are the same Go code on both
drivers. Crashes and disk faults are V2, restoring backups V3.

Run `bash tools/blood-sqlite/checks/V1.sh` with G2's prerequisites, as an
unprivileged user. It needs no idle machine. Linux amd64 has not been run.

## B1 • Refused completions

F8 says that a write is rolled back if its completion was requested but
rejected. `run_write` kept to that for a bad request ID but not for a result
buffer of the wrong size. It answered BAD_ARG, then reset the statement, and
that committed the paused write. In a transaction the rows stayed in it for the
next COMMIT. Now every failure of the call takes the paused write back first,
and with it the enclosing transaction, as for a bad request ID. If no write is
paused, a refusal leaves the transaction alone. The Go driver uses `execute` and
`fetch`, not `run_write`, and was not affected. Signatures and the library revision are unchanged.

Calls that are refused before they reach the statement still change nothing: a
bad handle, a connection in use or a missing error buffer. The write stays
paused, and an ordinary reset or finalize then commits it as F8 describes.
`execute` and `fetch` with a wrong size of `out` or `info` are the same.

G1 runs the tests in `checks/g1/run_write_test.go`. Linux amd64 has not been run.

## B2 • Refused rebinds

F7 says that a failed rebind leaves its slot unbound. `bsqlite_v1_bind` refused
an unknown storage class before it reached the statement, so the old value
stayed bound and the next step ran with it. An unknown class now goes through
the same slot check as every other bind. The slot is unbound, other slots keep
their values, and stepping fails with "missing statement argument" until the
slot is bound again. A slot number out of range is now reported as such, before
the class, as for a bad text length. On a statement that has started, the bind
is refused and changes nothing. Signatures and the library revision are
unchanged.

`fetch` and `execute`, which the Go driver uses, were not affected. They unbind
each slot before reading its class and reset the statement when an argument is
refused.

Calls refused before they reach the statement still change nothing: a bad
handle, a connection in use, a missing error buffer or a null pointer with a
length, which traps.

G1 runs the tests in `checks/g1/bind_test.go`. Linux amd64 has not been run.

## B3 • Stopped retries

`bsqlite_v1_fetch` keeps a row that did not fit for the next call. That call
packed the row without looking at its request, so a cancelled or expired request
still got it. Now the row counts as one that was just found: if the request of
the retry has stopped, the call returns 9 or 1010 with no rows, a paused write is
taken back and the statement is reset. Only the request of the retry matters. If
another one found the row and was cancelled since, the row is delivered.

As F6 requires, a PRAGMA that took effect is still reported after a stop. The
VM shows this for checkpoints and journal modes. For an assignment such as
`busy_timeout=123`, the first call accepts the setting, so the statement
remembers that its waiting row is about one. A call without a request does not
watch settings. If it ran the assignment, a later retry with a stopped request
reports the stop although the setting has changed.

The check runs once per retry and not for every row. The Go driver retries
under the same request, so a context that ends in between now stops it there.
Signatures and the library revision are unchanged.

G1 runs the tests in `checks/g1/fetch_test.go`, and G2 races the C code under
sanitizers. Linux amd64 has not been run.

## V2 • Crashes, faults and contention

`checks/v2` drives processes of both builds of `checks/v1/probe` on the same
files. Every crash is examined by both builds, each on its own copy, and both
must find the same whole transactions, integrity_check=ok and no foreign key
violation.

**One fault was found, in the library.** An open that leaves the journal mode
alone read the mode before and after its setup and refused the file with wrapper
error 1009 if the two differed. They differ when another process converts the
file to WAL in between. Two flips that start on a new journal at the same moment
do that, since the version check opens the file without WAL. 60 repetitions of
the start test produced 9 such failures. With the fix, 60 produced none. The
mode is now read once, after the setup, and only "off" is refused. An open that
asks for WAL still has to get it. `checks/F4.c` converts the file at exactly that
point. Signatures and the library revision are unchanged.

**Crash points.** `checks/V2-fault.c` is preloaded and logs each write, sync and
truncation of the main file and the WAL. The test rebuilds the files after every
single change of a workload with commits, spilled frames, a rollback and three
kinds of checkpoint. It keeps all writes, as after a kill, and then loses those
that were not yet synced, in four ways including single sectors of 512 bytes, as
after a power loss. The same check must report losses for a writer with
synchronous=NORMAL and for a checkpoint whose WAL is gone. Real kills at chosen
calls, at random moments of `internal/journal` and `internal/store` and during an
upgrade come on top, since only they leave a real `-shm` file and a surviving
process behind.

The model believes the disk when a sync returns. On macOS fsync does not empty
the drive's own cache. SQLite needs `PRAGMA fullfsync` for that. Neither build
sets it, so both have the same exposure there, and this was not changed.

**Faults.** Both builds return the same codes: 13 for a full disk, 778 for a
failed write, 1034 for a failed sync, 1546 for a failed truncation. EIO on a read
is 11, because SQLite takes it for a damaged file, other read errors are 266. A
commit whose sync failed is reported as failed and is invisible to everyone, but
its frames are in the WAL. If the machine stops before the next write, recovery
may bring it back whole. That is SQLite's behaviour on both drivers and the
reason not to take a failed commit for proof that nothing was stored.

A checkpoint that fails while a connection closes is not reported. The restored
copy is still safe, because `CheckRestoredCopy` runs a checkpoint of its own and
reports that one.

**Not covered.** The library calls of the reference can only be intercepted on
macOS, so on Linux the injected faults reach the candidate alone. Kills and
contention use both there too. No real power loss, full volume or network file
system was tried.

Run `bash tools/blood-sqlite/checks/V2.sh` with the prerequisites of `build.sh`,
F4 and S2. It needs no idle machine and takes about two minutes. Linux amd64 has
not been run.

## V3 • Backup, restore, deletion and privacy

No production code changed and no difference between the drivers was found.
`checks/v3` runs both compiled flips on the same journals with `FLIP_NOW` and
compares files, reports and refusals. Each result is also compared with what the
fixture says it must be, since most of this is Go code that both builds share.
`testdata/account.sql` fills every table for two Accounts, and an empty one fails
the test.

**Backups.** Either build's backup, taken while a commit is only in the WAL,
restores on either build to the same journal, with the same receipts, fresh
resets and Stripe obligations. So do the backups of every older schema version.
Those of v13 to v20 with trading records are refused by both, because
`restore-check` cannot be told which Character they belong to. A backup taken
while the other build commits is a prefix of its commits.

**Deletion** is compared row by row. Only the anonymous security events and the
cancellation may be new, and no other row may move.

**Exports** get their ids from `crypto/rand` and `uuid`. The `export` command of
the probe seeds both, so that the two exports can be compared row by row. The
exports of flip itself are searched for the text and numbers that only the
excluded columns hold. The same search finds them all in the journal.

**Messages.** The two drivers mark SQLite's text differently (see V1). One more
difference shows here: Blood reads page one when it connects, the reference with
the first statement. A file that is no database is therefore reported with
`journal: inspect PATH` in front on Blood. The code is 26 on both.

**Found on both builds and not changed**, since it is a choice about the product:

- A deletion leaves the text of the deleted rows in free pages of `journal.db`,
  and `restore-check` leaves it in the restored copy, until SQLite reuses the
  pages. `secure_delete` is off in both. Backups and exports are clean, because
  `VACUUM INTO` copies only live rows.
- The database of a research export gets the mode that the umask allows, usually
  0644. Its manifest, backups and restored journals are 0600.

**Zero timeouts.** Since F2 one connection at a time is set up in a process, for
all files together. An open without `_busy_timeout` tries once, so it can fail
with "connection setup busy" because of an unrelated file. flip always passes
5,000 ms. New code and tests that open files in parallel must do so too.

Run `bash tools/blood-sqlite/checks/V3.sh` with the prerequisites of `build.sh`,
as an unprivileged user. It needs no idle machine and takes about 90 seconds.
Linux amd64 has not been run.

## P1 • Release bundles

`tools/blood-sqlite/bundle.sh OUT` packs the candidate and the Go fallback from one
source tree, in the layout that `deploy/deploy-release.sh` installs today. That
script, `release.yml`, `deploy.yml` and `assemble-release.py` were unchanged, and the
gate failed if the deployment mentioned the candidate, until the maintainer chose it for
production on Jan 1, 2027. Since then `release.yml` ships `deploy/build-flip.sh`. Activation and rollback are in
`docs/blood-sqlite-release.md`.

**Names.** The deploy script takes a second release of the serving name for a retry
and keeps the installed flip. Two builds of one commit under its hash would thus
"switch" without switching. `RELEASE_ID` is 40 hex digits of the content's
checksum instead. The next pushed deploy cannot compare such a name with a commit
and therefore installs the Go flip, so the runbook pauses that workflow.

**Order.** The fallback is installed before the candidate. Then a schema upgrade is
done by the Go build, and the predecessor reads the journal. Otherwise the script
would refuse to roll back.

**Same bytes.** The library and flip-score were already the same from any
directory. flip was not: cgo's flags put the output directory into its debug
information and build ID. `build.sh` now leaves both out of flip. Tests still get
debug information. The bundles have no VCS stamp, since the containers have no
repository, and name their commit in a file. Other versions of Clang, the C
compiler or npm packages give other bytes. CI builds on Ubuntu 24.04 and the
local gate on Debian 12, so their archives differ.

**Resolver.** With cgo, Go may use glibc's resolver, which opens netlink sockets.
The units allow only AF_INET, AF_INET6 and AF_UNIX. The Linux candidate is built with `netgo` and
`osusergo`, as the static fallback behaves, so SQLite stays the only difference.

**flip-score** is built with the commands of `deploy/build-scorer.sh`, which has no
way to run the compiler under an emulator. On macOS both gave the same file.

**Linux on this Mac.** The Blood compiler runs under QEMU in an amd64 container, Go
is cross-compiled on arm64, and the results run in an amd64 `ubuntu:24.04`
container without network or added packages, as `nobody`, from a release that
cannot be written. Go's garbage collector and preemption signals are off there,
because S1 saw amd64 Go crash under emulation. The programs run on the QEMU of Debian 12,
not on Docker's own (see END). This checks SQLite, the library and
the packaging, not the Go runtime. On a Linux amd64 host the same gate runs
natively with both on.

**CI** is a workflow of its own. As a job of PR CI it would have decided about
production deploys. It runs P1 and the correctness gates on `ubuntu-24.04`, three
of them on macOS too, and no benchmark.

Run `bash tools/blood-sqlite/checks/P1.sh` with Docker on macOS, or natively on
Linux amd64 with `qemu-user-static`. `--host` on macOS needs no Docker, packs macOS
bundles and says nothing about Linux.

## V4 • Speed and memory of the releases

`tools/blood-sqlite/checks/V4.sh` builds both releases with `bundle.sh` and
compares them natively. Method, results and every complete run are in
`tools/blood-sqlite/perf/README.md`, the figures of each timed process in
`tools/blood-sqlite/perf/release/`. The limits are those of SPEC.md, and the rules for
noise and idleness those of G2. Neither was changed.

**Native Linux amd64 speed is unmeasured.** V4 has run on macOS arm64 only, which
SPEC.md allows. It must also pass on an idle native Linux amd64 host before the
candidate is used in production. The release runbook lists that as a prerequisite.

**What is timed.** flip has no command that repeats one query, so `cli` and `web`
time the flips of the releases from outside, and the other workloads call
`internal/store` and `internal/journal` in a client built from the same source
with the same flags and library. Quote, Prefilter and the scheduler's roll-up all read
through `Store.HourlyMetrics`, which is what `rollup` and `quote` time.

**Equal durability** is observed, not assumed. The traced clients read the pragmas
of each connection when it closes, and the gate fails unless both engines
had the same and every one had WAL and synchronous=FULL. `fullfsync` is off for
both, as in every flip on macOS, so neither waits for the drive's own cache there.

**Traces are separate runs.** Timing each driver call slows the fast workloads, so a
second client is built with an overlay in place of `internal/sqlitedriver`. The
production package has no hook. Rows visited come from SQLite's scan status, which
is a compile-time option that neither driver has. `V4-visits.c` runs the traced
queries in the same SQLite source with that option. The gate requires the same
query plans from both timed drivers, so its counts hold for both.

**Item reads** are compared by visits and not by time: a Quote must visit the same
rows among 1,786 and 17,860 items. A larger file has a colder cache, so a time
limit would say nothing about seeking.

**Growth of the WAL** is limited to 1.10 times the reference's. A fixed bound would be
wrong: while readers overlap, no checkpoint can restart the file, and it grows
with either driver.

**A build tag** keeps V4's part of the shared client out of the benchmarks of G2 and
A3. Its packages added about 6 MB to the reference's peak memory and 2 MB to
Blood's, which made those gates easier to pass.

**Sessions are in the fixture.** Checking a password takes 64 MiB, which would set the
peak memory of the web server and hide what SQLite needs.

**One failure ends a run.** The readers and the writer of `mixed` wait for each
other, so the first wrong or failed request cancels them all and is the error that
the client reports. The gate injects such requests. They need no database: damage
in a file fails every reader, and it is the single fault that once left the others
waiting for good.

**Kept results.** The gate evaluates them again and fails if they miss a limit or
do not give the kept table. Timings are not repeated by CI, which has no idle host.

## P2 • Release rehearsal

`tools/blood-sqlite/rehearse.sh` packs both releases with `bundle.sh` and runs them.
`checks/P2.sh` first shows that its rule for the results of e2e can fail, then runs
it. No production code changed. The runs on macOS arm64 found no difference between
the releases. The controller's run then passed in full: all 885 tests and subtests of
e2e on each release on macOS arm64, and the journeys on Linux amd64 under emulation.

**Where the journeys are.** `e2e/release_rehearsal_test.go`, behind the build tag
`rehearsal`. The harness of e2e starts the web server beside the scorer, signs in,
connects a Plugin and serves a Wiki, and it reads `FLIP_BIN` at every start, so one
test can change releases. As a compiled test it also runs in the Linux container,
which has no Go.

**Selection** is taken from A1's tracer, by process: `flip web` opened only
`journal.db`, `flip scorer` and `flip collect` only `market.db`, and each ran its
statements in the Blood library. The fallback must leave no trace. The journeys must
fail when either release has the other's flip, since everything else would pass. On
Linux the fallback is static and cannot be traced. There P1's inspection shows that
it needs no library.

**Taking over.** Six shifts, starting with the fallback. The Browser session, the
Plugin's credential and stored answers of the first last through all of them. One
shift of each release ends with SIGKILL, and the next release, not the test, recovers
its WAL. The test therefore reads only copies.

**Interrupted upgrades** use V2's injector in the real `flip web`: before the
transaction is in the WAL, between its commit and the sync, and in the checkpoint
when the server stops. The last journal version is upgraded. V1 covers the older
ones and V2 more points.

**"Twice"** in SPEC.md is read as once on each release. Both must pass the same tests.
One test may be skipped. It reads the memory of its own process, starts no flip and
skips where a sandbox blocks `ps`.

**Linux amd64.** On a Mac the rehearsal runs P1 for fresh Linux archives and then the
journeys on them in the container. The e2e module does not run there: it needs
Chromium, Gradle and the Go compiler, which crashes under emulation. A native Linux
amd64 host runs everything, and the runbook lists that before activation. CI does
not run P2.

Run `bash tools/blood-sqlite/checks/P2.sh`. `--host` on macOS leaves Docker out and
says nothing about Linux.

## END • Final audit

`checks/END.sh` runs after all other checks. It builds both flips from what git has,
with an empty Go cache, and runs the whole suite on each driver there. It then ties
the evidence to the commit: the Linux archives that P1 kept and the rehearsal of P2
must be of the tree that is checked, and their names and results go to
`.scratch/blood-sqlite/END/evidence.md`. No production code changed.

**Every statement was read by a program.** A1 left open that a production statement
which no test reaches could pass more arguments than it takes. Only Blood refuses
that. `checks/end` type-checks `cmd` and `internal` and compares the parameters
and arguments of each call. 489 calls match. Another 35 build their SQL or arguments
as they run. Those were read by hand, and all match. The test lists them, so a new one
can be read too. It also finds `time.Time`, named arguments and arguments to a
script, and must find each of those in `testdata/faults`.

**Open notes of earlier reviews, now closed:**

| From | Was open | Now |
| --- | --- | --- |
| A1 | A backup test needed umask 022, which `test.sh` and the controller do not set | The test sets the mode of its file |
| A2 | No test sent a textual ROLLBACK through a lost `sql.Tx` | The driver test does. It fails without the condition in `acknowledges` |
| A3 | A failed control had a misleading message | It says what failed |
| A4 | Three operator journeys were left out of the gate | It runs all 32 |
| B1, F6 | Two wrong or incomplete sentences here | Corrected above |
| V1 | `upgradeRewrites` named the wrong step for `request_hash` | It is under 43, the step that clears it |
| V3 | No security event had the deleted Account as its actor only | One has, and stays without its actor |
| V3 | `cmd/misses` and `cmd/profile` were untested on Blood | Same output as the reference on synthetic files, checked once by hand |
| P1 | `--host`, and P1 on native Linux, left the Go caches of `p1/steps.sh` behind, 1 GB a run. 13 runs had left 12.6 GB on a nearly full disk | Each step removes its files. A run leaves none |
| V4 | No test for the server that outlived a failed client | `TestFailuresEndTheServer`. It fails without either fix |

**Accepted, with the reason:**

- DROP TABLE, a DELETE without WHERE and the end of a VACUUM cannot be cancelled. The
  reference has the same engine.
- The bulk helpers of F9 stay unhardened, since nothing can call them.
- A part file that cannot be removed after a failed integrity check has no test. The
  mode has no number in the ABI, so flip cannot reach it.
- G2, A3 and V4 depend on an idle machine and a steady disk (see G2). An unresolved
  run is not a pass and is repeated. No limit was changed. It happened once in the
  controller's run for END: storage slowed down for both engines, and G2 passed when it was
  run again. It can happen again.

**For the maintainer to decide, the same on both drivers:** deleted text stays in
free pages of `journal.db`, and the database of a research export gets the mode that
the umask allows (see V3).

**Closed: a crash in P1 on emulated Linux amd64 was the emulator's.** In the controller's
first run of all gates for END, `flip journal backup` of the packed candidate ended with
SIGSEGV and an empty stderr. Docker's machine on this Mac emulates with QEMU 7.0.0. The same
backup was repeated there on the kept archives with a core limit of 0. Runs that ended with 139:

| Release | QEMU 7.0.0 of Docker | QEMU 7.2 |
| --- | --- | --- |
| candidate | 13 of 2,200 | 0 of 2,200 |
| Go fallback, without Blood or cgo | 7 of 2,200 | 0 of 2,000 |

- The fallback crashes in the same way, so the cause is not in the candidate. The difference
  between 13 and 7 is not significant.
- QEMU prints `qemu: uncaught target signal` when a signal ends the emulated program, unless
  it tried to write a core and failed. With a core limit of 0 it did so for a program that
  was ended on purpose, and for none of the 20 crashes. So QEMU itself crashed. The rule was
  read in the code of 7.2, and 7.0.0 kept to it in that control. The fault inside QEMU was
  not looked for.
- Another 200 runs of the candidate with the tracer had no crash, so the tracer has not seen one.
- On macOS arm64, 4,800 backups, and 7,200 cycles of open, write and close under sanitizers,
  found nothing.

This says nothing about native Linux amd64, which stays open below.

**Which QEMU runs what.** P1 and the journeys of P2 now start every flip and every test
program on the QEMU 7.2 of Debian 12, by name. P1 already fetched it for the Blood compiler.
The shell and the short-lived `flip-score`, which `flip scorer` starts, still run on Docker's.
The emulator registered in Docker's machine is shared with other projects and was not
changed. The gates do not repeat a crashed command or accept its status, since that would
also hide a fault of the candidate.

**Reading another crash.** P1 first ends a program with SIGSEGV and says whether the emulator
reports it. `A1-trace.c` reports a fault outside Go code, since Go says nothing about one on a
thread that it did not start, and a test makes such a thread fault to show it.

| On stderr | The fault was in |
| --- | --- |
| `trace: signal` and `trace: in FILE` | that file, in the emulated program |
| only `qemu: uncaught target signal` | the emulated program, or QEMU while it ran it |
| `QEMU internal` or nothing | QEMU |

**Open until a native Linux amd64 host has run them:** the speed and memory of V4, e2e
on the Linux archives, and the correctness checks other than P1 and the journeys of
P2. They are the open items at the top of the release runbook.

Run `bash tools/blood-sqlite/checks/END.sh` after P1 and P2 on the same tree. `--host`
leaves the evidence out. It needs no idle machine and takes about five minutes.

## Trimmed checks

Each task shipped a check that works by itself, and END reran them all. So a full
pass repeated the same work: S2 ran 15 times on macOS, both suites three times, P1
three times and the rehearsal twice. After END passed, the maintainer had the repeats
removed. No limit, driver or application code changed. A full pass now runs these once:

| Was repeated | Runs in |
| --- | --- |
| S2 inside F1 to F8, G1, G2 and V2 | S2 on the host, F1 on Linux amd64 |
| F2 and F4 inside F4, F6 and V2 | F2 and F4 |
| B1, B2, B3 | G1 requires their tests by name. F6, F7, F8 and G2 have the rest |
| Both suites in V1, END and after END | END, from a clean checkout, with V1's comparison down to the subtest |
| P1 and the rehearsal after END, P1 before P2 | P2, which runs P1 on a Mac |
| The shared rules of the benchmark judge in A3 and V4 | G2 |

`checks/ID.sh` alone therefore shows less than it did. Run the ones it builds on as
well, or `ralph.sh --verify`. A native Linux amd64 host needs the list in the
[runbook](../../blood-sqlite-release.md#collect-the-evidence), since P2 does not run P1 there.

**S1 is retired.** It tested a prototype library that does not ship. What it showed
is now shown of the shipped one:

| S1 | macOS arm64 | Linux amd64 |
| --- | --- | --- |
| Exported symbols | G1 | P1 |
| Library found beside the program, clear failure without it | A1, P2 | P1, P2 |
| Traps, threads that end after one, other threads meanwhile | G1 | P1, with G1's tests, new |

Its call overhead was printed and never judged. The numbers stay under S1.

**Assertions removed.** The kept results of V4 are no longer judged again, since
that only showed that the kept files agree with each other. P2 no longer compares the
first line of `BUILD`, which our own script writes. Its trace shows the driver, and END
still ties `BUILD` to the commit. Minimum numbers of tests are gone. Where one that
goes missing would matter, the check names it. A skip still fails.
