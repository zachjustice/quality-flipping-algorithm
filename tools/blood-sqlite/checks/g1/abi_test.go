//go:build bloodsqlite

package g1

import (
	"bytes"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"os"
	osexec "os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"

	_ "modernc.org/sqlite"
)

const (
	busy      = 5
	interrupt = 9
	unique    = 2067
	// Never ends by itself.
	endless = "WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n) SELECT count(*) FROM n"
)

func code(err error) uint32 {
	var e *abiError
	if errors.As(err, &e) {
		return e.code
	}
	return 0
}

func must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func want(t testing.TB, what string, err error, expected uint32) {
	t.Helper()
	if code(err) != expected {
		t.Fatalf("%s: got %v, want code %#x", what, err, expected)
	}
}

func open(t testing.TB, path string, o options) uint64 {
	t.Helper()
	db, err := openDB(0, []byte(path), o)
	must(t, err)
	return db
}

func query(t testing.TB, db uint64, text string) int64 {
	t.Helper()
	s, err := prepare(db, text)
	must(t, err)
	ok, err := step(0, s)
	must(t, err)
	if !ok {
		t.Fatalf("%s: no row", text)
	}
	v, err := column(s, 0)
	must(t, err)
	must(t, finalize(s))
	return v.(int64)
}

// reference reads the file with the Go engine. Two SQLite copies in one
// process drop each other's file locks, so close every Blood handle first.
func reference(t testing.TB, path, text string) int64 {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	must(t, err)
	defer db.Close()
	var n int64
	must(t, db.QueryRow(text).Scan(&n))
	return n
}

func TestLibrary(t *testing.T) {
	if r := revision(); r < 1 || r == trapped {
		t.Fatalf("revision %d", r)
	}
	if v := version(); v != "3.53.3" {
		t.Fatalf("SQLite %q", v)
	}
}

// Every worker has its own handle on one shared file and a second handle on a
// file of its own. All workers stay open at once and mix successes with a
// distinct failure, so shared state or crossed handles change the sums.
func TestConcurrentFiles(t *testing.T) {
	const workers, rounds = 8, 40
	dir := t.TempDir()
	shared := filepath.Join(dir, "shared.db")
	setup := open(t, shared, journal)
	must(t, exec(setup, "CREATE TABLE t(worker INTEGER, n INTEGER, UNIQUE(worker, n))"))
	must(t, closeDB(setup))

	run := func(w int, ready *sync.WaitGroup) error {
		db, err := openDB(0, []byte(shared), options{mode: existing, sync: 2, fk: 1, busyMS: 30000})
		own, ownErr := openDB(0, []byte(filepath.Join(dir, fmt.Sprintf("own%d.db", w))), journal)
		ready.Done()
		if err = errors.Join(err, ownErr); err != nil {
			return err
		}
		ready.Wait()
		if err := exec(own, "CREATE TABLE t(n INTEGER)"); err != nil {
			return err
		}
		insert, err := prepare(db, "INSERT INTO t VALUES(?, ?)")
		if err != nil {
			return err
		}
		add := func(n int) (int64, error) {
			if err := errors.Join(bind(insert, 1, w), bind(insert, 2, n)); err != nil {
				return 0, err
			}
			changes, _, err := runWrite(0, insert)
			return changes, err
		}
		for n := range rounds {
			if changes, err := add(n); err != nil || changes != 1 {
				return fmt.Errorf("insert %d: %d changes, %w", n, changes, err)
			}
			if _, err := add(n); code(err) != unique {
				return fmt.Errorf("duplicate %d: %w", n, err)
			}
			if err := exec(own, fmt.Sprintf("INSERT INTO t VALUES(%d)", w*1000+n)); err != nil {
				return err
			}
			s, err := prepare(db, "SELECT count(*), sum(n) FROM t WHERE worker=?")
			if err != nil {
				return err
			}
			if err := bind(s, 1, w); err != nil {
				return err
			}
			if _, err := step(0, s); err != nil {
				return err
			}
			count, err1 := column(s, 0)
			sum, err2 := column(s, 1)
			if count != int64(n+1) || sum != int64(n*(n+1)/2) {
				return fmt.Errorf("round %d read %v, %v: %w", n, count, sum, errors.Join(err1, err2))
			}
			if err := finalize(s); err != nil {
				return err
			}
		}
		return errors.Join(finalize(insert), closeDB(db), closeDB(own))
	}
	var ready, finished sync.WaitGroup
	ready.Add(workers)
	for w := range workers {
		finished.Go(func() {
			if err := run(w, &ready); err != nil {
				t.Errorf("worker %d: %v", w, err)
			}
		})
	}
	finished.Wait()
	if n := reference(t, shared, "SELECT count(*)*1000000 + sum(n) FROM t"); n != workers*(rounds*1000000+rounds*(rounds-1)/2) {
		t.Errorf("shared file holds %d", n)
	}
	for w := range workers {
		if n := reference(t, filepath.Join(dir, fmt.Sprintf("own%d.db", w)), "SELECT sum(n) FROM t"); n != int64(rounds*w*1000+rounds*(rounds-1)/2) {
			t.Errorf("file %d holds %d", w, n)
		}
	}
}

