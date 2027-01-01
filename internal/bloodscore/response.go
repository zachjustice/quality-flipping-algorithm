package bloodscore

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/zachjustice/quality-flipping-algorithm/internal/estimators"
	"github.com/zachjustice/quality-flipping-algorithm/internal/evaluate"
	"github.com/zachjustice/quality-flipping-algorithm/internal/taxes"
)

var errMeasurementOrder = errors.New("unexpected measurement")

const (
	// Dense fill ladders can take more space in decimal than in a generation.
	maxResponseBytes = 128 << 20
	maxRowBytes      = 2048 // 97 decimal words including both ladders, plus LF
)

// os/exec writes chunks of stdout here. Retain only the current line
// alongside the decoded results, which stay private until Wait succeeds.
type response struct {
	items     []evaluate.PrefilterMeasurement
	tiers     []tier
	facts     [][]evaluate.MarketFacts
	next      int // item-major row index, -1 for the header
	line      []byte
	remaining int
	err       error
}

func newResponse(items []evaluate.PrefilterMeasurement, tiers []tier) *response {
	facts := make([][]evaluate.MarketFacts, len(tiers))
	for i := range tiers {
		facts[i] = make([]evaluate.MarketFacts, len(items))
	}
	return &response{
		items: items, tiers: tiers, facts: facts, next: -1,
		line:      make([]byte, 0, maxRowBytes),
		remaining: min(maxResponseBytes, len("QFA2\n")+maxRowBytes*len(items)*len(tiers)),
	}
}

func (d *response) Write(p []byte) (int, error) {
	n := len(p)
	if n > d.remaining {
		return 0, errors.New("oversized flip-score response")
	}
	d.remaining -= n
	// Keep draining after a malformed line so closing stdout early can't
	// mask the parse error with a broken pipe while Go is writing stdin.
	for len(p) > 0 && d.err == nil {
		part, rest, complete := bytes.Cut(p, []byte{'\n'})
		if len(d.line)+len(part) >= maxRowBytes {
			d.err = errors.New("oversized row")
			break
		}
		d.line = append(d.line, part...)
		if complete {
			d.err = d.decodeLine()
			d.line = d.line[:0]
		}
		p = rest
	}
	return n, nil
}

func (d *response) decodeLine() error {
	if d.next == -1 {
		if string(d.line) != "QFA2" {
			return errors.New("missing QFA2 header")
		}
		d.next = 0
		return nil
	}
	j, i := d.next/len(d.tiers), d.next%len(d.tiers)
	if j >= len(d.items) {
		return errors.New("unexpected extra output")
	}
	item, t := d.items[j], d.tiers[i]
	r := row{rest: string(d.line)}
	// IDs can repeat with different limits, even when both quantities fit.
	if got := r.integer(); r.err == nil && got != j {
		return fmt.Errorf("%w %d, want %d", errMeasurementOrder, got, j)
	}
	f, err := r.facts(item, t)
	if err != nil {
		return fmt.Errorf("item %d at %dm: %w", item.ID, t.minutes, err)
	}
	d.facts[i][j] = f
	d.next++
	return nil
}

func (d *response) finish() ([][]evaluate.MarketFacts, error) {
	if d.err != nil {
		return nil, d.err
	}
	if d.next == -1 {
		return nil, errors.New("missing QFA2 header")
	}
	if want := len(d.items) * len(d.tiers); d.next != want {
		return nil, fmt.Errorf("received %d of %d complete rows", d.next, want)
	}
	if len(d.line) != 0 {
		return nil, errors.New("unexpected extra output")
	}
	return d.facts, nil
}

// A row retains its first parse error. Floating point values are decimal
// uint64 bit patterns: decimal rounding of a probability can reorder picks.
type row struct {
	rest string
	err  error
}

func (r *row) require(ok bool, why string) {
	if !ok && r.err == nil {
		r.err = errors.New(why)
	}
}

func (r *row) token() string {
	v, rest, more := strings.Cut(r.rest, " ")
	r.rest = rest
	r.require(v != "" && (!more || rest != ""), "empty field")
	return v
}

func (r *row) integer() int {
	v, err := strconv.ParseUint(r.token(), 10, strconv.IntSize-1)
	r.require(err == nil, "invalid integer")
	return int(v)
}

