// Command client runs one database/sql workload in a fresh process and writes
// its raw timings. The build tag bloodsqlite selects the Blood driver, without
// it the client uses the reference driver. Everything else is shared.
//
//	client -mode generate -workload NAME -db FILE write the fixture
//	client -mode run -workload NAME -db FILE      time a workload on a copy of it
//	client -mode verify -workload NAME -db FILE   check what that run stored
//
// The suite "release" has databases of its own, and modes that take their
// directory and the flip to start: fixture, release, stored, trace, fullscan and
// restricted (release.go). They need the build tag "release". Without it client
// links no more than its own suites use, because the pages of a larger program
// would count as peak memory and hide a part of any difference.
package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"slices"
	"syscall"
	"time"

	"github.com/zachjustice/quality-flipping-algorithm/internal/sqlitedriver"
	"github.com/zachjustice/quality-flipping-algorithm/internal/store"
	"github.com/zachjustice/quality-flipping-algorithm/tools/blood-sqlite/perf"
)

// The fixture is larger than a connection's 2 MB page cache.
const (
	buckets = 300
	items   = 1000
	orders  = 5000
	owners  = 50
)

const schema = `
CREATE TABLE prices (
    ts INTEGER NOT NULL, item INTEGER NOT NULL, high INTEGER, low INTEGER,
    high_volume INTEGER NOT NULL, low_volume INTEGER NOT NULL, mean REAL,
    PRIMARY KEY (ts, item)
) WITHOUT ROWID;
CREATE TABLE loaded (
    ts INTEGER NOT NULL, item INTEGER NOT NULL, high INTEGER, low INTEGER,
    high_volume INTEGER NOT NULL, low_volume INTEGER NOT NULL, mean REAL,
    PRIMARY KEY (ts, item)
) WITHOUT ROWID;
CREATE TABLE orders (
    id INTEGER PRIMARY KEY, owner TEXT NOT NULL, status TEXT NOT NULL, revision INTEGER NOT NULL,
    price INTEGER NOT NULL, fill REAL NOT NULL, note TEXT, updated_ms INTEGER NOT NULL
);
CREATE INDEX orders_owner ON orders(owner, updated_ms);
CREATE TABLE order_events (
    event_id INTEGER PRIMARY KEY, order_id INTEGER NOT NULL REFERENCES orders(id),
    revision INTEGER NOT NULL, status TEXT NOT NULL, at_ms INTEGER NOT NULL
);`

// price and order define every stored value, so expected results never come
// from a database.
type price struct {
	ts, item              int64
	high, low             sql.NullInt64
	highVolume, lowVolume int64
	mean                  sql.NullFloat64
}

func priceAt(bucket, item int) price {
	n := int64(bucket)*7919 + int64(item)*104729
	p := price{ts: int64(bucket) * 300, item: int64(item), highVolume: n % 5000, lowVolume: n % 3001}
	if n%11 != 0 {
		p.high = sql.NullInt64{Int64: n%2_000_000 + 100, Valid: true}
	}
	if n%13 != 0 {
		p.low = sql.NullInt64{Int64: n%1_900_000 + 50, Valid: true}
	}
	if p.high.Valid && p.low.Valid {
		p.mean = sql.NullFloat64{Float64: float64(p.high.Int64+p.low.Int64) / 2, Valid: true}
	}
	return p
}

func (p price) sum() float64 {
	return float64(p.ts+2*p.item+3*p.high.Int64+5*p.low.Int64+7*p.highVolume+11*p.lowVolume) + p.mean.Float64
}

type order struct {
	id, revision, price int64
	owner, status       string
	fill                float64
	note                sql.NullString
}

func orderAt(id int) order {
	o := order{id: int64(id), price: int64(id*37%90_000 + 1), owner: fmt.Sprintf("owner-%04d", id%owners),
		status: "open", fill: float64(id%8) / 8}
	if id%3 != 0 {
		o.note = sql.NullString{String: fmt.Sprintf("note for order %d", id), Valid: true}
	}
	return o
}

func (o order) sum() float64 {
	return float64(o.id+2*o.revision+3*o.price+int64(len(o.owner)+len(o.status)+len(o.note.String))) + o.fill
}

// pick spreads request i over n keys.
func pick(i, n int) int { return int(uint64(i) * 2654435761 % uint64(n)) }

type workload struct {
	requests, warmup, rows int
	prepare                func(context.Context, *sql.DB) (func(i int) (float64, error), error)
	market                 func(*store.Store) func(i int) (float64, error) // instead of prepare, on a market.db
	want                   func(i int) float64
	stored                 func(db *sql.DB, requests int) error
}

const (
	scanBuckets = 2
	insertRows  = 200
)

