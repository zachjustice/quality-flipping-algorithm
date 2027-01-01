package bloodscore

import (
	"bytes"
	"context"
	"math"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/zachjustice/quality-flipping-algorithm/internal/config"
	"github.com/zachjustice/quality-flipping-algorithm/internal/evaluate"
	"github.com/zachjustice/quality-flipping-algorithm/internal/series"
	"github.com/zachjustice/quality-flipping-algorithm/internal/snapshot"
)

// deploy/build-scorer.sh runs this with the release executable before it
// can enter a release. Keep ordinary Go tests independent of the toolchain.
func compiledWorker(t *testing.T) *Worker {
	t.Helper()
	path := os.Getenv("FLIP_BLOOD_SCORER")
	if path == "" {
		t.Skip("set FLIP_BLOOD_SCORER to test the compiled worker")
	}
	w, err := New(path)
	if err != nil {
		t.Fatal(err)
	}
	return w
}

func TestBloodRepeatedItemResults(t *testing.T) {
	w := compiledWorker(t)
	cfg := config.Default()
	in := testMarket()
	in.Measurements = []evaluate.PrefilterMeasurement{in.Measurements[0], in.Measurements[5]}
	in.Listed = in.Measurements
	snaps, err := w.Score(t.Context(), in, &cfg, []int{30})
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range []int{1, 19} {
		if q := snaps[0].Evaluations()[i].Best; q == nil || q.Qty != want {
			t.Fatalf("measurement %d: quote %+v, want quantity %d", i, q, want)
		}
	}
	ms := int64(in.Now * 1000)
	g := snapshot.Generation{Number: 1, StartedAtMs: ms, CompletedAtMs: ms + 1, Snapshots: snaps, Listed: in.Listed}
	if err := snapshot.PublishGeneration(t.TempDir(), g); err != nil {
		t.Fatal(err)
	}

	// Both rows are item 1001 at 30m. The first quantity fits both limits.
	for name, rows := range map[string]string{
		"duplicate": `"$first" "$first"`,
		"swap":      `"$second" "$first"`,
	} {
		t.Run(name, func(t *testing.T) {
			path := script(t, `"$0.worker" "$@" | {
  read -r header && read -r first && read -r second || exit 1
  printf '%s\n' "$header" `+rows+`
}`)
			if err := os.Symlink(w.path, path+".worker"); err != nil {
				t.Fatal(err)
			}
			broken, err := New(path)
			if err != nil {
				t.Fatal(err)
			}
			got, err := broken.Score(t.Context(), in, &cfg, []int{30})
			if got != nil || err == nil || !strings.Contains(err.Error(), "unexpected measurement") {
				t.Fatalf("expected measurement mismatch before publication, got %v, %v", got, err)
			}
		})
	}
}

func TestBloodGenerationMatchesGo(t *testing.T) {
	w := compiledWorker(t)
	cfg := config.Default()
	// Half-bucket rounding, long sell fallback and a deadline longer
	// than the entire 5m series, alongside the production tiers.
	cfg.TradeHorizonMinutes = []int{15, 30, 60, 240, 480, 3000}
	in := testMarket()
	// Sparse trades can span over 65,536 five-minute buckets. Only the
	// first and last instants of the 24h window traded recently. The
	// hourly mean-reversion fit needs the older prices too.
	ages := []int64{228 * 24, 35, 34, 33, 32, 31, 30, 29, 28, 27, 26, 25, 24, 0}
	var rows []series.Row
	for i, h := range ages {
		bid := float64(100 + min(i, len(ages)-1-i))
		ask, volume := bid+50, 100.
		rows = append(rows, series.Row{Timestamp: int64(in.Now) - h*3600, AvgLowPrice: &bid, AvgHighPrice: &ask, LowPriceVolume: &volume, HighPriceVolume: &volume})
	}
	// One observation per hour gives the same raw rollup directly.
	in.Series[1006] = snapshot.Series{S5m: series.FromAPI(rows, 300), S1h: series.FromAPI(rows, 3600)}
	in.Measurements = append(in.Measurements, evaluate.PrefilterMeasurement{ID: 1006, Limit: 5})
	in.Listed = in.Measurements

	var want []*snapshot.Snapshot
	for _, tier := range cfg.TradeHorizonMinutes {
		s, err := snapshot.Score(in, &cfg, tier, evaluate.EvaluateGlobal)
		if err != nil {
			t.Fatal(err)
		}
		want = append(want, s)
	}
	got, err := w.Score(context.Background(), in, &cfg, cfg.TradeHorizonMinutes)
	if err != nil {
		t.Fatal(err)
	}
	compareGenerations(t, in, got, want)
	sparse := got[0].Evaluations()[len(in.Measurements)-1]
	if sparse.CoverageBid != 2.0/288 || sparse.HalfLifeH == nil {
		t.Fatalf("sparse history: coverage %v, hourly half-life %v", sparse.CoverageBid, sparse.HalfLifeH)
	}
	if in.Series[1006].S5m.Start != rows[0].Timestamp {
		t.Fatal("worker clipped the source history")
	}
}

