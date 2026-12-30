package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/zachjustice/quality-flipping-algorithm/internal/sqlitedriver"
)

// loggingConnector notes the statements a store prepares to run repeatedly and
// the queries it reads rows from.
type loggingConnector struct {
	driver.Connector
	prepared []*loggedStmt
	queries  []loggedQuery
}

type loggedQuery struct {
	text string
	args []any
}

type loggedConn struct {
	contextConn
	c *loggingConnector
}

type loggedStmt struct {
	driver.Stmt
	text   string
	runs   int
	closed bool
}

func (c *loggingConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &loggedConn{conn.(contextConn), c}, nil
}

func (c *loggedConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	stmt, err := c.contextConn.PrepareContext(ctx, query)
	if err != nil {
		return nil, err
	}
	s := &loggedStmt{Stmt: stmt, text: query}
	c.c.prepared = append(c.c.prepared, s)
	return s, nil
}

func (c *loggedConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	q := loggedQuery{text: query}
	for _, a := range args {
		q.args = append(q.args, a.Value)
	}
	c.c.queries = append(c.c.queries, q)
	return c.contextConn.QueryContext(ctx, query, args)
}

func (s *loggedStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	s.runs++
	return s.Stmt.(driver.StmtExecContext).ExecContext(ctx, args)
}

func (s *loggedStmt) Close() error {
	s.closed = true
	return s.Stmt.Close()
}

// loggedStore is a second store on s's file with one connection.
func loggedStore(t *testing.T, s *Store) (*Store, *loggingConnector) {
	t.Helper()
	base, err := sqlitedriver.NewConnector(s.DBPath + "?_busy_timeout=0")
	if err != nil {
		t.Fatal(err)
	}
	c := &loggingConnector{Connector: base}
	db := sql.OpenDB(c)
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	return &Store{DBPath: s.DBPath, db: db}, c
}

// prices returns a window in which neighbouring items miss different prices.
func prices(items, base int64) map[int64]Row {
	window := map[int64]Row{}
	for id := int64(1); id <= items; id++ {
		row := Row{HighPriceVolume: base + id%5, LowPriceVolume: base + id%3}
		if id%2 == 0 {
			row.AvgHighPrice = p(base + 2*id)
		}
		if id%3 == 0 {
			row.AvgLowPrice = p(base + id)
		}
		window[id] = row
	}
	return window
}

func stored(t *testing.T, s *Store, ts int64) map[int64]Row {
	t.Helper()
	series, err := s.LoadAllSeries(nil, &ts, &ts)
	if err != nil {
		t.Fatal(err)
	}
	window := map[int64]Row{}
	for id, points := range series {
		q := points[0]
		window[id] = Row{q.AvgHighPrice, q.AvgLowPrice, q.HighPriceVolume, q.LowPriceVolume}
	}
	return window
}

// A window compiles its insert once, whatever its size, and binds every value
// of every row. A price left over from the row before would look like a trade.
func TestLoopsPrepareOnceAndBindEveryValue(t *testing.T) {
	const items, hour = 400, 3600
	s, log := loggedStore(t, newTestStore(t))
	once := func(what string, runs int) {
		t.Helper()
		if len(log.prepared) != 1 {
			t.Fatalf("%s prepared %d statements, want 1", what, len(log.prepared))
		}
		if st := log.prepared[0]; st.runs != runs || !st.closed {
			t.Errorf("%s ran its statement %d times, closed %v, want %d and closed: %s", what, st.runs, st.closed, runs, st.text)
		}
		log.prepared = nil
	}
	for _, base := range []int64{100, 5000} { // the second replaces the first
		want := prices(items, base)
		if n, err := s.InsertWindow(hour, want); err != nil || n != items {
			t.Fatalf("InsertWindow = %d, %v", n, err)
		}
		once("InsertWindow", items)
		if got := stored(t, s, hour); !reflect.DeepEqual(got, want) {
			t.Errorf("window %d is not stored as given", base)
		}
	}
	if err := s.rollUpHour(hour, 0.3); err != nil {
		t.Fatal(err)
	}
	once("rollUpHour", items)
	assertMatchesRaw(t, s, hour, hour+3599, 0.3)
}

