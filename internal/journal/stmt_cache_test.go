package journal

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"

	"github.com/zachjustice/quality-flipping-algorithm/internal/sqlitedriver"
)

// countingConnector wraps the real sqlite connector and counts what reaches
// SQLite: statements prepared, and statements prepared but not yet closed.
type countingConnector struct {
	driver.Connector
	mu       sync.Mutex
	prepared int
	open     int
	kept     map[string]int // how often a statement to keep was prepared, by its text
}

func (c *countingConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &countingConn{sqliteConn: conn.(sqliteConn), counter: c}, nil
}

func (c *countingConnector) preparedKept(query string) {
	c.mu.Lock()
	c.prepared++
	c.open++
	c.kept[query]++
	c.mu.Unlock()
}

func (c *countingConnector) closedKept() {
	c.mu.Lock()
	c.open--
	c.mu.Unlock()
}

func (c *countingConnector) preparedOneShot() {
	c.mu.Lock()
	c.prepared++
	c.mu.Unlock()
}

func (c *countingConnector) counts() (prepared, open int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.prepared, c.open
}

type countingConn struct {
	sqliteConn
	counter *countingConnector
}

func (c *countingConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	s, err := c.sqliteConn.PrepareContext(ctx, query)
	if err != nil {
		return nil, err
	}
	c.counter.preparedKept(query)
	return &countingStmt{Stmt: s, counter: c.counter}, nil
}

// A one-shot statement is prepared and closed inside the call.
func (c *countingConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	c.counter.preparedOneShot()
	return c.sqliteConn.ExecContext(ctx, query, args)
}

func (c *countingConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	c.counter.preparedOneShot()
	return c.sqliteConn.QueryContext(ctx, query, args)
}

type countingStmt struct {
	driver.Stmt
	counter *countingConnector
}

func (s *countingStmt) Close() error {
	s.counter.closedKept()
	return s.Stmt.Close()
}

func (s *countingStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	return s.Stmt.(driver.StmtExecContext).ExecContext(ctx, args)
}

func (s *countingStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	return s.Stmt.(driver.StmtQueryContext).QueryContext(ctx, args)
}

// openCountingDB opens a scratch database through a statement cache of the
// given capacity over the counting connector.
func openCountingDB(t *testing.T, capacity int) (*sql.DB, *countingConnector) {
	t.Helper()
	base, err := sqlitedriver.NewConnector(filepath.Join(t.TempDir(), "cache.db"))
	if err != nil {
		t.Fatal(err)
	}
	counter := &countingConnector{Connector: base, kept: map[string]int{}}
	db := sql.OpenDB(newStmtCacheConnector(counter, capacity))
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec("CREATE TABLE t (n INTEGER NOT NULL)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO t (n) VALUES (1), (2), (3)"); err != nil {
		t.Fatal(err)
	}
	return db, counter
}

func sumOver(t *testing.T, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, query string, args ...any) int {
	t.Helper()
	rows, err := q.QueryContext(context.Background(), query, args...)
	if err != nil {
		t.Fatal(err)
	}
	sum := 0
	for _, n := range readInts(t, rows, func() {}) {
		sum += n
	}
	return sum
}

