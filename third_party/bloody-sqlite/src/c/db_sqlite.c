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
#include "db_request.h"

// sqlite3_db_readonly reports only the main b-tree. Check the same WAL
// flag as sqlite3WalBeginWriteTransaction without taking a writer lock.
// Private to the pinned engine and called only during exclusive open.
int bsq_main_wal_readonly(sqlite3 *db) {
  Btree *main = sqlite3DbNameToBtree(db, "main");
  if (!main) return -1;
  Wal *wal = sqlite3BtreePager(main)->pWal;
  return wal && wal->readOnly;
}

// sqlite3_busy_handler clears PRAGMA busy_timeout. Keep the effective
// setting visible while substituting a cancellable wait on this handle.
// A PRAGMA assignment during prepare can replace the handler again.
int bsq_busy_scope(sqlite3 *db, int (*callback)(void *, int), void *arg) {
  int ms = db->busyTimeout;
  if (callback) {
    sqlite3_busy_handler(db, callback, arg);
    db->busyTimeout = ms;
  } else {
    sqlite3_busy_timeout(db, ms);
  }
  return ms;
}

// Preparing a cancelled tail just to test for emptiness can apply a PRAGMA.
// Both the copied script and SQLite's saved statement text are terminated.
int bsq_first_token(const char *tail) {
  while (tail && *tail) {
    int token;
    tail += sqlite3GetToken((const unsigned char *)tail, &token);
    if (token != TK_SPACE && token != TK_COMMENT && token != TK_SEMI) return token;
  }
  return 0;
}

// PRAGMA (even under EXPLAIN) may change the connection while compiling.
// Validate its tail first. Only SQLite's parser splits other statements,
// since a trigger body can contain semicolons between commands.
int bsq_pragma_has_tail(const char *sql) {
  int pragma = 0;
  while (*sql) {
    int token;
    sql += sqlite3GetToken((const unsigned char *)sql, &token);
    if (pragma) {
      if (token == TK_SEMI) return bsq_first_token(sql) != 0;
    } else if (token == TK_PRAGMA) {
      pragma = 1;
    } else if (token != TK_SPACE && token != TK_COMMENT && token != TK_SEMI &&
               token != TK_EXPLAIN && token != TK_QUERY && token != TK_PLAN) {
      return 0;
    }
  }
  return 0;
}

// Checkpoints and journal mode changes take effect before SQLite publishes
// the row. Preserve those outcomes even if the signal arrives at the row.
// Read-only PRAGMAs can still be cancelled until the caller gets the row.
enum PragmaResult { PRAGMA_PENDING, PRAGMA_LAST_ROW, PRAGMA_APPLIED };

static enum PragmaResult pragma_result(sqlite3_stmt *st) {
  Vdbe *v = (Vdbe *)st;
  if (!sqlite3_stmt_busy(st) || !sqlite3_data_count(st) || sqlite3_stmt_isexplain(st) ||
      v->pFrame || v->pc < 2 || v->pc >= v->nOp || v->aOp[v->pc].opcode != OP_Halt ||
      bsq_first_token(sqlite3_sql(st)) != TK_PRAGMA) return PRAGMA_PENDING;
  Op *op = &v->aOp[v->pc - 2];
  if (op->opcode == OP_Checkpoint ||
      (op->opcode == OP_JournalMode && op->p3 != PAGER_JOURNALMODE_QUERY)) return PRAGMA_APPLIED;
  return sqlite3_stmt_readonly(st) ? PRAGMA_LAST_ROW : PRAGMA_PENDING;
}

int bsq_pragma_halt(sqlite3_stmt *st) {
  return pragma_result(st) != PRAGMA_PENDING;
}

// SQLite can call progress after halt, or with an error already recorded
// in a running VM (BUSY_SNAPSHOT or a deferred FK failure). SQLITE_SCHEMA
// is provisional. sqlite3_step can still be compiling a replacement VM.
int bsq_step_has_result(sqlite3_stmt *st) {
  int rc = ((Vdbe *)st)->rc;
  return rc != SQLITE_SCHEMA && (rc != SQLITE_OK || !sqlite3_stmt_busy(st) ||
                                 pragma_result(st) == PRAGMA_APPLIED);
}

