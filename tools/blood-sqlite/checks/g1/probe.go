//go:build bloodsqlite && g1probe

package g1

// #include "bsqlite_client.h"
// extern uint32_t bsqlite_v1_probe(uint64_t db, const uint8_t *sql, size_t n, uint8_t *err, size_t cap);
// static uint32_t probe(uint64_t db, const uint8_t *sql, size_t n, uint8_t *err) {
//   if (blood_thread_enter()) return BSQLITE_NO_THREAD;
//   return bsqlite_leave(bsqlite_v1_probe(db, sql, n, err, BSQLITE_ERROR_SIZE), err);
// }
import "C"

// execThenTrap runs sql and then traps in Blood before it can report success.
func execThenTrap(db uint64, sql string) error {
	var e errBuf
	p, n := data([]byte(sql))
	return e.check(C.probe(C.uint64_t(db), (*C.uint8_t)(p), C.size_t(n), e.ptr()))
}
