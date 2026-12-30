// The handle table under contention and at its limits. G1.sh builds this with
// ThreadSanitizer and with AddressSanitizer. Go's race detector sees neither
// the C code nor SQLite.
#include <assert.h>
#include <stdatomic.h>

// Lets a test act between two loads of db_handle.c, in place of another thread.
static _Thread_local void (*on_load)(const volatile void *);
static void before_load(const volatile void *p) {
  void (*f)(const volatile void *) = on_load;
  if (f) f(p);
}
#undef atomic_load
#define atomic_load(p) (before_load(p), atomic_load_explicit(p, memory_order_seq_cst))
#include "db_handle.c"
#ifdef NDEBUG
#error G1 requires assertions
#endif
#define OUT(e) (e), sizeof(e)
#define SQL(s) (const uint8_t *)(s), strlen(s)
#define LEN(a) (sizeof(a) / sizeof *(a))
typedef uint8_t Error[BSQ_ERROR_SIZE];

// G1.sh points db_flat.c at these to find what it leaks.
static atomic_int blocks;
void *g1_malloc(size_t n) {
  void *p = malloc(n);
  if (p) atomic_fetch_add(&blocks, 1);
  return p;
}
void *g1_calloc(size_t n, size_t size) {
  void *p = calloc(n, size);
  if (p) atomic_fetch_add(&blocks, 1);
  return p;
}
void g1_free(void *p) {
  if (p) atomic_fetch_sub(&blocks, 1);
  free(p);
}

static uint32_t open_at(const char *path, uint64_t *h, Error err) {
  return bsq_h_open(0, SQL(path), 0, 1, 2, 1, 5000, h, 1, err, BSQ_ERROR_SIZE);
}

static unsigned next(unsigned *seed) {
  *seed = *seed * 1103515245u + 12345u;
  return *seed >> 16 & 0x7fff;
}

// Handles any thread may use or end at any moment. Some are always stale.
static _Atomic uint64_t shared_dbs[4], shared_stmts[16];
static atomic_int stop_abuse;

// Refusals, plus what these particular statements can return.
static void expect_any(uint32_t rc) {
  static const uint32_t allowed[] = {
    0, SQLITE_ROW, SQLITE_DONE, SQLITE_BUSY, SQLITE_RANGE, BSQ_BAD_HANDLE, BSQ_IN_USE, BSQ_SHUT_DOWN,
    BSQ_BAD_ARG, BSQ_WRAPPER(1002), // no row, or not bound
  };
  for (size_t i = 0; i < LEN(allowed); ++i)
    if (rc == allowed[i]) return;
  fprintf(stderr, "unexpected result %#x\n", rc);
  abort();
}

static void *abuse(void *arg) {
  unsigned seed = (unsigned)(uintptr_t)arg;
  char path[32];
  snprintf(path, sizeof path, "abuse%u.db", seed % 2);
  while (!atomic_load(&stop_abuse)) {
    Error err;
    uint64_t h = 0;
    int64_t cell[2], numbers[4];
    uint8_t bytes[8];
    uint64_t db = atomic_load(&shared_dbs[next(&seed) % LEN(shared_dbs)]);
    uint64_t s = atomic_load(&shared_stmts[next(&seed) % LEN(shared_stmts)]);
    switch (next(&seed) % 12) {
      case 0: expect_any(bsq_h_close(db, OUT(err))); break;
      case 1:
        expect_any(open_at(path, &h, err));
        if (h) atomic_store(&shared_dbs[next(&seed) % LEN(shared_dbs)], h); // may leak the old one
        break;
      case 2: case 3:
        expect_any(bsq_h_prepare(0, db, SQL("SELECT 'text', ?1 UNION ALL SELECT 1, 2"), &h, 1, OUT(err)));
        if (h) atomic_store(&shared_stmts[next(&seed) % LEN(shared_stmts)], h);
        break;
      case 4: expect_any(bsq_h_finalize(s, OUT(err))); break;
      case 5: expect_any(bsq_h_reset(s, OUT(err))); break;
      case 6: expect_any(bsq_h_bind(s, 1, SQLITE_TEXT, 0, SQL("bound"), OUT(err))); break;
      case 7: expect_any(bsq_h_column(s, 0, cell, 2, OUT(bytes), OUT(err))); break;
      case 8: expect_any(bsq_h_state(db, numbers, 4, OUT(err))); break;
      case 9: expect_any(bsq_h_exec(0, db, SQL("SELECT 1"), OUT(err))); break;
      default: expect_any(bsq_h_step(0, s, OUT(err))); break;
    }
  }
  return NULL;
}

