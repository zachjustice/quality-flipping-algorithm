// What a C or cgo client of the library includes. Call bsqlite_*, not the
// bsqlite_v1_* exports in bsqlite_v1.h. Each wrapper enters the Blood runtime,
// makes one call, reads the trap record and leaves, all on the calling OS
// thread. A Go client may therefore use another thread for every call.
//
// Results
//   BSQLITE_DONE and BSQLITE_ROW are success. Anything else failed, with the
//   same code and a NUL-terminated text of any encoding in err. Below bit 31 it
//   is SQLite's extended code. The text can contain user data.
// After BSQLITE_TRAP the outcome is unknown and the call may have committed.
//   Do not repeat it. Close the connection, which is still possible and rolls
//   back whatever is open. Other connections are unaffected.
// Buffers
//   All are the caller's. Nothing is read or written after the call returns, so
//   inputs can be reused at once and outputs stay valid. err holds
//   BSQLITE_ERROR_SIZE bytes. Buffers written by one call must not overlap.
// Handles
//   One call at a time per connection, counting calls on its statements.
//   A second one fails with BSQLITE_IN_USE and changes nothing. Handles that
//   have ended fail with BSQLITE_BAD_HANDLE forever, no number is used twice.
//   Closing a connection ends its statements. Only bsqlite_request_cancel and
//   bsqlite_shutdown are meant to be called beside a running call.
#ifndef BSQLITE_CLIENT_H
#define BSQLITE_CLIENT_H
#include <stdio.h>
#include <string.h>
#include "bsqlite_v1.h"

#define BSQLITE_REVISION 2u // the library's must be at least this, and below bit 31 (an error)
#define BSQLITE_ERROR_SIZE 516
#define BSQLITE_ROW 100u
#define BSQLITE_DONE 101u
#define BSQLITE_WRAPPER(n) (UINT32_C(0x80000000) + (n))
#define BSQLITE_BAD_ARG BSQLITE_WRAPPER(1001)
#define BSQLITE_DEADLINE BSQLITE_WRAPPER(1010)
#define BSQLITE_BAD_HANDLE BSQLITE_WRAPPER(1013)
#define BSQLITE_IN_USE BSQLITE_WRAPPER(1014)
#define BSQLITE_SHUT_DOWN BSQLITE_WRAPPER(1015)
#define BSQLITE_TRAP BSQLITE_WRAPPER(1016)
#define BSQLITE_NO_THREAD BSQLITE_WRAPPER(1017) // nothing was called

enum { BSQLITE_CREATE, BSQLITE_LIVE_READ_ONLY, BSQLITE_EXISTING, BSQLITE_IMMUTABLE };
enum { BSQLITE_INTEGER = 1, BSQLITE_REAL, BSQLITE_TEXT, BSQLITE_BLOB, BSQLITE_NULL };

static inline uint32_t bsqlite_fail(uint8_t *err, uint32_t code, int trap, const char *text) {
  if (!err) return code;
  memcpy(err, &code, sizeof code);
  if (trap) snprintf((char *)err + 4, BSQLITE_ERROR_SIZE - 4, "Blood trap %d: %s", trap, text);
  else snprintf((char *)err + 4, BSQLITE_ERROR_SIZE - 4, "%s", text);
  return code;
}

// Copy the trap message before leaving. The runtime owns it.
static inline uint32_t bsqlite_leave(uint32_t status, uint8_t *err) {
  int trap = blood_last_trap_code();
  if (trap || !status) {
    const char *text = blood_last_trap_msg();
    status = bsqlite_fail(err, BSQLITE_TRAP, trap, text ? text : "no trap record");
  }
  blood_thread_leave();
  return status;
}

#define BSQLITE_CALL(err, call) \
  if (blood_thread_enter()) return bsqlite_fail(err, BSQLITE_NO_THREAD, 0, "cannot enter the Blood runtime"); \
  return bsqlite_leave(call, err)

static inline uint32_t bsqlite_revision(void) {
  BSQLITE_CALL(NULL, bsqlite_v1_revision());
}

static inline uint32_t bsqlite_sqlite_version(uint8_t *out, size_t room) {
  BSQLITE_CALL(NULL, bsqlite_v1_sqlite_version(out, room));
}

static inline uint32_t bsqlite_request_start(uint32_t timeout_ms, uint64_t *id) {
  BSQLITE_CALL(NULL, bsqlite_v1_request_start(timeout_ms, id, 1));
}

static inline uint32_t bsqlite_request_cancel(uint64_t id) {
  BSQLITE_CALL(NULL, bsqlite_v1_request_cancel(id));
}

static inline uint32_t bsqlite_request_release(uint64_t id) {
  BSQLITE_CALL(NULL, bsqlite_v1_request_release(id));
}

static inline uint32_t bsqlite_open(uint64_t request, const uint8_t *path, size_t n, uint32_t mode, uint32_t wal,
                                    uint32_t synchronous, uint32_t foreign_keys, uint32_t busy_ms, uint64_t *db,
                                    uint8_t *err) {
  BSQLITE_CALL(err, bsqlite_v1_open(request, path, n, mode, wal, synchronous, foreign_keys, busy_ms, db, 1, err,
                                    BSQLITE_ERROR_SIZE));
}

