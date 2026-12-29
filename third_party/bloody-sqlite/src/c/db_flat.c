// The thin C layer over SQLite for bloody_sqlite. Every name starts with bsq_. Blood sees handles as u64 (0 = none),
// texts and bytes as (pointer, length). Each caller owns its connection and all statements through
// completion, including cleanup. Lifetime operations (close, finalize) require exclusive access.
// Distinct connections may run concurrently.
// Codes: 0 is success; SQLite's own codes otherwise (100 = a row, 101 = done); bit 31 tags wrapper failures.
#include <stdint.h>
#include <errno.h>
#include <time.h>
#include <sys/stat.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <limits.h>
#include "../../vendor/sqlite/sqlite3.h"
#ifdef _WIN32
#include "win.h"
#else
#include <unistd.h>
#endif

// SQLite returns nonnegative signed ints. Keep its extended result intact.
#define BSQ_WRAPPER_BIT UINT32_C(0x80000000)
#define BSQ_WRAPPER(n) (BSQ_WRAPPER_BIT | (n))
#define BSQ_NO_MEMORY BSQ_WRAPPER(7) // allocation in this bridge
#define BSQ_BAD_ARG BSQ_WRAPPER(1001)     // a null or too long argument, or a mode that does not exist
#define BSQ_BAD_SHAPE BSQ_WRAPPER(1002)   // values that do not fit the statement: wrong count, or offsets out of order
#define BSQ_NO_STATEMENT BSQ_WRAPPER(1003) // the text holds no statement (only spaces or a comment)

// Blood supplies a fresh byte slice per operation. Use memcpy because it may be unaligned.
// The snapshot is valid after cleanup and independent of the thread and connection.
enum { BSQ_ERROR_SIZE = sizeof(uint32_t) + 512 };
typedef struct { uint8_t *data; size_t len; } ErrorOut;

static uint32_t fail_code(ErrorOut err, uint32_t code, const char *text) {
  if (err.data && err.len >= BSQ_ERROR_SIZE) {
    memcpy(err.data, &code, sizeof code);
    snprintf((char *)err.data + sizeof code, 512, "%s", text);
  }
  return code;
}

uint32_t bsq_error_code(const uint8_t *data, size_t len) {
  uint32_t code;
  if (!data || len < BSQ_ERROR_SIZE) return BSQ_BAD_ARG;
  memcpy(&code, data, sizeof code);
  return code;
}

// Zero means this failure has no SQLite primary code.
uint32_t bsq_error_primary(const uint8_t *data, size_t len) {
  uint32_t code = bsq_error_code(data, len);
  return (code & BSQ_WRAPPER_BIT) ? 0 : code & 0xff;
}

static uint32_t fail_db(ErrorOut err, sqlite3 *db, int rc) {
  const char *m = db ? sqlite3_errmsg(db) : NULL;
  return fail_code(err, rc, m ? m : sqlite3_errstr(rc));
}

// Hold SQLite's recursive connection mutex across the call and diagnostic copy.
// Clang/GCC scope cleanup also covers early returns in the bulk helpers.
static void unlock_db(sqlite3_mutex **mutex) { sqlite3_mutex_leave(*mutex); }
#define LOCK_DB(db) \
  sqlite3_mutex *guard __attribute__((cleanup(unlock_db))) = sqlite3_db_mutex(db); \
  sqlite3_mutex_enter(guard)

// Copies at most cap bytes and returns the length of all of them, so a caller can ask again with a larger buffer.
static uint32_t put(const void *p, size_t n, uint8_t *out, size_t cap) {
  if (out && p) memcpy(out, p, n < cap ? n : cap);
  return (uint32_t)n;
}

static char *cstring(const uint8_t *p, size_t n) {
  char *s = malloc(n + 1);
  if (!s) return NULL;
  if (n) memcpy(s, p, n);
  s[n] = 0;
  return s;
}

