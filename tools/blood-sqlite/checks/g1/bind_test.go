//go:build bloodsqlite

package g1

import (
	"fmt"
	"path/filepath"
	"reflect"
	"testing"
)

// SQLite numbers its storage classes 1 to 5. 257 is 1 if cut to a byte.
var unknownClasses = []uint32{99, 0, 6, 257, 1<<32 - 1}

// rebindUnknown must be refused for its class and not for anything else.
func rebindUnknown(t *testing.T, s uint64, slot int, class uint32) {
	t.Helper()
	err := bindAs(s, slot, class, 42, []byte("42"))
	want(t, fmt.Sprintf("class %d", class), err, badArg)
	if e, ok := err.(*abiError); !ok || e.text != "unknown storage class" {
		t.Fatalf("class %d: %v", class, err)
	}
}

// oneRow steps to the only row, compares it and resets the statement.
func oneRow(t *testing.T, s uint64, expected ...any) {
	t.Helper()
	if ok, err := step(0, s); !ok || err != nil {
		t.Fatal(ok, err)
	}
	for i, v := range expected {
		if got, err := column(s, i); err != nil || !reflect.DeepEqual(got, v) {
			t.Fatalf("column %d is %#v, %v, want %#v", i, got, err, v)
		}
	}
	if ok, err := step(0, s); ok || err != nil {
		t.Fatal(ok, err)
	}
	must(t, reset(s))
}

// The caller was told that the rebind failed, so the value it was meant to
// replace must not run.
func TestUnknownClassUnbindsItsSlot(t *testing.T) {
	db := open(t, filepath.Join(t.TempDir(), "a.db"), journal)
	request := startRequest(60000)
	defer releaseRequest(request)
	for _, class := range unknownClasses {
		for _, old := range []any{42, 1.5, "old", []byte("old"), nil} {
			t.Run(fmt.Sprintf("%d after %T", class, old), func(t *testing.T) {
				s, err := prepare(db, "SELECT ?")
				must(t, err)
				must(t, bind(s, 1, old))
				rebindUnknown(t, s, 1, class)
				for _, id := range []uint64{0, request, 0} { // refusing it once must not let it pass later
					_, err := step(id, s)
					want(t, "step", err, badShape)
				}
				if st, err := state(db); err != nil || st.active {
					t.Fatal(st, err)
				}
				must(t, bind(s, 1, int64(7)))
				oneRow(t, s, int64(7))
				must(t, finalize(s))
			})
		}
	}
	must(t, closeDB(db))
}

func TestUnknownClassKeepsOtherSlots(t *testing.T) {
	db := open(t, filepath.Join(t.TempDir(), "a.db"), journal)
	for slot := 1; slot <= 3; slot++ {
		for _, bound := range []bool{true, false} {
			t.Run(fmt.Sprintf("slot=%d,bound=%t", slot, bound), func(t *testing.T) {
				s, err := prepare(db, "SELECT ?, ?, ?")
				must(t, err)
				values := []any{int64(42), "text\x00é", []byte{0, 255}}
				for i, v := range values {
					if bound || i+1 != slot {
						must(t, bind(s, i+1, v))
					}
				}
				rebindUnknown(t, s, slot, 99)
				rebindUnknown(t, s, slot, 99) // it is missing once, not twice
				// Binding another slot again does not make up for it.
				other := slot%3 + 1
				must(t, bind(s, other, values[other-1]))
				_, err = step(0, s)
				want(t, "step", err, badShape)
				values[slot-1] = 2.5
				must(t, bind(s, slot, 2.5))
				oneRow(t, s, values...)
				must(t, finalize(s))
			})
		}
	}
	must(t, closeDB(db))
}

func TestUnknownClassStoresNothing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.db")
	db := open(t, path, journal)
	must(t, exec(db, "CREATE TABLE t(n)"))
	s, err := prepare(db, "INSERT INTO t VALUES(?)")
	must(t, err)
	must(t, bind(s, 1, 42))
	rebindUnknown(t, s, 1, 99)
	_, _, err = runWrite(0, s)
	want(t, "run_write", err, badShape)
	if n := query(t, db, total); n != 0 {
		t.Fatalf("%d after the refusal", n)
	}
	must(t, bind(s, 1, 7))
	if changes, rowid, err := runWrite(0, s); changes != 1 || rowid != 1 || err != nil {
		t.Fatal(changes, rowid, err)
	}
	must(t, finalize(s))
	must(t, closeDB(db))
	if n := stored(t, path); n != 1007 {
		t.Fatalf("%d after reopening", n)
	}
	if n := reference(t, path, total); n != 1007 {
		t.Fatalf("the reference reads %d", n)
	}
}

// A bind that could not have replaced anything changes nothing, as with a
// known class.
func TestUnknownClassOutOfPlace(t *testing.T) {
	db := open(t, filepath.Join(t.TempDir(), "a.db"), journal)
	s, err := prepare(db, "SELECT ?1 UNION ALL SELECT ?1 + 1")
	must(t, err)
	must(t, bind(s, 1, 42))
	for _, slot := range []int{0, 2} {
		want(t, fmt.Sprintf("slot %d", slot), bindAs(s, slot, 99, 0, nil), 25)
	}
	for _, expected := range []int64{42, 43} {
		if ok, err := step(0, s); !ok || err != nil {
			t.Fatal(ok, err)
		}
		want(t, "bind on a row", bindAs(s, 1, 99, 0, nil), badArg)
		if v, err := column(s, 0); v != expected || err != nil {
			t.Fatalf("%v, %v, want %d", v, err, expected)
		}
	}
	if ok, err := step(0, s); ok || err != nil {
		t.Fatal(ok, err)
	}
	must(t, finalize(s))
	must(t, closeDB(db))
}
