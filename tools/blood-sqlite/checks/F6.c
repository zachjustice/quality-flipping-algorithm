#include <assert.h>
#include <errno.h>
#include <pthread.h>
#include <sched.h>
#include <stdatomic.h>
#include <sys/wait.h>
#include <time.h>
#include "../../vendor/sqlite/sqlite3.h"

#ifdef NDEBUG
#error F6 requires assertions
#endif

// Observe a real retry before signalling cancellation.
static atomic_int entered, delivered;
static int oversleep_ms;
static int observed_sleep(const struct timespec *requested, struct timespec *remaining) {
  atomic_store(&entered, 1);
  struct timespec delayed = {.tv_nsec = oversleep_ms * 1000000L};
  return nanosleep(oversleep_ms ? &delayed : requested, remaining);
}
static int (*read_clock)(clockid_t, struct timespec *) = clock_gettime;
// In the controlled races only the owner and signaller advance time. A
// timer can observe that same time without consuming the next sample.
static _Thread_local int drives_clock;
static atomic_long sampled_ns;
static int observed_clock(clockid_t clock, struct timespec *t) {
  if (read_clock == clock_gettime) return clock_gettime(clock, t);
  if (!drives_clock) {
    *t = (struct timespec){.tv_nsec = atomic_load(&sampled_ns)};
    return 0;
  }
  int rc = read_clock(clock, t);
  assert(!rc && !t->tv_sec);
  atomic_store(&sampled_ns, t->tv_nsec);
  return rc;
}
static enum { START_NORMAL, START_REFUSED, START_DELAYED } timer_start;
static atomic_int resume_timer;
static void *(*delayed_timer)(void *);
static void *late_timer(void *arg) {
  while (!atomic_load(&resume_timer)) sched_yield();
  return delayed_timer(arg);
}

static int start_thread(pthread_t *thread, const pthread_attr_t *attr,
                        void *(*fn)(void *), void *arg) {
  if (timer_start == START_REFUSED) return EAGAIN;
  if (timer_start == START_DELAYED) {
    sqlite3_sleep(60);
    delayed_timer = fn;
    fn = late_timer;
  }
  return pthread_create(thread, attr, fn, arg);
}
static int observe_prepare(sqlite3 *, const char *, int, sqlite3_stmt **, const char **);
#define sqlite3_prepare_v2 observe_prepare
#define pthread_create start_thread
#define clock_gettime observed_clock
#define nanosleep observed_sleep
#include "db_flat.c"
#undef nanosleep
#undef clock_gettime
#undef pthread_create
#undef sqlite3_prepare_v2

#define TEXT(s) (const uint8_t *)(s), strlen(s)
#define OUT(e) (e), sizeof(e)
typedef uint8_t Error[BSQ_ERROR_SIZE];
#define DEADLINE_CODE UINT32_C(0x800003f2)

static double seconds(void) {
  struct timespec t;
  assert(!clock_gettime(CLOCK_MONOTONIC, &t));
  return t.tv_sec + t.tv_nsec * 1e-9;
}

static void await_interrupt(sqlite3 *db) {
  double until = seconds() + .4;
  while (!sqlite3_is_interrupted(db) && seconds() < until) sqlite3_sleep(1);
  assert(sqlite3_is_interrupted(db));
}

// Signal after the dispatch check but before SQLite reads the next token.
static uint64_t tail_id;
static int preparations;
static int observe_prepare(sqlite3 *db, const char *sql, int n, sqlite3_stmt **st, const char **tail) {
  if (tail_id && ++preparations == 2) {
    assert(bsq_cancel(tail_id));
    await_interrupt(db);
  }
  return sqlite3_prepare_v2(db, sql, n, st, tail);
}

static void run(uint64_t h, const char *sql) {
  Error err = {0};
  assert(!bsq_exec(h, TEXT(sql), OUT(err)));
}

static int64_t read_integer(uint64_t st, uint32_t c) {
  Error err = {0};
  int64_t value = bsq_column_i64(st, c, OUT(err));
  assert(!bsq_error_code(OUT(err)));
  return value;
}

static void scalar(uint64_t h, const char *sql, int value) {
  Error err = {0};
  uint64_t st = bsq_prepare(h, TEXT(sql), OUT(err));
  assert(st && bsq_step(st, OUT(err)) == SQLITE_ROW);
  int64_t got = read_integer(st, 0);
  if (got != value) fprintf(stderr, "%s returned %lld, expected %d\n", sql, (long long)got, value);
  assert(got == value);
  assert(!bsq_finalize(st, OUT(err)));
}

enum { clients = 8, rounds = 250 };

static void *race_cancel(void *arg) {
  atomic_uint_fast64_t *pending = arg;
  for (int i = 0; i < rounds; ++i) {
    uint64_t id;
    while (!(id = atomic_load(pending))) sched_yield();
    bsq_cancel(id); // Either delivery or release may win.
    atomic_store(pending, 0);
  }
  return NULL;
}

static void release_races(uint64_t h) {
  Error err = {0};
  uint64_t st = bsq_prepare(h, TEXT("SELECT 1"), OUT(err));
  assert(st);
  atomic_uint_fast64_t pending = 0;
  pthread_t thread;
  assert(!pthread_create(&thread, NULL, race_cancel, &pending));
  for (int i = 0; i < rounds; ++i) {
    uint64_t id = bsq_request(5000);
    assert(id && bsq_step_request(id, st, OUT(err)) == SQLITE_ROW);
    assert(!bsq_reset(st, OUT(err)));
    atomic_store(&pending, id);
    if (i % 2) sched_yield();
    assert(bsq_release(id));
    uint64_t next = bsq_request(5000);
    assert(next && !bsq_cancel(id));
    assert(bsq_step_request(next, st, OUT(err)) == SQLITE_ROW);
    assert(read_integer(st, 0) == 1);
    while (atomic_load(&pending)) sched_yield();
    assert(bsq_step_request(next, st, OUT(err)) == SQLITE_DONE);
    assert(!bsq_reset(st, OUT(err)) && bsq_release(next));
  }
  assert(!pthread_join(thread, NULL));
  assert(!bsq_finalize(st, OUT(err)));
}

// Race the first request opens in this process, before any SQLite call
// (including sqlite3_sleep) has initialized the engine or its Unix VFS.
static void *first_open(void *arg) {
  atomic_int *waiting = arg;
  uint64_t id = bsq_request(5000);
  assert(id);
  char file[48];
  snprintf(file, sizeof file, "first-%llu.db", (unsigned long long)id);
  atomic_fetch_add(waiting, 1);
  while (atomic_load(waiting) < clients) sched_yield();
  Error err = {0};
  uint64_t h = bsq_open_request(id, TEXT(file), BSQ_CREATE, 1, 2, 1, 5000, OUT(err));
  assert(h && !bsq_exec_request(id, h, TEXT("CREATE TABLE t(x)"), OUT(err)));
  assert(bsq_release(id));
  release_races(h);
  assert(!bsq_close(h, OUT(err)));
  return NULL;
}

static void first_requests(void) {
  atomic_int waiting = 0;
  pthread_t threads[clients];
  for (int i = 0; i < clients; ++i) assert(!pthread_create(&threads[i], NULL, first_open, &waiting));
  for (int i = 0; i < clients; ++i) assert(!pthread_join(threads[i], NULL));
  printf("F6 %d connections x %d cancel/release races passed\n", clients, rounds);
}

// The last close must retire the timer. If its replacement cannot start,
// fail before dispatch, settle a paused write and allow a later request.
static void timer_failure(void) {
  Error err = {0}, setting = {0}, step = {0}, cleanup = {0};
  uint64_t h = bsq_open(TEXT("timer.db"), BSQ_CREATE, OUT(err));
  assert(h);
  run(h, "CREATE TABLE t(x)");
  timer_start = START_REFUSED;
  uint64_t id = bsq_request(5000);
  assert(bsq_exec_request(id, h, TEXT("PRAGMA synchronous=NORMAL"), OUT(setting)) == 0x800003f1u);
  assert(bsq_error_code(OUT(setting)) == 0x800003f1u);
  scalar(h, "PRAGMA synchronous", 2);
  uint64_t st = bsq_prepare(h, TEXT("INSERT INTO t VALUES(1) RETURNING x"), OUT(err));
  assert(st && bsq_step(st, OUT(err)) == SQLITE_ROW);
  assert(bsq_step_request(id, st, OUT(step)) == 0x800003f1u);
  assert(bsq_finalize(st, OUT(cleanup)) == SQLITE_INTERRUPT);
  assert(bsq_release(id));
  timer_start = START_DELAYED;
  Error expired = {0};
  id = bsq_request(40);
  // Only the owner can catch expiry between timer startup and dispatch.
  uint32_t rc = bsq_exec_request(id, h, TEXT("INSERT INTO t VALUES(3)"), OUT(expired));
  atomic_store(&resume_timer, 1);
  assert(delayed_timer && rc == DEADLINE_CODE && bsq_error_code(OUT(expired)) == DEADLINE_CODE);
  assert(bsq_release(id));
  timer_start = START_NORMAL;
  uint64_t next = bsq_request(5000);
  assert(!bsq_exec_request(next, h, TEXT("INSERT INTO t VALUES(2)"), OUT(err)));
  scalar(h, "SELECT sum(x) FROM t", 2);
  assert(bsq_release(next) && !bsq_close(h, OUT(err)));
}

