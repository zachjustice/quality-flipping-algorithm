// Completion and cleanup, observed through a second connection and through
// SQLite directly instead of the queries under test.
#include <assert.h>
#include "db_flat.c"
#ifdef NDEBUG
#error F8 requires assertions
#endif
#define OUT(e) (e), sizeof(e)
#define SQL(s) (const uint8_t *)(s), strlen(s)
typedef uint8_t Error[BSQ_ERROR_SIZE];
static Error err;

static sqlite3 *raw(uint64_t h) { return (sqlite3 *)(uintptr_t)h; }

static uint64_t open_db(const char *path, uint32_t wal) {
  uint64_t h = bsq_open_options(SQL(path), BSQ_CREATE, wal, 2, 1, 0, OUT(err));
  assert(h);
  return h;
}

static void run(uint64_t h, const char *sql) {
  assert(sqlite3_exec(raw(h), sql, NULL, NULL, NULL) == SQLITE_OK);
}

static int64_t scalar(uint64_t h, const char *sql) {
  sqlite3_stmt *st = NULL;
  assert(sqlite3_prepare_v2(raw(h), sql, -1, &st, NULL) == SQLITE_OK);
  assert(sqlite3_step(st) == SQLITE_ROW);
  int64_t v = sqlite3_column_int64(st, 0);
  assert(sqlite3_finalize(st) == SQLITE_OK);
  return v;
}

static uint64_t prepare(uint64_t h, const char *sql) {
  uint64_t s = bsq_prepare(h, SQL(sql), OUT(err));
  assert(s);
  return s;
}

static sqlite3_mem_methods original;
static int allocations = -1; // successes left before one failure, negative when off
static void *fail_malloc(int n) {
  if (allocations >= 0 && !allocations--) return NULL;
  return original.xMalloc(n);
}

// Reading an integer as text allocates. SQLite keeps the failure on the
// statement until its next step or reset.
static void fail_read(uint64_t s) {
  uint8_t text[8];
  memset(err, 0, sizeof err);
  allocations = 0;
  bsq_column_bytes(s, 0, text, sizeof text, OUT(err));
  assert(allocations < 0 && bsq_error_code(OUT(err)) == SQLITE_NOMEM);
}

static int writer_free(uint64_t peer) {
  int rc = sqlite3_exec(raw(peer), "BEGIN IMMEDIATE", NULL, NULL, NULL);
  assert(rc == SQLITE_OK || rc == SQLITE_BUSY);
  if (rc == SQLITE_OK) run(peer, "ROLLBACK");
  return rc == SQLITE_OK;
}

static void close_db(uint64_t h) { assert(bsq_close(h, OUT(err)) == 0); }

typedef struct { int64_t v[2]; } Result;
static const Result unset = {{-91, -92}};
static uint32_t write_all(uint64_t id, uint64_t s, int consume, Result *r) {
  *r = unset;
  memset(err, 0, sizeof err);
  uint32_t rc = bsq_run_write(id, s, consume, r->v, 2, OUT(err));
  if (rc) assert(bsq_error_code(OUT(err)) == rc && !memcmp(r, &unset, sizeof *r));
  return rc;
}

static void results(void) {
  uint64_t h = open_db("results.db", 1), peer = open_db("results.db", 1);
  run(h, "CREATE TABLE t(id INTEGER PRIMARY KEY, v); INSERT INTO t VALUES(7,1),(43,2)");
  Result r;
  // A row is visible to its owner before the write is durable.
  uint64_t s = prepare(h, "UPDATE t SET v=v+10 RETURNING v");
  assert(bsq_step(s, OUT(err)) == SQLITE_ROW);
  assert(scalar(peer, "SELECT sum(v) FROM t") == 3 && !writer_free(peer));
  assert(!write_all(0, s, 1, &r) && r.v[0] == 2 && r.v[1] == 43);
  assert(scalar(peer, "SELECT sum(v) FROM t") == 23 && writer_free(peer));

  assert(!write_all(0, prepare(h, "UPDATE t SET v=0 WHERE id=1 RETURNING v"), 1, &r));
  assert(r.v[0] == 0);
  assert(!write_all(0, prepare(h, "UPDATE t SET v=30 WHERE id=7 RETURNING v"), 1, &r));
  assert(r.v[0] == 1 && scalar(peer, "SELECT v FROM t WHERE id=7") == 30);
  assert(!write_all(0, prepare(h, "INSERT INTO t VALUES(9,1),(11,1),(12,1) RETURNING id"), 1, &r));
  assert(r.v[0] == 3 && r.v[1] == 12);
  Result ignored;
  assert(!write_all(0, prepare(h, "INSERT OR IGNORE INTO t VALUES(7,5)"), 1, &ignored));
  assert(ignored.v[0] == 0 && ignored.v[1] == 12);
  assert(!write_all(0, prepare(h, "WITH src(v) AS (VALUES(8)) INSERT INTO t SELECT 50,v FROM src"), 1, &r));
  assert(r.v[0] == 1 && r.v[1] == 50);
  close_db(peer);
  close_db(h);
}

