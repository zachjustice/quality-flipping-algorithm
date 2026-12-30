// Checked handles for callers outside Blood. db_flat.c trusts its raw pointers.
// Here a handle is a number that is looked up and never dereferenced, so a
// wrong, closed or concurrently used one is refused before SQLite sees it.
//
// A handle holds a slot index, the slot's generation and its kind. Generations
// only grow, so no number is ever issued twice. A slot's id says who may touch
// the rest of it:
//   0            free
//   handle       live and idle
//   handle|BUSY  one call is inside (connections only)
// A call on a statement marks its connection, which covers all of the
// connection's statements. Every mark is set and cleared within one call into
// this file, so a Blood trap can never leave a connection marked.
#include <pthread.h>
#include <stdatomic.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <time.h>
#include "../../vendor/sqlite/sqlite3.h"
#include "db_flat.h"

#define BSQ_BAD_HANDLE BSQ_WRAPPER(1013) // never issued, already ended, or of the other kind
#define BSQ_IN_USE BSQ_WRAPPER(1014)     // another call is inside this connection
#define BSQ_SHUT_DOWN BSQ_WRAPPER(1015)

#define BUSY (UINT64_C(1) << 63)
#define STATEMENT (UINT64_C(1) << 62)
enum { PAGE_BITS = 8, PAGE_SLOTS = 1 << PAGE_BITS, PAGES = 1024, INDEX_BITS = 18 };
#define GENERATIONS (UINT64_C(1) << (62 - INDEX_BITS))
_Static_assert(PAGE_SLOTS * PAGES == 1 << INDEX_BITS, "every index has a slot");

typedef struct Slot {
  _Atomic uint64_t id;
  _Atomic uint64_t owner; // a statement's connection handle, fixed while id is live
  // Guarded by the mark on the connection.
  uint64_t raw;
  struct Slot *children;      // a connection's statements
  struct Slot *next, **link;  // siblings, or the free list
  // Guarded by table_lock.
  uint64_t generation;
  uint32_t index;
} Slot;

// Pages are published once and kept, so a stale handle always finds its slot.
static _Atomic(Slot *) pages[PAGES];
static pthread_mutex_t table_lock = PTHREAD_MUTEX_INITIALIZER;
static Slot *free_slots;
static uint32_t used_slots;
static unsigned opening;
static atomic_int closing; // set once, by shutdown

typedef struct { uint8_t *data; size_t len; } ErrorOut;

static uint32_t fail(ErrorOut err, uint32_t code, const char *text) {
  memcpy(err.data, &code, sizeof code);
  snprintf((char *)err.data + sizeof code, 512, "%s", text);
  return code;
}

// The getters of db_flat.c report failure only through the buffer, so it is
// required. Zero its code because they leave it alone on success.
static int no_error(ErrorOut err) {
  if (!err.data || err.len < BSQ_ERROR_SIZE) return 0;
  memset(err.data, 0, sizeof(uint32_t) + 1);
  return 1;
}

static Slot *find(uint64_t h) {
  uint32_t i = h & ((1 << INDEX_BITS) - 1);
  Slot *page = atomic_load(&pages[i >> PAGE_BITS]);
  return h && page ? &page[i & (PAGE_SLOTS - 1)] : NULL;
}

static Slot *take_slot(void) {
  pthread_mutex_lock(&table_lock);
  Slot *s = free_slots;
  if (s) {
    free_slots = s->next;
  } else if (used_slots < 1 << INDEX_BITS) {
    Slot *page = atomic_load(&pages[used_slots >> PAGE_BITS]);
    if (!page && (page = calloc(PAGE_SLOTS, sizeof *page)))
      atomic_store(&pages[used_slots >> PAGE_BITS], page);
    if (page) {
      s = &page[used_slots & (PAGE_SLOTS - 1)];
      s->index = used_slots++;
    }
  }
  if (s) ++s->generation; // starts at 1, so a handle is never 0
  pthread_mutex_unlock(&table_lock);
  return s;
}

static uint64_t publish(Slot *s, uint64_t raw, uint64_t kind, uint64_t owner) {
  uint64_t h = kind | s->generation << INDEX_BITS | s->index;
  s->raw = raw;
  s->children = NULL;
  atomic_store(&s->owner, owner);
  atomic_store(&s->id, h);
  return h;
}

static void free_slot(Slot *s) {
  atomic_store(&s->id, 0);
  pthread_mutex_lock(&table_lock);
  // Retire the slot rather than repeat a number.
  if (s->generation < GENERATIONS - 1) {
    s->next = free_slots;
    free_slots = s;
  }
  pthread_mutex_unlock(&table_lock);
}

static void leave(Slot *c, uint64_t h) { atomic_store(&c->id, h); }