// Two handles on one file are separate connections with their own locks and
// snapshots.
func TestSeparateConnections(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.db")
	a := open(t, path, journal)
	must(t, exec(a, "CREATE TABLE t(n); INSERT INTO t VALUES(1)"))
	o := options{mode: existing, sync: 2}
	b := open(t, path, o)
	reader := open(t, path, options{mode: liveReadOnly, sync: 2})
	must(t, exec(reader, "BEGIN"))
	count := "SELECT count(*) FROM t"
	if n := query(t, reader, count); n != 1 {
		t.Fatal(n)
	}
	must(t, exec(a, "BEGIN IMMEDIATE; INSERT INTO t VALUES(2)"))
	want(t, "second writer", exec(b, "BEGIN IMMEDIATE"), busy)
	if own, other := query(t, a, count), query(t, b, count); own != 2 || other != 1 {
		t.Fatalf("writer sees %d, other %d", own, other)
	}
	must(t, exec(a, "COMMIT"))
	if old, now := query(t, reader, count), query(t, b, count); old != 1 || now != 2 {
		t.Fatalf("snapshot %d, new read %d", old, now)
	}
	want(t, "write through a reader", exec(reader, "INSERT INTO t VALUES(3)"), 8)
	must(t, exec(b, "INSERT INTO t VALUES(3)"))
	for _, db := range []uint64{a, b, reader} {
		must(t, closeDB(db))
	}
	if n := reference(t, path, count); n != 3 {
		t.Fatal(n)
	}
}

func connectionCalls(db uint64) map[string]error {
	_, stateErr := state(db)
	_, prepareErr := prepare(db, "SELECT 1")
	return map[string]error{
		"exec": exec(db, "SELECT 1"), "state": stateErr, "prepare": prepareErr, "close": closeDB(db),
	}
}

func statementCalls(s uint64) map[string]error {
	_, stepErr := step(0, s)
	_, _, runErr := runWrite(0, s)
	_, _, shapeErr := shape(s)
	_, _, columnErr := readColumn(s, 0, nil)
	_, nameErr := columnName(s, 0, nil)
	return map[string]error{
		"step": stepErr, "run_write": runErr, "shape": shapeErr, "column": columnErr, "column_name": nameErr,
		"bind": bind(s, 1, 1), "clear_bindings": clearBindings(s), "reset": reset(s), "finalize": finalize(s),
	}
}

func refuseAll(t *testing.T, what string, calls map[string]error, expected uint32) {
	t.Helper()
	for name, err := range calls {
		want(t, what+": "+name, err, expected)
	}
}