// The caller supplies a bounded, NUL-free filesystem path.
static char *open_db_path(const uint8_t *path, size_t n, int immutable) {
#ifdef _WIN32
  // Add the verbatim prefix for long paths and turn `/` into `\`.
  wchar_t w[BSQ_PATH_MAX];
  char u8[BSQ_PATH_MAX * 4];
  char why[64];
  char *p = cstring(path, n);
  if (!p) return NULL;
  if (bsq_win_wide(p, w, BSQ_PATH_MAX, 1, why, sizeof why) &&
      bsq_from_wide(w, u8, sizeof u8)) {
    path = (const uint8_t *)u8;
    n = strlen(u8);
  }
  free(p);
#endif
  if (!immutable) {
    // Even if URI parsing is enabled globally, a relative "file:" is literal.
    if (n < 5 || memcmp(path, "file:", 5)) return cstring(path, n);
    char *out = malloc(n + 3);
    if (!out) return NULL;
    memcpy(out, "./", 2);
    memcpy(out + 2, path, n);
    out[n + 2] = 0;
    return out;
  }

  // Encode every byte, including leading slashes, so only we can supply URI
  // parameters or an authority. The VFS resolves symlinks before "..".
  static const char hex[] = "0123456789ABCDEF";
  char *uri = malloc(3 * n + sizeof("file:?immutable=1"));
  if (!uri) return NULL;
  memcpy(uri, "file:", 5);
  char *q = uri + 5;
  for (size_t i = 0; i < n; ++i) {
    *q++ = '%';
    *q++ = hex[path[i] >> 4];
    *q++ = hex[path[i] & 15];
  }
  strcpy(q, "?immutable=1");
  return uri;
}

uint32_t bsq_version(uint8_t *out, size_t cap) {
  const char *v = sqlite3_libversion();
  return put(v, strlen(v), out, cap);
}

#define BSQ_SESSION BSQ_WRAPPER(1009)

// Private DbFlat mode numbers. Only the disposable helpers can select PART.
enum { BSQ_CREATE = 0, BSQ_LIVE_RO = 1, BSQ_PART = 2, BSQ_EXISTING_RW = 3, BSQ_IMMUTABLE = 4 };

static int read_only(uint32_t mode) {
  return mode == BSQ_LIVE_RO || mode == BSQ_IMMUTABLE;
}

typedef struct {
  uint32_t mode, wal, sync, fk, busy_ms;
} OpenOptions;

typedef struct { int rows; char value[32]; } Scalar;

static int read_scalar(void *data, int n, char **values, char **names) {
  Scalar *s = data;
  (void)names;
  s->rows++;
  if (n == 1 && values[0] && strlen(values[0]) < sizeof s->value)
    strcpy(s->value, values[0]);
  return 0;
}

// Unknown PRAGMAs may succeed with no row. Assignments may return the old mode.
static uint32_t verify(sqlite3 *db, ErrorOut err, const char *sql, const char *expected) {
  Scalar result = {0};
  int rc = sqlite3_exec(db, sql, read_scalar, &result, NULL);
  if (rc != SQLITE_OK) return fail_db(err, db, rc);
  if (result.rows != 1 || strcmp(result.value, expected))
    return fail_code(err, BSQ_SESSION, sql);
  return 0;
}

#ifndef _WIN32
// SQLite defers opening the rollback journal until the first write. Check
// its resolved directory without creating a file or taking a writer lock.
static uint32_t verify_rollback_access(sqlite3 *db, ErrorOut err) {
  const char *journal = sqlite3_filename_journal(sqlite3_db_filename(db, "main"));
  const char *slash = journal ? strrchr(journal, '/') : NULL;
  if (!slash) return fail_code(err, BSQ_SESSION, "missing rollback journal path");
  char *dir = cstring((const uint8_t *)journal, (size_t)(slash - journal) + 1);
  if (!dir) return fail_code(err, BSQ_NO_MEMORY, "out of memory");
  int denied = access(dir, W_OK | X_OK);
  free(dir);
  // SQLite uses O_NOFOLLOW. A dangling link also yields ENOENT from access().
  struct stat st;
  if (!denied) {
    if (lstat(journal, &st)) denied = errno != ENOENT;
    else denied = !S_ISREG(st.st_mode) || access(journal, R_OK | W_OK);
  }
  if (denied)
    return fail_code(err, BSQ_SESSION, "cannot write rollback journal");
  return 0;
}
#endif

