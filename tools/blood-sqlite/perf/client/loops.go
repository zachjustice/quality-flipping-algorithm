package main

import (
	"database/sql"
	"errors"
	"fmt"
	"math"

	"github.com/zachjustice/quality-flipping-algorithm/internal/store"
)

// market is the size of a generated market.db. Every item has a row in every
// bucket. The suites "loops" and "release" time internal/store itself on one.
type market struct{ hours, items int }

func (m market) buckets() int { return m.hours * 12 }

var loops = market{hours: 12, items: 1000}

const (
	marketStart = int64(3600)

	windowItems = 4500                   // about what a five-minute window holds
	windowSlots = 48                     // windows written in turn, so the file stops growing
	windowStart = marketStart + 200*3600 // after either market
	versions    = 4                      // of each window, so a rewrite always changes its rows

	streamBuckets = 10
	quantile      = 0.3
)

type tick struct{ high, low, highVolume, lowVolume int64 } // a price of 0 is missing

func tickAt(bucket, item, version int) tick {
	n := int64(bucket)*7919 + int64(item)*104729 + int64(version)*15485863
	t := tick{highVolume: n % 5000, lowVolume: n % 3001}
	if n%11 != 0 {
		t.high = n%2_000_000 + 100
	}
	if n%13 != 0 {
		t.low = n%1_900_000 + 50
	}
	return t
}

func (t tick) row() store.Row {
	r := store.Row{HighPriceVolume: t.highVolume, LowPriceVolume: t.lowVolume}
	if t.high != 0 {
		r.AvgHighPrice = &t.high
	}
	if t.low != 0 {
		r.AvgLowPrice = &t.low
	}
	return r
}

func windowOf(bucket, items, version int) map[int64]store.Row {
	w := make(map[int64]store.Row, items)
	for item := 1; item <= items; item++ {
		w[int64(item)] = tickAt(bucket, item, version).row()
	}
	return w
}

func (m market) generate(path string) error {
	s, err := store.Open(path)
	if err != nil {
		return err
	}
	defer s.Close()
	for b := range m.buckets() {
		if _, err := s.InsertWindow(marketStart+int64(b)*300, windowOf(b, m.items, 0)); err != nil {
			return err
		}
	}
	return s.Close() // the last connection moves the WAL into the file
}

// window stores one five-minute window.
func window(s *store.Store) func(int) (float64, error) {
	var data [versions]map[int64]store.Row
	for v := range data {
		data[v] = windowOf(0, windowItems, v)
	}
	return func(i int) (float64, error) {
		n, err := s.InsertWindow(windowStart+int64(i%windowSlots)*300, data[i/windowSlots%versions])
		return float64(n), err
	}
}

