package main

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"

	"github.com/zachjustice/quality-flipping-algorithm/tools/blood-sqlite/perf"
)

// synthetic returns complete pairs in which Blood is a little faster. Each
// process has 900 requests of 100 µs, 60 of 200 µs and 40 of 300 µs, so p95 and
// p99 fall into different groups.
func synthetic(pairs int) []Run { return syntheticOf("driver", pairs) }

func syntheticOf(suite string, pairs int) []Run {
	var runs []Run
	processes := map[string]int{}
	for round := range pairs {
		for _, w := range perf.Suites[suite] {
			for _, e := range []string{perf.Reference, perf.Blood} {
				process := fmt.Sprint(perf.Process(w), round, e)
				if processes[process] == 0 {
					processes[process] = len(processes) + 1
				}
				r := Run{Round: round, Engine: e, Peak: 20e6, Sample: perf.Sample{
					Engine: e, Workload: w, PID: processes[process], Rows: 1000, SQLite: "3.53.3",
					Settings:  map[string]string{"journal_mode": "wal", "synchronous": "2"},
					ElapsedNS: 120e6, PeakHalf: 19e6, PeakEnd: 20e6,
				}}
				for i := range 1000 {
					ns := int64(100_000)
					if i >= 960 {
						ns = 300_000
					} else if i >= 900 {
						ns = 200_000
					}
					r.LatencyNS = append(r.LatencyNS, ns)
				}
				if e == perf.Blood {
					r.Revision = 2
					scale(&r, 0.9)
				}
				runs = append(runs, r)
			}
		}
	}
	return runs
}

func scale(r *Run, by float64) {
	for i := range r.LatencyNS {
		r.LatencyNS[i] = int64(float64(r.LatencyNS[i]) * by)
	}
	r.ElapsedNS = int64(float64(r.ElapsedNS) * by)
}

// change applies f to one engine of one workload in the given rounds.
func change(engine, workload string, f func(*Run), rounds ...int) func([]Run) []Run {
	return func(runs []Run) []Run {
		for i := range runs {
			r := &runs[i]
			if r.Engine == engine && r.Workload == workload && slices.Contains(rounds, r.Round) {
				f(r)
			}
		}
		return runs
	}
}