var workloads = map[string]workload{
	"lookup": {requests: 60000, warmup: 6000, rows: 1, prepare: lookup, stored: unchanged,
		want: func(i int) float64 { return orderAt(pick(i, orders) + 1).sum() }},
	"scan": {requests: 1500, warmup: 150, rows: scanBuckets * items, prepare: scan, stored: unchanged,
		want: func(i int) (sum float64) {
			first := pick(i, buckets-scanBuckets)
			for b := first; b < first+scanBuckets; b++ {
				for n := range items {
					sum += priceAt(b, n).sum()
				}
			}
			return sum
		}},
	"insert": {requests: 3000, warmup: 300, rows: insertRows, prepare: insert, stored: insertStored,
		want: func(int) float64 { return insertRows }},
	"journal": {requests: 60000, warmup: 1000, rows: 3, prepare: journalStep, stored: journalStored,
		want: func(i int) float64 { return float64(i/orders) + 1 }},

	"window": {requests: 1000, warmup: 2 * windowSlots, rows: windowItems, market: window, stored: windowStored,
		want: func(int) float64 { return windowItems }},
	"rollup": {requests: 1000, warmup: 5 * loops.hours, rows: 14*loops.items + 3, market: loops.rollup, stored: loops.rollupStored, want: loops.rollupWant()},
	"stream": {requests: 1000, warmup: 100, rows: streamBuckets * loops.items, market: loops.stream, stored: loops.unchanged, want: loops.streamWant},
}

func lookup(ctx context.Context, db *sql.DB) (func(int) (float64, error), error) {
	stmt, err := db.PrepareContext(ctx, "SELECT id, owner, status, revision, price, fill, note FROM orders WHERE id = ?")
	return func(i int) (float64, error) {
		var o order
		err := stmt.QueryRowContext(ctx, pick(i, orders)+1).
			Scan(&o.id, &o.owner, &o.status, &o.revision, &o.price, &o.fill, &o.note)
		return o.sum(), err
	}, err
}

func scan(ctx context.Context, db *sql.DB) (func(int) (float64, error), error) {
	stmt, err := db.PrepareContext(ctx, `SELECT ts, item, high, low, high_volume, low_volume, mean
		FROM prices WHERE ts BETWEEN ? AND ? ORDER BY ts, item`)
	return func(i int) (sum float64, err error) {
		first := pick(i, buckets-scanBuckets)
		rows, err := stmt.QueryContext(ctx, first*300, (first+scanBuckets-1)*300)
		if err != nil {
			return 0, err
		}
		defer rows.Close()
		for rows.Next() {
			var p price
			if err := rows.Scan(&p.ts, &p.item, &p.high, &p.low, &p.highVolume, &p.lowVolume, &p.mean); err != nil {
				return 0, err
			}
			sum += p.sum()
		}
		return sum, rows.Err()
	}, err
}

// insert follows store.InsertWindow, which has no context.
func insert(_ context.Context, db *sql.DB) (func(int) (float64, error), error) {
	return func(i int) (float64, error) {
		tx, err := db.Begin()
		if err != nil {
			return 0, err
		}
		defer tx.Rollback()
		stmt, err := tx.Prepare("INSERT OR REPLACE INTO loaded VALUES (?, ?, ?, ?, ?, ?, ?)")
		if err != nil {
			return 0, err
		}
		defer stmt.Close()
		var changed int64
		for n := range insertRows {
			p := priceAt(i, n)
			r, err := stmt.Exec(p.ts, p.item, p.high, p.low, p.highVolume, p.lowVolume, p.mean)
			if err != nil {
				return 0, err
			}
			rows, err := r.RowsAffected()
			if err != nil {
				return 0, err
			}
			changed += rows
		}
		return float64(changed), tx.Commit()
	}, nil
}

func statusFor(i int) string { return [...]string{"filled", "partly filled", "cancelled"}[i%3] }

