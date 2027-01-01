#include <assert.h>
#include "db_flat.c"

#ifdef NDEBUG
#error F7 requires assertions
#endif

#define TEXT(s) (const uint8_t *)(s), strlen(s)
#define OUT(e) (e), sizeof(e)
typedef uint8_t Error[BSQ_ERROR_SIZE];

// Disable lookaside and fail precisely the first heap allocation during
// column conversion. No other SQLite thread runs in this process.
static sqlite3_mem_methods original;
static int armed, failed;

static void *fail_malloc(int n) {
  if (armed) {
    armed = 0;
    failed = 1;
    return NULL;
  }
  return original.xMalloc(n);
}

static void conversion_failure(uint64_t h) {
  Error err = {0}, conversion = {0}, cleanup = {0};
  uint64_t empty = bsq_prepare(h, TEXT("SELECT x''"), OUT(err));
  assert(empty && bsq_step(empty, OUT(err)) == SQLITE_ROW);
  uint64_t st = bsq_prepare(h, TEXT("SELECT 123456789"), OUT(err));
  assert(st && bsq_step(st, OUT(err)) == SQLITE_ROW);
  uint8_t data[16];
  armed = 1;
  assert(bsq_column_bytes(st, 0, OUT(data), OUT(conversion)) == 0);
  assert(failed && bsq_error_code(OUT(conversion)) == SQLITE_NOMEM);
  // The connection still holds another statement's allocation failure.
  Error blob = {0};
  assert(bsq_column_bytes(empty, 0, OUT(data), OUT(blob)) == 0);
  assert(!bsq_error_code(OUT(blob)));
  assert(!bsq_finalize(empty, OUT(err)));
  assert(bsq_reset(st, OUT(cleanup)) == SQLITE_NOMEM);
  assert(bsq_step(st, OUT(err)) == SQLITE_ROW);
  assert(bsq_column_bytes(st, 0, OUT(data), OUT(err)) == 9);
  assert(!bsq_error_code(OUT(err)) && !memcmp(data, "123456789", 9));
  assert(!bsq_finalize(st, OUT(err)));
}

// zeroblob(300) is a length until the first read allocates its bytes. A
// failure there must not look like an empty or a zero-filled value.
// random() keeps SQLite from expanding it as a constant during the step.
static void blob_expansion_failure(uint64_t h) {
  Error err = {0}, expansion = {0};
  uint64_t st = bsq_prepare(h, TEXT("SELECT zeroblob(300 + random() * 0)"), OUT(err));
  assert(st && bsq_step(st, OUT(err)) == SQLITE_ROW);
  uint8_t data[300];
  memset(data, 7, sizeof data);
  failed = 0;
  armed = 1;
  assert(bsq_column_bytes(st, 0, OUT(data), OUT(expansion)) == 0);
  assert(failed && bsq_error_code(OUT(expansion)) == SQLITE_NOMEM && data[0] == 7);
  assert(bsq_reset(st, OUT(err)) == SQLITE_NOMEM);
  Error retry = {0};
  assert(bsq_step(st, OUT(retry)) == SQLITE_ROW);
  assert(bsq_column_bytes(st, 0, OUT(data), OUT(retry)) == 300);
  assert(!bsq_error_code(OUT(retry)) && !data[0] && !data[299]);
  assert(!bsq_finalize(st, OUT(retry)));
}

// Bound TEXT is not NUL-terminated, so both parameters need a heap copy to
// become a double. Zero is a plausible value, so the failed read must say so.
static uint64_t real_row(uint64_t h) {
  Error err = {0};
  uint64_t st = bsq_prepare(h, TEXT("SELECT ?1, ?2"), OUT(err));
  assert(st && !bsq_bind_text(st, 1, TEXT("12.5"), OUT(err)));
  assert(!bsq_bind_bytes(st, 2, TEXT("12.5"), OUT(err)));
  assert(bsq_step(st, OUT(err)) == SQLITE_ROW);
  return st;
}