static void before_dispatch(uint64_t h) {
  Error err = {0};
  uint64_t st = bsq_prepare(h, TEXT("CREATE TABLE t(x)"), OUT(err));
  assert(st);
  uint64_t id = bsq_request(5000);
  assert(id && bsq_cancel(id));
  assert(bsq_exec_request(id, h, TEXT("CREATE TABLE t(x)"), OUT(err)) == SQLITE_INTERRUPT);
  assert(bsq_error_code(OUT(err)) == SQLITE_INTERRUPT);
  Error prepare_error = {0};
  assert(!bsq_prepare_request(id, h, TEXT("SELECT 1"), OUT(prepare_error)));
  assert(bsq_error_code(OUT(prepare_error)) == SQLITE_INTERRUPT);
  Error step_error = {0};
  assert(bsq_step_request(id, st, OUT(step_error)) == SQLITE_INTERRUPT);
  assert(bsq_error_code(OUT(step_error)) == SQLITE_INTERRUPT);
  assert(!bsq_finalize(st, OUT(err)));
  Error open_error = {0};
  assert(!bsq_open_request(id, TEXT("absent.db"), 0, 1, 2, 1, 5000, OUT(open_error)));
  assert(bsq_error_code(OUT(open_error)) == SQLITE_INTERRUPT && access("absent.db", F_OK));
  assert(bsq_release(id));
  run(h, "CREATE TABLE t(x)");
}

typedef struct {
  uint64_t id;
  int active;
  double sent;
} Signal;

static void *cancel(void *arg) {
  Signal *signal = arg;
  drives_clock = 1;
  while (!atomic_load(&entered)) sqlite3_sleep(1);
  if (signal->active) assert(!bsq_release(signal->id));
  signal->sent = seconds();
  assert(bsq_cancel(signal->id));
  atomic_store(&delivered, 1);
  return NULL;
}

static pthread_t schedule(Signal *signal) {
  pthread_t thread;
  atomic_store(&entered, 0);
  atomic_store(&delivered, 0);
  assert(!pthread_create(&thread, NULL, cancel, signal));
  return thread;
}

static void prompt(const char *operation, pthread_t thread, Signal *signal) {
  double end = seconds();
  assert(!pthread_join(thread, NULL));
  assert(end >= signal->sent && end - signal->sent < 0.5);
  printf("%s cancel to return %.2f ms\n", operation, (end - signal->sent) * 1000);
}

static void mark(sqlite3_context *ctx, int n, sqlite3_value **args) {
  atomic_store(&entered, 1);
  (void)n;
  (void)args;
  sqlite3_result_int(ctx, 1);
}

static void wait_for_signal(sqlite3_context *ctx, int n, sqlite3_value **args) {
  mark(ctx, n, args);
  while (!atomic_load(&delivered)) sqlite3_sleep(1);
}

// Wake just inside the lock budget, then cross both cutoffs before the
// next clock read. The original lock is still held throughout the retry.
static int setup_wake_samples;
static int setup_retry_clock(clockid_t clock, struct timespec *t) {
  assert(clock == CLOCK_MONOTONIC);
  int ms = 0;
  if (atomic_load(&entered)) ms = ++setup_wake_samples == 1 ? 19 : 71;
  *t = (struct timespec){.tv_nsec = ms * 1000000L};
  return 0;
}

static void setup_retry_cutoff(void) {
  const struct { uint32_t request_ms, expected; } cases[] = {
    {20, DEADLINE_CODE}, // request wins a tie
    {60, SQLITE_BUSY},
  };
  for (size_t i = 0; i < sizeof cases / sizeof *cases; ++i) {
    Error err = {0};
    atomic_store(&entered, 0);
    setup_wake_samples = 0;
    read_clock = setup_retry_clock;
    uint64_t id = bsq_request(cases[i].request_ms);
    assert(id && !bsq_open_request(id, TEXT("setup.db"), BSQ_CREATE, 1, 2, 1, 20, OUT(err)));
    read_clock = clock_gettime;
    assert(setup_wake_samples >= 2);
    assert(bsq_error_code(OUT(err)) == cases[i].expected);
    assert(bsq_release(id));
  }
}

static void setup_wait(void) {
  Error err = {0};
  uint64_t owner = bsq_open_options(TEXT("setup.db"), 0, 0, 2, 1, 0, OUT(err));
  assert(owner);
  run(owner, "CREATE TABLE t(x)");
  uint64_t peer = bsq_open_options(TEXT("setup.db"), BSQ_EXISTING_RW, 0, 2, 1, 5000, OUT(err));
  assert(peer);
  // Evict the cached schema so prepare itself needs the read lock.
  run(peer, "PRAGMA writable_schema=RESET");
  run(owner, "BEGIN EXCLUSIVE");
  Signal signal = {.id = bsq_request(5000), .active = 1};
  pthread_t thread = schedule(&signal);
  Error failure = {0};
  assert(!bsq_open_request(signal.id, TEXT("setup.db"), 0, 1, 2, 1, 5000, OUT(failure)));
  prompt("setup", thread, &signal);
  assert(bsq_error_code(OUT(failure)) == SQLITE_INTERRUPT);
  assert(bsq_release(signal.id));

  // A single retry wakes after both cutoffs. The first limit must win.
  oversleep_ms = 100;
  for (int session_first = 0; session_first <= 1; ++session_first) {
    Error setup = {0};
    uint64_t id = bsq_request(session_first ? 60 : 20);
    double start = seconds();
    assert(!bsq_open_request(id, TEXT("setup.db"), 0, 1, 2, 1, session_first ? 20 : 60, OUT(setup)));
    assert(seconds() - start >= .09);
    assert(bsq_error_code(OUT(setup)) == (session_first ? SQLITE_BUSY : DEADLINE_CODE));
    assert(bsq_release(id));
  }
  oversleep_ms = 0;
  setup_retry_cutoff();

  Error prepare = {0};
  uint64_t id = bsq_request(40);
  double start = seconds();
  assert(!bsq_prepare_request(id, peer, TEXT("SELECT x FROM t"), OUT(prepare)));
  assert(seconds() - start >= .03 && seconds() - start < .5);
  assert(bsq_error_code(OUT(prepare)) == DEADLINE_CODE);
  assert(bsq_release(id));
  run(owner, "ROLLBACK");

  // A reader in rollback mode can block COMMIT after a successful write.
  run(owner, "BEGIN; SELECT * FROM t");
  run(peer, "BEGIN IMMEDIATE; INSERT INTO t VALUES(1)");
  Error commit = {0};
  id = bsq_request(40);
  start = seconds();
  assert(bsq_exec_request(id, peer, TEXT("COMMIT"), OUT(commit)) == DEADLINE_CODE);
  assert(seconds() - start >= .03 && seconds() - start < .5);
  assert(bsq_error_code(OUT(commit)) == DEADLINE_CODE);
  run(peer, "ROLLBACK");
  assert(bsq_release(id));
  run(owner, "ROLLBACK");
  scalar(owner, "SELECT count(*) FROM t", 0);
  assert(!bsq_close(peer, OUT(err)));
  assert(!bsq_close(owner, OUT(err)));
}

// The SQL parser checks the interrupt flag between tokens. An error
// reported only after preparation still lets it compile the entire SELECT.
typedef struct {
  sqlite3 *db;
  uint64_t id;
  uint32_t stop;
  int started, selects;
} Compilation;

static int observe_compilation(void *arg, int action, const char *name, const char *value,
                               const char *schema, const char *source) {
  (void)schema;
  (void)source;
  Compilation *c = arg;
  if (action == SQLITE_SELECT) ++c->selects;
  if (action == SQLITE_CREATE_TABLE ||
      (action == SQLITE_PRAGMA && value && !strcmp(name, "synchronous"))) {
    ++c->started;
    if (c->stop == SQLITE_INTERRUPT) assert(bsq_cancel(c->id));
    // Hold the parser at a known point until the interrupt can arrive.
    if (c->stop) await_interrupt(c->db);
  }
  return SQLITE_OK;
}

static Compilation opening;
static int observe_setup(sqlite3 *db, char **error, const sqlite3_api_routines *api) {
  (void)error;
  (void)api;
  opening.db = db;
  return sqlite3_set_authorizer(db, observe_compilation, &opening);
}

static void compile_cancel(uint64_t h) {
  sqlite3 *db = (sqlite3 *)(uintptr_t)h;
  const char *sql = "CREATE TABLE copied AS SELECT 1 AS x";
  const uint32_t stops[] = {SQLITE_INTERRUPT, DEADLINE_CODE, 0};
  Error cleanup = {0};
  for (size_t i = 0; i < sizeof stops / sizeof *stops; ++i) {
    uint32_t ms = stops[i] == DEADLINE_CODE ? 40 : 5000;
    for (int prepare = 0; prepare <= 1; ++prepare) {
      // Keep a statement active so SQLite cannot clear a leaked interrupt.
      uint64_t other = bsq_prepare(h, TEXT("SELECT 1 UNION ALL SELECT 2"), OUT(cleanup));
      assert(other && bsq_step(other, OUT(cleanup)) == SQLITE_ROW);
      Compilation c = {.db = db, .id = bsq_request(ms), .stop = stops[i]};
      Error err = {0};
      assert(!sqlite3_set_authorizer(db, observe_compilation, &c));
      if (prepare) {
        uint64_t st = bsq_prepare_request(c.id, h, TEXT(sql), OUT(err));
        assert(!!st == !c.stop);
        if (st) assert(!bsq_finalize(st, OUT(cleanup)));
      } else {
        assert(bsq_exec_request(c.id, h, TEXT(sql), OUT(err)) == c.stop);
      }
      assert(!sqlite3_set_authorizer(db, NULL, NULL));
      assert(c.started == 1 && c.selects == !c.stop);
      assert(bsq_error_code(OUT(err)) == c.stop && bsq_release(c.id));
      assert(bsq_step(other, OUT(cleanup)) == SQLITE_ROW && read_integer(other, 0) == 2);
      assert(!bsq_finalize(other, OUT(cleanup)));
      if (!prepare && !c.stop) run(h, "DROP TABLE copied");
    }
    // A cancelled setup must stop before the schema count in its script.
    assert(!sqlite3_auto_extension((void (*)(void))observe_setup));
    opening = (Compilation){.id = bsq_request(ms), .stop = stops[i]};
    Error err = {0};
    uint64_t opened = bsq_open_request(opening.id, TEXT("compile.db"), BSQ_CREATE, 1, 2, 1, 5000, OUT(err));
    sqlite3_reset_auto_extension();
    assert(!!opened == !opening.stop && bsq_error_code(OUT(err)) == opening.stop);
    assert(opening.started == 1 && opening.selects == !opening.stop);
    if (opened) assert(!bsq_close(opened, OUT(cleanup)));
    assert(bsq_release(opening.id));
  }
}