// Never waits. A second caller is a bug in the client, and waiting would hide
// it or deadlock.
static uint32_t enter(uint64_t h, Slot **out, ErrorOut err) {
  Slot *c = h & (BUSY | STATEMENT) ? NULL : find(h);
  uint64_t seen = h;
  if (c && atomic_compare_exchange_strong(&c->id, &seen, h | BUSY)) {
    // Either this sees the flag or shutdown sees the mark.
    if (!atomic_load(&closing)) {
      *out = c;
      return 0;
    }
    leave(c, h);
    return fail(err, BSQ_SHUT_DOWN, "the library was shut down");
  }
  if (c && seen == (h | BUSY)) return fail(err, BSQ_IN_USE, "another call is using this connection");
  return fail(err, BSQ_BAD_HANDLE, "not an open connection");
}

typedef struct { Slot *statement, *connection; uint64_t owner; } Held;

static uint32_t enter_statement(uint64_t h, Held *out, ErrorOut err) {
  Slot *s = h & STATEMENT && !(h & BUSY) ? find(h) : NULL;
  if (s && atomic_load(&s->id) == h) {
    uint64_t owner = atomic_load(&s->owner);
    // Numbers never repeat. If the id still matches, owner belongs to h and
    // not to a later statement in the same slot. Otherwise a stale handle
    // could briefly mark a stranger's connection.
    if (atomic_load(&s->id) == h) {
      Slot *c;
      uint32_t failure = enter(owner, &c, err);
      if (failure == BSQ_IN_USE || failure == BSQ_SHUT_DOWN) return failure;
      if (!failure) {
        if (atomic_load(&s->id) == h) {
          *out = (Held){s, c, owner};
          return 0;
        }
        leave(c, owner);
      }
    }
  }
  return fail(err, BSQ_BAD_HANDLE, "not an open statement");
}

static void unlink_child(Slot *s) {
  *s->link = s->next;
  if (s->next) s->next->link = s->link;
}

// The caller holds the mark. Ends the connection and all of its statements.
static uint32_t close_slot(Slot *c, ErrorOut err) {
  uint32_t rc = bsq_close(c->raw, err.data, err.len);
  while (c->children) {
    Slot *s = c->children;
    unlink_child(s);
    bsq_finalize(s->raw, NULL, 0); // Only frees it. bsq_close has retired it.
    free_slot(s);
  }
  free_slot(c);
  return rc;
}

#define CHECKED_ERROR(err) \
  ErrorOut err = {error, cap}; \
  if (!no_error(err)) return BSQ_BAD_ARG

#define ENTER_CONNECTION(h, c) \
  Slot *c; \
  { uint32_t failure = enter(h, &c, err); if (failure) return failure; }

#define ENTER_STATEMENT(h, held) \
  Held held; \
  { uint32_t failure = enter_statement(h, &held, err); if (failure) return failure; }

uint32_t bsq_h_open(uint64_t request, const uint8_t *path, size_t pn, uint32_t mode, uint32_t wal,
                    uint32_t sync, uint32_t fk, uint32_t busy_ms, uint64_t *out, size_t on,
                    uint8_t *error, size_t cap) {
  CHECKED_ERROR(err);
  if (!out || on != 1) return fail(err, BSQ_BAD_ARG, "expected room for one handle");
  *out = 0;
  // Shutdown waits for opens in progress, which have no handle to mark yet.
  pthread_mutex_lock(&table_lock);
  int stop = atomic_load(&closing);
  if (!stop) ++opening;
  pthread_mutex_unlock(&table_lock);
  if (stop) return fail(err, BSQ_SHUT_DOWN, "the library was shut down");
  uint32_t rc = 0;
  uint64_t raw = request
    ? bsq_open_request(request, path, pn, mode, wal, sync, fk, busy_ms, error, cap)
    : bsq_open_options(path, pn, mode, wal, sync, fk, busy_ms, error, cap);
  if (!raw) {
    rc = bsq_error_code(error, cap);
  } else {
    Slot *c = take_slot();
    if (c) *out = publish(c, raw, 0, 0);
    else {
      bsq_close(raw, NULL, 0);
      rc = fail(err, BSQ_NO_MEMORY, "cannot allocate a handle");
    }
  }
  pthread_mutex_lock(&table_lock);
  --opening;
  pthread_mutex_unlock(&table_lock);
  return rc;
}

uint32_t bsq_h_close(uint64_t h, uint8_t *error, size_t cap) {
  CHECKED_ERROR(err);
  ENTER_CONNECTION(h, c);
  return close_slot(c, err);
}