static inline uint32_t bsqlite_close(uint64_t db, uint8_t *err) {
  BSQLITE_CALL(err, bsqlite_v1_close(db, err, BSQLITE_ERROR_SIZE));
}

static inline uint32_t bsqlite_shutdown(uint32_t wait_ms, uint8_t *err) {
  BSQLITE_CALL(err, bsqlite_v1_shutdown(wait_ms, err, BSQLITE_ERROR_SIZE));
}

static inline uint32_t bsqlite_exec(uint64_t request, uint64_t db, const uint8_t *sql, size_t n, uint8_t *err) {
  BSQLITE_CALL(err, bsqlite_v1_exec(request, db, sql, n, err, BSQLITE_ERROR_SIZE));
}

// in transaction, some statement stopped before its end, changes, last rowid
static inline uint32_t bsqlite_state(uint64_t db, int64_t out[4], uint8_t *err) {
  BSQLITE_CALL(err, bsqlite_v1_state(db, out, 4, err, BSQLITE_ERROR_SIZE));
}

static inline uint32_t bsqlite_prepare(uint64_t request, uint64_t db, const uint8_t *sql, size_t n, uint64_t *stmt,
                                       uint8_t *err) {
  BSQLITE_CALL(err, bsqlite_v1_prepare(request, db, sql, n, stmt, 1, err, BSQLITE_ERROR_SIZE));
}

static inline uint32_t bsqlite_finalize(uint64_t stmt, uint8_t *err) {
  BSQLITE_CALL(err, bsqlite_v1_finalize(stmt, err, BSQLITE_ERROR_SIZE));
}

static inline uint32_t bsqlite_reset(uint64_t stmt, uint8_t *err) {
  BSQLITE_CALL(err, bsqlite_v1_reset(stmt, err, BSQLITE_ERROR_SIZE));
}

static inline uint32_t bsqlite_clear_bindings(uint64_t stmt, uint8_t *err) {
  BSQLITE_CALL(err, bsqlite_v1_clear_bindings(stmt, err, BSQLITE_ERROR_SIZE));
}

static inline uint32_t bsqlite_step(uint64_t request, uint64_t stmt, uint8_t *err) {
  BSQLITE_CALL(err, bsqlite_v1_step(request, stmt, err, BSQLITE_ERROR_SIZE));
}

// changes, last rowid
static inline uint32_t bsqlite_run_write(uint64_t request, uint64_t stmt, int64_t out[2], uint8_t *err) {
  BSQLITE_CALL(err, bsqlite_v1_run_write(request, stmt, out, 2, err, BSQLITE_ERROR_SIZE));
}

// Binds the packed arguments of a statement that has not started and returns a
// batch of packed rows, as described at bsqlite_v1_fetch in capi.blood. info is
// rows, bytes, columns, recompilations, can write. Do not mix with
// bsqlite_step while the statement runs.
static inline uint32_t bsqlite_fetch(uint64_t request, uint64_t stmt, const uint8_t *args, size_t n, uint32_t max,
                                     uint8_t *rows, size_t room, int64_t info[5], uint8_t *err) {
  BSQLITE_CALL(err, bsqlite_v1_fetch(request, stmt, args, n, max, rows, room, info, 5, err, BSQLITE_ERROR_SIZE));
}

// The same without rows, to the end of the statement. out is changes, last rowid.
static inline uint32_t bsqlite_execute(uint64_t request, uint64_t stmt, const uint8_t *args, size_t n, int64_t out[2],
                                       uint8_t *err) {
  BSQLITE_CALL(err, bsqlite_v1_execute(request, stmt, args, n, out, 2, err, BSQLITE_ERROR_SIZE));
}

// parameters, columns
static inline uint32_t bsqlite_shape(uint64_t stmt, uint32_t out[2], uint8_t *err) {
  BSQLITE_CALL(err, bsqlite_v1_shape(stmt, out, 2, err, BSQLITE_ERROR_SIZE));
}

// number is an integer or the bits of a double, bytes are text or a blob.
static inline uint32_t bsqlite_bind(uint64_t stmt, uint32_t i, uint32_t storage, int64_t number,
                                    const uint8_t *bytes, size_t n, uint8_t *err) {
  BSQLITE_CALL(err, bsqlite_v1_bind(stmt, i, storage, number, bytes, n, err, BSQLITE_ERROR_SIZE));
}

// cell gets the storage class, then the integer, the bits of the double or the
// whole length of the text or blob, of which bytes gets what fits.
static inline uint32_t bsqlite_column(uint64_t stmt, uint32_t c, int64_t cell[2], uint8_t *bytes, size_t room,
                                      uint8_t *err) {
  BSQLITE_CALL(err, bsqlite_v1_column(stmt, c, cell, 2, bytes, room, err, BSQLITE_ERROR_SIZE));
}

static inline uint32_t bsqlite_column_name(uint64_t stmt, uint32_t c, uint64_t *length, uint8_t *bytes, size_t room,
                                           uint8_t *err) {
  BSQLITE_CALL(err, bsqlite_v1_column_name(stmt, c, length, 1, bytes, room, err, BSQLITE_ERROR_SIZE));
}

#undef BSQLITE_CALL
#endif