#define SCAN "WITH RECURSIVE c(x) AS (SELECT mark() UNION ALL SELECT x+1 FROM c WHERE x<100000000) SELECT sum(x) FROM c"

static void scans(uint64_t h) {
  assert(!sqlite3_create_function((sqlite3 *)(uintptr_t)h, "mark", 0, SQLITE_UTF8, NULL, mark, NULL, NULL));
  run(h, "BEGIN; INSERT INTO t VALUES(1)");
  Signal signal = {.id = bsq_request(5000), .active = 1};
  Error err = {0};
  uint64_t st = bsq_prepare_request(signal.id, h, TEXT(SCAN), OUT(err));
  assert(st);
  pthread_t thread = schedule(&signal);
  assert(bsq_step_request(signal.id, st, OUT(err)) == SQLITE_INTERRUPT);
  prompt("scan", thread, &signal);
  assert(bsq_error_code(OUT(err)) == SQLITE_INTERRUPT);
  Error cleanup = {0};
  assert(bsq_finalize(st, OUT(cleanup)) == SQLITE_INTERRUPT);
  run(h, "ROLLBACK");
  scalar(h, "SELECT count(*) FROM t", 0);
  assert(bsq_release(signal.id));

  const char *operations[] = {SCAN, "INSERT INTO t " SCAN};
  for (size_t i = 0; i < sizeof operations / sizeof *operations; ++i) {
    uint64_t timed = bsq_request(40);
    double start = seconds();
    Error timeout = {0};
    assert(bsq_exec_request(timed, h, TEXT(operations[i]), OUT(timeout)) == DEADLINE_CODE);
    assert(seconds() - start >= .030 && seconds() - start < .5);
    assert(bsq_error_code(OUT(timeout)) == DEADLINE_CODE);
    assert(bsq_release(timed));
  }
  scalar(h, "SELECT count(*) FROM t", 0);
}

// OP_Count and OP_Checkpoint can visit the entire file within one VM
// instruction. Observe real main-file I/O on this connection only. Slow
// the remaining pages so even a fast host exposes a full, uncancelled scan.
static const sqlite3_io_methods *original_io;
static int pages;
static uint32_t stop_during_io;

static int page_io(int rc) {
  assert(rc == SQLITE_OK);
  ++pages;
  if (stop_during_io && pages == 8) {
    if (stop_during_io == SQLITE_INTERRUPT) {
      atomic_store(&entered, 1);
      while (!atomic_load(&delivered)) sched_yield();
    } else {
      sqlite3_sleep(60); // expire inside the opcode
    }
  }
  if (stop_during_io && pages > 8) sqlite3_sleep(1);
  return rc;
}

static int page_read(sqlite3_file *file, void *buf, int n, sqlite3_int64 off) {
  return page_io(original_io->xRead(file, buf, n, off));
}

static int page_write(sqlite3_file *file, const void *buf, int n, sqlite3_int64 off) {
  return page_io(original_io->xWrite(file, buf, n, off));
}

static sqlite3_file *observe_pages(sqlite3 *db, sqlite3_io_methods *observed,
                                   int writing, uint32_t stop) {
  sqlite3_file *file = NULL;
  assert(!sqlite3_file_control(db, "main", SQLITE_FCNTL_FILE_POINTER, &file));
  original_io = file->pMethods;
  *observed = *original_io;
  if (writing) observed->xWrite = page_write;
  else observed->xRead = page_read;
  file->pMethods = observed;
  pages = 0;
  stop_during_io = stop;
  return file;
}

static void single_opcode(uint64_t h, int checkpoint, uint32_t stop) {
  sqlite3 *db = (sqlite3 *)(uintptr_t)h;
  const char *sql = checkpoint ? "PRAGMA wal_checkpoint(PASSIVE)" : "SELECT count(*) FROM pages";
  Error err = {0}, cleanup = {0};
  // Keep a reader paused so SQLite won't clear a leaked interrupt for us.
  uint64_t other = bsq_prepare(h, TEXT("SELECT 1 UNION ALL SELECT 2"), OUT(err));
  assert(other && bsq_step(other, OUT(err)) == SQLITE_ROW);
  Signal signal = {.id = bsq_request(stop == DEADLINE_CODE ? 40 : 5000), .active = 1};
  uint64_t st = bsq_prepare_request(signal.id, h, TEXT(sql), OUT(err));
  assert(st);
  sqlite3_io_methods observed;
  sqlite3_file *file = observe_pages(db, &observed, checkpoint, stop);
  pthread_t thread;
  if (stop == SQLITE_INTERRUPT) thread = schedule(&signal);
  double start = seconds();
  uint32_t rc = bsq_step_request(signal.id, st, OUT(err));
  double elapsed = seconds() - start;
  file->pMethods = original_io;
  if (stop == SQLITE_INTERRUPT) prompt(checkpoint ? "WAL copy" : "count", thread, &signal);
  if (stop) {
    assert(rc == stop && bsq_error_code(OUT(err)) == stop);
    assert(pages >= 8 && pages < 128 && elapsed < .5);
    assert(bsq_finalize(st, OUT(cleanup)) == SQLITE_INTERRUPT);
  } else {
    assert(rc == SQLITE_ROW && pages > 512);
    assert(sqlite3_stmt_status(statement(st)->vm, SQLITE_STMTSTATUS_VM_STEP, 0) < 32);
    if (checkpoint) {
      assert(read_integer(st, 0) == 0);
      assert(read_integer(st, 1) == read_integer(st, 2));
    } else {
      assert(read_integer(st, 0) == 768);
    }
    assert(bsq_step_request(signal.id, st, OUT(err)) == SQLITE_DONE);
    assert(!bsq_finalize(st, OUT(cleanup)));
  }
  assert(bsq_release(signal.id));
  assert(bsq_step(other, OUT(err)) == SQLITE_ROW && read_integer(other, 0) == 2);
  assert(!bsq_finalize(other, OUT(err)));
}

static void optimized_count(uint64_t h) {
  run(h, "PRAGMA mmap_size=0; PRAGMA cache_size=8; PRAGMA shrink_memory");
  single_opcode(h, 0, SQLITE_INTERRUPT);
  single_opcode(h, 0, DEADLINE_CODE);
  single_opcode(h, 0, 0);
  run(h, "PRAGMA cache_size=-8192");
}

// Autocheckpoint copies the WAL inside the step that already committed. A
// signal must stop the copy without reporting the durable write as failed.
static void autocheckpoint(uint64_t h, uint32_t stop) {
  Error err = {0};
  run(h, "PRAGMA wal_checkpoint(TRUNCATE); PRAGMA wal_autocheckpoint=512");
  // A paused reader keeps the interrupt flag set after the copy stops.
  uint64_t other = bsq_prepare(h, TEXT("SELECT 1 UNION ALL SELECT 2"), OUT(err));
  assert(other && bsq_step(other, OUT(err)) == SQLITE_ROW);
  Signal signal = {.id = bsq_request(5000), .active = 1};
  sqlite3_io_methods observed;
  sqlite3_file *file = observe_pages((sqlite3 *)(uintptr_t)h, &observed, 1, stop);
  pthread_t thread;
  if (stop) thread = schedule(&signal);
  uint32_t rc = bsq_exec_request(signal.id, h, TEXT("UPDATE pages SET x=zeroblob(length(x)+1)"), OUT(err));
  file->pMethods = original_io;
  if (stop) prompt("autocheckpoint", thread, &signal);
  assert(rc == SQLITE_OK);
  assert(stop ? pages >= 8 && pages < 128 : pages > 512);
  assert(bsq_exec_request(signal.id, h, TEXT("SELECT 1"), OUT(err)) == stop);
  assert(bsq_release(signal.id));
  assert(bsq_step(other, OUT(err)) == SQLITE_ROW && read_integer(other, 0) == 2);
  assert(!bsq_finalize(other, OUT(err)));
  scalar(h, "SELECT count(*) FROM pages WHERE length(x)=3001", 768);
  run(h, "UPDATE pages SET x=zeroblob(3000); PRAGMA wal_autocheckpoint=0");
}

// Start the child before the parent opens SQLite or starts threads.
static void writer(int commands, int ready) {
  char byte;
  assert(read(commands, &byte, 1) == 1);
  Error err = {0};
  uint64_t h = bsq_open(TEXT("test.db"), BSQ_CREATE, OUT(err));
  assert(h);
  run(h, "BEGIN IMMEDIATE");
  assert(write(ready, "!", 1) == 1);
  assert(read(commands, &byte, 1) == 1);
  run(h, "ROLLBACK");
  assert(!bsq_close(h, OUT(err)));
  _exit(0);
}

