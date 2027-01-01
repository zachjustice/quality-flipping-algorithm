//go:build bloodsqlite

package g1

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"path/filepath"
	"testing"
	"time"
)

// packed is an integer as fetch takes and returns it.
func packed(n int64) []byte {
	return binary.NativeEndian.AppendUint64([]byte{1}, uint64(n))
}

// tooSmall fetches into one byte, which must leave a row of `size` bytes
// waiting.
func tooSmall(t *testing.T, request, s uint64, args []byte, size int64) {
	t.Helper()
	more, info, err := fetch(request, s, args, 1, make([]byte, 1))
	if !more || info.rows != 0 || info.bytes != size || err != nil {
		t.Fatalf("one byte of room: %t, %+v, %v", more, info, err)
	}
}

// delivers fetches with enough room and compares the packed rows.
func delivers(t *testing.T, request, s uint64, args []byte, max uint32, more bool, expected ...[]byte) {
	t.Helper()
	room := make([]byte, 64)
	again, info, err := fetch(request, s, args, max, room)
	if err != nil || again != more || info.rows != int64(len(expected)) {
		t.Fatalf("fetch: %t, %+v, %v, want %t and %d rows", again, info, err, more, len(expected))
	}
	if all := bytes.Join(expected, nil); !bytes.Equal(room[:info.bytes], all) {
		t.Fatalf("fetched %v, want %v", room[:info.bytes], all)
	}
}

// refuses fetches with enough room after the request has stopped. No row may
// come out, not even beside the error, and the statement must have ended.
func refuses(t *testing.T, request, db, s uint64, max uint32, expected uint32) {
	t.Helper()
	room := bytes.Repeat([]byte{0xAA}, 64)
	more, info, err := fetch(request, s, nil, max, room)
	want(t, "fetch after the stop", err, expected)
	if more || info.rows != 0 || info.bytes != 0 || !bytes.Equal(room, bytes.Repeat([]byte{0xAA}, 64)) {
		t.Fatalf("the stopped fetch gave %t, %+v, %v", more, info, room)
	}
	if st, err := state(db); err != nil || st.active {
		t.Fatalf("after the stop: %+v, %v", st, err)
	}
}

func TestStoppedRetryDeliversNothing(t *testing.T) {
	db := open(t, filepath.Join(t.TempDir(), "a.db"), journal)
	for _, c := range []struct {
		name string
		ms   uint32
		stop func(t *testing.T, request uint64)
		code uint32
	}{
		{"cancelled", 60000, func(t *testing.T, request uint64) {
			if cancelRequest(request) != done {
				t.Fatal("cannot cancel")
			}
		}, interrupt},
		{"expired", 500, func(*testing.T, uint64) { time.Sleep(600 * time.Millisecond) }, deadline},
	} {
		for _, max := range []uint32{1, 0} {
			t.Run(fmt.Sprintf("%s,max=%d", c.name, max), func(t *testing.T) {
				s, err := prepare(db, "SELECT 33")
				must(t, err)
				request := startRequest(c.ms)
				tooSmall(t, request, s, nil, 9)
				c.stop(t, request)
				refuses(t, request, db, s, max, c.code)
				if releaseRequest(request) != done {
					t.Fatal("the request is still in use")
				}
				// The statement starts over, with and without a request.
				request = startRequest(60000)
				defer releaseRequest(request)
				for _, id := range []uint64{request, 0} {
					delivers(t, id, s, nil, 1, true, packed(33))
					delivers(t, id, s, nil, 1, false)
				}
				must(t, finalize(s))
			})
		}
	}
	must(t, closeDB(db))
}

// The row that waits need not be the first. Its arguments go with it.
func TestStoppedRetryOfALaterRow(t *testing.T) {
	db := open(t, filepath.Join(t.TempDir(), "a.db"), journal)
	s, err := prepare(db, "SELECT ?1 UNION ALL SELECT ?1 + 1")
	must(t, err)
	request := startRequest(60000)
	first := make([]byte, 9)
	more, info, err := fetch(request, s, packed(33), 0, first)
	if !more || info.rows != 1 || !bytes.Equal(first, packed(33)) || err != nil {
		t.Fatal(more, info, first, err)
	}
	cancelRequest(request)
	refuses(t, request, db, s, 1, interrupt)
	releaseRequest(request)
	_, _, err = fetch(0, s, nil, 1, make([]byte, 64))
	want(t, "fetch without arguments", err, badShape)
	delivers(t, 0, s, packed(7), 0, false, packed(7), packed(8))
	must(t, finalize(s))
	must(t, closeDB(db))
}

