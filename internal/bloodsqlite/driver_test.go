//go:build bloodsqlite

package bloodsqlite

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"math/rand/v2"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"
)

// Everything the journal's statement cache requires of a connection.
var _ interface {
	driver.Conn
	driver.ConnBeginTx
	driver.ConnPrepareContext
	driver.ExecerContext
	driver.QueryerContext
	driver.Pinger
	driver.SessionResetter
	driver.Validator
} = (*conn)(nil)

var _ interface {
	driver.StmtExecContext
	driver.StmtQueryContext
} = (*stmt)(nil)

var bg = context.Background()

const (
	busyCode   = 5
	readOnly   = 8
	cannotOpen = 14
	foreignKey = 787
	uniqueKey  = 2067

	// Neither ends by itself. The first returns rows, the second none.
	endless = "WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n) SELECT i FROM n"
	forever = "WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n) SELECT count(*) FROM n"
)

func must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// openAt opens path the way the journal does. More parameters may follow.
func openAt(t testing.TB, path, params string) *sql.DB {
	t.Helper()
	db, err := sql.Open(Name, path+"?_foreign_keys=on&_busy_timeout=5000"+params)
	must(t, err)
	t.Cleanup(func() { must(t, db.Close()) })
	return db
}

// newDB returns an empty database and its path.
func newDB(t testing.TB) (*sql.DB, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "a.db")
	return openAt(t, path, "&_journal_mode=WAL"), path
}

type execer interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

type queryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func exec(t testing.TB, db execer, query string, args ...any) sql.Result {
	t.Helper()
	r, err := db.ExecContext(bg, query, args...)
	if err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return r
}

func value[T any](t testing.TB, db queryer, query string, args ...any) (v T) {
	t.Helper()
	if err := db.QueryRowContext(bg, query, args...).Scan(&v); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return v
}

func collect[T any](rows *sql.Rows, err error) ([]T, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var all []T
	for rows.Next() {
		var v T
		if err := rows.Scan(&v); err != nil {
			return all, err
		}
		all = append(all, v)
	}
	return all, rows.Err()
}

func wantCode(t testing.TB, what string, err error, code int) {
	t.Helper()
	var coded interface{ Code() int }
	if !errors.As(err, &coded) || coded.Code() != code {
		t.Fatalf("%s: got %v, want SQLite code %d", what, err, code)
	}
}

func wantIs(t testing.TB, what string, err, target error) {
	t.Helper()
	if !errors.Is(err, target) {
		t.Fatalf("%s: got %v, want %v", what, err, target)
	}
}

func TestDSN(t *testing.T) {
	plain := options{path: "/a b/%41#?.db"}
	uri := (&url.URL{Scheme: "file", Path: plain.path}).String()
	for dsn, want := range map[string]options{
		"a.db":                    {path: "a.db"},
		"/tmp/100%/b#1.db":        {path: "/tmp/100%/b#1.db"},
		uri:                       plain,
		uri + "?mode=ro":          {path: plain.path, mode: modeReadOnly},
		"file:rel%20.db?mode=rwc": {path: "rel .db"},
		"file://localhost/a.db?mode=ro&immutable=1&_busy_timeout=7": {path: "/a.db", mode: modeImmutable, busyMS: 7},
		"a.db?mode=rw&_foreign_keys=on&_busy_timeout=5000":          {path: "a.db", mode: modeExisting, foreignKeys: true, busyMS: 5000},
		"a.db?_foreign_keys=OFF&_journal_mode=wal&_busy_timeout=0":  {path: "a.db", wal: true},
		"file:/a%3Fmode=ro.db?_foreign_keys=1&mode=ro&immutable=0":  {path: "/a?mode=ro.db", mode: modeReadOnly, foreignKeys: true},
	} {
		if got, err := parseDSN(dsn); err != nil || got != want {
			t.Errorf("%s: %+v, %v, want %+v", dsn, got, err, want)
		}
	}
	for _, dsn := range []string{
		"", "?mode=ro", "file:", "file://host/a.db", "file:a.db#x", "file:a%zz.db", "a.db?mode=ro;x=%zz",
		"a.db?mode=memory", "a.db?mode=ro&mode=rw", "a.db?_txlock=immediate", "a.db?_foreign_key=on", "a.db?_foreign_keys=maybe",
		"a.db?_busy_timeout=-1", "a.db?_busy_timeout=2147483648", "a.db?_busy_timeout=", "a.db?_journal_mode=OFF",
		"a.db?mode=rw&_journal_mode=WAL", "a.db?immutable=1", "a.db?mode=rw&immutable=1", "a.db?mode=ro&immutable=yes",
	} {
		if c, err := NewConnector(dsn); err == nil {
			t.Errorf("%q accepted as %+v", dsn, c)
		}
	}
}

func TestOpenModes(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a b%41?#ü.db")
	uri := (&url.URL{Scheme: "file", Path: path}).String()

	missing := openAt(t, uri, "&mode=rw")
	wantCode(t, "existing-only open", missing.Ping(), cannotOpen)
	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the failed open left a file: %v", err)
	}

	db := openAt(t, uri, "&_journal_mode=WAL")
	exec(t, db, "CREATE TABLE t(n)")
	exec(t, db, "INSERT INTO t VALUES(1)")
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
	// Every physical connection, not only the first.
	for range 2 {
		c, err := db.Conn(bg)
		must(t, err)
		defer c.Close()
		for pragma, want := range map[string]string{"journal_mode": "wal", "synchronous": "2", "foreign_keys": "1",
			"busy_timeout": "5000", "cache_size": "-2000"} {
			if got := value[string](t, c, "PRAGMA "+pragma); got != want {
				t.Errorf("%s = %s, want %s", pragma, got, want)
			}
		}
	}

	live := openAt(t, uri, "&mode=ro")
	if n := value[int](t, live, "SELECT n FROM t"); n != 1 {
		t.Fatalf("a live reader saw %d from the WAL", n)
	}
	_, err := live.Exec("INSERT INTO t VALUES(2)")
	wantCode(t, "write through a reader", err, readOnly)

	static := filepath.Join(dir, "static.db")
	exec(t, db, "VACUUM INTO ?", static)
	before, err := os.ReadDir(dir)
	must(t, err)
	if n := value[int](t, openAt(t, static, "&mode=ro&immutable=1"), "SELECT n FROM t"); n != 1 {
		t.Fatal(n)
	}
	if after, err := os.ReadDir(dir); err != nil || len(after) != len(before) {
		t.Fatalf("an immutable reader changed the directory: %v, %v", after, err)
	}
}

