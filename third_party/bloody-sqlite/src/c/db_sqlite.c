// The one place where SQLite is compiled into the library. Its options are set here, before sqlite3.c is read, so no
// other C file sees them. The version, origin and checksums are in vendor/sqlite/README.md. Do not edit sqlite3.c.
#define SQLITE_THREADSAFE 1
#define SQLITE_OMIT_LOAD_EXTENSION 1
#define SQLITE_ENABLE_FTS5 1
#define SQLITE_DEFAULT_MEMSTATUS 0
#define SQLITE_DQS 0
#define SQLITE_TEMP_STORE 1
#define SQLITE_OMIT_SHARED_CACHE 1
#include "../../vendor/sqlite/sqlite3.c"

// sqlite3_db_readonly reports only the main b-tree. Check the same WAL
// flag as sqlite3WalBeginWriteTransaction without taking a writer lock.
// Private to the pinned engine and called only during exclusive open.
int bsq_main_wal_readonly(sqlite3 *db) {
  Btree *main = sqlite3DbNameToBtree(db, "main");
  if (!main) return -1;
  Wal *wal = sqlite3BtreePager(main)->pWal;
  return wal && wal->readOnly;
}