static void contention(uint64_t h) {
  Error err = {0};
  Signal signal = {.id = bsq_request(5000), .active = 1};
  pthread_t thread = schedule(&signal);
  assert(bsq_exec_request(signal.id, h, TEXT("BEGIN IMMEDIATE"), OUT(err)) == SQLITE_INTERRUPT);
  prompt("writer", thread, &signal);
  assert(bsq_error_code(OUT(err)) == SQLITE_INTERRUPT);
  assert(bsq_release(signal.id));
  scalar(h, "PRAGMA busy_timeout", 5000);

  Error timeout = {0};
  uint64_t id = bsq_request(80);
  double start = seconds();
  assert(bsq_exec_request(id, h, TEXT("PRAGMA busy_timeout=4000; BEGIN IMMEDIATE"), OUT(timeout)) == DEADLINE_CODE);
  assert(seconds() - start >= .065 && seconds() - start < .5);
  assert(bsq_error_code(OUT(timeout)) == DEADLINE_CODE);
  assert(bsq_release(id));
  scalar(h, "PRAGMA busy_timeout", 4000);

  for (int ms = 0; ms <= 50; ms += 50) {
    run(h, ms ? "PRAGMA busy_timeout=50" : "PRAGMA busy_timeout=0");
    id = bsq_request(2000);
    Error busy = {0};
    uint64_t st = bsq_prepare_request(id, h, TEXT("BEGIN IMMEDIATE"), OUT(busy));
    assert(st);
    atomic_store(&entered, 0);
    start = seconds();
    assert(bsq_step_request(id, st, OUT(busy)) == SQLITE_BUSY);
    double elapsed = seconds() - start;
    assert(atomic_load(&entered) == (ms > 0));
    assert(elapsed >= ms * .0009 && elapsed < (ms ? .5 : .05));
    assert(bsq_error_primary(OUT(busy)) == SQLITE_BUSY);
    assert(bsq_finalize(st, OUT(err)) == SQLITE_BUSY);
    assert(bsq_release(id));
    scalar(h, "PRAGMA busy_timeout", ms);
  }

  run(h, "PRAGMA busy_timeout=20");
  oversleep_ms = 100;
  Error delayed = {0};
  id = bsq_request(60);
  start = seconds();
  assert(bsq_exec_request(id, h, TEXT("BEGIN IMMEDIATE"), OUT(delayed)) == SQLITE_BUSY);
  assert(seconds() - start >= .09);
  assert(bsq_error_code(OUT(delayed)) == SQLITE_BUSY);
  assert(bsq_release(id));
  oversleep_ms = 0;
}

// Pause the owner inside its first clock read after sleeping. In the second
// ordering it has sampled the time but has yet to observe the cancellation.
static uint64_t cancel_on_wake, release_writer;
static int clock_ms, cancel_ms;
static int delayed_clock(clockid_t clock, struct timespec *t) {
  assert(clock == CLOCK_MONOTONIC);
  int sampled = clock_ms;
  if (cancel_on_wake && atomic_load(&entered)) {
    uint64_t id = cancel_on_wake;
    cancel_on_wake = 0;
    clock_ms = cancel_ms;
    assert(bsq_cancel(id));
    clock_ms = 30;
    if (release_writer) {
      run(release_writer, "ROLLBACK");
    } else {
      sampled = clock_ms;
    }
  }
  *t = (struct timespec){.tv_nsec = sampled * 1000000L};
  return 0;
}

static void cancellation_cutoff(uint64_t h) {
  run(h, "PRAGMA busy_timeout=20");
  Error setup = {0};
  uint64_t peer = bsq_open(TEXT("test.db"), BSQ_EXISTING_RW, OUT(setup));
  assert(peer);
  for (int sampled = 0; sampled <= 1; ++sampled) {
    for (cancel_ms = 19; cancel_ms <= 21; ++cancel_ms) {
      run(peer, "BEGIN IMMEDIATE");
      // A retry using a stale clock sample would now acquire the lock.
      release_writer = sampled ? peer : 0;
      read_clock = delayed_clock;
      Error err = {0};
      atomic_store(&entered, 0);
      clock_ms = 0;
      uint64_t id = bsq_request(60);
      cancel_on_wake = id;
      uint32_t rc = bsq_exec_request(id, h, TEXT("BEGIN IMMEDIATE"), OUT(err));
      read_clock = clock_gettime;
      assert(!cancel_on_wake && clock_ms == 30);
      assert(rc == (cancel_ms <= 20 ? SQLITE_INTERRUPT : SQLITE_BUSY));
      assert(bsq_error_code(OUT(err)) == rc);
      assert(sqlite3_get_autocommit((sqlite3 *)(uintptr_t)h));
      assert(bsq_release(id));
      if (!sampled) run(peer, "ROLLBACK");
    }
  }
  release_writer = 0;
  assert(!bsq_close(peer, OUT(setup)));
}

// Pause a signaller after it samples +5 ms, before it can look up the ID.
static pthread_t clock_owner;
static atomic_int sampled_cancel, resume_cancel;
static int paused_cancel_clock(clockid_t clock, struct timespec *t) {
  assert(clock == CLOCK_MONOTONIC);
  if (!pthread_equal(pthread_self(), clock_owner)) {
    *t = (struct timespec){.tv_nsec = 5000000};
    atomic_store(&sampled_cancel, 1);
    while (!atomic_load(&resume_cancel)) sched_yield();
  } else if (atomic_load(&entered)) {
    while (!atomic_load(&sampled_cancel)) sched_yield();
    *t = (struct timespec){.tv_nsec = 70000000};
  } else {
    *t = (struct timespec){0};
  }
  return 0;
}

static void pause_signaller(void) {
  clock_owner = pthread_self();
  atomic_store(&entered, 0);
  atomic_store(&delivered, 0);
  atomic_store(&sampled_cancel, 0);
  atomic_store(&resume_cancel, 0);
  read_clock = paused_cancel_clock;
}

static int publish_cancel(unsigned event, void *arg, void *stmt, void *unused) {
  (void)arg;
  (void)stmt;
  (void)unused;
  assert(event == SQLITE_TRACE_PROFILE && atomic_load(&sampled_cancel));
  atomic_store(&resume_cancel, 1);
  while (!atomic_load(&delivered)) sched_yield();
  return 0;
}

static void late_publication(uint64_t h) {
  sqlite3 *db = (sqlite3 *)(uintptr_t)h;
  run(h, "PRAGMA busy_timeout=200");
  Error first = {0}, next = {0};
  // The owner wakes at +70 ms and observes expiry before publication.
  pause_signaller();
  Signal signal = {.id = bsq_request(60), .active = 1};
  assert(!sqlite3_trace_v2(db, SQLITE_TRACE_PROFILE, publish_cancel, NULL));
  pthread_t thread = schedule(&signal);
  assert(bsq_exec_request(signal.id, h, TEXT("BEGIN IMMEDIATE"), OUT(first)) == DEADLINE_CODE);
  assert(!pthread_join(thread, NULL));
  assert(!sqlite3_trace_v2(db, 0, NULL, NULL));
  assert(bsq_error_code(OUT(first)) == DEADLINE_CODE);
  assert(bsq_exec_request(signal.id, h, TEXT("SELECT 1"), OUT(next)) == DEADLINE_CODE);
  assert(bsq_error_code(OUT(next)) == DEADLINE_CODE);
  read_clock = clock_gettime;
  assert(bsq_release(signal.id));
}

// Align the cumulative count so SQLite calls progress on the way out of
// a step whose VM is still active.
static uint64_t aligned_step(uint64_t h, const char *sql, uint32_t code) {
  Error err = {0}, cleanup = {0};
  uint64_t st = bsq_prepare(h, TEXT(sql), OUT(err));
  assert(st);
  sqlite3_stmt *vm = statement(st)->vm;
  int total = 0, steps = 0;
  for (int i = 0; i < 512; ++i) {
    assert(bsq_step(st, OUT(cleanup)) == code);
    assert(bsq_reset(st, OUT(cleanup)) == (code == SQLITE_ROW ? SQLITE_OK : code));
    int prior = total;
    total = sqlite3_stmt_status(vm, SQLITE_STMTSTATUS_VM_STEP, 0);
    steps = total - prior;
    // The blocked INSERT takes two opcodes. The deferred COMMIT has
    // three, including an earlier progress check before the constraint.
    if ((total + steps) % 512 == 0) break;
  }
  assert(steps > 0 && (total + steps) % 512 == 0);
  return st;
}

static void busy_progress(uint64_t h) {
  run(h, "PRAGMA busy_timeout=0");
  uint64_t st = aligned_step(h, "INSERT INTO t VALUES(1)", SQLITE_BUSY);
  Error err = {0}, cleanup = {0};
  run(h, "PRAGMA busy_timeout=20");
  oversleep_ms = 100;
  uint64_t id = bsq_request(60);
  double start = seconds();
  assert(bsq_step_request(id, st, OUT(err)) == SQLITE_BUSY);
  assert(seconds() - start >= .09);
  oversleep_ms = 0;
  assert(sqlite3_stmt_status(statement(st)->vm, SQLITE_STMTSTATUS_VM_STEP, 0) % 512 == 0);
  assert(bsq_error_code(OUT(err)) == SQLITE_BUSY);
  assert(bsq_finalize(st, OUT(cleanup)) == SQLITE_BUSY);
  assert(bsq_release(id));
}

static int statement_started(unsigned event, void *arg, void *stmt, void *unused) {
  (void)event;
  (void)arg;
  (void)stmt;
  (void)unused;
  atomic_store(&entered, 1);
  return 0;
}

// Signal during the final progress callback, after SQLite has chosen an
// error without a busy handler. Preserve the error through cleanup.
static void cancel_on_error(uint64_t h, const char *sql, uint32_t code) {
  Error err = {0}, cleanup = {0};
  uint64_t st = aligned_step(h, sql, code);
  sqlite3 *db = (sqlite3 *)(uintptr_t)h;
  assert(!sqlite3_trace_v2(db, SQLITE_TRACE_STMT, statement_started, NULL));
  atomic_store(&entered, 0);
  read_clock = delayed_clock;
  clock_ms = 0;
  cancel_ms = 1;
  uint64_t id = bsq_request(60);
  cancel_on_wake = id;
  assert(bsq_step_request(id, st, OUT(err)) == code);
  read_clock = clock_gettime;
  assert(!cancel_on_wake && clock_ms == 30);
  assert(sqlite3_stmt_status(statement(st)->vm, SQLITE_STMTSTATUS_VM_STEP, 0) % 512 == 0);
  assert(!sqlite3_trace_v2(db, 0, NULL, NULL));
  assert(bsq_error_code(OUT(err)) == code);
  assert(bsq_finalize(st, OUT(cleanup)) == code);
  assert(bsq_release(id));
}

