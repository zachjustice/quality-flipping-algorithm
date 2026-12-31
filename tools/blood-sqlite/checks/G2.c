// The packed batch calls behind the Go driver. Go always sends well-formed
// arguments and large buffers, so the limits are checked here. G2.sh builds
// this with sanitizers.
#include <assert.h>
// Lets a test act between a pragma's row and its final halt.
#define bsq_pragma_halt(st) halt_hook(st)
#include "db_flat.c"
#undef bsq_pragma_halt
int bsq_pragma_halt(sqlite3_stmt *st);
#ifdef NDEBUG
#error G2 requires assertions
#endif
#define TEXT(s) (const uint8_t *)(s), strlen(s)
#define OUT(e) (e), sizeof(e)
#define BAD_SHAPE BSQ_WRAPPER(1002)
typedef uint8_t Error[BSQ_ERROR_SIZE];

// Cancels this request once a pragma has only its halt left, and gives the
// timer long enough to act on it.
static uint64_t cancel_at_halt;
int halt_hook(sqlite3_stmt *st) {
  int halt = bsq_pragma_halt(st);
  if (halt && cancel_at_halt) {
    assert(bsq_cancel(cancel_at_halt));
    nanosleep(&(struct timespec){.tv_nsec = 20000000}, NULL);
  }
  return halt;
}

// Fails SQLite's next allocation of at least fail_size bytes.
static sqlite3_mem_methods original;
static int fail_size, failed;
static void *fail_malloc(int n) {
  if (!fail_size || n < fail_size) return original.xMalloc(n);
  fail_size = 0;
  failed = 1;
  return NULL;
}

static uint64_t prepared(uint64_t h, const char *sql) {
  Error err;
  uint64_t s = bsq_prepare(h, TEXT(sql), OUT(err));
  assert(s);
  return s;
}

static int64_t scalar(uint64_t h, const char *sql) {
  Error err;
  int64_t info[5];
  uint8_t cell[9];
  uint64_t s = prepared(h, sql);
  assert(bsq_fetch(0, s, NULL, 0, 1, OUT(cell), info, 5, OUT(err)) == SQLITE_ROW);
  assert(info[0] == 1 && info[1] == 9 && cell[0] == SQLITE_INTEGER);
  int64_t v;
  memcpy(&v, cell + 1, 8);
  assert(!bsq_finalize(s, OUT(err)));
  return v;
}

static size_t put_number(uint8_t *p, uint8_t type, const void *v) {
  *p = type;
  memcpy(p + 1, v, 8);
  return 9;
}

static size_t put_bytes(uint8_t *p, uint8_t type, const char *v) {
  uint32_t n = (uint32_t)strlen(v);
  *p = type;
  memcpy(p + 1, &n, 4);
  memcpy(p + 5, v, n);
  return 5 + n;
}

static size_t arguments(uint8_t *p) {
  int64_t i = -3;
  double r = 2.5;
  size_t n = put_number(p, SQLITE_INTEGER, &i);
  n += put_number(p + n, SQLITE_FLOAT, &r);
  n += put_bytes(p + n, SQLITE_TEXT, "text");
  n += put_bytes(p + n, SQLITE_BLOB, "blob");
  p[n++] = SQLITE_NULL;
  return n;
}

// Exactly sized heap copies let AddressSanitizer see a read past the end.
static uint32_t fetch_copy(uint64_t s, const uint8_t *args, size_t n, size_t room, uint8_t *row, int64_t info[5]) {
  Error err;
  uint8_t *a = malloc(n ? n : 1), *out = malloc(room);
  assert(a && out);
  memcpy(a, args, n);
  uint32_t rc = bsq_fetch(0, s, a, n, 0, out, room, info, 5, OUT(err));
  if (row && info[0]) memcpy(row, out, (size_t)info[1]);
  free(a);
  free(out);
  return rc;
}