// Owner only, under the connection mutex. A paused DML statement can commit
// on reset/finalize. Resume it with an interrupt so SQLite rolls it back.
// Restore the flag here since another paused reader can keep it set.
int bsq_interrupt_row(sqlite3_stmt *st) {
  sqlite3 *db = sqlite3_db_handle(st);
  int prior = sqlite3_is_interrupted(db);
  sqlite3_interrupt(db);
  int rc = sqlite3_step(st);
  AtomicStore(&db->u1.isInterrupted, prior);
  return rc;
}

// sqlite3_column_double returns 0.0 if it cannot allocate the copy it parses.
// Only the VM's rc says so. Isolate this call from an earlier failure on the
// row, then put that failure back for the next step or reset to report.
int bsq_read_double(sqlite3_stmt *st, int c, double *out) {
  Vdbe *v = (Vdbe *)st;
  int prior = v->rc;
  v->rc = SQLITE_OK;
  *out = sqlite3_column_double(st, c);
  int rc = v->rc;
  if (rc == SQLITE_OK) v->rc = prior;
  return rc;
}

// Top-level INSERT, UPDATE and DELETE, including CTE forms. EXPLAIN compiles
// the same VM without the write. Ask before the first step, since a failed
// schema check clears this flag.
int bsq_is_dml(sqlite3_stmt *st) {
  return ((Vdbe *)st)->changeCntOn && !sqlite3_stmt_isexplain(st);
}

// The count sqlite3VdbeHalt tests before an autocommit commit. A write
// paused on a row, or stopped by BUSY before it began, stays in it until reset.
int bsq_active_writes(sqlite3 *db) { return db->nVdbeWrite; }

// Whether a statement must wait for the active write. Conditional trigger DDL
// with nothing to do is read-only, but the first step can recompile it into a
// write.
// A deferred BEGIN would capture an autocommit write before its commit.
// SQLite itself refuses COMMIT, SAVEPOINT and RELEASE under a write.
int bsq_may_write(sqlite3_stmt *st) {
  if (!sqlite3_stmt_readonly(st)) return 1;
  int token = bsq_first_token(sqlite3_sql(st));
  return token == TK_BEGIN || token == TK_CREATE || token == TK_DROP;
}

// ROLLBACK TO undoes every write still active, since SQLite refuses to open a
// savepoint under one. Unlike a full rollback it does not call the hook.
int bsq_is_rollback(sqlite3_stmt *st) {
  return bsq_first_token(sqlite3_sql(st)) == TK_ROLLBACK;
}

// Ends an active write whose changes a rollback already undid and returns the
// error it had stopped on, if any. A failed column read would otherwise roll
// back the transaction that ROLLBACK TO kept open. Leave changes() alone.
int bsq_discard_write(sqlite3_stmt *st) {
  Vdbe *v = (Vdbe *)st;
  int rc = v->rc, counts = v->changeCntOn;
  v->rc = SQLITE_OK;
  v->changeCntOn = 0;
  // Its statement savepoint is gone too, so reset must not close one by number.
  // ROLLBACK TO leaves it counted. A full rollback has already zeroed the count,
  // and going below zero would leave the next statement without a savepoint.
  if (v->iStatement && v->db->nStatement > 0) --v->db->nStatement;
  v->iStatement = 0;
  sqlite3_reset(st);
  v->changeCntOn = counts;
  return rc;
}

// The interrupt target has been withdrawn under the registry lock. Other
// active statements on this connection can keep SQLite's flag set.
void bsq_restore_interrupt(sqlite3 *db, int prior) {
  AtomicStore(&db->u1.isInterrupted, prior);
}