// The stale WAL snapshot must survive a failed upgrade until rollback.
static void snapshot_progress(uint64_t h) {
  Error err = {0};
  uint64_t peer = bsq_open(TEXT("test.db"), BSQ_EXISTING_RW, OUT(err));
  assert(peer);
  run(peer, "BEGIN; SELECT x FROM t");
  run(h, "INSERT INTO t VALUES(0)");
  cancel_on_error(peer, "INSERT INTO t VALUES(1)", SQLITE_BUSY_SNAPSHOT);
  scalar(peer, "SELECT count(*) FROM t WHERE x=0", 0);
  run(peer, "ROLLBACK");
  scalar(peer, "SELECT count(*) FROM t WHERE x=0", 1);
  assert(!bsq_close(peer, OUT(err)));
}

static void deferred_progress(uint64_t h) {
  run(h, "CREATE TABLE parent(x PRIMARY KEY);"
         "CREATE TABLE child(x REFERENCES parent(x) DEFERRABLE INITIALLY DEFERRED);"
         "BEGIN; INSERT INTO child VALUES(1)");
  cancel_on_error(h, "COMMIT", SQLITE_CONSTRAINT_FOREIGNKEY);
  run(h, "ROLLBACK");
  scalar(h, "SELECT count(*) FROM child", 0);
}

static int cancel_insert(void *arg, int action, const char *name, const char *value,
                         const char *schema, const char *source) {
  (void)name;
  (void)value;
  (void)schema;
  (void)source;
  if (action == SQLITE_INSERT) assert(bsq_cancel(*(uint64_t *)arg));
  return SQLITE_OK;
}

// Installing an authorizer expires the prepared statement. Recompilation
// encounters a progress check while disambiguating duplicate column names,
// before the short INSERT can run to completion without another check.
static void reprepare_progress(uint64_t h) {
  sqlite3 *db = (sqlite3 *)(uintptr_t)h;
  char sql[512] = "INSERT INTO t SELECT 17 FROM (SELECT 1";
  for (int i = 0; i < 192; ++i) strcat(sql, ",1");
  strcat(sql, ")");
  Error err = {0}, cleanup = {0};
  uint64_t id = bsq_request(5000);
  uint64_t st = bsq_prepare_request(id, h, TEXT(sql), OUT(err));
  assert(st && !sqlite3_set_authorizer(db, cancel_insert, &id));
  assert(bsq_step_request(id, st, OUT(err)) == SQLITE_INTERRUPT);
  assert(!sqlite3_set_authorizer(db, NULL, NULL));
  assert(bsq_error_code(OUT(err)) == SQLITE_INTERRUPT);
  assert(bsq_finalize(st, OUT(cleanup)) == SQLITE_INTERRUPT);
  assert(bsq_release(id));
  scalar(h, "SELECT count(*) FROM t WHERE x=17", 0);
}

static int cancel_row(unsigned, void *, void *, void *);

// The first checkpoint holds the checkpoint lock while waiting for the
// child writer. On a different connection SQLite now returns a busy row
// immediately, without calling that connection's busy handler.
typedef struct { uint64_t db, id; } Checkpoint;

static int competing_checkpoint(void *arg, int prior) {
  Checkpoint *other = arg;
  assert(!prior);
  sqlite3 *db = (sqlite3 *)(uintptr_t)other->db;
  uint64_t st = aligned_step(other->db, "PRAGMA wal_checkpoint(TRUNCATE)", SQLITE_ROW);
  Error err = {0};
  assert(!sqlite3_trace_v2(db, SQLITE_TRACE_ROW, cancel_row, &other->id));
  atomic_store(&entered, 0);
  assert(bsq_step_request(other->id, st, OUT(err)) == SQLITE_ROW);
  assert(!sqlite3_trace_v2(db, 0, NULL, NULL));
  assert(!atomic_load(&entered) && read_integer(st, 0) == 1);
  assert(sqlite3_stmt_status(statement(st)->vm, SQLITE_STMTSTATUS_VM_STEP, 0) % 512 == 0);
  assert(bsq_step_request(other->id, st, OUT(err)) == SQLITE_DONE);
  assert(!bsq_finalize(st, OUT(err)));
  return 0;
}

// A blocked checkpoint returns a busy flag in a row. Ordinary contention
// must still expose that row, but an interrupted wait must report why.
static void pending_checkpoint(uint64_t h, uint32_t expected) {
  sqlite3 *db = (sqlite3 *)(uintptr_t)h;
  int frames, before, remaining, after;
  assert(!sqlite3_wal_checkpoint_v2(db, "main", SQLITE_CHECKPOINT_NOOP, &frames, &before));
  assert(frames - before > 512);
  Error err = {0}, cleanup = {0};
  int busy_first = expected == SQLITE_BUSY;
  run(h, busy_first ? "PRAGMA busy_timeout=20" : "PRAGMA busy_timeout=5000");
  oversleep_ms = busy_first ? 100 : 0;
  Signal signal = {.id = bsq_request(expected == SQLITE_INTERRUPT ? 5000 : 40), .active = 1};
  uint64_t st = bsq_prepare_request(signal.id, h, TEXT("PRAGMA wal_checkpoint(TRUNCATE)"), OUT(err));
  assert(st);
  sqlite3_io_methods observed;
  sqlite3_file *file = observe_pages(db, &observed, 1, 0);
  atomic_store(&entered, 0);
  pthread_t thread;
  if (expected == SQLITE_INTERRUPT) thread = schedule(&signal);
  double start = seconds();
  assert(bsq_step_request(signal.id, st, OUT(err)) == expected);
  double elapsed = seconds() - start;
  file->pMethods = original_io;
  assert(pages == 0);
  oversleep_ms = 0;
  if (expected == SQLITE_INTERRUPT) prompt("pending checkpoint", thread, &signal);
  else assert(elapsed >= (busy_first ? .09 : .03) && elapsed < .5);
  assert(atomic_load(&entered) && bsq_error_code(OUT(err)) == expected);
  // A stopped busy handler alone lets SQLite fall back to copying the WAL.
  assert(!sqlite3_wal_checkpoint_v2(db, "main", SQLITE_CHECKPOINT_NOOP, &remaining, &after));
  assert(remaining == frames && after == before);
  assert(bsq_finalize(st, OUT(cleanup)) == SQLITE_INTERRUPT);
  assert(bsq_release(signal.id));
}

// The owner can leave a cancelled wait before the timer next runs. Holding
// the registry lock stalls the timer until SQLite has a result, so only the
// owner can stop the PASSIVE fallback.
static int timer_stalled;
static int stall_timer_clock(clockid_t clock, struct timespec *t) {
  assert(clock == CLOCK_MONOTONIC);
  if (cancel_on_wake && atomic_load(&entered)) {
    uint64_t id = cancel_on_wake;
    cancel_on_wake = 0; // bsq_cancel reads this clock too
    assert(bsq_cancel(id));
    assert(!pthread_mutex_lock(&requests_lock));
    timer_stalled = 1;
  }
  *t = (struct timespec){0};
  return 0;
}

static int resume_stalled_timer(unsigned event, void *arg, void *stmt, void *unused) {
  (void)event;
  (void)arg;
  (void)stmt;
  (void)unused;
  if (timer_stalled) assert(!pthread_mutex_unlock(&requests_lock));
  timer_stalled = 0;
  return 0;
}

static void checkpoint_before_timer(uint64_t h) {
  sqlite3 *db = (sqlite3 *)(uintptr_t)h;
  run(h, "PRAGMA busy_timeout=5000");
  Error err = {0}, cleanup = {0};
  read_clock = stall_timer_clock;
  uint64_t id = bsq_request(5000);
  uint64_t st = bsq_prepare_request(id, h, TEXT("PRAGMA wal_checkpoint(TRUNCATE)"), OUT(err));
  assert(st && !sqlite3_trace_v2(db, SQLITE_TRACE_ROW | SQLITE_TRACE_PROFILE, resume_stalled_timer, NULL));
  sqlite3_io_methods observed;
  sqlite3_file *file = observe_pages(db, &observed, 1, 0);
  atomic_store(&entered, 0);
  cancel_on_wake = id;
  assert(bsq_step_request(id, st, OUT(err)) == SQLITE_INTERRUPT);
  file->pMethods = original_io;
  read_clock = clock_gettime;
  assert(!sqlite3_trace_v2(db, 0, NULL, NULL));
  assert(!cancel_on_wake && !timer_stalled && pages == 0);
  assert(bsq_error_code(OUT(err)) == SQLITE_INTERRUPT);
  assert(bsq_finalize(st, OUT(cleanup)) == SQLITE_INTERRUPT);
  assert(bsq_release(id));
}

