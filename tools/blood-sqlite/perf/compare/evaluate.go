package main

import (
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"

	"github.com/zachjustice/quality-flipping-algorithm/tools/blood-sqlite/perf"
)

// The budget of SPEC.md. Never loosen it to clear a failure.
const (
	minPairs    = 5
	minRequests = 1000
	maxLatency  = 1.10 // p95 and p99, candidate over reference
	minRate     = 0.95 // throughput
	maxPeak     = 1.10 // peak resident memory
)

const (
	// Peak memory at the end of a run over its middle. A leak grows with the
	// requests, a settled heap does not.
	maxGrowth = 1.10
	// The reference is noisy if the middle half of its own rounds differs by
	// more than this. The comparison is then unresolved, whatever its ratio.
	maxSpread = 1.5
	// Largest WAL over that of the reference, which writes the same pages.
	maxWAL = 1.10
)

// Run is one client process.
type Run struct {
	Round  int    `json:"round"`
	Engine string `json:"binary"` // which one was started, apart from what it says it is
	perf.Sample
	Peak int64 `json:"peak"` // of the whole process, from its parent
	// What evaluate needs of the latencies, so that a run can be kept without them.
	Latency *latency `json:"latency,omitempty"`
}

type latency struct {
	Requests int     `json:"requests"`
	LeastNS  int64   `json:"least_ns"`
	P50      float64 `json:"p50_ns"`
	P95      float64 `json:"p95_ns"`
	P99      float64 `json:"p99_ns"`
}

// brief replaces the latencies of a run by their summary.
func (r Run) brief() Run {
	if len(r.LatencyNS) > 0 {
		r.Latency = &latency{len(r.LatencyNS), slices.Min(r.LatencyNS), percentile(r.LatencyNS, 50), percentile(r.LatencyNS, 95),
			percentile(r.LatencyNS, 99)}
		r.LatencyNS = nil
	}
	if r.Latency == nil {
		r.Latency = &latency{}
	}
	return r
}

type verdict string

const (
	pass         verdict = "pass"
	fail         verdict = "fail"
	inconclusive verdict = "inconclusive"
)

type metric struct {
	name    string
	limited bool
	higher  bool // is better
	limit   float64
	value   func(Run) float64
}

var metrics = []metric{
	{name: "p50 µs", value: func(r Run) float64 { return r.Latency.P50 / 1e3 }},
	{name: "p95 µs", limited: true, limit: maxLatency, value: func(r Run) float64 { return r.Latency.P95 / 1e3 }},
	{name: "p99 µs", limited: true, limit: maxLatency, value: func(r Run) float64 { return r.Latency.P99 / 1e3 }},
	{name: "requests/s", limited: true, higher: true, limit: minRate, value: func(r Run) float64 {
		return float64(r.Latency.Requests) / float64(r.ElapsedNS) * 1e9
	}},
	{name: "peak RSS", limited: true, limit: maxPeak, value: func(r Run) float64 { return float64(r.Peak) }},
}

// comparison is one metric of one workload.
type comparison struct {
	Workload  string    `json:"workload"`
	Metric    string    `json:"metric"`
	Reference float64   `json:"reference"` // medians
	Candidate float64   `json:"candidate"`
	Ratios    []float64 `json:"ratios"` // by round
	Ratio     float64   `json:"ratio"`  // their median
	Spread    float64   `json:"spread"` // of the reference's own rounds
	Limit     float64   `json:"limit,omitempty"`
}

type report struct {
	Verdict     verdict      `json:"verdict"`
	Reasons     []string     `json:"reasons"`
	Comparisons []comparison `json:"comparisons"`
}

// percentile is the nearest-rank percentile.
func percentile(samples []int64, p int) float64 {
	s := slices.Sorted(slices.Values(samples))
	return float64(s[(len(s)*p+99)/100-1])
}

func median(values []float64) float64 {
	s := slices.Sorted(slices.Values(values))
	if n := len(s); n%2 == 0 {
		return (s[n/2-1] + s[n/2]) / 2
	}
	return s[len(s)/2]
}

// spread is the third quartile over the first.
func spread(values []float64) float64 {
	s := slices.Sorted(slices.Values(values))
	q := (len(s) - 1) / 4
	return s[len(s)-1-q] / s[q]
}