// Refuses everything but this call and the request calls from now on, for the
// life of the process. Cancels requests until no call is left inside or the
// wait is over. A call without a request ends by itself.
uint32_t bsq_h_shutdown(uint32_t wait_ms, uint8_t *error, size_t cap) {
  CHECKED_ERROR(err);
  pthread_mutex_lock(&table_lock);
  atomic_store(&closing, 1);
  pthread_mutex_unlock(&table_lock);
  struct timespec now;
  if (clock_gettime(CLOCK_MONOTONIC, &now)) return fail(err, BSQ_WRAPPER(1009), "clock unavailable");
  int64_t until = (int64_t)now.tv_sec * 1000 + now.tv_nsec / 1000000 + wait_ms;
  for (;;) {
    bsq_cancel_all();
    // Read this first. An open publishes its handle before it leaves the count.
    pthread_mutex_lock(&table_lock);
    unsigned left = opening;
    uint32_t used = used_slots;
    pthread_mutex_unlock(&table_lock);
    for (uint32_t i = 0; i < used; ++i) {
      Slot *c = &atomic_load(&pages[i >> PAGE_BITS])[i & (PAGE_SLOTS - 1)];
      uint64_t h = atomic_load(&c->id);
      if (!h || h & STATEMENT) continue;
      if (h & BUSY || !atomic_compare_exchange_strong(&c->id, &h, h | BUSY)) {
        ++left;
        continue;
      }
      uint8_t ignored[BSQ_ERROR_SIZE];
      close_slot(c, (ErrorOut){ignored, sizeof ignored});
    }
    if (!left) return 0;
    int late = clock_gettime(CLOCK_MONOTONIC, &now) ||
               (int64_t)now.tv_sec * 1000 + now.tv_nsec / 1000000 >= until;
    if (late) return fail(err, SQLITE_BUSY, "calls are still using a connection");
    nanosleep(&(struct timespec){.tv_nsec = 1000000}, NULL);
  }
}

uint32_t bsq_h_exec(uint64_t request, uint64_t h, const uint8_t *sql, size_t n, uint8_t *error, size_t cap) {
  CHECKED_ERROR(err);
  ENTER_CONNECTION(h, c);
  uint32_t rc = request ? bsq_exec_request(request, c->raw, sql, n, error, cap)
                        : bsq_exec(c->raw, sql, n, error, cap);
  leave(c, h);
  return rc;
}

// in transaction, statements stopped before their end, changes, last rowid
uint32_t bsq_h_state(uint64_t h, int64_t *out, size_t on, uint8_t *error, size_t cap) {
  CHECKED_ERROR(err);
  if (!out || on != 4) return fail(err, BSQ_BAD_ARG, "expected room for four numbers");
  ENTER_CONNECTION(h, c);
  // Counts first. Asking for active statements can end undone writes.
  out[2] = (int64_t)bsq_changes(c->raw);
  out[3] = bsq_last_rowid(c->raw);
  out[0] = bsq_in_transaction(c->raw);
  out[1] = bsq_has_statements(c->raw, 1);
  leave(c, h);
  return 0;
}

uint32_t bsq_h_prepare(uint64_t request, uint64_t h, const uint8_t *sql, size_t n, uint64_t *out, size_t on,
                       uint8_t *error, size_t cap) {
  CHECKED_ERROR(err);
  if (!out || on != 1) return fail(err, BSQ_BAD_ARG, "expected room for one handle");
  *out = 0;
  ENTER_CONNECTION(h, c);
  uint32_t rc = 0;
  uint64_t raw = request ? bsq_prepare_request(request, c->raw, sql, n, error, cap)
                         : bsq_prepare(c->raw, sql, n, error, cap);
  if (!raw) {
    rc = bsq_error_code(error, cap);
  } else {
    Slot *s = take_slot();
    if (s) {
      s->next = c->children;
      s->link = &c->children;
      if (s->next) s->next->link = &s->next;
      c->children = s;
      *out = publish(s, raw, STATEMENT, h);
    } else {
      bsq_finalize(raw, NULL, 0);
      rc = fail(err, BSQ_NO_MEMORY, "cannot allocate a handle");
    }
  }
  leave(c, h);
  return rc;
}

uint32_t bsq_h_finalize(uint64_t h, uint8_t *error, size_t cap) {
  CHECKED_ERROR(err);
  ENTER_STATEMENT(h, held);
  uint32_t rc = bsq_finalize(held.statement->raw, error, cap);
  unlink_child(held.statement);
  free_slot(held.statement);
  leave(held.connection, held.owner);
  return rc;
}

#define STATEMENT_CALL(expr) \
  ENTER_STATEMENT(h, held); \
  uint64_t raw = held.statement->raw; \
  uint32_t rc = (expr); \
  leave(held.connection, held.owner); \
  return rc

uint32_t bsq_h_reset(uint64_t h, uint8_t *error, size_t cap) {
  CHECKED_ERROR(err);
  STATEMENT_CALL(bsq_reset(raw, error, cap));
}