func TestValues(t *testing.T) {
	db, _ := newDB(t)
	long := strings.Repeat("x", 3*bufferSize)
	for _, c := range []struct {
		in, want any
		class    string
	}{
		{nil, nil, "null"},
		{int64(math.MinInt64), int64(math.MinInt64), "integer"},
		{int64(math.MaxInt64), int64(math.MaxInt64), "integer"},
		{true, int64(1), "integer"},
		{false, int64(0), "integer"},
		{0.1, 0.1, "real"},
		{math.Inf(-1), math.Inf(-1), "real"},
		{math.SmallestNonzeroFloat64, math.SmallestNonzeroFloat64, "real"},
		{"", "", "text"},
		{"a\x00b", "a\x00b", "text"},
		{"\xff\xfe", "\xff\xfe", "text"},
		{long, long, "text"},
		{[]byte(nil), nil, "null"},
		{[]byte{}, []byte{}, "blob"},
		{[]byte{0, 255, 0}, []byte{0, 255, 0}, "blob"},
		{[]byte(long), []byte(long), "blob"},
	} {
		var got any
		var class string
		// The neighbours show a value read or written with the wrong length.
		var before, after int
		must(t, db.QueryRow("SELECT 7, ?1, typeof(?1), 9", c.in).Scan(&before, &got, &class, &after))
		if !reflect.DeepEqual(got, c.want) || class != c.class || before != 7 || after != 9 {
			t.Errorf("%.20q came back as %.20q, a %s, between %d and %d", c.in, got, class, before, after)
		}
	}
}

func TestArguments(t *testing.T) {
	db, _ := newDB(t)
	type result struct{ a, b, c string }
	for _, c := range []struct {
		query string
		args  []any
		want  string // the row, or the start of the error
	}{
		{"SELECT ?, ?, ?", []any{1, "two", 3.5}, "1 two 3.5"},
		{"SELECT ?1, ?1, ?2", []any{"x", "y"}, "x x y"},
		{"SELECT ?3, ?1, ?2", []any{"1", "2", "3"}, "3 1 2"},
		{"SELECT ?2, ?, ?1", []any{"1", "2", "3"}, "2 3 1"},
		// Slot 2 is in no expression, but it takes an argument.
		{"SELECT ?1, ?3, 0", []any{"1", "2", "3"}, "1 3 0"},
		{"SELECT ?1, ?3, 0", []any{"1", "2"}, "error"},
		{"SELECT ?, ?, ?", []any{1, 2}, "error"},
		{"SELECT ?, ?, ?", nil, "error"},
		{"SELECT ?, ?, 0", []any{1, 2, 3}, "error"},
		{"SELECT 1, 2, 3", []any{1}, "error"},
		{"SELECT :a, @b, $c", []any{1, 2, 3}, "error"},
		{"SELECT ?1, 2, 3", []any{sql.Named("a", 1)}, "error"},
		{"SELECT ?1, 2, 3", []any{time.Unix(0, 0)}, "error"},
	} {
		prepared, err := db.Prepare(c.query)
		must(t, err)
		for how, row := range map[string]*sql.Row{"prepared": prepared.QueryRow(c.args...), "direct": db.QueryRow(c.query, c.args...)} {
			var r result
			got := "error"
			if err := row.Scan(&r.a, &r.b, &r.c); err == nil {
				got = strings.Join([]string{r.a, r.b, r.c}, " ")
			}
			if got != c.want {
				t.Errorf("%s %s with %v: %q, want %q", how, c.query, c.args, got, c.want)
			}
		}
		must(t, prepared.Close())
	}
	// The connection's argument buffer is reused, so nothing may point into it.
	exec(t, db, "CREATE TABLE t(a TEXT, b BLOB)")
	insert, err := db.Prepare("INSERT INTO t VALUES(?, ?)")
	must(t, err)
	defer insert.Close()
	for i := range 3 {
		_, err := insert.Exec(fmt.Sprint("text", i), []byte(fmt.Sprint("blob", i)))
		must(t, err)
	}
	if got := value[string](t, db, "SELECT group_concat(a || b) FROM t"); got != "text0blob0,text1blob1,text2blob2" {
		t.Fatal(got)
	}
}

func TestRowsAcrossBatches(t *testing.T) {
	db, _ := newDB(t)
	exec(t, db, `CREATE TABLE t(id INTEGER PRIMARY KEY, s TEXT);
		WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<3000)
		INSERT INTO t SELECT i, substr(hex(zeroblob(200)), 1, i*37%400) || i FROM n;
		UPDATE t SET s = hex(zeroblob(50000)) || id WHERE id IN (1, 2, 40, 2000, 3000)`)
	db.SetMaxOpenConns(1)
	text := func(id int) string {
		n := id * 37 % 400
		if id == 1 || id == 2 || id == 40 || id == 2000 || id == 3000 {
			n = 100000
		}
		return strings.Repeat("0", n) + fmt.Sprint(id)
	}
	stmt, err := db.Prepare("SELECT id, s FROM t WHERE id >= ? ORDER BY id")
	must(t, err)
	defer stmt.Close()
	// Stop at every kind of place: before a row, inside the small batches, in
	// the large ones and after the end. Each leaves the statement reusable.
	for _, stop := range []int{0, 1, 2, 33, 34, 500, 2999, 3000, 3001} {
		rows, err := stmt.Query(1)
		must(t, err)
		id := 0
		for id < stop && rows.Next() {
			id++
			var got int
			var s string
			must(t, rows.Scan(&got, &s))
			if got != id || s != text(id) {
				t.Fatalf("row %d has id %d and %d bytes", id, got, len(s))
			}
		}
		must(t, rows.Err())
		must(t, rows.Close())
		if id != min(stop, 3000) {
			t.Fatalf("%d rows, want %d", id, min(stop, 3000))
		}
	}
	if db.Stats().OpenConnections != 1 {
		t.Fatal("a connection was replaced")
	}
	// None at all.
	if ids, err := collect[int](db.Query("SELECT id FROM t WHERE id > 3000")); err != nil || ids != nil {
		t.Fatal(ids, err)
	}
}