static void reuse(void) {
  uint64_t h = open_db("reuse.db", 1), peer = open_db("reuse.db", 1);
  run(h, "CREATE TABLE t(id INTEGER PRIMARY KEY)");
  uint64_t s = prepare(h, "INSERT INTO t VALUES(?1) RETURNING id");
  Result r;
  for (int64_t id = 5; id < 8; ++id) {
    assert(!bsq_bind_i64(s, 1, id, OUT(err)));
    assert(!write_all(0, s, 0, &r) && r.v[0] == 1 && r.v[1] == id);
    assert(scalar(peer, "SELECT max(id) FROM t") == id);
  }
  // Neither a previous binding nor a previous failure may carry over.
  assert(write_all(0, s, 0, &r) == BSQ_BAD_SHAPE);
  assert(!bsq_bind_i64(s, 1, 6, OUT(err)));
  assert(write_all(0, s, 0, &r) == SQLITE_CONSTRAINT_PRIMARYKEY);
  assert(!bsq_bind_i64(s, 1, 9, OUT(err)) && !write_all(0, s, 0, &r));
  assert(r.v[0] == 1 && scalar(peer, "SELECT count(*) FROM t") == 4);

  // The first attempt fails its schema check with the table missing.
  run(peer, "DROP TABLE t");
  assert(!bsq_bind_i64(s, 1, 10, OUT(err)));
  assert(write_all(0, s, 0, &r) == SQLITE_ERROR);
  run(peer, "CREATE TABLE t(id INTEGER PRIMARY KEY)");
  assert(!bsq_bind_i64(s, 1, 10, OUT(err)) && !write_all(0, s, 0, &r));
  assert(r.v[0] == 1 && scalar(peer, "SELECT id FROM t") == 10);

  // An idle cached statement is not a reason to refuse a connection.
  assert(bsq_has_statements(h, 0) && !bsq_has_statements(h, 1));
  assert(!bsq_finalize(s, OUT(err)) && !bsq_has_statements(h, 0));
  close_db(peer);
  close_db(h);
}

static void after_done(uint64_t id) {
  uint64_t h = open_db("done.db", 1);
  run(h, "CREATE TABLE IF NOT EXISTS t(id INTEGER PRIMARY KEY); DELETE FROM t");
  uint64_t s = prepare(h, "INSERT INTO t DEFAULT VALUES");
  Result r;
  assert((id ? bsq_step_request(id, s, OUT(err)) : bsq_step(s, OUT(err))) == SQLITE_DONE);
  assert((id ? bsq_step_request(id, s, OUT(err)) : bsq_step(s, OUT(err))) == BSQ_BAD_ARG);
  assert(write_all(id, s, 0, &r) == BSQ_BAD_ARG);
  assert(scalar(h, "SELECT count(*) FROM t") == 1);
  assert(!write_all(id, s, 1, &r) && scalar(h, "SELECT count(*) FROM t") == 2);
  close_db(h);
}

static void not_a_write(void) {
  uint64_t h = open_db("reject.db", 1);
  run(h, "CREATE TABLE t(v)");
  const char *sql[] = {"BEGIN IMMEDIATE", "CREATE TABLE extra(x)", "EXPLAIN INSERT INTO t VALUES(8)",
                       "SELECT 42", "PRAGMA user_version=6"};
  Result r;
  for (size_t i = 0; i < sizeof sql / sizeof *sql; ++i)
    assert(write_all(0, prepare(h, sql[i]), 1, &r) == BSQ_BAD_ARG && !sqlite3_next_stmt(raw(h), NULL));
  assert(sqlite3_get_autocommit(raw(h)) && scalar(h, "PRAGMA user_version") == 0);
  assert(scalar(h, "SELECT count(*) FROM sqlite_schema") == 1 && scalar(h, "SELECT count(*) FROM t") == 0);
  close_db(h);
}

static void deferred_key(void) {
  uint64_t h = open_db("deferred.db", 1), peer = open_db("deferred.db", 1);
  run(h, "CREATE TABLE p(id INTEGER PRIMARY KEY); CREATE TABLE c(v REFERENCES p(id) DEFERRABLE INITIALLY DEFERRED)");
  // The failed commit keeps its transaction and lock until rollback.
  assert(!bsq_in_transaction(h));
  run(h, "BEGIN");
  assert(bsq_in_transaction(h));
  Result r;
  assert(!write_all(0, prepare(h, "INSERT INTO c VALUES(4) RETURNING v"), 1, &r) && r.v[0] == 1);
  assert(bsq_exec(h, SQL("COMMIT"), OUT(err)) == SQLITE_CONSTRAINT_FOREIGNKEY);
  assert(bsq_in_transaction(h) && !writer_free(peer));
  run(h, "ROLLBACK");
  assert(!bsq_in_transaction(h) && writer_free(peer));

  // Outside a transaction the row arrives before its commit fails.
  for (int how = 0; how < 4; ++how) {
    uint64_t s = prepare(h, "INSERT INTO c VALUES(4) RETURNING v");
    assert(bsq_step(s, OUT(err)) == SQLITE_ROW);
    if (how == 0) assert(write_all(0, s, 1, &r) == SQLITE_CONSTRAINT_FOREIGNKEY);
    if (how == 1) assert(bsq_step(s, OUT(err)) == SQLITE_CONSTRAINT_FOREIGNKEY);
    if (how == 2) assert(bsq_reset(s, OUT(err)) == SQLITE_CONSTRAINT_FOREIGNKEY && !bsq_finalize(s, OUT(err)));
    if (how % 2) {
      memset(err, 0, sizeof err);
      assert(bsq_finalize(s, OUT(err)) == SQLITE_CONSTRAINT_FOREIGNKEY);
      assert(bsq_error_code(OUT(err)) == SQLITE_CONSTRAINT_FOREIGNKEY);
      assert(!strcmp((char *)err + 4, "FOREIGN KEY constraint failed"));
    }
    assert(!bsq_in_transaction(h) && writer_free(peer) && scalar(peer, "SELECT count(*) FROM c") == 0);
  }
  run(h, "BEGIN; INSERT INTO c VALUES(4); INSERT INTO p VALUES(4)");
  assert(!bsq_exec(h, SQL("COMMIT"), OUT(err)) && !bsq_in_transaction(h));
  assert(scalar(peer, "SELECT v FROM c") == 4);
  close_db(peer);
  close_db(h);
}

