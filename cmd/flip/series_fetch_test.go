package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/zachjustice/quality-flipping-algorithm/internal/wiki"
)

// A complete response can still fail to decode. Only the last complete
// pair for each ID counts, and the size limit applies to the entire batch.
func TestFetchStageReplacesDuplicateHistories(t *testing.T) {
	const valid = `{"data":[{"timestamp":300,"avgLowPrice":101}]}`
	const malformed = `{"data":[{"timestamp":"bad"}]}`
	for _, tc := range []struct {
		name, first, last string
	}{
		{"replacement", malformed, valid},
		{"malformed", valid, malformed},
		{"oversized", malformed, strings.Repeat(" ", 129<<10)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mapping, oneHour := tickMapping()
			mapping[1] = mapping[0]
			bulk := fakeMarketWiki(t, mapping[:2], oneHour)
			cfg := tickConfig()
			cfg.Concurrency = 1
			dir := t.TempDir()
			cfg.CacheDir = filepath.Join(dir, "cache")
			cfg.DBPath = filepath.Join(dir, "market.db")
			var seen atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/timeseries" || r.URL.Query().Get("timestep") != "5m" {
					bulk.Config.Handler.ServeHTTP(w, r)
					return
				}
				if seen.Add(1) == 1 {
					// Simulate a cache write failure so the duplicate fetch reaches us.
					if err := os.Rename(cfg.CacheDir, filepath.Join(dir, "old")); err != nil {
						t.Error(err)
					}
					fmt.Fprint(w, tc.first)
					return
				}
				fmt.Fprint(w, tc.last)
			}))
			defer srv.Close()
			t.Setenv("FLIP_API_BASE", srv.URL)
			in, err := fetchStage(t.Context(), cfg, nil)
			switch tc.last {
			case malformed:
				var bad *json.UnmarshalTypeError
				if !errors.As(err, &bad) {
					t.Fatalf("lost final decode error: %v", err)
				}
			case valid:
				if err != nil {
					t.Fatal(err)
				}
				if got := in.Series[freeItemID].S5m.Bid(); len(got) != 1 || got[0] != 101 {
					t.Fatalf("replacement bid = %v, want [101]", got)
				}
			default:
				if !errors.Is(err, wiki.ErrResponseTooLarge) {
					t.Fatalf("lost batch size rejection: %v", err)
				}
			}
		})
	}
}