func TestEvaluate(t *testing.T) {
	// The slowest requests from rank first on, against the reference.
	slow := func(first int, by float64) func(*Run) {
		return func(r *Run) {
			for i := first; i < len(r.LatencyNS); i++ {
				r.LatencyNS[i] = int64(float64(r.LatencyNS[i]) / 0.9 * by)
			}
		}
	}
	blood := func(w string, f func(*Run), rounds ...int) func([]Run) []Run {
		return change(perf.Blood, w, f, rounds...)
	}
	noise := func(r *Run) { scale(r, 1+float64(r.Round)) }
	for _, c := range []struct {
		name   string
		pairs  int
		edit   func([]Run) []Run
		want   verdict
		reason string
	}{
		{"faster", 5, nil, pass, ""},
		{"all measurements at their limits", 5, func(runs []Run) []Run {
			for i := range runs {
				if r := &runs[i]; r.Engine == perf.Blood {
					scale(r, 1.10/0.9)
					r.ElapsedNS, r.Peak = 126e6, 22e6
				}
			}
			return runs
		}, pass, ""},
		{"p95 over", 5, blood("scan", slow(900, 1.11), 0, 1, 2), fail, "scan p95"},
		{"p99 over", 5, blood("lookup", slow(960, 1.11), 0, 1, 2), fail, "lookup p99"},
		{"two bad rounds of five", 5, blood("lookup", slow(960, 9), 0, 1), pass, ""},
		{"throughput under", 5, blood("insert", func(r *Run) { r.ElapsedNS = 127e6 }, 2, 3, 4), fail, "insert requests/s"},
		{"memory over", 5, blood("journal", func(r *Run) { r.Peak = 22.1e6 }, 0, 2, 4), fail, "journal peak RSS"},
		{"memory growing", 5, blood("lookup", func(r *Run) { r.PeakHalf = 18e6 }, 0, 1, 2), fail, "lookup: memory grew"},
		{"four pairs", 4, nil, inconclusive, "need 5"},
		{"nothing", 0, nil, inconclusive, "need 5"},
		{"workload skipped", 5, func(runs []Run) []Run {
			return slices.DeleteFunc(runs, func(r Run) bool { return r.Workload == "journal" })
		}, inconclusive, "journal: 0 complete pairs"},
		{"workload of another suite", 5, blood("scan", func(r *Run) { r.Workload = "stream" }, 1), inconclusive, "unknown workload"},
		{"missing pair above minimum", 9, func(runs []Run) []Run {
			return slices.DeleteFunc(runs, func(r Run) bool { return r.Workload == "journal" && r.Round == 3 })
		}, inconclusive, "journal round 3"},
		{"half a pair", 5, func(runs []Run) []Run { return runs[:len(runs)-1] }, inconclusive, "half of the pair"},
		{"too few requests", 5, blood("scan", func(r *Run) { r.LatencyNS = r.LatencyNS[:999] }, 1), inconclusive, "999 requests"},
		{"unmeasured request", 5, blood("scan", func(r *Run) { r.LatencyNS[3] = 0 }, 1), inconclusive, "measurement is missing"},
		{"no peak memory", 5, blood("scan", func(r *Run) { r.Peak = 0 }, 1), inconclusive, "measurement is missing"},
		{"candidate without Blood", 5, blood("scan", func(r *Run) { r.Sample.Engine = perf.Reference }, 1), inconclusive, "ran the reference driver"},
		{"no library", 5, blood("scan", func(r *Run) { r.Revision = 0 }, 1), inconclusive, "revision 0"},
		{"other durability", 5, blood("insert", func(r *Run) { r.Settings["synchronous"] = "1" }, 1), inconclusive, "synchronous=FULL"},
		{"other cache", 5, blood("insert", func(r *Run) { r.Settings["cache_size"] = "-8192" }, 1), inconclusive, "same settings"},
		{"other work", 5, blood("insert", func(r *Run) { r.Rows++ }, 1), inconclusive, "same work"},
		{"one process", 5, blood("insert", func(r *Run) { r.PID = 1 }, 1), inconclusive, "separate process"},
		{"noisy reference far inside the limit", 5, change(perf.Reference, "scan", noise, 0, 1, 2, 3, 4), inconclusive, "scan p95 µs: the reference itself varied"},
		{"reference spread at its limit", 5, change(perf.Reference, "scan", func(r *Run) { scale(r, 1.5) }, 3, 4), pass, ""},
		{"reference spread over its limit", 5, change(perf.Reference, "scan", func(r *Run) { scale(r, 1.51) }, 3, 4), inconclusive, "scan requests/s: the reference itself varied"},
		{"noisy reference memory", 5, change(perf.Reference, "journal", func(r *Run) { r.Peak = 31e6 }, 3, 4), inconclusive, "journal peak RSS: the reference itself varied"},
		{"a regression beside a noisy reference", 5, func(runs []Run) []Run {
			runs = change(perf.Reference, "scan", noise, 0, 1, 2, 3, 4)(runs)
			return blood("lookup", slow(960, 1.11), 0, 1, 2)(runs)
		}, fail, "lookup p99"},
		{"a regression beside missing data", 4, blood("scan", slow(900, 2), 0, 1, 2, 3), inconclusive, "need 5"},
		{"a regression beside a skipped workload", 5, func(runs []Run) []Run {
			runs = blood("scan", slow(900, 2), 0, 1, 2)(runs)
			return slices.DeleteFunc(runs, func(r Run) bool { return r.Workload == "journal" })
		}, fail, "scan p95"},
	} {
		t.Run(c.name, func(t *testing.T) {
			runs := synthetic(c.pairs)
			if c.edit != nil {
				runs = c.edit(runs)
			}
			r := evaluate(runs, perf.Suites["driver"], c.pairs)
			reasons := strings.Join(r.Reasons, "\n")
			if r.Verdict != c.want || !strings.Contains(reasons, c.reason) || (reasons == "") != (c.want == pass) {
				t.Fatalf("%s, want %s about %q\n%s", r.Verdict, c.want, c.reason, reasons)
			}
		})
	}
}

func TestStatistics(t *testing.T) {
	samples := make([]int64, 1000)
	for i := range samples {
		samples[i] = int64(1000 - i)
	}
	if p95, p99 := percentile(samples, 95), percentile(samples, 99); p95 != 950 || p99 != 990 {
		t.Errorf("p95 %v, p99 %v", p95, p99)
	}
	if m := median([]float64{9, 1, 2, 100}); m != 5.5 {
		t.Errorf("median %v", m)
	}
	if s := spread([]float64{1, 2, 3, 4, 100}); math.Abs(s-2) > 1e-9 {
		t.Errorf("spread %v", s)
	}
}
