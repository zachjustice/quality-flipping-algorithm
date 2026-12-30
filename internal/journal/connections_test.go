package journal

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io/fs"
	"os"
	"testing"
	"time"

	"github.com/zachjustice/quality-flipping-algorithm/internal/journal/journaltest"
)

// Readers must not take turns, with each other or with a writer. Each one here
// keeps its snapshot open until all have read and a write has committed.
func TestReadersRunBesideEachOtherAndAWriter(t *testing.T) {
	j := newTestJournal(t)
	if _, err := j.db.Exec("CREATE TABLE writes (n INTEGER); INSERT INTO writes VALUES (1)"); err != nil {
		t.Fatal(err)
	}
	// Taking turns would deadlock, so end it.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	const readers = 8
	count := func(tx *sql.Tx) (n int) {
		if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM writes").Scan(&n); err != nil {
			t.Errorf("read: %v", err)
		}
		return n
	}
	ready, written, done := make(chan struct{}, readers), make(chan struct{}), make(chan struct{}, readers)
	for range readers {
		go func() {
			defer func() { done <- struct{}{} }()
			tx, err := j.db.BeginTx(ctx, nil)
			if err != nil {
				t.Errorf("begin: %v", err)
				ready <- struct{}{}
				return
			}
			defer tx.Rollback()
			before := count(tx)
			ready <- struct{}{}
			<-written
			if after := count(tx); before != 1 || after != 1 {
				t.Errorf("a snapshot saw %d rows, then %d, want 1 and 1", before, after)
			}
		}()
	}
	for range readers {
		<-ready
	}
	err := withImmediateTx(ctx, j.db, func(ctx context.Context, conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, "INSERT INTO writes VALUES (2)")
		return err
	})
	close(written)
	for range readers {
		<-done
	}
	if err != nil {
		t.Fatalf("write beside open readers: %v", err)
	}
	var n int
	if err := j.db.QueryRow("SELECT count(*) FROM writes").Scan(&n); err != nil || n != 2 {
		t.Fatalf("rows afterwards = %d, %v, want 2", n, err)
	}
}

// Closing the journal lets the transaction that is running commit, refuses new
// ones, and leaves no connection behind. SQLite removes the WAL only when the
// last connection to the file closes.
func TestCloseDrainsTheRunningTransaction(t *testing.T) {
	path := journaltest.Fresh(t, createFreshJournal)
	j, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := withImmediateTx(ctx, j.db, func(ctx context.Context, conn *sql.Conn) error {
		if err := j.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
		if err := j.db.PingContext(ctx); err == nil {
			t.Error("a closed journal handed out a connection")
		}
		_, err := conn.ExecContext(ctx, "CREATE TABLE drained (n INTEGER)")
		return err
	}); err != nil {
		t.Fatalf("the transaction running at Close: %v", err)
	}
	if _, err := os.Stat(path + "-wal"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("WAL after the last transaction ended: %v, want it gone", err)
	}
	if j, err = Open(path); err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	if _, err := j.db.Exec("SELECT n FROM drained"); err != nil {
		t.Errorf("the drained transaction's write is missing: %v", err)
	}
}

// Foreign keys, durability and the busy timeout belong to one connection, so a
// replacement for a discarded one has to be configured again.
func TestReplacedSessionsAreConfiguredAgain(t *testing.T) {
	j := newTestJournal(t)
	ctx := context.Background()
	for round := range 3 {
		conn, err := j.db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var foreignKeys, synchronous, busyMs, tempObjects int
		var mode string
		for pragma, into := range map[string]any{"foreign_keys": &foreignKeys, "synchronous": &synchronous,
			"busy_timeout": &busyMs, "journal_mode": &mode} {
			if err := conn.QueryRowContext(ctx, "PRAGMA "+pragma).Scan(into); err != nil {
				t.Fatalf("%s: %v", pragma, err)
			}
		}
		if foreignKeys != 1 || synchronous != 2 || busyMs != 5000 || mode != "wal" {
			t.Errorf("round %d: foreign_keys=%d synchronous=%d busy_timeout=%d journal_mode=%s, want 1, 2, 5000 and wal",
				round, foreignKeys, synchronous, busyMs, mode)
		}
		// Only a fresh connection lacks this temporary table.
		if err := conn.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_temp_master").Scan(&tempObjects); err != nil || tempObjects != 0 {
			t.Fatalf("round %d: the discarded session came back (%d, %v)", round, tempObjects, err)
		}
		if _, err := conn.ExecContext(ctx, "CREATE TEMP TABLE marked (n)"); err != nil {
			t.Fatal(err)
		}
		// Leave it as unsafe as a failed restore would.
		if _, err := conn.ExecContext(ctx, "PRAGMA foreign_keys = OFF"); err != nil {
			t.Fatal(err)
		}
		_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		conn.Close()
	}
}

// A queued writer has its turn before it has SQLite's lock. One that will not
// wait must not slip in between.
func TestANoWaitWriterDoesNotOvertakeAnAdmittedOne(t *testing.T) {
	j := newTestJournal(t)
	ctx := context.Background()
	if err := j.db.writes.join(ctx); err != nil {
		t.Fatal(err)
	}
	ran := false
	write := func(context.Context, *sql.Conn) error { ran = true; return nil }
	if err := withImmediateTxNoWait(ctx, j.db, write); !busyError(err) || ran {
		t.Errorf("no-wait writer during another's turn = %v, ran %v, want busy and no transaction", err, ran)
	}
	j.db.writes.leave()
	if err := withImmediateTxNoWait(ctx, j.db, write); err != nil || !ran {
		t.Errorf("no-wait writer on a free queue = %v, ran %v", err, ran)
	}
}