// With a rollback journal, a reader blocks the commit but not the write.
static void busy_commit(void) {
  uint64_t h = open_db("busy.db", 0), peer = open_db("busy.db", 0);
  run(h, "CREATE TABLE t(v); INSERT INTO t VALUES(1)");
  run(peer, "BEGIN");
  assert(scalar(peer, "SELECT v FROM t") == 1);
  Result r;
  assert(write_all(0, prepare(h, "UPDATE t SET v=2"), 1, &r) == SQLITE_BUSY);
  assert(!bsq_in_transaction(h) && scalar(h, "SELECT v FROM t") == 1);
  run(h, "BEGIN; UPDATE t SET v=3");
  assert(bsq_exec(h, SQL("COMMIT"), OUT(err)) == SQLITE_BUSY && bsq_in_transaction(h));
  run(peer, "COMMIT");
  assert(!bsq_exec(h, SQL("COMMIT"), OUT(err)) && !bsq_in_transaction(h));
  assert(scalar(peer, "SELECT v FROM t") == 3);
  close_db(peer);
  close_db(h);
}

static void early_stop(void) {
  uint64_t h = open_db("early.db", 1), peer = open_db("early.db", 1);
  run(h, "CREATE TABLE t(v); INSERT INTO t VALUES(3),(5)");
  for (int transaction = 0; transaction <= 1; ++transaction) {
    for (int finalize = 0; finalize <= 1; ++finalize) {
      int64_t before = scalar(peer, "SELECT sum(v) FROM t");
      if (transaction) run(h, "BEGIN IMMEDIATE");
      uint64_t s = prepare(h, "UPDATE t SET v=v+1 RETURNING v");
      assert(!bsq_has_statements(h, 1) && bsq_step(s, OUT(err)) == SQLITE_ROW);
      assert(bsq_in_transaction(h) == (uint32_t)transaction);
      assert(bsq_has_statements(h, 1) && !writer_free(peer));
      if (finalize) assert(!bsq_finalize(s, OUT(err)));
      else assert(!bsq_reset(s, OUT(err)) && !bsq_has_statements(h, 1) && !bsq_finalize(s, OUT(err)));
      assert(bsq_changes(h) == 2 && writer_free(peer) == !transaction);
      if (transaction) run(h, "COMMIT");
      assert(writer_free(peer) && scalar(peer, "SELECT sum(v) FROM t") == before + 2);
    }
  }
  // A paused reader pins the WAL. The first column of the result is busy.
  uint64_t s = prepare(h, "SELECT v FROM t");
  assert(bsq_step(s, OUT(err)) == SQLITE_ROW && bsq_has_statements(h, 1));
  run(peer, "INSERT INTO t VALUES(6)");
  assert(scalar(peer, "PRAGMA wal_checkpoint(TRUNCATE)") == 1);
  assert(!bsq_reset(s, OUT(err)) && !bsq_has_statements(h, 1));
  assert(scalar(peer, "PRAGMA wal_checkpoint(TRUNCATE)") == 0);
  assert(!bsq_finalize(s, OUT(err)));
  close_db(peer);
  close_db(h);
}

// SQLite defers an autocommit commit while another write is paused, and in a
// transaction an unfinished write's savepoint can undo a later one.
static void overlapping_writes(int transaction) {
  uint64_t h = open_db("overlap.db", 1), peer = open_db("overlap.db", 1);
  run(h, "CREATE TABLE IF NOT EXISTS t(v); CREATE TABLE IF NOT EXISTS u(v); DELETE FROM t; DELETE FROM u; INSERT INTO t VALUES(7);"
         "CREATE TRIGGER IF NOT EXISTS g AFTER DELETE ON u BEGIN SELECT 1; END");
  uint64_t id = bsq_request(60000);
  assert(id);
  if (transaction) run(h, "BEGIN");
  uint64_t paused = prepare(h, "UPDATE t SET v=0 RETURNING v"), other = prepare(h, "INSERT INTO u VALUES(1)");
  assert(bsq_step(paused, OUT(err)) == SQLITE_ROW);
  Result r;
  uint32_t value = 1;
  int64_t wide = 1;
  uint32_t offsets[] = {0, 1};
  assert(write_all(0, other, 0, &r) == BSQ_BAD_ARG && write_all(id, other, 0, &r) == BSQ_BAD_ARG);
  assert(bsq_insert_u32(h, SQL("INSERT INTO u VALUES(?1)"), 1, &value, 1, OUT(err)) == BSQ_BAD_ARG);
  assert(bsq_insert_i64(h, SQL("INSERT INTO u VALUES(?1)"), 1, &wide, 1, OUT(err)) == BSQ_BAD_ARG);
  assert(bsq_insert_text(h, SQL("INSERT INTO u VALUES(?1)"), SQL("1"), offsets, 2, OUT(err)) == BSQ_BAD_ARG);
  // SQLite calls the last three read-only. The triggers could become writes when
  // recompiled, and BEGIN would leave the paused write uncommitted.
  const char *refused[] = {"INSERT INTO u VALUES(1)", "SELECT 1; INSERT INTO u VALUES(1)",
                           "CREATE TRIGGER IF NOT EXISTS g AFTER DELETE ON u BEGIN SELECT 1; END",
                           "DROP TRIGGER IF EXISTS missing", "/* c */ BEGIN"};
  for (size_t i = 0; i < sizeof refused / sizeof *refused; ++i) {
    memset(err, 0, sizeof err);
    assert(bsq_exec(h, SQL(refused[i]), OUT(err)) == BSQ_BAD_ARG && strstr((char *)err + 4, "unfinished write"));
    memset(err, 0, sizeof err);
    assert(bsq_exec_request(id, h, SQL(refused[i]), OUT(err)) == BSQ_BAD_ARG && strstr((char *)err + 4, "unfinished write"));
    if (i == 1) continue;
    uint64_t s = prepare(h, refused[i]);
    assert(bsq_step(s, OUT(err)) == BSQ_BAD_ARG && bsq_step_request(id, s, OUT(err)) == BSQ_BAD_ARG);
    assert(!bsq_finalize(s, OUT(err)));
  }
  uint64_t reader = prepare(h, "SELECT count(*) FROM u"); // reads are still fine
  assert(bsq_step(reader, OUT(err)) == SQLITE_ROW && bsq_column_i64(reader, 0, OUT(err)) == 0);
  assert(!bsq_exec(h, SQL("SELECT v FROM t"), OUT(err)) && !bsq_exec_request(id, h, SQL("SELECT v FROM t"), OUT(err)));
  assert(bsq_in_transaction(h) == (uint32_t)transaction);
  assert(!write_all(0, paused, 1, &r) && r.v[0] == 1);
  assert(scalar(peer, "SELECT v FROM t") == (transaction ? 7 : 0));
  // A paused reader neither blocks the next write nor delays the commit.
  assert(!write_all(0, other, 1, &r));
  if (transaction) assert(!bsq_exec(h, SQL("COMMIT"), OUT(err)));
  assert(scalar(peer, "SELECT count(*) FROM u") == 1 && scalar(peer, "SELECT v FROM t") == 0);
  assert(!bsq_finalize(reader, OUT(err)) && bsq_release(id));
  close_db(peer);
  close_db(h);
}