uint32_t bsq_h_clear_bindings(uint64_t h, uint8_t *error, size_t cap) {
  CHECKED_ERROR(err);
  STATEMENT_CALL(bsq_clear_bindings(raw, error, cap));
}

uint32_t bsq_h_step(uint64_t request, uint64_t h, uint8_t *error, size_t cap) {
  CHECKED_ERROR(err);
  STATEMENT_CALL(request ? bsq_step_request(request, raw, error, cap) : bsq_step(raw, error, cap));
}

uint32_t bsq_h_run_write(uint64_t request, uint64_t h, int64_t *out, size_t on, uint8_t *error, size_t cap) {
  CHECKED_ERROR(err);
  STATEMENT_CALL(bsq_run_write(request, raw, 0, out, on, error, cap));
}

uint32_t bsq_h_fetch(uint64_t request, uint64_t h, const uint8_t *args, size_t an, uint32_t max, uint8_t *out,
                     size_t room, int64_t *info, size_t count, uint8_t *error, size_t cap) {
  CHECKED_ERROR(err);
  STATEMENT_CALL(bsq_fetch(request, raw, args, an, max, out, room, info, count, error, cap));
}

uint32_t bsq_h_execute(uint64_t request, uint64_t h, const uint8_t *args, size_t an, int64_t *out, size_t on,
                       uint8_t *error, size_t cap) {
  CHECKED_ERROR(err);
  STATEMENT_CALL(bsq_execute(request, raw, args, an, out, on, error, cap));
}

// parameters, columns
uint32_t bsq_h_shape(uint64_t h, uint32_t *out, size_t on, uint8_t *error, size_t cap) {
  CHECKED_ERROR(err);
  if (!out || on != 2) return fail(err, BSQ_BAD_ARG, "expected room for two numbers");
  STATEMENT_CALL((out[0] = bsq_parameter_count(raw), out[1] = bsq_column_count(raw), 0));
}

static uint32_t bind(uint64_t raw, uint32_t i, uint32_t type, int64_t number, const uint8_t *p, size_t n,
                     ErrorOut err) {
  double real;
  switch (type) {
    case SQLITE_INTEGER: return bsq_bind_i64(raw, i, number, err.data, err.len);
    case SQLITE_FLOAT:
      memcpy(&real, &number, sizeof real);
      return bsq_bind_f64(raw, i, real, err.data, err.len);
    case SQLITE_TEXT: return bsq_bind_text(raw, i, p, n, err.data, err.len);
    case SQLITE_BLOB: return bsq_bind_bytes(raw, i, p, n, err.data, err.len);
    case SQLITE_NULL: return bsq_bind_null(raw, i, err.data, err.len);
  }
  return fail(err, BSQ_BAD_ARG, "unknown storage class");
}

uint32_t bsq_h_bind(uint64_t h, uint32_t i, uint32_t type, int64_t number, const uint8_t *p, size_t n,
                    uint8_t *error, size_t cap) {
  CHECKED_ERROR(err);
  STATEMENT_CALL(bind(raw, i, type, number, p, n, err));
}

static uint32_t column(uint64_t raw, uint32_t c, int64_t *cell, uint8_t *out, size_t room, ErrorOut err) {
  uint32_t type = bsq_column_type(raw, c, err.data, err.len);
  int64_t value = 0;
  double real;
  if (type == SQLITE_INTEGER) {
    value = bsq_column_i64(raw, c, err.data, err.len);
  } else if (type == SQLITE_FLOAT) {
    real = bsq_column_f64(raw, c, err.data, err.len);
    memcpy(&value, &real, sizeof value);
  } else if (type == SQLITE_TEXT || type == SQLITE_BLOB) {
    value = bsq_column_bytes(raw, c, out, room, err.data, err.len);
  }
  uint32_t rc = bsq_error_code(err.data, err.len);
  if (rc) return rc;
  cell[0] = type;
  cell[1] = value;
  return 0;
}

// The storage class, then the integer, the bits of the real or the whole
// length of the text or blob. out gets as many of those bytes as fit.
uint32_t bsq_h_column(uint64_t h, uint32_t c, int64_t *cell, size_t cn, uint8_t *out, size_t room,
                      uint8_t *error, size_t cap) {
  CHECKED_ERROR(err);
  if (!cell || cn != 2) return fail(err, BSQ_BAD_ARG, "expected room for two numbers");
  STATEMENT_CALL(column(raw, c, cell, out, room, err));
}

uint32_t bsq_h_column_name(uint64_t h, uint32_t c, uint64_t *length, size_t ln, uint8_t *out, size_t room,
                           uint8_t *error, size_t cap) {
  CHECKED_ERROR(err);
  if (!length || ln != 1) return fail(err, BSQ_BAD_ARG, "expected room for one length");
  STATEMENT_CALL((*length = bsq_column_name(raw, c, out, room, error, cap), bsq_error_code(error, cap)));
}