// SQLite has resolved the schema and decoded quoted names at this point,
// but has not applied the assignment. Preserve any existing authorizer.
static int watch_pragma(void *arg, int action, const char *name, const char *value,
                        const char *schema, const char *source) {
  BsqSettings *s = arg;
  if (s->authorize) {
    int rc = s->authorize(s->arg, action, name, value, schema, source);
    if (rc != SQLITE_OK) return rc;
  }
  if (action != SQLITE_PRAGMA || !value) return SQLITE_OK;
  const PragmaName *p = pragmaLocate(name);
  if (!p || (p->mPragFlg & (PragFlg_Result1 | PragFlg_ReadOnly))) return SQLITE_OK;
  sqlite3 *db = s->db;
  int i = schema ? sqlite3FindDbName(db, schema) : 0;
  if (i < 0) return SQLITE_DENY;
  switch (p->ePragTyp) {
    case PragTyp_BUSY_TIMEOUT:
      s->value = db->busyTimeout;
      break;
    case PragTyp_SYNCHRONOUS:
      s->value = db->aDb[i].safety_level;
      s->sync_set = db->aDb[i].bSyncSet;
      break;
    case PragTyp_CACHE_SIZE:
    case PragTyp_DEFAULT_CACHE_SIZE:
      s->value = db->aDb[i].pSchema->cache_size;
      break;
    case PragTyp_FLAG:
      s->mask = p->iArg;
      s->flags = db->flags & s->mask;
      // Even a redundant defer_foreign_keys=OFF clears both counters.
      s->deferred = db->nDeferredCons;
      s->immediate = db->nDeferredImmCons;
      break;
    case PragTyp_WAL_AUTOCHECKPOINT:
      s->wal_hook = db->xWalCallback;
      s->wal_arg = db->pWalArg;
      break;
    case PragTyp_HEADER_VALUE:
    case PragTyp_INCREMENTAL_VACUUM:
    case PragTyp_JOURNAL_MODE:
    case PragTyp_OPTIMIZE:
    case PragTyp_WAL_CHECKPOINT:
      return SQLITE_OK; // Work performed by the VM, not by the parser.
    default:
      // Other assignments can have irreversible prepare-time effects
      // (e.g. temp_store drops temp objects). Don't risk leaking them.
      return SQLITE_DENY;
  }
  s->kind = p->ePragTyp;
  s->schema = i;
  return SQLITE_OK;
}

void bsq_watch_settings(sqlite3 *db, BsqSettings *s) {
  s->db = db;
  s->authorize = db->xAuth;
  s->arg = db->pAuthArg;
  // sqlite3_set_authorizer would expire every cached statement on each
  // row. This observer only needs to see calls SQLite actually compiles.
  db->xAuth = watch_pragma;
  db->pAuthArg = s;
}

void bsq_end_settings(BsqSettings *s, int success, sqlite3_stmt *prepared) {
  sqlite3 *db = s->db;
  db->xAuth = s->authorize;
  db->pAuthArg = s->arg;
  if (!s->kind || success) return;
  // Defer even same-value assignments. The first step recompiles the
  // saved SQL after its own cancellation check.
  if (prepared) ((Vdbe *)prepared)->expired = 1;
  Db *schema = &db->aDb[s->schema];
  switch (s->kind) {
    case PragTyp_BUSY_TIMEOUT:
      db->busyTimeout = s->value; // bsq_busy_scope reinstalls the handler
      break;
    case PragTyp_SYNCHRONOUS:
      schema->safety_level = s->value;
      schema->bSyncSet = s->sync_set;
      setAllPagerFlags(db);
      break;
    case PragTyp_CACHE_SIZE:
    case PragTyp_DEFAULT_CACHE_SIZE:
      schema->pSchema->cache_size = s->value;
      sqlite3BtreeSetCacheSize(schema->pBt, s->value);
      break;
    case PragTyp_FLAG:
      db->flags = (db->flags & ~s->mask) | s->flags;
      if (s->mask == SQLITE_DeferFKs) {
        db->nDeferredCons = s->deferred;
        db->nDeferredImmCons = s->immediate;
      }
      if (s->mask & PAGER_FLAGS_MASK) setAllPagerFlags(db);
      break;
    case PragTyp_WAL_AUTOCHECKPOINT:
      sqlite3_wal_hook(db, s->wal_hook, s->wal_arg);
      break;
  }
}