// SQLite closes statement savepoints last in, first out. Ending overlapping
// writes in another order left one behind, and the next failed statement
// silently rolled back to it.
static void statement_savepoints(void) {
  uint64_t h = open_db("order.db", 1), peer = open_db("order.db", 1);
  run(h, "CREATE TABLE t(id INTEGER PRIMARY KEY, v UNIQUE); BEGIN");
  uint64_t a = prepare(h, "INSERT INTO t VALUES(1,1),(2,2) RETURNING id");
  uint64_t b = prepare(h, "INSERT INTO t VALUES(3,3),(4,4) RETURNING id");
  uint64_t c = prepare(h, "INSERT INTO t VALUES(5,5),(6,6) RETURNING id");
  Result r;
  assert(bsq_step(a, OUT(err)) == SQLITE_ROW && bsq_step(b, OUT(err)) == BSQ_BAD_ARG);
  assert(!write_all(0, a, 1, &r) && r.v[0] == 2);
  assert(bsq_step(b, OUT(err)) == SQLITE_ROW && bsq_step(c, OUT(err)) == BSQ_BAD_ARG);
  assert(!write_all(0, b, 1, &r) && r.v[0] == 2 && !write_all(0, c, 1, &r) && r.v[0] == 2);
  assert(!bsq_exec(h, SQL("INSERT INTO t VALUES(7,7)"), OUT(err)) && !bsq_exec(h, SQL("INSERT INTO t VALUES(8,8)"), OUT(err)));
  assert(bsq_exec(h, SQL("INSERT INTO t VALUES(9,9),(10,1)"), OUT(err)) == SQLITE_CONSTRAINT_UNIQUE);
  assert(!bsq_exec(h, SQL("COMMIT"), OUT(err)));
  assert(scalar(peer, "SELECT count(*) FROM t") == 8 && scalar(peer, "SELECT sum(id) FROM t") == 36);

  // A write that fails after its first row undoes itself and nothing else.
  run(h, "CREATE TABLE u(v); BEGIN; INSERT INTO u VALUES(1)");
  uint64_t s = prepare(h, "INSERT INTO t VALUES(11,11),(12,12) RETURNING id");
  assert(bsq_step(s, OUT(err)) == SQLITE_ROW);
  assert(bsq_exec(h, SQL("INSERT INTO u VALUES(2)"), OUT(err)) == BSQ_BAD_ARG);
  fail_read(s);
  assert(bsq_finalize(s, OUT(err)) == SQLITE_NOMEM && bsq_in_transaction(h));
  assert(!bsq_exec(h, SQL("INSERT INTO u VALUES(2); COMMIT"), OUT(err)));
  assert(scalar(peer, "SELECT count(*) FROM t") == 8 && scalar(peer, "SELECT sum(v) FROM u") == 3);
  close_db(peer);
  close_db(h);
}

// A rollback undoes a paused write, but SQLite would still return its rows,
// count it as a writer and defer every later autocommit commit.
enum Undo { UNDO_ROLLBACK, UNDO_REQUEST, UNDO_STEP, UNDO_RAW, UNDO_READER,
            UNDO_SAVEPOINT, UNDO_SAVEPOINT_STEP, UNDO_CASES };

