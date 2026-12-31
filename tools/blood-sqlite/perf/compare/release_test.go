package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zachjustice/quality-flipping-algorithm/tools/blood-sqlite/perf"
)

func TestReleaseRules(t *testing.T) {
	blood := func(w string, f func(*Run)) func([]Run) []Run { return change(perf.Blood, w, f, 0, 1, 2) }
	both := func(w string, f func(*Run)) func([]Run) []Run {
		return func(runs []Run) []Run {
			return change(perf.Reference, w, f, 0, 1, 2, 3, 4)(change(perf.Blood, w, f, 0, 1, 2, 3, 4)(runs))
		}
	}
	wal := func(bytes int64) func(*Run) { return func(r *Run) { r.WALEnd = bytes } }
	for _, c := range []struct {
		name   string
		edit   func([]Run) []Run
		want   verdict
		reason string
	}{
		{"two workloads of one process", nil, pass, ""},
		{"two processes with one number", blood("web", func(r *Run) { r.PID = 1 }), inconclusive, "separate process"},
		{"other results in one round", change(perf.Blood, "quote", func(r *Run) { r.Digest = "other" }, 3), fail, "quote round 3: the engines returned different results"},
		{"both WALs grow", both("mixed writes", wal(200<<20)), pass, ""},
		{"only one grows", func(runs []Run) []Run {
			return blood("mixed writes", wal(5<<20))(both("mixed writes", wal(4<<20))(runs))
		}, fail, "mixed writes: the WAL grew to 1.25 times"},
		{"a WAL where the reference has none", blood("quote", wal(2<<20)), fail, "quote: the WAL grew"},
		{"the flip needs more memory", blood("web", func(r *Run) { r.Peak = 23e6 }), fail, "web peak RSS"},
	} {
		t.Run(c.name, func(t *testing.T) {
			runs := syntheticOf("release", 5)
			if c.edit != nil {
				runs = c.edit(runs)
			}
			r := evaluate(runs, perf.Suites["release"])
			reasons := strings.Join(r.Reasons, "\n")
			if r.Verdict != c.want || !strings.Contains(reasons, c.reason) || (reasons == "") != (c.want == pass) {
				t.Fatalf("%s, want %s about %q\n%s", r.Verdict, c.want, c.reason, reasons)
			}
		})
	}
}

// soundFacts returns facts without a problem.
func soundFacts() facts {
	f := facts{Visits: map[string][]visit{}, Scans: map[string][]perf.FullScan{}}
	for _, w := range tracedWorkloads {
		for _, e := range []string{perf.Reference, perf.Blood} {
			f.Traces = append(f.Traces, perf.TracedRun{Workload: w, Engine: e, Requests: 10, ElapsedNS: 1000,
				Calls: perf.Traced{Connects: 1, Prepares: 10, Runs: 10, Rows: 1000, SQLNS: 500,
					Statements: []perf.Statement{{SQL: "SELECT ?", Args: []any{1}, Runs: 10, Rows: 1000, Plan: []string{"SEARCH t"}}}},
				Settings: map[string]int{"journal_mode=wal synchronous=2 cache_size=-2000": 1}})
		}
		f.Visits[w] = []visit{{SQL: "a query", Rows: 100, Visited: 100}}
	}
	for file, rows := range map[string]int{"market.db": 1000, "grown.db": 10000} {
		for _, e := range []string{perf.Reference, perf.Blood} {
			f.Scans[file] = append(f.Scans[file], perf.FullScan{Engine: e, Rows: rows, Sum: float64(rows), NS: 1e9, Peak: 20e6})
		}
	}
	return f
}

