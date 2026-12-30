package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/zachjustice/quality-flipping-algorithm/internal/sqlitedriver"
)

// hookedConnector calls before ahead of every statement of a store. after, if
// set, decides what the store hears of one that succeeded without rows.
type hookedConnector struct {
	driver.Connector
	opened int
	before func(query string) error
	after  func(query string) error
}

type contextConn interface {
	driver.Conn
	driver.ConnBeginTx
	driver.ConnPrepareContext
	driver.ExecerContext
	driver.QueryerContext
	driver.SessionResetter
	driver.Validator
}

type hookedConn struct {
	contextConn
	c *hookedConnector
}

func (c *hookedConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	c.opened++
	return &hookedConn{conn.(contextConn), c}, nil
}

func (c *hookedConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if err := c.c.before(query); err != nil {
		return nil, err
	}
	return c.contextConn.QueryContext(ctx, query, args)
}

func (c *hookedConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if err := c.c.before(query); err != nil {
		return nil, err
	}
	result, err := c.contextConn.ExecContext(ctx, query, args)
	if err == nil && c.c.after != nil {
		err = c.c.after(query)
	}
	return result, err
}

// hookedStore is a second store on collector's file with one connection.
func hookedStore(t *testing.T, collector *Store, timeout string) (*Store, *hookedConnector) {
	t.Helper()
	base, err := sqlitedriver.NewConnector(collector.DBPath + "?_busy_timeout=" + timeout)
	if err != nil {
		t.Fatal(err)
	}
	c := &hookedConnector{Connector: base, before: func(string) error { return nil }}
	db := sql.OpenDB(c)
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	return &Store{DBPath: collector.DBPath, db: db}, c
}

// The markers, the raw ends and the complete hours of one read come from one
// snapshot, whatever a collector commits between them.
func TestHourlySnapshotIgnoresAConcurrentCollector(t *testing.T) {
	collector := newTestStore(t)
	window := func(price int64) map[int64]Row {
		return map[int64]Row{1: {AvgHighPrice: p(price + 10), AvgLowPrice: p(price), HighPriceVolume: 2, LowPriceVolume: 2}}
	}
	// Half of the first hour, two complete ones and half of the last.
	const start, end = 3600 + 1800, 4*3600 + 1799
	const firstFull, lastFull = 2 * 3600, 3 * 3600
	collect := func(price int64) error {
		for ts := int64(3600); ts < 5*3600; ts += BucketSeconds {
			if _, err := collector.InsertWindow(ts, window(price)); err != nil {
				return err
			}
		}
		return collector.rollUp(firstFull, lastFull, cacheTestBidQ)
	}
	if err := collect(100); err != nil {
		t.Fatal(err)
	}
	want, valid, err := collector.readHourlySnapshot(start, end, firstFull, lastFull, cacheTestBidQ)
	if err != nil || !valid || len(want[1]) != 4 {
		t.Fatalf("before: %v, %v, %v", want, valid, err)
	}

	reader, hook := hookedStore(t, collector, "5000")
	reader.db.SetMaxOpenConns(0) // a read outside the transaction shall fail, not hang
	// Three queries follow the one that validates the markers.
	price, reads := int64(100), 0
	hook.before = func(query string) error {
		if !strings.Contains(query, "SELECT") || strings.Contains(query, "FROM hourly_rolled") {
			return nil
		}
		reads++
		price += 100
		return collect(price)
	}
	got, valid, err := reader.readHourlySnapshot(start, end, firstFull, lastFull, cacheTestBidQ)
	if err != nil || !valid || reads != 3 {
		t.Fatalf("during collection: valid %v, %v after %d reads", valid, err, reads)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("a read mixed snapshots:\n got %v\nwant %v", got, want)
	}

	// The next transaction sees all of it.
	hook.before = func(string) error { return nil }
	want, _, err = collector.readHourlySnapshot(start, end, firstFull, lastFull, cacheTestBidQ)
	if err != nil {
		t.Fatal(err)
	}
	if again, valid, err := reader.readHourlySnapshot(start, end, firstFull, lastFull, cacheTestBidQ); err != nil || !valid || !reflect.DeepEqual(again, want) {
		t.Errorf("the next read = %v, %v, %v, want %v", again, valid, err, want)
	}
	if low := want[1][0].BidVWAP; low == nil || *low != 400 {
		t.Errorf("the collector's last price did not arrive: %v", low)
	}
}

// A failed roll-up must keep the hour's rows and marker, and must not leave the
// collector waiting, even when its rollback fails too.
func TestAFailedRollUpReleasesTheCollector(t *testing.T) {
	refused := errors.New("refused")
	for _, broken := range []string{"BEGIN IMMEDIATE", "INSERT OR REPLACE INTO hourly_rolled", "COMMIT", "ROLLBACK"} {
		t.Run(broken, func(t *testing.T) {
			collector := newTestStore(t)
			row := map[int64]Row{1: {AvgHighPrice: p(110), AvgLowPrice: p(100), HighPriceVolume: 2, LowPriceVolume: 2}}
			if _, err := collector.InsertWindow(3600, row); err != nil {
				t.Fatal(err)
			}
			if err := collector.rollUp(3600, 3600, cacheTestBidQ); err != nil {
				t.Fatal(err)
			}
			roller, hook := hookedStore(t, collector, "0")
			fault := func(query string) error {
				if strings.HasPrefix(query, broken) || broken == "ROLLBACK" && query == "COMMIT" {
					return refused
				}
				return nil
			}
			// A BEGIN that reports an error may still have opened a transaction.
			if broken == "BEGIN IMMEDIATE" {
				hook.after = fault
			} else {
				hook.before = fault
			}
			if err := roller.rollUpHour(3600, 0.9); !errors.Is(err, refused) {
				t.Fatalf("rollUpHour = %v", err)
			}
			hook.before, hook.after = func(string) error { return nil }, nil

			// Refuses to wait, so a lock left behind shows at once.
			impatient, _ := hookedStore(t, collector, "0")
			var quantile float64
			var rows int
			if err := impatient.db.QueryRow(`SELECT bid_quantile, (SELECT count(*) FROM hourly) FROM hourly_rolled`).Scan(&quantile, &rows); err != nil || quantile != cacheTestBidQ || rows != 1 {
				t.Errorf("rollup afterwards: quantile %v, %d rows, %v, want the old one", quantile, rows, err)
			}
			if _, err := impatient.InsertWindow(3900, row); err != nil {
				t.Errorf("the collector cannot write: %v", err)
			}
			if err := roller.rollUpHour(3600, 0.9); err != nil {
				t.Errorf("the next roll-up: %v", err)
			}
			if replaced := hook.opened == 2; replaced != (broken == "ROLLBACK") {
				t.Errorf("%d connections opened", hook.opened)
			}
		})
	}
}