static void malformed_arguments(uint64_t h) {
  uint8_t args[64], row[64];
  int64_t info[5];
  size_t n = arguments(args);
  uint64_t s = prepared(h, "SELECT ?, ?, ?, ?, ?");
  for (size_t cut = 0; cut < n; ++cut) {
    uint32_t rc = fetch_copy(s, args, cut, 64, NULL, info);
    assert(rc == BSQ_BAD_ARG || rc == BAD_SHAPE);
    assert(!info[0] && !info[1]);
  }
  args[n] = SQLITE_NULL;
  assert(fetch_copy(s, args, n + 1, 64, NULL, info) == BAD_SHAPE);
  args[0] = 9;
  assert(fetch_copy(s, args, n, 64, NULL, info) == BSQ_BAD_ARG);
  args[0] = SQLITE_INTEGER;
  uint32_t huge = UINT32_MAX;
  uint8_t saved[4];
  memcpy(saved, args + 19, 4); // the text's length
  memcpy(args + 19, &huge, 4);
  assert(fetch_copy(s, args, n, 64, NULL, info) == BSQ_BAD_ARG);
  memcpy(args + 19, saved, 4);
  // None of the failures left a binding or a phase behind, and a row has the
  // same form as the arguments.
  assert(fetch_copy(s, args, n, 64, row, info) == SQLITE_DONE);
  assert(info[0] == 1 && info[1] == (int64_t)n && info[2] == 5 && !info[4] && !memcmp(row, args, n));

  Error err;
  int64_t out[2];
  assert(bsq_fetch(0, s, NULL, 3, 0, OUT(row), info, 5, OUT(err)) == BSQ_BAD_ARG);
  assert(bsq_fetch(0, s, args, n, 0, NULL, 0, info, 5, OUT(err)) == BSQ_BAD_ARG);
  assert(bsq_fetch(0, s, args, n, 0, OUT(row), info, 4, OUT(err)) == BSQ_BAD_ARG);
  assert(bsq_execute(0, s, args, n, out, 1, OUT(err)) == BSQ_BAD_ARG);
  assert(bsq_execute(77777, s, args, n, out, 2, OUT(err)) == BSQ_BAD_ARG); // no such request
  assert(!bsq_execute(0, s, args, n, out, 2, OUT(err)));
  assert(!bsq_finalize(s, OUT(err)));

  // A name cannot be bound by position, and a script has nothing to bind to.
  s = prepared(h, "SELECT :name");
  int64_t one = 1;
  n = put_number(args, SQLITE_INTEGER, &one);
  assert(fetch_copy(s, args, n, 64, NULL, info) == BSQ_BAD_ARG);
  assert(!bsq_finalize(s, OUT(err)));
  assert(bsq_exec(h, TEXT("CREATE TABLE unbound(n); INSERT INTO unbound VALUES(?)"), OUT(err)) == BSQ_BAD_ARG);
  assert(scalar(h, "SELECT count(*) FROM sqlite_master WHERE name = 'unbound'") == 1);
  assert(!bsq_exec(h, TEXT("DROP TABLE unbound"), OUT(err)));
}

// Every buffer size returns the same rows, and one that is too small for the
// next row says what it needs without losing it.
static void small_buffers(uint64_t h) {
  Error err;
  uint64_t s = prepared(h, "WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<9) "
                           "SELECT i, substr('123456789', 1, i) FROM n");
  for (size_t room = 1; room < 120; ++room) {
    uint8_t *out = malloc(room);
    size_t size = room;
    int64_t next = 1;
    for (uint32_t rc = SQLITE_ROW; rc == SQLITE_ROW;) {
      int64_t info[5];
      rc = bsq_fetch(0, s, NULL, 0, 0, out, size, info, 5, OUT(err));
      assert(rc == SQLITE_ROW || rc == SQLITE_DONE);
      if (rc == SQLITE_ROW && !info[0]) {
        assert(info[1] == 9 + 5 + next && (size_t)info[1] > size);
        size = (size_t)info[1];
        out = realloc(out, size);
        continue;
      }
      assert((size_t)info[1] <= size);
      const uint8_t *p = out;
      for (int64_t r = 0; r < info[0]; ++r, ++next) {
        int64_t i;
        uint32_t length;
        memcpy(&i, p + 1, 8);
        memcpy(&length, p + 10, 4);
        assert(p[0] == SQLITE_INTEGER && i == next && p[9] == SQLITE_TEXT && length == next);
        assert(!memcmp(p + 14, "123456789", length));
        p += 14 + length;
      }
      assert(p == out + info[1]);
    }
    assert(next == 10);
    free(out);
  }
  // A reset forgets a row that did not fit.
  int64_t info[5];
  uint8_t tiny[1], cell[64];
  assert(bsq_fetch(0, s, NULL, 0, 0, OUT(tiny), info, 5, OUT(err)) == SQLITE_ROW && !info[0]);
  assert(!bsq_reset(s, OUT(err)));
  assert(bsq_fetch(0, s, NULL, 0, 1, OUT(cell), info, 5, OUT(err)) == SQLITE_ROW && info[0] == 1 && cell[1] == 1);
  // Arguments are only for a statement that has not started. A refusal ends it.
  assert(bsq_fetch(0, s, cell, 1, 1, OUT(cell), info, 5, OUT(err)) == BSQ_BAD_ARG);
  assert(!bsq_has_statements(h, 1));
  assert(!bsq_finalize(s, OUT(err)));
}