// journalStep is a read, an update and an audit row in one immediate transaction,
// with prepared statements on one connection as the journal's cache keeps them.
func journalStep(ctx context.Context, db *sql.DB) (func(int) (float64, error), error) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	var stmts [3]*sql.Stmt
	for i, text := range []string{
		"SELECT owner, revision FROM orders WHERE id = ?",
		"UPDATE orders SET revision = revision + 1, status = ?, updated_ms = ? WHERE id = ? AND owner = ? AND revision = ? RETURNING revision",
		"INSERT INTO order_events (order_id, revision, status, at_ms) VALUES (?, ?, ?, ?)",
	} {
		if stmts[i], err = conn.PrepareContext(ctx, text); err != nil {
			return nil, err
		}
	}
	return func(i int) (_ float64, err error) {
		if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
			return 0, err
		}
		defer func() {
			if err != nil {
				_, e := conn.ExecContext(context.Background(), "ROLLBACK")
				err = errors.Join(err, e)
			}
		}()
		id, status := pick(i, orders)+1, statusFor(i)
		var owner string
		var revision, updated int64
		if err := stmts[0].QueryRowContext(ctx, id).Scan(&owner, &revision); err != nil {
			return 0, err
		}
		if err := stmts[1].QueryRowContext(ctx, status, i, id, owner, revision).Scan(&updated); err != nil {
			return 0, err
		}
		if _, err := stmts[2].ExecContext(ctx, id, updated, status, i); err != nil {
			return 0, err
		}
		_, err = conn.ExecContext(ctx, "COMMIT")
		return float64(updated), err
	}, nil
}

func expect(db *sql.DB, query string, want ...any) error {
	got := make([]any, len(want))
	into := make([]any, len(want))
	for i := range got {
		into[i] = &got[i]
	}
	if err := db.QueryRow(query).Scan(into...); err != nil {
		return fmt.Errorf("%s: %w", query, err)
	}
	if g, w := fmt.Sprint(got), fmt.Sprint(slices.Clone(want)); g != w {
		return fmt.Errorf("%s = %s, want %s", query, g, w)
	}
	return nil
}

func unchanged(db *sql.DB, _ int) error {
	return errors.Join(
		expect(db, "SELECT count(*) FROM prices", buckets*items),
		expect(db, "SELECT count(*), sum(revision) FROM orders", orders, 0),
		expect(db, "SELECT count(*) FROM loaded", 0))
}

func insertStored(db *sql.DB, requests int) error {
	rows, err := db.Query("SELECT ts, item, high, low, high_volume, low_volume, mean FROM loaded ORDER BY ts, item")
	if err != nil {
		return err
	}
	defer rows.Close()
	n := 0
	for ; rows.Next(); n++ {
		var p price
		if err := rows.Scan(&p.ts, &p.item, &p.high, &p.low, &p.highVolume, &p.lowVolume, &p.mean); err != nil {
			return err
		}
		if want := priceAt(n/insertRows, n%insertRows); p != want {
			return fmt.Errorf("stored row %d is %v, want %v", n, p, want)
		}
	}
	if n != requests*insertRows {
		return fmt.Errorf("stored %d rows, want %d", n, requests*insertRows)
	}
	return rows.Err()
}

