package main

import (
	"errors"

	"github.com/zachjustice/quality-flipping-algorithm/internal/store"
)

// market collects five hours of windows with gaps and one-sided items, corrects
// one that is rolled up already, and prints what each reader makes of them.
func market(path string) error {
	s, err := store.Open(path)
	if err != nil {
		return err
	}
	defer s.Close()
	const first, end = int64(7200), int64(7200 + 5*3600)
	insert := func(ts, base int64) error {
		window := map[int64]store.Row{}
		for item := int64(1); item <= 40; item++ {
			row := store.Row{HighPriceVolume: (base + item) % 7, LowPriceVolume: (base * item) % 5}
			if (item+ts/300)%3 != 0 {
				row.AvgHighPrice = ptr(base*item + 7)
			}
			if (item+ts/300)%4 != 0 {
				row.AvgLowPrice = ptr(base * item)
			}
			window[item] = row
		}
		_, err := s.InsertWindow(ts, window)
		return err
	}
	for ts := first; ts < end; ts += store.BucketSeconds {
		if ts%1500 == 0 {
			continue
		}
		if err := insert(ts, 90+ts/600%11); err != nil {
			return err
		}
	}
	metrics := func() error {
		whole, err := s.HourlyMetrics(first+600, end-600, nil, 0.3)
		if err != nil {
			return err
		}
		one, err := s.HourlyMetrics(first+600, end-600, []int64{7, 12}, 0.3)
		if err != nil {
			return err
		}
		return print("hourly", []any{whole, one})
	}
	// The correction must undo the roll-up that the first call stored.
	if err := errors.Join(metrics(), insert(first+3900, 500), metrics()); err != nil {
		return err
	}
	cache, err := s.LoadHourlyCache(first, end, 0.3)
	if err != nil {
		return err
	}
	var volumes []store.BucketVolume
	all := map[string]any{}
	err = errors.Join(
		read(all, "cache", func() (any, error) { return cache.Slice(first, end, nil, 0.3) }),
		read(all, "coverage", func() (any, error) { return s.DerivedCoverageSummary(1) }),
		read(all, "missing", func() (any, error) { return s.DerivedMissingWindows(first, end, 1) }),
		read(all, "covered", func() (any, error) { return s.CoveredWindows(first, end, 40) }),
		read(all, "latest", func() (any, error) { return s.LatestCollectedTimestampAtOrBefore(end - 450) }),
		read(all, "digest", func() (any, error) { return s.DigestFiveMinute(end) }),
		read(all, "sides", s.ItemSideAvailability),
		read(all, "item", func() (any, error) { return s.LoadItemSeries(3, ptr(first+300), nil) }),
		read(all, "items", func() (any, error) { return s.LoadAllSeries([]int64{5, 2}, nil, ptr(end-900)) }),
		read(all, "volumes", func() (any, error) {
			err := s.ScanBucketVolumes(first, end, func(v store.BucketVolume) error {
				volumes = append(volumes, v)
				return nil
			})
			return volumes, err
		}),
	)
	if err != nil {
		return err
	}
	return print("market", all)
}