func TestInvalidHandles(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a.db")
	db := open(t, path, journal)
	must(t, exec(db, "CREATE TABLE t(n)"))
	s, err := prepare(db, "INSERT INTO t VALUES(?) RETURNING n")
	must(t, err)

	numbers := []uint64{0, 1, 2, 0xdeadbeef, 1 << 62, 1 << 63, math.MaxInt64, math.MaxUint64}
	for _, h := range []uint64{db, s} {
		// Another slot, page and generation, and the bits that mark kind and use.
		for _, bit := range []uint{0, 8, 17, 18, 40, 61, 62, 63} {
			numbers = append(numbers, h^1<<bit)
		}
	}
	for _, n := range numbers {
		if n == db || n == s {
			t.Fatalf("%#x is not a bad handle", n)
		}
		refuseAll(t, fmt.Sprintf("connection %#x", n), connectionCalls(n), badHandle)
		refuseAll(t, fmt.Sprintf("statement %#x", n), statementCalls(n), badHandle)
	}
	refuseAll(t, "statement as a connection", connectionCalls(s), badHandle)
	refuseAll(t, "connection as a statement", statementCalls(db), badHandle)

	// None of that touched the real ones.
	must(t, bind(s, 1, 7))
	if ok, err := step(0, s); !ok || err != nil {
		t.Fatal(ok, err)
	}
	must(t, finalize(s))
	refuseAll(t, "finalized statement", statementCalls(s), badHandle)

	// The next statement gets the same slot. The old number must not reach it.
	again, err := prepare(db, "INSERT INTO t VALUES(8)")
	must(t, err)
	if again == s || again&(1<<18-1) != s&(1<<18-1) {
		t.Fatalf("expected %#x to reuse the slot of %#x", again, s)
	}
	refuseAll(t, "stale statement", statementCalls(s), badHandle)
	if changes, rowid, err := runWrite(0, again); err != nil || changes != 1 || rowid != 2 {
		t.Fatal(changes, rowid, err)
	}
	must(t, finalize(again))

	must(t, closeDB(db))
	refuseAll(t, "closed connection", connectionCalls(db), badHandle)
	other := open(t, filepath.Join(dir, "b.db"), journal)
	refuseAll(t, "stale connection", connectionCalls(db), badHandle)
	must(t, exec(other, "CREATE TABLE u(n)"))
	must(t, closeDB(other))
	if n := reference(t, path, "SELECT sum(n) FROM t"); n != 15 {
		t.Fatal(n)
	}
}

// Closing ends the statements as well, even one paused on a write.
func TestCloseEndsStatements(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.db")
	db := open(t, path, journal)
	must(t, exec(db, "CREATE TABLE t(n)"))
	idle, err := prepare(db, "SELECT n FROM t")
	must(t, err)
	paused, err := prepare(db, "INSERT INTO t VALUES(1),(2) RETURNING n")
	must(t, err)
	if ok, err := step(0, paused); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if s, err := state(db); err != nil || !s.active || s.inTx {
		t.Fatal(s, err)
	}
	want(t, "close with live statements", closeDB(db), busy)
	want(t, "second close", closeDB(db), badHandle)
	refuseAll(t, "idle statement", statementCalls(idle), badHandle)
	refuseAll(t, "paused statement", statementCalls(paused), badHandle)
	other := open(t, path, options{mode: existing, sync: 2})
	if n := query(t, other, "SELECT count(*) FROM t"); n != 0 {
		t.Fatalf("%d rows from an unfinished write", n)
	}
	must(t, exec(other, "BEGIN IMMEDIATE; ROLLBACK")) // zero wait, so the lock is free
	must(t, closeDB(other))
}

// insist repeats a call that lost to one of the test's own polls. A refused
// call did nothing, so repeating it is safe.
func insist(f func() error) error {
	for {
		if err := f(); code(err) != inUse {
			return err
		}
		runtime.Gosched()
	}
}

// Runs an endless query on its own goroutine and waits until it is inside.
func occupy(t *testing.T, db uint64) (cancel func() error) {
	t.Helper()
	request := startRequest(60000)
	s, err := prepareBytes(request, db, []byte(endless))
	must(t, err)
	result := make(chan error, 1)
	go func() {
		result <- insist(func() error { _, err := step(request, s); return err })
	}()
	for {
		if _, err := state(db); code(err) == inUse {
			break
		}
		if len(result) != 0 {
			t.Fatal(<-result)
		}
		runtime.Gosched()
	}
	refuseAll(t, "statement in use", statementCalls(s), inUse)
	return func() error {
		if c := releaseRequest(request); c != badHandle {
			t.Errorf("released a request in use: %#x", c)
		}
		if c := cancelRequest(request); c != done {
			t.Errorf("cancel: %#x", c)
		}
		err := <-result
		want(t, "finalize after cancel", finalize(s), interrupt)
		if c := releaseRequest(request); c != done {
			t.Errorf("release: %#x", c)
		}
		if c := cancelRequest(request); c != badHandle {
			t.Errorf("late cancel: %#x", c)
		}
		return err
	}
}

