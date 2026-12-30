package journal

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"testing"
	"time"

	"github.com/zachjustice/quality-flipping-algorithm/internal/journal/journaltest"
	"github.com/zachjustice/quality-flipping-algorithm/internal/sqlitedriver"
)

// faultyConnector puts the build's driver behind a journal's statement cache
// and lets fault stand between them. fault decides whether run, the real
// statement, happens and what the journal hears about it.
type faultyConnector struct {
	driver.Connector
	opened int
	fault  func(query string, run func() error) error
}

func (c *faultyConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	c.opened++
	return &faultyConn{sqliteConn: conn.(sqliteConn), c: c}, nil
}

type faultyConn struct {
	sqliteConn
	c *faultyConnector
}

func (c *faultyConn) PrepareContext(_ context.Context, query string) (driver.Stmt, error) {
	return &faultyStmt{query: query, conn: c}, nil
}

// faultyStmt prepares its query when it first runs. SQLite applies some
// PRAGMAs while it compiles them, so one that must not happen cannot be
// prepared either.
type faultyStmt struct {
	driver.Stmt // nil until then
	query       string
	conn        *faultyConn
}

func (s *faultyStmt) prepare(ctx context.Context) (err error) {
	if s.Stmt == nil {
		s.Stmt, err = s.conn.sqliteConn.PrepareContext(ctx, s.query)
	}
	return err
}

func (s *faultyStmt) Close() error {
	if s.Stmt == nil {
		return nil
	}
	return s.Stmt.Close()
}

func (s *faultyStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	var result driver.Result = driver.RowsAffected(0)
	run := func() error {
		err := s.prepare(ctx)
		if err == nil {
			result, err = s.Stmt.(driver.StmtExecContext).ExecContext(ctx, args)
		}
		return err
	}
	if fault := s.conn.c.fault; fault != nil {
		return result, fault(s.query, run)
	}
	return result, run()
}

func (s *faultyStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	if err := s.prepare(ctx); err != nil {
		return nil, err
	}
	return s.Stmt.(driver.StmtQueryContext).QueryContext(ctx, args)
}

var errInjected = errors.New("injected")

// Faults for one statement.
var (
	failed      = func(func() error) error { return errInjected }
	ignored     = func(func() error) error { return nil }
	misreported = func(run func() error) error { return errors.Join(errInjected, run()) }
)

// on applies fault to query and counts how often.
func (c *faultyConnector) on(query string, fault func(func() error) error) *int {
	hits := new(int)
	c.fault = func(q string, run func() error) error {
		if q != query {
			return run()
		}
		*hits++
		return fault(run)
	}
	return hits
}

// newFaultyJournal opens a fresh journal with one connection, so whoever comes
// next gets the same one or its replacement. The table writes is for the tests.
func newFaultyJournal(t *testing.T) (*Journal, *faultyConnector) {
	t.Helper()
	path := journaltest.Fresh(t, createFreshJournal)
	base, err := sqlitedriver.NewConnector(path + "?_foreign_keys=on&_journal_mode=WAL&_busy_timeout=5000")
	if err != nil {
		t.Fatal(err)
	}
	c := &faultyConnector{Connector: base}
	db := sql.OpenDB(newStmtCacheConnector(c, stmtCacheCapacity))
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec(`CREATE TABLE writes (n INTEGER, parent INTEGER REFERENCES writes_parent(id) DEFERRABLE INITIALLY DEFERRED);
		CREATE TABLE writes_parent (id INTEGER PRIMARY KEY)`); err != nil {
		t.Fatal(err)
	}
	return &Journal{JournalPath: path, db: newJournalDB(db), history: newHistoryCache()}, c
}

func pragma(t *testing.T, db *sql.DB, name string) (n int) {
	t.Helper()
	if err := db.QueryRow("PRAGMA " + name).Scan(&n); err != nil {
		t.Fatalf("PRAGMA %s: %v", name, err)
	}
	return n
}

