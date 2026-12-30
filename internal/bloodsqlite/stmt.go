//go:build bloodsqlite

package bloodsqlite

import (
	"context"
	"database/sql/driver"
	"fmt"
	"io"
	"math"
)

// stmt is a prepared statement. Without a handle it is a script, which is
// compiled for every run.
type stmt struct {
	c          *conn
	text       string
	handle     handle
	parameters int
	columns    []string
	recompiled int64 // when columns were read
	controls   bool  // may open or end a transaction
	busy       bool  // rows are open
	closing    bool  // finalize when they close
}

func (s *stmt) NumInput() int {
	if s.handle == 0 {
		return -1
	}
	return s.parameters
}

func (s *stmt) Close() error {
	if s.busy {
		s.closing = true
		return nil
	}
	if s.handle == 0 {
		return nil
	}
	return s.finalize()
}

func named(args []driver.Value) []driver.NamedValue {
	n := make([]driver.NamedValue, len(args))
	for i, v := range args {
		n[i] = driver.NamedValue{Ordinal: i + 1, Value: v}
	}
	return n
}

func (s *stmt) Exec(args []driver.Value) (driver.Result, error) {
	return s.ExecContext(context.Background(), named(args))
}

func (s *stmt) Query(args []driver.Value) (driver.Rows, error) {
	return s.QueryContext(context.Background(), named(args))
}

func (s *stmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	// SQLite steps open rows from the statement itself, so run a second one.
	if s.handle == 0 || s.busy || s.c.acknowledges(s.text) {
		return s.c.ExecContext(ctx, s.text, args)
	}
	if err := s.c.ready(); err != nil {
		return nil, err
	}
	packed, err := s.c.pack(args)
	if err != nil {
		return nil, err
	}
	r, err := s.execute(ctx, packed)
	if err != nil {
		return nil, err
	}
	return r, nil
}

func (s *stmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	c := s.c
	if s.handle == 0 || s.busy {
		return c.QueryContext(ctx, s.text, args)
	}
	if err := c.ready(); err != nil {
		return nil, err
	}
	packed, err := c.pack(args)
	if err != nil {
		return nil, err
	}
	q, err := startRequest(ctx)
	if err != nil {
		return nil, err
	}
	defer q.end()
	r := &rows{s: s, ctx: ctx, buf: c.takeBuffer(), batch: 1}
	// Only one row, since a caller may want no more and the next can be costly
	// to find.
	err = r.fetch(q, packed, 1)
	// Complete a write under the same request. If the context ended between two
	// requests, resetting the paused write would commit it.
	for err == nil && r.writes && !r.ended {
		err = r.fetch(q, nil, 0)
	}
	if err == nil && (s.columns == nil || s.recompiled != r.recompiled) {
		s.recompiled = r.recompiled
		err = s.loadColumns(r.columnCount)
	}
	s.busy = true
	if err != nil {
		_ = r.Close()
		return nil, err
	}
	r.columns = s.columns
	return r, nil
}

// pack encodes args for one call. The next one overwrites them.
func (c *conn) pack(args []driver.NamedValue) ([]byte, error) {
	b := c.args[:0]
	for i := range args {
		a := &args[i]
		if a.Name != "" || a.Ordinal != i+1 {
			return nil, fmt.Errorf("bloodsqlite: argument %d is not positional", i+1)
		}
		switch v := a.Value.(type) {
		case nil:
			b = append(b, classNull)
		case int64:
			b = order.AppendUint64(append(b, classInteger), uint64(v))
		case float64:
			b = order.AppendUint64(append(b, classReal), math.Float64bits(v))
		case bool:
			n := uint64(0)
			if v {
				n = 1
			}
			b = order.AppendUint64(append(b, classInteger), n)
		case string:
			if len(v) > math.MaxInt32 {
				return nil, fmt.Errorf("bloodsqlite: argument %d is too large", i+1)
			}
			b = append(order.AppendUint32(append(b, classText), uint32(len(v))), v...)
		case []byte:
			if v == nil {
				b = append(b, classNull)
				break
			}
			if len(v) > math.MaxInt32 {
				return nil, fmt.Errorf("bloodsqlite: argument %d is too large", i+1)
			}
			b = append(order.AppendUint32(append(b, classBlob), uint32(len(v))), v...)
		default:
			// time.Time in particular. The schema stores integers.
			return nil, fmt.Errorf("bloodsqlite: argument %d has unsupported type %T", i+1, v)
		}
	}
	if cap(b) <= maxKept {
		c.args = b
	}
	return b, nil
}

const (
	bufferSize = 32 << 10
	maxKept    = 64 << 10 // larger buffers are not kept with the connection
)

func (c *conn) takeBuffer() []byte {
	if n := len(c.buffers); n > 0 {
		b := c.buffers[n-1]
		c.buffers = c.buffers[:n-1]
		return b
	}
	return make([]byte, bufferSize)
}

func (c *conn) returnBuffer(b []byte) {
	if len(b) <= maxKept && len(c.buffers) < 4 {
		c.buffers = append(c.buffers, b)
	}
}

// rows hands out the packed rows in buf[pos:end] and fetches more when it runs
// out.
type rows struct {
	s           *stmt
	ctx         context.Context
	columns     []string
	buf         []byte
	pos, end    int
	unread      int
	batch       uint32
	columnCount int
	recompiled  int64
	writes      bool
	ended       bool  // the library has reset the statement
	err         error // for after the unread rows
	closed      bool
}

func (r *rows) grow(need int) {
	b := make([]byte, max(2*len(r.buf), r.end+need))
	copy(b, r.buf[:r.end])
	r.buf = b
}

func (r *rows) Columns() []string { return r.columns }

func (r *rows) Next(dest []driver.Value) error {
	for r.unread == 0 {
		if r.err != nil {
			return r.err
		}
		if r.ended {
			return io.EOF
		}
		r.err = r.refill()
	}
	r.unread--
	b := r.buf[r.pos:r.end]
	for i := range dest {
		switch b[0] {
		case classInteger:
			dest[i] = int64(order.Uint64(b[1:9]))
			b = b[9:]
		case classReal:
			dest[i] = math.Float64frombits(order.Uint64(b[1:9]))
			b = b[9:]
		case classNull:
			dest[i] = nil
			b = b[1:]
		default:
			n := 5 + int(order.Uint32(b[1:5]))
			if b[0] == classText {
				dest[i] = string(b[5:n])
			} else {
				// Not nil when empty, which would read as NULL.
				dest[i] = append(make([]byte, 0, n-5), b[5:n]...)
			}
			b = b[n:]
		}
	}
	r.pos = r.end - len(b)
	return nil
}

func (r *rows) refill() error {
	if err := r.s.c.ready(); err != nil {
		return err
	}
	q, err := startRequest(r.ctx)
	if err != nil {
		return err
	}
	defer q.end()
	r.pos, r.end = 0, 0
	// Read far ahead only for callers that keep reading.
	if r.batch = r.batch * 32; r.batch > 32 {
		r.batch = 0
	}
	return r.fetch(q, nil, r.batch)
}

func (r *rows) Close() error {
	if r.closed {
		return nil
	}
	r.closed = true
	s := r.s
	s.busy = false
	s.c.returnBuffer(r.buf)
	r.buf = nil
	if s.closing {
		return s.finalize()
	}
	if r.ended {
		return nil
	}
	return s.reset()
}