func TestConcurrentUseIsRefused(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.db")
	db := open(t, path, journal)
	must(t, exec(db, "CREATE TABLE t(n)"))
	idle, err := prepare(db, "INSERT INTO t VALUES(1)")
	must(t, err)
	other := open(t, path, journal)

	cancel := occupy(t, db)
	refuseAll(t, "connection in use", connectionCalls(db), inUse)
	refuseAll(t, "sibling statement", statementCalls(idle), inUse)
	must(t, exec(other, "INSERT INTO t VALUES(2)"))
	want(t, "cancelled query", cancel(), interrupt)

	// The refusals changed nothing and the stale request stops nobody.
	if changes, _, err := runWrite(0, idle); err != nil || changes != 1 {
		t.Fatal(changes, err)
	}
	must(t, finalize(idle))
	short := startRequest(20)
	want(t, "expired query", execBytes(short, db, []byte(endless)), deadline)
	releaseRequest(short)
	must(t, exec(db, "INSERT INTO t VALUES(3)"))
	must(t, closeDB(db))
	must(t, closeDB(other))
	if n := reference(t, path, "SELECT sum(n) FROM t"); n != 6 {
		t.Fatal(n)
	}
}

func TestTraps(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.db")
	db, other := open(t, path, journal), open(t, path, options{mode: existing, sync: 2})
	must(t, exec(db, "CREATE TABLE t(n)"))
	s, err := prepare(db, "SELECT ?")
	must(t, err)
	must(t, exec(db, "BEGIN IMMEDIATE; INSERT INTO t VALUES(1)"))

	// Keep calls running on another connection the whole time.
	stop, finished := make(chan struct{}), make(chan error, 1)
	go func() {
		for {
			select {
			case <-stop:
				finished <- nil
				return
			default:
			}
			if err := exec(other, "SELECT count(*) FROM t"); err != nil {
				finished <- err
				return
			}
		}
	}()
	runtime.LockOSThread() // the next call runs where the trap happened
	for range 50 {
		_, openErr := openNullPath()
		for what, err := range map[string]error{
			"null path": openErr, "null SQL": execNullSQL(db), "null text": bindNullText(s),
			"overlapping buffers": overlappingBuffers(s),
		} {
			want(t, what, err, trapped)
			if !strings.Contains(err.Error(), "Blood trap") {
				t.Fatalf("%s: no trap message in %q", what, err)
			}
		}
		if st, err := state(db); err != nil || !st.inTx {
			t.Fatal(st, err)
		}
	}
	runtime.UnlockOSThread()
	close(stop)
	must(t, <-finished)

	// A missing error buffer is refused before anything happens.
	for _, room := range []int{0, 1, 515} {
		if c := closeWithErrorRoom(db, room); c != badArg {
			t.Fatalf("%d bytes of error room: %#x", room, c)
		}
	}

	must(t, bind(s, 1, "still works"))
	if _, err := step(0, s); err != nil {
		t.Fatal(err)
	}
	if v, err := column(s, 0); v != "still works" || err != nil {
		t.Fatal(v, err)
	}
	must(t, finalize(s))
	want(t, "writer lock before close", exec(other, "BEGIN IMMEDIATE"), busy)
	must(t, closeDB(db))
	must(t, exec(other, "BEGIN IMMEDIATE; ROLLBACK"))
	if n := query(t, other, "SELECT count(*) FROM t"); n != 0 {
		t.Fatalf("%d uncommitted rows", n)
	}
	must(t, closeDB(other))
}