// A session whose settings cannot be shown to be back must not serve the next
// caller, who would fail early on a lock or write rows without parents.
func TestSessionsReturnRestoredOrNotAtAll(t *testing.T) {
	noWait := func(j *Journal) error {
		return withImmediateTxNoWait(context.Background(), j.db, func(context.Context, *sql.Conn) error { return nil })
	}
	initialize := func(j *Journal) error { _, err := j.initialize(productionSchema()); return err }
	for _, c := range []struct {
		name, query string
		fault       func(func() error) error
		run         func(*Journal) error
		wantErr     error // the operation's own outcome
		replaced    bool
	}{
		{"no-wait", "PRAGMA busy_timeout = 5000", func(run func() error) error { return run() }, noWait, nil, false},
		{"no-wait, restore fails", "PRAGMA busy_timeout = 5000", failed, noWait, nil, true},
		{"no-wait, restore does nothing", "PRAGMA busy_timeout = 5000", ignored, noWait, nil, true},
		{"no-wait, change applies but fails", "PRAGMA busy_timeout = 0", misreported, noWait, errInjected, false},
		{"schema", "PRAGMA foreign_keys = ON", func(run func() error) error { return run() }, initialize, nil, false},
		{"schema, restore fails", "PRAGMA foreign_keys = ON", failed, initialize, nil, true},
		{"schema, restore does nothing", "PRAGMA foreign_keys = ON", ignored, initialize, nil, true},
		{"schema, change applies but fails", "PRAGMA foreign_keys = OFF", misreported, initialize, errInjected, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			j, connector := newFaultyJournal(t)
			hits := connector.on(c.query, c.fault)
			if err := c.run(j); !errors.Is(err, c.wantErr) {
				t.Errorf("got %v, want %v", err, c.wantErr)
			}
			if *hits != 1 {
				t.Fatalf("%q ran %d times, want 1", c.query, *hits)
			}
			connector.fault = nil
			if ms, fk := pragma(t, j.db.DB, "busy_timeout"), pragma(t, j.db.DB, "foreign_keys"); ms != 5000 || fk != 1 {
				t.Errorf("the next caller gets busy_timeout=%d foreign_keys=%d, want 5000 and 1", ms, fk)
			}
			if replaced := connector.opened == 2; replaced != c.replaced {
				t.Errorf("%d connections opened, want the first replaced: %v", connector.opened, c.replaced)
			}
		})
	}
}

// An upgrade step may drop a parent table. With foreign keys still on that
// deletes the children, so it must not start.
func TestUpgradeNeedsForeignKeysOff(t *testing.T) {
	j, connector := newFaultyJournal(t)
	hits := connector.on("PRAGMA foreign_keys = OFF", ignored)
	ran := false
	_, err := j.initialize(specAhead(func(ctx context.Context, conn *sql.Conn) error { ran = true; return nil }))
	if err == nil || ran || *hits != 1 {
		t.Errorf("initialize = %v, step ran: %v, faults: %d, want an error before any step", err, ran, *hits)
	}
	if v := pragma(t, j.db.DB, "user_version"); v != SchemaVersion {
		t.Errorf("user_version = %d, want %d", v, SchemaVersion)
	}
}