// A write that stopped on a row it returned is undone by any failure.
static void unfinished_writes(uint64_t h) {
  Error err;
  int64_t info[5];
  uint8_t row[16];
  assert(!bsq_exec(h, TEXT("CREATE TABLE t(n)"), OUT(err)));
  uint64_t s = prepared(h, "INSERT INTO t VALUES(1), (2), (3) RETURNING n");
  uint64_t request = bsq_request(60000);
  assert(bsq_fetch(request, s, NULL, 0, 1, OUT(row), info, 5, OUT(err)) == SQLITE_ROW && info[4]);
  bsq_cancel(request);
  assert(bsq_fetch(request, s, NULL, 0, 1, OUT(row), info, 5, OUT(err)) == SQLITE_INTERRUPT);
  assert(!info[0] && !bsq_has_statements(h, 1) && scalar(h, "SELECT count(*) FROM t") == 0);
  assert(bsq_release(request));
  assert(bsq_fetch(0, s, NULL, 0, 1, OUT(row), info, 5, OUT(err)) == SQLITE_ROW);
  assert(bsq_fetch(request, s, NULL, 0, 1, OUT(row), info, 5, OUT(err)) == BSQ_BAD_ARG);
  assert(!bsq_has_statements(h, 1) && scalar(h, "SELECT count(*) FROM t") == 0);

  // A second write is refused while the first is unfinished, which survives.
  uint64_t other = prepared(h, "INSERT INTO t VALUES(9)");
  int64_t out[2];
  assert(bsq_fetch(0, s, NULL, 0, 2, OUT(row), info, 5, OUT(err)) == SQLITE_ROW && info[0] == 1);
  assert(bsq_execute(0, other, NULL, 0, out, 2, OUT(err)) == BSQ_BAD_ARG);
  request = bsq_request(60000);
  assert(bsq_execute(request, other, NULL, 0, out, 2, OUT(err)) == BSQ_BAD_ARG);
  assert(bsq_release(request)); // the refusal let go of it
  assert(bsq_fetch(0, s, NULL, 0, 1, OUT(row), info, 5, OUT(err)) == SQLITE_ROW && row[1] == 2);
  assert(bsq_fetch(0, s, NULL, 0, 0, OUT(row), info, 5, OUT(err)) == SQLITE_DONE && info[0] == 1);
  assert(!bsq_execute(0, other, NULL, 0, out, 2, OUT(err)) && out[0] == 1);
  assert(scalar(h, "SELECT sum(n) FROM t") == 15);
  assert(!bsq_finalize(s, OUT(err)) && !bsq_finalize(other, OUT(err)));
}