// Owns its connection alone and must never notice the others, although its
// statements keep moving through slots whose old numbers are in shared_stmts.
static void *owner(void *arg) {
  char path[32];
  snprintf(path, sizeof path, "own%d.db", (int)(uintptr_t)arg);
  Error err;
  uint64_t db, s;
  assert(!open_at(path, &db, err));
  assert(!bsq_h_exec(0, db, SQL("CREATE TABLE t(n); BEGIN"), OUT(err)));
  const int rounds = 1500;
  for (int i = 1; i <= rounds; ++i) {
    int64_t done[2];
    assert(!bsq_h_prepare(0, db, SQL("INSERT INTO t VALUES(?)"), &s, 1, OUT(err)));
    assert(!bsq_h_bind(s, 1, SQLITE_INTEGER, i, NULL, 0, OUT(err)));
    assert(!bsq_h_run_write(0, s, done, 2, OUT(err)));
    assert(done[0] == 1 && done[1] == i);
    assert(!bsq_h_finalize(s, OUT(err)));
    atomic_store(&shared_stmts[i % LEN(shared_stmts)], s); // now stale
  }
  assert(!bsq_h_exec(0, db, SQL("COMMIT"), OUT(err)));
  assert(!bsq_h_prepare(0, db, SQL("SELECT sum(n) FROM t"), &s, 1, OUT(err)));
  assert(bsq_h_step(0, s, OUT(err)) == SQLITE_ROW);
  int64_t cell[2];
  assert(!bsq_h_column(s, 0, cell, 2, NULL, 0, OUT(err)));
  assert(cell[1] == (int64_t)rounds * (rounds + 1) / 2);
  assert(!bsq_h_finalize(s, OUT(err)));
  assert(!bsq_h_close(db, OUT(err)));
  return NULL;
}

// A number is never issued twice, also when a slot's generations run out.
static void limits(void) {
  Error err;
  uint64_t first, last, other;
  assert(open_at(":memory:", &first, err) && !first && !used_slots);
  assert(!open_at("limit.db", &first, err));
  Slot *slot = find(first);
  assert(!bsq_h_close(first, OUT(err)));
  slot->generation = GENERATIONS - 2;
  assert(!open_at("limit.db", &last, err));
  assert(find(last) == slot && slot->generation == GENERATIONS - 1);
  assert(!(last & (BUSY | STATEMENT)));
  assert(bsq_h_close(first, OUT(err)) == BSQ_BAD_HANDLE);
  assert(!bsq_h_close(last, OUT(err)));
  assert(!open_at("limit.db", &other, err));
  assert(find(other) != slot);
  assert(bsq_h_close(last, OUT(err)) == BSQ_BAD_HANDLE);

  // A full table fails the call and keeps nothing open.
  Slot *spare = free_slots;
  uint32_t used = used_slots;
  free_slots = NULL;
  used_slots = 1 << INDEX_BITS;
  uint64_t none = 7;
  assert(bsq_h_prepare(0, other, SQL("SELECT 1"), &none, 1, OUT(err)) == BSQ_NO_MEMORY && !none);
  int64_t before = sqlite3_memory_used();
  assert(before > 0);
  assert(open_at("limit2.db", &none, err) == BSQ_NO_MEMORY && !none);
  assert(sqlite3_memory_used() == before);
  free_slots = spare;
  used_slots = used;
  assert(!bsq_h_close(other, OUT(err)));
}