func journalStored(db *sql.DB, requests int) error {
	rows, err := db.Query(`SELECT e.order_id, e.revision, e.status, e.at_ms, o.revision, o.status, o.updated_ms
		FROM order_events e JOIN orders o ON o.id = e.order_id ORDER BY e.event_id`)
	if err != nil {
		return err
	}
	defer rows.Close()
	i := 0
	for ; rows.Next(); i++ {
		var id, revision, at, lastRevision, updated int
		var status, lastStatus string
		if err := rows.Scan(&id, &revision, &status, &at, &lastRevision, &lastStatus, &updated); err != nil {
			return err
		}
		last := i + (requests-1-i)/orders*orders // the keys repeat after every order had its turn
		if id != pick(i, orders)+1 || revision != i/orders+1 || status != statusFor(i) || at != i ||
			lastRevision != last/orders+1 || lastStatus != statusFor(last) || updated != last {
			return fmt.Errorf("event %d is %d %d %q %d, order %d %q %d", i, id, revision, status, at, lastRevision, lastStatus, updated)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if i != requests {
		return fmt.Errorf("stored %d events, want %d", i, requests)
	}
	return expect(db, "SELECT sum(revision) FROM orders", requests)
}

func open(path, params string) (*sql.DB, error) {
	c, err := newConnector(path + "?_busy_timeout=5000&_foreign_keys=on" + params)
	if err != nil {
		return nil, err
	}
	db := sql.OpenDB(c)
	db.SetMaxOpenConns(4)
	db.SetMaxIdleConns(4)
	return db, nil
}

func generate(path string) error {
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("%s exists", path)
	}
	db, err := open(path, "&_journal_mode=WAL")
	if err != nil {
		return err
	}
	defer db.Close()
	if _, err := db.Exec(schema); err != nil {
		return err
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for b := range buckets {
		for n := range items {
			p := priceAt(b, n)
			if _, err := tx.Exec("INSERT INTO prices VALUES (?, ?, ?, ?, ?, ?, ?)",
				p.ts, p.item, p.high, p.low, p.highVolume, p.lowVolume, p.mean); err != nil {
				return err
			}
		}
	}
	for id := 1; id <= orders; id++ {
		o := orderAt(id)
		if _, err := tx.Exec("INSERT INTO orders VALUES (?, ?, ?, 0, ?, ?, ?, 0)",
			o.id, o.owner, o.status, o.price, o.fill, o.note); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if err := expect(db, "PRAGMA wal_checkpoint(TRUNCATE)", 0, 0, 0); err != nil {
		return err
	}
	return db.Close()
}

func peak() (int64, error) {
	var u syscall.Rusage
	err := syscall.Getrusage(syscall.RUSAGE_SELF, &u)
	return int64(u.Maxrss), err
}

// settings asks a connection of db for the version and settings it runs with.
func settings(db *sql.DB, s *perf.Sample) error {
	if err := db.QueryRow("SELECT sqlite_version()").Scan(&s.SQLite); err != nil {
		return err
	}
	for _, p := range []string{"journal_mode", "synchronous", "cache_size", "busy_timeout", "foreign_keys", "page_size",
		"wal_autocheckpoint", "mmap_size", "temp_store"} {
		var v string
		if err := db.QueryRow("PRAGMA " + p).Scan(&v); err != nil {
			return fmt.Errorf("%s: %w", p, err)
		}
		s.Settings[p] = v
	}
	return nil
}

func run(name, path string) (perf.Sample, error) {
	w, ok := workloads[name]
	if !ok {
		return perf.Sample{}, fmt.Errorf("no workload %q", name)
	}
	s := perf.Sample{Workload: name, PID: os.Getpid(), Rows: w.requests * w.rows, Settings: map[string]string{},
		LatencyNS: make([]int64, w.requests)}
	s.Engine, s.Revision = identify()
	var db *sql.DB
	var err error
	if w.market != nil {
		db, err = sql.Open(sqlitedriver.Name, path+"?_busy_timeout=5000") // as store.Open does
	} else {
		db, err = open(path, "&_journal_mode=WAL")
	}
	if err != nil {
		return s, err
	}
	defer db.Close()
	if err := settings(db, &s); err != nil {
		return s, err
	}

	// Request handlers pass contexts that can be cancelled.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var request func(int) (float64, error)
	if w.market != nil {
		market, err := store.Open(path)
		if err != nil {
			return s, err
		}
		defer market.Close()
		request = w.market(market)
	} else if request, err = w.prepare(ctx, db); err != nil {
		return s, err
	}
	results := make([]float64, w.warmup+w.requests)
	for i := range w.warmup {
		if results[i], err = request(i); err != nil {
			return s, fmt.Errorf("warmup %d: %w", i, err)
		}
	}
	begin := time.Now()
	for n := range w.requests {
		if n == w.requests/2 {
			if s.PeakHalf, err = peak(); err != nil {
				return s, err
			}
		}
		i := w.warmup + n
		t := time.Now()
		results[i], err = request(i)
		s.LatencyNS[n] = int64(time.Since(t))
		if err != nil {
			return s, fmt.Errorf("request %d: %w", n, err)
		}
	}
	s.ElapsedNS = int64(time.Since(begin))
	if s.PeakEnd, err = peak(); err != nil {
		return s, err
	}
	for i, got := range results {
		if want := w.want(i); got != want {
			return s, fmt.Errorf("request %d returned %v, want %v", i, got, want)
		}
	}
	return s, nil
}

func verify(name, path string) error {
	w, ok := workloads[name]
	if !ok {
		return fmt.Errorf("no workload %q", name)
	}
	db, err := open(path, "&mode=rw")
	if err != nil {
		return err
	}
	defer db.Close()
	return errors.Join(expect(db, "PRAGMA integrity_check", "ok"), w.stored(db, w.warmup+w.requests))
}

// releaseMode is set by the build tag "release".
var releaseMode func(mode, name, dir, flip string) error

func main() {
	mode := flag.String("mode", "", "see the package comment")
	name := flag.String("workload", "", "one of perf.Suites")
	path := flag.String("db", "", "database file")
	dir := flag.String("dir", "", "directory of databases, for the suite release")
	flip := flag.String("flip", "", "flip of the same engine, for the suite release")
	flag.Parse()
	var err error
	switch *mode {
	case "generate":
		if workloads[*name].market != nil {
			err = loops.generate(*path)
		} else {
			err = generate(*path)
		}
	case "run":
		var s perf.Sample
		if s, err = run(*name, *path); err == nil {
			err = json.NewEncoder(os.Stdout).Encode(s)
		}
	case "verify":
		err = verify(*name, *path)
	default:
		err = fmt.Errorf("unknown mode %q", *mode)
		if releaseMode != nil {
			err = releaseMode(*mode, *name, *dir, *flip)
		}
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "client:", err)
		os.Exit(1)
	}
}