// Inputs are scribbled over as soon as each call returns.
func TestInputOwnership(t *testing.T) {
	scribble := func(b []byte) {
		for i := range b {
			b[i] = 0xff
		}
	}
	name := []byte(filepath.Join(t.TempDir(), "a.db"))
	path := string(name)
	db, err := openDB(0, name, journal)
	must(t, err)
	scribble(name)
	must(t, exec(db, "CREATE TABLE t(a, b, c)"))
	insert := []byte("INSERT INTO t VALUES(?, ?, ?) RETURNING a, b, length(b), c")
	s, err := prepareBytes(0, db, insert)
	must(t, err)
	scribble(insert)
	blob := bytes.Repeat([]byte{0, 1, 0xfe}, 5000)
	expected := bytes.Clone(blob)
	must(t, bind(s, 1, "text\x00é"))
	must(t, bind(s, 2, blob))
	must(t, bind(s, 3, []byte{}))
	scribble(blob)
	if _, err := step(0, s); err != nil {
		t.Fatal(err)
	}
	var got []any
	for c := range 4 {
		v, err := column(s, c)
		must(t, err)
		got = append(got, v)
	}
	must(t, finalize(s)) // outputs outlive the statement
	if !reflect.DeepEqual(got, []any{"text\x00é", expected, int64(len(expected)), []byte{}}) {
		t.Fatalf("read back %.60v", got)
	}
	must(t, closeDB(db))
	if n := reference(t, path, "SELECT count(*) FROM t WHERE length(b)=15000 AND typeof(c)='blob'"); n != 1 {
		t.Fatal("not stored at the original path")
	}
}

func TestOutputBuffers(t *testing.T) {
	db := open(t, filepath.Join(t.TempDir(), "a.db"), journal)
	defer closeDB(db)
	s, err := prepare(db, "SELECT 'abcdef' AS \"näme\", x'010203', ?1, ?2, ?3, ?4, ?5, ''")
	must(t, err)
	if params, columns, err := shape(s); params != 5 || columns != 8 || err != nil {
		t.Fatal(params, columns, err)
	}
	room := []byte("........")
	if n, err := columnName(s, 0, room[:3]); n != 5 || err != nil || string(room) != "n\xc3\xa4....." {
		t.Fatalf("name: %d, %q, %v", n, room, err)
	}
	if _, err := columnName(s, 8, room); code(err) != 25 {
		t.Fatal(err)
	}
	values := []any{int64(math.MinInt64), int64(math.MaxInt64), -0.1, math.Copysign(0, -1), nil}
	for i, v := range values {
		must(t, bind(s, i+1, v))
	}
	want(t, "slot 0", bind(s, 0, 1), 25)
	want(t, "slot 6", bind(s, 6, 1), 25)
	if _, err := step(0, s); err != nil {
		t.Fatal(err)
	}
	for i, v := range values {
		got, err := column(s, i+2)
		must(t, err)
		if f, ok := v.(float64); ok {
			if g, ok := got.(float64); !ok || math.Float64bits(g) != math.Float64bits(f) {
				t.Errorf("column %d: %v, want %v", i+2, got, v)
			}
		} else if got != v {
			t.Errorf("column %d: %v, want %v", i+2, got, v)
		}
	}
	if v, err := column(s, 7); v != "" || err != nil {
		t.Errorf("empty text became %#v, %v", v, err)
	}
	// Too small a buffer is filled, never overrun, and learns the real length.
	room = []byte("........")
	if storage, n, err := readColumn(s, 0, room[:4]); storage != 3 || n != 6 || err != nil || string(room) != "abcd...." {
		t.Fatalf("%d, %d, %q, %v", storage, n, room, err)
	}
	if storage, n, err := readColumn(s, 1, room[:0]); storage != 4 || n != 3 || err != nil || string(room) != "abcd...." {
		t.Fatalf("%d, %d, %q, %v", storage, n, room, err)
	}
	if _, _, err := readColumn(s, 8, room); code(err) != 25 {
		t.Fatal(err)
	}
	must(t, finalize(s))
}

