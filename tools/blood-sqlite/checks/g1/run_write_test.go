//go:build bloodsqlite

package g1

import (
	"fmt"
	"path/filepath"
	"testing"
)

const total = "SELECT count(*)*1000 + coalesce(sum(n), 0) FROM t"

// pausedInsert opens a new file and stops an insert of 1 and 2 on its first
// row. In a transaction, 10 was inserted before it.
func pausedInsert(t *testing.T, request uint64, transaction bool) (path string, db, s uint64) {
	t.Helper()
	path = filepath.Join(t.TempDir(), "a.db")
	db = open(t, path, journal)
	must(t, exec(db, "CREATE TABLE t(n)")) // nothing unique, so a second run would show
	if transaction {
		must(t, exec(db, "BEGIN IMMEDIATE; INSERT INTO t VALUES(10)"))
	}
	s, err := prepare(db, "INSERT INTO t VALUES(?), (2) RETURNING n")
	must(t, err)
	must(t, bind(s, 1, 1))
	if ok, err := step(request, s); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if st, err := state(db); err != nil || !st.active || st.inTx != transaction {
		t.Fatal(st, err)
	}
	return path, db, s
}

// stored reads the file through a new connection, which must get the writer
// lock without waiting.
func stored(t *testing.T, path string) int64 {
	t.Helper()
	db := open(t, path, options{mode: existing, sync: 2})
	must(t, exec(db, "BEGIN IMMEDIATE; ROLLBACK"))
	n := query(t, db, total)
	must(t, closeDB(db))
	return n
}

func inBothModes(t *testing.T, f func(t *testing.T, transaction bool)) {
	for _, transaction := range []bool{false, true} {
		t.Run(fmt.Sprintf("transaction=%t", transaction), func(t *testing.T) { f(t, transaction) })
	}
}

// A completion refused for its result buffer must take the paused write back.
// The caller was told that it failed.
func TestRejectedRunWriteStoresNothing(t *testing.T) {
	inBothModes(t, func(t *testing.T, transaction bool) {
		for _, room := range [][]int64{nil, {-91}, {-91, -92, -93}} {
			for _, withRequest := range []bool{false, true} {
				t.Run(fmt.Sprintf("room=%d,request=%t", len(room), withRequest), func(t *testing.T) {
					var request uint64
					if withRequest {
						request = startRequest(60000)
						defer releaseRequest(request)
					}
					path, db, s := pausedInsert(t, request, transaction)
					out := append([]int64(nil), room...)
					want(t, "run_write", runWriteInto(request, s, out), badArg)
					for i, v := range out {
						if v != room[i] {
							t.Errorf("result %d became %d", i, v)
						}
					}
					// Before close, which would roll a paused write back by itself.
					if st, err := state(db); err != nil || st.active || st.inTx {
						t.Errorf("after the refusal: %+v, %v", st, err)
					}
					if n := stored(t, path); n != 0 {
						t.Errorf("another connection reads %d", n)
					}
					if transaction {
						want(t, "COMMIT of the lost transaction", exec(db, "COMMIT"), 1)
					}
					must(t, finalize(s))
					must(t, closeDB(db))
					if n := stored(t, path); n != 0 {
						t.Errorf("%d after reopening", n)
					}
					if n := reference(t, path, total); n != 0 {
						t.Errorf("the reference reads %d", n)
					}
				})
			}
		}
	})
}

// The refused statement was reset, so it can be bound and completed.
func TestRunWriteAfterARejection(t *testing.T) {
	path, db, s := pausedInsert(t, 0, false)
	want(t, "run_write", runWriteInto(0, s, make([]int64, 1)), badArg)
	must(t, bind(s, 1, 5))
	if changes, rowid, err := runWrite(0, s); changes != 2 || rowid != 2 || err != nil {
		t.Fatal(changes, rowid, err)
	}
	must(t, finalize(s))
	must(t, closeDB(db))
	if n := stored(t, path); n != 2007 {
		t.Fatalf("%d after reopening", n)
	}
}

// Only a paused write is taken back. A refusal that finds none must leave the
// transaction and what it already holds alone.
func TestRejectedRunWriteKeepsOtherWork(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.db")
	db := open(t, path, journal)
	must(t, exec(db, "CREATE TABLE t(n); BEGIN IMMEDIATE; INSERT INTO t VALUES(10)"))
	for _, c := range []struct {
		sql    string
		paused bool
	}{{"INSERT INTO t VALUES(1) RETURNING n", false}, {"SELECT n FROM t", true}} {
		s, err := prepare(db, c.sql)
		must(t, err)
		if c.paused {
			if ok, err := step(0, s); !ok || err != nil {
				t.Fatal(ok, err)
			}
		}
		want(t, c.sql, runWriteInto(0, s, make([]int64, 1)), badArg)
		if st, err := state(db); err != nil || st.active || !st.inTx {
			t.Fatalf("%s: %+v, %v", c.sql, st, err)
		}
		must(t, finalize(s))
	}
	must(t, exec(db, "COMMIT"))
	must(t, closeDB(db))
	if n := stored(t, path); n != 1010 {
		t.Fatalf("%d after reopening", n)
	}
}

func TestRunWriteCompletesAPausedWriteOnce(t *testing.T) {
	inBothModes(t, func(t *testing.T, transaction bool) {
		path, db, s := pausedInsert(t, 0, transaction)
		before := int64(0)
		if transaction {
			before = 1 // the row in front of it
		}
		if changes, rowid, err := runWrite(0, s); changes != 2 || rowid != before+2 || err != nil {
			t.Fatal(changes, rowid, err)
		}
		if st, err := state(db); err != nil || st.active || st.inTx != transaction {
			t.Fatal(st, err)
		}
		expected := int64(2003)
		if transaction {
			peer := open(t, path, options{mode: existing, sync: 2})
			if n := query(t, peer, total); n != 0 {
				t.Fatalf("%d before COMMIT", n)
			}
			must(t, closeDB(peer))
			must(t, exec(db, "COMMIT"))
			expected = 3013
		}
		// Neither the cleanup nor close may run it again.
		must(t, finalize(s))
		must(t, closeDB(db))
		if n := stored(t, path); n != expected {
			t.Fatalf("%d after reopening, want %d", n, expected)
		}
	})
}

// Stopping early without asking for completion keeps SQLite's behavior (F8).
// The whole write counts, or in a transaction whatever COMMIT or ROLLBACK says.
func TestEarlyResetKeepsThePausedWrite(t *testing.T) {
	for _, c := range []struct {
		name, end string
		expected  int64
	}{{"alone", "", 2003}, {"commit", "COMMIT", 3013}, {"rollback", "ROLLBACK", 0}} {
		for what, stop := range map[string]func(uint64) error{"reset": reset, "finalize": finalize} {
			t.Run(c.name+"/"+what, func(t *testing.T) {
				path, db, s := pausedInsert(t, 0, c.end != "")
				must(t, stop(s))
				if st, err := state(db); err != nil || st.active || st.inTx != (c.end != "") {
					t.Fatal(st, err)
				}
				if c.end != "" {
					must(t, exec(db, c.end))
				}
				if what == "reset" {
					must(t, finalize(s))
				}
				must(t, closeDB(db))
				if n := stored(t, path); n != c.expected {
					t.Fatalf("%d after reopening, want %d", n, c.expected)
				}
			})
		}
	}
}