func TestReleaseFacts(t *testing.T) {
	if got := soundFacts().problems(); len(got) > 0 {
		t.Fatalf("sound facts have problems: %q", got)
	}
	// Traces come in pairs, the one of Blood second.
	const lookupBlood, windowBlood, quoteBlood = 3, 7, 11
	for _, c := range []struct {
		name, reason string
		edit         func(*facts)
	}{
		{"a trace is missing", "lookup: a trace is missing", func(f *facts) { f.Traces = append(f.Traces[:lookupBlood], f.Traces[lookupBlood+1:]...) }},
		{"fewer rows", "lookup: the engines were not asked", func(f *facts) { f.Traces[lookupBlood].Calls.Rows-- }},
		{"a statement compiled for each row", "window: Blood prepared 11", func(f *facts) { f.Traces[windowBlood].Calls.Prepares++ }},
		{"another plan", "quote: the engines plan", func(f *facts) { f.Traces[quoteBlood].Calls.Statements[0].Plan = []string{"SCAN t"} }},
		{"less durable on one", "window: connections of the engines", func(f *facts) {
			f.Traces[windowBlood].Settings = map[string]int{"journal_mode=wal synchronous=1 cache_size=-2000": 1}
		}},
		{"less durable on both", "window: a connection ran with journal_mode=wal synchronous=1", func(f *facts) {
			for i := range 2 {
				f.Traces[windowBlood-i].Settings = map[string]int{"journal_mode=wal synchronous=1 cache_size=-2000": 1}
			}
		}},
		{"a spill", "rollup: 4096 bytes spilled", func(f *facts) { f.Visits["rollup"][0].Spilled = 4096 }},
		{"no visits", "decision: no query was examined", func(f *facts) { f.Visits["decision"] = nil }},
		{"an item read that scans", "quote: ten times the items change", func(f *facts) { f.Visits["quote-grown"][0].Visited *= 10 }},
		{"an item read that scans either market", "quote: 1000 rows visited for 100", func(f *facts) {
			f.Visits["quote"][0].Visited, f.Visits["quote-grown"][0].Visited = 1000, 1000
		}},
		{"a scan that sorts", "scan: 1 sorts", func(f *facts) { f.Visits["scan"][0].Sorts = 1 }},
		{"a scan that keeps its rows", "peak memory grew by a factor of 2.00", func(f *facts) { f.Scans["grown.db"][1].Peak = 40e6 }},
		{"other rows", "full scan: the engines returned different rows", func(f *facts) { f.Scans["market.db"][1].Sum++ }},
		{"no scan", "a full scan is missing", func(f *facts) { delete(f.Scans, "grown.db") }},
	} {
		f := soundFacts()
		c.edit(&f)
		if got := strings.Join(f.problems(), "\n"); !strings.Contains(got, c.reason) {
			t.Errorf("%s: want %q, got\n%s", c.name, c.reason, got)
		}
	}
}

// The kept results are evidence only as long as they give the kept table and a
// pass.
func TestKeptResults(t *testing.T) {
	keep := func(t *testing.T, runs []Run, f facts) string {
		dir := t.TempDir()
		_, table := config{suite: "release"}.judge(runs, &f)
		if err := errors.Join(writeRuns(filepath.Join(dir, "runs.jsonl"), runs), writeJSON(filepath.Join(dir, "facts.json"), f),
			os.WriteFile(filepath.Join(dir, "table.md"), []byte(table), 0o600)); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	slow := change(perf.Blood, "scan", func(r *Run) { scale(r, 2) }, 0, 1, 2, 3, 4)(syntheticOf("release", 5))
	spilled := soundFacts()
	spilled.Visits["scan"][0].Spilled = 1
	for _, c := range []struct {
		name   string
		runs   []Run
		facts  facts
		damage string // appended to the table
		status int
		output string
	}{
		{"a pass", syntheticOf("release", 5), soundFacts(), "", 0, "verdict: pass"},
		{"too few pairs", syntheticOf("release", 4), soundFacts(), "", 1, "verdict: inconclusive"},
		{"a regression", slow, soundFacts(), "", 1, "verdict: fail"},
		{"a spill", syntheticOf("release", 5), spilled, "", 1, "verdict: fail"},
		{"another table", syntheticOf("release", 5), soundFacts(), "better", 1, "does not belong"},
	} {
		dir := keep(t, c.runs, c.facts)
		if c.damage != "" {
			path := filepath.Join(dir, "table.md")
			table, err := os.ReadFile(path)
			if err == nil {
				err = os.WriteFile(path, append(table, c.damage...), 0o600)
			}
			if err != nil {
				t.Fatal(err)
			}
		}
		var output bytes.Buffer
		if status := (config{suite: "release"}).again(dir, &output, &output); status != c.status || !strings.Contains(output.String(), c.output) {
			t.Errorf("%s: status %d, want %d and %q\n%s", c.name, status, c.status, c.output, output.String())
		}
	}
	var line struct {
		LatencyNS []int64 `json:"latency_ns"`
	}
	text, err := os.ReadFile(filepath.Join(keep(t, syntheticOf("release", 1), soundFacts()), "runs.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if first, _, _ := bytes.Cut(text, []byte("\n")); json.Unmarshal(first, &line) != nil || line.LatencyNS != nil {
		t.Error("the kept runs hold single latencies")
	}
}
