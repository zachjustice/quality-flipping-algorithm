//go:build bloodsqlite

package bloodsqlite

/*
#cgo LDFLAGS: -lbsqlite_v1
#include "bsqlite_client.h"
#if BSQLITE_REVISION < 2
#error "the driver needs revision 2 of the Blood SQLite library"
#endif

#cgo noescape bsqlite_open
#cgo nocallback bsqlite_open
#cgo noescape bsqlite_close
#cgo nocallback bsqlite_close
#cgo noescape bsqlite_request_start
#cgo nocallback bsqlite_request_start
#cgo nocallback bsqlite_request_cancel
#cgo nocallback bsqlite_request_release
#cgo noescape bsqlite_exec
#cgo nocallback bsqlite_exec
#cgo noescape bsqlite_state
#cgo nocallback bsqlite_state
#cgo noescape bsqlite_prepare
#cgo nocallback bsqlite_prepare
#cgo noescape bsqlite_finalize
#cgo nocallback bsqlite_finalize
#cgo noescape bsqlite_reset
#cgo nocallback bsqlite_reset
#cgo noescape bsqlite_shape
#cgo nocallback bsqlite_shape
#cgo noescape bsqlite_column_name
#cgo nocallback bsqlite_column_name
#cgo noescape bsqlite_fetch
#cgo nocallback bsqlite_fetch
#cgo noescape bsqlite_execute
#cgo nocallback bsqlite_execute
*/
import "C"

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"time"
	"unsafe"
)

// The library's result codes. The other failures are SQLite's extended codes.
const (
	statusRow     = C.BSQLITE_ROW
	statusDone    = C.BSQLITE_DONE
	badArgument   = 1<<31 + 1001
	noStatement   = 1<<31 + 1003
	pastDeadline  = 1<<31 + 1010
	badHandle     = 1<<31 + 1013
	inUse         = 1<<31 + 1014
	shutDown      = 1<<31 + 1015
	trapped       = 1<<31 + 1016
	interrupted   = 9
	abortRollback = 516
)

// Error is a failure reported by SQLite. Its text can contain user data.
type Error struct {
	code int
	text string
}

func (e *Error) Error() string { return fmt.Sprintf("sqlite: %s (%d)", e.text, e.code) }

// Code returns SQLite's extended result code. The low byte is the primary one.
func (e *Error) Code() int { return e.code }

// LibraryError is a failure of the Blood library or a misuse of it. It has no
// Code method, so that it can never be taken for a SQLite result.
type LibraryError struct {
	ID   int
	text string
}

func (e *LibraryError) Error() string { return fmt.Sprintf("blood sqlite: %s (%d)", e.text, e.ID) }

func newError(status uint32, text string) error {
	if status >= 1<<31 {
		return &LibraryError{ID: int(status - 1<<31), text: text}
	}
	return &Error{code: int(status), text: text}
}

// errorText receives the description of a failed call.
type errorText []byte

func newErrorText() errorText { return make(errorText, C.BSQLITE_ERROR_SIZE) }

func (t errorText) ptr() *C.uint8_t { return (*C.uint8_t)(unsafe.SliceData(t)) }

func (t errorText) String() string {
	text, _, _ := bytes.Cut(t[4:], []byte{0})
	return string(text)
}

func pointer(b []byte) (*C.uint8_t, C.size_t) {
	return (*C.uint8_t)(unsafe.SliceData(b)), C.size_t(len(b))
}

func textPointer(s string) (*C.uint8_t, C.size_t) {
	return (*C.uint8_t)(unsafe.StringData(s)), C.size_t(len(s))
}

// LibraryVersion returns the revision of the loaded Blood library and the
// version of the SQLite inside it.
func LibraryVersion() (revision uint32, sqlite string) {
	b := make([]byte, 32)
	p, n := pointer(b)
	return uint32(C.bsqlite_revision()), string(b[:min(int(C.bsqlite_sqlite_version(p, n)), len(b))])
}

// A request lets a context stop library calls and guards connection settings.
type request struct {
	id   C.uint64_t
	stop func() bool
}