static uint32_t configure(sqlite3 *db, ErrorOut err, OpenOptions o) {
  const char *journal = o.mode == BSQ_PART ? "off" : o.wal ? "wal" : NULL;
  uint32_t rc;
  Scalar original = {0};
  if (!journal) {
    int status = sqlite3_exec(db, "PRAGMA journal_mode", read_scalar, &original, NULL);
    if (status != SQLITE_OK) return fail_db(err, db, status);
    if (original.rows != 1 || !original.value[0] || !strcmp(original.value, "off"))
      return fail_code(err, BSQ_SESSION, "invalid initial journal mode");
    journal = original.value;
  } else {
    rc = verify(db, err, o.wal ? "PRAGMA journal_mode=WAL" : "PRAGMA journal_mode=OFF", journal);
    if (rc) return rc;
  }
  char setup[192];
  snprintf(setup, sizeof setup,
           "PRAGMA synchronous=%u; PRAGMA foreign_keys=%u; PRAGMA query_only=%d;"
           "PRAGMA cache_size=-8192; SELECT count(*) FROM sqlite_master;",
           o.sync, o.fk, read_only(o.mode));
  int status = sqlite3_exec(db, setup, NULL, NULL, NULL);
  if (status != SQLITE_OK) return fail_db(err, db, status);
  rc = verify(db, err, "PRAGMA journal_mode", journal);
  if (rc) return rc;
#ifndef _WIN32
  if (!read_only(o.mode) && o.mode != BSQ_PART && strcmp(journal, "wal")) {
    rc = verify_rollback_access(db, err);
    if (rc) return rc;
  }
#endif
  const char *levels[] = {"0", "1", "2", "3"};
  rc = verify(db, err, "PRAGMA synchronous", levels[o.sync]);
  if (rc) return rc;
  rc = verify(db, err, "PRAGMA foreign_keys", o.fk ? "1" : "0");
  if (rc) return rc;
  rc = verify(db, err, "PRAGMA query_only", read_only(o.mode) ? "1" : "0");
  if (rc) return rc;
  rc = verify(db, err, "PRAGMA cache_size", "-8192");
  if (rc) return rc;

  status = sqlite3_busy_timeout(db, (int)o.busy_ms);
  if (status != SQLITE_OK) return fail_db(err, db, status);
  char timeout[16];
  snprintf(timeout, sizeof timeout, "%u", o.busy_ms);
  return verify(db, err, "PRAGMA busy_timeout", timeout);
}

static int64_t now_ms(void) {
  struct timespec t;
  if (clock_gettime(CLOCK_MONOTONIC, &t)) return -1;
  return (int64_t)t.tv_sec * 1000 + t.tv_nsec / 1000000;
}

// Serialize cold WAL index initialization (F2). Share one retry budget between
// admission and SQLite contention. Never sleep holding the startup mutex.
static uint32_t setup_session(sqlite3 *db, ErrorOut err, OpenOptions o) {
  sqlite3_mutex *startup = sqlite3_mutex_alloc(SQLITE_MUTEX_STATIC_APP1);
  int64_t start = now_ms();
  if (start < 0) return fail_code(err, BSQ_SESSION, "startup clock unavailable");
  for (;;) {
    uint32_t rc;
    if (sqlite3_mutex_try(startup) == SQLITE_OK) {
      int status = sqlite3_busy_timeout(db, 0);
      rc = status == SQLITE_OK ? configure(db, err, o) : fail_db(err, db, status);
      sqlite3_mutex_leave(startup);
    } else {
      rc = fail_code(err, SQLITE_BUSY, "connection setup busy");
    }
    if ((rc & 255) != SQLITE_BUSY && (rc & 255) != SQLITE_LOCKED) return rc;
    int64_t now = now_ms();
    if (now < start || now - start >= o.busy_ms) return rc;
    sqlite3_sleep(1);
    now = now_ms();
    if (now < start || now - start >= o.busy_ms) return rc;
  }
}

// The WAL and its shared memory can be read-only independently of main.
int bsq_main_wal_readonly(sqlite3 *db);

// SQLite may silently downgrade a writable open, and special names such as
// :memory: can bypass file access altogether.
static uint32_t verify_access(sqlite3 *db, ErrorOut err, uint32_t mode) {
  const char *file = sqlite3_db_filename(db, "main");
  if (!file || !*file || sqlite3_db_readonly(db, "main") != read_only(mode) ||
      (!read_only(mode) && bsq_main_wal_readonly(db)) ||
      sqlite3_uri_boolean(file, "immutable", 0) != (mode == BSQ_IMMUTABLE))
    return fail_code(err, BSQ_SESSION, "unexpected database file or access mode");

  struct stat st;
  if (mode == BSQ_IMMUTABLE) {
    // A symlink can hide a WAL at the target. The caller must still guarantee
    // a self-contained, stable file through close.
    const char *wal = sqlite3_filename_wal(file);
    if (!wal || !*wal || stat(wal, &st) == 0 || errno != ENOENT)
      return fail_code(err, BSQ_SESSION, "cannot establish absence of snapshot WAL");
  }
  // NOFOLLOW rejects symlinks. A hard link can also alias a live database.
  if (mode == BSQ_PART && (stat(file, &st) || !S_ISREG(st.st_mode) || st.st_nlink != 1))
    return fail_code(err, BSQ_BAD_ARG, "expected unshared regular part file");
  return 0;
}

