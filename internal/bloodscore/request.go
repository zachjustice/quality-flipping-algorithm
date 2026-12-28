package bloodscore

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"

	"github.com/zachjustice/quality-flipping-algorithm/internal/evaluate"
	"github.com/zachjustice/quality-flipping-algorithm/internal/series"
	"github.com/zachjustice/quality-flipping-algorithm/internal/snapshot"
	"github.com/zachjustice/quality-flipping-algorithm/internal/taxes"
)

// ErrRequestTooLarge identifies market data outside the worker's input
// budget. It never describes malformed data or a failed worker response.
var ErrRequestTooLarge = errors.New("market request too large")

// The private worker protocol uses little-endian binary64 words, including
// integer fields. Market prices retain NaNs for missing trades.
const (
	maxRequestBytes  = 128 << 20
	maxSeriesBuckets = 65_536
	maxExact         = 1 << 53

	// Bound allocations before decoding. Even a rejected Evaluation and
	// its five checks occupy over 256 bytes in a 64 MiB generation file.
	// Worker rows vary with the quote and ladders, so cap stdout as it arrives.
	maxRows = (64 << 20) / 256
)

func validateRequest(in snapshot.Inputs, tiers []tier) error {
	if len(tiers) == 0 || math.IsNaN(in.Now) || math.Abs(in.Now) > maxExact {
		return fmt.Errorf("invalid market clock or empty tier list")
	}
	if len(tiers) > maxRows || len(in.Measurements) > maxRows/len(tiers) {
		return fmt.Errorf("%w: more than %d item-tier rows", ErrRequestTooLarge, maxRows)
	}
	for _, t := range tiers {
		if t.minutes <= 0 || int64(t.minutes) > maxExact {
			return fmt.Errorf("invalid tier %d", t.minutes)
		}
	}
	for _, m := range in.Measurements {
		s, ok := in.Series[m.ID]
		if !ok || (s.S5m.Len() > 0 && s.S5m.BucketS != 300) || (s.S1h.Len() > 0 && s.S1h.BucketS != 3600) {
			return fmt.Errorf("missing or invalid history for item %d", m.ID)
		}
		if m.ID <= 0 || m.ID > maxExact || m.Limit <= 0 || m.Limit > maxExact {
			return fmt.Errorf("invalid item id or limit for item %d", m.ID)
		}
		// The 5m series is bounded by the estimation window when encoded.
		if s.S1h.Len() > maxSeriesBuckets {
			return fmt.Errorf("%w: hourly history for item %d exceeds %d buckets", ErrRequestTooLarge, m.ID, maxSeriesBuckets)
		}
	}
	return nil
}

func encode(w io.Writer, in snapshot.Inputs, tiers []tier) error {
	b := bufio.NewWriterSize(w, 64<<10)
	var word [8]byte
	// bufio.Writer retains the first error for Flush.
	put := func(v float64) {
		binary.LittleEndian.PutUint64(word[:], math.Float64bits(v))
		_, _ = b.Write(word[:])
	}
	put(1)
	put(in.Now)
	put(float64(len(tiers)))
	for _, t := range tiers {
		put(float64(t.minutes))
		put(t.buy)
		put(t.sell)
	}
	put(float64(len(in.Measurements)))
	words := 4 + 3*len(tiers)
	for _, m := range in.Measurements {
		// Two sparse trades can span months of empty 5m buckets. Clip and
		// budget one item at a time so only its window is held during encoding.
		pair := in.Series[m.ID]
		pair.S5m = evaluate.FiveMinuteLookback(pair.S5m, in.Now)
		words += 7 + 4*(pair.S5m.Len()+pair.S1h.Len())
		if words > maxRequestBytes/8 {
			return fmt.Errorf("%w: input exceeds %d bytes", ErrRequestTooLarge, maxRequestBytes)
		}
		put(float64(m.ID))
		put(float64(m.Limit))
		if _, exempt := taxes.DefaultExemptIDs[int(m.ID)]; exempt {
			put(1)
		} else {
			put(0)
		}
		for _, s := range []series.MarketSeries{pair.S5m, pair.S1h} {
			put(float64(s.Start))
			put(float64(s.Len()))
			for _, col := range [][]float64{s.Bid(), s.Ask(), s.BidVol(), s.AskVol()} {
				for _, x := range col {
					put(x)
				}
			}
		}
	}
	return b.Flush()
}
