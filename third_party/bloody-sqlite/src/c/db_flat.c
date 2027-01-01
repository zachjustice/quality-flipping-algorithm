// The thin C layer over SQLite for bloody_sqlite. Every name starts with bsq_. Blood sees handles as u64 (0 = none),
// texts and bytes as (pointer, length). Each caller owns its connection and all statements through
// completion, including cleanup. Lifetime operations (close, finalize) require exclusive access.
// Distinct connections may run concurrently.
// Codes: 0 is success; SQLite's own codes otherwise (100 = a row, 101 = done); bit 31 tags wrapper failures.
#include <stdint.h>
#include <stdatomic.h>
#include <pthread.h>
#include <errno.h>
#include <time.h>
#include <sys/stat.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <limits.h>
#include "../../vendor/sqlite/sqlite3.h"
#include "db_flat.h"
#include "db_request.h"
#ifdef _WIN32
#include "win.h"
#else
#include <unistd.h>
#endif

// SQLite returns nonnegative signed ints. Keep its extended result intact.
// db_flat.h tags wrapper failures with bit 31.
#define BSQ_BAD_SHAPE BSQ_WRAPPER(1002)   // values that do not fit the statement: wrong count, or offsets out of order
#define BSQ_NO_STATEMENT BSQ_WRAPPER(1003) // the text holds no statement (only spaces or a comment)