// SQLite allocates the bytes of this zeroblob when they are read. The rows
// before it are still delivered.
static void unreadable_value(uint64_t h) {
  Error err;
  int64_t info[5];
  static uint8_t out[100000];
  uint64_t s = prepared(h, "SELECT 7 UNION ALL SELECT zeroblob(50000 + random() * 0)");
  for (int with_request = 0; with_request < 2; ++with_request) {
    uint64_t request = with_request ? bsq_request(60000) : 0;
    failed = 0;
    fail_size = 50000;
    assert(bsq_fetch(request, s, NULL, 0, 0, OUT(out), info, 5, OUT(err)) == SQLITE_NOMEM);
    assert(failed && info[0] == 1 && info[1] == 9 && out[1] == 7);
    assert(!strcmp((char *)err + 4, "out of memory") && !bsq_has_statements(h, 1));
    assert(bsq_fetch(request, s, NULL, 0, 0, OUT(out), info, 5, OUT(err)) == SQLITE_DONE);
    assert(info[0] == 2 && info[1] == 9 + 5 + 50000);
    assert(!request || bsq_release(request));
  }
  assert(!bsq_finalize(s, OUT(err)));
}

// The request's timer stays armed between the rows of a batch. The final halt
// of a pragma that took effect must still not be interrupted, and an accepted
// setting must survive a later stop.
static void pragmas(uint64_t h) {
  Error err;
  int64_t info[5];
  uint8_t out[64];
  uint64_t request = bsq_request(60000);
  uint64_t s = bsq_prepare_request(request, h, TEXT("PRAGMA busy_timeout=123"), OUT(err));
  assert(s && scalar(h, "PRAGMA busy_timeout") == 5000);
  assert(bsq_fetch(request, s, NULL, 0, 1, OUT(out), info, 5, OUT(err)) == SQLITE_ROW && info[0] == 1);
  bsq_cancel(request);
  assert(bsq_fetch(request, s, NULL, 0, 0, OUT(out), info, 5, OUT(err)) == SQLITE_DONE && !info[0]);
  assert(scalar(h, "PRAGMA busy_timeout") == 123);
  assert(!bsq_finalize(s, OUT(err)) && bsq_release(request));
  assert(!sqlite3_is_interrupted((sqlite3 *)(uintptr_t)h));

  cancel_at_halt = request = bsq_request(60000);
  s = bsq_prepare_request(request, h, TEXT("PRAGMA busy_timeout=124"), OUT(err));
  assert(s && bsq_fetch(request, s, NULL, 0, 0, OUT(out), info, 5, OUT(err)) == SQLITE_DONE && info[0] == 1);
  cancel_at_halt = 0;
  assert(scalar(h, "PRAGMA busy_timeout") == 124);
  assert(!bsq_finalize(s, OUT(err)) && bsq_release(request));
  assert(!sqlite3_is_interrupted((sqlite3 *)(uintptr_t)h));
  assert(!targets); // the timer has nothing left to watch
}

static void *cancel_soon(void *request) {
  nanosleep(&(struct timespec){.tv_nsec = 20000000}, NULL);
  assert(bsq_cancel(*(uint64_t *)request));
  return NULL;
}

typedef struct { uint64_t request; _Atomic int go; int delay; } Race;

static void spin(int n) {
  for (volatile int i = 0; i < n; ++i) {}
}

static void *cancel_on_go(void *arg) {
  Race *race = arg;
  while (!atomic_load(&race->go)) {}
  spin(race->delay);
  assert(bsq_cancel(race->request));
  return NULL;
}

