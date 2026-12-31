// Prototypes db_handle.c shares with db_flat.c. Connections and statements are
// raw pointers here. Every call needs a live handle and exclusive use of its
// connection. Only the request calls may run beside another call.
#ifndef BSQ_DB_FLAT_H
#define BSQ_DB_FLAT_H
#include <stddef.h>
#include <stdint.h>

#define BSQ_WRAPPER_BIT UINT32_C(0x80000000)
#define BSQ_WRAPPER(n) (BSQ_WRAPPER_BIT | (n))
#define BSQ_NO_MEMORY BSQ_WRAPPER(7)  // allocation in this bridge
#define BSQ_BAD_ARG BSQ_WRAPPER(1001) // a null or too long argument, or a mode that does not exist
enum { BSQ_ERROR_SIZE = sizeof(uint32_t) + 512 };

uint32_t bsq_error_code(const uint8_t *data, size_t len);
void bsq_cancel_all(void);
uint64_t bsq_open_options(const uint8_t *path, size_t pn, uint32_t mode, uint32_t wal, uint32_t sync,
                          uint32_t fk, uint32_t busy_ms, uint8_t *error, size_t cap);
uint64_t bsq_open_request(uint64_t id, const uint8_t *path, size_t pn, uint32_t mode, uint32_t wal,
                          uint32_t sync, uint32_t fk, uint32_t busy_ms, uint8_t *error, size_t cap);
uint32_t bsq_close(uint64_t h, uint8_t *error, size_t cap);
uint32_t bsq_in_transaction(uint64_t h);
uint32_t bsq_has_statements(uint64_t h, uint32_t active);
uint64_t bsq_changes(uint64_t h);
int64_t bsq_last_rowid(uint64_t h);
uint32_t bsq_exec(uint64_t h, const uint8_t *sql, size_t n, uint8_t *error, size_t cap);
uint32_t bsq_exec_request(uint64_t id, uint64_t h, const uint8_t *sql, size_t n, uint8_t *error, size_t cap);
uint64_t bsq_prepare(uint64_t h, const uint8_t *sql, size_t n, uint8_t *error, size_t cap);
uint64_t bsq_prepare_request(uint64_t id, uint64_t h, const uint8_t *sql, size_t n, uint8_t *error, size_t cap);
uint32_t bsq_step(uint64_t s, uint8_t *error, size_t cap);
uint32_t bsq_step_request(uint64_t id, uint64_t s, uint8_t *error, size_t cap);
uint32_t bsq_run_write(uint64_t id, uint64_t s, uint32_t consume, int64_t *result, size_t count,
                       uint8_t *error, size_t cap);
uint32_t bsq_reset(uint64_t s, uint8_t *error, size_t cap);
uint32_t bsq_finalize(uint64_t s, uint8_t *error, size_t cap);
uint32_t bsq_parameter_count(uint64_t s);
uint32_t bsq_clear_bindings(uint64_t s, uint8_t *error, size_t cap);
uint32_t bsq_bind_null(uint64_t s, uint32_t i, uint8_t *error, size_t cap);
uint32_t bsq_bind_i64(uint64_t s, uint32_t i, int64_t v, uint8_t *error, size_t cap);
uint32_t bsq_bind_f64(uint64_t s, uint32_t i, double v, uint8_t *error, size_t cap);
uint32_t bsq_bind_text(uint64_t s, uint32_t i, const uint8_t *p, size_t n, uint8_t *error, size_t cap);
uint32_t bsq_bind_bytes(uint64_t s, uint32_t i, const uint8_t *p, size_t n, uint8_t *error, size_t cap);
// Always fails. Leaves the slot unbound like any other failed bind.
uint32_t bsq_bind_unknown(uint64_t s, uint32_t i, uint8_t *error, size_t cap);
uint32_t bsq_column_count(uint64_t s);
uint32_t bsq_column_name(uint64_t s, uint32_t c, uint8_t *out, size_t cap, uint8_t *error, size_t len);
uint32_t bsq_column_type(uint64_t s, uint32_t c, uint8_t *error, size_t cap);
int64_t bsq_column_i64(uint64_t s, uint32_t c, uint8_t *error, size_t cap);
double bsq_column_f64(uint64_t s, uint32_t c, uint8_t *error, size_t cap);
uint32_t bsq_fetch(uint64_t id, uint64_t s, const uint8_t *args, size_t an, uint32_t max, uint8_t *out,
                   size_t room, int64_t *info, size_t count, uint8_t *error, size_t cap);
uint32_t bsq_execute(uint64_t id, uint64_t s, const uint8_t *args, size_t an, int64_t *result, size_t count,
                     uint8_t *error, size_t cap);
uint32_t bsq_column_bytes(uint64_t s, uint32_t c, uint8_t *out, size_t cap, uint8_t *error, size_t len);

#endif