static void checkpoint(uint64_t h) {
  const char *sql = "PRAGMA wal_checkpoint(TRUNCATE)";
  Error err = {0};
  checkpoint_before_timer(h);
  pending_checkpoint(h, SQLITE_INTERRUPT);
  pending_checkpoint(h, DEADLINE_CODE);
  pending_checkpoint(h, SQLITE_BUSY);
  single_opcode(h, 1, SQLITE_INTERRUPT);
  single_opcode(h, 1, DEADLINE_CODE);
  single_opcode(h, 1, 0);
  run(h, "PRAGMA busy_timeout=0");
  uint64_t id = bsq_request(5000);
  uint64_t st = bsq_prepare_request(id, h, TEXT(sql), OUT(err));
  assert(st && bsq_step_request(id, st, OUT(err)) == SQLITE_ROW);
  assert(read_integer(st, 0) == 1);
  assert(!bsq_reset(st, OUT(err)));
  assert(bsq_release(id));

  // A session timeout can produce the busy row after the request has
  // expired. Draining that row must preserve the checkpoint outcome.
  run(h, "PRAGMA busy_timeout=20");
  oversleep_ms = 100;
  id = bsq_request(60);
  assert(bsq_step_request(id, st, OUT(err)) == SQLITE_ROW);
  assert(read_integer(st, 0) == 1);
  assert(bsq_step_request(id, st, OUT(err)) == SQLITE_DONE);
  Error after_row = {0};
  assert(bsq_exec_request(id, h, TEXT("SELECT 1"), OUT(after_row)) == DEADLINE_CODE);
  assert(!bsq_reset(st, OUT(err)) && bsq_release(id));
  id = bsq_request(60);
  assert(!bsq_exec_request(id, h, TEXT(sql), OUT(err)));
  Error after_script = {0};
  assert(bsq_exec_request(id, h, TEXT("SELECT 1"), OUT(after_script)) == DEADLINE_CODE);
  assert(bsq_release(id));
  oversleep_ms = 0;

  run(h, "PRAGMA busy_timeout=5000");
  Signal signal = {.id = bsq_request(5000), .active = 1};
  pthread_t thread = schedule(&signal);
  Error cancelled = {0};
  assert(bsq_step_request(signal.id, st, OUT(cancelled)) == SQLITE_INTERRUPT);
  prompt("checkpoint", thread, &signal);
  assert(bsq_error_code(OUT(cancelled)) == SQLITE_INTERRUPT);
  assert(!bsq_reset(st, OUT(err)));
  assert(bsq_release(signal.id));

  Error expired = {0};
  id = bsq_request(40);
  double start = seconds();
  assert(bsq_step_request(id, st, OUT(expired)) == DEADLINE_CODE);
  assert(seconds() - start >= .03 && seconds() - start < .5);
  assert(bsq_error_code(OUT(expired)) == DEADLINE_CODE);
  assert(!bsq_finalize(st, OUT(err)));
  assert(bsq_release(id));

  uint64_t peer = bsq_open(TEXT("test.db"), BSQ_EXISTING_RW, OUT(err));
  Checkpoint other = {h, bsq_request(5000)};
  assert(peer && other.id);
  assert(!sqlite3_busy_handler((sqlite3 *)(uintptr_t)peer, competing_checkpoint, &other));
  scalar(peer, sql, 1);
  assert(bsq_exec_request(other.id, h, TEXT("SELECT 1"), OUT(err)) == SQLITE_INTERRUPT);
  assert(bsq_release(other.id));
  assert(!bsq_close(peer, OUT(err)));
}

// SQLite calls this hook after commit, before step returns to the bridge.
static int after_commit(void *arg, sqlite3 *db, const char *name, int pages) {
  (void)db;
  (void)name;
  (void)pages;
  assert(bsq_cancel(*(uint64_t *)arg));
  return SQLITE_OK;
}

static int count_pragmas(void *arg, int action, const char *name, const char *value,
                         const char *schema, const char *source) {
  (void)name;
  (void)value;
  (void)schema;
  (void)source;
  if (action == SQLITE_PRAGMA) ++*(int *)arg;
  return SQLITE_OK;
}

static void committed(uint64_t h, uint64_t reader) {
  sqlite3 *db = (sqlite3 *)(uintptr_t)h;
  const char *tails[] = {"", ";\n", "; -- done", "; /* done */ ;\n;"};
  for (size_t i = 0; i < sizeof tails / sizeof *tails; ++i) {
    uint64_t id = bsq_request(5000);
    Error err = {0};
    char script[128];
    snprintf(script, sizeof script, "BEGIN; INSERT INTO t VALUES(9); COMMIT%s", tails[i]);
    sqlite3_wal_hook(db, after_commit, &id);
    assert(!bsq_exec_request(id, h, TEXT(script), OUT(err)));
    assert(sqlite3_wal_hook(db, NULL, NULL) == &id);
    assert(bsq_exec_request(id, h, TEXT("DELETE FROM t"), OUT(err)) == SQLITE_INTERRUPT);
    assert(bsq_release(id));
    scalar(reader, "SELECT count(*) FROM t WHERE x=9", (int)i + 1);
  }

  // Restoration after preparation must not mask dispatch of a cancelled tail.
  const char *script = "INSERT INTO t VALUES(10); -- next\n ; /* more */ PRAGMA busy_timeout=0; DELETE FROM t WHERE x=10";
  for (int cancel = 0; cancel <= 1; ++cancel) {
    run(h, "PRAGMA busy_timeout=3700");
    uint64_t id = bsq_request(5000);
    Error err = {0};
    int pragmas = 0;
    assert(!sqlite3_set_authorizer(db, count_pragmas, &pragmas));
    if (cancel) sqlite3_wal_hook(db, after_commit, &id);
    uint32_t rc = bsq_exec_request(id, h, TEXT(script), OUT(err));
    if (cancel) assert(sqlite3_wal_hook(db, NULL, NULL) == &id);
    assert(!sqlite3_set_authorizer(db, NULL, NULL));
    assert(rc == (cancel ? SQLITE_INTERRUPT : SQLITE_OK));
    assert(pragmas == (cancel ? 0 : 1));
    if (cancel) assert(bsq_error_code(OUT(err)) == SQLITE_INTERRUPT);
    assert(bsq_release(id));
    scalar(h, "PRAGMA busy_timeout", cancel ? 3700 : 0);
    scalar(reader, "SELECT count(*) FROM t WHERE x=10", cancel);
  }
}

// The first statement is already durable. A late signal can stop an
// executable tail, but a comment cannot turn the commit into a failure.
static void interrupted_tail(uint64_t h, uint64_t reader) {
  Error cleanup = {0};
  uint64_t other = bsq_prepare(h, TEXT("SELECT 1 UNION ALL SELECT 2"), OUT(cleanup));
  assert(other && bsq_step(other, OUT(cleanup)) == SQLITE_ROW);
  const char *scripts[] = {
    "INSERT INTO t VALUES(21); -- done\n ;",
    "INSERT INTO t VALUES(21); -- next\n ; DELETE FROM t WHERE x=21",
  };
  for (int more = 0; more <= 1; ++more) {
    Error err = {0};
    preparations = 0;
    tail_id = bsq_request(5000);
    uint32_t rc = bsq_exec_request(tail_id, h, TEXT(scripts[more]), OUT(err));
    assert(rc == (more ? SQLITE_INTERRUPT : SQLITE_OK));
    assert(bsq_error_code(OUT(err)) == rc && bsq_release(tail_id));
    tail_id = 0;
    scalar(reader, "SELECT count(*) FROM t WHERE x=21", more + 1);
  }
  assert(bsq_step(other, OUT(cleanup)) == SQLITE_ROW && read_integer(other, 0) == 2);
  assert(!bsq_finalize(other, OUT(cleanup)));
}

typedef struct {
  uint64_t id;
  int veto;
} Commit;

static int cancel_commit(void *arg) {
  Commit *hook = arg;
  assert(bsq_cancel(hook->id));
  return hook->veto;
}

// Straight-line bytecode leaves a progress callback pending at VM halt.
// Cancellation in the commit hook must not turn a durable write into failure.
static void final_progress(uint64_t h, uint64_t reader) {
  char schema[4096] = "CREATE TABLE wide(", insert[2048] = "INSERT INTO wide VALUES(";
  for (int i = 0; i < 600; ++i) {
    char column[16];
    snprintf(column, sizeof column, "c%d%s", i, i == 599 ? ")" : ",");
    strcat(schema, column);
    strcat(insert, i == 599 ? "1)" : "1,");
  }
  run(h, schema);
  sqlite3 *db = (sqlite3 *)(uintptr_t)h;
  for (int veto = 0; veto <= 1; ++veto) {
    Commit hook = {bsq_request(5000), veto};
    Error err = {0}, cleanup = {0};
    uint64_t st = bsq_prepare_request(hook.id, h, TEXT(insert), OUT(err));
    assert(st);
    sqlite3_commit_hook(db, cancel_commit, &hook);
    uint32_t rc = bsq_step_request(hook.id, st, OUT(err));
    assert(sqlite3_commit_hook(db, NULL, NULL) == &hook);
    assert(sqlite3_stmt_status(statement(st)->vm, SQLITE_STMTSTATUS_VM_STEP, 0) > 512);
    if (veto) {
      assert(rc == SQLITE_CONSTRAINT_COMMITHOOK);
      assert(bsq_error_code(OUT(err)) == SQLITE_CONSTRAINT_COMMITHOOK);
      assert(bsq_finalize(st, OUT(cleanup)) == SQLITE_CONSTRAINT_COMMITHOOK);
    } else {
      assert(rc == SQLITE_DONE);
      assert(!bsq_finalize(st, OUT(cleanup)));
    }
    assert(bsq_exec_request(hook.id, h, TEXT("DELETE FROM wide"), OUT(err)) == SQLITE_INTERRUPT);
    assert(bsq_release(hook.id));
    scalar(reader, "SELECT count(*) FROM wide", 1);
  }
}

static int cancel_row(unsigned event, void *arg, void *stmt, void *unused) {
  (void)event;
  (void)stmt;
  (void)unused;
  assert(bsq_cancel(*(uint64_t *)arg));
  return 0;
}

// Journal mode has already changed when SQLite publishes its result.
// A signal from that row must leave the result observable to the owner.
static void journal_mode_result(void) {
  Error err = {0};
  uint64_t h = bsq_open_options(TEXT("mode.db"), BSQ_CREATE, 0, 2, 1, 5000, OUT(err));
  assert(h);
  sqlite3 *db = (sqlite3 *)(uintptr_t)h;
  uint64_t id = bsq_request(5000);
  uint64_t st = bsq_prepare_request(id, h, TEXT("PRAGMA journal_mode=WAL"), OUT(err));
  assert(st && !sqlite3_trace_v2(db, SQLITE_TRACE_ROW, cancel_row, &id));
  assert(bsq_step_request(id, st, OUT(err)) == SQLITE_ROW);
  assert(!sqlite3_trace_v2(db, 0, NULL, NULL));
  assert(!strcmp((const char *)sqlite3_column_text(statement(st)->vm, 0), "wal"));
  assert(bsq_step_request(id, st, OUT(err)) == SQLITE_DONE);
  assert(!bsq_finalize(st, OUT(err)));
  assert(bsq_exec_request(id, h, TEXT("SELECT 1"), OUT(err)) == SQLITE_INTERRUPT);
  assert(bsq_release(id));
  scalar(h, "SELECT journal_mode='wal' FROM pragma_journal_mode", 1);
  assert(!bsq_close(h, OUT(err)));
}

