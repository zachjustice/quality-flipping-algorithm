// Private boundary between the request owner and the pinned amalgamation.
// Both translation units include SQLite first.
#ifndef BSQ_DB_REQUEST_H
#define BSQ_DB_REQUEST_H

// One assignment can take effect while preparing a statement, including
// an automatic reprepare inside sqlite3_step. Keep its undo data on the
// owner's stack, valid only while the connection mutex is held.
typedef struct {
  sqlite3 *db;
  int (*authorize)(void *, int, const char *, const char *, const char *, const char *);
  void *arg;
  int kind, schema, value, sync_set;
  sqlite3_uint64 mask, flags;
  sqlite3_int64 deferred, immediate;
  int (*wal_hook)(void *, sqlite3 *, const char *, int);
  void *wal_arg;
} BsqSettings;

void bsq_watch_settings(sqlite3 *, BsqSettings *);
void bsq_end_settings(BsqSettings *, int, sqlite3_stmt *);
int bsq_busy_scope(sqlite3 *, int (*)(void *, int), void *);
int bsq_first_token(const char *);
int bsq_pragma_has_tail(const char *);
int bsq_step_has_result(sqlite3_stmt *);
int bsq_pragma_halt(sqlite3_stmt *);
int bsq_interrupt_row(sqlite3_stmt *);
void bsq_restore_interrupt(sqlite3 *, int);
int bsq_read_double(sqlite3_stmt *, int, double *);
int bsq_is_dml(sqlite3_stmt *);
int bsq_active_writes(sqlite3 *);
int bsq_may_write(sqlite3_stmt *);
int bsq_is_rollback(sqlite3_stmt *);
int bsq_discard_write(sqlite3_stmt *);

#endif