// evaluate decides on complete data only. A regression counts even if another
// workload is inconclusive.
func evaluate(runs []Run, workloads []string, rounds int) report {
	var failed, unresolved []string
	var out report
	pids := map[int]string{}
	pairs := map[string]map[int]map[string]Run{}
	for _, r := range runs {
		r = r.brief()
		at := fmt.Sprintf("%s round %d %s", r.Workload, r.Round, r.Engine)
		if problem := invalid(r, workloads); problem != "" {
			unresolved = append(unresolved, at+": "+problem)
			continue
		}
		process := fmt.Sprintf("%s %d %s", perf.Process(r.Workload), r.Round, r.Engine)
		if other, used := pids[r.PID]; used && other != process {
			unresolved = append(unresolved, at+": not a separate process")
		}
		pids[r.PID] = process
		if pairs[r.Workload] == nil {
			pairs[r.Workload] = map[int]map[string]Run{}
		}
		if pairs[r.Workload][r.Round] == nil {
			pairs[r.Workload][r.Round] = map[string]Run{}
		}
		if _, again := pairs[r.Workload][r.Round][r.Engine]; again {
			unresolved = append(unresolved, at+": measured twice")
		}
		pairs[r.Workload][r.Round][r.Engine] = r
	}

	for _, w := range workloads {
		var reference, candidate []Run
		for round := range rounds {
			if pairs[w][round] == nil {
				unresolved = append(unresolved, fmt.Sprintf("%s round %d: both measurements are missing", w, round))
				continue
			}
			r, haveReference := pairs[w][round][perf.Reference]
			c, haveCandidate := pairs[w][round][perf.Blood]
			if !haveReference || !haveCandidate {
				unresolved = append(unresolved, fmt.Sprintf("%s round %d: half of the pair is missing", w, round))
				continue
			}
			if r.Latency.Requests != c.Latency.Requests || r.Rows != c.Rows || r.SQLite != c.SQLite || !maps.Equal(r.Settings, c.Settings) {
				unresolved = append(unresolved, fmt.Sprintf("%s round %d: the engines did not run the same work with the same settings", w, round))
			}
			if r.Digest != c.Digest {
				failed = append(failed, fmt.Sprintf("%s round %d: the engines returned different results", w, round))
			}
			reference, candidate = append(reference, r), append(candidate, c)
		}
		if len(reference) < minPairs {
			unresolved = append(unresolved, fmt.Sprintf("%s: %d complete pairs, need %d", w, len(reference), minPairs))
			continue
		}
		for _, m := range metrics {
			c := comparison{Workload: w, Metric: m.name, Limit: m.limit}
			var a, b []float64
			for i := range reference {
				a, b = append(a, m.value(reference[i])), append(b, m.value(candidate[i]))
				c.Ratios = append(c.Ratios, b[i]/a[i])
			}
			c.Reference, c.Candidate, c.Ratio, c.Spread = median(a), median(b), median(c.Ratios), spread(a)
			out.Comparisons = append(out.Comparisons, c)
			if !m.limited {
				continue
			}
			if m.higher && c.Ratio < m.limit || !m.higher && c.Ratio > m.limit {
				failed = append(failed, fmt.Sprintf("%s %s is %.3f times the reference, limit %.2f", w, m.name, c.Ratio, m.limit))
			}
			if c.Spread > maxSpread {
				unresolved = append(unresolved, fmt.Sprintf("%s %s: the reference itself varied by a factor of %.3f, limit %.1f",
					w, m.name, c.Spread, maxSpread))
			}
		}
		var growth, wal []float64
		for i, c := range candidate {
			growth = append(growth, float64(c.PeakEnd)/float64(c.PeakHalf))
			// A database that is only read has no WAL to speak of.
			wal = append(wal, float64(c.WALEnd)/float64(max(reference[i].WALEnd, 1<<20)))
		}
		if g := median(wal); g > maxWAL {
			failed = append(failed, fmt.Sprintf("%s: the WAL grew to %.2f times that of the reference", w, g))
		}
		if g := median(growth); g > maxGrowth {
			failed = append(failed, fmt.Sprintf("%s: memory grew by a factor of %.2f in the second half", w, g))
		}
	}

	out.Reasons = append(failed, unresolved...)
	switch {
	case len(failed) > 0:
		out.Verdict = fail
	case len(unresolved) > 0:
		out.Verdict = inconclusive
	default:
		out.Verdict = pass
	}
	return out
}

func invalid(r Run, workloads []string) string {
	switch {
	case !slices.Contains(workloads, r.Workload):
		return "unknown workload"
	case r.Engine != perf.Reference && r.Engine != perf.Blood:
		return "unknown engine"
	case r.Sample.Engine != r.Engine:
		return fmt.Sprintf("the process ran the %s driver", r.Sample.Engine)
	case (r.Revision != 0) != (r.Engine == perf.Blood):
		return fmt.Sprintf("Blood library revision %d", r.Revision)
	case r.Latency.Requests < minRequests:
		return fmt.Sprintf("%d requests, need %d", r.Latency.Requests, minRequests)
	case r.Latency.LeastNS <= 0 || r.ElapsedNS <= 0 || r.PID <= 0 || r.Peak <= 0 || r.PeakHalf <= 0 || r.PeakEnd <= 0:
		return "a measurement is missing"
	case r.Settings["journal_mode"] != "wal" || r.Settings["synchronous"] != "2":
		return "not WAL with synchronous=FULL"
	}
	return ""
}

// table shows the medians and the median of the paired ratios.
func (r report) table() string {
	var b strings.Builder
	b.WriteString("| Workload | Metric | Reference | Blood | Ratio | Lowest | Highest | Limit | Reference spread |\n")
	b.WriteString("| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |\n")
	number := func(v float64) string {
		if v >= 1000 {
			return fmt.Sprintf("%.0f", v)
		}
		return fmt.Sprintf("%.1f", v)
	}
	for _, c := range r.Comparisons {
		reference, candidate, limit := number(c.Reference), number(c.Candidate), "-"
		if c.Metric == "peak RSS" {
			reference, candidate = megabytes(c.Reference), megabytes(c.Candidate)
		}
		if c.Limit != 0 {
			limit = fmt.Sprintf("%.2f", c.Limit)
		}
		fmt.Fprintf(&b, "| %s | %s | %s | %s | %.3f | %.3f | %.3f | %s | %.2f |\n", c.Workload, c.Metric, reference, candidate,
			c.Ratio, slices.Min(c.Ratios), slices.Max(c.Ratios), limit, c.Spread)
	}
	return b.String()
}

// noisy counts the limited metrics whose reference was noisy, and all of them.
func (r report) noisy() (n, of int) {
	for _, c := range r.Comparisons {
		if c.Limit != 0 {
			of++
			if c.Spread > maxSpread {
				n++
			}
		}
	}
	return n, of
}

// worst returns the limited metric with the least room.
func (r report) worst() (worst comparison) {
	least := math.Inf(1)
	for _, c := range r.Comparisons {
		if c.Limit == 0 {
			continue
		}
		room := c.Limit / c.Ratio
		if c.Limit < 1 {
			room = c.Ratio / c.Limit
		}
		if room < least {
			least, worst = room, c
		}
	}
	return worst
}