// However a transaction ends, it runs at most once, stores everything or nothing, and
// releases the lock and a usable connection at once.
func TestTransactionsThatFailLeaveNothingBehind(t *testing.T) {
	type tx = func(context.Context, *sql.Conn) error
	insert := func(ctx context.Context, conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, "INSERT INTO writes (n) VALUES (1)")
		return err
	}
	runners := map[string]func(context.Context, *Journal, tx) error{
		"waiting": func(ctx context.Context, j *Journal, fn tx) error { return withImmediateTx(ctx, j.db, fn) },
		"no-wait": func(ctx context.Context, j *Journal, fn tx) error { return withImmediateTxNoWait(ctx, j.db, fn) },
		// Leaves fn's commit to the schema's own transaction.
		"schema": func(ctx context.Context, j *Journal, fn tx) error {
			_, err := j.initialize(specAhead(func(_ context.Context, conn *sql.Conn) error { return fn(ctx, conn) }))
			return err
		},
	}
	for _, c := range []struct {
		name   string
		body   func(cancel func()) tx // after insert
		query  string                 // to disturb
		fault  func(func() error) error
		unrun  bool // body and insert
		stored int
		want   error
		schema bool // also for the schema runner, which has no context
	}{
		{name: "error", body: func(func()) tx {
			return func(context.Context, *sql.Conn) error { return errInjected }
		}, want: errInjected, schema: true},
		{name: "cancelled between statements", body: func(cancel func()) tx {
			return func(context.Context, *sql.Conn) error { cancel(); return nil }
		}, want: context.Canceled},
		{name: "cancelled during a write", body: func(cancel func()) tx {
			return func(ctx context.Context, conn *sql.Conn) error {
				time.AfterFunc(20*time.Millisecond, cancel)
				_, err := conn.ExecContext(ctx, `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n)
					INSERT INTO writes (n) SELECT i FROM n WHERE i < 0 OR i = 5`)
				return err
			}
		}, want: context.Canceled, schema: true},
		{name: "cancelled during a read", body: func(cancel func()) tx {
			return func(ctx context.Context, conn *sql.Conn) error {
				time.AfterFunc(20*time.Millisecond, cancel)
				var n int
				return conn.QueryRowContext(ctx, `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n) SELECT count(*) FROM n`).Scan(&n)
			}
		}, want: context.Canceled, schema: true},
		{name: "rollback fails", body: func(func()) tx {
			return func(context.Context, *sql.Conn) error { return errors.New("its own error") }
		}, query: "ROLLBACK", fault: failed, schema: true},
		// The reference driver does this when the context ends during BEGIN.
		{name: "begin applies but fails", query: "BEGIN IMMEDIATE", fault: misreported, unrun: true, want: errInjected, schema: true},
		{name: "commit fails", query: "COMMIT", fault: failed, want: errInjected, schema: true},
		// The caller cannot know, so nobody may run it again.
		{name: "commit's answer is lost", query: "COMMIT", fault: misreported, stored: 1, want: errInjected, schema: true},
	} {
		for how, run := range runners {
			if how == "schema" && !c.schema {
				continue
			}
			t.Run(how+", "+c.name, func(t *testing.T) {
				j, connector := newFaultyJournal(t)
				hits := new(int)
				if c.query != "" {
					hits = connector.on(c.query, c.fault)
				}
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				runs := 0
				err := run(ctx, j, func(ctx context.Context, conn *sql.Conn) error {
					runs++
					if err := insert(ctx, conn); err != nil || c.body == nil {
						return err
					}
					return c.body(cancel)(ctx, conn)
				})
				if err == nil || c.want != nil && !errors.Is(err, c.want) {
					t.Errorf("got %v, want %v", err, c.want)
				}
				if (runs == 0) != c.unrun || runs > 1 || c.query != "" && *hits != 1 {
					t.Errorf("ran %d times with %d faults", runs, *hits)
				}
				connector.fault = nil
				leftNothing(t, j, c.stored)
			})
		}
	}
}

// leftNothing wants stored rows in writes, a free lock and a working pool.
func leftNothing(t *testing.T, j *Journal, stored int) {
	t.Helper()
	other, err := sql.Open(sqlitedriver.Name, j.JournalPath+"?_busy_timeout=0")
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	var n int
	if err := other.QueryRow("SELECT count(*) FROM writes").Scan(&n); err != nil || n != stored {
		t.Errorf("another connection reads %d rows, %v, want %d", n, err, stored)
	}
	if _, err := other.Exec("INSERT INTO writes (n) VALUES (100)"); err != nil {
		t.Errorf("another connection cannot write: %v", err)
	}
	if inUse := j.db.Stats().InUse; inUse != 0 {
		t.Fatalf("%d connections still borrowed", inUse)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := withImmediateTx(ctx, j.db, func(ctx context.Context, conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, "INSERT INTO writes (n) VALUES (101)")
		return err
	}); err != nil {
		t.Fatalf("the next transaction: %v", err)
	}
	if err := other.QueryRow("SELECT count(*) FROM writes").Scan(&n); err != nil || n != stored+2 {
		t.Errorf("%d rows after two more writes, %v, want %d", n, err, stored+2)
	}
	if ms, fk := pragma(t, j.db.DB, "busy_timeout"), pragma(t, j.db.DB, "foreign_keys"); ms != 5000 || fk != 1 {
		t.Errorf("the next caller gets busy_timeout=%d foreign_keys=%d, want 5000 and 1", ms, fk)
	}
}