// In exact arithmetic the 80 gp bids have 10% of the weight. At this
// clock the two amd64 paths round to opposite sides of that quantile.
// The higher bid cannot clear tax, so an incorrect worker mode loses a Quote.
func TestBloodMatchesHostAtQuantileTie(t *testing.T) {
	w := compiledWorker(t)
	cfg := config.Default()
	const last = 1_800_000_000
	var bid, ask, low, high [48]float64
	for i := range bid {
		bid[i], ask[i], low[i], high[i] = 100, 101, 90, 30
		if i%24 < 12 {
			bid[i], low[i] = 80, 20
		}
	}
	five := series.New(last-47*300, 300, bid[:], ask[:], low[:], high[:])
	in := snapshot.Inputs{
		Now:          last + 12,
		Measurements: []evaluate.PrefilterMeasurement{{ID: 101, Limit: 100}},
		Series:       map[int64]snapshot.Series{101: {S5m: five, S1h: five.To1h()}},
	}
	want, err := snapshot.Score(in, &cfg, 30, evaluate.EvaluateGlobal)
	if err != nil {
		t.Fatal(err)
	}
	got, err := w.Score(t.Context(), in, &cfg, []int{30})
	if err != nil {
		t.Fatal(err)
	}
	compareGenerations(t, in, got, []*snapshot.Snapshot{want})
}

func TestBloodLargeSparseMarket(t *testing.T) {
	// At 2,048 bytes per row this batch would overflow stdout just by
	// writing the header. Sparse markets have much smaller actual rows.
	w := compiledWorker(t)
	cfg := config.Default()
	cfg.TradeHorizonMinutes = make([]int, 32)
	for i := range cfg.TradeHorizonMinutes {
		cfg.TradeHorizonMinutes[i] = 30 * (i + 1)
	}
	in := snapshot.Inputs{Now: 1_800_000_000, Series: make(map[int64]snapshot.Series)}
	for id := int64(1); id <= 2048; id++ {
		in.Measurements = append(in.Measurements, evaluate.PrefilterMeasurement{ID: id, Limit: 1})
		in.Series[id] = snapshot.Series{}
	}
	got, err := w.Score(t.Context(), in, &cfg, cfg.TradeHorizonMinutes)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(cfg.TradeHorizonMinutes) {
		t.Fatalf("received %d tiers, want %d", len(got), len(cfg.TradeHorizonMinutes))
	}
	for _, s := range got {
		if s.Len() != 2048 {
			t.Fatalf("%dm: received %d evaluations, want 2048", s.Tier(), s.Len())
		}
	}
}

// Compare the file flip web installs, including nil fields, the original
// order of rejected items, every check detail and both full fill ladders.
func compareGenerations(t *testing.T, in snapshot.Inputs, got, want []*snapshot.Snapshot) {
	t.Helper()
	publish := func(snaps []*snapshot.Snapshot) []byte {
		dir := t.TempDir()
		ms := int64(in.Now * 1000)
		g := snapshot.Generation{Number: 1, StartedAtMs: ms, CompletedAtMs: ms + 1, Snapshots: snaps, Listed: in.Listed}
		if err := snapshot.PublishGeneration(dir, g); err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(snapshot.GenerationPath(dir))
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	if bytes.Equal(publish(got), publish(want)) {
		return
	}
	for i, s := range want {
		if i >= len(got) {
			t.Fatalf("missing %dm tier", s.Tier())
		}
		rows := got[i].Evaluations()
		for j, ref := range s.Evaluations() {
			if j >= len(rows) {
				t.Fatalf("missing %dm item %d at row %d", s.Tier(), ref.Item.ID, j)
			}
			actual := rows[j]
			if !reflect.DeepEqual(actual, ref) {
				t.Fatalf("%dm item %d\nBlood %+v %+v\nGo    %+v %+v", s.Tier(), ref.Item.ID, actual, actual.Best, ref, ref.Best)
			}
		}
	}
	t.Fatal("generation files differ outside the evaluations")
}

func testMarket() snapshot.Inputs {
	const now = 1_800_000_000
	history := func(n int, step int64, spread float64) series.MarketSeries {
		bid, ask := make([]float64, n), make([]float64, n)
		low, high := make([]float64, n), make([]float64, n)
		for i := range n {
			bid[i] = float64(1000 + (i%17-8)*(i%3))
			ask[i] = bid[i] + spread
			low[i], high[i] = float64(20+i%31), float64(120-i%19)
			if i%23 == 4 {
				ask[i], high[i] = math.NaN(), 0
			}
		}
		return series.New(now-int64(n-1)*step, step, bid, ask, low, high)
	}
	in := snapshot.Inputs{
		Now: now + 0.25, Series: make(map[int64]snapshot.Series), Latest: make(map[int64]evaluate.Latest),
	}
	add := func(id, limit int64, five series.MarketSeries) {
		in.Measurements = append(in.Measurements, evaluate.PrefilterMeasurement{ID: id, Limit: limit})
		in.Series[id] = snapshot.Series{S5m: five, S1h: history(64, 3600, 75)}
	}
	add(1001, 1, history(365, 300, 80))  // full lookback, with gaps
	add(882, 2, history(20, 300, 8))     // exempt, sparse, buy limit binds
	add(1003, 10, history(40, 300, -40)) // both sides present, no positive net
	add(1004, 50, history(1, 300, 200))  // positive plan, no usable starts
	add(1005, 50, series.MarketSeries{}) // no observations on either side
	// The mapping can repeat an ID with a different limit. Both rows must
	// retain the quote priced at their own limit.
	in.Measurements = append(in.Measurements, evaluate.PrefilterMeasurement{ID: 1001, Limit: 500})
	ts, price := int64(now-300), int64(1075)
	in.Latest[1001] = evaluate.Latest{High: &price, HighTS: &ts, LowTS: &ts}
	in.Listed = in.Measurements
	return in
}