uint64_t bsq_open_options(const uint8_t *path, size_t pn, uint32_t mode, uint32_t wal,
                          uint32_t sync, uint32_t fk, uint32_t busy_ms, uint8_t *error, size_t cap) {
  ErrorOut err = {error, cap};
  if (!path || pn == 0 || pn > 4000 || memchr(path, 0, pn) || mode > BSQ_IMMUTABLE) {
    fail_code(err, BSQ_BAD_ARG, "bad path or mode");
    return 0;
  }
  if (mode == BSQ_PART && (pn <= 5 || memcmp(path + pn - 5, ".part", 5))) {
    fail_code(err, BSQ_BAD_ARG, "expected disposable part path");
    return 0;
  }
  if (wal > 1 || (wal && mode != BSQ_CREATE) ||
      sync > 3 || (sync == 0) != (mode == BSQ_PART) || fk > 1 || busy_ms > INT_MAX) {
    fail_code(err, BSQ_BAD_ARG, "bad session options");
    return 0;
  }
  char *p = open_db_path(path, pn, mode == BSQ_IMMUTABLE);
  if (!p) { fail_code(err, BSQ_NO_MEMORY, "out of memory"); return 0; }
  int flags = read_only(mode) ? SQLITE_OPEN_READONLY : SQLITE_OPEN_READWRITE;
  if (mode == BSQ_CREATE || mode == BSQ_PART) flags |= SQLITE_OPEN_CREATE;
  if (mode == BSQ_IMMUTABLE) flags |= SQLITE_OPEN_URI;
  if (mode == BSQ_PART) flags |= SQLITE_OPEN_NOFOLLOW;
  sqlite3 *db = NULL;
  int rc = sqlite3_open_v2(p, &db, flags | SQLITE_OPEN_FULLMUTEX | SQLITE_OPEN_EXRESCODE, NULL);
  free(p);
  if (rc != SQLITE_OK) { fail_db(err, db, rc); sqlite3_close(db); return 0; }
  OpenOptions options = {mode, wal, sync, fk, busy_ms};
  // A retried BUSY must never escape through a successful open's snapshot.
  uint8_t scratch[BSQ_ERROR_SIZE] = {0};
  ErrorOut pending = {scratch, sizeof scratch};
  uint32_t failure = verify_access(db, pending, mode);
  if (!failure) failure = setup_session(db, pending, options);
  // Reading page one during setup can reveal an unsupported write format.
  if (!failure) failure = verify_access(db, pending, mode);
  if (failure) {
    fail_code(err, failure, (const char *)scratch + sizeof(uint32_t));
    sqlite3_close_v2(db);
    return 0;
  }
  return (uint64_t)(uintptr_t)db;
}

uint64_t bsq_open(const uint8_t *path, size_t pn, uint32_t mode, uint8_t *error, size_t cap) {
  return bsq_open_options(path, pn, mode, mode == BSQ_CREATE, mode == BSQ_PART ? 0 : 2,
                          mode != BSQ_PART, 5000, error, cap);
}

uint32_t bsq_close(uint64_t h, uint8_t *error, size_t cap) {
  ErrorOut err = {error, cap};
  int rc = sqlite3_close_v2((sqlite3 *)(uintptr_t)h);
  return rc == SQLITE_OK ? 0 : fail_db(err, NULL, rc);
}

// Runs every statement of the text. No rows are returned.
uint32_t bsq_exec(uint64_t h, const uint8_t *sql, size_t n, uint8_t *error, size_t cap) {
  ErrorOut err = {error, cap};
  sqlite3 *db = (sqlite3 *)(uintptr_t)h;
  LOCK_DB(db);
  char *s = cstring(sql, n);
  if (!s) return fail_code(err, BSQ_NO_MEMORY, "out of memory");
  int rc = sqlite3_exec(db, s, NULL, NULL, NULL);
  free(s);
  return rc == SQLITE_OK ? 0 : fail_db(err, db, rc);
}