static uint64_t undone_write(uint64_t h, uint64_t id, enum Undo how) {
  run(h, how >= UNDO_SAVEPOINT ? "SAVEPOINT outside; SAVEPOINT inside" : "BEGIN");
  uint64_t s = prepare(h, "UPDATE t SET v=0 RETURNING v");
  assert(bsq_step(s, OUT(err)) == SQLITE_ROW);
  uint64_t other = 0;
  switch (how) {
    case UNDO_ROLLBACK: assert(!bsq_exec(h, SQL("ROLLBACK"), OUT(err))); break;
    case UNDO_REQUEST: assert(!bsq_exec_request(id, h, SQL("/* c */ ROLLBACK"), OUT(err))); break;
    case UNDO_STEP: other = prepare(h, "ROLLBACK"); assert(bsq_step(other, OUT(err)) == SQLITE_DONE); break;
    case UNDO_RAW: run(h, "ROLLBACK"); break;
    case UNDO_READER:
      // Running out of memory in a read rolls back the whole transaction.
      other = prepare(h, "SELECT printf('%d',v) FROM t");
      allocations = 0;
      assert(bsq_step(other, OUT(err)) == SQLITE_NOMEM && allocations < 0);
      // Cleaning up the paused write must not replace this diagnostic.
      assert(!strcmp((char *)err + 4, "out of memory"));
      assert(bsq_reset(other, OUT(err)) == SQLITE_NOMEM);
      break;
    case UNDO_SAVEPOINT:
      // A failed one undoes nothing.
      assert(bsq_exec(h, SQL("ROLLBACK TO missing"), OUT(err)) == SQLITE_ERROR);
      assert(bsq_has_statements(h, 1));
      assert(!bsq_exec(h, SQL("ROLLBACK TO outside"), OUT(err)));
      break;
    case UNDO_SAVEPOINT_STEP:
      other = prepare(h, "ROLLBACK TO inside");
      assert(bsq_step(other, OUT(err)) == SQLITE_DONE);
      break;
    default: abort();
  }
  if (other) assert(!bsq_finalize(other, OUT(err)));
  assert(bsq_in_transaction(h) == (how >= UNDO_SAVEPOINT) && !bsq_has_statements(h, 1));
  return s;
}

static void rolled_back(enum Undo how) {
  uint64_t h = open_db("undone.db", 1), peer = open_db("undone.db", 1);
  // The CHECK makes a multi-row UPDATE open a statement savepoint.
  run(h, "CREATE TABLE IF NOT EXISTS t(v CHECK(v>=0)); CREATE TABLE IF NOT EXISTS u(v);"
         "DELETE FROM t; DELETE FROM u; INSERT INTO t VALUES(7),(8)");
  uint64_t id = bsq_request(60000);
  assert(id);
  Result r;
  // However the caller ends the stale write, it must learn of the rollback.
  for (int end = 0; end < 6; ++end) {
    uint64_t s = undone_write(h, id, how);
    if (end == 0) assert(write_all(0, s, 1, &r) == SQLITE_ABORT_ROLLBACK);
    if (end == 1) assert(write_all(id, s, 1, &r) == SQLITE_ABORT_ROLLBACK);
    if (end == 2) {
      assert(bsq_column_i64(s, 0, OUT(err)) == 0 && bsq_error_code(OUT(err)) == BSQ_BAD_ARG);
      assert(bsq_step(s, OUT(err)) == SQLITE_ABORT_ROLLBACK);
      assert(!strcmp((char *)err + 4, "abort due to ROLLBACK"));
      assert(bsq_step(s, OUT(err)) == BSQ_BAD_ARG && bsq_finalize(s, OUT(err)) == SQLITE_ABORT_ROLLBACK);
    }
    if (end == 3) assert(bsq_finalize(s, OUT(err)) == SQLITE_ABORT_ROLLBACK);
    if (end == 4) {
      assert(bsq_reset(s, OUT(err)) == SQLITE_ABORT_ROLLBACK);
      // Reset leaves it reusable, with its own count.
      assert(!write_all(0, s, 1, &r) && r.v[0] == 2 && scalar(h, "SELECT sum(v) FROM t") == 0);
      run(h, "UPDATE t SET v=v+7+(rowid=(SELECT max(rowid) FROM t))");
    }
    if (end == 5) {
      // Neither a later transaction nor its savepoint belongs to the stale write.
      if (how < UNDO_SAVEPOINT) assert(!bsq_exec(h, SQL("BEGIN; SAVEPOINT later"), OUT(err)));
      assert(!bsq_exec(h, SQL("INSERT INTO u VALUES(3)"), OUT(err)) && bsq_changes(h) == 1);
      assert(write_all(UINT64_MAX, s, 1, &r) == BSQ_BAD_ARG && bsq_in_transaction(h));
      assert(bsq_changes(h) == 1);
    }
    if (bsq_in_transaction(h)) assert(!bsq_exec(h, SQL("COMMIT"), OUT(err)));
    assert(writer_free(peer) && scalar(peer, "SELECT sum(v) FROM t") == 15);
    assert(scalar(peer, "SELECT count(*) FROM u") == (end == 5));
  }
  // Later autocommit writes are durable while the stale handle still exists.
  int64_t rows = 1;
  for (int later = 0; later < 6; ++later) {
    uint64_t s = undone_write(h, id, how);
    if (how >= UNDO_SAVEPOINT) assert(!bsq_exec(h, SQL("COMMIT"), OUT(err)));
    int64_t value = 4;
    const uint8_t *insert = (const uint8_t *)"INSERT INTO u VALUES(4)";
    if (later < 2) assert(!write_all(later ? id : 0, prepare(h, (const char *)insert), 1, &r) && r.v[0] == 1);
    if (later == 2) assert(!bsq_exec(h, insert, 23, OUT(err)));
    if (later == 3) assert(!bsq_exec_request(id, h, insert, 23, OUT(err)));
    if (later == 4) assert(!bsq_insert_i64(h, SQL("INSERT INTO u VALUES(?1)"), 1, &value, 1, OUT(err)));
    uint64_t done = later == 5 ? prepare(h, (const char *)insert) : 0;
    if (done) assert(bsq_step(done, OUT(err)) == SQLITE_DONE);
    assert(scalar(peer, "SELECT count(*) FROM u") == ++rows && writer_free(peer));
    // The rollback outlives the connection too.
    if (done) assert(bsq_close(h, OUT(err)) == SQLITE_BUSY && !bsq_finalize(done, OUT(err)));
    assert(bsq_finalize(s, OUT(err)) == SQLITE_ABORT_ROLLBACK);
  }
  assert(scalar(peer, "SELECT count(*) FROM u") == rows && scalar(peer, "SELECT sum(v) FROM t") == 15);
  assert(bsq_release(id));
  close_db(peer);
}

