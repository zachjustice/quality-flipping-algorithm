package store

import "testing"

// While a collector has the file open its commits are in the WAL. A read-only
// store must see them, also later ones, and must not be able to write.
func TestOpenExistingReadOnlyFollowsALiveCollector(t *testing.T) {
	live := newTestStore(t)
	collect := func(ts int64) {
		t.Helper()
		if _, err := live.InsertWindow(ts, map[int64]Row{2: {AvgLowPrice: p(90), LowPriceVolume: 3}}); err != nil {
			t.Fatal(err)
		}
	}
	collect(3000)
	ro, err := OpenExistingReadOnly(live.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	for _, ts := range []int64{3300, 3600} {
		collect(ts)
		series, err := ro.LoadItemSeries(2, nil, nil)
		if err != nil || len(series) == 0 || series[len(series)-1].Timestamp != ts {
			t.Fatalf("after collecting %d the read-only store has %+v, %v", ts, series, err)
		}
	}
	if _, err := ro.InsertWindow(3900, map[int64]Row{2: {}}); err == nil {
		t.Error("a read-only store wrote a window")
	}
}