uint64_t bsq_prepare(uint64_t h, const uint8_t *sql, size_t n, uint8_t *error, size_t cap) {
  ErrorOut err = {error, cap};
  sqlite3 *db = (sqlite3 *)(uintptr_t)h;
  LOCK_DB(db);
  if (n > INT_MAX) { fail_code(err, BSQ_BAD_ARG, "statement too long"); return 0; }
  sqlite3_stmt *st = NULL;
  int rc = sqlite3_prepare_v3(db, (const char *)sql, (int)n, SQLITE_PREPARE_PERSISTENT, &st, NULL);
  if (rc != SQLITE_OK) { fail_db(err, db, rc); return 0; }
  if (!st) { fail_code(err, BSQ_NO_STATEMENT, "the text holds no statement"); return 0; }
  return (uint64_t)(uintptr_t)st;
}

// Rows changed by the last INSERT, UPDATE or DELETE on this connection; a SELECT leaves the count alone.
uint64_t bsq_changes(uint64_t h) { return (uint64_t)sqlite3_changes64((sqlite3 *)(uintptr_t)h); }

// The rowid of the last row inserted on this connection.
int64_t bsq_last_rowid(uint64_t h) { return (int64_t)sqlite3_last_insert_rowid((sqlite3 *)(uintptr_t)h); }

// Releases the statement. Its last error, if any, is returned.
uint32_t bsq_finalize(uint64_t s, uint8_t *error, size_t cap) {
  ErrorOut err = {error, cap};
  sqlite3_stmt *st = (sqlite3_stmt *)(uintptr_t)s;
  // close_v2 can leave a zombie whose mutex is destroyed by finalize.
  // Collect the statement diagnostic while its parent is still alive.
  int prior = sqlite3_reset(st);
  if (prior != SQLITE_OK) fail_db(err, sqlite3_db_handle(st), prior);
  int rc = sqlite3_finalize(st);
  if (prior != SQLITE_OK) return prior;
  return rc == SQLITE_OK ? 0 : fail_db(err, NULL, rc);
}

uint32_t bsq_reset(uint64_t s, uint8_t *error, size_t cap) {
  ErrorOut err = {error, cap};
  sqlite3_stmt *st = (sqlite3_stmt *)(uintptr_t)s;
  LOCK_DB(sqlite3_db_handle(st));
  int rc = sqlite3_reset(st);
  return rc == SQLITE_OK ? 0 : fail_db(err, sqlite3_db_handle(st), rc);
}

// 100 when there is a row, 101 when the statement is done, otherwise an error code.
uint32_t bsq_step(uint64_t s, uint8_t *error, size_t cap) {
  ErrorOut err = {error, cap};
  sqlite3_stmt *st = (sqlite3_stmt *)(uintptr_t)s;
  LOCK_DB(sqlite3_db_handle(st));
  int rc = sqlite3_step(st);
  if (rc == SQLITE_ROW || rc == SQLITE_DONE) return (uint32_t)rc;
  return fail_db(err, sqlite3_db_handle(st), rc);
}

// Parameters are numbered from 1, as in SQLite.
uint32_t bsq_bind_null(uint64_t s, uint32_t i, uint8_t *error, size_t cap) {
  ErrorOut err = {error, cap};
  sqlite3_stmt *st = (sqlite3_stmt *)(uintptr_t)s;
  LOCK_DB(sqlite3_db_handle(st));
  int rc = sqlite3_bind_null(st, (int)i);
  return rc == SQLITE_OK ? 0 : fail_db(err, sqlite3_db_handle(st), rc);
}

uint32_t bsq_bind_i64(uint64_t s, uint32_t i, int64_t v, uint8_t *error, size_t cap) {
  ErrorOut err = {error, cap};
  sqlite3_stmt *st = (sqlite3_stmt *)(uintptr_t)s;
  LOCK_DB(sqlite3_db_handle(st));
  int rc = sqlite3_bind_int64(st, (int)i, (sqlite3_int64)v);
  return rc == SQLITE_OK ? 0 : fail_db(err, sqlite3_db_handle(st), rc);
}