// SQLite checks deferred constraints in COMMIT, which then fails with the
// transaction still open.
func TestARefusedCommitRollsBack(t *testing.T) {
	j, _ := newFaultyJournal(t)
	err := withImmediateTx(context.Background(), j.db, func(ctx context.Context, conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, "INSERT INTO writes (n, parent) VALUES (1, 99)")
		return err
	})
	var coded interface{ Code() int }
	if !errors.As(err, &coded) || coded.Code() != 787 {
		t.Errorf("commit with a missing parent = %v, want code 787", err)
	}
	leftNothing(t, j, 0)
}

// The write queue covers this process only. When another one holds SQLite's
// lock, a no-wait writer gives up at once and others wait at most as long as
// their context lasts.
func TestWritersFacingAnotherProcess(t *testing.T) {
	j, connector := newFaultyJournal(t)
	other, err := sql.Open(sqlitedriver.Name, j.JournalPath+"?_busy_timeout=0")
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	holder, err := other.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Close()
	if _, err := holder.ExecContext(context.Background(), "BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	ran := false
	write := func(context.Context, *sql.Conn) error { ran = true; return nil }

	started := time.Now()
	if err := withImmediateTxNoWait(context.Background(), j.db, write); !busyError(err) || errors.Is(err, errWriteQueueBusy) {
		t.Errorf("no-wait writer = %v, want SQLite's busy", err)
	}
	if waited := time.Since(started); waited > time.Second {
		t.Errorf("no-wait writer waited %s", waited)
	}
	if ms := pragma(t, j.db.DB, "busy_timeout"); ms != 5000 || connector.opened != 1 {
		t.Errorf("afterwards busy_timeout=%d on connection %d, want 5000 on the first", ms, connector.opened)
	}

	// The reference driver looks at the context only after the busy timeout.
	if sqlitedriver.Name != "sqlite" {
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		started = time.Now()
		if err := withImmediateTx(ctx, j.db, write); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("waiting writer = %v, want its deadline", err)
		}
		if waited := time.Since(started); waited > 2*time.Second {
			t.Errorf("waiting writer returned after %s, want its deadline of 100ms", waited)
		}
	}
	if ran {
		t.Error("a transaction ran without the lock")
	}
	if _, err := holder.ExecContext(context.Background(), "ROLLBACK"); err != nil {
		t.Fatal(err)
	}
	leftNothing(t, j, 0)
}

// net/http recovers a handler's panic, so the process and its lock live on.
func TestAPanickingTransactionRollsBack(t *testing.T) {
	j, _ := newFaultyJournal(t)
	func() {
		defer func() {
			if recover() == nil {
				t.Error("the panic was swallowed")
			}
		}()
		_ = withImmediateTx(context.Background(), j.db, func(ctx context.Context, conn *sql.Conn) error {
			if _, err := conn.ExecContext(ctx, "INSERT INTO writes (n) VALUES (1)"); err != nil {
				return err
			}
			panic("handler bug")
		})
	}()
	leftNothing(t, j, 0)
}

// Browser sessions commit in a transaction of their own making.
func TestAFailedSessionCommitLeavesNothingBehind(t *testing.T) {
	for query, fault := range map[string]func(func() error) error{"BEGIN IMMEDIATE": misreported, "ROLLBACK": failed, "COMMIT": failed} {
		j, connector := newFaultyJournal(t)
		now := time.Now().UnixMilli()
		hits := connector.on(query, fault)
		if query == "ROLLBACK" {
			if _, err := j.db.Exec(`CREATE TRIGGER refuse BEFORE INSERT ON browser_sessions BEGIN SELECT RAISE(ABORT, 'refused'); END`); err != nil {
				t.Fatal(err)
			}
		}
		if err := j.Sessions().Commit(context.Background(), "hash", []byte("data"), now, now+60_000, nil, ""); err == nil || *hits != 1 {
			t.Errorf("%s fails: commit = %v after %d faults", query, err, *hits)
		}
		connector.fault = nil
		var n int
		if err := j.db.QueryRow("SELECT count(*) FROM browser_sessions").Scan(&n); err != nil || n != 0 {
			t.Errorf("%s fails: %d sessions stored, %v", query, n, err)
		}
		leftNothing(t, j, 0)
	}
}