func windowStored(db *sql.DB, requests int) error {
	rows, err := db.Query(`SELECT ts, item_id, avg_high_price, avg_low_price, high_price_volume, low_price_volume
		FROM five_minute WHERE ts >= ? ORDER BY ts, item_id`, windowStart)
	if err != nil {
		return err
	}
	defer rows.Close()
	n := 0
	for ; rows.Next(); n++ {
		var ts, item int64
		var high, low sql.NullInt64
		var got tick
		if err := rows.Scan(&ts, &item, &high, &low, &got.highVolume, &got.lowVolume); err != nil {
			return err
		}
		got.high, got.low = high.Int64, low.Int64
		slot := n / windowItems
		last := slot + (requests-1-slot)/windowSlots*windowSlots
		want := tickAt(0, n%windowItems+1, last/windowSlots%versions)
		if ts != windowStart+int64(slot)*300 || item != int64(n%windowItems+1) || got != want ||
			high.Valid != (want.high != 0) || low.Valid != (want.low != 0) {
			return fmt.Errorf("stored row %d is %d %d %v, want %v", n, ts, item, got, want)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if want := min(requests, windowSlots) * windowItems; n != want {
		return fmt.Errorf("stored %d rows, want %d", n, want)
	}
	return nil
}

// probe is the row with which request i of rollup changes its hour.
func probe(i int) tick { return tick{high: 1000, low: 900, highVolume: int64(i + 1), lowVolume: 1} }

// rollup changes one row of an hour, which makes the next market-wide read
// aggregate the hour again, replace its rows in hourly and read them back.
func (m market) rollup(s *store.Store) func(int) (float64, error) {
	return func(i int) (float64, error) {
		hour := marketStart + int64(i%m.hours)*3600
		if _, err := s.InsertWindow(hour, map[int64]store.Row{int64(m.items) + 1: probe(i).row()}); err != nil {
			return 0, err
		}
		metrics, err := s.HourlyMetrics(hour, hour+3599, nil, quantile)
		if err != nil {
			return 0, err
		}
		sum := 0.0
		for item, hours := range metrics {
			if len(hours) != 1 || hours[0].TS != hour {
				return 0, fmt.Errorf("item %d has %d hours", item, len(hours))
			}
			h := hours[0]
			sum += summary(item, h.AskVolume, h.BidVolume, h.AskVWAP, h.BidVWAP)
		}
		return sum, nil
	}
}

// summary is a whole number, so that the order of adding does not matter.
func summary(item, askVolume, bidVolume int64, ask, bid *float64) float64 {
	sum := float64(item + 3*askVolume + 5*bidVolume)
	if ask != nil {
		sum += 7 * math.Floor(*ask)
	}
	if bid != nil {
		sum += 11 * math.Floor(*bid)
	}
	return sum
}

func summaryOf(item int, ticks ...tick) float64 {
	var asks, bids, askValue, bidValue int64
	var anyAsk, anyBid bool
	for _, t := range ticks {
		asks, bids = asks+t.highVolume, bids+t.lowVolume
		askValue, bidValue = askValue+t.high*t.highVolume, bidValue+t.low*t.lowVolume
		anyAsk, anyBid = anyAsk || t.high != 0, anyBid || t.low != 0
	}
	mean := func(any bool, value, volume int64) *float64 {
		if !any || volume == 0 {
			return nil
		}
		v := float64(value) / float64(volume)
		return &v
	}
	return summary(int64(item), asks, bids, mean(anyAsk, askValue, asks), mean(anyBid, bidValue, bids))
}

// hourOf is what one hour of one item adds up to.
func hourOf(hour, item int) float64 {
	var ticks [12]tick
	for b := range ticks {
		ticks[b] = tickAt(hour*12+b, item, 0)
	}
	return summaryOf(item, ticks[:]...)
}

func (m market) rollupWant() func(int) float64 {
	sums := make([]float64, m.hours) // filled on first use
	return func(i int) float64 {
		h := i % m.hours
		if sums[h] == 0 {
			for item := 1; item <= m.items; item++ {
				sums[h] += hourOf(h, item)
			}
		}
		return sums[h] + summaryOf(m.items+1, probe(i))
	}
}

func (m market) rollupStored(db *sql.DB, requests int) error {
	var asks, probes int64
	for b := range m.buckets() {
		for item := 1; item <= m.items; item++ {
			asks += tickAt(b, item, 0).highVolume
		}
	}
	for i := requests - m.hours; i < requests; i++ {
		probes += probe(i).highVolume
	}
	return errors.Join(
		expect(db, "SELECT count(*), sum(ask_volume) FROM hourly", m.hours*(m.items+1), asks+probes),
		expect(db, fmt.Sprintf("SELECT sum(ask_volume) FROM hourly WHERE item_id = %d", m.items+1), probes),
		expect(db, "SELECT count(*), min(bid_quantile), max(bid_quantile) FROM hourly_rolled", m.hours, quantile, quantile))
}

// stream reads buckets in key order.
func (m market) stream(s *store.Store) func(int) (float64, error) {
	return func(i int) (sum float64, err error) {
		first := marketStart + int64(pick(i, m.buckets()-streamBuckets))*300
		err = s.ScanBucketVolumes(first, first+(streamBuckets-1)*300, func(v store.BucketVolume) error {
			sum += float64(v.TS + 2*v.ItemID + 3*v.Volume)
			return nil
		})
		return sum, err
	}
}

func (m market) streamWant(i int) (sum float64) {
	first := pick(i, m.buckets()-streamBuckets)
	for b := first; b < first+streamBuckets; b++ {
		for item := 1; item <= m.items; item++ {
			t := tickAt(b, item, 0)
			sum += float64(marketStart + int64(b)*300 + 2*int64(item) + 3*(t.highVolume+t.lowVolume))
		}
	}
	return sum
}

func (m market) unchanged(db *sql.DB, _ int) error {
	return errors.Join(
		expect(db, "SELECT count(*) FROM five_minute", m.buckets()*m.items),
		expect(db, "SELECT count(*) FROM hourly", 0))
}