// C code on the raw handle can replace the transaction between bridge calls.
static void new_raw_transaction(void) {
  uint64_t h = open_db("raw.db", 1), peer = open_db("raw.db", 1);
  // As in rolled_back, the CHECK gives the UPDATE a statement savepoint.
  run(h, "CREATE TABLE t(v CHECK(v>=0)); INSERT INTO t VALUES(7),(8);"
         "CREATE TABLE u(v UNIQUE); INSERT INTO u VALUES(1); BEGIN");
  uint64_t s = prepare(h, "UPDATE t SET v=0 RETURNING v");
  assert(bsq_step(s, OUT(err)) == SQLITE_ROW);
  run(h, "ROLLBACK; BEGIN; INSERT INTO t VALUES(9)");
  Result r;
  assert(write_all(UINT64_MAX, s, 1, &r) == BSQ_BAD_ARG && bsq_in_transaction(h));
  assert(bsq_changes(h) == 1); // from the INSERT, not the undone UPDATE
  // The new transaction must still undo a statement that fails partway.
  assert(bsq_exec(h, SQL("INSERT INTO u VALUES(2),(3),(1)"), OUT(err)) == SQLITE_CONSTRAINT_UNIQUE);
  run(h, "COMMIT");
  assert(scalar(peer, "SELECT count(*) FROM u") == 1);
  assert(scalar(peer, "SELECT sum(v) FROM t") == 24);
  // A bulk insert can be the first call to notice such a rollback.
  run(h, "BEGIN");
  s = prepare(h, "UPDATE t SET v=0 RETURNING v");
  assert(bsq_step(s, OUT(err)) == SQLITE_ROW);
  run(h, "ROLLBACK");
  int64_t value = 1;
  assert(!bsq_insert_i64(h, SQL("INSERT INTO t VALUES(?1)"), 1, &value, 1, OUT(err)));
  assert(bsq_finalize(s, OUT(err)) == SQLITE_ABORT_ROLLBACK && scalar(peer, "SELECT sum(v) FROM t") == 25);
  // Close rolls back after freeing the statement list. Needs ASan to notice.
  run(h, "BEGIN; INSERT INTO t VALUES(10)");
  close_db(h);
  assert(scalar(peer, "SELECT sum(v) FROM t") == 25);
  close_db(peer);
}

// ROLLBACK TO leaves the undone write's statement savepoint counted. If that
// count stays, a later SAVEPOINT also undoes the statement before it.
static void savepoint_after_undone(void) {
  uint64_t h = open_db("later.db", 1), peer = open_db("later.db", 1);
  run(h, "CREATE TABLE t(v CHECK(v>=0)); INSERT INTO t VALUES(7),(8); SAVEPOINT s");
  uint64_t s = prepare(h, "UPDATE t SET v=0 RETURNING v");
  assert(bsq_step(s, OUT(err)) == SQLITE_ROW && !bsq_exec(h, SQL("ROLLBACK TO s"), OUT(err)));
  assert(!bsq_exec(h, SQL("INSERT INTO t VALUES(1),(2); SAVEPOINT later; INSERT INTO t VALUES(4);"
                          "ROLLBACK TO later; COMMIT"), OUT(err)));
  assert(scalar(peer, "SELECT sum(v) FROM t") == 18);
  assert(bsq_finalize(s, OUT(err)) == SQLITE_ABORT_ROLLBACK);
  close_db(peer);
  close_db(h);
}

// The statements after a ROLLBACK in the same script run in autocommit.
static void rollback_in_script(void) {
  uint64_t h = open_db("script.db", 1), peer = open_db("script.db", 1);
  run(h, "CREATE TABLE t(v); INSERT INTO t VALUES(7); CREATE TABLE u(v)");
  uint64_t id = bsq_request(60000);
  assert(id);
  const char *sql = "ROLLBACK; INSERT INTO u VALUES(1); BEGIN; INSERT INTO u VALUES(2); COMMIT";
  for (int request = 0; request <= 1; ++request) {
    run(h, "BEGIN");
    uint64_t s = prepare(h, "UPDATE t SET v=0 RETURNING v");
    assert(bsq_step(s, OUT(err)) == SQLITE_ROW);
    assert(!(request ? bsq_exec_request(id, h, SQL(sql), OUT(err)) : bsq_exec(h, SQL(sql), OUT(err))));
    assert(scalar(peer, "SELECT count(*) FROM u") == 2 * (request + 1) && scalar(peer, "SELECT v FROM t") == 7);
    assert(bsq_finalize(s, OUT(err)) == SQLITE_ABORT_ROLLBACK);

    // The bridge cannot end a write it did not start. It must refuse instead.
    sqlite3_stmt *st = NULL;
    run(h, "BEGIN");
    assert(!sqlite3_prepare_v2(raw(h), "UPDATE t SET v=0 RETURNING v", -1, &st, NULL) && sqlite3_step(st) == SQLITE_ROW);
    memset(err, 0, sizeof err);
    uint32_t rc = request ? bsq_exec_request(id, h, SQL(sql), OUT(err)) : bsq_exec(h, SQL(sql), OUT(err));
    assert(rc == BSQ_BAD_ARG && bsq_error_code(OUT(err)) == rc && strstr((char *)err + 4, "unfinished write"));
    assert(!sqlite3_finalize(st) && !bsq_in_transaction(h) && scalar(h, "SELECT count(*) FROM u") == 2 * (request + 1));
  }
  assert(bsq_release(id));
  close_db(peer);
  close_db(h);
}

