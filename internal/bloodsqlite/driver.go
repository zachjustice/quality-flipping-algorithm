//go:build bloodsqlite

// Package bloodsqlite is a database/sql driver for SQLite behind the Blood
// library in third_party/bloody-sqlite. Building it needs cgo, the tag
// bloodsqlite and the output of tools/blood-sqlite/build.sh.
//
// It takes the data source names the rest of this repository uses, and it
// differs from modernc.org/sqlite where that driver would hide a mistake:
//
//   - Unknown DSN parameters, time.Time and named arguments, too many
//     arguments and arguments to a script are errors.
//   - Rows are read ahead in batches after the first one. A statement that can
//     write, such as INSERT with RETURNING, has completed when its query
//     returns, so its rows are never of a write that did not happen.
//   - A context stops a call within milliseconds and the connection stays
//     usable. A call that completed first reports success.
//   - A connection left inside a transaction does not go back to the pool.
//   - After SQLite has rolled back a transaction by itself, the sql.Tx refuses
//     further statements instead of running each on its own. So does a sql.Conn
//     whose transaction was opened by a statement, until it sends ROLLBACK.
package bloodsqlite

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

// Name is what the driver is registered as.
const Name = "bloodsqlite"

func init() { sql.Register(Name, Driver{}) }

// Driver implements driver.Driver and driver.DriverContext.
type Driver struct{}

func (Driver) Open(dsn string) (driver.Conn, error) {
	c, err := NewConnector(dsn)
	if err != nil {
		return nil, err
	}
	return c.Connect(context.Background())
}

func (Driver) OpenConnector(dsn string) (driver.Connector, error) { return NewConnector(dsn) }

type options struct {
	path             string
	mode             uint32
	wal, foreignKeys bool
	busyMS           uint32
}

// The library's open modes.
const (
	modeCreate = iota
	modeReadOnly
	modeExisting
	modeImmutable
)

// parseDSN accepts a path or a file: URI, followed by ? and parameters.
//
//	mode           rwc (default), rw or ro
//	immutable      1, only with mode=ro
//	_busy_timeout  milliseconds, 0 by default
//	_foreign_keys  on or off (default)
//	_journal_mode  WAL, only when the file may be created
func parseDSN(dsn string) (options, error) {
	var o options
	path, query, _ := strings.Cut(dsn, "?")
	if uri, ok := strings.CutPrefix(path, "file:"); ok {
		if strings.Contains(uri, "#") || strings.Contains(query, "#") {
			return o, errors.New("bloodsqlite: fragment in file URI")
		}
		if rest, ok := strings.CutPrefix(uri, "//"); ok {
			host, _, _ := strings.Cut(rest, "/")
			if host != "" && host != "localhost" {
				return o, errors.New("bloodsqlite: file URI names another host")
			}
			uri = rest[len(host):]
		}
		var err error
		if path, err = url.PathUnescape(uri); err != nil {
			return o, fmt.Errorf("bloodsqlite: %w", err)
		}
	}
	if path == "" {
		return o, errors.New("bloodsqlite: no database path")
	}
	o.path = path
	values, err := url.ParseQuery(query)
	if err != nil {
		return o, fmt.Errorf("bloodsqlite: %w", err)
	}
	immutable := false
	for key, all := range values {
		v, ok := all[0], len(all) == 1
		switch key {
		case "mode":
			switch v {
			case "rwc":
				o.mode = modeCreate
			case "rw":
				o.mode = modeExisting
			case "ro":
				o.mode = modeReadOnly
			default:
				ok = false
			}
		case "immutable":
			immutable = v == "1"
			ok = ok && (immutable || v == "0")
		case "_busy_timeout":
			ms, err := strconv.ParseUint(v, 10, 31)
			o.busyMS = uint32(ms)
			ok = ok && err == nil
		case "_foreign_keys":
			switch strings.ToLower(v) {
			case "1", "on", "true", "yes":
				o.foreignKeys = true
			case "0", "off", "false", "no":
			default:
				ok = false
			}
		case "_journal_mode":
			o.wal = strings.EqualFold(v, "WAL")
			ok = ok && o.wal
		default:
			return o, fmt.Errorf("bloodsqlite: unsupported DSN parameter %q", key)
		}
		if !ok {
			return o, fmt.Errorf("bloodsqlite: unsupported DSN value %s=%q", key, all)
		}
	}
	if o.wal && o.mode != modeCreate {
		return o, errors.New("bloodsqlite: _journal_mode needs mode=rwc")
	}
	if immutable {
		if o.mode != modeReadOnly {
			return o, errors.New("bloodsqlite: immutable needs mode=ro")
		}
		o.mode = modeImmutable
	}
	return o, nil
}

