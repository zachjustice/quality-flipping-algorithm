// Package sqlitedriver stands in for internal/sqlitedriver in the traced build
// of client (go build -overlay, see checks/V4.sh). It passes every call on to
// the build's driver and counts and times it. The timed builds do not have it.
package sqlitedriver

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/zachjustice/quality-flipping-algorithm/tools/blood-sqlite/perf"
)

// Name is what the tracing driver is registered as.
const Name = "traced"

func init() {
	sql.Register(Name, tracer{})
	perf.Trace = take
}

// NewConnector returns the build's driver for one data source name.
func NewConnector(dsn string) (driver.Connector, error) {
	c, err := base(dsn)
	if err != nil {
		return nil, err
	}
	return connector{c}, nil
}

var (
	mu    sync.Mutex
	seen  perf.Traced
	index = map[string]int{} // into seen.Statements
)

func take() perf.Traced {
	mu.Lock()
	defer mu.Unlock()
	t := seen
	seen, index = perf.Traced{}, map[string]int{}
	return t
}

// spent adds a finished call to seen.
func spent(start time.Time, change func(*perf.Traced)) {
	d := time.Since(start).Nanoseconds()
	mu.Lock()
	defer mu.Unlock()
	seen.SQLNS += d
	if change != nil {
		change(&seen)
	}
}

// ran notes one run of a statement. The caller holds mu.
func ran(t *perf.Traced, query string, args []driver.NamedValue) {
	t.Runs++
	i, ok := index[query]
	if !ok {
		i = len(t.Statements)
		index[query] = i
		t.Statements = append(t.Statements, perf.Statement{SQL: query})
	}
	s := &t.Statements[i]
	s.Runs++
	s.Args = make([]any, len(args))
	for n, a := range args {
		s.Args[n] = a.Value
	}
}

type tracer struct{}

func (tracer) Open(dsn string) (driver.Conn, error) {
	c, err := NewConnector(dsn)
	if err != nil {
		return nil, err
	}
	return c.Connect(context.Background())
}

func (tracer) OpenConnector(dsn string) (driver.Connector, error) { return NewConnector(dsn) }

type connector struct{ driver.Connector }

func (connector) Driver() driver.Driver { return tracer{} }

func (c connector) Connect(ctx context.Context) (driver.Conn, error) {
	start := time.Now()
	conn, err := c.Connector.Connect(ctx)
	d := time.Since(start).Nanoseconds()
	if err != nil {
		return nil, err
	}
	mu.Lock()
	defer mu.Unlock()
	seen.Connects++
	seen.ConnectNS += d
	return &tracedConn{conn.(contextConn)}, nil
}

// contextConn is what both drivers implement and internal/journal asks for.
type contextConn interface {
	driver.Conn
	driver.ConnBeginTx
	driver.ConnPrepareContext
	driver.ExecerContext
	driver.QueryerContext
	driver.Pinger
	driver.SessionResetter
	driver.Validator
}

type tracedConn struct{ contextConn }

// Close first asks the connection for the settings it ran with. That is not
// part of the workload, so it is not counted.
func (c *tracedConn) Close() error {
	var settings []string
	for _, name := range []string{"journal_mode", "synchronous", "cache_size", "busy_timeout", "wal_autocheckpoint", "mmap_size",
		"temp_store", "fullfsync", "checkpoint_fullfsync"} {
		value := "unreadable"
		if rows, err := c.contextConn.QueryContext(context.Background(), "PRAGMA "+name, nil); err == nil {
			row := make([]driver.Value, len(rows.Columns()))
			if err := rows.Next(row); err == nil && len(row) == 1 {
				value = fmt.Sprint(row[0])
			}
			rows.Close()
		}
		settings = append(settings, name+"="+value)
	}
	mu.Lock()
	if seen.Settings == nil {
		seen.Settings = map[string]int{}
	}
	seen.Settings[strings.Join(settings, " ")]++
	mu.Unlock()
	start := time.Now()
	defer func() { spent(start, nil) }()
	return c.contextConn.Close()
}

func (c *tracedConn) BeginTx(ctx context.Context, o driver.TxOptions) (driver.Tx, error) {
	start := time.Now()
	defer func() { spent(start, nil) }()
	tx, err := c.contextConn.BeginTx(ctx, o)
	if err != nil {
		return nil, err
	}
	return tracedTx{tx}, nil
}

func (c *tracedConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	start := time.Now()
	stmt, err := c.contextConn.PrepareContext(ctx, query)
	spent(start, func(t *perf.Traced) { t.Prepares++ })
	if err != nil {
		return nil, err
	}
	return &tracedStmt{stmt, query}, nil
}

func (c *tracedConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	start := time.Now()
	r, err := c.contextConn.ExecContext(ctx, query, args)
	spent(start, func(t *perf.Traced) { t.Prepares++; ran(t, query, args) })
	return r, err
}

func (c *tracedConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	start := time.Now()
	rows, err := c.contextConn.QueryContext(ctx, query, args)
	spent(start, func(t *perf.Traced) { t.Prepares++; ran(t, query, args) })
	if err != nil {
		return nil, err
	}
	return &tracedRows{Rows: rows, query: query}, nil
}

type tracedTx struct{ driver.Tx }

func (t tracedTx) Commit() error {
	start := time.Now()
	defer func() { spent(start, nil) }()
	return t.Tx.Commit()
}

func (t tracedTx) Rollback() error {
	start := time.Now()
	defer func() { spent(start, nil) }()
	return t.Tx.Rollback()
}

type tracedStmt struct {
	driver.Stmt
	query string
}

func (s *tracedStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	start := time.Now()
	r, err := s.Stmt.(driver.StmtExecContext).ExecContext(ctx, args)
	spent(start, func(t *perf.Traced) { ran(t, s.query, args) })
	return r, err
}

func (s *tracedStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	start := time.Now()
	rows, err := s.Stmt.(driver.StmtQueryContext).QueryContext(ctx, args)
	spent(start, func(t *perf.Traced) { ran(t, s.query, args) })
	if err != nil {
		return nil, err
	}
	return &tracedRows{Rows: rows, query: s.query}, nil
}

func (s *tracedStmt) Close() error {
	start := time.Now()
	defer func() { spent(start, nil) }()
	return s.Stmt.Close()
}

type tracedRows struct {
	driver.Rows
	query string
	last  time.Time // when the previous row was handed out
}

func (r *tracedRows) Next(row []driver.Value) error {
	start := time.Now()
	between := int64(0)
	if !r.last.IsZero() {
		between = start.Sub(r.last).Nanoseconds()
	}
	err := r.Rows.Next(row)
	spent(start, func(t *perf.Traced) {
		t.RowNS += between
		if err == nil {
			t.Rows++
			if i, ok := index[r.query]; ok {
				t.Statements[i].Rows++
			}
		}
	})
	r.last = time.Now()
	return err
}

func (r *tracedRows) Close() error {
	start := time.Now()
	defer func() { spent(start, nil) }()
	return r.Rows.Close()
}