// SQLite applies busy_timeout during prepare, before it returns a row. A
// caller that gets an error has not yet installed its own restore action.
static void cancelled_timeout(uint64_t h) {
  sqlite3 *db = (sqlite3 *)(uintptr_t)h;
  run(h, "PRAGMA busy_timeout=50");
  Error err = {0};
  uint64_t id = bsq_request(5000);
  assert(!sqlite3_trace_v2(db, SQLITE_TRACE_ROW, cancel_row, &id));
  assert(bsq_exec_request(id, h, TEXT("PRAGMA busy_timeout=0"), OUT(err)) == SQLITE_INTERRUPT);
  assert(!sqlite3_trace_v2(db, 0, NULL, NULL));
  assert(bsq_error_code(OUT(err)) == SQLITE_INTERRUPT);
  assert(bsq_release(id));
  scalar(h, "PRAGMA busy_timeout", 50);

  // Readback alone misses a disabled busy handler. Use the connection
  // directly so a fresh request cannot install a replacement for us.
  Error busy = {0};
  double start = seconds();
  assert(bsq_exec(h, TEXT("BEGIN IMMEDIATE"), OUT(busy)) == SQLITE_BUSY);
  double elapsed = seconds() - start;
  assert(elapsed >= .045 && elapsed < .5);
}

static int cancel_pragma(void *arg, int action, const char *name, const char *value,
                         const char *schema, const char *source) {
  (void)name;
  (void)schema;
  (void)source;
  if (action == SQLITE_PRAGMA && value) assert(bsq_cancel(*(uint64_t *)arg));
  return SQLITE_OK; // Allow SQLite to apply the setting while preparing.
}

static void cancelled_prepare(uint64_t h) {
  sqlite3 *db = (sqlite3 *)(uintptr_t)h;
  run(h, "PRAGMA busy_timeout=2300; PRAGMA foreign_keys=ON; PRAGMA wal_autocheckpoint=900;"
         "ATTACH 'aux.db' AS aux; PRAGMA aux.synchronous=EXTRA");
  const struct { const char *assign, *query; int original; } cases[] = {
    {"PRAGMA busy_timeout=0", "PRAGMA busy_timeout", 2300},
    {"PRAGMA foreign_keys=OFF", "PRAGMA foreign_keys", 1},
    {"PRAGMA synchronous=NORMAL", "PRAGMA synchronous", 2},
    {"PRAGMA aux.synchronous(FULL)", "PRAGMA aux.synchronous", 3},
    {"PRAGMA query_only=ON", "PRAGMA query_only", 0},
    {"PRAGMA cache_size=5", "PRAGMA cache_size", -8192},
    {"PRAGMA defer_foreign_keys=ON", "PRAGMA defer_foreign_keys", 0},
    {"PRAGMA wal_autocheckpoint=0", "PRAGMA wal_autocheckpoint", 900},
  };
  for (size_t i = 0; i < sizeof cases / sizeof *cases; ++i) {
    for (int prepared = 0; prepared <= 1; ++prepared) {
      Error err = {0};
      uint64_t id = bsq_request(5000);
      assert(!sqlite3_set_authorizer(db, cancel_pragma, &id));
      if (prepared) assert(!bsq_prepare_request(id, h, TEXT(cases[i].assign), OUT(err)));
      else assert(bsq_exec_request(id, h, TEXT(cases[i].assign), OUT(err)) == SQLITE_INTERRUPT);
      assert(!sqlite3_set_authorizer(db, NULL, NULL));
      assert(bsq_error_code(OUT(err)) == SQLITE_INTERRUPT);
      assert(bsq_release(id));
      scalar(h, cases[i].query, cases[i].original);
    }
  }
  run(h, "DETACH aux");
}

static int wal_syncs;
static int observe_sync(sqlite3_file *file, int flags) {
  ++wal_syncs;
  return original_io->xSync(file, flags);
}

// PRAGMA synchronous reads a schema field. A real commit also checks
// whether the pager was restored after prepare changed its sync flags.
static void check_sync(uint64_t h, int full) {
  sqlite3_file *wal = NULL;
  assert(!sqlite3_file_control((sqlite3 *)(uintptr_t)h, "main", SQLITE_FCNTL_JOURNAL_POINTER, &wal));
  assert(wal);
  original_io = wal->pMethods;
  sqlite3_io_methods observed = *original_io;
  observed.xSync = observe_sync;
  wal->pMethods = &observed;
  wal_syncs = 0;
  run(h, "INSERT INTO durability VALUES(1)");
  wal->pMethods = original_io;
  assert((wal_syncs > 0) == full);
}

static void durable_reuse(uint64_t h) {
  run(h, "PRAGMA wal_autocheckpoint=0; CREATE TABLE durability(x)");
  for (int cancel = 1; cancel >= 0; --cancel) {
    Error err = {0};
    uint64_t id = bsq_request(5000);
    uint64_t st = bsq_prepare_request(id, h, TEXT("PRAGMA synchronous=NORMAL"), OUT(err));
    assert(st);
    scalar(h, "PRAGMA synchronous", 2);
    if (cancel) assert(bsq_cancel(id));
    assert(bsq_step_request(id, st, OUT(err)) == (cancel ? SQLITE_INTERRUPT : SQLITE_DONE));
    assert(!bsq_finalize(st, OUT(err)) && bsq_release(id));
    check_sync(h, cancel);
  }
  run(h, "PRAGMA synchronous=FULL");
}

// Merely restoring the flag leaves SQLite's pending constraint counts
// cleared. The next COMMIT must still reject the original violation.
static void deferred_setting(uint64_t h) {
  sqlite3 *db = (sqlite3 *)(uintptr_t)h;
  run(h, "CREATE TABLE immediate(x REFERENCES parent(x))");
  for (int defer = 0; defer <= 1; ++defer) {
    run(h, defer ? "BEGIN; PRAGMA defer_foreign_keys=ON; INSERT INTO immediate VALUES(3)"
                 : "BEGIN; INSERT INTO child VALUES(3)");
    Error err = {0}, commit = {0};
    uint64_t id = bsq_request(5000);
    assert(!sqlite3_set_authorizer(db, cancel_pragma, &id));
    assert(bsq_exec_request(id, h, TEXT("PRAGMA defer_foreign_keys=OFF"), OUT(err)) == SQLITE_INTERRUPT);
    assert(!sqlite3_set_authorizer(db, NULL, NULL) && bsq_release(id));
    scalar(h, "PRAGMA defer_foreign_keys", defer);
    assert(bsq_exec(h, TEXT("COMMIT"), OUT(commit)) == SQLITE_CONSTRAINT_FOREIGNKEY);
    run(h, "ROLLBACK");
  }
}

static void irreversible_prepare(uint64_t h) {
  run(h, "CREATE TEMP TABLE scratch(x); INSERT INTO scratch VALUES(3)");
  uint64_t id = bsq_request(5000);
  Error err = {0};
  assert(bsq_exec_request(id, h, TEXT("PRAGMA temp_store=MEMORY"), OUT(err)) == SQLITE_AUTH);
  assert(bsq_error_code(OUT(err)) == SQLITE_AUTH && bsq_release(id));
  scalar(h, "SELECT x FROM temp.scratch", 3);
  run(h, "DROP TABLE temp.scratch");
}

// No callback here. Cancellation happens only after we own a valid statement.
static void cancel_after_prepare(uint64_t h) {
  for (int fk = 0; fk <= 1; ++fk) {
    for (int cancel = 1; cancel >= 0; --cancel) {
      run(h, "PRAGMA busy_timeout=2300; PRAGMA foreign_keys=ON");
      Error prepare = {0}, step = {0}, cleanup = {0};
      uint64_t id = bsq_request(5000);
      const char *sql = fk ? "PRAGMA foreign_keys=OFF" : "PRAGMA busy_timeout=0";
      uint64_t st = bsq_prepare_request(id, h, TEXT(sql), OUT(prepare));
      assert(st);
      scalar(h, "PRAGMA busy_timeout", 2300);
      scalar(h, "PRAGMA foreign_keys", 1);
      if (cancel) assert(bsq_cancel(id));
      uint32_t rc = bsq_step_request(id, st, OUT(step));
      if (cancel) {
        assert(rc == SQLITE_INTERRUPT);
        assert(bsq_error_code(OUT(step)) == SQLITE_INTERRUPT);
      } else {
        if (!fk) {
          assert(rc == SQLITE_ROW && read_integer(st, 0) == 0);
          rc = bsq_step_request(id, st, OUT(step));
        }
        assert(rc == SQLITE_DONE);
      }
      assert(!bsq_finalize(st, OUT(cleanup)));
      assert(bsq_release(id));
      scalar(h, "PRAGMA busy_timeout", cancel || fk ? 2300 : 0);
      scalar(h, "PRAGMA foreign_keys", cancel || !fk);
    }
  }
}

// Recompilation has already installed the new value when the row arrives.
static void cancel_prepared_row(uint64_t h) {
  sqlite3 *db = (sqlite3 *)(uintptr_t)h;
  run(h, "PRAGMA busy_timeout=2300");
  Error err = {0}, cleanup = {0};
  uint64_t id = bsq_request(5000);
  uint64_t st = bsq_prepare_request(id, h, TEXT("PRAGMA busy_timeout=0"), OUT(err));
  assert(st);
  assert(!sqlite3_trace_v2(db, SQLITE_TRACE_ROW, cancel_row, &id));
  assert(bsq_step_request(id, st, OUT(err)) == SQLITE_INTERRUPT);
  assert(!sqlite3_trace_v2(db, 0, NULL, NULL));
  assert(bsq_error_code(OUT(err)) == SQLITE_INTERRUPT);
  assert(!bsq_finalize(st, OUT(cleanup)));
  assert(bsq_release(id));
  scalar(h, "PRAGMA busy_timeout", 2300);
}