// NewConnector checks dsn completely. It does not open the database.
func NewConnector(dsn string) (driver.Connector, error) {
	o, err := parseDSN(dsn)
	if err != nil {
		return nil, err
	}
	return connector{o}, nil
}

type connector struct{ options }

func (connector) Driver() driver.Driver { return Driver{} }

func (k connector) Connect(ctx context.Context) (driver.Conn, error) {
	c := &conn{text: newErrorText()}
	if err := c.open(ctx, k.options); err != nil {
		return nil, err
	}
	// The library gives a connection 8 MiB of page cache. Use SQLite's default
	// as the reference driver does, since a pool holds many connections.
	if _, err := c.script(ctx, "PRAGMA cache_size=-2000"); err != nil {
		return nil, errors.Join(err, c.Close())
	}
	return c, nil
}

// conn needs no lock. database/sql makes one call at a time on a connection
// and on its statements and rows.
type conn struct {
	handle  handle
	text    errorText
	broken  error    // the library may have left the connection in any state
	tx      bool     // inside BeginTx
	inTx    bool     // SQLite had a transaction open after the last call that could change that
	lost    bool     // SQLite has ended the transaction, but its owner has not
	args    []byte   // reused by pack
	buffers [][]byte // for rows
}

// ready refuses statements that would run outside the transaction they were
// meant for, or on a connection in an unknown state.
func (c *conn) ready() error {
	if c.broken != nil {
		return fmt.Errorf("bloodsqlite: connection is unusable since an earlier call: %w", c.broken)
	}
	if c.lost {
		return &Error{code: abortRollback, text: "the transaction ended when an earlier statement failed"}
	}
	return nil
}

var (
	// SQLite ends a block comment at the first */ or EOF, but a bare /*
	// at EOF is two operators.
	sqlComment = regexp.MustCompile(`--[^\n\x00]*|/\*([^\x00]*?\*/|[^\x00]+$)`)
	rollback   = regexp.MustCompile(`(?i)^\s*ROLLBACK(\s+TRANSACTION)?\s*;?\s*$`)
)

// acknowledges reports that query is the ROLLBACK with which the owner of a
// lost transaction ends it. SQLite has nothing left to roll back. A sql.Tx ends
// by its own methods only.
func (c *conn) acknowledges(query string) bool {
	if !c.lost || c.tx || c.broken != nil {
		return false
	}
	// A full rollback has no quoted tokens. Comments separate keywords,
	// so ROLL/**/BACK must still fail.
	return rollback.MatchString(sqlComment.ReplaceAllString(query, " "))
}

// controls reports whether query could open or end a transaction and still
// succeed. It may say so of others, which costs them one call.
func controls(query string) bool {
	query = strings.TrimLeft(query, " \t\n\f\r")
	end := strings.IndexFunc(query, func(r rune) bool { return (r|0x20) < 'a' || (r|0x20) > 'z' })
	if end < 0 {
		end = len(query)
	}
	switch strings.ToUpper(query[:end]) {
	case "SELECT", "WITH", "VALUES", "INSERT", "REPLACE", "UPDATE", "DELETE", "PRAGMA", "CREATE", "ALTER", "DROP":
		return false
	}
	return true
}

func (c *conn) Prepare(query string) (driver.Stmt, error) {
	return c.PrepareContext(context.Background(), query)
}

