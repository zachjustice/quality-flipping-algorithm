#include <assert.h>
#include "db_flat.c"

#ifdef NDEBUG
#error F7 requires assertions
#endif

#define OUT(e) (e), sizeof(e)
#define SQL(s) (const uint8_t *)(s), sizeof(s) - 1
typedef uint8_t Error[BSQ_ERROR_SIZE];

// Read the actual SQLite session independently of the API under test.
static int scalar(sqlite3 *db, const char *sql) {
  sqlite3_stmt *st = NULL;
  assert(sqlite3_prepare_v2(db, sql, -1, &st, NULL) == SQLITE_OK);
  assert(sqlite3_step(st) == SQLITE_ROW);
  int value = sqlite3_column_int(st, 0);
  assert(sqlite3_finalize(st) == SQLITE_OK);
  return value;
}

static uint64_t prepare(uint64_t id, uint64_t h, const uint8_t *sql, size_t n, Error err) {
  return id ? bsq_prepare_request(id, h, sql, n, err, BSQ_ERROR_SIZE)
            : bsq_prepare(h, sql, n, err, BSQ_ERROR_SIZE);
}

static void reject(uint64_t id, uint64_t h, const uint8_t *sql, size_t n, uint32_t code) {
  Error err = {0};
  assert(!prepare(id, h, sql, n, err));
  assert(bsq_error_code(OUT(err)) == code);
  assert(!sqlite3_next_stmt((sqlite3 *)(uintptr_t)h, NULL));
}

static void single_statement(uint64_t id, uint64_t h) {
  sqlite3 *db = (sqlite3 *)(uintptr_t)h;
  assert(!sqlite3_exec(db, "PRAGMA busy_timeout=2300; PRAGMA foreign_keys=ON", NULL, NULL, NULL));
  reject(id, h, SQL("SELECT 7; SELECT 8"), BSQ_BAD_ARG);
  reject(id, h, SQL("SELECT 1; /* ok */ ; -- ok\n @"), BSQ_BAD_ARG);
  reject(id, h, SQL("SELECT 1\0; SELECT 2"), BSQ_BAD_ARG);
  reject(id, h, SQL("SELECT 1\0"), BSQ_BAD_ARG);
  reject(id, h, SQL(" ;-- no statement\n /* x */ ;;"), BSQ_NO_STATEMENT);
  reject(id, h, SQL("SELECT FROM"), SQLITE_ERROR);

  // Preparing either the prefix or the tail can change session settings.
  reject(id, h, SQL("SELECT 1; PRAGMA foreign_keys=OFF"), BSQ_BAD_ARG);
  assert(scalar(db, "PRAGMA foreign_keys") == 1);
  reject(id, h, SQL("; /* ; */ PRAGMA main.busy_timeout(0); ; -- x\n SELECT 1"), BSQ_BAD_ARG);
  assert(scalar(db, "PRAGMA busy_timeout") == 2300);
  reject(id, h, SQL("PRAGMA query_only=ON; SELECT 2"), BSQ_BAD_ARG);
  assert(scalar(db, "PRAGMA query_only") == 0);

  reject(id, h, SQL("EXPLAIN /* x */ PRAGMA foreign_keys=OFF; SELECT 2"), BSQ_BAD_ARG);
  assert(scalar(db, "PRAGMA foreign_keys") == 1);
  reject(id, h, SQL("EXPLAIN QUERY PLAN PRAGMA busy_timeout=0; SELECT 2"), BSQ_BAD_ARG);
  assert(scalar(db, "PRAGMA busy_timeout") == 2300);

  // A quoted semicolon inside a PRAGMA argument is data.
  Error err = {0};
  uint64_t st = prepare(id, h, SQL("PRAGMA table_info('a;b'); /* ; */ ;"), err);
  assert(st && !bsq_finalize(st, OUT(err)));

  // A Blood slice may end mid-buffer. Only the indicated bytes belong to SQL.
  static const char prefix[] = "; SELECT ';' AS [;]; ; /* ; */ ; -- comment\n";
  char buf[sizeof prefix + 16];
  memcpy(buf, prefix, sizeof prefix - 1);
  memcpy(buf + sizeof prefix - 1, "SELECT 2", 9);
  st = prepare(id, h, (const uint8_t *)buf, sizeof prefix - 1, err);
  assert(st);
  assert((id ? bsq_step_request(id, st, OUT(err)) : bsq_step(st, OUT(err))) == SQLITE_ROW);
  assert(!bsq_finalize(st, OUT(err)));
}

static void scripts(uint64_t id, uint64_t h) {
  sqlite3 *db = (sqlite3 *)(uintptr_t)h;
  Error err = {0};
  static const char truncated[] = "CREATE TABLE t(x);\0 SELECT 1";
  uint32_t rc = id ? bsq_exec_request(id, h, SQL(truncated), OUT(err))
                   : bsq_exec(h, SQL(truncated), OUT(err));
  assert(rc == BSQ_BAD_ARG && bsq_error_code(OUT(err)) == rc);
  assert(scalar(db, "SELECT count(*) FROM sqlite_master WHERE name='t'") == 0);

  static const char script[] =
    "CREATE TABLE t(x); CREATE TABLE log(x);"
    "CREATE TRIGGER audit AFTER INSERT ON t BEGIN "
    "INSERT INTO log VALUES(new.x); INSERT INTO log VALUES(new.x+1); END;"
    "INSERT INTO t VALUES(6)";
  assert(!(id ? bsq_exec_request(id, h, SQL(script), OUT(err)) : bsq_exec(h, SQL(script), OUT(err))));
  assert(scalar(db, "SELECT sum(x) FROM log") == 13);

  static const char trigger[] =
    "CREATE TRIGGER edit AFTER UPDATE ON t BEGIN "
    "INSERT INTO log VALUES(old.x); INSERT INTO log VALUES(new.x); END; ; /* trailing */";
  uint64_t st = prepare(id, h, SQL(trigger), err);
  assert(st);
  assert((id ? bsq_step_request(id, st, OUT(err)) : bsq_step(st, OUT(err))) == SQLITE_DONE);
  assert(!bsq_finalize(st, OUT(err)));
  assert(!sqlite3_exec(db, "UPDATE t SET x=2", NULL, NULL, NULL));
  assert(scalar(db, "SELECT sum(x) FROM log") == 21);
}

int main(void) {
  for (int requested = 0; requested <= 1; ++requested) {
    sqlite3 *db = NULL;
    assert(!sqlite3_open(":memory:", &db));
    uint64_t h = (uint64_t)(uintptr_t)db;
    uint64_t id = requested ? bsq_request(5000) : 0;
    assert(!requested || id);
    single_statement(id, h);
    scripts(id, h);
    if (id) assert(bsq_release(id));
    assert(!sqlite3_close(db));
  }
  puts("F7 single SQL, session integrity and trigger scripts passed");
}
