package bloodscore

import (
	"math"
	"strconv"
	"strings"
	"testing"

	"github.com/zachjustice/quality-flipping-algorithm/internal/evaluate"
)

func bits(x float64) string {
	return strconv.FormatUint(math.Float64bits(x), 10)
}

func decode(items []evaluate.PrefilterMeasurement, tiers []tier, chunks ...string) ([][]evaluate.MarketFacts, error) {
	d := newResponse(items, tiers)
	for _, chunk := range chunks {
		if _, err := d.Write([]byte(chunk)); err != nil {
			return nil, err
		}
	}
	return d.finish()
}

func TestResponseEnforcesBudgetAcrossWrites(t *testing.T) {
	// An empty market allows exactly the header. Reject excess bytes
	// immediately, even if the worker never closes stdout.
	d := newResponse(nil, []tier{{minutes: 30}})
	if n, err := d.Write([]byte("QFA2\n")); n != 5 || err != nil {
		t.Fatalf("header at limit: wrote %d bytes, %v", n, err)
	}
	if n, err := d.Write([]byte("x")); n != 0 || err == nil {
		t.Fatalf("write past limit: wrote %d bytes, %v", n, err)
	}
}

func TestDecodeSplitFrames(t *testing.T) {
	items := []evaluate.PrefilterMeasurement{{ID: 8}, {ID: 17}}
	tiers := []tier{{minutes: 30}, {minutes: 60}}
	const data = "QFA2\n0 8 30 0 0 0 0 0 - - 0\n0 8 60 1 0 0 0 0 - - 0\n" +
		"1 17 30 1 1 0 0 0 - - 0\n1 17 60 0 0 0 0 0 - - 0\n"
	for split := range len(data) + 1 {
		got, err := decode(items, tiers, data[:split], data[split:])
		if err != nil {
			t.Fatalf("split at %d: %v", split, err)
		}
		if got[0][0].HasData || got[1][0].OUSource != "1h" || !got[1][0].HasData ||
			got[0][1].OUSource != "5m" || got[1][1].HasData {
			t.Fatalf("split at %d: misplaced item or tier: %v", split, got)
		}
	}
}

func TestDecodeSplitRowLimit(t *testing.T) {
	// Pad the first index with leading zeroes. A second short row keeps
	// the whole batch below its byte limit even with one excess digit.
	items := []evaluate.PrefilterMeasurement{{ID: 8}, {ID: 9}}
	tiers := []tier{{minutes: 30}}
	const first = "0 8 30 0 0 0 0 0 - - 0\n"
	const second = "1 9 30 0 0 0 0 0 - - 0\n"
	prefix := "QFA2\n" + strings.Repeat("0", 2048-len(first))
	if _, err := decode(items, tiers, prefix, first+second); err != nil {
		t.Fatalf("row at limit: %v", err)
	}
	if got, err := decode(items, tiers, prefix, "0"+first+second); err == nil || got != nil {
		t.Fatalf("accepted oversized row: %v, %v", got, err)
	}
}

func TestDecodeRequiresCompleteOrderedBatch(t *testing.T) {
	items := []evaluate.PrefilterMeasurement{{ID: 8}, {ID: 17}}
	tiers := []tier{{minutes: 30}, {minutes: 60}}
	const empty = " 0 0 0 0 0 - - 0\n"
	first := "QFA2\n0 8 30" + empty + "0 8 60" + empty
	second := "1 17 30" + empty + "1 17 60" + empty
	for name, data := range map[string]string{
		"partial header":   "QFA2",
		"wrong version":    "QFA1" + (first + second)[4:],
		"wrong item":       strings.Replace(first, "8 60", "17 60", 1) + second,
		"wrong tier":       strings.Replace(first, "8 30", "8 60", 1) + second,
		"missing item":     first,
		"incomplete frame": strings.TrimSuffix(first+second, "\n"),
		"extra output":     first + second + second,
		"trailing byte":    first + second + "1",
		"invalid flag":     strings.Replace(first, empty, " 2"+empty[2:], 1) + second,
		"nonfinite drift":  strings.Replace(first, "- -", "- "+bits(math.Inf(1)), 1) + second,
	} {
		t.Run(name, func(t *testing.T) {
			if got, err := decode(items, tiers, data); err == nil || got != nil {
				t.Fatalf("accepted incomplete or malformed batch: %v, %v", got, err)
			}
		})
	}
}

func TestDecodeRefusesCorruptQuote(t *testing.T) {
	// A 130 gp sale is taxed 2 gp. A 100 gp bid nets 28 gp, with a
	// single priced size and no starts that touched on either side.
	items := []evaluate.PrefilterMeasurement{{ID: 42, Limit: 1}}
	tiers := []tier{{minutes: 30, buy: 0.25, sell: 0.25}}
	const header = "QFA2\n0 42 30 1 0 0 0 0 - - 1 100 130 "
	const fields = " 1 0 "
	const end = " 0 0 0 0 0 0 0 0 0 0 0 0 0\n"
	valid := header + "1" + fields + bits(0.1) + " " + bits(28) + end
	if _, err := decode(items, tiers, valid); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string]string{
		"tax":               strings.Replace(valid, bits(28), bits(30), 1),
		"buy limit":         strings.Replace(valid, header+"1", header+"2", 1),
		"unknown plan":      strings.Replace(valid, bits(0.1), bits(0.13), 1),
		"probability":       strings.Replace(valid, end, " "+bits(1.5)+end[2:], 1),
		"bad ladder length": strings.TrimSuffix(valid, "0\n") + "2 0 0\n",
		"descending ladder": strings.TrimSuffix(valid, "0\n") + "33 " + bits(1) + strings.Repeat(" 0", 32) + "\n",
	} {
		t.Run(name, func(t *testing.T) {
			if got, err := decode(items, tiers, data); err == nil || got != nil {
				t.Fatalf("accepted corrupt quote: %v, %v", got, err)
			}
		})
	}
}
