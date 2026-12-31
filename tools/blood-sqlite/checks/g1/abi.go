//go:build bloodsqlite

// Package g1 calls the Blood SQLite library through its shipped client header.
// It exists for the tests beside it, since cgo is not allowed in test files.
// G1.sh supplies the include and library paths.
package g1

/*
#cgo LDFLAGS: -lbsqlite_v1
#include <pthread.h>
#include "bsqlite_client.h"
#ifdef __linux__
#include <unistd.h>
#include <sys/syscall.h>
static uint64_t thread_id(void) { return syscall(SYS_gettid); }
#else
static uint64_t thread_id(void) { uint64_t id; pthread_threadid_np(NULL, &id); return id; }
#endif

// The raw export, to pass an error buffer the client header would not.
static uint32_t short_error(uint64_t db, size_t cap) {
  uint8_t err[BSQLITE_ERROR_SIZE];
  if (blood_thread_enter()) return BSQLITE_NO_THREAD;
  return bsqlite_leave(bsqlite_v1_close(db, cap ? err : NULL, cap), NULL);
}

// The raw export, with a result buffer of another size than the client header's.
static uint32_t run_write_room(uint64_t request, uint64_t stmt, int64_t *out, size_t n, uint8_t *err) {
  if (blood_thread_enter()) return BSQLITE_NO_THREAD;
  return bsqlite_leave(bsqlite_v1_run_write(request, stmt, out, n, err, BSQLITE_ERROR_SIZE), err);
}

// Two writable buffers that overlap.
static uint32_t overlap(uint64_t stmt, uint8_t *err) {
  uint8_t both[BSQLITE_ERROR_SIZE] = {0};
  int64_t cell[2];
  if (blood_thread_enter()) return BSQLITE_NO_THREAD;
  return bsqlite_leave(bsqlite_v1_column(stmt, 0, cell, 2, both, 8, both, sizeof both), err);
}
*/
import "C"

import (
	"fmt"
	"math"
	"unsafe"
)

const (
	row       = 100
	done      = 101
	badArg    = 1<<31 + 1001
	badShape  = 1<<31 + 1002
	deadline  = 1<<31 + 1010
	badHandle = 1<<31 + 1013
	inUse     = 1<<31 + 1014
	shutDown  = 1<<31 + 1015
	trapped   = 1<<31 + 1016
)

const (
	create       = C.BSQLITE_CREATE
	liveReadOnly = C.BSQLITE_LIVE_READ_ONLY
	existing     = C.BSQLITE_EXISTING
)

type abiError struct {
	code uint32
	text string
}

func (e *abiError) Error() string { return fmt.Sprintf("code %#x: %s", e.code, e.text) }

type errBuf [C.BSQLITE_ERROR_SIZE]byte

func (b *errBuf) ptr() *C.uint8_t { return (*C.uint8_t)(&b[0]) }

func (b *errBuf) check(status C.uint32_t) error {
	if status == done || status == row {
		return nil
	}
	if code := *(*uint32)(unsafe.Pointer(b)); code != uint32(status) {
		panic(fmt.Sprintf("returned %#x but described %#x", status, code))
	}
	return &abiError{uint32(status), C.GoString((*C.char)(unsafe.Pointer(&b[4])))}
}

func data(b []byte) (*C.uint8_t, C.size_t) {
	return (*C.uint8_t)(unsafe.SliceData(b)), C.size_t(len(b))
}

func threadID() uint64 { return uint64(C.thread_id()) }
func revision() uint32 { return uint32(C.bsqlite_revision()) }

func version() string {
	b := make([]byte, 32)
	p, n := data(b)
	return string(b[:C.bsqlite_sqlite_version(p, n)])
}

func startRequest(ms uint32) uint64 {
	var id C.uint64_t
	if C.bsqlite_request_start(C.uint32_t(ms), &id) != done {
		panic("cannot start a request")
	}
	return uint64(id)
}