// Once the caller has received the new timeout, a late signal during the
// final step must not report failure with the changed setting still active.
static void completed_pragma(uint64_t h) {
  Error err = {0};
  run(h, "PRAGMA busy_timeout=3700");
  uint64_t id = bsq_request(5000);
  uint64_t st = bsq_prepare_request(id, h, TEXT("/* scoped */ PRAGMA main.busy_timeout(0)"), OUT(err));
  assert(st && bsq_step_request(id, st, OUT(err)) == SQLITE_ROW);
  assert(read_integer(st, 0) == 0);
  assert(bsq_cancel(id));
  assert(bsq_step_request(id, st, OUT(err)) == SQLITE_DONE);
  assert(!sqlite3_stmt_busy(statement(st)->vm));
  assert(!bsq_finalize(st, OUT(err)));
  assert(bsq_release(id));
  scalar(h, "PRAGMA busy_timeout", 0);

  // A PRAGMA with more rows still has work remaining.
  run(h, "CREATE TABLE columns_for_pragma(a,b)");
  id = bsq_request(5000);
  st = bsq_prepare_request(id, h, TEXT("PRAGMA table_info(columns_for_pragma)"), OUT(err));
  assert(st && bsq_step_request(id, st, OUT(err)) == SQLITE_ROW);
  assert(bsq_cancel(id));
  assert(bsq_step_request(id, st, OUT(err)) == SQLITE_INTERRUPT);
  assert(!bsq_finalize(st, OUT(err)));
  assert(bsq_release(id));
}

static void returning(uint64_t h, uint64_t reader) {
  sqlite3 *db = (sqlite3 *)(uintptr_t)h;
  uint64_t id = bsq_request(5000);
  Error err = {0};
  assert(!sqlite3_trace_v2(db, SQLITE_TRACE_ROW, cancel_row, &id));
  const char *sql = "INSERT INTO t VALUES(11),(12) RETURNING x";
  assert(bsq_exec_request(id, h, TEXT(sql), OUT(err)) == SQLITE_INTERRUPT);
  assert(!sqlite3_trace_v2(db, 0, NULL, NULL));
  assert(bsq_error_code(OUT(err)) == SQLITE_INTERRUPT);
  assert(bsq_release(id));
  scalar(reader, "SELECT count(*) FROM t WHERE x IN (11,12)", 0);

  // Cancellation between calls must settle a pending write before cleanup.
  // A paused reader on the same connection must not inherit an interrupt.
  Error step = {0}, cleanup = {0};
  uint64_t other = bsq_prepare(h, TEXT("SELECT 1 AS x UNION ALL SELECT 2 ORDER BY x"), OUT(step));
  assert(other && bsq_step(other, OUT(step)) == SQLITE_ROW);
  id = bsq_request(5000);
  uint64_t st = bsq_prepare_request(id, h, TEXT("INSERT INTO t VALUES(13) RETURNING x"), OUT(step));
  assert(st && bsq_step_request(id, st, OUT(step)) == SQLITE_ROW);
  assert(bsq_cancel(id));
  assert(bsq_step_request(id, st, OUT(step)) == SQLITE_INTERRUPT);
  assert(bsq_error_code(OUT(step)) == SQLITE_INTERRUPT);
  assert(bsq_finalize(st, OUT(cleanup)) == SQLITE_INTERRUPT);
  assert(bsq_release(id));
  assert(bsq_step(other, OUT(cleanup)) == SQLITE_ROW && read_integer(other, 0) == 2);
  assert(!bsq_finalize(other, OUT(cleanup)));
  scalar(reader, "SELECT count(*) FROM t WHERE x=13", 0);
  run(h, "BEGIN IMMEDIATE; ROLLBACK");
}

static void expired_between_calls(uint64_t h) {
  Error err = {0};
  uint64_t id = bsq_request(40);
  uint64_t st = bsq_prepare_request(id, h, TEXT("SELECT 1 UNION ALL SELECT 2"), OUT(err));
  assert(st && bsq_step_request(id, st, OUT(err)) == SQLITE_ROW);
  sqlite3_sleep(60);
  // Neither a second step nor a late explicit signal can restart the budget
  // or change the cause of an already expired request.
  assert(bsq_cancel(id));
  assert(bsq_step_request(id, st, OUT(err)) == DEADLINE_CODE);
  assert(bsq_error_code(OUT(err)) == DEADLINE_CODE);
  assert(!bsq_finalize(st, OUT(err)));
  assert(bsq_release(id));
}

static void late(uint64_t h) {
  // Delay the previous signal until a new borrower is executing on the same db.
  assert(!sqlite3_create_function((sqlite3 *)(uintptr_t)h, "mark", 0, SQLITE_UTF8, NULL, wait_for_signal, NULL, NULL));
  Signal old = {.id = bsq_request(5000)};
  Error err = {0};
  assert(!bsq_exec_request(old.id, h, TEXT("INSERT INTO t VALUES(7)"), OUT(err)));
  uint64_t next = bsq_request(5000);
  pthread_t thread = schedule(&old);
  uint64_t st = bsq_prepare_request(next, h, TEXT(
      "WITH RECURSIVE c(x) AS (SELECT mark() UNION ALL SELECT x+1 FROM c WHERE x<100000) SELECT sum(x) FROM c"), OUT(err));
  assert(st && bsq_step_request(next, st, OUT(err)) == SQLITE_ROW);
  assert(!pthread_join(thread, NULL));
  assert(read_integer(st, 0) == 5000050000LL);
  assert(!bsq_finalize(st, OUT(err)));
  assert(bsq_release(old.id));
  assert(!bsq_cancel(old.id));
  assert(!bsq_exec_request(next, h, TEXT("BEGIN IMMEDIATE; INSERT INTO t VALUES(8); COMMIT"), OUT(err)));
  assert(bsq_release(next));
  scalar(h, "SELECT sum(x) FROM t", 15);
}

static void *cancel_released(void *arg) {
  drives_clock = 1;
  assert(!bsq_cancel(*(uint64_t *)arg));
  atomic_store(&delivered, 1);
  return NULL;
}

static void stale(uint64_t h) {
  // Start cancellation while the ID is live. Empty the registry, then
  // resume the signaller inside the next borrower's first statement.
  sqlite3 *db = (sqlite3 *)(uintptr_t)h;
  Error err = {0};
  uint64_t old = bsq_request(5000);
  assert(old && !bsq_exec_request(old, h, TEXT("SELECT 1"), OUT(err)));
  pause_signaller();
  pthread_t thread;
  assert(!pthread_create(&thread, NULL, cancel_released, &old));
  while (!atomic_load(&sampled_cancel)) sched_yield();
  assert(bsq_release(old));
  uint64_t next = bsq_request(5000);
  assert(next && !bsq_cancel(old));
  assert(!sqlite3_trace_v2(db, SQLITE_TRACE_PROFILE, publish_cancel, NULL));
  assert(!bsq_exec_request(next, h, TEXT("BEGIN IMMEDIATE"), OUT(err)));
  assert(!pthread_join(thread, NULL));
  assert(!sqlite3_trace_v2(db, 0, NULL, NULL));
  assert(!bsq_exec_request(next, h, TEXT("ROLLBACK"), OUT(err)));
  assert(bsq_release(next));
  read_clock = clock_gettime;
}

int main(void) {
  drives_clock = 1;
  alarm(30);
  int commands[2], ready[2], status;
  assert(!pipe(commands) && !pipe(ready));
  pid_t child = fork();
  assert(child >= 0);
  if (!child) {
    close(commands[1]);
    close(ready[0]);
    alarm(30);
    writer(commands[0], ready[1]);
  }
  close(commands[0]);
  close(ready[1]);
  first_requests();
  timer_failure();
  Error err = {0};
  uint64_t h = bsq_open(TEXT("test.db"), BSQ_CREATE, OUT(err));
  assert(h);
  before_dispatch(h);
  setup_wait();
  compile_cancel(h);
  scans(h);
  expired_between_calls(h);
  run(h, "PRAGMA wal_autocheckpoint=0; CREATE TABLE pages(x);"
         "WITH RECURSIVE c(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM c WHERE x<768)"
         " INSERT INTO pages SELECT zeroblob(3000) FROM c");
  char byte;
  assert(write(commands[1], "!", 1) == 1 && read(ready[0], &byte, 1) == 1);
  contention(h);
  cancelled_timeout(h);
  late_publication(h);
  busy_progress(h);
  checkpoint(h);
  assert(write(commands[1], "!", 1) == 1);
  assert(waitpid(child, &status, 0) == child && WIFEXITED(status) && !WEXITSTATUS(status));
  close(commands[1]);
  close(ready[0]);
  optimized_count(h);
  autocheckpoint(h, SQLITE_INTERRUPT);
  autocheckpoint(h, 0);
  cancellation_cutoff(h);
  late(h);
  stale(h);
  snapshot_progress(h);
  deferred_progress(h);
  reprepare_progress(h);
  journal_mode_result();
  uint64_t reader = bsq_open(TEXT("test.db"), BSQ_LIVE_RO, OUT(err));
  assert(reader);
  committed(h, reader);
  interrupted_tail(h, reader);
  final_progress(h, reader);
  cancelled_prepare(h);
  durable_reuse(h);
  deferred_setting(h);
  irreversible_prepare(h);
  cancel_after_prepare(h);
  cancel_prepared_row(h);
  completed_pragma(h);
  returning(h, reader);
  assert(!bsq_close(reader, OUT(err)));
  assert(!bsq_close(h, OUT(err)));
  for (int i = 0; i < 100; ++i) {
    h = bsq_open(TEXT("test.db"), BSQ_CREATE, OUT(err));
    Signal old = {.id = bsq_request(5000)};
    assert(h && !bsq_exec_request(old.id, h, TEXT("SELECT 1"), OUT(err)));
    pthread_t thread = schedule(&old);
    atomic_store(&entered, 1);
    assert(!bsq_close(h, OUT(err)));
    assert(!pthread_join(thread, NULL));
    assert(bsq_release(old.id) && !bsq_cancel(old.id));
  }
  puts("F6 dispatch, CPU, lock cutoffs, checkpoint, commit, RETURNING, rollback, reuse and 100 close races passed");
  return 0;
}
