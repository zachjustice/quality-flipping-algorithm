# SQLite 3.53.3

Unmodified public-domain amalgamation and header from
[SQLite](https://www.sqlite.org/2026/sqlite-amalgamation-3530300.zip).
Both files retain SQLite's dedication. This release matches the Go control
and includes the [WAL reset fix](https://sqlite.org/releaselog/3_53_3.html).

Source ID is `2026-06-26 20:14:12 d4c0e51e4aeb96955b99185ab9cde75c339e2c29c3f3f12428d364a10d782c62`.

SHA-256 digests

```
646421e12aac110282ef8cc68f1a62d4bb15fc7b8f09da0b53e29ee690500431  sqlite-amalgamation-3530300.zip
87497ab605bedd0dbee27a209c1eeff8c89b229b13f921a7efdbb81a13f779fd  sqlite3.c
4ff81af4849acabc76fc8349abb926814395072617ca18e08800abf734ab7612  sqlite3.h
```

Blood 0.0.25 builds both C sources in package.blood with -O3 -w.
src/c/db_sqlite.c includes sqlite3.c with these settings

```
SQLITE_THREADSAFE=1
SQLITE_OMIT_LOAD_EXTENSION=1
SQLITE_ENABLE_FTS5=1
SQLITE_DEFAULT_MEMSTATUS=0
SQLITE_DQS=0
SQLITE_TEMP_STORE=1
SQLITE_OMIT_SHARED_CACHE=1
```

Each open requests FULLMUTEX. Separate connections can run concurrently.

## Updating

Download the official release ZIP over HTTPS into scratch. Extract it and
compare the source ID in sqlite3.h and the SHA3-256 of sqlite3.c
(`openssl dgst -sha3-256 sqlite3.c`) with SQLite's release log.
Record SHA-256 for the ZIP and both files with `shasum -a 256`.
Copy only sqlite3.c and sqlite3.h verbatim. Update both READMEs and the
linked engine test in db_tests.blood. From third_party/bloody-sqlite run

```sh
shasum -a 256 ./README.md ./db_tests.blood ./vendor/sqlite/{README.md,sqlite3.c,sqlite3.h} ./workspace.blood
```

Replace the corresponding entries in tools/blood-sqlite/fork.sha256
after reviewing the changes. Preserve upstream.sha256. From the repo root
run `bash tools/blood-sqlite/checks/F1.sh` with the prerequisites in
docs/research/blood-sqlite/DECISIONS.md.