func cancelRequest(id uint64) uint32  { return uint32(C.bsqlite_request_cancel(C.uint64_t(id))) }
func releaseRequest(id uint64) uint32 { return uint32(C.bsqlite_request_release(C.uint64_t(id))) }

type options struct {
	mode, wal, sync, fk, busyMS uint32
}

var journal = options{mode: create, wal: 1, sync: 2, fk: 1, busyMS: 5000}

func openDB(request uint64, path []byte, o options) (uint64, error) {
	var e errBuf
	var h C.uint64_t
	p, n := data(path)
	err := e.check(C.bsqlite_open(C.uint64_t(request), p, n, C.uint32_t(o.mode), C.uint32_t(o.wal),
		C.uint32_t(o.sync), C.uint32_t(o.fk), C.uint32_t(o.busyMS), &h, e.ptr()))
	return uint64(h), err
}

func closeDB(db uint64) error {
	var e errBuf
	return e.check(C.bsqlite_close(C.uint64_t(db), e.ptr()))
}

func shutdown(waitMS uint32) error {
	var e errBuf
	return e.check(C.bsqlite_shutdown(C.uint32_t(waitMS), e.ptr()))
}

func execBytes(request, db uint64, sql []byte) error {
	var e errBuf
	p, n := data(sql)
	return e.check(C.bsqlite_exec(C.uint64_t(request), C.uint64_t(db), p, n, e.ptr()))
}

func exec(db uint64, sql string) error { return execBytes(0, db, []byte(sql)) }

type connState struct {
	inTx, active   bool
	changes, rowid int64
}

func state(db uint64) (connState, error) {
	var e errBuf
	var v [4]C.int64_t
	err := e.check(C.bsqlite_state(C.uint64_t(db), &v[0], e.ptr()))
	return connState{v[0] != 0, v[1] != 0, int64(v[2]), int64(v[3])}, err
}

func prepareBytes(request, db uint64, sql []byte) (uint64, error) {
	var e errBuf
	var h C.uint64_t
	p, n := data(sql)
	err := e.check(C.bsqlite_prepare(C.uint64_t(request), C.uint64_t(db), p, n, &h, e.ptr()))
	return uint64(h), err
}

func prepare(db uint64, sql string) (uint64, error) { return prepareBytes(0, db, []byte(sql)) }

func finalize(s uint64) error {
	var e errBuf
	return e.check(C.bsqlite_finalize(C.uint64_t(s), e.ptr()))
}

func reset(s uint64) error {
	var e errBuf
	return e.check(C.bsqlite_reset(C.uint64_t(s), e.ptr()))
}

func clearBindings(s uint64) error {
	var e errBuf
	return e.check(C.bsqlite_clear_bindings(C.uint64_t(s), e.ptr()))
}

// step reports whether there is a row.
func step(request, s uint64) (bool, error) {
	var e errBuf
	status := C.bsqlite_step(C.uint64_t(request), C.uint64_t(s), e.ptr())
	return status == row, e.check(status)
}

func runWrite(request, s uint64) (changes, rowid int64, err error) {
	var e errBuf
	var v [2]C.int64_t
	err = e.check(C.bsqlite_run_write(C.uint64_t(request), C.uint64_t(s), &v[0], e.ptr()))
	return int64(v[0]), int64(v[1]), err
}

// runWriteInto gives the result len(out) numbers of room. nil is a null pointer.
func runWriteInto(request, s uint64, out []int64) error {
	var e errBuf
	return e.check(C.run_write_room(C.uint64_t(request), C.uint64_t(s), (*C.int64_t)(unsafe.SliceData(out)),
		C.size_t(len(out)), e.ptr()))
}

type batch struct{ rows, bytes, columns, recompiled, writes int64 }

// fetch reports whether there may be more rows. args are packed.
func fetch(request, s uint64, args []byte, max uint32, rows []byte) (more bool, info batch, err error) {
	var e errBuf
	var v [5]C.int64_t
	p, n := data(args)
	out, room := data(rows)
	status := C.bsqlite_fetch(C.uint64_t(request), C.uint64_t(s), p, n, C.uint32_t(max), out, room, &v[0], e.ptr())
	return status == row, batch{int64(v[0]), int64(v[1]), int64(v[2]), int64(v[3]), int64(v[4])}, e.check(status)
}