// SQLite stores a NaN as NULL and keeps the other double values bit for bit.
uint32_t bsq_bind_f64(uint64_t s, uint32_t i, double v, uint8_t *error, size_t cap) {
  ErrorOut err = {error, cap};
  sqlite3_stmt *st = (sqlite3_stmt *)(uintptr_t)s;
  LOCK_DB(sqlite3_db_handle(st));
  int rc = sqlite3_bind_double(st, (int)i, v);
  return rc == SQLITE_OK ? 0 : fail_db(err, sqlite3_db_handle(st), rc);
}

// SQLITE_TRANSIENT: SQLite takes its own copy, so the caller's buffer may go at once.
uint32_t bsq_bind_text(uint64_t s, uint32_t i, const uint8_t *p, size_t n, uint8_t *error, size_t cap) {
  ErrorOut err = {error, cap};
  sqlite3_stmt *st = (sqlite3_stmt *)(uintptr_t)s;
  LOCK_DB(sqlite3_db_handle(st));
  if (n > INT_MAX) return fail_code(err, BSQ_BAD_ARG, "text too long");
  int rc = sqlite3_bind_text(st, (int)i, p ? (const char *)p : "", (int)n, SQLITE_TRANSIENT);
  return rc == SQLITE_OK ? 0 : fail_db(err, sqlite3_db_handle(st), rc);
}

uint32_t bsq_bind_bytes(uint64_t s, uint32_t i, const uint8_t *p, size_t n, uint8_t *error, size_t cap) {
  ErrorOut err = {error, cap};
  sqlite3_stmt *st = (sqlite3_stmt *)(uintptr_t)s;
  LOCK_DB(sqlite3_db_handle(st));
  if (n > INT_MAX) return fail_code(err, BSQ_BAD_ARG, "bytes too long");
  int rc = sqlite3_bind_blob(st, (int)i, p ? (const void *)p : "", (int)n, SQLITE_TRANSIENT);
  return rc == SQLITE_OK ? 0 : fail_db(err, sqlite3_db_handle(st), rc);
}

// Columns are numbered from 0.
uint32_t bsq_column_count(uint64_t s) { return (uint32_t)sqlite3_column_count((sqlite3_stmt *)(uintptr_t)s); }

// 1 integer, 2 real, 3 text, 4 blob, 5 null.
uint32_t bsq_column_type(uint64_t s, uint32_t c) { return (uint32_t)sqlite3_column_type((sqlite3_stmt *)(uintptr_t)s, (int)c); }

int64_t bsq_column_i64(uint64_t s, uint32_t c) { return (int64_t)sqlite3_column_int64((sqlite3_stmt *)(uintptr_t)s, (int)c); }

// NULL reads as 0.0, as sqlite3_column_int64 reads NULL as 0.
double bsq_column_f64(uint64_t s, uint32_t c) { return sqlite3_column_double((sqlite3_stmt *)(uintptr_t)s, (int)c); }

// The bytes of a text or blob column. The blob pointer is read before the length, as SQLite asks.
uint32_t bsq_column_bytes(uint64_t s, uint32_t c, uint8_t *out, size_t cap) {
  sqlite3_stmt *st = (sqlite3_stmt *)(uintptr_t)s;
  LOCK_DB(sqlite3_db_handle(st));
  const void *p = sqlite3_column_blob(st, (int)c);
  int n = sqlite3_column_bytes(st, (int)c);
  if (!p || n < 0) return 0;
  return put(p, (size_t)n, out, cap);
}

// Prepares an insert with `want` parameters. On failure the error is set and NULL returned.
static sqlite3_stmt *prepare_insert(ErrorOut err, sqlite3 *db, const uint8_t *sql, size_t sn, uint32_t want) {
  if (sn > INT_MAX) { fail_code(err, BSQ_BAD_ARG, "statement too long"); return NULL; }
  sqlite3_stmt *st = NULL;
  int rc = sqlite3_prepare_v3(db, (const char *)sql, (int)sn, SQLITE_PREPARE_PERSISTENT, &st, NULL);
  if (rc != SQLITE_OK) { fail_db(err, db, rc); return NULL; }
  if (!st) { fail_code(err, BSQ_NO_STATEMENT, "the text holds no statement"); return NULL; }
  if (sqlite3_bind_parameter_count(st) != (int)want) {
    sqlite3_finalize(st);
    fail_code(err, BSQ_BAD_SHAPE, "the statement needs one parameter for each column");
    return NULL;
  }
  return st;
}