func TestRetryDeliversTheRowOnce(t *testing.T) {
	db := open(t, filepath.Join(t.TempDir(), "a.db"), journal)
	s, err := prepare(db, "SELECT 33")
	must(t, err)
	live, cancelled := startRequest(60000), startRequest(60000)
	defer releaseRequest(live)
	defer releaseRequest(cancelled)
	cancelRequest(cancelled)
	for _, id := range []uint64{live, 0} {
		tooSmall(t, id, s, nil, 9)
		tooSmall(t, id, s, nil, 9) // still too small
		delivers(t, id, s, nil, 1, true, packed(33))
		delivers(t, id, s, nil, 1, false)
	}
	// Only the request of the retry counts, not the one that found the row.
	first := startRequest(60000)
	defer releaseRequest(first)
	tooSmall(t, first, s, nil, 9)
	cancelRequest(first)
	delivers(t, live, s, nil, 1, true, packed(33))
	delivers(t, live, s, nil, 1, false)
	tooSmall(t, live, s, nil, 9)
	refuses(t, cancelled, db, s, 1, interrupt)
	must(t, finalize(s))
	must(t, closeDB(db))
}

// A write that waits on a row it returned is taken back, like one that is
// cancelled between two rows (F6).
func TestStoppedRetryStoresNothing(t *testing.T) {
	inBothModes(t, func(t *testing.T, transaction bool) {
		path := filepath.Join(t.TempDir(), "a.db")
		db := open(t, path, journal)
		must(t, exec(db, "CREATE TABLE t(n)"))
		if transaction {
			must(t, exec(db, "BEGIN IMMEDIATE; INSERT INTO t VALUES(10)"))
		}
		s, err := prepare(db, "INSERT INTO t VALUES(?), (2) RETURNING n")
		must(t, err)
		request := startRequest(60000)
		tooSmall(t, request, s, packed(1), 9)
		cancelRequest(request)
		refuses(t, request, db, s, 1, interrupt)
		releaseRequest(request)
		if st, err := state(db); err != nil || st.inTx {
			t.Fatal(st, err)
		}
		if n := stored(t, path); n != 0 {
			t.Fatalf("another connection reads %d", n)
		}
		delivers(t, 0, s, packed(5), 0, false, packed(5), packed(2))
		must(t, finalize(s))
		must(t, closeDB(db))
		if n := stored(t, path); n != 2007 {
			t.Fatalf("%d after reopening", n)
		}
	})
}

// A PRAGMA that took effect before its row must not be reported as cancelled
// (F6). One that only reads can be.
func TestStoppedRetryOfAPragma(t *testing.T) {
	text := func(s string) []byte {
		return append(binary.NativeEndian.AppendUint32([]byte{3}, uint32(len(s))), s...)
	}
	for _, c := range []struct {
		sql  string
		row  []byte // nil if cancelled
		size int64
	}{
		{"PRAGMA busy_timeout=123", packed(123), 9},
		{"PRAGMA wal_autocheckpoint=77", packed(77), 9},
		{"PRAGMA journal_mode=DELETE", text("delete"), 11},
		{"PRAGMA wal_checkpoint(TRUNCATE)", bytes.Join([][]byte{packed(0), packed(0), packed(0)}, nil), 27},
		{"PRAGMA busy_timeout", nil, 9},
		{"PRAGMA journal_mode", nil, 8},
	} {
		for _, max := range []uint32{1, 0} {
			t.Run(fmt.Sprintf("%s,max=%d", c.sql, max), func(t *testing.T) {
				db := open(t, filepath.Join(t.TempDir(), "a.db"), journal)
				must(t, exec(db, "CREATE TABLE t(n)"))
				request := startRequest(60000)
				defer releaseRequest(request)
				s, err := prepareBytes(request, db, []byte(c.sql))
				must(t, err)
				tooSmall(t, request, s, nil, c.size)
				tooSmall(t, request, s, nil, c.size)
				cancelRequest(request)
				if c.row == nil {
					refuses(t, request, db, s, max, interrupt)
				} else {
					delivers(t, request, s, nil, max, max == 1, c.row)
				}
				must(t, reset(s))
				must(t, finalize(s))
				must(t, closeDB(db))
			})
		}
	}
}