static void fail_real(uint64_t st, uint32_t c) {
  Error err = {0};
  failed = 0;
  armed = 1;
  bsq_column_f64(st, c, OUT(err));
  assert(failed && bsq_error_code(OUT(err)) == SQLITE_NOMEM);
}

static void read_real(uint64_t st, uint32_t c) {
  Error err = {0};
  assert(bsq_column_f64(st, c, OUT(err)) == 12.5 && !bsq_error_code(OUT(err)));
}

static void real_conversion_failure(uint64_t h) {
  Error err = {0};
  uint64_t other = real_row(h);
  for (uint32_t c = 0; c < 2; c++) {
    uint64_t st = real_row(h);
    fail_real(st, c);
    // Neither another statement's failure nor an earlier one on this row
    // makes a good read fail. The earlier one still fails the reset.
    assert(sqlite3_errcode((sqlite3 *)(uintptr_t)h) == SQLITE_NOMEM);
    read_real(other, c);
    read_real(st, c);
    assert(bsq_reset(st, OUT(err)) == SQLITE_NOMEM);
    assert(!bsq_bind_text(st, 1, TEXT("12.5"), OUT(err)));
    assert(!bsq_bind_bytes(st, 2, TEXT("12.5"), OUT(err)));
    assert(bsq_step(st, OUT(err)) == SQLITE_ROW);
    read_real(st, c);
    assert(!bsq_finalize(st, OUT(err)));
  }
  assert(!bsq_finalize(other, OUT(err)));
}

static void invalid_column(uint64_t st, uint32_t c, uint32_t code) {
  Error type = {0}, integer = {0}, real = {0}, bytes = {0};
  uint8_t output = 42;
  bsq_column_type(st, c, OUT(type));
  bsq_column_i64(st, c, OUT(integer));
  bsq_column_f64(st, c, OUT(real));
  bsq_column_bytes(st, c, &output, 1, OUT(bytes));
  assert(bsq_error_code(OUT(type)) == code);
  assert(bsq_error_code(OUT(integer)) == code);
  assert(bsq_error_code(OUT(real)) == code);
  assert(bsq_error_code(OUT(bytes)) == code && output == 42);
}

static void row_state(uint64_t h) {
  Error err = {0}, bad = {0};
  uint64_t id = bsq_request(5000);
  uint64_t st = bsq_prepare_request(id, h, TEXT("SELECT ?3"), OUT(err));
  assert(st && bsq_parameter_count(st) == 3 && bsq_column_count(st) == 1);
  invalid_column(st, 0, 0x800003e9u);
  assert(bsq_bind_null(st, 0, OUT(bad)) == SQLITE_RANGE);
  assert(bsq_bind_i64(st, 4, 0, OUT(bad)) == SQLITE_RANGE);
  assert(bsq_bind_f64(st, UINT32_C(0x80000000), 0, OUT(bad)) == SQLITE_RANGE);
  assert(!bsq_bind_i64(st, 3, 41, OUT(err)));
  assert(bsq_step_request(id, st, OUT(bad)) == 0x800003eau);
  assert(!bsq_bind_null(st, 1, OUT(err)));
  assert(!bsq_bind_null(st, 2, OUT(err)));
  assert(bsq_step_request(id, st, OUT(err)) == SQLITE_ROW);
  invalid_column(st, 1, SQLITE_RANGE);
  invalid_column(st, UINT32_MAX, SQLITE_RANGE);
  assert(bsq_bind_null(st, 1, OUT(bad)) == 0x800003e9u);
  assert(bsq_clear_bindings(st, OUT(bad)) == 0x800003e9u);
  assert(bsq_column_i64(st, 0, OUT(err)) == 41 && !bsq_error_code(OUT(err)));
  assert(bsq_cancel(id));
  assert(bsq_step_request(id, st, OUT(bad)) == SQLITE_INTERRUPT);
  invalid_column(st, 0, 0x800003e9u);
  assert(bsq_release(id));
  assert(!bsq_reset(st, OUT(err)));
  invalid_column(st, 0, 0x800003e9u);
  assert(!bsq_finalize(st, OUT(err)));
}