// Blood supplies a fresh byte slice per operation. Use memcpy because it may be unaligned.
// The snapshot is valid after cleanup and independent of the thread and connection.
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
enum { BSQ_CREATE = 0, BSQ_LIVE_RO = 1, BSQ_PART = 2, BSQ_EXISTING_RW = 3, BSQ_IMMUTABLE = 4,
       BSQ_RESUME_PART = 5 };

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
  if (journal) {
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
  Scalar found = {0};
  if (journal) {
    rc = verify(db, err, "PRAGMA journal_mode", journal);
    if (rc) return rc;
  } else {
    // Another process may convert the file at any time, also during this setup,
    // so there is no earlier mode to compare with.
    status = sqlite3_exec(db, "PRAGMA journal_mode", read_scalar, &found, NULL);
    if (status != SQLITE_OK) return fail_db(err, db, status);
    if (found.rows != 1 || !found.value[0] || !strcmp(found.value, "off"))
      return fail_code(err, BSQ_SESSION, "invalid journal mode");
    journal = found.value;
  }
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

// A signaller receives only the ID. A request can outlive a database
// call, but its interrupt target is valid only while the owner is inside.
#define BSQ_DEADLINE BSQ_WRAPPER(1010)
typedef struct Request {
  struct Request *next;
  uint64_t id;
  int64_t deadline;
  _Atomic int64_t stop_at; // INT64_MAX while live, then cancellation time or deadline
  enum { REQUEST_IDLE, REQUEST_PINNED, REQUEST_IN_SQLITE } phase;
  sqlite3 *target; // only while IN_SQLITE, protected through sqlite3_interrupt
} Request;

static pthread_mutex_t requests_lock = PTHREAD_MUTEX_INITIALIZER;
static Request *requests;
static uint64_t last_id;

static Request **find_request(uint64_t id) {
  Request **p = &requests;
  while (*p && (*p)->id != id) p = &(*p)->next;
  return p;
}

uint64_t bsq_request(uint32_t timeout_ms) {
  int64_t start = now_ms();
  if (start < 0) return 0;
  Request *r = calloc(1, sizeof *r);
  if (!r) return 0;
  r->deadline = start + timeout_ms;
  atomic_init(&r->stop_at, INT64_MAX);
  pthread_mutex_lock(&requests_lock);
  uint64_t id = last_id == UINT64_MAX ? 0 : ++last_id;
  if (id) {
    r->id = id;
    r->next = requests;
    requests = r;
  }
  pthread_mutex_unlock(&requests_lock);
  if (!id) free(r);
  return id;
}

// The signaller can be suspended between sampling the clock and publishing
// its signal. Once either side observes expiry, a stale sample cannot change
// that outcome for this or any subsequent call on the request.
static int64_t record_stop(Request *r, int64_t at) {
  int64_t pending = INT64_MAX;
  if (at > r->deadline) at = r->deadline;
  return atomic_compare_exchange_strong(&r->stop_at, &pending, at) ? at : pending;
}

// A delayed wakeup can cross both cutoffs. Preserve the earlier one, with
// the request winning a tie. A session limit applies only to this wait.
static uint32_t limit_reached(Request *r, int64_t busy_until) {
  int64_t now = now_ms();
  if (!r) return now < 0 || now >= busy_until ? SQLITE_BUSY : 0;
  // A published cancellation already happened, even if its timestamp is
  // newer than our clock sample. Never grant another retry in that case.
  int64_t stop = now < 0 || now >= r->deadline
                   ? record_stop(r, r->deadline) : atomic_load(&r->stop_at);
  if (stop == INT64_MAX) return now >= busy_until ? SQLITE_BUSY : 0;
  if (busy_until < stop) return SQLITE_BUSY;
  return stop == r->deadline ? BSQ_DEADLINE : SQLITE_INTERRUPT;
}

static uint32_t stopped(Request *r) {
  return limit_reached(r, INT64_MAX);
}

// The tokenizer, B-tree counts and WAL backfill poll sqlite3_interrupt
// without necessarily running the progress handler. Reassert the interrupt
// while stopped, since SQLite can clear it on parser or VM entry.
// One timer serves all active calls and sleeps when there is no target.
static pthread_cond_t timer_wake = PTHREAD_COND_INITIALIZER;
static pthread_t timer;
static int timer_running;
static unsigned connections, targets;

static void *interrupt_timer(void *unused) {
  (void)unused;
  pthread_mutex_lock(&requests_lock);
  while (timer_running && pthread_equal(timer, pthread_self())) {
    if (!targets) {
      pthread_cond_wait(&timer_wake, &requests_lock);
      continue;
    }
    int64_t now = now_ms();
    for (Request *r = requests; r; r = r->next) {
      if (r->phase != REQUEST_IN_SQLITE) continue;
      if (now < 0 || now >= r->deadline) record_stop(r, r->deadline);
      if (atomic_load(&r->stop_at) != INT64_MAX) sqlite3_interrupt(r->target);
    }
    pthread_mutex_unlock(&requests_lock);
    sqlite3_sleep(1);
    pthread_mutex_lock(&requests_lock);
  }
  pthread_mutex_unlock(&requests_lock);
  return NULL;
}

static int arm_interrupt(Request *r, sqlite3 *db) {
  pthread_mutex_lock(&requests_lock);
  if (!timer_running) {
    if (pthread_create(&timer, NULL, interrupt_timer, NULL)) {
      pthread_mutex_unlock(&requests_lock);
      return 0;
    }
    timer_running = 1;
  }
  r->phase = REQUEST_IN_SQLITE;
  r->target = db;
  if (!targets++) pthread_cond_signal(&timer_wake);
  pthread_mutex_unlock(&requests_lock);
  return 1;
}

static void disarm_interrupt(Request *r) {
  pthread_mutex_lock(&requests_lock);
  r->target = NULL;
  r->phase = REQUEST_PINNED;
  --targets;
  pthread_mutex_unlock(&requests_lock);
}

// Join outside the registry lock. A concurrent reopen may have its own
// timer by the time the old one wakes up.
static void connection_closed(void) {
  pthread_mutex_lock(&requests_lock);
  int join = !--connections && timer_running;
  pthread_t prior = timer;
  if (join) {
    timer_running = 0;
    pthread_cond_broadcast(&timer_wake);
  }
  pthread_mutex_unlock(&requests_lock);
  if (join) pthread_join(prior, NULL);
}

static uint32_t retry_wait(Request *r, int64_t busy_until) {
  uint32_t limit = limit_reached(r, busy_until);
  if (limit) return limit;
  // This also runs before engine initialization. sqlite3_sleep enters SQLite.
  nanosleep(&(struct timespec){.tv_nsec = 1000000}, NULL);
  return limit_reached(r, busy_until);
}

uint32_t bsq_cancel(uint64_t id) {
  int64_t now = now_ms();
  pthread_mutex_lock(&requests_lock);
  Request *r = *find_request(id);
  int found = r != NULL;
  if (r) record_stop(r, now);
  pthread_mutex_unlock(&requests_lock);
  return found;
}

// For shutdown. Requests started later are not affected.
void bsq_cancel_all(void) {
  int64_t now = now_ms();
  pthread_mutex_lock(&requests_lock);
  for (Request *r = requests; r; r = r->next) record_stop(r, now);
  pthread_mutex_unlock(&requests_lock);
}

uint32_t bsq_release(uint64_t id) {
  pthread_mutex_lock(&requests_lock);
  Request **slot = find_request(id);
  Request *r = *slot;
  int release = r && r->phase == REQUEST_IDLE;
  if (release) *slot = r->next;
  pthread_mutex_unlock(&requests_lock);
  if (release) free(r);
  return release;
}

static uint32_t stop_error(ErrorOut err, uint32_t reason) {
  return fail_code(err, reason, reason == BSQ_DEADLINE ? "request deadline" : "request cancelled");
}

static void unpin(Request *r) {
  pthread_mutex_lock(&requests_lock);
  r->phase = REQUEST_IDLE;
  pthread_mutex_unlock(&requests_lock);
}

static uint32_t pin(uint64_t id, ErrorOut err, Request **out) {
  pthread_mutex_lock(&requests_lock);
  Request *r = *find_request(id);
  if (r && r->phase == REQUEST_IDLE) r->phase = REQUEST_PINNED;
  else r = NULL;
  pthread_mutex_unlock(&requests_lock);
  if (!r) return fail_code(err, BSQ_BAD_ARG, "invalid or active request");
  *out = r;
  return 0;
}

static uint32_t pin_live(uint64_t id, ErrorOut err, Request **out) {
  uint32_t failure = pin(id, err, out);
  if (failure) return failure;
  uint32_t reason = stopped(*out);
  if (reason) {
    unpin(*out);
    return stop_error(err, reason);
  }
  return 0;
}

typedef struct {
  Request *request;
  sqlite3 *db;
  sqlite3_stmt *stepping;
  int was_interrupted;
  int busy_ms;
  BsqSettings settings;
  int64_t busy_until;
  uint32_t wait_result;
  int armed; // bsq_fetch keeps the timer on this scope between steps
} Scope;

static void leave_sql(Scope *s) {
  if (s->armed) return;
  disarm_interrupt(s->request);
  bsq_restore_interrupt(s->db, s->was_interrupted);
}

// While armed the timer publishes the deadline too, within a millisecond. That
// saves reading the clock for every row.
static int armed_stop(Scope *s) {
  return atomic_load(&s->request->stop_at) != INT64_MAX;
}

static void disarm(Scope *s) {
  if (!s->armed) return;
  s->armed = 0;
  leave_sql(s);
}

// Check on both sides of timer startup. An expired request needs no
// timer, and a short statement can commit before a new timer first runs.
static uint32_t enter_sql(Scope *s) {
  s->wait_result = 0;
  if (s->armed) return armed_stop(s) ? SQLITE_INTERRUPT : SQLITE_OK;
  if (stopped(s->request)) return SQLITE_INTERRUPT;
  if (!arm_interrupt(s->request, s->db)) return BSQ_SESSION;
  if (!stopped(s->request)) return SQLITE_OK;
  leave_sql(s);
  return SQLITE_INTERRUPT;
}

static int progress(void *arg) {
  Scope *s = arg;
  // SQLite can still call progress after a commit or a lock failure.
  if (!stopped(s->request) || s->wait_result == SQLITE_BUSY) return 0;
  return !s->stepping || !bsq_step_has_result(s->stepping);
}

// Two simultaneous first opens race in SQLite's mutex initialization and
// the Unix VFS's randomnessPid. Publish both before allowing file opens.
// A waiting request must be able to leave independently of the initializer.
static uint32_t initialize_engine(Request *r, ErrorOut err, int64_t busy_until) {
  enum { COLD, STARTING, READY };
  static _Atomic int state = COLD;
  while (atomic_load(&state) != READY) {
    int expected = COLD;
    if (atomic_compare_exchange_strong(&state, &expected, STARTING)) {
      int rc = sqlite3_initialize();
      if (rc != SQLITE_OK) {
        atomic_store(&state, COLD);
        return fail_db(err, NULL, rc);
      }
      unsigned char byte;
      sqlite3_randomness(1, &byte);
      atomic_store(&state, READY);
      break;
    }
    if (expected == READY) break;
    uint32_t limit = retry_wait(r, busy_until);
    if (limit == SQLITE_BUSY) return fail_code(err, limit, "engine startup busy");
    if (limit) return stop_error(err, limit);
  }
  uint32_t reason = r ? stopped(r) : 0;
  return reason ? stop_error(err, reason) : 0;
}

// Serialize cold WAL index initialization (F2). Share one retry budget between
// admission and SQLite contention. Never sleep holding the startup mutex.
static uint32_t setup_session(sqlite3 *db, ErrorOut err, OpenOptions o, Request *r, int64_t busy_until) {
  sqlite3_mutex *startup = sqlite3_mutex_alloc(SQLITE_MUTEX_STATIC_APP1);
  // Even a zero busy budget allows the first attempt. On retries the wake
  // check in retry_wait compares both cutoffs. A request-only check there
  // could replace an earlier lock timeout with a later request deadline.
  uint32_t reason = r ? stopped(r) : 0;
  if (reason) return stop_error(err, reason);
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
    uint32_t limit = retry_wait(r, busy_until);
    if (limit == SQLITE_BUSY) return rc;
    if (limit) return stop_error(err, limit);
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

static uint64_t open_options(Request *r, const uint8_t *path, size_t pn, uint32_t mode, uint32_t wal,
                          uint32_t sync, uint32_t fk, uint32_t busy_ms, uint8_t *error, size_t cap) {
  ErrorOut err = {error, cap};
  // Resume uses all the same part protections, but SQLite must enforce existence at open.
  int create = mode == BSQ_CREATE || mode == BSQ_PART;
  if (mode == BSQ_RESUME_PART) mode = BSQ_PART;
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
  int64_t start = now_ms();
  if (start < 0) { fail_code(err, BSQ_SESSION, "startup clock unavailable"); return 0; }
  int64_t busy_until = start + busy_ms;
  if (initialize_engine(r, err, busy_until)) return 0;
  char *p = open_db_path(path, pn, mode == BSQ_IMMUTABLE);
  if (!p) { fail_code(err, BSQ_NO_MEMORY, "out of memory"); return 0; }
  int flags = read_only(mode) ? SQLITE_OPEN_READONLY : SQLITE_OPEN_READWRITE;
  if (create) flags |= SQLITE_OPEN_CREATE;
  if (mode == BSQ_IMMUTABLE) flags |= SQLITE_OPEN_URI;
  if (mode == BSQ_PART) flags |= SQLITE_OPEN_NOFOLLOW;
  sqlite3 *db = NULL;
  int rc = sqlite3_open_v2(p, &db, flags | SQLITE_OPEN_FULLMUTEX | SQLITE_OPEN_EXRESCODE, NULL);
  free(p);
  if (rc != SQLITE_OK) { fail_db(err, db, rc); sqlite3_close(db); return 0; }
  OpenOptions options = {mode, wal, sync, fk, busy_ms};
  // Count private handles too. A concurrent last close must not retire
  // the timer while this open is still running its setup script.
  pthread_mutex_lock(&requests_lock);
  ++connections;
  pthread_mutex_unlock(&requests_lock);
  // A retried BUSY must never escape through a successful open's snapshot.
  uint8_t scratch[BSQ_ERROR_SIZE] = {0};
  ErrorOut pending = {scratch, sizeof scratch};
  uint32_t failure = verify_access(db, pending, mode);
  if (!failure && !r) failure = setup_session(db, pending, options, NULL, busy_until);
  if (!failure && r) {
    Scope scope = {.request = r, .db = db};
    failure = enter_sql(&scope);
    if (!failure) {
      // Each short setup statement can clear an earlier interrupt.
      sqlite3_progress_handler(db, 1, progress, &scope);
      failure = setup_session(db, pending, options, r, busy_until);
      sqlite3_progress_handler(db, 0, NULL, NULL);
      leave_sql(&scope);
    } else if (failure == BSQ_SESSION) {
      fail_code(pending, failure, "cannot start request timer");
    }
    uint32_t reason = stopped(r);
    if (reason && (!failure || failure == SQLITE_INTERRUPT))
      failure = stop_error(pending, reason);
  }
  // Reading page one during setup can reveal an unsupported write format.
  if (!failure) failure = verify_access(db, pending, mode);
  if (failure) {
    fail_code(err, failure, (const char *)scratch + sizeof(uint32_t));
    sqlite3_close_v2(db);
    connection_closed();
    return 0;
  }
  return (uint64_t)(uintptr_t)db;
}

uint64_t bsq_open_options(const uint8_t *path, size_t pn, uint32_t mode, uint32_t wal,
                          uint32_t sync, uint32_t fk, uint32_t busy_ms, uint8_t *error, size_t cap) {
  return open_options(NULL, path, pn, mode, wal, sync, fk, busy_ms, error, cap);
}

uint64_t bsq_open_request(uint64_t id, const uint8_t *path, size_t pn, uint32_t mode, uint32_t wal,
                          uint32_t sync, uint32_t fk, uint32_t busy_ms, uint8_t *error, size_t cap) {
  Request *r;
  if (pin_live(id, (ErrorOut){error, cap}, &r)) return 0;
  uint64_t h = open_options(r, path, pn, mode, wal, sync, fk, busy_ms, error, cap);
  unpin(r);
  return h;
}

uint64_t bsq_open(const uint8_t *path, size_t pn, uint32_t mode, uint8_t *error, size_t cap) {
  int part = mode == BSQ_PART || mode == BSQ_RESUME_PART;
  return bsq_open_options(path, pn, mode, mode == BSQ_CREATE, part ? 0 : 2,
                          !part, 5000, error, cap);
}

// The source and destination are private to open_part_copy. A single step
// holds a read transaction over the entire snapshot, including WAL pages.
uint32_t bsq_snapshot(uint64_t src, uint64_t dst, uint8_t *error, size_t cap) {
  ErrorOut err = {error, cap};
  sqlite3 *from = (sqlite3 *)(uintptr_t)src;
  sqlite3 *to = (sqlite3 *)(uintptr_t)dst;
  sqlite3_backup *backup = sqlite3_backup_init(to, "main", from, "main");
  if (!backup) return fail_db(err, to, sqlite3_errcode(to));
  int step = sqlite3_backup_step(backup, -1);
  int rc = sqlite3_backup_finish(backup);
  if (step != SQLITE_DONE) return fail_db(err, to, step);
  if (rc != SQLITE_OK) return fail_db(err, to, rc);
  // Page one may carry the source's WAL mode. Restore part semantics.
  return verify(to, err, "PRAGMA journal_mode=OFF", "off");
}

// An explicit transaction or savepoint. SQLite can end one by itself after
// some errors, so ask instead of tracking BEGIN and COMMIT. A paused
// autocommit statement can hold locks while this is zero.
uint32_t bsq_in_transaction(uint64_t h) {
  return !sqlite3_get_autocommit((sqlite3 *)(uintptr_t)h);
}

// The tokenizer needs a terminator beyond the caller's bounded slice.
// Reject NUL before compiling even a prefix of a script.
static uint32_t copy_sql(ErrorOut err, const uint8_t *sql, size_t n, char **out) {
  if (n > INT_MAX || (n && (!sql || memchr(sql, 0, n))))
    return fail_code(err, BSQ_BAD_ARG, "invalid SQL text");
  *out = cstring(sql, n);
  return *out ? 0 : fail_code(err, BSQ_NO_MEMORY, "out of memory");
}

static sqlite3_stmt *prepare_one(ErrorOut err, sqlite3 *db, const uint8_t *sql, size_t n) {
  char *text;
  if (copy_sql(err, sql, n, &text)) return NULL;
  sqlite3_stmt *st = NULL;
  const char *tail;
  if (!bsq_pragma_has_tail(text)) {
    int rc = sqlite3_prepare_v3(db, text, -1, SQLITE_PREPARE_PERSISTENT, &st, &tail);
    if (rc != SQLITE_OK) fail_db(err, db, rc);
    else if (!st) fail_code(err, BSQ_NO_STATEMENT, "the text holds no statement");
    else if (bsq_first_token(tail)) {
      sqlite3_finalize(st);
      st = NULL;
      fail_code(err, BSQ_BAD_ARG, "expected one statement");
    }
  } else {
    fail_code(err, BSQ_BAD_ARG, "expected one statement");
  }
  free(text);
  return st;
}

// SQLite represents an omitted argument as NULL and automatically resets
// completed VMs. Require explicit bindings and reset at the bridge boundary.
// UNDONE is a write that a rollback ended while it was paused on a row.
typedef enum { ST_READY, ST_ROW, ST_FINISHED, ST_UNDONE } StatementPhase;
typedef struct Statement {
  struct Connection *owner;
  struct Statement *next, **link; // siblings on the same connection
  sqlite3_stmt *vm;               // NULL once close has retired it
  int rc, dml;                    // rc is a last error the VM no longer holds
  StatementPhase phase;
  uint32_t slots, missing;
  uint8_t named;                  // has a :name, @name or $name parameter
  uint8_t undelivered;            // bsq_fetch stopped on this row before copying it
  uint8_t accepted;               // that row reports a setting its request has already changed
  uint8_t bound[];
} Statement;

// Only statements handed to a caller. SQLite's own list also holds internal
// ones such as FTS5 cursors.
typedef struct Connection {
  Statement *statements;
  int rolled_back; // since the last end_undone_writes
} Connection;

static Statement *statement(uint64_t handle) { return (Statement *)(uintptr_t)handle; }

static Connection *connection(sqlite3 *db) {
  return sqlite3_get_clientdata(db, "bloody_sqlite.connection");
}

static void unlink_statement(Statement *s) {
  *s->link = s->next;
  if (s->next) s->next->link = s->link;
}

// Runs inside SQLite, where statements cannot be reset yet.
static void on_rollback(void *arg) { ((Connection *)arg)->rolled_back = 1; }

// After a rollback SQLite still lets a paused write return its rows and report
// DONE, and defers later commits until it ends. End it before anything else
// starts, so that no later transaction can be mistaken for its own. This
// replaces the connection's error, so copy diagnostics first.
static void end_undone_writes(Connection *c) {
  if (!c || !c->rolled_back) return;
  for (Statement *s = c->statements; s; s = s->next) {
    if (!sqlite3_stmt_busy(s->vm) || sqlite3_stmt_readonly(s->vm)) continue;
    int rc = bsq_discard_write(s->vm);
    if (s->phase == ST_ROW) {
      s->phase = ST_UNDONE;
      rc = SQLITE_ABORT_ROLLBACK;
    }
    s->rc = rc;
  }
  c->rolled_back = 0;
}

// One write at a time. In autocommit SQLite would not commit a second one
// until the first ends. In a transaction each may hold a statement savepoint,
// and SQLite only supports closing those last in, first out. Either way a write
// that reported DONE could vanish later. Call after end_undone_writes, before
// the first step.
static uint32_t check_active_write(sqlite3_stmt *st, ErrorOut err) {
  if (!bsq_active_writes(sqlite3_db_handle(st)) || !bsq_may_write(st)) return 0;
  return fail_code(err, BSQ_BAD_ARG, "finish or reset the unfinished write first");
}

static uint32_t retired(ErrorOut err) {
  return fail_code(err, BSQ_BAD_ARG, "the statement's connection was closed");
}

static uint64_t own_statement(sqlite3_stmt *vm, ErrorOut err) {
  sqlite3 *db = sqlite3_db_handle(vm);
  Connection *c = connection(db);
  if (!c) {
    c = calloc(1, sizeof *c);
    // SQLite frees c itself if it cannot register it.
    if (c && sqlite3_set_clientdata(db, "bloody_sqlite.connection", c, free)) c = NULL;
    if (c) sqlite3_rollback_hook(db, on_rollback, c);
  }
  uint32_t slots = sqlite3_bind_parameter_count(vm);
  Statement *s = c ? calloc(1, sizeof *s + slots) : NULL;
  if (!s) {
    sqlite3_finalize(vm);
    fail_code(err, BSQ_NO_MEMORY, "cannot allocate statement");
    return 0;
  }
  s->owner = c;
  s->link = &c->statements;
  s->next = c->statements;
  if (s->next) s->next->link = &s->next;
  c->statements = s;
  s->vm = vm;
  s->dml = bsq_is_dml(vm);
  s->slots = s->missing = slots;
  for (uint32_t i = 1; i <= slots; ++i) {
    const char *name = sqlite3_bind_parameter_name(vm, (int)i);
    if (name && *name != '?') s->named = 1;
  }
  return (uint64_t)(uintptr_t)s;
}

uint64_t bsq_prepare(uint64_t h, const uint8_t *sql, size_t n, uint8_t *error, size_t cap) {
  ErrorOut err = {error, cap};
  sqlite3 *db = (sqlite3 *)(uintptr_t)h;
  LOCK_DB(db);
  sqlite3_stmt *st = prepare_one(err, db, sql, n);
  return st ? own_statement(st, err) : 0;
}

// Rows changed by the last INSERT, UPDATE or DELETE on this connection; a SELECT leaves the count alone.
uint64_t bsq_changes(uint64_t h) { return (uint64_t)sqlite3_changes64((sqlite3 *)(uintptr_t)h); }

// The rowid of the last row inserted on this connection.
int64_t bsq_last_rowid(uint64_t h) { return (int64_t)sqlite3_last_insert_rowid((sqlite3 *)(uintptr_t)h); }

// Any statement not yet finalized, or with active set, only those stopped
// before DONE. Those can hold a read snapshot, the writer lock or an
// uncommitted write. A cached statement that was reset is not active.
uint32_t bsq_has_statements(uint64_t h, uint32_t active) {
  Connection *c = connection((sqlite3 *)(uintptr_t)h);
  end_undone_writes(c);
  for (Statement *s = c ? c->statements : NULL; s; s = s->next)
    if (!active || sqlite3_stmt_busy(s->vm)) return 1;
  return 0;
}

// Releases the statement. Its last error, if any, is returned, even when
// close has already retired it.
uint32_t bsq_finalize(uint64_t handle, uint8_t *error, size_t cap) {
  ErrorOut err = {error, cap};
  Statement *s = statement(handle);
  if (!s->vm) {
    int rc = s->rc;
    free(s);
    return rc == SQLITE_OK ? 0 : fail_db(err, NULL, rc);
  }
  sqlite3 *db = sqlite3_db_handle(s->vm);
  LOCK_DB(db);
  end_undone_writes(s->owner);
  unlink_statement(s);
  int prior = s->rc, rc = sqlite3_finalize(s->vm);
  free(s);
  if (prior) return fail_db(err, NULL, prior);
  return rc == SQLITE_OK ? 0 : fail_db(err, db, rc);
}

// The highest slot number, which counts gaps before numbered parameters.
uint32_t bsq_parameter_count(uint64_t handle) { return statement(handle)->slots; }

static uint32_t clear_bindings(Statement *s, ErrorOut err) {
  s->missing = s->slots;
  memset(s->bound, 0, s->slots);
  int rc = sqlite3_clear_bindings(s->vm);
  return rc ? fail_db(err, sqlite3_db_handle(s->vm), rc) : 0;
}

uint32_t bsq_clear_bindings(uint64_t handle, uint8_t *error, size_t cap) {
  ErrorOut err = {error, cap};
  Statement *s = statement(handle);
  if (!s->vm) return retired(err);
  LOCK_DB(sqlite3_db_handle(s->vm));
  if (s->phase != ST_READY) return fail_code(err, BSQ_BAD_ARG, "reset before clearing bindings");
  return clear_bindings(s, err);
}

// Bindings go even when this reports the previous step's error.
uint32_t bsq_reset(uint64_t handle, uint8_t *error, size_t cap) {
  ErrorOut err = {error, cap};
  Statement *s = statement(handle);
  if (!s->vm) return retired(err);
  sqlite3 *db = sqlite3_db_handle(s->vm);
  LOCK_DB(db);
  end_undone_writes(s->owner);
  int prior = s->rc, rc = sqlite3_reset(s->vm);
  if (prior) rc = prior;
  if (rc) fail_db(err, prior ? NULL : db, rc);
  s->rc = 0;
  s->phase = ST_READY;
  s->undelivered = 0;
  uint32_t cleared = clear_bindings(s, rc ? (ErrorOut){0} : err);
  return rc ? (uint32_t)rc : cleared;
}

static uint32_t check_step(Statement *s, ErrorOut err) {
  end_undone_writes(s->owner);
  if (s->phase == ST_UNDONE) {
    s->phase = ST_FINISHED;
    return fail_db(err, NULL, s->rc);
  }
  if (s->phase == ST_FINISHED) return fail_code(err, BSQ_BAD_ARG, "reset before stepping again");
  if (s->missing) return fail_code(err, BSQ_BAD_SHAPE, "missing statement argument");
  return s->phase == ST_READY ? check_active_write(s->vm, err) : 0;
}

// Call before the finished statement is reset or finalized.
static void note_rollback(Connection *c, sqlite3_stmt *st) {
  if (c && bsq_active_writes(sqlite3_db_handle(st)) && bsq_is_rollback(st)) c->rolled_back = 1;
}

// Call once diagnostics are copied.
static uint32_t step_result(Statement *s, uint32_t rc) {
  s->undelivered = 0;
  s->phase = rc == SQLITE_ROW ? ST_ROW : ST_FINISHED;
  if (rc == SQLITE_DONE) note_rollback(s->owner, s->vm);
  end_undone_writes(s->owner);
  return rc;
}

// 100 when there is a row, 101 when the statement is done, otherwise an error code.
uint32_t bsq_step(uint64_t handle, uint8_t *error, size_t cap) {
  ErrorOut err = {error, cap};
  Statement *s = statement(handle);
  if (!s->vm) return retired(err);
  sqlite3 *db = sqlite3_db_handle(s->vm);
  LOCK_DB(db);
  uint32_t failure = check_step(s, err);
  if (failure) return failure;
  int rc = sqlite3_step(s->vm);
  if (rc != SQLITE_ROW && rc != SQLITE_DONE) fail_db(err, db, rc);
  return step_result(s, rc);
}

static int wait_busy(void *arg, int count) {
  Scope *s = arg;
  if (!count) s->busy_until = now_ms() + s->busy_ms;
  s->wait_result = retry_wait(s->request, s->busy_until);
  // Returning zero alone lets a blocked TRUNCATE fall back to PASSIVE.
  if (s->stepping && s->wait_result && stopped(s->request)) sqlite3_interrupt(s->db);
  return !s->wait_result;
}

static void attach(Scope *s, Request *r, sqlite3 *db) {
  *s = (Scope){.request = r, .db = db, .was_interrupted = sqlite3_is_interrupted(db)};
  sqlite3_progress_handler(db, 512, progress, s);
  s->busy_ms = bsq_busy_scope(db, wait_busy, s);
  bsq_watch_settings(db, &s->settings);
}

// A later signal cannot reclassify an earlier BUSY or LOCKED failure.
static uint32_t interruption(Scope *s, uint32_t rc) {
  if (rc == SQLITE_INTERRUPT) return stopped(s->request);
  if (((rc & 255) == SQLITE_BUSY || (rc & 255) == SQLITE_LOCKED) &&
      s->wait_result != SQLITE_BUSY) return s->wait_result;
  return 0;
}

static int cancel_step(sqlite3_stmt *st) {
  // Only re-enter a write paused on a row. Stepping a halted VM would
  // automatically reset it and could repeat a completed write.
  if (sqlite3_stmt_busy(st) && sqlite3_data_count(st) && !sqlite3_stmt_readonly(st))
    return bsq_interrupt_row(st);
  return SQLITE_INTERRUPT;
}

// Reset or finalize would commit a write paused on a RETURNING row. Abort it
// first when the caller never saw it complete.
static void abort_paused_write(Statement *s) {
  end_undone_writes(s->owner);
  if (s->phase == ST_ROW && s->dml) {
    LOCK_DB(sqlite3_db_handle(s->vm));
    step_result(s, cancel_step(s->vm));
  }
}

// Consumes the connection, even on failure. sqlite3_close_v2 alone reports
// success and leaves its locks to the last live statement, which could still
// commit. Retire those here so nothing outlives the connection, and report
// BUSY. The caller must still finalize each handle to free it.
uint32_t bsq_close(uint64_t h, uint8_t *error, size_t cap) {
  ErrorOut err = {error, cap};
  sqlite3 *db = (sqlite3 *)(uintptr_t)h;
  if (!db) return 0;
  Connection *c = connection(db);
  int live = c && c->statements;
  while (c && c->statements) {
    Statement *s = c->statements;
    abort_paused_write(s);
    unlink_statement(s);
    int rc = sqlite3_finalize(s->vm);
    if (!s->rc) s->rc = rc;
    s->vm = NULL;
  }
  // SQLite frees c before its own final rollback.
  sqlite3_rollback_hook(db, NULL, NULL);
  int rc = sqlite3_close(db);
  if (rc == SQLITE_BUSY) {
    // A statement or backup made outside this bridge still holds the handle.
    live = 1;
    rc = sqlite3_close_v2(db);
  }
  if (rc != SQLITE_OK) return fail_db(err, NULL, rc);
  connection_closed();
  return live ? fail_code(err, SQLITE_BUSY, "closed with unfinished statements") : 0;
}

static uint32_t step_request(Scope *s, sqlite3_stmt *st) {
  // Only a final halt remains after an acknowledged PRAGMA row. The timer
  // must not turn this completed operation into a failed one.
  int halt = bsq_pragma_halt(st);
  if (halt) disarm(s);
  if (!halt) {
    uint32_t failure = enter_sql(s);
    if (failure) {
      // A paused write must not commit during cleanup even on timer failure.
      int rc = cancel_step(st);
      return failure == BSQ_SESSION ? failure : (uint32_t)rc;
    }
  }
  s->stepping = st;
  s->wait_result = 0;
  int rc = sqlite3_step(st);
  if (!halt) leave_sql(s);
  s->stepping = NULL;
  if (rc == SQLITE_ROW) {
    // wal_checkpoint encodes BUSY in a row, including a cancelled wait.
    if (s->wait_result) return s->wait_result == SQLITE_BUSY ? SQLITE_ROW : SQLITE_INTERRUPT;
    if ((s->armed ? armed_stop(s) : stopped(s->request)) && !bsq_step_has_result(st)) return cancel_step(st);
  }
  return rc;
}

static void detach(Scope *s, int success, sqlite3_stmt *prepared) {
  sqlite3_progress_handler(s->db, 0, NULL, NULL);
  bsq_end_settings(&s->settings, success, prepared);
  bsq_busy_scope(s->db, NULL, NULL);
  unpin(s->request);
}

// Capture diagnostics before restoring callbacks. Never turn a successful
// commit into a cancellation if the signal races with completion.
static uint32_t finish_request(Scope *s, ErrorOut err, uint32_t rc) {
  uint32_t result = rc;
  int success = rc == SQLITE_OK || rc == SQLITE_DONE || rc == SQLITE_ROW;
  if (rc == BSQ_SESSION) {
    result = fail_code(err, rc, "cannot start request timer");
  } else if (rc == BSQ_BAD_ARG) {
    // run_script has already described its refusal.
  } else if (rc == SQLITE_INTERRUPT && s->wait_result == SQLITE_BUSY) {
    // The session limit won, then interruption aborted passive backfill.
    // SQLite produced no checkpoint row. Report the earlier contention.
    result = fail_code(err, SQLITE_BUSY, sqlite3_errstr(SQLITE_BUSY));
  } else if (!success) {
    uint32_t reason = interruption(s, rc);
    if (reason) result = stop_error(err, reason);
    else result = fail_db(err, s->db, rc);
  }
  detach(s, success, NULL);
  return result;
}

uint32_t bsq_step_request(uint64_t id, uint64_t handle, uint8_t *error, size_t cap) {
  ErrorOut err = {error, cap};
  Request *r;
  uint32_t failure = pin(id, err, &r);
  if (failure) return failure;
  Statement *stmt = statement(handle);
  if (!stmt->vm) {
    unpin(r);
    return retired(err);
  }
  sqlite3 *db = sqlite3_db_handle(stmt->vm);
  LOCK_DB(db);
  failure = check_step(stmt, err);
  if (failure) {
    unpin(r);
    return failure;
  }
  Scope s;
  attach(&s, r, db);
  return step_result(stmt, finish_request(&s, err, step_request(&s, stmt->vm)));
}

// Runs a write that has not started or is paused on a row through DONE.
// result gets its change count and the connection's last insert rowid, read
// before cleanup and only stored on success. consume finalizes the statement,
// otherwise reset leaves it ready to bind again. Both happen on every path. On
// failure they never commit a paused write. id 0 runs without a request.
uint32_t bsq_run_write(uint64_t id, uint64_t handle, uint32_t consume, int64_t *result, size_t count,
                       uint8_t *error, size_t cap) {
  ErrorOut err = {error, cap};
  Statement *s = statement(handle);
  int64_t done[2] = {0, 0};
  uint32_t rc;
  if (!s->vm) {
    rc = retired(err);
  } else if (!s->dml) {
    rc = fail_code(err, BSQ_BAD_ARG, "expected INSERT, UPDATE or DELETE");
  } else if (!result || count != 2) {
    rc = fail_code(err, BSQ_BAD_ARG, "expected room for two numbers");
  } else {
    do {
      rc = id ? bsq_step_request(id, handle, error, cap) : bsq_step(handle, error, cap);
    } while (rc == SQLITE_ROW);
    if (rc == SQLITE_DONE) {
      sqlite3 *db = sqlite3_db_handle(s->vm);
      done[0] = sqlite3_changes64(db);
      done[1] = sqlite3_last_insert_rowid(db);
      rc = 0;
    }
  }
  // A rejected result buffer or request never resumed the statement.
  if (rc && s->vm) abort_paused_write(s);
  // Keep the first error.
  uint8_t *out = rc ? NULL : error;
  uint32_t cleanup = consume ? bsq_finalize(handle, out, cap) : bsq_reset(handle, out, cap);
  if (!rc) rc = cleanup;
  if (!rc) memcpy(result, done, sizeof done);
  return rc;
}

uint64_t bsq_prepare_request(uint64_t id, uint64_t h, const uint8_t *sql, size_t n,
                             uint8_t *error, size_t cap) {
  ErrorOut err = {error, cap};
  Request *r;
  if (pin_live(id, err, &r)) return 0;
  sqlite3 *db = (sqlite3 *)(uintptr_t)h;
  LOCK_DB(db);
  Scope s;
  attach(&s, r, db);
  uint32_t failure = enter_sql(&s);
  if (failure) {
    finish_request(&s, err, failure);
    return 0;
  }
  uint64_t st = bsq_prepare(h, sql, n, error, cap);
  leave_sql(&s);
  if (!st) {
    uint32_t reason = interruption(&s, bsq_error_code(error, cap));
    if (reason) stop_error(err, reason);
  } else {
    uint32_t reason = stopped(r);
    if (reason) {
      bsq_finalize(st, NULL, 0);
      st = 0;
      stop_error(err, reason);
    }
  }
  // Restore now so abandoning the statement needs no special cleanup.
  detach(&s, 0, st ? statement(st)->vm : NULL);
  return st;
}

// s is NULL without a request. SQLite's own error is left on the connection.
static uint32_t run_script(sqlite3 *db, Scope *s, const char *p, ErrorOut err) {
  uint32_t rc = SQLITE_OK;
  // Don't prepare an empty tail. An interrupt during tokenization after
  // the last commit must not turn that commit into a failed script.
  while (!rc && bsq_first_token(p)) {
    if (s) s->settings.kind = 0; // Never undo a completed prefix of the script.
    end_undone_writes(connection(db)); // The script itself can roll back.
    if (s) rc = enter_sql(s);
    if (rc) break;
    sqlite3_stmt *st = NULL;
    const char *tail;
    rc = sqlite3_prepare_v2(db, p, -1, &st, &tail);
    if (s) leave_sql(s);
    if (rc) break;
    p = tail;
    if (!st) continue;
    // SQLite would run it with NULLs.
    if (sqlite3_bind_parameter_count(st)) rc = fail_code(err, BSQ_BAD_ARG, "a script cannot have parameters");
    else rc = check_active_write(st, err);
    if (rc) {
      sqlite3_finalize(st);
      break;
    }
    if (s) s->busy_ms = bsq_busy_scope(db, wait_busy, s);
    do {
      rc = s ? step_request(s, st) : (uint32_t)sqlite3_step(st);
    } while (rc == SQLITE_ROW);
    if (rc == SQLITE_DONE) note_rollback(connection(db), st);
    int finish = sqlite3_finalize(st);
    if (rc == SQLITE_DONE) rc = finish;
  }
  return rc;
}

// Runs every statement of the text. No rows are returned.
uint32_t bsq_exec(uint64_t h, const uint8_t *sql, size_t n, uint8_t *error, size_t cap) {
  ErrorOut err = {error, cap};
  sqlite3 *db = (sqlite3 *)(uintptr_t)h;
  LOCK_DB(db);
  char *script;
  uint32_t rc = copy_sql(err, sql, n, &script);
  if (rc) return rc;
  rc = run_script(db, NULL, script, err);
  free(script);
  if (rc && rc != BSQ_BAD_ARG) fail_db(err, db, rc);
  end_undone_writes(connection(db));
  return rc;
}

// Check between statements too. Short statements can finish without a
// progress callback, and PRAGMA busy_timeout can replace the busy handler.
uint32_t bsq_exec_request(uint64_t id, uint64_t h, const uint8_t *sql, size_t n,
                          uint8_t *error, size_t cap) {
  ErrorOut err = {error, cap};
  Request *r;
  uint32_t failure = pin_live(id, err, &r);
  if (failure) return failure;
  sqlite3 *db = (sqlite3 *)(uintptr_t)h;
  LOCK_DB(db);
  char *script;
  failure = copy_sql(err, sql, n, &script);
  if (failure) {
    unpin(r);
    return failure;
  }
  Scope s;
  attach(&s, r, db);
  uint32_t rc = run_script(db, &s, script, err);
  free(script);
  rc = finish_request(&s, err, rc);
  end_undone_writes(connection(db));
  return rc;
}

// Invalidate the slot before rebinding it so a failed replacement cannot
// leave a stale argument eligible for execution.
static uint32_t begin_bind(Statement *s, uint32_t i, ErrorOut err) {
  if (s->phase != ST_READY) return fail_code(err, BSQ_BAD_ARG, "reset before binding");
  if (!i || i > s->slots) return fail_code(err, SQLITE_RANGE, sqlite3_errstr(SQLITE_RANGE));
  if (s->bound[i - 1]) {
    s->bound[i - 1] = 0;
    ++s->missing;
  }
  return 0;
}

static uint32_t end_bind(Statement *s, uint32_t i, ErrorOut err, int rc) {
  if (rc) return fail_db(err, sqlite3_db_handle(s->vm), rc);
  s->bound[i - 1] = 1;
  --s->missing;
  return 0;
}

uint32_t bsq_bind_null(uint64_t handle, uint32_t i, uint8_t *error, size_t cap) {
  Statement *s = statement(handle);
  ErrorOut err = {error, cap};
  if (!s->vm) return retired(err);
  LOCK_DB(sqlite3_db_handle(s->vm));
  uint32_t failure = begin_bind(s, i, err);
  if (failure) return failure;
  return end_bind(s, i, err, sqlite3_bind_null(s->vm, (int)i));
}

uint32_t bsq_bind_i64(uint64_t handle, uint32_t i, int64_t v, uint8_t *error, size_t cap) {
  Statement *s = statement(handle);
  ErrorOut err = {error, cap};
  if (!s->vm) return retired(err);
  LOCK_DB(sqlite3_db_handle(s->vm));
  uint32_t failure = begin_bind(s, i, err);
  if (failure) return failure;
  return end_bind(s, i, err, sqlite3_bind_int64(s->vm, (int)i, v));
}

uint32_t bsq_bind_f64(uint64_t handle, uint32_t i, double v, uint8_t *error, size_t cap) {
  Statement *s = statement(handle);
  ErrorOut err = {error, cap};
  if (!s->vm) return retired(err);
  LOCK_DB(sqlite3_db_handle(s->vm));
  uint32_t failure = begin_bind(s, i, err);
  if (failure) return failure;
  return end_bind(s, i, err, sqlite3_bind_double(s->vm, (int)i, v));
}

// Non-null pointers distinguish zero-length slices from SQL NULL.
static uint32_t bind_slice(Statement *s, uint32_t i, const uint8_t *p, size_t n, int text, ErrorOut err) {
  if (!s->vm) return retired(err);
  LOCK_DB(sqlite3_db_handle(s->vm));
  uint32_t failure = begin_bind(s, i, err);
  if (failure) return failure;
  if (n > INT_MAX || (n && !p)) return fail_code(err, BSQ_BAD_ARG, "invalid binding length");
  const char *data = p ? (const char *)p : "";
  int rc = text ? sqlite3_bind_text(s->vm, (int)i, data, (int)n, SQLITE_TRANSIENT)
                : sqlite3_bind_blob(s->vm, (int)i, data, (int)n, SQLITE_TRANSIENT);
  return end_bind(s, i, err, rc);
}

uint32_t bsq_bind_text(uint64_t h, uint32_t i, const uint8_t *p, size_t n, uint8_t *error, size_t cap) {
  return bind_slice(statement(h), i, p, n, 1, (ErrorOut){error, cap});
}

uint32_t bsq_bind_bytes(uint64_t h, uint32_t i, const uint8_t *p, size_t n, uint8_t *error, size_t cap) {
  return bind_slice(statement(h), i, p, n, 0, (ErrorOut){error, cap});
}

// For a caller that names the storage class by number.
uint32_t bsq_bind_unknown(uint64_t handle, uint32_t i, uint8_t *error, size_t cap) {
  Statement *s = statement(handle);
  ErrorOut err = {error, cap};
  if (!s->vm) return retired(err);
  LOCK_DB(sqlite3_db_handle(s->vm));
  uint32_t failure = begin_bind(s, i, err);
  return failure ? failure : fail_code(err, BSQ_BAD_ARG, "unknown storage class");
}

// Column count is available before stepping. Every getter needs a current
// row, even if a cancelled step left SQLite paused on a previous row.
uint32_t bsq_column_count(uint64_t handle) {
  Statement *s = statement(handle);
  return s->vm ? sqlite3_column_count(s->vm) : 0;
}

// Available before stepping, like the count. Returns the whole length.
uint32_t bsq_column_name(uint64_t handle, uint32_t c, uint8_t *out, size_t cap, uint8_t *error, size_t len) {
  Statement *s = statement(handle);
  ErrorOut err = {error, len};
  if (!s->vm) return retired(err), 0;
  LOCK_DB(sqlite3_db_handle(s->vm));
  if (c >= (uint32_t)sqlite3_column_count(s->vm)) {
    fail_code(err, SQLITE_RANGE, sqlite3_errstr(SQLITE_RANGE));
    return 0;
  }
  const char *name = sqlite3_column_name(s->vm, (int)c);
  if (name) return put(name, strlen(name), out, cap);
  fail_code(err, SQLITE_NOMEM, sqlite3_errstr(SQLITE_NOMEM));
  return 0;
}

static int column_ready(Statement *s, uint32_t c, ErrorOut err) {
  if (s->phase != ST_ROW) {
    fail_code(err, BSQ_BAD_ARG, "no current row");
    return 0;
  }
  if (c >= (uint32_t)sqlite3_column_count(s->vm)) {
    fail_code(err, SQLITE_RANGE, sqlite3_errstr(SQLITE_RANGE));
    return 0;
  }
  return 1;
}

uint32_t bsq_column_type(uint64_t handle, uint32_t c, uint8_t *error, size_t cap) {
  Statement *s = statement(handle);
  ErrorOut err = {error, cap};
  if (!s->vm) return retired(err), 0;
  LOCK_DB(sqlite3_db_handle(s->vm));
  if (!column_ready(s, c, err)) return 0;
  return sqlite3_column_type(s->vm, (int)c);
}

int64_t bsq_column_i64(uint64_t handle, uint32_t c, uint8_t *error, size_t cap) {
  Statement *s = statement(handle);
  ErrorOut err = {error, cap};
  if (!s->vm) return retired(err), 0;
  LOCK_DB(sqlite3_db_handle(s->vm));
  if (!column_ready(s, c, err)) return 0;
  return sqlite3_column_int64(s->vm, (int)c);
}

double bsq_column_f64(uint64_t handle, uint32_t c, uint8_t *error, size_t cap) {
  Statement *s = statement(handle);
  ErrorOut err = {error, cap};
  if (!s->vm) return retired(err), 0;
  LOCK_DB(sqlite3_db_handle(s->vm));
  if (!column_ready(s, c, err)) return 0;
  double value;
  int rc = bsq_read_double(s->vm, (int)c, &value);
  if (rc == SQLITE_OK) return value;
  fail_code(err, (uint32_t)rc, sqlite3_errstr(rc));
  return 0;
}

// BLOB length is available without expanding a zeroblob. Check for an
// empty BLOB first because sqlite3_column_blob returns NULL for it and
// sqlite3_errcode may still describe a different statement's failure.
uint32_t bsq_column_bytes(uint64_t handle, uint32_t c, uint8_t *out, size_t cap, uint8_t *error, size_t len) {
  Statement *s = statement(handle);
  ErrorOut err = {error, len};
  if (!s->vm) return retired(err), 0;
  LOCK_DB(sqlite3_db_handle(s->vm));
  if (!column_ready(s, c, err)) return 0;
  int type = sqlite3_column_type(s->vm, (int)c);
  if (type == SQLITE_NULL) return 0;
  if (type == SQLITE_BLOB) {
    int n = sqlite3_column_bytes(s->vm, (int)c);
    if (!n) return 0;
    const void *p = sqlite3_column_blob(s->vm, (int)c);
    if (p) return put(p, (size_t)n, out, cap);
  } else {
    const void *p = sqlite3_column_text(s->vm, (int)c);
    if (p) return put(p, (size_t)sqlite3_column_bytes(s->vm, (int)c), out, cap);
  }
  fail_code(err, SQLITE_NOMEM, sqlite3_errstr(SQLITE_NOMEM));
  return 0;
}

// Whole operations for callers that pay for every call. Values are packed
// without padding in native byte order. Each is a storage class byte, then 8
// bytes for an integer or the bits of a real, or a 4-byte length and that many
// bytes for a text or blob. NULL is only the first byte.
static uint32_t bind_packed(Statement *s, const uint8_t *p, size_t n, ErrorOut err) {
  if (s->named) return fail_code(err, BSQ_BAD_ARG, "only ? and ?NNN parameters can be bound by position");
  if (n && !p) return fail_code(err, BSQ_BAD_ARG, "missing packed arguments");
  for (uint32_t i = 1; i <= s->slots; ++i) {
    if (!n) return fail_code(err, BSQ_BAD_SHAPE, "missing statement argument");
    uint8_t type = *p++;
    --n;
    uint32_t failure = begin_bind(s, i, err);
    if (failure) return failure;
    int rc;
    if (type == SQLITE_NULL) {
      rc = sqlite3_bind_null(s->vm, (int)i);
    } else if (type == SQLITE_INTEGER || type == SQLITE_FLOAT) {
      if (n < 8) return fail_code(err, BSQ_BAD_ARG, "truncated argument");
      int64_t number;
      double real;
      memcpy(&number, p, 8);
      memcpy(&real, p, 8);
      p += 8;
      n -= 8;
      rc = type == SQLITE_INTEGER ? sqlite3_bind_int64(s->vm, (int)i, number)
                                  : sqlite3_bind_double(s->vm, (int)i, real);
    } else if (type == SQLITE_TEXT || type == SQLITE_BLOB) {
      uint32_t size;
      if (n < sizeof size) return fail_code(err, BSQ_BAD_ARG, "truncated argument");
      memcpy(&size, p, sizeof size);
      p += sizeof size;
      n -= sizeof size;
      if (size > n || size > INT_MAX) return fail_code(err, BSQ_BAD_ARG, "truncated argument");
      const char *data = (const char *)p;
      rc = type == SQLITE_TEXT ? sqlite3_bind_text(s->vm, (int)i, data, (int)size, SQLITE_TRANSIENT)
                               : sqlite3_bind_blob(s->vm, (int)i, data, (int)size, SQLITE_TRANSIENT);
      p += size;
      n -= size;
    } else {
      return fail_code(err, BSQ_BAD_ARG, "unknown storage class");
    }
    failure = end_bind(s, i, err, rc);
    if (failure) return failure;
  }
  return n ? fail_code(err, BSQ_BAD_SHAPE, "more arguments than parameters") : 0;
}

// Returns the size of the current row and writes it only if all of it fits.
// The caller holds the connection mutex, so sqlite3_value access is safe.
// Zero means that SQLite could not allocate a value.
static size_t pack_row(sqlite3_stmt *vm, int columns, uint8_t *out, size_t room) {
  size_t used = 0;
  for (int c = 0; c < columns; ++c) {
    sqlite3_value *v = sqlite3_column_value(vm, c);
    uint8_t type = (uint8_t)sqlite3_value_type(v);
    size_t size = 1;
    uint8_t number[8];
    const void *data = NULL;
    uint32_t length = 0;
    if (type == SQLITE_INTEGER) {
      int64_t n = sqlite3_value_int64(v);
      memcpy(number, &n, 8);
      size += 8;
    } else if (type == SQLITE_FLOAT) {
      double real = sqlite3_value_double(v);
      memcpy(number, &real, 8);
      size += 8;
    } else if (type == SQLITE_TEXT) {
      data = sqlite3_value_text(v);
      if (!data) return 0;
      length = (uint32_t)sqlite3_value_bytes(v);
      size += sizeof length + length;
    } else if (type == SQLITE_BLOB) {
      // Ask for the length first. After a failed read it is zero, and an empty
      // blob has no pointer either.
      length = (uint32_t)sqlite3_value_bytes(v);
      if (length && !(data = sqlite3_value_blob(v))) return 0;
      size += sizeof length + length;
    }
    if (used <= room && size <= room - used) {
      uint8_t *p = out + used;
      *p++ = type;
      if (type == SQLITE_INTEGER || type == SQLITE_FLOAT) {
        memcpy(p, number, 8);
      } else if (type != SQLITE_NULL) {
        memcpy(p, &length, sizeof length);
        if (length) memcpy(p + sizeof length, data, length);
      }
    }
    used += size;
  }
  return used;
}

typedef struct {
  uint8_t *data; // NULL discards the rows
  size_t room;
  uint32_t max; // 0 is no limit
} RowsOut;

// info of bsq_fetch, the first five, and of bsq_execute, the last two
enum { INFO_ROWS, INFO_BYTES, INFO_COLUMNS, INFO_RECOMPILED, INFO_WRITES, INFO_CHANGES, INFO_ROWID, INFO_COUNT };

// Binds a statement that has not started, then steps until a row does not fit,
// max rows are out or it ends. DONE and every failure leave it reset, with a
// write that did not complete rolled back.
static uint32_t run_batch(uint64_t id, Statement *s, const uint8_t *args, size_t an, RowsOut rows,
                          int64_t info[INFO_COUNT], ErrorOut err) {
  memset(info, 0, INFO_COUNT * sizeof *info);
  if (!s->vm) return retired(err);
  sqlite3 *db = sqlite3_db_handle(s->vm);
  LOCK_DB(db);
  uint64_t handle = (uint64_t)(uintptr_t)s;
  Request *r = NULL;
  uint32_t rc = 0;
  if (s->phase == ST_READY) rc = bind_packed(s, args, an, err);
  else if (an) rc = fail_code(err, BSQ_BAD_ARG, "reset before binding");
  if (!rc && id) rc = pin(id, err, &r);
  int undelivered = s->undelivered, accepted = s->accepted;
  if (!rc) {
    rc = check_step(s, err);
    if (rc && r) unpin(r);
  }
  if (rc) {
    abort_paused_write(s);
    bsq_reset(handle, NULL, 0);
    return rc;
  }

  Scope scope;
  if (r) {
    attach(&scope, r, db);
    // If this fails, the first step finds out why and cleans up.
    if (enter_sql(&scope) == SQLITE_OK) scope.armed = 1;
  }
  for (;;) {
    if (!undelivered) {
      rc = r ? step_request(&scope, s->vm) : (uint32_t)sqlite3_step(s->vm);
      if (rc != SQLITE_ROW) break;
      accepted = r && scope.settings.kind;
      if (r) scope.settings.kind = 0; // accepted, a later failure must not undo it
    } else if (r && !accepted && stopped(r) && !bsq_step_has_result(s->vm)) {
      // The caller never got this row, so it can still be cancelled like one
      // that was just found. What already took effect must be reported.
      rc = cancel_step(s->vm);
      break;
    }
    undelivered = 0;
    if (!rows.data) continue;
    size_t left = rows.room - (size_t)info[INFO_BYTES];
    size_t size = pack_row(s->vm, sqlite3_data_count(s->vm), rows.data + info[INFO_BYTES], left);
    if (!size) {
      rc = SQLITE_NOMEM;
      break;
    }
    if (size > left) {
      undelivered = 1;
      if (!info[INFO_ROWS]) info[INFO_BYTES] = (int64_t)size;
      rc = SQLITE_ROW;
      break;
    }
    info[INFO_BYTES] += (int64_t)size;
    if (++info[INFO_ROWS] == rows.max) {
      rc = SQLITE_ROW;
      break;
    }
  }
  if (r) {
    disarm(&scope);
    rc = finish_request(&scope, err, rc);
  } else if (rc != SQLITE_ROW && rc != SQLITE_DONE) {
    fail_db(err, db, (int)rc);
  }
  info[INFO_COLUMNS] = sqlite3_column_count(s->vm);
  info[INFO_RECOMPILED] = sqlite3_stmt_status(s->vm, SQLITE_STMTSTATUS_REPREPARE, 0);
  info[INFO_WRITES] = !sqlite3_stmt_readonly(s->vm);
  if (rc != SQLITE_ROW && rc != SQLITE_DONE) {
    // A failed or cancelled read leaves the statement on its row.
    step_result(s, sqlite3_stmt_busy(s->vm) && sqlite3_data_count(s->vm) ? SQLITE_ROW : rc);
    abort_paused_write(s);
    bsq_reset(handle, NULL, 0);
    return rc;
  }
  info[INFO_CHANGES] = sqlite3_changes64(db);
  info[INFO_ROWID] = sqlite3_last_insert_rowid(db);
  step_result(s, rc);
  s->undelivered = (uint8_t)undelivered;
  s->accepted = (uint8_t)accepted;
  if (rc == SQLITE_ROW) return rc;
  uint32_t cleanup = bsq_reset(handle, err.data, err.len);
  return cleanup ? cleanup : SQLITE_DONE;
}

// 100 when there may be more rows, 101 when the statement is done. info gets
// the number of rows in out and their size, the columns, how often SQLite has
// recompiled the statement (the columns may differ then) and whether it can
// write. Rows before a failure are still in out. 100 without a row means that
// the next one needs a buffer of the size given.
uint32_t bsq_fetch(uint64_t id, uint64_t handle, const uint8_t *args, size_t an, uint32_t max, uint8_t *out,
                   size_t room, int64_t *info, size_t count, uint8_t *error, size_t cap) {
  ErrorOut err = {error, cap};
  if (!out || !info || count != INFO_CHANGES) return fail_code(err, BSQ_BAD_ARG, "expected room for rows");
  int64_t all[INFO_COUNT];
  uint32_t rc = run_batch(id, statement(handle), args, an, (RowsOut){out, room, max}, all, err);
  memcpy(info, all, count * sizeof *info);
  return rc;
}

// Runs a statement of any kind to its end and discards its rows. result gets
// the connection's change count and last insert rowid.
uint32_t bsq_execute(uint64_t id, uint64_t handle, const uint8_t *args, size_t an, int64_t *result, size_t count,
                     uint8_t *error, size_t cap) {
  ErrorOut err = {error, cap};
  Statement *s = statement(handle);
  if (!result || count != 2) return fail_code(err, BSQ_BAD_ARG, "expected room for two numbers");
  if (s->vm && s->phase != ST_READY) return fail_code(err, BSQ_BAD_ARG, "reset before executing");
  int64_t all[INFO_COUNT];
  uint32_t rc = run_batch(id, s, args, an, (RowsOut){0}, all, err);
  if (rc != SQLITE_DONE) return rc;
  memcpy(result, all + INFO_CHANGES, 2 * sizeof *result);
  return 0;
}

// Prepares an insert with `want` parameters. On failure the error is set and NULL returned.
static sqlite3_stmt *prepare_insert(ErrorOut err, sqlite3 *db, const uint8_t *sql, size_t sn, uint32_t want) {
  end_undone_writes(connection(db));
  sqlite3_stmt *st = prepare_one(err, db, sql, sn);
  if (!st) return NULL;
  if (check_active_write(st, err)) {
    sqlite3_finalize(st);
    return NULL;
  }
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