// A caller that wants one row does not pay for finding the next.
func TestFirstRowComesAlone(t *testing.T) {
	db, _ := newDB(t)
	ctx, cancel := context.WithTimeout(bg, 20*time.Second)
	defer cancel()
	var i int
	must(t, db.QueryRowContext(ctx, endless+" WHERE i = 3").Scan(&i))
	if i != 3 {
		t.Fatal(i)
	}
}

func TestRowsBeforeAnErrorAreDelivered(t *testing.T) {
	db, _ := newDB(t)
	db.SetMaxOpenConns(1)
	stmt, err := db.Prepare(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<900)
		SELECT CASE WHEN i = ? THEN abs(-9223372036854775807 - 1) ELSE i END FROM n`)
	must(t, err)
	defer stmt.Close()
	for _, bad := range []int{1, 2, 20, 33, 34, 700} {
		got, err := collect[int](stmt.Query(bad))
		wantCode(t, fmt.Sprint("overflow in row ", bad), err, 1)
		if len(got) != bad-1 || len(got) > 0 && got[bad-2] != bad-1 {
			t.Fatalf("%d rows before the error in row %d", len(got), bad)
		}
		if got, err := collect[int](stmt.Query(0)); err != nil || len(got) != 900 {
			t.Fatalf("the statement did not recover: %d rows, %v", len(got), err)
		}
	}
}

func TestNestedAndRecompiledStatements(t *testing.T) {
	db, _ := newDB(t)
	exec(t, db, "CREATE TABLE t(n); INSERT INTO t VALUES(1), (2), (3)")
	c, err := db.Conn(bg)
	must(t, err)
	defer c.Close()
	stmt, err := c.PrepareContext(bg, "SELECT * FROM t ORDER BY n")
	must(t, err)
	defer stmt.Close()
	outer, err := stmt.Query()
	must(t, err)
	var seen []int
	for outer.Next() {
		var n int
		must(t, outer.Scan(&n))
		inner, err := collect[int](stmt.Query())
		if err != nil || len(inner) != 3 {
			t.Fatalf("inner rows %v, %v", inner, err)
		}
		seen = append(seen, n)
	}
	must(t, outer.Err())
	must(t, outer.Close())
	if fmt.Sprint(seen) != "[1 2 3]" {
		t.Fatalf("outer rows %v", seen)
	}

	// Rows closed early leave the same statement ready for other arguments, and
	// it can write while rows of an earlier run are open.
	limited, err := c.PrepareContext(bg, "SELECT n FROM t WHERE n >= ? ORDER BY n")
	must(t, err)
	defer limited.Close()
	add, err := c.PrepareContext(bg, "INSERT INTO t VALUES(?) RETURNING n")
	must(t, err)
	defer add.Close()
	for want := 1; want <= 3; want++ {
		rows, err := limited.Query(want)
		must(t, err)
		var n int
		if !rows.Next() || rows.Scan(&n) != nil || n != want {
			t.Fatalf("got %d, want %d, %v", n, want, rows.Err())
		}
		if _, err := limited.Exec(want); err != nil {
			t.Fatalf("exec with open rows: %v", err)
		}
		must(t, rows.Close())
	}
	returned, err := add.Query(4)
	must(t, err)
	_, err = add.Exec(5)
	must(t, err)
	must(t, returned.Close())
	if n := value[int](t, c, "SELECT sum(n) FROM t WHERE n > 3"); n != 4+5 {
		t.Fatalf("added rows sum to %d", n)
	}
	exec(t, c, "DELETE FROM t WHERE n > 3")

	exec(t, c, `ALTER TABLE t ADD COLUMN "a rather long name, longer than most, and with ünicode in it as well as a comma" DEFAULT 'new'`)
	rows, err := stmt.Query()
	must(t, err)
	defer rows.Close()
	names, err := rows.Columns()
	if err != nil || len(names) != 2 || names[0] != "n" || !strings.HasPrefix(names[1], "a rather") || !strings.HasSuffix(names[1], "comma") {
		t.Fatalf("columns %q, %v", names, err)
	}
	var n int
	var added string
	if !rows.Next() || rows.Scan(&n, &added) != nil || n != 1 || added != "new" {
		t.Fatal(n, added, rows.Err())
	}
}

func TestResults(t *testing.T) {
	db, _ := newDB(t)
	exec(t, db, "CREATE TABLE t(id INTEGER PRIMARY KEY, n UNIQUE)")
	want := func(r sql.Result, changes, id int64) {
		t.Helper()
		c, err := r.RowsAffected()
		must(t, err)
		i, err := r.LastInsertId()
		must(t, err)
		if c != changes || i != id {
			t.Fatalf("%d changes, rowid %d, want %d and %d", c, i, changes, id)
		}
	}
	want(exec(t, db, "INSERT INTO t VALUES(41, 1), (42, 2)"), 2, 42)
	want(exec(t, db, "INSERT INTO t(n) VALUES(?)", 3), 1, 43)
	want(exec(t, db, "INSERT OR IGNORE INTO t(n) VALUES(?)", 3), 0, 43)
	want(exec(t, db, "UPDATE t SET n = n + 10"), 3, 43)
	want(exec(t, db, "INSERT INTO t(n) VALUES(?), (?) RETURNING id", 4, 5), 2, 45)
	want(exec(t, db, "DELETE FROM t WHERE id > ?", 100), 0, 45)
	want(exec(t, db, "DELETE FROM t"), 5, 45)
}

func TestReturningCompletesTheWrite(t *testing.T) {
	db, path := newDB(t)
	other := openAt(t, path, "&mode=rw")
	exec(t, db, `CREATE TABLE p(id INTEGER PRIMARY KEY);
		CREATE TABLE t(id INTEGER PRIMARY KEY, s TEXT, p REFERENCES p(id) DEFERRABLE INITIALLY DEFERRED)`)
	const many = `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<2000)
		INSERT INTO t(s, p) SELECT hex(zeroblob(20)) || i, ? FROM n RETURNING id`
	c, err := db.Conn(bg)
	must(t, err)
	defer c.Close()
	stmt, err := c.PrepareContext(bg, many)
	must(t, err)
	defer stmt.Close()

	rows, err := stmt.Query(nil)
	must(t, err)
	if !rows.Next() {
		t.Fatal(rows.Err())
	}
	// Committed and unlocked while the rows are still open.
	if n := value[int](t, other, "SELECT count(*) FROM t"); n != 2000 {
		t.Fatalf("another connection sees %d rows", n)
	}
	exec(t, other, "DELETE FROM t WHERE id > 2")
	exec(t, c, "DELETE FROM t WHERE id = 1")
	n := 1
	for ; rows.Next(); n++ {
	}
	must(t, errors.Join(rows.Err(), rows.Close()))
	if n != 2000 {
		t.Fatalf("%d rows returned", n)
	}

	// A commit that fails after the first row is a failed query.
	_, err = stmt.Query(99)
	wantCode(t, "RETURNING with a missing parent", err, foreignKey)
	if n := value[int](t, other, "SELECT count(*) FROM t"); n != 1 {
		t.Fatalf("%d rows after the failed write", n)
	}
}

func TestCodes(t *testing.T) {
	db, _ := newDB(t)
	exec(t, db, `CREATE TABLE p(id INTEGER PRIMARY KEY, u UNIQUE, c CHECK(c > 0));
		CREATE TABLE k(p REFERENCES p(id));
		CREATE TRIGGER no BEFORE DELETE ON p BEGIN SELECT RAISE(ABORT, 'kept'); END;
		INSERT INTO p VALUES(1, 1, 1)`)
	for query, code := range map[string]int{
		"INSERT INTO p VALUES(2, 1, 1)": uniqueKey,
		"INSERT INTO p VALUES(1, 2, 1)": 1555,
		"INSERT INTO p VALUES(2, 2, 0)": 275,
		"INSERT INTO k VALUES(9)":       foreignKey,
		"DELETE FROM p":                 1811,
		"SELECT nothing":                1,
		"SELEC 1":                       1,
	} {
		_, err := db.Exec(query)
		wantCode(t, query, err, code)
		stmt, err := db.Prepare(query)
		if err == nil {
			_, err = stmt.Exec()
			must(t, stmt.Close())
		}
		wantCode(t, "prepared "+query, err, code)
	}
	// A failure of the library must not pass for a SQLite result.
	_, err := db.Exec("SELECT 1\x00")
	var library *LibraryError
	var coded interface{ Code() int }
	if !errors.As(err, &library) || library.ID != 1001 || errors.As(err, &coded) {
		t.Fatalf("embedded NUL: %v", err)
	}
}

func TestScripts(t *testing.T) {
	db, _ := newDB(t)
	const script = `CREATE TABLE IF NOT EXISTS t(n); -- a; comment
		CREATE TRIGGER IF NOT EXISTS twice AFTER INSERT ON t WHEN NEW.n < 100 BEGIN
			INSERT INTO t VALUES(NEW.n + 100); SELECT 1; END;
		INSERT INTO t VALUES(1); /* the end; */ `
	exec(t, db, script)
	stmt, err := db.Prepare(script)
	must(t, err)
	for range 2 {
		_, err := stmt.Exec()
		must(t, err)
	}
	must(t, stmt.Close())
	if s := value[string](t, db, "SELECT group_concat(n) FROM t"); s != "1,101,1,101,1,101" {
		t.Fatal(s)
	}
	_, err = db.Exec("DELETE FROM t; INSERT INTO t VALUES(200); INSERT INTO nowhere VALUES(1); INSERT INTO t VALUES(201)")
	wantCode(t, "script", err, 1)
	if s := value[string](t, db, "SELECT group_concat(n) FROM t"); s != "200" {
		t.Fatalf("%s after a script failed in its third statement", s)
	}
	for _, empty := range []string{"", " ; ", "-- nothing"} {
		exec(t, db, empty)
		stmt, err := db.Prepare(empty)
		must(t, err)
		_, err = stmt.Exec()
		must(t, errors.Join(err, stmt.Close()))
	}
	// Nothing of these runs.
	for _, c := range []struct {
		query string
		args  []any
	}{
		{"INSERT INTO t VALUES(?); INSERT INTO t VALUES(?)", []any{300, 301}},
		{"INSERT INTO t VALUES(302); INSERT INTO t VALUES(303)", []any{1}},
		{"INSERT INTO t VALUES(?)", nil},
		{"INSERT INTO t VALUES(?); SELECT 1", nil},
	} {
		if _, err := db.Exec(c.query, c.args...); err == nil {
			t.Errorf("%s with %v ran", c.query, c.args)
		}
	}
	if rows, err := db.Query("INSERT INTO t VALUES(304) RETURNING n; SELECT 1"); err == nil {
		rows.Close()
		t.Error("a script returned rows")
	}
	if n := value[int](t, db, "SELECT count(*) FROM t"); n != 1 {
		t.Fatalf("%d rows after refused scripts", n)
	}
}

func TestAbandonedPragmaLeavesForeignKeysEnabled(t *testing.T) {
	db, _ := newDB(t)
	db.SetMaxOpenConns(1)
	c, err := db.Conn(bg)
	must(t, err)
	stmt, err := c.PrepareContext(bg, "PRAGMA foreign_keys=OFF")
	must(t, err)
	must(t, stmt.Close())
	must(t, c.Close())

	if value[int](t, db, "PRAGMA foreign_keys") != 1 {
		t.Fatal("unexecuted statement disabled foreign keys for the next borrower")
	}
}

// SQLite applies this while compiling, so it has to compile a kept statement
// again for every later run, also when a request guards the settings.
func TestKeptPragmaAppliesEveryTime(t *testing.T) {
	db, _ := newDB(t)
	for _, ctx := range []context.Context{bg, withCancel(t)} {
		c, err := db.Conn(ctx)
		must(t, err)
		kept := map[int]*sql.Stmt{}
		for round := range 3 {
			for _, want := range []int{0, 5000} {
				if kept[want] == nil {
					kept[want], err = c.PrepareContext(ctx, fmt.Sprint("PRAGMA busy_timeout = ", want))
					must(t, err)
					defer kept[want].Close()
				}
				_, err := kept[want].ExecContext(ctx)
				must(t, err)
				if ms := value[int](t, c, "PRAGMA busy_timeout"); ms != want {
					t.Fatalf("round %d: timeout %d, want %d", round, ms, want)
				}
			}
		}
		must(t, c.Close())
	}
}

func withCancel(t testing.TB) context.Context {
	ctx, cancel := context.WithCancel(bg)
	t.Cleanup(cancel)
	return ctx
}

func after(d time.Duration) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(bg)
	time.AfterFunc(d, cancel)
	return ctx, cancel
}

func TestCancellation(t *testing.T) {
	db, path := newDB(t)
	exec(t, db, "CREATE TABLE t(n)")
	db.SetMaxOpenConns(1)
	id := func() (c *conn) {
		s, err := db.Conn(bg)
		must(t, err)
		defer s.Close()
		must(t, s.Raw(func(dc any) error { c = dc.(*conn); return nil }))
		return c
	}
	first := id()
	const insertForever = "INSERT INTO t " + forever
	for name, run := range map[string]func(context.Context) error{
		"exec": func(ctx context.Context) error { _, err := db.ExecContext(ctx, insertForever); return err },
		"exec with ?": func(ctx context.Context) error {
			_, err := db.ExecContext(ctx, insertForever+" WHERE i > ?", 0)
			return err
		},
		"first row": func(ctx context.Context) error { _, err := collect[int](db.QueryContext(ctx, forever)); return err },
		"returning": func(ctx context.Context) error {
			_, err := collect[int](db.QueryContext(ctx, insertForever+" RETURNING n"))
			return err
		},
		"while reading": func(ctx context.Context) error {
			// Three rows, then a search without end, which a later batch runs into.
			live := ctx.Err() == nil
			got, err := collect[int](db.QueryContext(ctx, endless+" WHERE i < 4"))
			if live && len(got) == 0 {
				t.Error("cancelled before the first row")
			}
			return err
		},
	} {
		ctx, cancel := after(30 * time.Millisecond)
		start := time.Now()
		wantIs(t, name, run(ctx), context.Canceled)
		cancel()
		if d := time.Since(start); d < 25*time.Millisecond || d > 5*time.Second {
			t.Errorf("%s: cancelled after %v", name, d)
		}
		wantIs(t, name+" on a cancelled context", run(ctx), context.Canceled)
		ctx, cancel = context.WithTimeout(bg, 30*time.Millisecond)
		deadline, _ := ctx.Deadline()
		wantIs(t, name+" with a deadline", run(ctx), context.DeadlineExceeded)
		if early := time.Until(deadline); early > 0 {
			t.Errorf("%s expired %v early", name, early)
		}
		cancel()
		if n := value[int](t, db, "SELECT count(*) FROM t"); n != 0 {
			t.Fatalf("%s stored %d rows", name, n)
		}
	}
	if id() != first {
		t.Error("cancelling cost a connection")
	}

	// Waiting for a lock.
	other := openAt(t, path, "&mode=rw")
	holder, err := other.Conn(bg)
	must(t, err)
	defer holder.Close()
	exec(t, holder, "BEGIN IMMEDIATE")
	for name, make := range map[error]func() (context.Context, context.CancelFunc){
		context.DeadlineExceeded: func() (context.Context, context.CancelFunc) { return context.WithTimeout(bg, 30*time.Millisecond) },
		context.Canceled:         func() (context.Context, context.CancelFunc) { return after(30 * time.Millisecond) },
	} {
		ctx, cancel := make()
		start := time.Now()
		_, err := db.ExecContext(ctx, "INSERT INTO t VALUES(1)")
		cancel()
		wantIs(t, "waiting for a lock", err, name)
		if d := time.Since(start); d > 3*time.Second {
			t.Errorf("stopped waiting after %v", d)
		}
	}
	short, err := sql.Open(Name, path+"?_busy_timeout=20")
	must(t, err)
	defer short.Close()
	_, err = short.ExecContext(withCancel(t), "INSERT INTO t VALUES(1)")
	wantCode(t, "contention", err, busyCode)
	exec(t, holder, "ROLLBACK")
	exec(t, db, "INSERT INTO t VALUES(1)")
}

// The library keeps a request until it is released, on every path. Numbers
// count up, so a new one bounds all that this process has used.
func TestRequestsAreReleased(t *testing.T) {
	db, _ := newDB(t)
	ctx := withCancel(t)
	_, err := db.ExecContext(ctx, "CREATE TABLE t(n UNIQUE); INSERT INTO t VALUES(1)")
	must(t, err)
	_, err = db.ExecContext(ctx, "INSERT INTO t VALUES(?)", 1)
	wantCode(t, "duplicate", err, uniqueKey)
	_, err = db.QueryContext(ctx, "SELECT nothing")
	if err == nil {
		t.Fatal("unknown column accepted")
	}
	_, err = collect[int](db.QueryContext(ctx, "INSERT INTO t VALUES(2), (3) RETURNING n"))
	must(t, err)
	rows, err := db.QueryContext(ctx, endless)
	must(t, err)
	for range 100 {
		rows.Next()
	}
	must(t, rows.Close())

	last, err := startRequest(ctx)
	must(t, err)
	if last.id < 7 || !last.end() || last.end() {
		t.Fatalf("request %d was not released exactly once", last.id)
	}
	for id := handle(1); id < last.id; id++ {
		if (request{id, func() bool { return true }}).end() {
			t.Errorf("request %d was never released", id)
		}
	}
}

// A cancellation that comes too late must not reach the next user of the
// connection, and must not turn a finished write into a failure.
func TestLateCancellation(t *testing.T) {
	db, _ := newDB(t)
	exec(t, db, "CREATE TABLE t(worker, n)")
	const workers, rounds = 4, 400
	db.SetMaxOpenConns(2) // connections change hands
	var wg sync.WaitGroup
	for w := range workers {
		wg.Go(func() {
			random := rand.New(rand.NewPCG(1, uint64(w)))
			stored := 0
			for n := range rounds {
				ctx, cancel := context.WithCancel(bg)
				timer := time.AfterFunc(time.Duration(random.IntN(120))*time.Microsecond, cancel)
				_, err := db.ExecContext(ctx, "INSERT INTO t VALUES(?, ?)", w, n)
				if err == nil {
					stored++
				} else if !errors.Is(err, context.Canceled) {
					t.Errorf("worker %d: %v", w, err)
				}
				var count int
				if err := db.QueryRowContext(bg, "SELECT count(*) FROM t WHERE worker = ?", w).Scan(&count); err != nil || count != stored {
					t.Errorf("worker %d stored %d rows, sees %d, %v", w, stored, count, err)
				}
				timer.Stop()
				cancel()
			}
		})
	}
	wg.Wait()
}

func TestTransactions(t *testing.T) {
	db, path := newDB(t)
	other := openAt(t, path, "&mode=rw")
	exec(t, db, `CREATE TABLE p(id INTEGER PRIMARY KEY);
		CREATE TABLE t(n UNIQUE, p REFERENCES p(id) DEFERRABLE INITIALLY DEFERRED)`)
	stored := func() string {
		t.Helper()
		return value[string](t, other, "SELECT coalesce(group_concat(n ORDER BY n), '') FROM t")
	}

	tx, err := db.Begin()
	must(t, err)
	exec(t, tx, "INSERT INTO t(n) VALUES(1)")
	exec(t, tx, "SAVEPOINT a")
	exec(t, tx, "INSERT INTO t(n) VALUES(2)")
	exec(t, tx, "SAVEPOINT b")
	if n := value[int](t, tx, "INSERT INTO t(n) VALUES(3), (4) RETURNING n"); n != 3 {
		t.Fatal(n)
	}
	exec(t, tx, "ROLLBACK TO b")
	exec(t, tx, "INSERT INTO t(n) VALUES(5)")
	_, err = tx.Exec("INSERT INTO t(n) VALUES(6), (5)")
	wantCode(t, "duplicate in a savepoint", err, uniqueKey)
	exec(t, tx, "RELEASE a")
	exec(t, tx, "INSERT INTO t(n) VALUES(7)")
	if s := stored(); s != "" {
		t.Fatalf("another connection sees %s before the commit", s)
	}
	must(t, tx.Commit())
	if s := stored(); s != "1,2,5,7" {
		t.Fatalf("stored %s", s)
	}

	tx, err = db.BeginTx(withCancel(t), nil)
	must(t, err)
	exec(t, tx, "DELETE FROM t")
	must(t, tx.Rollback())

	// A failed commit ends the transaction and frees the writer lock.
	db.SetMaxOpenConns(1)
	tx, err = db.Begin()
	must(t, err)
	exec(t, tx, "INSERT INTO t VALUES(8, 99)")
	wantCode(t, "commit", tx.Commit(), foreignKey)
	exec(t, other, "INSERT INTO t(n) VALUES(9)")
	if s := stored(); s != "1,2,5,7,9" {
		t.Fatalf("stored %s", s)
	}
	exec(t, db, "INSERT INTO t(n) VALUES(10)")
	// Also on a connection that the caller holds, which the pool cannot replace.
	c, err := db.Conn(bg)
	must(t, err)
	tx, err = c.BeginTx(bg, nil)
	must(t, err)
	exec(t, tx, "INSERT INTO t VALUES(8, 99)")
	wantCode(t, "commit", tx.Commit(), foreignKey)
	tx, err = c.BeginTx(bg, nil)
	must(t, err)
	must(t, tx.Rollback())
	must(t, c.Close())

	// A cancelled context ends the whole transaction.
	ctx, cancel := context.WithCancel(bg)
	tx, err = db.BeginTx(ctx, nil)
	must(t, err)
	exec(t, tx, "INSERT INTO t(n) VALUES(11)")
	cancel()
	exec(t, db, "INSERT INTO t(n) VALUES(12)") // waits for the only connection
	if s := stored(); s != "1,2,5,7,9,10,12" {
		t.Fatalf("stored %s", s)
	}
}

// SQLite ends the transaction when a write inside it is interrupted. What the
// caller does next must not be committed statement by statement.
func TestStatementsAfterALostTransaction(t *testing.T) {
	db, _ := newDB(t)
	db.SetMaxOpenConns(1)
	exec(t, db, "CREATE TABLE t(n UNIQUE)")
	for name, lose := range map[string]func(*sql.Tx) error{
		"cancelled": func(tx *sql.Tx) error {
			ctx, cancel := after(20 * time.Millisecond)
			defer cancel()
			_, err := tx.ExecContext(ctx, "INSERT INTO t "+endless+" WHERE i > 1")
			if !errors.Is(err, context.Canceled) {
				return nil
			}
			return err
		},
		"conflict": func(tx *sql.Tx) error {
			_, err := tx.Exec("INSERT OR ROLLBACK INTO t VALUES(1)")
			return err
		},
	} {
		for _, commit := range []bool{true, false} {
			tx, err := db.Begin()
			must(t, err)
			exec(t, tx, "INSERT INTO t VALUES(1)")
			prepared, err := tx.Prepare("INSERT INTO t VALUES(2)")
			must(t, err)
			if err := lose(tx); err == nil {
				t.Fatalf("%s: no error", name)
			}
			_, err = tx.Exec("INSERT INTO t VALUES(3)")
			wantCode(t, name+": exec", err, abortRollback)
			_, err = prepared.Exec()
			wantCode(t, name+": prepared", err, abortRollback)
			wantCode(t, name+": query", tx.QueryRow("INSERT INTO t VALUES(4) RETURNING n").Scan(new(int)), abortRollback)
			// Only the methods of the sql.Tx end it.
			_, err = tx.Exec("ROLLBACK")
			wantCode(t, name+": rollback statement", err, abortRollback)
			_, err = tx.Exec("INSERT INTO t VALUES(5)")
			wantCode(t, name+": after the rollback statement", err, abortRollback)
			if commit {
				wantCode(t, name+": commit", tx.Commit(), abortRollback)
			} else {
				must(t, tx.Rollback())
			}
			if n := value[int](t, db, "SELECT count(*) FROM t"); n != 0 {
				t.Fatalf("%s: stored %d rows", name, n)
			}
		}
	}
}

// The journal opens its transactions with a statement on a connection, not with
// BeginTx, and its statement cache prepares that statement.
func TestStatementsAfterALostStatementTransaction(t *testing.T) {
	db, _ := newDB(t)
	db.SetMaxOpenConns(1)
	exec(t, db, "CREATE TABLE t(n UNIQUE)")
	// Run query on c in one of the two ways, always prepared again.
	run := func(c *sql.Conn, prepared bool, query string) error {
		if !prepared {
			_, err := c.ExecContext(bg, query)
			return err
		}
		stmt, err := c.PrepareContext(bg, query)
		if err != nil {
			return err
		}
		defer stmt.Close()
		_, err = stmt.Exec()
		return err
	}
	for _, tc := range []struct{ begin, rollback string }{
		{"BEGIN IMMEDIATE", "ROLLBACK"},
		{"begin", "ROLLBACK"},
		{"begin", "ROLLBACK /* cleanup"},
		{"SAVEPOINT s", "ROLLBACK"},
		{"/* why */ BEGIN", "ROLLBACK /* cleanup */"},
		{"-- why\n BEGIN", "-- cleanup\nrollback/**/transaction; -- done"},
	} {
		for _, prepared := range []bool{false, true} {
			for _, cancelled := range []bool{false, true} {
				name := fmt.Sprintf("%q prepared=%v cancelled=%v", tc, prepared, cancelled)
				c, err := db.Conn(bg)
				must(t, err)
				kept, err := c.PrepareContext(bg, "INSERT INTO t VALUES(2)")
				must(t, err)
				must(t, run(c, prepared, tc.begin))
				// Prepared for its argument. After a script or a failure the driver
				// looks at the transaction anyway, so the case without either
				// before the failure that counts is the one that shows a missed
				// begin.
				exec(t, c, "INSERT INTO t VALUES(?)", 1)
				if cancelled {
					_, err = c.ExecContext(bg, "INSERT INTO t VALUES(1)")
					wantCode(t, name+": duplicate", err, uniqueKey)
					exec(t, c, "INSERT INTO t VALUES(5)") // the transaction goes on
					ctx, cancel := after(20 * time.Millisecond)
					_, err = c.ExecContext(ctx, "INSERT INTO t "+endless+" WHERE i > 5")
					cancel()
					wantIs(t, name, err, context.Canceled)
				} else {
					_, err = c.ExecContext(bg, "INSERT OR ROLLBACK INTO t VALUES(1)")
					wantCode(t, name, err, uniqueKey)
				}

				for _, query := range []string{
					"INSERT INTO t VALUES(3)", "ROLLBACK TO s", "SAVEPOINT s", "COMMIT", "END",
					"/* ROLLBACK */ INSERT INTO t VALUES(3)", "ROLL/**/BACK", "ROLLBACK /*",
					"ROLLBACK; INSERT INTO t VALUES(3)", "ROLLBACK /* cleanup */ TO s /* end */",
				} {
					wantCode(t, name+": "+query, run(c, prepared, query), abortRollback)
				}
				_, err = kept.Exec()
				wantCode(t, name+": kept statement", err, abortRollback)
				wantCode(t, name+": query", c.QueryRowContext(bg, "INSERT INTO t VALUES(4) RETURNING n").Scan(new(int)), abortRollback)
				_, err = c.BeginTx(bg, nil)
				wantCode(t, name+": begin", err, abortRollback)

				// The caller's ROLLBACK acknowledges it, once.
				must(t, run(c, prepared, tc.rollback))
				wantCode(t, name+": second rollback", run(c, prepared, " rollback transaction ; "), 1)
				if n := value[int](t, c, "SELECT count(*) FROM t"); n != 0 {
					t.Fatalf("%s: stored %d rows", name, n)
				}
				_, err = kept.Exec()
				must(t, err)
				exec(t, c, "DELETE FROM t")
				must(t, kept.Close())
				must(t, c.Close())
			}
		}
	}
}

// The driver's idea of an open transaction must also end with it, or a failure
// outside any would stop the connection.
func TestFailuresOutsideATransaction(t *testing.T) {
	db, _ := newDB(t)
	exec(t, db, "CREATE TABLE t(n UNIQUE); INSERT INTO t VALUES(0)")
	c, err := db.Conn(bg)
	must(t, err)
	defer c.Close()
	n := 0
	for _, script := range []string{"BEGIN; COMMIT", "SAVEPOINT s; RELEASE s", "BEGIN; ROLLBACK", "BEGIN; END TRANSACTION"} {
		first, last, _ := strings.Cut(script, "; ")
		for _, prepared := range []bool{false, true} {
			for _, query := range []string{first, last} {
				if prepared {
					stmt, err := c.PrepareContext(bg, query)
					must(t, err)
					_, err = stmt.Exec()
					must(t, errors.Join(err, stmt.Close()))
				} else {
					exec(t, c, query)
				}
			}
			_, err := c.ExecContext(bg, "INSERT INTO t VALUES(0)")
			wantCode(t, "after "+script, err, uniqueKey)
			n++
			exec(t, c, "INSERT INTO t VALUES(?)", n)
		}
	}
	// A script can fail after it has opened one.
	_, err = c.ExecContext(bg, "BEGIN; INSERT INTO t VALUES(100); INSERT INTO t VALUES(0)")
	wantCode(t, "script", err, uniqueKey)
	_, err = c.ExecContext(bg, "INSERT OR ROLLBACK INTO t VALUES(0)")
	wantCode(t, "conflict", err, uniqueKey)
	_, err = c.ExecContext(bg, "INSERT INTO t VALUES(101)")
	wantCode(t, "after the conflict", err, abortRollback)
	exec(t, c, "ROLLBACK")
	if got := value[int](t, c, "SELECT count(*) FROM t"); got != n+1 {
		t.Fatalf("%d rows, want %d", got, n+1)
	}
}

// Who returns a connection without acknowledging the lost transaction may not
// have restored its settings either.
func TestPoolRefusesUnacknowledgedLostTransactions(t *testing.T) {
	db, _ := newDB(t)
	db.SetMaxOpenConns(1)
	exec(t, db, "CREATE TABLE t(n UNIQUE); INSERT INTO t VALUES(1)")
	c, err := db.Conn(bg)
	must(t, err)
	exec(t, c, "CREATE TEMP TABLE mark(n)")
	exec(t, c, "BEGIN IMMEDIATE")
	_, err = c.ExecContext(bg, "INSERT OR ROLLBACK INTO t VALUES(1)")
	wantCode(t, "conflict", err, uniqueKey)
	must(t, c.Close())
	if n := value[int](t, db, "SELECT count(*) FROM sqlite_temp_master"); n != 0 {
		t.Fatal("the connection was used again")
	}
	exec(t, db, "INSERT INTO t VALUES(2)")
}

func TestPoolRefusesOpenTransactions(t *testing.T) {
	db, path := newDB(t)
	exec(t, db, "CREATE TABLE t(n)")
	c, err := db.Conn(bg)
	must(t, err)
	exec(t, c, "BEGIN IMMEDIATE")
	exec(t, c, "INSERT INTO t VALUES(1)")
	must(t, c.Close())
	short, err := sql.Open(Name, path+"?_busy_timeout=0")
	must(t, err)
	defer short.Close()
	exec(t, short, "INSERT INTO t VALUES(2)")
	if n := value[int](t, db, "SELECT sum(n) FROM t"); n != 2 {
		t.Fatalf("sum %d, want only the second write", n)
	}
}

// After a trap nobody knows what the call did. It must not be repeated and
// the connection must not serve anyone else.
func TestTrap(t *testing.T) {
	db, path := newDB(t)
	exec(t, db, "CREATE TABLE t(n)")
	other := openAt(t, path, "&mode=rw")
	exec(t, other, "INSERT INTO t VALUES(1)")

	var broken string // a null pointer with a length, which Blood refuses with a trap
	*(*[2]uintptr)(unsafe.Pointer(&broken)) = [2]uintptr{0, 1}
	c, err := db.Conn(bg)
	must(t, err)
	exec(t, c, "BEGIN IMMEDIATE")
	exec(t, c, "INSERT INTO t VALUES(2)")
	var first *conn
	err = c.Raw(func(dc any) error {
		first = dc.(*conn)
		_, err := first.script(bg, broken)
		return err
	})
	var library *LibraryError
	if !errors.As(err, &library) || library.ID != 1016 || errors.Is(err, driver.ErrBadConn) {
		t.Fatalf("trap: %v", err)
	}
	_, err = c.ExecContext(bg, "INSERT INTO t VALUES(3)")
	if !errors.As(err, &library) || errors.Is(err, driver.ErrBadConn) {
		t.Fatalf("after the trap: %v", err)
	}
	must(t, c.Close())
	if err := first.ResetSession(bg); err != driver.ErrBadConn {
		t.Fatalf("the connection could be used again: %v", err)
	}
	// Closing it rolled back and freed the lock.
	exec(t, other, "INSERT INTO t VALUES(4)")
	exec(t, db, "INSERT INTO t VALUES(5)")
	if n := value[int](t, db, "SELECT sum(n) FROM t"); n != 10 {
		t.Fatalf("sum %d, want 1+4+5", n)
	}
}

func TestConcurrentUse(t *testing.T) {
	db, _ := newDB(t)
	exec(t, db, "CREATE TABLE t(worker, n)")
	insert, err := db.Prepare("INSERT INTO t VALUES(?, ?)")
	must(t, err)
	defer insert.Close()
	sum, err := db.Prepare("SELECT n FROM t WHERE worker = ? ORDER BY n")
	must(t, err)
	defer sum.Close()
	const workers, rounds = 8, 60
	var wg sync.WaitGroup
	for w := range workers {
		wg.Go(func() {
			ctx := withCancel(t)
			for n := range rounds {
				if _, err := insert.ExecContext(ctx, w, n); err != nil {
					t.Error(err)
					return
				}
				got, err := collect[int](sum.QueryContext(ctx, w))
				if err != nil || len(got) != n+1 || got[n] != n {
					t.Errorf("worker %d reads %v after %d, %v", w, got, n, err)
					return
				}
			}
		})
	}
	wg.Wait()
}