// A row refused in the middle of a window takes the whole window back and
// leaves the connection ready for the next one.
func TestARefusedRowTakesItsWindowBack(t *testing.T) {
	const items, ts = 400, 3600
	s, log := loggedStore(t, newTestStore(t))
	before := prices(items, 100)
	if _, err := s.InsertWindow(ts, before); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`CREATE TRIGGER refuse BEFORE INSERT ON five_minute
		WHEN (SELECT count(*) FROM five_minute WHERE high_price_volume >= 5000) = 200 BEGIN SELECT RAISE(ABORT, 'refused'); END`); err != nil {
		t.Fatal(err)
	}
	log.prepared = nil
	if n, err := s.InsertWindow(ts, prices(items, 5000)); err == nil || n != 0 || !strings.Contains(err.Error(), "refused") {
		t.Fatalf("InsertWindow = %d, %v, want the refusal", n, err)
	}
	if st := log.prepared[0]; st.runs != 201 || !st.closed {
		t.Errorf("the loop ran %d times, closed %v, want 201 and closed", st.runs, st.closed)
	}
	if got := stored(t, s, ts); !reflect.DeepEqual(got, before) {
		t.Error("a refused window left rows behind")
	}
	if _, err := s.db.Exec("DROP TRIGGER refuse"); err != nil {
		t.Fatal(err)
	}
	after := prices(items, 5000)
	if _, err := s.InsertWindow(ts, after); err != nil {
		t.Fatal(err)
	}
	if got := stored(t, s, ts); !reflect.DeepEqual(got, after) {
		t.Error("the next window is not stored as given")
	}
}

// sorts reports whether SQLite must collect and sort rows before it returns
// the first, and whether it reads five_minute without a bound on the key.
func sorts(t *testing.T, s *Store, q loggedQuery) (sorted, unbounded bool) {
	t.Helper()
	rows, err := s.db.Query("EXPLAIN QUERY PLAN "+q.text, q.args...)
	if err != nil {
		t.Fatalf("%s: %v", q.text, err)
	}
	defer rows.Close()
	steps := 0
	for ; rows.Next(); steps++ {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		sorted = sorted || strings.Contains(detail, "TEMP B-TREE")
		unbounded = unbounded || strings.HasPrefix(detail, "SCAN five_minute") || detail == "SCAN f"
	}
	if err := rows.Err(); err != nil || steps == 0 {
		t.Fatalf("%d plan steps, %v", steps, err)
	}
	return sorted, unbounded
}

// The market-wide reads follow the key, so SQLite neither holds nor spills the
// window before its first row (#456). One item's read sorts, but only that
// item's rows, which it seeks (#466).
func TestMarketReadsFollowTheKey(t *testing.T) {
	origin := newTestStore(t)
	for ts := int64(3600); ts < 4*3600; ts += BucketSeconds {
		if _, err := origin.InsertWindow(ts, prices(20, 100)); err != nil {
			t.Fatal(err)
		}
	}
	s, log := loggedStore(t, origin)
	for _, c := range []struct {
		name    string
		maySort bool
		read    func() error
	}{
		{"whole market with partial hours", false, func() error {
			_, err := s.HourlyMetrics(3600+600, 4*3600-601, nil, 0.3)
			return err
		}},
		{"bucket volumes", false, func() error {
			return s.ScanBucketVolumes(3600, 4*3600, func(BucketVolume) error { return nil })
		}},
		{"one item", true, func() error {
			_, err := s.HourlyMetrics(3600, 4*3600-1, []int64{7}, 0.3)
			return err
		}},
	} {
		log.queries = nil
		if err := c.read(); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		queries, checked := log.queries, 0
		for _, q := range queries {
			if !strings.Contains(q.text, "FROM five_minute") && !strings.Contains(q.text, "FROM hourly\n") {
				continue
			}
			checked++
			if sorted, unbounded := sorts(t, s, q); sorted && !c.maySort || unbounded {
				t.Errorf("%s: sorted %v, unbounded %v: %s", c.name, sorted, unbounded, q.text)
			}
		}
		if checked == 0 {
			t.Errorf("%s: none of %d queries reads the market", c.name, len(queries))
		}
	}
	// The plans above would show either fault.
	if sorted, unbounded := sorts(t, s, loggedQuery{text: "SELECT ts FROM five_minute ORDER BY item_id"}); !sorted || !unbounded {
		t.Errorf("a sorted full scan is reported as sorted %v, unbounded %v", sorted, unbounded)
	}
}

