# bloody-sqlite

SQLite without garbage in Blood: a small linear wrapper over the SQLite 3 C library for programs that manage
their own resources. A connection (`Db`) and a prepared statement (`Stmt`) must be closed on every path.

Blood ships a SQLite package of its own, `bsqlite`. This one compiles the original C sources of SQLite and makes
the compiler check that everything opened is closed. See [Compared with bsqlite](#compared-with-bsqlite) for
measured numbers and what each supports.

## What it can do

- open a database for new output (`open_new`, written beside the final file as `path.part` and renamed by
  `finish` after `PRAGMA quick_check` by default; a caller may skip the check only when the part is a copy of a
  checked file and only its own rows were written), for editing (`open_edit`, write-ahead log), or for reading
  (`open_read`); continue an unfinished new file with `reopen_new`; take a snapshot including committed WAL
  pages with `open_part_copy` (both values of `force_copy` use SQLite backup). Pause writers until publication
  and close all source connections before `finish`;
- run statements (`exec`), transactions (`begin`, `commit`, `rollback`), prepared statements with null,
  integer, real, text and blob parameters (`prepare`, `bind_*` including `bind_f64`, `step`, `reset`,
  `finalize`), read columns as signed 64-bit integers, real numbers (`column_f64`), UTF-8 text or bytes,
  and ask for the rows changed by the last write (`changes`) or the last inserted row's id
  (`last_insert_rowid`);
- insert a whole table of `u32` or `i64` columns in one call (`insert_columns_u32`, `insert_columns_i64`)
  or one text column from byte offsets (`insert_text_column`);
- copy a database file, using a file-system clone when possible (`copy_file`), check a connection with
  `PRAGMA quick_check` (`check_text`), and pass the raw connection handle to other C code (`handle_of`).

## What it cannot do

- share a connection or its statements between concurrent operations;
- load SQLite extensions (`SQLITE_OMIT_LOAD_EXTENSION`), stream large blobs, call SQLite's backup API directly, or
  register custom SQL functions;
- change SQLite's compile options from Blood; they are fixed in `src/c/db_sqlite.c`;
- avoid the C compiler and linker for its implementation.

## C library

`capi/` exports the driver as a shared library for C and cgo. Build it from this directory with

```sh
blood build capi --release --cdylib --emit-header bsqlite_v1.h -o libbsqlite_v1.dylib   # .so on Linux
```

Include `capi/bsqlite_client.h` and call its `bsqlite_*` functions. That header states the rules for threads,
handles, buffers and traps. The library exports only `bsqlite_v1_*` and Blood's thread and trap functions.
`capi/bsqlite_v1.h` is the generated header, kept in the source tree so that a change to the ABI shows up in review.

## Compared with bsqlite

`bench/run.sh` builds both in a temporary workspace and runs the same workload with the same SQL: WAL,
`synchronous=FULL`, `fullfsync=ON`, a page cache of 8 MiB and prepared statements. It inserts 1,000,000 rows
(integer key, 20-byte unique text, integer) in one transaction, creates an index on the text, does 100,000
lookups by it, one `GROUP BY` over all rows and 1,000 transactions of one row each. Each program also reads the
other's file, and the script stops when the two disagree on a check value.

Measured on one Apple Silicon Mac, macOS 27.2.1, 2026-12-26; three runs, lowest and highest:

| Measurement | bloody_sqlite | bsqlite |
|---|---:|---:|
| Insert 1,000,000 rows (ms) | 227-229 | 245-257 |
| Create text index (ms) | 229-240 | 598-610 |
| 100,000 index lookups (ms) | 96-97 | 106-110 |
| `GROUP BY` over all rows (ms) | 119-133 | 16.4-16.7 |
| 1,000 one-row transactions (ms) | 3220-3361 | 3142-3560 |
| Build time of the program (s) | 8.1-8.2 (7.4 of it SQLite, then built once) | 3.6-3.9 |
| Binary size (MB) | 1.5 | 4.9 |
| Peak resident memory (MB) | 33 | 46-47 |

`fullfsync=ON` matters on macOS: without it SQLite calls `fsync`, which does not wait for the disk as long as
what bsqlite does by default, and the one-row transactions then look many times faster here than in bsqlite.

| | bloody_sqlite | bsqlite |
|---|---|---|
| What it is | Blood wrapper over the vendored SQLite 3.53.3 C implementation through FFI | SQLite 3 file reader, SQL engine, rollback-journal and WAL writer in pure Blood |
| Can do | SQLite's SQL surface with FTS5 enabled; opens new/edit/read files, atomic `open_new` with `finish` and `quick_check` by default, file cloning, prepared statements, typed/column insert helpers, raw handle for other C code | Reads SQLite 3 files and WAL/rollback journals; SELECT/VALUES/non-recursive WITH, joins, set operations, grouping/ordering/limits, aggregates with FILTER, window functions, scalar/JSON1/date-time functions, built-in `json_each`/`json_tree`, RETURNING, upserts, foreign keys, ALTER TABLE, triggers, views, `VACUUM`/`VACUUM MAIN`, limited FTS5, rollback-journal and WAL writes, C ABI and Wasm snapshot |
| Cannot do | Share a connection between concurrent operations; load SQLite extensions; stream large blobs; call SQLite's backup API directly; register custom SQL functions; change compile options from Blood (they are fixed in `src/c/db_sqlite.c`); avoid the C compiler/linker | `WITH RECURSIVE`; RIGHT/FULL/NATURAL joins; `REGEXP`; `MATCH` outside non-negated FTS5 queries (including `NOT MATCH` and schema expressions); custom collations; virtual tables except restricted FTS5 and built-in `json_each`/`json_tree`; UTF-16; `VACUUM INTO` and `VACUUM` targets other than MAIN; ATTACH/DETACH; ANALYZE; EXPLAIN/EXPLAIN QUERY PLAN; ORDER BY inside aggregates; `json_group_array`, `json_group_object`, `json_pretty`, `jsonb_*`; general correlated subqueries beyond plain per-row SELECT projections; TEMP objects and trigger-body restrictions apply |
| Write conditions | SQLite's own conditions and compiled options | Writes require UTF-8, schema format 4 or an empty file, usable size >= 480 and no auto-vacuum; unsupported schema objects such as expression indexes are refused. WAL frames per generation are capped at 262,144 (1 GiB at 4 KiB pages), and writers need a private directory with the documented sidecar/locking rules |
| Concurrency and callers | Serialized SQLite, one owner per connection through statement and transaction cleanup | POSIX/Windows file locking for readers and one writer; C ABI (`bsqlite_*`, not SQLite's ABI) and Wasm snapshot without file access |

**Where each is better, in this test.** bloody_sqlite made the index about 2.5 times as fast, used less memory
and gave a smaller program. Inserts and lookups were only about 10% faster, and one-row transactions were the
same, because the disk decides them. bsqlite was about 7 times as fast at the `GROUP BY`, builds faster from
nothing, and needs no C compiler, linker or `ffi`. Choose bloody_sqlite for SQL that bsqlite refuses (see the
table) or for SQLite's own C code; otherwise bsqlite is the simpler choice.

## Requirements

Blood `0.0.25`.

The package needs these C files, all inside the package:

- `src/c/db_flat.c`: the wrapper bound by `extern service DbFlat`;
- `src/c/db_sqlite.c`: the single place that includes the SQLite amalgamation with its options;
- `vendor/sqlite/sqlite3.c` and `vendor/sqlite/sqlite3.h`: SQLite 3.53.3 (see `vendor/sqlite/README.md`).

`package.blood` names the two `.c` files as C sources, the include folder `vendor/sqlite` and the symbols `bsq_*`,
so there is no separate build step. A user depends on it with `allow_ffi: true` and provides its C service in
`main`. Blood does not keep compiled C, so every build compiles SQLite again: about 13 seconds more on an Apple
Silicon Mac.

## Take it from GitHub

```text
blood pkg add https://github.com/cajasmota/bloody-sqlite.git --name=bloody_sqlite --rev=COMMIT --allow-ffi --caps Fs,Clock
```

## Example

Put this package in a folder named `bloody-sqlite` and create `workspace.blood`:

```blood
Workspace {
    members: [".", "bloody-sqlite"]
    toolchain: "0.0.25"
}
```

Create `package.blood`:

```blood
Package {
    name: "example"
    entry: "app.main"
    deps: [Dep { name: "bloody_sqlite", source: .Path { path: "bloody-sqlite" }, allow_ffi: true }]
}
```

Create `main.blood`:

```blood
namespace app

pub fn main() -> u8 needs { std.sys.Clock, std.sys.Env, std.sys.Fs, std.sys.Stdio } {
    provide { bloody_sqlite.DbFlat } {
        let out = try {
            let t = std.r#test.TempDir.with_prefix("bsq")?
            defer std.r#test.TempDir.close(move t)?
            let path = std.r#test.TempDir.join(t, "example.db")?
            let db = bloody_sqlite.Db.open_new(path)?
            let made = try {
                db.exec("CREATE TABLE item(name TEXT, n INTEGER)")?
                db.begin()?
                db.exec("INSERT INTO item VALUES ('a', 1), ('b', 2), ('c', 3)")?
                db.commit()?
                let q = db.prepare("SELECT count(*) FROM item")?
                defer q.finalize()?
                let _ = q.step()?
                "count=${q.column_i64(0)?}\n"
            } catch {
                bloody_sqlite.DbError { code, text } => "sqlite $code: $text\n",
            }
            let done = try { db.finish()?; true } catch {
                bloody_sqlite.DbError { .. } => false,
                std.sys.IoError { .. } => false,
            }
            if done { made } else { "finish failed\n" }
        } catch {
            std.sys.IoError { .. } => "io error\n",
            bloody_sqlite.DbError { code, text } => "sqlite $code: $text\n",
        }
        let ok = try { std.sys.Stdio.write_out(std.bytes.of_str(out))?; true } catch { std.sys.IoError { .. } => false }
        if ok { 0 } else { 1 }
    }
}
```

Build and run it from the workspace folder:

```sh
blood build app.main -o app
./app
```

It prints:

```text
count=3
```

The same idea is in `example/`, which is its own workspace member and is built and run by `tools/check.sh`.