// A write that failed with BUSY before it began still counts as a writer.
static void busy_start(void) {
  uint64_t h = open_db("start.db", 1), peer = open_db("start.db", 1);
  run(h, "CREATE TABLE u(v)");
  for (int transaction = 0; transaction <= 1; ++transaction) {
    if (transaction) run(h, "BEGIN");
    run(peer, "BEGIN IMMEDIATE");
    uint64_t s = prepare(h, "INSERT INTO u VALUES(1)");
    assert(bsq_step(s, OUT(err)) == SQLITE_BUSY);
    run(peer, "ROLLBACK");
    assert(bsq_exec(h, SQL("INSERT INTO u VALUES(2)"), OUT(err)) == BSQ_BAD_ARG);
    if (transaction) {
      assert(!bsq_exec(h, SQL("ROLLBACK; INSERT INTO u VALUES(2)"), OUT(err)));
      assert(bsq_finalize(s, OUT(err)) == SQLITE_BUSY);
    } else {
      assert(bsq_finalize(s, OUT(err)) == SQLITE_BUSY && !bsq_exec(h, SQL("INSERT INTO u VALUES(2)"), OUT(err)));
    }
    assert(scalar(peer, "SELECT count(*) FROM u WHERE v=2") == transaction + 1);
  }
  close_db(peer);
  close_db(h);
}

// Closed statements must report every use instead of touching freed state.
static void refuses_use(uint64_t s) {
  uint64_t id = bsq_request(5000);
  Result r;
  uint8_t byte;
  assert(id);
#define RETIRED(call) do { \
    memset(err, 0, sizeof err); \
    (void)(call); \
    assert(bsq_error_code(OUT(err)) == BSQ_BAD_ARG); \
  } while (0)
  RETIRED(bsq_step(s, OUT(err)));
  RETIRED(bsq_step_request(id, s, OUT(err)));
  RETIRED(bsq_run_write(0, s, 0, r.v, 2, OUT(err)));
  RETIRED(bsq_reset(s, OUT(err)));
  RETIRED(bsq_clear_bindings(s, OUT(err)));
  RETIRED(bsq_bind_null(s, 1, OUT(err)));
  RETIRED(bsq_bind_i64(s, 1, 9, OUT(err)));
  RETIRED(bsq_bind_f64(s, 1, 9, OUT(err)));
  RETIRED(bsq_bind_text(s, 1, SQL("9"), OUT(err)));
  RETIRED(bsq_bind_bytes(s, 1, SQL("9"), OUT(err)));
  RETIRED(bsq_column_type(s, 0, OUT(err)));
  RETIRED(bsq_column_i64(s, 0, OUT(err)));
  RETIRED(bsq_column_f64(s, 0, OUT(err)));
  RETIRED(bsq_column_bytes(s, 0, &byte, 1, OUT(err)));
  assert(!bsq_column_count(s));
  assert(bsq_release(id));
}

static void active_close(int transaction) {
  uint64_t h = open_db("close.db", 1), peer = open_db("close.db", 1);
  run(h, "CREATE TABLE IF NOT EXISTS t(v UNIQUE); DELETE FROM t; INSERT INTO t VALUES(7)");
  uint64_t gone = prepare(h, "SELECT 1"), failed = prepare(h, "INSERT INTO t VALUES(7)");
  uint64_t idle = prepare(h, "INSERT INTO t VALUES(?1)"), reader = prepare(h, "SELECT v FROM t");
  assert(bsq_step(failed, OUT(err)) == SQLITE_CONSTRAINT_UNIQUE);
  assert(!bsq_bind_i64(idle, 1, 9, OUT(err)));
  if (transaction) run(h, "BEGIN IMMEDIATE");
  assert(bsq_step(reader, OUT(err)) == SQLITE_ROW);
  uint64_t paused = prepare(h, "UPDATE t SET v=8 RETURNING v");
  assert(bsq_step(paused, OUT(err)) == SQLITE_ROW && !writer_free(peer));
  assert(!bsq_finalize(gone, OUT(err))); // unlink from the middle
  memset(err, 0, sizeof err);
  assert(bsq_close(h, OUT(err)) == SQLITE_BUSY && bsq_error_code(OUT(err)) == SQLITE_BUSY);
  assert(writer_free(peer) && scalar(peer, "SELECT v FROM t") == 7);
  assert(scalar(peer, "PRAGMA wal_checkpoint(TRUNCATE)") == 0);
  refuses_use(paused);
  refuses_use(idle);
  assert(!bsq_finalize(idle, OUT(err)) && !bsq_finalize(reader, OUT(err)));
  assert(bsq_finalize(failed, OUT(err)) == SQLITE_CONSTRAINT_UNIQUE);
  Result r;
  assert(write_all(0, paused, 1, &r) == BSQ_BAD_ARG); // consumes it as well
  assert(scalar(peer, "SELECT count(*) FROM t WHERE v=7") == 1 && scalar(peer, "SELECT count(*) FROM t") == 1);
  close_db(peer);
}