// Stopping a scan must end its snapshot at once. An unfinished one would keep
// the collector's WAL from being checkpointed.
func TestStoppingAScanReleasesItsSnapshot(t *testing.T) {
	collector := newTestStore(t)
	for ts := int64(300); ts <= 3000; ts += BucketSeconds {
		if _, err := collector.InsertWindow(ts, prices(3000, 100)); err != nil {
			t.Fatal(err)
		}
	}
	writer, _ := loggedStore(t, collector) // does not wait for readers
	price := int64(100)
	blocked := func() bool {
		t.Helper()
		price++ // SQLite may write nothing for the row it already has
		if _, err := writer.InsertWindow(6000, prices(1, price)); err != nil {
			t.Fatal(err)
		}
		var busy, frames, done int
		if err := writer.db.QueryRow("PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &frames, &done); err != nil {
			t.Fatal(err)
		}
		return busy != 0
	}
	reader, _ := loggedStore(t, collector)
	stop := errors.New("stop")
	for _, after := range []int{1, 2, 40, 5000} {
		seen := 0
		err := reader.ScanBucketVolumes(300, 3000, func(BucketVolume) error {
			if seen++; seen < after {
				return nil
			}
			if !blocked() {
				t.Error("an open scan holds no snapshot, so this test shows nothing")
			}
			return stop
		})
		if !errors.Is(err, stop) || seen != after {
			t.Fatalf("stopped after %d rows with %v, want %d", seen, err, after)
		}
		if blocked() {
			t.Errorf("a scan stopped after %d rows kept its snapshot", after)
		}
	}
	if n := reader.db.Stats().OpenConnections; n != 1 {
		t.Errorf("%d connections, want the same 1", n)
	}
}

// A scan's memory must not follow its length. A fresh process per scan shows
// the peak of everything, SQLite's memory included.
func TestAScanStreamsInBoundedMemory(t *testing.T) {
	const windows, items = 300, 5000
	if path := os.Getenv("STORE_TEST_SCAN"); path != "" {
		s, err := OpenExistingReadOnly(path)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		n, _ := strconv.Atoi(os.Getenv("STORE_TEST_WINDOWS"))
		rows := 0
		if err := s.ScanBucketVolumes(1, int64(n)*BucketSeconds, func(BucketVolume) error { rows++; return nil }); err != nil {
			t.Fatal(err)
		}
		if rows != n*items {
			t.Fatalf("scanned %d rows, want %d", rows, n*items)
		}
		return
	}
	origin := newTestStore(t)
	if _, err := origin.db.Exec(fmt.Sprintf(`WITH RECURSIVE w(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM w WHERE n < %d),
		i(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM i WHERE n < %d)
		INSERT INTO five_minute SELECT w.n*%d, i.n, 1000+i.n, 900+i.n, 5, 6 FROM w CROSS JOIN i`, windows, items, BucketSeconds)); err != nil {
		t.Fatal(err)
	}
	peak := func(n int) int64 {
		t.Helper()
		cmd := exec.Command(os.Args[0], "-test.run=^TestAScanStreamsInBoundedMemory$")
		cmd.Env = append(os.Environ(), "STORE_TEST_SCAN="+origin.DBPath, "STORE_TEST_WINDOWS="+strconv.Itoa(n))
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		peak := cmd.ProcessState.SysUsage().(*syscall.Rusage).Maxrss
		if runtime.GOOS == "linux" {
			peak *= 1024 // counts kilobytes there
		}
		return peak
	}
	// The shorter scan is long enough for the caches and Go's heap to settle.
	small, large := peak(windows/10), peak(windows)
	t.Logf("peak of %d rows: %.1f MB, of %d rows: %.1f MB", windows/10*items, float64(small)/1e6, windows*items, float64(large)/1e6)
	// Three integers of each additional row would take 32 MB.
	if limit := int64(8e6); large-small > limit {
		t.Errorf("the longer scan took %d bytes more, limit %d", large-small, limit)
	}
}