static void bind_failures(uint64_t h) {
  Error err = {0}, failure = {0};
  uint64_t st = bsq_prepare(h, TEXT("SELECT ?1"), OUT(err));
  assert(st && !bsq_bind_i64(st, 1, 900, OUT(err)));
  assert(bsq_bind_text(st, 1, NULL, 1, OUT(failure)) == 0x800003e9u);
  assert(bsq_step(st, OUT(failure)) == 0x800003eau);
  assert(!bsq_bind_null(st, 1, OUT(err)));
  assert(bsq_bind_bytes(st, 1, (const uint8_t *)"", (size_t)INT_MAX + 1, OUT(failure)) == 0x800003e9u);
  assert(bsq_step(st, OUT(failure)) == 0x800003eau);
  uint8_t input[128] = {65, 0, 67}, output[128];
  assert(!bsq_bind_bytes(st, 1, OUT(input), OUT(err)));
  sqlite3 *db = (sqlite3 *)(uintptr_t)h;
  int prior = sqlite3_limit(db, SQLITE_LIMIT_LENGTH, 100);
  assert(bsq_bind_bytes(st, 1, OUT(input), OUT(failure)) == SQLITE_TOOBIG);
  sqlite3_limit(db, SQLITE_LIMIT_LENGTH, prior);
  assert(bsq_step(st, OUT(failure)) == 0x800003eau);
  assert(!bsq_bind_text(st, 1, OUT(input), OUT(err)));
  input[2] = 0;
  assert(bsq_step(st, OUT(err)) == SQLITE_ROW);
  assert(bsq_column_bytes(st, 0, OUT(output), OUT(err)) == sizeof input);
  assert(output[0] == 65 && output[1] == 0 && output[2] == 67);
  assert(bsq_step(st, OUT(err)) == SQLITE_DONE);
  invalid_column(st, 0, 0x800003e9u);
  assert(!bsq_finalize(st, OUT(err)));
}

static void reset_after_failure(uint64_t h) {
  Error err = {0}, bad = {0}, reset = {0};
  assert(!bsq_exec(h, TEXT("CREATE TABLE unique_values(x UNIQUE)"), OUT(err)));
  uint64_t st = bsq_prepare(h, TEXT("INSERT INTO unique_values VALUES(?1)"), OUT(err));
  assert(st && !bsq_bind_i64(st, 1, 11, OUT(err)));
  assert(bsq_step(st, OUT(err)) == SQLITE_DONE);
  assert(bsq_step(st, OUT(bad)) == 0x800003e9u);
  assert(!bsq_reset(st, OUT(err)));
  assert(!bsq_bind_i64(st, 1, 11, OUT(err)));
  assert(bsq_step(st, OUT(bad)) == SQLITE_CONSTRAINT_UNIQUE);
  assert(bsq_reset(st, OUT(reset)) == SQLITE_CONSTRAINT_UNIQUE);
  assert(bsq_error_code(OUT(reset)) == SQLITE_CONSTRAINT_UNIQUE);
  assert(bsq_step(st, OUT(bad)) == 0x800003eau);
  assert(!bsq_bind_i64(st, 1, 12, OUT(err)));
  assert(bsq_step(st, OUT(err)) == SQLITE_DONE);
  assert(!bsq_finalize(st, OUT(err)));
}

int main(void) {
  assert(!sqlite3_config(SQLITE_CONFIG_GETMALLOC, &original));
  sqlite3_mem_methods methods = original;
  methods.xMalloc = fail_malloc;
  assert(!sqlite3_config(SQLITE_CONFIG_MALLOC, &methods));
  assert(!sqlite3_config(SQLITE_CONFIG_LOOKASIDE, 0, 0));
  Error err = {0};
  uint64_t h = bsq_open(TEXT("values.db"), BSQ_CREATE, OUT(err));
  assert(h);
  conversion_failure(h);
  blob_expansion_failure(h);
  real_conversion_failure(h);
  row_state(h);
  bind_failures(h);
  reset_after_failure(h);
  assert(!bsq_close(h, OUT(err)));
  puts("F7 checked columns, allocation failure and request row state passed");
}