static void plain_close(void) {
  uint64_t h = open_db("plain.db", 1), peer = open_db("plain.db", 1);
  run(h, "CREATE VIRTUAL TABLE f USING fts5(x); INSERT INTO f VALUES('word'); CREATE TABLE t(v)");
  // FTS5 keeps statements of its own. They are not the caller's to finalize.
  assert(scalar(h, "SELECT count(*) FROM f WHERE f MATCH 'word'") == 1);
  assert(sqlite3_next_stmt(raw(h), NULL) && !bsq_has_statements(h, 0));
  run(h, "BEGIN IMMEDIATE; INSERT INTO t VALUES(1)");
  assert(!writer_free(peer));
  close_db(h);
  assert(writer_free(peer) && scalar(peer, "SELECT count(*) FROM t") == 0);

  // A statement prepared on the raw handle keeps its snapshot after close.
  h = open_db("plain.db", 1);
  sqlite3_stmt *st = NULL;
  assert(!sqlite3_prepare_v2(raw(h), "SELECT * FROM sqlite_schema", -1, &st, NULL));
  assert(sqlite3_step(st) == SQLITE_ROW);
  assert(bsq_close(h, OUT(err)) == SQLITE_BUSY);
  assert(!sqlite3_finalize(st));
  assert(!bsq_close(0, OUT(err)));
  close_db(peer);
}

enum Refusal { CANCELLED, RELEASED, NO_ROOM, REFUSALS };

static void not_completed(int transaction) {
  uint64_t h = open_db("cancel.db", 1), peer = open_db("cancel.db", 1);
  run(h, "CREATE TABLE IF NOT EXISTS t(v); DELETE FROM t; INSERT INTO t VALUES(4),(5)");
  for (enum Refusal why = 0; why < REFUSALS; ++why) {
    for (int consume = 0; consume <= 1; ++consume) {
      if (transaction) run(h, "BEGIN IMMEDIATE; INSERT INTO t VALUES(6)");
      uint64_t id = bsq_request(60000), s = prepare(h, "UPDATE t SET v=0 RETURNING v");
      assert(id && bsq_step_request(id, s, OUT(err)) == SQLITE_ROW);
      if (why == CANCELLED) assert(bsq_cancel(id));
      if (why == RELEASED) assert(bsq_release(id));
      Result r = unset;
      // The last two are rejected before the statement resumes.
      if (why == NO_ROOM) assert(bsq_run_write(id, s, consume, r.v, 1, OUT(err)) == BSQ_BAD_ARG && r.v[0] == unset.v[0]);
      else assert(write_all(id, s, consume, &r) == (why == RELEASED ? BSQ_BAD_ARG : SQLITE_INTERRUPT));
      assert(!bsq_has_statements(h, 1) && bsq_has_statements(h, 0) == (uint32_t)!consume);
      // SQLite rolled the caller's transaction back with the write.
      assert(!bsq_in_transaction(h) && writer_free(peer));
      assert(scalar(peer, "SELECT sum(v) FROM t") == 9);
      if (!consume) assert(!bsq_finalize(s, OUT(err)));
      if (why != RELEASED) assert(bsq_release(id));
    }
  }
  close_db(peer);
  close_db(h);
}

// Prepare can fail at each allocation, including while registering the
// connection's statement list. None may leave a statement behind.
static void untracked(void) {
  uint64_t h = open_db("memory.db", 1);
  int seen = 0;
  uint64_t s = 0;
  for (int n = 0; !s; ++n) {
    assert(n < 1000);
    allocations = n;
    s = bsq_prepare(h, SQL("SELECT 1"), OUT(err));
    int used = allocations < 0;
    allocations = -1;
    assert(s ? !used : used);
    if (!s) {
      assert(!sqlite3_next_stmt(raw(h), NULL) && !bsq_has_statements(h, 0));
      if (bsq_error_code(OUT(err)) == BSQ_NO_MEMORY) ++seen;
    }
  }
  assert(seen && bsq_has_statements(h, 0) && !bsq_finalize(s, OUT(err)));
  close_db(h);
}

// A failed column read stays on the VM and would roll everything back at reset.
static void failed_read(void) {
  uint64_t h = open_db("read.db", 1);
  run(h, "CREATE TABLE t(v); BEGIN; INSERT INTO t VALUES(1); SAVEPOINT s");
  uint64_t s = prepare(h, "UPDATE t SET v=1234567 RETURNING v");
  assert(bsq_step(s, OUT(err)) == SQLITE_ROW);
  fail_read(s);
  assert(!bsq_exec(h, SQL("ROLLBACK TO s; COMMIT"), OUT(err)) && scalar(h, "SELECT v FROM t") == 1);
  assert(bsq_finalize(s, OUT(err)) == SQLITE_ABORT_ROLLBACK);
  close_db(h);
}

int main(void) {
  assert(!sqlite3_config(SQLITE_CONFIG_GETMALLOC, &original));
  sqlite3_mem_methods methods = original;
  methods.xMalloc = fail_malloc;
  assert(!sqlite3_config(SQLITE_CONFIG_MALLOC, &methods));
  assert(!sqlite3_config(SQLITE_CONFIG_LOOKASIDE, 0, 0));
  results();
  reuse();
  after_done(0);
  uint64_t id = bsq_request(60000);
  assert(id);
  after_done(id);
  assert(bsq_release(id));
  not_a_write();
  deferred_key();
  busy_commit();
  early_stop();
  overlapping_writes(0);
  overlapping_writes(1);
  statement_savepoints();
  for (enum Undo how = 0; how < UNDO_CASES; ++how) rolled_back(how);
  new_raw_transaction();
  savepoint_after_undone();
  rollback_in_script();
  busy_start();
  active_close(0);
  active_close(1);
  plain_close();
  not_completed(0);
  not_completed(1);
  untracked();
  failed_read();
  assert(!connections && !timer_running && !requests);
  puts("F8 write completion, transaction state and connection close passed");
}