func (r *row) flag() bool {
	n := r.integer()
	r.require(n <= 1, "invalid flag")
	return n == 1
}

func (r *row) number(token string) float64 {
	bits, err := strconv.ParseUint(token, 10, 64)
	v := math.Float64frombits(bits)
	r.require(err == nil && !math.IsNaN(v) && !math.IsInf(v, 0), "invalid float")
	return v
}

func (r *row) optional() *float64 {
	token := r.token()
	if token == "-" {
		return nil
	}
	v := r.number(token)
	return &v
}

func (r *row) amount() float64 {
	v := r.number(r.token())
	r.require(v >= 0, "negative amount")
	return v
}

func (r *row) fraction() float64 {
	v := r.amount()
	r.require(v <= 1, "fraction exceeds one")
	return v
}

func (r *row) hours() *float64 {
	v := r.amount()
	// Touches always follow the start by at least one bucket.
	if v == 0 {
		return nil
	}
	return &v
}

func (r *row) ladder() estimators.FillLadder {
	n := r.integer()
	if n == 0 {
		return estimators.FillLadder{}
	}
	if n != estimators.FillLadderPoints {
		r.require(false, "invalid fill ladder length")
		return estimators.FillLadder{}
	}
	values := make([]float64, n)
	for i := range values {
		values[i] = r.amount()
		r.require(math.Trunc(values[i]) == values[i] && (i == 0 || values[i-1] <= values[i]), "invalid fill ladder")
	}
	return estimators.FillLadder{Captured: values}
}

func (r *row) facts(item evaluate.PrefilterMeasurement, t tier) (evaluate.MarketFacts, error) {
	r.require(int64(r.integer()) == item.ID && r.integer() == t.minutes, "unexpected item or tier")
	f := evaluate.MarketFacts{HasData: r.flag(), OUSource: "1h"}
	if r.flag() {
		f.OUSource = "5m"
	}
	f.CoverageBid, f.CoverageAsk = r.amount(), r.amount()
	// The inclusive lookback can contain both endpoints.
	const maxCoverage = 1 + evaluate.Bucket5mHours/evaluate.LookbackHours
	r.require(f.CoverageBid <= maxCoverage && f.CoverageAsk <= maxCoverage, "invalid coverage")
	f.MaxBucketVolFrac = r.fraction()
	f.HalfLifeH, f.DriftPerHorizon = r.optional(), r.optional()
	r.require(f.HalfLifeH == nil || *f.HalfLifeH > 0, "nonpositive half-life")
	if r.flag() {
		r.require(f.HasData, "quote without market data")
		f.Best = r.quote(item, t)
	}
	r.require(r.rest == "", "extra fields")
	return f, r.err
}

func (r *row) quote(item evaluate.PrefilterMeasurement, t tier) *evaluate.Quote {
	q := &evaluate.Quote{HorizonH: t.buy, SellWindowH: t.sell}
	q.Buy, q.Sell, q.Qty = r.integer(), r.integer(), r.integer()
	q.SizesConsidered, q.RT.NConditioning = r.integer(), r.integer()
	q.Q, q.NetUnit = r.fraction(), r.amount()
	r.require(slices.Contains(evaluate.QGrid, q.Q), "unknown plan quantile")
	net := q.Sell - taxes.GeTaxDefault(q.Sell, int(item.ID)) - q.Buy
	r.require(q.Buy > 0 && net > 0 && q.NetUnit == float64(net), "inconsistent price or tax")
	r.require(int64(q.Qty) <= item.Limit && (q.Qty == 0) == (q.SizesConsidered == 0), "invalid order size")
	q.PBuy.P, q.PBuy.NEff, q.BuyWaitH = r.fraction(), r.amount(), r.hours()
	q.RT.Est.P, q.RT.Est.NEff, q.RT.HoldH = r.fraction(), r.amount(), r.hours()
	q.FullFlow = r.amount()
	q.FillH, q.FillComplete = r.hours(), r.fraction()
	q.SellH, q.SellComplete = r.hours(), r.fraction()
	q.Fill, q.SellFill = r.ladder(), r.ladder()
	return q
}