// A cancellation that races with the retry for a row that did not fit gives
// the row or the error, never both, and a write is stored only if it was
// reported done. In some rounds one side is sure to be first.
static void raced_retries(uint64_t h) {
  Error err;
  int64_t info[5];
  uint8_t tiny[1], out[64];
  assert(!bsq_exec(h, TEXT("CREATE TABLE raced(n)"), OUT(err)));
  uint64_t read = prepared(h, "SELECT 33");
  uint64_t write = prepared(h, "INSERT INTO raced VALUES(1), (2) RETURNING n");
  int64_t rows = 0;
  enum { CANCEL_FIRST, RETRY_FIRST, ORDERS = 50 };
  for (int i = 0; i < 2000; ++i) {
    int writes = i & 1, order = i / 2 % ORDERS, lead = (order - ORDERS / 2) * 40;
    uint64_t s = writes ? write : read;
    Race race = {.request = bsq_request(60000), .delay = lead < 0 ? -lead : 0};
    pthread_t thread;
    assert(!pthread_create(&thread, NULL, cancel_on_go, &race));
    assert(bsq_fetch(race.request, s, NULL, 0, 1, OUT(tiny), info, 5, OUT(err)) == SQLITE_ROW && !info[0]);
    if (order != RETRY_FIRST) atomic_store(&race.go, 1);
    if (order == CANCEL_FIRST) assert(!pthread_join(thread, NULL));
    else spin(lead);
    uint32_t rc = bsq_fetch(race.request, s, NULL, 0, !writes, OUT(out), info, 5, OUT(err));
    atomic_store(&race.go, 1);
    if (order != CANCEL_FIRST) assert(!pthread_join(thread, NULL));
    assert(bsq_release(race.request));
    if (order == CANCEL_FIRST) assert(rc == SQLITE_INTERRUPT && !info[0]);
    if (order == RETRY_FIRST) assert(rc != SQLITE_INTERRUPT);
    if (rc == SQLITE_INTERRUPT) assert(writes || !info[0]);
    else if (writes) assert(rc == SQLITE_DONE && info[0] == 2);
    else assert(rc == SQLITE_ROW && info[0] == 1 && out[1] == 33);
    if (rc == SQLITE_DONE) rows += 2;
    if (rc == SQLITE_ROW) assert(!bsq_reset(s, OUT(err)));
    assert(!bsq_has_statements(h, 1) && !sqlite3_is_interrupted((sqlite3 *)(uintptr_t)h) && !targets);
    assert(scalar(h, "SELECT count(*) FROM raced") == rows);
  }
  assert(!bsq_finalize(read, OUT(err)) && !bsq_finalize(write, OUT(err)));
}

// Another thread or the deadline stops a call that would never end.
static void stopped_calls(uint64_t h) {
  Error err;
  int64_t info[5], out[2];
  static uint8_t rows[1 << 20];
  uint64_t s = prepared(h, "WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n) SELECT i FROM n");
  uint64_t request = bsq_request(60000);
  pthread_t thread;
  assert(!pthread_create(&thread, NULL, cancel_soon, &request));
  assert(bsq_execute(request, s, NULL, 0, out, 2, OUT(err)) == SQLITE_INTERRUPT);
  assert(!pthread_join(thread, NULL) && bsq_release(request));

  request = bsq_request(30);
  uint32_t rc = SQLITE_ROW;
  int64_t next = 1;
  while (rc == SQLITE_ROW) {
    rc = bsq_fetch(request, s, NULL, 0, 0, OUT(rows), info, 5, OUT(err));
    for (int64_t r = 0; r < info[0]; ++r, ++next) assert(!memcmp(rows + 9 * r + 1, &next, 8));
  }
  assert(rc == BSQ_DEADLINE && next > 1 && bsq_release(request) && !targets);
  // The connection and the statement are as good as new.
  assert(!sqlite3_is_interrupted((sqlite3 *)(uintptr_t)h) && !bsq_has_statements(h, 1));
  assert(bsq_fetch(0, s, NULL, 0, 1, OUT(rows), info, 5, OUT(err)) == SQLITE_ROW && rows[1] == 1);
  assert(!bsq_finalize(s, OUT(err)));
}

int main(void) {
  assert(sqlite3_config(SQLITE_CONFIG_GETMALLOC, &original) == SQLITE_OK);
  sqlite3_mem_methods failing = original;
  failing.xMalloc = fail_malloc;
  assert(sqlite3_config(SQLITE_CONFIG_MALLOC, &failing) == SQLITE_OK);
  assert(sqlite3_config(SQLITE_CONFIG_LOOKASIDE, 0, 0) == SQLITE_OK);
  Error err;
  uint64_t h = bsq_open(TEXT("g2.db"), BSQ_CREATE, OUT(err));
  assert(h);
  malformed_arguments(h);
  small_buffers(h);
  unfinished_writes(h);
  unreadable_value(h);
  pragmas(h);
  raced_retries(h);
  stopped_calls(h);
  assert(!bsq_close(h, OUT(err)));
  puts("batches passed");
}