// Another thread ends a statement while a call is still looking it up.
static uint64_t victim, stranger, reused;
static Slot *victim_slot, *stranger_slot; // found before the hook is on
static int page_loads;

static void end_victim(void) {
  Error err;
  on_load = NULL;
  assert(!bsq_h_finalize(victim, OUT(err)));
}

static void watch_stranger(const volatile void *p) {
  (void)p;
  assert(!(atomic_load_explicit(&stranger_slot->id, memory_order_seq_cst) & BUSY));
}

// The slot moves to the stranger's connection just before owner is read.
static void reuse_before_owner(const volatile void *p) {
  Error err;
  if (p != &victim_slot->owner) return;
  end_victim();
  assert(!bsq_h_prepare(0, stranger, SQL("SELECT 1"), &reused, 1, OUT(err)));
  assert(find(reused) == victim_slot);
  on_load = watch_stranger;
}

// The statement ends after its owner was confirmed, before that is marked.
static void end_before_mark(const volatile void *p) {
  if (p == &pages[0] && ++page_loads == 2) end_victim();
}

static void lookup_races(void) {
  Error err;
  uint64_t db;
  assert(!open_at("lookup.db", &db, err) && !open_at("stranger.db", &stranger, err));
  assert(!bsq_h_prepare(0, db, SQL("SELECT 1"), &victim, 1, OUT(err)));
  victim_slot = find(victim);
  stranger_slot = find(stranger);
  on_load = reuse_before_owner;
  assert(bsq_h_step(0, victim, OUT(err)) == BSQ_BAD_HANDLE && reused);
  on_load = NULL;
  assert(bsq_h_step(0, reused, OUT(err)) == SQLITE_ROW);
  assert(!bsq_h_finalize(reused, OUT(err)));

  assert(!bsq_h_prepare(0, db, SQL("SELECT 1"), &victim, 1, OUT(err)));
  on_load = end_before_mark;
  assert(bsq_h_step(0, victim, OUT(err)) == BSQ_BAD_HANDLE && page_loads == 2);
  on_load = NULL;

  // Once shutdown has begun a call is refused and leaves its handle unmarked.
  atomic_store(&closing, 1);
  assert(bsq_h_exec(0, db, SQL("SELECT 1"), OUT(err)) == BSQ_SHUT_DOWN);
  atomic_store(&closing, 0);
  assert(!bsq_h_close(db, OUT(err)));
  assert(!bsq_h_close(stranger, OUT(err)));
}

int main(void) {
  Error err;
  // Off by default in db_sqlite.c, which would make every count below zero.
  assert(!sqlite3_config(SQLITE_CONFIG_MEMSTATUS, 1));
  limits();
  lookup_races();
  pthread_t threads[10];
  for (uintptr_t i = 0; i < 10; ++i)
    assert(!pthread_create(&threads[i], NULL, i < 6 ? abuse : owner, (void *)(i + 1)));
  for (int i = 6; i < 10; ++i) assert(!pthread_join(threads[i], NULL));

  // Shut down while the abusers still open, use and close connections.
  uint32_t rc = bsq_h_shutdown(30000, OUT(err));
  assert(!rc);
  atomic_store(&stop_abuse, 1);
  for (int i = 0; i < 6; ++i) assert(!pthread_join(threads[i], NULL));
  uint64_t h = 7;
  assert(open_at("late.db", &h, err) == BSQ_SHUT_DOWN && !h);
  for (uint32_t i = 0; i < used_slots; ++i) assert(!atomic_load(&find(1 << INDEX_BITS | i)->id));
  assert(!opening);
  // Every connection, statement and buffer went back to SQLite.
  assert(sqlite3_memory_used() == 0 && !atomic_load(&blocks));
  printf("handle table: %u slots, all free after shutdown\n", used_slots);
}