func startRequest(ctx context.Context) (request, error) {
	if ctx.Done() == nil {
		return request{}, nil
	}
	return guardedRequest(ctx)
}

func guardedRequest(ctx context.Context) (request, error) {
	if err := ctx.Err(); err != nil {
		return request{}, err
	}
	budget := uint32(math.MaxUint32)
	if deadline, ok := ctx.Deadline(); ok {
		left := time.Until(deadline)
		if left <= 0 {
			return request{}, context.DeadlineExceeded
		}
		// Round up and allow one extra millisecond because the library
		// truncates its start time to whole milliseconds.
		ms := (left-1)/time.Millisecond + 1
		budget = uint32(min(ms+1, math.MaxUint32))
	}
	var id C.uint64_t
	if status := C.bsqlite_request_start(C.uint32_t(budget), &id); status != statusDone {
		return request{}, newError(uint32(status), "cannot start a request")
	}
	// Numbers are never reused, so a cancel that runs after end is harmless.
	return request{id, context.AfterFunc(ctx, func() { C.bsqlite_request_cancel(id) })}, nil
}

// end reports whether the library still knew the request.
func (r request) end() bool {
	if r.id == 0 {
		return false
	}
	r.stop()
	return C.bsqlite_request_release(r.id) == statusDone
}

// check turns the status of a call into an error and notes what it says about
// the connection.
func (c *conn) check(ctx context.Context, status C.uint32_t) error {
	if status == statusDone || status == statusRow {
		return nil
	}
	err := newError(uint32(status), c.text.String())
	switch status {
	case trapped, badHandle, inUse, shutDown:
		// The call may have done its work. Never return driver.ErrBadConn for
		// it, because database/sql would repeat the call.
		c.broken = err
		return err
	case pastDeadline:
		err = context.DeadlineExceeded
		if e := ctx.Err(); e != nil {
			err = e
		}
	case interrupted:
		if e := ctx.Err(); e != nil {
			err = e
		}
	}
	// SQLite rolls the whole transaction back after some failures, among them a
	// cancelled write. A failed script may also have opened one.
	was := c.inTx
	c.noteTransaction()
	c.lost = c.lost || was && !c.inTx
	return err
}

// noteTransaction asks SQLite whether a transaction is open.
func (c *conn) noteTransaction() {
	open, _, err := c.state()
	if err != nil {
		c.broken = err
		return
	}
	c.inTx = open
}

func (c *conn) open(ctx context.Context, o options) error {
	revision := uint32(C.bsqlite_revision())
	if revision >= 1<<31 {
		return newError(revision, "cannot read library revision")
	}
	if revision < C.BSQLITE_REVISION {
		return fmt.Errorf("blood sqlite: library revision %d, need at least %d", revision, C.BSQLITE_REVISION)
	}
	q, err := startRequest(ctx)
	if err != nil {
		return err
	}
	defer q.end()
	p, n := textPointer(o.path)
	return c.check(ctx, C.bsqlite_open(q.id, p, n, C.uint32_t(o.mode), flag(o.wal), 2, flag(o.foreignKeys),
		C.uint32_t(o.busyMS), &c.handle, c.text.ptr()))
}

func flag(on bool) C.uint32_t {
	if on {
		return 1
	}
	return 0
}

func (c *conn) close() error {
	return c.check(context.Background(), C.bsqlite_close(c.handle, c.text.ptr()))
}

// state reports whether a transaction is open and whether a statement has
// stopped before its end.
func (c *conn) state() (tx, active bool, err error) {
	var v [4]C.int64_t
	if status := C.bsqlite_state(c.handle, &v[0], c.text.ptr()); status != statusDone {
		return false, false, newError(uint32(status), c.text.String())
	}
	return v[0] != 0, v[1] != 0, nil
}

// script runs any number of statements without parameters.
func (c *conn) script(ctx context.Context, text string) (result, error) {
	q, err := startRequest(ctx)
	if err != nil {
		return result{}, err
	}
	p, n := textPointer(text)
	status := C.bsqlite_exec(q.id, c.handle, p, n, c.text.ptr())
	q.end()
	if err := c.check(ctx, status); err != nil {
		return result{}, err
	}
	var v [4]C.int64_t
	if err := c.check(ctx, C.bsqlite_state(c.handle, &v[0], c.text.ptr())); err != nil {
		return result{}, err
	}
	c.inTx = v[0] != 0
	return result{changes: int64(v[2]), rowID: int64(v[3])}, nil
}