// Inserts a whole table of integers in one call. `v` holds the columns one after another, each with `rows` values:
// value of column c in row r is v[c * rows + r], where rows = vn / ncols. Runs inside the caller's transaction.
uint32_t bsq_insert_u32(uint64_t h, const uint8_t *sql, size_t sn, uint32_t ncols, const uint32_t *v, size_t vn, uint8_t *error, size_t cap) {
  ErrorOut err = {error, cap};
  sqlite3 *db = (sqlite3 *)(uintptr_t)h;
  LOCK_DB(db);
  if (ncols == 0 || vn % ncols) return fail_code(err, BSQ_BAD_SHAPE, "the values are not a whole number of rows");
  sqlite3_stmt *st = prepare_insert(err, db, sql, sn, ncols);
  if (!st) return bsq_error_code(error, cap);
  size_t rows = vn / ncols;
  uint32_t rc = 0;
  for (size_t r = 0; r < rows && !rc; r++) {
    for (uint32_t c = 0; c < ncols; c++) sqlite3_bind_int64(st, (int)c + 1, (sqlite3_int64)v[c * rows + r]);
    int s = sqlite3_step(st);
    if (s != SQLITE_DONE && s != SQLITE_ROW) rc = fail_db(err, db, s);
    sqlite3_reset(st);
  }
  sqlite3_finalize(st);
  return rc;
}

// The same for 64-bit integers.
uint32_t bsq_insert_i64(uint64_t h, const uint8_t *sql, size_t sn, uint32_t ncols, const int64_t *v, size_t vn, uint8_t *error, size_t cap) {
  ErrorOut err = {error, cap};
  sqlite3 *db = (sqlite3 *)(uintptr_t)h;
  LOCK_DB(db);
  if (ncols == 0 || vn % ncols) return fail_code(err, BSQ_BAD_SHAPE, "the values are not a whole number of rows");
  sqlite3_stmt *st = prepare_insert(err, db, sql, sn, ncols);
  if (!st) return bsq_error_code(error, cap);
  size_t rows = vn / ncols;
  uint32_t rc = 0;
  for (size_t r = 0; r < rows && !rc; r++) {
    for (uint32_t c = 0; c < ncols; c++) sqlite3_bind_int64(st, (int)c + 1, (sqlite3_int64)v[c * rows + r]);
    int s = sqlite3_step(st);
    if (s != SQLITE_DONE && s != SQLITE_ROW) rc = fail_db(err, db, s);
    sqlite3_reset(st);
  }
  sqlite3_finalize(st);
  return rc;
}

// Inserts one text column: row r holds the bytes bytes[offs[r] .. offs[r+1]), so offs has rows + 1 entries, starts at 0
// and ends at bn. The statement has one parameter.
uint32_t bsq_insert_text(uint64_t h, const uint8_t *sql, size_t sn, const uint8_t *bytes, size_t bn, const uint32_t *offs, size_t on, uint8_t *error, size_t cap) {
  ErrorOut err = {error, cap};
  sqlite3 *db = (sqlite3 *)(uintptr_t)h;
  LOCK_DB(db);
  if (on == 0 || offs[0] != 0 || offs[on - 1] != bn) return fail_code(err, BSQ_BAD_SHAPE, "offsets must start at 0 and end at the length");
  for (size_t r = 0; r + 1 < on; r++)
    if (offs[r + 1] < offs[r]) return fail_code(err, BSQ_BAD_SHAPE, "offsets go backwards");
  sqlite3_stmt *st = prepare_insert(err, db, sql, sn, 1);
  if (!st) return bsq_error_code(error, cap);
  uint32_t rc = 0;
  for (size_t r = 0; r + 1 < on && !rc; r++) {
    const char *p = bytes ? (const char *)bytes + offs[r] : "";
    // SQLITE_STATIC: the buffer stays until this statement is reset, a few lines below.
    sqlite3_bind_text(st, 1, p, (int)(offs[r + 1] - offs[r]), SQLITE_STATIC);
    int s = sqlite3_step(st);
    if (s != SQLITE_DONE && s != SQLITE_ROW) rc = fail_db(err, db, s);
    sqlite3_reset(st);
  }
  sqlite3_finalize(st);
  return rc;
}

