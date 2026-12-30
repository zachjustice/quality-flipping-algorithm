// Exercise a statement as it crosses request boundaries on one connection.
#include <assert.h>
#include "db_flat.c"
#ifdef NDEBUG
#error F7 requires assertions
#endif
#define OUT(e) (e), sizeof(e)
#define SQL(s) (const uint8_t *)(s), sizeof(s)-1
typedef uint8_t Error[BSQ_ERROR_SIZE];

int main(void) {
  Error err = {0};
  uint64_t h = bsq_open(SQL("reuse.db"), BSQ_CREATE, OUT(err));
  assert(h);
  uint64_t first = bsq_request(5000);
  assert(first);
  uint64_t s = bsq_prepare_request(first, h, SQL("SELECT ?1 UNION ALL SELECT ?1; -- two rows"), OUT(err));
  assert(s && !bsq_bind_i64(s, 1, 123, OUT(err)));
  assert(bsq_step_request(first, s, OUT(err)) == SQLITE_ROW);
  assert(bsq_column_i64(s, 0, OUT(err)) == 123 && !bsq_error_code(OUT(err)));
  assert(bsq_cancel(first));
  assert(bsq_step_request(first, s, OUT(err)) == SQLITE_INTERRUPT);
  Error old = {0};
  assert(!bsq_column_i64(s, 0, OUT(old)) && bsq_error_code(OUT(old)) == BSQ_BAD_ARG);
  assert(!bsq_reset(s, OUT(err)));
  assert(bsq_release(first));

  uint64_t second = bsq_request(5000);
  assert(second);
  Error missing = {0};
  assert(bsq_step_request(second, s, OUT(missing)) == BSQ_BAD_SHAPE);
  assert(!bsq_bind_i64(s, 1, 456, OUT(err)));
  for (int i = 0; i < 2; ++i) {
    Error row = {0};
    assert(bsq_step_request(second, s, OUT(row)) == SQLITE_ROW);
    assert(bsq_column_i64(s, 0, OUT(row)) == 456 && !bsq_error_code(OUT(row)));
  }
  assert(bsq_step_request(second, s, OUT(err)) == SQLITE_DONE);
  assert(!bsq_finalize(s, OUT(err)));
  assert(bsq_release(second));
  assert(!bsq_close(h, OUT(err)));
  puts("F7 cancelled row and bound value do not survive reuse");
}
