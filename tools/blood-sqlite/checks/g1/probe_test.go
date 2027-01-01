//go:build bloodsqlite && g1probe

package g1

import (
	"path/filepath"
	"testing"
)

// A trap after SQLite did the work, which the shipped exports have no way to
// provoke. The caller only learns that the outcome is unknown.
func TestTrapAfterWork(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.db")
	db, other := open(t, path, journal), open(t, path, options{mode: existing, sync: 2})
	must(t, exec(db, "CREATE TABLE t(n)"))
	want(t, "trap after commit", execThenTrap(db, "INSERT INTO t VALUES(1)"), trapped)
	want(t, "trap in a transaction", execThenTrap(db, "BEGIN IMMEDIATE; INSERT INTO t VALUES(2)"), trapped)
	// The connection is not stuck, so its owner can see and end the transaction.
	if s, err := state(db); err != nil || !s.inTx {
		t.Fatal(s, err)
	}
	want(t, "lock held", exec(other, "BEGIN IMMEDIATE"), busy)
	must(t, closeDB(db))
	must(t, exec(other, "BEGIN IMMEDIATE; COMMIT"))
	if n := query(t, other, "SELECT sum(n) FROM t"); n != 1 {
		t.Fatalf("stored %d, want the committed 1 only", n)
	}
	must(t, closeDB(other))
}