// readInts reads and closes rows of one integer, calling each after every
// row while the rows are still open.
func readInts(t *testing.T, rows *sql.Rows, each func()) []int {
	t.Helper()
	defer rows.Close()
	var ns []int
	for rows.Next() {
		var n int
		if err := rows.Scan(&n); err != nil {
			t.Fatal(err)
		}
		ns = append(ns, n)
		each()
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return ns
}

func TestStmtCacheReusesAStatementOnItsConnection(t *testing.T) {
	db, counter := openCountingDB(t, 8)
	db.SetMaxOpenConns(1)
	before, _ := counter.counts()
	for range 5 {
		if got := sumOver(t, db, "SELECT n FROM t WHERE n >= ?", 2); got != 5 {
			t.Fatalf("sum = %d, want 5", got)
		}
		if _, err := db.Exec("UPDATE t SET n = n WHERE n = ?", 1); err != nil {
			t.Fatal(err)
		}
	}
	if after, _ := counter.counts(); after-before != 2 {
		t.Fatalf("prepared %d statements for 2 queries run 5 times each, want 2", after-before)
	}
}

func TestStmtCacheKeepsAtMostItsCapacityPerConnection(t *testing.T) {
	db, counter := openCountingDB(t, 4)
	db.SetMaxOpenConns(1)
	for i := range 10 {
		if got := sumOver(t, db, fmt.Sprintf("SELECT n + %d FROM t WHERE n = 1", i)); got != 1+i {
			t.Fatalf("query %d = %d, want %d", i, got, 1+i)
		}
	}
	if _, open := counter.counts(); open != 4 {
		t.Fatalf("%d statements kept after 10 distinct queries, want the capacity, 4", open)
	}
	// The most recent query is still kept; the first was finalized.
	before, _ := counter.counts()
	sumOver(t, db, "SELECT n + 9 FROM t WHERE n = 1")
	if after, _ := counter.counts(); after != before {
		t.Fatalf("the most recently used statement was prepared again")
	}
	sumOver(t, db, "SELECT n + 0 FROM t WHERE n = 1")
	if after, _ := counter.counts(); after != before+1 {
		t.Fatalf("the least recently used statement was still kept")
	}
}

// A connection can run a query again while its first rows are still open (a
// transaction reading inside a loop over its own results); each read sees its
// own rows.
func TestStmtCacheRunsAQueryAgainWhileItsRowsAreOpen(t *testing.T) {
	db, _ := openCountingDB(t, 8)
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	const query = "SELECT n FROM t ORDER BY n"
	outer, err := conn.QueryContext(ctx, query)
	if err != nil {
		t.Fatal(err)
	}
	seen := readInts(t, outer, func() {
		if got := sumOver(t, conn, query); got != 6 {
			t.Fatalf("inner read = %d, want 6", got)
		}
	})
	if fmt.Sprint(seen) != "[1 2 3]" {
		t.Fatalf("outer read %v, want [1 2 3]", seen)
	}
	if got := sumOver(t, conn, query); got != 6 {
		t.Fatalf("read after both closed = %d, want 6", got)
	}
}

// A statement pushed out of the cache while its rows are open is finalized
// once they close, not under them.
func TestStmtCacheEvictsAStatementInUseOnceItsRowsClose(t *testing.T) {
	db, counter := openCountingDB(t, 2)
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	outer, err := conn.QueryContext(ctx, "SELECT n FROM t ORDER BY n")
	if err != nil {
		t.Fatal(err)
	}
	seen := readInts(t, outer, func() {
		for i := range 3 {
			sumOver(t, conn, fmt.Sprintf("SELECT n + %d FROM t WHERE n = 1", i))
		}
	})
	if fmt.Sprint(seen) != "[1 2 3]" {
		t.Fatalf("outer read %v, want [1 2 3]", seen)
	}
	if _, open := counter.counts(); open != 2 {
		t.Fatalf("%d statements kept after the evicted one's rows closed, want the capacity, 2", open)
	}
}

// A connection thrown away through driver.ErrBadConn takes its statements
// with it, and the query runs again on the connection that replaces it.
func TestStmtCacheReleasesStatementsOfAThrownAwayConnection(t *testing.T) {
	db, counter := openCountingDB(t, 8)
	db.SetMaxOpenConns(1)
	ctx := context.Background()
	const query = "SELECT n FROM t WHERE n >= ?"
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got := sumOver(t, conn, query, 2); got != 5 {
		t.Fatalf("sum = %d, want 5", got)
	}
	_ = conn.Raw(func(any) error { return driver.ErrBadConn })
	conn.Close()
	if _, open := counter.counts(); open != 0 {
		t.Fatalf("%d statements open after their connection was thrown away, want 0", open)
	}

	before, _ := counter.counts()
	if got := sumOver(t, db, query, 2); got != 5 {
		t.Fatalf("sum after the connection was thrown away = %d, want 5", got)
	}
	if after, open := counter.counts(); after != before+1 || open != 1 {
		t.Fatalf("prepared %d and kept %d on the replacement connection, want 1 and 1", after-before, open)
	}
}

// withImmediateTxNoWait switches the busy timeout off and on again through the
// cache. SQLite applies that pragma while compiling, so a driver must let it
// recompile a kept statement, or later no-wait writers would wait.
func TestStmtCacheAppliesARepeatedPragma(t *testing.T) {
	base, err := sqlitedriver.NewConnector(filepath.Join(t.TempDir(), "cache.db") + "?_busy_timeout=5000")
	if err != nil {
		t.Fatal(err)
	}
	db := sql.OpenDB(newStmtCacheConnector(base, 8))
	defer db.Close()
	db.SetMaxOpenConns(1)
	for round := range 3 {
		if err := withImmediateTxNoWait(context.Background(), newJournalDB(db), func(ctx context.Context, conn *sql.Conn) error {
			var ms int
			if err := conn.QueryRowContext(ctx, "PRAGMA busy_timeout").Scan(&ms); err != nil {
				return err
			}
			if ms != 0 {
				t.Errorf("round %d: a no-wait transaction waits %d ms", round, ms)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		var ms int
		if err := db.QueryRow("PRAGMA busy_timeout").Scan(&ms); err != nil || ms != 5000 {
			t.Fatalf("round %d: timeout %d afterwards, %v", round, ms, err)
		}
	}
}

// connOf pins one of the pool's connections for the rest of the test.
func connOf(t *testing.T, db *sql.DB) *sql.Conn {
	t.Helper()
	conn, err := db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn
}

func mustExec(t *testing.T, conn *sql.Conn, query string, args ...any) {
	t.Helper()
	if _, err := conn.ExecContext(context.Background(), query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

// A kept statement outlives the schema it was compiled for, whichever
// connection changes it. It must follow, also after it has failed.
func TestStmtCacheFollowsSchemaChanges(t *testing.T) {
	db, counter := openCountingDB(t, 8)
	reader, other := connOf(t, db), connOf(t, db)
	const query = "SELECT * FROM t ORDER BY n"
	read := func() (string, error) {
		rows, err := reader.QueryContext(context.Background(), query)
		if err != nil {
			return "", err
		}
		defer rows.Close()
		columns, err := rows.Columns()
		if err != nil {
			return "", err
		}
		all := fmt.Sprint(columns)
		for rows.Next() {
			values, into := make([]any, len(columns)), make([]any, len(columns))
			for i := range values {
				into[i] = &values[i]
			}
			if err := rows.Scan(into...); err != nil {
				return "", err
			}
			all += fmt.Sprint(" ", values)
		}
		return all, rows.Err()
	}
	for _, step := range []struct {
		by     *sql.Conn
		change string
		want   string // empty if the read must fail
	}{
		{other, "DELETE FROM t WHERE n > 2", "[n] [1] [2]"},
		{other, "ALTER TABLE t ADD COLUMN side TEXT DEFAULT 'ask'", "[n side] [1 ask] [2 ask]"},
		{reader, "ALTER TABLE t ADD COLUMN volume INTEGER DEFAULT 7", "[n side volume] [1 ask 7] [2 ask 7]"},
		{other, "ALTER TABLE t DROP COLUMN side", "[n volume] [1 7] [2 7]"},
		// Fails if the kept statement still holds the table.
		{reader, "DROP TABLE t", ""},
		{other, "CREATE TABLE t (m REAL, n INTEGER); INSERT INTO t VALUES (0.5, 9)", "[m n] [0.5 9]"},
	} {
		mustExec(t, step.by, step.change)
		got, err := read()
		if (err != nil) != (step.want == "") || got != step.want {
			t.Fatalf("after %q: %q, %v, want %q", step.change, got, err, step.want)
		}
	}
	if n := counter.kept[query]; n != 1 {
		t.Errorf("prepared the query %d times, want 1", n)
	}
}

// Open rows hold a snapshot, which keeps a checkpoint from finishing. Leaving
// them early must end it and leave the kept statement ready for other values.
func TestStmtCacheReleasesRowsLeftEarly(t *testing.T) {
	db, counter := openCountingDB(t, 8)
	reader, other := connOf(t, db), connOf(t, db)
	// More rows than a driver reads ahead.
	mustExec(t, other, `PRAGMA journal_mode=WAL; DELETE FROM t;
		WITH RECURSIVE i(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM i WHERE n < 20000) INSERT INTO t SELECT n FROM i`)
	const query = "SELECT n FROM t WHERE n >= ? ORDER BY n"
	blocked := func() bool {
		t.Helper()
		mustExec(t, other, "INSERT INTO t (n) VALUES (0)")
		var busy, frames, done int
		if err := other.QueryRowContext(context.Background(), "PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &frames, &done); err != nil {
			t.Fatal(err)
		}
		return busy != 0
	}
	first := func(ctx context.Context, from int) *sql.Rows {
		t.Helper()
		rows, err := reader.QueryContext(ctx, query, from)
		if err != nil {
			t.Fatal(err)
		}
		var n int
		if !rows.Next() || rows.Scan(&n) != nil || n != from {
			t.Fatalf("first row %d, %v, want %d", n, rows.Err(), from)
		}
		if !blocked() {
			t.Fatal("open rows hold no snapshot, so this test shows nothing")
		}
		return rows
	}
	for i, leave := range []func(from int){
		func(from int) {
			if err := first(context.Background(), from).Close(); err != nil {
				t.Fatal(err)
			}
		},
		func(from int) {
			var n int
			if err := reader.QueryRowContext(context.Background(), query, from).Scan(&n); err != nil || n != from {
				t.Fatalf("one row: %d, %v", n, err)
			}
		},
		func(from int) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			rows := first(ctx, from)
			cancel()
			for rows.Next() {
			}
			if err := rows.Err(); !errors.Is(err, context.Canceled) {
				t.Fatalf("cancelled rows ended with %v", err)
			}
			rows.Close()
		},
	} {
		leave(100 * (i + 1))
		if blocked() {
			t.Errorf("way %d of leaving rows kept their snapshot", i)
		}
		if got := sumOver(t, reader, query, 19999); got != 19999+20000 {
			t.Errorf("after way %d the statement read %d, want %d", i, got, 19999+20000)
		}
	}
	if n := counter.kept[query]; n != 1 {
		t.Errorf("prepared the query %d times, want 1", n)
	}
}

// A failed write stays in the cache. Its next run must neither repeat the
// error nor see the values it failed with.
func TestStmtCacheKeepsAFailedWriteUsable(t *testing.T) {
	db, counter := openCountingDB(t, 8)
	conn := connOf(t, db)
	mustExec(t, conn, "CREATE TABLE notes (id INTEGER PRIMARY KEY, note TEXT)")
	const insert = "INSERT INTO notes VALUES (?, ?)"
	mustExec(t, conn, insert, 1, "first")
	for id := 2; id <= 4; id++ {
		_, err := conn.ExecContext(context.Background(), insert, 1, "again")
		var coded interface{ Code() int }
		if !errors.As(err, &coded) || coded.Code() != 1555 {
			t.Fatalf("a duplicate key gave %v, want SQLite code 1555", err)
		}
		mustExec(t, conn, insert, id, nil)
	}
	var stored string
	if err := conn.QueryRowContext(context.Background(), "SELECT group_concat(id || coalesce(note, '-'), ' ' ORDER BY id) FROM notes").Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if want := "1first 2- 3- 4-"; stored != want {
		t.Errorf("stored %q, want %q", stored, want)
	}
	if n := counter.kept[insert]; n != 1 {
		t.Errorf("prepared the insert %d times, want 1", n)
	}
}

// The journal's own connections use the cache and stay within its bound,
// however many texts its dynamic IN lists make.
func TestStmtCacheBoundsAnOpenedJournal(t *testing.T) {
	conn := connOf(t, newTestJournal(t).db.DB)
	for i := range 3 * stmtCacheCapacity {
		if got := sumOver(t, conn, fmt.Sprintf("SELECT %d", i)); got != i {
			t.Fatalf("query %d = %d", i, got)
		}
	}
	if err := conn.Raw(func(dc any) error {
		c, ok := dc.(*cachingConn)
		if !ok {
			return fmt.Errorf("a journal's connection is a %T", dc)
		}
		if c.lru.Len() != stmtCacheCapacity || len(c.byQuery) != stmtCacheCapacity {
			return fmt.Errorf("%d statements kept, %d findable, want %d", c.lru.Len(), len(c.byQuery), stmtCacheCapacity)
		}
		return nil
	}); err != nil {
		t.Error(err)
	}
}

// BenchmarkStmtCache compares two journal-like statements that stay in the
// cache with the same two pushing each other out.
func BenchmarkStmtCache(b *testing.B) {
	for name, capacity := range map[string]int{"kept": 2, "evicted": 1} {
		b.Run(name, func(b *testing.B) {
			base, err := sqlitedriver.NewConnector(filepath.Join(b.TempDir(), "cache.db"))
			if err != nil {
				b.Fatal(err)
			}
			db := sql.OpenDB(newStmtCacheConnector(base, capacity))
			defer db.Close()
			db.SetMaxOpenConns(1)
			if _, err := db.Exec(`CREATE TABLE orders (id INTEGER PRIMARY KEY, owner TEXT NOT NULL, status TEXT NOT NULL, price INTEGER);
				CREATE INDEX orders_owner ON orders (owner, status);
				INSERT INTO orders VALUES (1, 'a', 'open', 5), (2, 'a', 'filled', 6), (3, 'b', 'open', 7)`); err != nil {
				b.Fatal(err)
			}
			for b.Loop() {
				for _, query := range []string{
					"SELECT id FROM orders WHERE id = ? AND owner = ?",
					"SELECT max(price) FROM orders WHERE id <= ? AND owner = ? AND status <> 'cancelled'",
				} {
					var n int
					if err := db.QueryRow(query, 1, "a").Scan(&n); err != nil {
						b.Fatal(err)
					}
				}
			}
		})
	}
}