// An error's text belongs to the caller. Later failures cannot change it.
func TestErrorOwnership(t *testing.T) {
	db := open(t, filepath.Join(t.TempDir(), "a.db"), journal)
	defer closeDB(db)
	first := exec(db, "SELECT * FROM first_missing")
	second := exec(db, "SELECT * FROM second_missing")
	want(t, "first", first, 1)
	if !strings.Contains(first.Error(), "first_missing") || !strings.Contains(second.Error(), "second_missing") {
		t.Fatalf("%v / %v", first, second)
	}
	for mode := uint32(4); mode < 7; mode++ {
		_, err := openDB(0, []byte(filepath.Join(t.TempDir(), "x.part")), options{mode: mode})
		want(t, "private mode", err, badArg)
	}
	missing := filepath.Join(t.TempDir(), "missing.db")
	_, err := openDB(0, []byte(missing), options{mode: existing, sync: 2})
	want(t, "missing file", err, 14)
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Fatal("an existing-only open created the file")
	}
}

// onNewThread runs f on an OS thread of its own. Go ends the thread because
// the goroutine exits while locked to it.
func onNewThread(f func()) {
	finished := make(chan struct{})
	go func() {
		runtime.LockOSThread()
		defer close(finished)
		f()
	}()
	<-finished
}

// One transaction moves to a new thread for every single call, and threads
// that saw a trap or an error end like the others.
func TestThreadTransitions(t *testing.T) {
	const rounds = 300
	runtime.LockOSThread() // keep the test's own thread out of the rotation
	defer runtime.UnlockOSThread()
	path := filepath.Join(t.TempDir(), "a.db")
	threads := map[uint64]bool{}
	calls := 0
	hop := func(f func() error) (err error) {
		calls++
		onNewThread(func() {
			threads[threadID()] = true
			err = f()
		})
		return err
	}
	var db, s uint64
	must(t, hop(func() (err error) { db, err = openDB(0, []byte(path), journal); return }))
	must(t, hop(func() error { return exec(db, "CREATE TABLE t(n); BEGIN IMMEDIATE") }))
	must(t, hop(func() (err error) { s, err = prepare(db, "INSERT INTO t VALUES(?)"); return }))
	for n := range rounds {
		must(t, hop(func() error { return bind(s, 1, n) }))
		if n%3 == 0 {
			want(t, "trap", hop(func() error { return execNullSQL(db) }), trapped)
			want(t, "stale", hop(func() error { return finalize(s + 1) }), badHandle)
		}
		must(t, hop(func() error { _, _, err := runWrite(0, s); return err }))
	}
	must(t, hop(func() error { return finalize(s) }))
	must(t, hop(func() error { return exec(db, "COMMIT") }))
	must(t, hop(func() error { return closeDB(db) }))
	// The kernel may reuse an ID, but one thread serving all calls would show.
	if len(threads) < calls/2 {
		t.Fatalf("%d calls ran on only %d threads", calls, len(threads))
	}
	t.Logf("%d calls on %d threads", calls, len(threads))
	if n := reference(t, path, "SELECT sum(n) FROM t"); n != rounds*(rounds-1)/2 {
		t.Fatal(n)
	}
}

// Goroutines that are free to move while they work.
func TestUnlockedGoroutines(t *testing.T) {
	const workers, rounds = 32, 200
	dir := t.TempDir()
	var finished sync.WaitGroup
	for w := range workers {
		finished.Go(func() {
			db, err := openDB(0, []byte(filepath.Join(dir, fmt.Sprintf("%d.db", w))), journal)
			if err == nil {
				err = exec(db, "CREATE TABLE t(n); BEGIN")
			}
			for n := 0; n < rounds && err == nil; n++ {
				if err = exec(db, fmt.Sprintf("INSERT INTO t VALUES(%d)", n)); err == nil && n%8 == 0 && code(execNullSQL(db)) != trapped {
					err = errors.New("no trap")
				}
				runtime.Gosched()
			}
			if err = errors.Join(err, exec(db, "COMMIT"), closeDB(db)); err != nil {
				t.Errorf("worker %d: %v", w, err)
			}
		})
	}
	finished.Wait()
	for w := range workers {
		if n := reference(t, filepath.Join(dir, fmt.Sprintf("%d.db", w)), "SELECT sum(n) FROM t"); n != rounds*(rounds-1)/2 {
			t.Errorf("file %d: %d", w, n)
		}
	}
}