func (c *conn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	if err := c.ready(); err != nil && !c.acknowledges(query) {
		return nil, err
	}
	s, err := c.prepare(ctx, query)
	if isScript(err, query) {
		return &stmt{c: c, text: query}, nil
	}
	if err != nil {
		return nil, err
	}
	return s, nil
}

// isScript tells from the error of prepare that query is not one statement but
// none or several.
func isScript(err error, query string) bool {
	var e *LibraryError
	if !errors.As(err, &e) {
		return false
	}
	return e.ID == noStatement-1<<31 || e.ID == badArgument-1<<31 && !strings.Contains(query, "\x00")
}

func (c *conn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if c.acknowledges(query) {
		c.lost = false
		return result{}, nil
	}
	if err := c.ready(); err != nil {
		return nil, err
	}
	if len(args) == 0 {
		r, err := c.script(ctx, query)
		if err != nil {
			return nil, err
		}
		return r, nil
	}
	s, err := c.prepareOne(ctx, query)
	if err != nil {
		return nil, err
	}
	r, err := s.ExecContext(ctx, args)
	if e := s.finalize(); err == nil && e != nil {
		return nil, e
	}
	return r, err
}

func (c *conn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if err := c.ready(); err != nil {
		return nil, err
	}
	s, err := c.prepareOne(ctx, query)
	if err != nil {
		return nil, err
	}
	r, err := s.QueryContext(ctx, args)
	if err != nil {
		_ = s.finalize() // the same error again
		return nil, err
	}
	s.closing = true
	return r, nil
}

func (c *conn) prepareOne(ctx context.Context, query string) (*stmt, error) {
	s, err := c.prepare(ctx, query)
	if isScript(err, query) {
		return nil, errors.New("bloodsqlite: rows and arguments need exactly one statement")
	}
	return s, err
}

func (c *conn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}

// BeginTx starts a deferred transaction. SQLite's are always serializable, and
// like the reference driver this one does not enforce ReadOnly.
func (c *conn) BeginTx(ctx context.Context, _ driver.TxOptions) (driver.Tx, error) {
	if err := c.ready(); err != nil {
		return nil, err
	}
	if _, err := c.script(ctx, "BEGIN"); err != nil {
		return nil, err
	}
	c.tx = true
	return tx{c}, nil
}

type tx struct{ c *conn }

// Commit leaves no transaction open even when it fails.
func (t tx) Commit() error {
	c := t.c
	defer func() { c.tx, c.lost = false, false }()
	if err := c.ready(); err != nil {
		return err
	}
	_, err := c.script(context.Background(), "COMMIT")
	if err != nil && !c.lost && c.broken == nil {
		// If this fails too, IsValid keeps the connection out of the pool.
		_, _ = c.script(context.Background(), "ROLLBACK")
	}
	return err
}

func (t tx) Rollback() error {
	c := t.c
	defer func() { c.tx, c.lost = false, false }()
	if c.lost {
		return nil
	}
	if err := c.ready(); err != nil {
		return err
	}
	_, err := c.script(context.Background(), "ROLLBACK")
	return err
}

func (c *conn) Ping(ctx context.Context) error {
	_, err := c.ExecContext(ctx, "SELECT 1", nil)
	return err
}

// ResetSession runs before a pooled connection is used again. Nothing has been
// sent yet, so ErrBadConn makes database/sql safely pick another one.
func (c *conn) ResetSession(context.Context) error {
	if c.broken != nil {
		return driver.ErrBadConn
	}
	return nil
}

// IsValid runs before a connection goes back to the pool. It asks SQLite about
// transactions and paused statements. An owner that left a lost transaction
// unacknowledged has not cleaned up.
func (c *conn) IsValid() bool {
	if c.broken != nil || c.lost {
		return false
	}
	open, active, err := c.state()
	return err == nil && !open && !active
}

// Close rolls back what is still open, also after a trap.
func (c *conn) Close() error { return c.close() }

type result struct{ changes, rowID int64 }

func (r result) LastInsertId() (int64, error) { return r.rowID, nil }
func (r result) RowsAffected() (int64, error) { return r.changes, nil }