func (c *conn) prepare(ctx context.Context, text string) (*stmt, error) {
	// SQLite can apply PRAGMAs during compilation. Guard them until execution
	// even if the caller cannot cancel.
	q, err := guardedRequest(ctx)
	if err != nil {
		return nil, err
	}
	s := &stmt{c: c, text: text, controls: controls(text)}
	p, n := textPointer(text)
	status := C.bsqlite_prepare(q.id, c.handle, p, n, &s.handle, c.text.ptr())
	q.end()
	if err := c.check(ctx, status); err != nil {
		return nil, err
	}
	var shape [2]C.uint32_t
	if err := c.check(ctx, C.bsqlite_shape(s.handle, &shape[0], c.text.ptr())); err != nil {
		return nil, errors.Join(err, s.finalize())
	}
	s.parameters = int(shape[0])
	return s, nil
}

func (s *stmt) finalize() error {
	status := C.bsqlite_finalize(s.handle, s.c.text.ptr())
	s.handle = 0
	return s.c.check(context.Background(), status)
}

func (s *stmt) reset() error {
	return s.c.check(context.Background(), C.bsqlite_reset(s.handle, s.c.text.ptr()))
}

func (s *stmt) execute(ctx context.Context, args []byte) (result, error) {
	q, err := startRequest(ctx)
	if err != nil {
		return result{}, err
	}
	p, n := pointer(args)
	var v [2]C.int64_t
	status := C.bsqlite_execute(q.id, s.handle, p, n, &v[0], s.c.text.ptr())
	q.end()
	if err := s.c.check(ctx, status); err != nil {
		return result{}, err
	}
	if s.controls {
		s.c.noteTransaction()
	}
	return result{changes: int64(v[0]), rowID: int64(v[1])}, nil
}

// fetch adds up to max rows, or as many as fit if max is 0, to the end of r's
// buffer. args are bound if the statement has not started.
func (r *rows) fetch(q request, args []byte, max uint32) error {
	s := r.s
	for {
		if r.end == len(r.buf) {
			r.grow(1)
		}
		var info [5]C.int64_t
		p, n := pointer(args)
		out, room := pointer(r.buf[r.end:])
		status := C.bsqlite_fetch(q.id, s.handle, p, n, C.uint32_t(max), out, room, &info[0], s.c.text.ptr())
		if status == statusRow && info[0] == 0 {
			r.grow(int(info[1]))
			args = nil
			continue
		}
		r.unread += int(info[0])
		r.end += int(info[1])
		r.columnCount, r.recompiled, r.writes = int(info[2]), int64(info[3]), info[4] != 0
		r.ended = status != statusRow
		if err := s.c.check(r.ctx, status); err != nil {
			return err
		}
		if r.ended && s.controls {
			s.c.noteTransaction()
		}
		return nil
	}
}

func (s *stmt) loadColumns(count int) error {
	s.columns = make([]string, count)
	b := make([]byte, 128)
	for i := range s.columns {
		for {
			var length C.uint64_t
			p, n := pointer(b)
			status := C.bsqlite_column_name(s.handle, C.uint32_t(i), &length, p, n, s.c.text.ptr())
			if err := s.c.check(context.Background(), status); err != nil {
				s.columns = nil
				return err
			}
			if int(length) <= len(b) {
				s.columns[i] = string(b[:length])
				break
			}
			b = make([]byte, length)
		}
	}
	return nil
}

// Values cross packed in native byte order: a storage class, then 8 bytes for
// a number, or a 4-byte length and the bytes of a text or blob.
var order = binary.NativeEndian

type handle = C.uint64_t

const (
	classInteger = C.BSQLITE_INTEGER
	classReal    = C.BSQLITE_REAL
	classText    = C.BSQLITE_TEXT
	classBlob    = C.BSQLITE_BLOB
	classNull    = C.BSQLITE_NULL
)