// Shutdown is final, so the child does it and the parent looks at the files.
func TestShutdown(t *testing.T) {
	const variable = "G1_SHUTDOWN_DIR"
	dir := os.Getenv(variable)
	if dir == "" {
		dir = t.TempDir()
		cmd := selfCommand(t, "-test.run=^TestShutdown$", "-test.v", "-test.timeout=60s")
		cmd.Env = append(os.Environ(), variable+"="+dir)
		out, err := cmd.CombinedOutput()
		if err != nil || !bytes.Contains(out, []byte("child finished")) {
			t.Fatalf("%v\n%s", err, out)
		}
		if n := reference(t, filepath.Join(dir, "a.db"), "SELECT group_concat(n, '') FROM (SELECT n FROM t ORDER BY n)"); n != 1 {
			t.Fatalf("after shutdown the file holds %d, want only the committed 1", n)
		}
		return
	}

	path := filepath.Join(dir, "a.db")
	files := openFiles(t)
	writer := open(t, path, journal)
	must(t, exec(writer, "CREATE TABLE t(n); INSERT INTO t VALUES(1); BEGIN IMMEDIATE; INSERT INTO t VALUES(2)"))
	paused, err := prepare(writer, "INSERT INTO t VALUES(3),(4) RETURNING n")
	must(t, err)
	if ok, err := step(0, paused); !ok || err != nil {
		t.Fatal(ok, err)
	}

	// One call that a request can stop and one that has to finish by itself.
	cancellable, plain := open(t, path, journal), open(t, path, journal)
	request := startRequest(60000)
	stopped, finished := make(chan error, 1), make(chan error, 1)
	go func() {
		stopped <- insist(func() error { return execBytes(request, cancellable, []byte(endless)) })
	}()
	go func() {
		long := strings.Replace(endless, "FROM n)", "FROM n WHERE i<20000000)", 1)
		finished <- insist(func() error { return exec(plain, long) })
	}()
	for _, db := range []uint64{cancellable, plain} {
		for {
			if _, err := state(db); code(err) == inUse {
				break
			}
			if len(stopped)+len(finished) != 0 {
				t.Fatal("a query ended early")
			}
		}
	}
	// Opens keep arriving while the library shuts down.
	var openers sync.WaitGroup
	for i := range 4 {
		openers.Go(func() {
			for {
				db, err := openDB(0, []byte(filepath.Join(dir, fmt.Sprintf("%d.db", i))), journal)
				if code(err) == shutDown {
					return
				}
				if err == nil {
					err = closeDB(db)
				}
				if c := code(err); c != 0 && c != shutDown && c != badHandle {
					t.Errorf("open during shutdown: %v", err)
					return
				}
			}
		})
	}

	want(t, "shutdown under a running call", shutdown(0), busy)
	want(t, "cancelled by shutdown", <-stopped, interrupt)
	openers.Wait()
	want(t, "shutdown with only that call left", shutdown(0), busy)
	must(t, shutdown(30000))
	must(t, <-finished)
	must(t, shutdown(0))
	for _, db := range []uint64{writer, cancellable, plain} {
		refuseAll(t, "after shutdown", connectionCalls(db), badHandle)
	}
	refuseAll(t, "after shutdown", statementCalls(paused), badHandle)
	if _, err := openDB(0, []byte(path), journal); code(err) != shutDown {
		t.Fatal(err)
	}
	if c := releaseRequest(request); c != done {
		t.Fatalf("release after shutdown: %#x", c)
	}
	if now := openFiles(t); now != files {
		t.Fatalf("%d open files before, %d after", files, now)
	}
	fmt.Println("child finished")
}

func selfCommand(t *testing.T, args ...string) *osexec.Cmd {
	t.Helper()
	self, err := os.Executable()
	must(t, err)
	return osexec.Command(self, args...)
}

func openFiles(t *testing.T) int {
	t.Helper()
	dir, err := os.Open("/dev/fd")
	must(t, err)
	defer dir.Close()
	names, err := dir.Readdirnames(-1)
	must(t, err)
	return len(names)
}