// Makes `dst` a copy of `src`: a clone that shares its pages with `src` where the file system can
// (macOS clonefile, Linux FICLONE), else a byte copy. `dst` must not exist. `force_copy` != 0 skips the clone (the
// tests use it for the fallback). Returns 0 when the copy is a clone, 1 when it is a byte copy, else a code with the
// text (the copy is removed again when it fails part way).
#ifdef _WIN32
static uint32_t copy_bytes(ErrorOut err, const char *from, const char *to) {
  wchar_t wf[BSQ_PATH_MAX], wt[BSQ_PATH_MAX];
  char why[256];
  if (!bsq_win_wide(from, wf, BSQ_PATH_MAX, 1, why, sizeof why)) return fail_code(err, BSQ_WRAPPER(1007), "the file to copy cannot be read");
  if (GetFileAttributesW(wf) == INVALID_FILE_ATTRIBUTES) return fail_code(err, BSQ_WRAPPER(1007), "the file to copy cannot be read");
  if (!bsq_win_wide(to, wt, BSQ_PATH_MAX, 1, why, sizeof why)) return fail_code(err, BSQ_WRAPPER(1008), "the copy cannot be created");
  if (!CopyFileW(wf, wt, TRUE)) return fail_code(err, BSQ_WRAPPER(1008), "the copy cannot be created");
  return 0;
}
#else
#include <fcntl.h>
#if defined(__APPLE__)
#include <sys/clonefile.h>
#endif
#if defined(__linux__)
#include <sys/ioctl.h>
#include <linux/fs.h>
#endif

static uint32_t copy_bytes(ErrorOut err, const char *from, const char *to) {
  int in = open(from, O_RDONLY);
  if (in < 0) return fail_code(err, BSQ_WRAPPER(1007), "the file to copy cannot be read");
  int out = open(to, O_WRONLY | O_CREAT | O_EXCL, 0644);
  if (out < 0) { close(in); return fail_code(err, BSQ_WRAPPER(1008), "the copy cannot be created"); }
  char buf[16384];
  uint32_t rc = 0;
  for (;;) {
    ssize_t n = read(in, buf, sizeof buf);
    if (n < 0) { rc = fail_code(err, BSQ_WRAPPER(1007), "the file to copy cannot be read"); break; }
    if (n == 0) break;
    ssize_t off = 0;
    while (off < n) {
      ssize_t w = write(out, buf + off, (size_t)(n - off));
      if (w <= 0) { rc = fail_code(err, BSQ_WRAPPER(1008), "the copy cannot be written"); break; }
      off += w;
    }
    if (rc) break;
  }
  close(in);
  if (close(out) != 0 && !rc) rc = fail_code(err, BSQ_WRAPPER(1008), "the copy cannot be written");
  if (rc) unlink(to);
  return rc;
}
#endif

uint32_t bsq_clone(const uint8_t *src, size_t sn, const uint8_t *dst, size_t dn, uint32_t force_copy, uint8_t *error, size_t cap) {
  ErrorOut err = {error, cap};
  if (!src || !dst || sn == 0 || dn == 0 || sn > 4000 || dn > 4000) return fail_code(err, BSQ_BAD_ARG, "bad path for a copy");
  char *a = cstring(src, sn), *b = cstring(dst, dn);
  if (!a || !b) { free(a); free(b); return fail_code(err, BSQ_NO_MEMORY, "out of memory"); }
  uint32_t rc;
  if (!force_copy) {
#if defined(_WIN32)
    rc = 2;
#elif defined(__APPLE__)
    if (clonefile(a, b, 0) == 0) rc = 0; else rc = 2;
#elif defined(__linux__)
    int in = open(a, O_RDONLY), out = in < 0 ? -1 : open(b, O_WRONLY | O_CREAT | O_EXCL, 0644);
    if (out >= 0 && ioctl(out, FICLONE, in) == 0) rc = 0; else rc = 2;
    if (out >= 0) close(out);
    if (in >= 0) close(in);
    if (rc == 2 && out >= 0) unlink(b);
#else
    rc = 2;
#endif
  } else {
    rc = 2;
  }
  if (rc == 2) {
#ifdef _WIN32
    wchar_t wb[BSQ_PATH_MAX]; char why[256];
    if (bsq_win_wide(b, wb, BSQ_PATH_MAX, 1, why, sizeof why)) DeleteFileW(wb);
#else
    unlink(b);
#endif
    uint32_t cr = copy_bytes(err, a, b);
    rc = cr == 0 ? 1 : cr;
  }
  free(a);
  free(b);
  return rc;
}