func shape(s uint64) (params, columns uint32, err error) {
	var e errBuf
	var v [2]C.uint32_t
	err = e.check(C.bsqlite_shape(C.uint64_t(s), &v[0], e.ptr()))
	return uint32(v[0]), uint32(v[1]), err
}

func bind(s uint64, i int, v any) error {
	storage, number, bytes := C.BSQLITE_NULL, int64(0), []byte(nil)
	switch v := v.(type) {
	case int:
		storage, number = C.BSQLITE_INTEGER, int64(v)
	case int64:
		storage, number = C.BSQLITE_INTEGER, v
	case float64:
		storage, number = C.BSQLITE_REAL, int64(math.Float64bits(v))
	case string:
		storage, bytes = C.BSQLITE_TEXT, []byte(v)
	case []byte:
		storage, bytes = C.BSQLITE_BLOB, v
	case nil:
	default:
		panic(v)
	}
	return bindAs(s, i, uint32(storage), number, bytes)
}

// bindAs passes any number as the storage class.
func bindAs(s uint64, i int, storage uint32, number int64, bytes []byte) error {
	var e errBuf
	p, n := data(bytes)
	return e.check(C.bsqlite_bind(C.uint64_t(s), C.uint32_t(i), C.uint32_t(storage), C.int64_t(number), p, n, e.ptr()))
}

// readColumn returns the whole length of a text or blob and fills room.
func readColumn(s uint64, c int, room []byte) (storage, number int64, err error) {
	var e errBuf
	var cell [2]C.int64_t
	p, n := data(room)
	err = e.check(C.bsqlite_column(C.uint64_t(s), C.uint32_t(c), &cell[0], p, n, e.ptr()))
	return int64(cell[0]), int64(cell[1]), err
}

func column(s uint64, c int) (any, error) {
	storage, number, err := readColumn(s, c, nil)
	if err != nil {
		return nil, err
	}
	switch storage {
	case C.BSQLITE_INTEGER:
		return number, nil
	case C.BSQLITE_REAL:
		return math.Float64frombits(uint64(number)), nil
	case C.BSQLITE_NULL:
		return nil, nil
	}
	b := make([]byte, number)
	if _, again, err := readColumn(s, c, b); err != nil || again != number {
		return nil, fmt.Errorf("second read: length %d, then %d: %w", number, again, err)
	}
	if storage == C.BSQLITE_TEXT {
		return string(b), nil
	}
	return b, nil
}

func columnName(s uint64, c int, room []byte) (uint64, error) {
	var e errBuf
	var length C.uint64_t
	p, n := data(room)
	err := e.check(C.bsqlite_column_name(C.uint64_t(s), C.uint32_t(c), &length, p, n, e.ptr()))
	return uint64(length), err
}

// The trap probes break the contract on purpose.

func execNullSQL(db uint64) error {
	var e errBuf
	return e.check(C.bsqlite_exec(0, C.uint64_t(db), nil, 1, e.ptr()))
}

func bindNullText(s uint64) error {
	var e errBuf
	return e.check(C.bsqlite_bind(C.uint64_t(s), 1, C.BSQLITE_TEXT, 0, nil, 1, e.ptr()))
}

func openNullPath() (uint64, error) {
	var e errBuf
	var h C.uint64_t
	err := e.check(C.bsqlite_open(0, nil, 1, create, 1, 2, 1, 0, &h, e.ptr()))
	return uint64(h), err
}

func overlappingBuffers(s uint64) error {
	var e errBuf
	return e.check(C.overlap(C.uint64_t(s), e.ptr()))
}

func closeWithErrorRoom(db uint64, n int) uint32 {
	return uint32(C.short_error(C.uint64_t(db), C.size_t(n)))
}
