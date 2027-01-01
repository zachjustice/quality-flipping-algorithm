package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/zachjustice/quality-flipping-algorithm/tools/blood-sqlite/perf"
)

// The suite "release" has several databases of up to 1 GB. A run gets a
// directory with synced copies of those it writes and links to the others.

type releaseConfig struct {
	flips  map[string]string // of the two releases, by engine
	traced map[string]string // clients built with perf/traced
	visits string            // checks/V4-visits.c
}

// facts are what the timed runs cannot show. No time in them has a limit.
type facts struct {
	Traces []perf.TracedRun `json:"traces"`
	// Visits holds one entry for each query of a trace, by workload.
	Visits map[string][]visit `json:"visits"`
	// Scans holds a full pass over each market, by file.
	Scans map[string][]perf.FullScan `json:"scans"`
}

// visit is what V4-visits prints for a query.
type visit struct {
	SQL       string `json:"sql"`
	Rows      int    `json:"rows"`
	Visited   int    `json:"visited"`
	Sorts     int    `json:"sorts"`
	AutoIndex int    `json:"auto_index"`
	Spilled   int    `json:"spilled"`
}

func command(binary string, args ...string) ([]byte, *os.ProcessState, error) {
	var stdout, stderr bytes.Buffer
	cmd := exec.Command(binary, args...)
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return nil, nil, fmt.Errorf("%s: %w\n%s", strings.Join(args, " "), err, stderr.Bytes())
	}
	return stdout.Bytes(), cmd.ProcessState, nil
}

func (c config) binaries() map[string]string {
	return map[string]string{perf.Reference: c.reference, perf.Blood: c.candidate}
}

func (c config) fixtureDir() string { return filepath.Join(c.scratch, "fixture") }

func (c config) generateRelease(progress io.Writer) error {
	if err := os.Mkdir(c.fixtureDir(), 0o700); err != nil {
		return err
	}
	if _, _, err := command(c.reference, "-mode", "fixture", "-dir", c.fixtureDir(), "-flip", c.flips[perf.Reference]); err != nil {
		return err
	}
	files, err := filepath.Glob(filepath.Join(c.fixtureDir(), "*.db"))
	for _, f := range files {
		if info, err := os.Stat(f); err == nil {
			fmt.Fprintf(progress, "fixture %s of %d bytes\n", filepath.Base(f), info.Size())
		}
	}
	return err
}

// populate fills dir for a process and returns a check that the files it was
// only lent are unchanged.
func (c config) populate(dir, process string) (func() error, error) {
	files, ok := perf.Files[process]
	if !ok {
		return nil, fmt.Errorf("no files for %q", process)
	}
	for _, name := range append([]string{"owners.json", "sessions.json"}, files.Copied...) {
		data, err := os.ReadFile(filepath.Join(c.fixtureDir(), name))
		if err != nil {
			return nil, err
		}
		if err := writeSynced(filepath.Join(dir, name), data); err != nil {
			return nil, err
		}
	}
	before := map[string]os.FileInfo{}
	for _, name := range files.Linked {
		path := filepath.Join(c.fixtureDir(), name)
		info, err := os.Stat(path)
		if err == nil {
			err = os.Symlink(path, filepath.Join(dir, name))
		}
		if err != nil {
			return nil, err
		}
		before[path] = info
	}
	return func() error {
		for path, was := range before {
			is, err := os.Stat(path)
			if err != nil {
				return err
			}
			if is.Size() != was.Size() || !is.ModTime().Equal(was.ModTime()) {
				return fmt.Errorf("a run that only reads changed %s", path)
			}
			if info, err := os.Stat(path + "-wal"); err == nil && info.Size() > 0 {
				return fmt.Errorf("a run that only reads wrote to %s-wal", path)
			}
		}
		return nil
	}, nil
}

// inCopy runs f in a new directory with the files of process.
func (c config) inCopy(process string, f func(dir string) error) error {
	dir, err := os.MkdirTemp(c.scratch, "run")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	unchanged, err := c.populate(dir, process)
	if err != nil {
		return err
	}
	return errors.Join(f(dir), unchanged())
}

// oneRelease times a process, which may measure more than one workload, then has
// both engines check what it stored.
func (c config) oneRelease(round int, process, engine string) ([]Run, error) {
	var runs []Run
	err := c.inCopy(process, func(dir string) error {
		out, state, err := command(c.binaries()[engine], "-mode", "release", "-workload", process, "-dir", dir, "-flip", c.flips[engine])
		if err != nil {
			return err
		}
		own, err := peakOf(state)
		if err != nil {
			return err
		}
		decoder := json.NewDecoder(bytes.NewReader(out))
		for {
			r := Run{Round: round, Engine: engine, Peak: own}
			if err := decoder.Decode(&r.Sample); errors.Is(err, io.EOF) {
				break
			} else if err != nil {
				return err
			}
			if r.FlipPeak != 0 {
				r.Peak = r.FlipPeak
			}
			runs = append(runs, r)
		}
		for _, reader := range []string{perf.Reference, perf.Blood} {
			if _, _, err := command(c.binaries()[reader], "-mode", "stored", "-workload", process, "-dir", dir); err != nil {
				return fmt.Errorf("stored data read by %s: %w", reader, err)
			}
		}
		return nil
	})
	return runs, err
}

// examine gathers the facts.
func (c config) examine(progress io.Writer) (facts, error) {
	f := facts{Visits: map[string][]visit{}, Scans: map[string][]perf.FullScan{}}
	engines := []string{perf.Reference, perf.Blood}
	for _, workload := range tracedWorkloads {
		for _, engine := range engines {
			err := c.inCopy(workload, func(dir string) error {
				out, _, err := command(c.traced[engine], "-mode", "trace", "-workload", workload, "-dir", dir)
				if err != nil {
					return err
				}
				var t perf.TracedRun
				decoder := json.NewDecoder(bytes.NewReader(out))
				decoder.UseNumber() // keeps integers apart from reals
				if err := decoder.Decode(&t); err != nil {
					return err
				}
				f.Traces = append(f.Traces, t)
				if engine != perf.Blood || workload == "open" {
					return nil
				}
				file := append(perf.Files[workload].Copied, perf.Files[workload].Linked...)[0]
				f.Visits[workload], err = c.visit(filepath.Join(dir, file), t.Calls.Statements)
				return err
			})
			if err != nil {
				return f, fmt.Errorf("trace of %s, %s: %w", workload, engine, err)
			}
		}
	}
	for _, engine := range engines {
		// The whole read stores the roll-up of the week.
		if err := c.inCopy("window", func(dir string) error {
			_, _, err := command(c.binaries()[engine], "-mode", "restricted", "-dir", dir)
			return err
		}); err != nil {
			return f, fmt.Errorf("restricted reads, %s: %w", engine, err)
		}
		for _, file := range []string{"market.db", "grown.db"} {
			out, _, err := command(c.binaries()[engine], "-mode", "fullscan", "-workload", file, "-dir", c.fixtureDir())
			if err != nil {
				return f, err
			}
			var s perf.FullScan
			if err := json.Unmarshal(out, &s); err != nil {
				return f, err
			}
			f.Scans[file] = append(f.Scans[file], s)
		}
	}
	fmt.Fprintln(progress, "traces done")
	return f, nil
}

// visit has V4-visits run the queries of a trace.
func (c config) visit(database string, statements []perf.Statement) ([]visit, error) {
	var input bytes.Buffer
	var out []visit
	for _, s := range statements {
		if !s.Query() {
			continue
		}
		out = append(out, visit{SQL: s.SQL})
		fmt.Fprintf(&input, "%d %d\n%s\n", len(s.SQL), len(s.Args), s.SQL)
		for _, a := range s.Args {
			switch v := a.(type) {
			case nil:
				input.WriteString("n\n")
			case string:
				fmt.Fprintf(&input, "t %d\n%s\n", len(v), v)
			case json.Number:
				kind := "i"
				if _, err := strconv.ParseInt(v.String(), 10, 64); err != nil {
					kind = "f"
				}
				fmt.Fprintf(&input, "%s %s\n", kind, v)
			default:
				return nil, fmt.Errorf("argument %v of %s", a, s.SQL)
			}
		}
	}
	if len(out) == 0 {
		return nil, nil
	}
	cmd := exec.Command(c.visits, database)
	cmd.Stdin = &input
	printed, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("V4-visits: %w", err)
	}
	lines := strings.Split(strings.TrimSpace(string(printed)), "\n")
	if len(lines) != len(out) {
		return nil, fmt.Errorf("V4-visits answered %d of %d queries", len(lines), len(out))
	}
	for i, line := range lines {
		v := &out[i]
		if _, err := fmt.Sscan(line, &v.Rows, &v.Visited, &v.Sorts, &v.AutoIndex, &v.Spilled); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// Those of client/release.go. The flips cannot be traced, and in "mixed" the
// calls of several goroutines overlap.
var tracedWorkloads = []string{"open", "lookup", "decision", "window", "rollup", "quote", "quote-grown", "scan"}

// problems returns what in the facts contradicts README V4.
func (f facts) problems() (failed []string) {
	complain := func(format string, args ...any) { failed = append(failed, fmt.Sprintf(format, args...)) }
	byWorkload := map[string]map[string]perf.TracedRun{}
	for _, t := range f.Traces {
		if byWorkload[t.Workload] == nil {
			byWorkload[t.Workload] = map[string]perf.TracedRun{}
		}
		byWorkload[t.Workload][t.Engine] = t
	}
	for _, w := range tracedWorkloads {
		r, haveReference := byWorkload[w][perf.Reference]
		c, haveCandidate := byWorkload[w][perf.Blood]
		if !haveReference || !haveCandidate || r.Requests == 0 || r.Calls.Runs == 0 {
			complain("%s: a trace is missing", w)
			continue
		}
		a, b := r.Calls, c.Calls
		if r.Requests != c.Requests || a.Connects != b.Connects || a.Runs != b.Runs || a.Rows != b.Rows {
			complain("%s: the engines were not asked for the same work", w)
		}
		if b.Prepares > a.Prepares {
			complain("%s: Blood prepared %d statements, the reference %d", w, b.Prepares, a.Prepares)
		}
		if len(a.Statements) != len(b.Statements) {
			complain("%s: the engines ran different statements", w)
			continue
		}
		for i, s := range a.Statements {
			if t := b.Statements[i]; s.SQL != t.SQL || s.Runs != t.Runs || !slices.Equal(s.Plan, t.Plan) {
				complain("%s: the engines plan or run this differently: %s", w, s.SQL)
			}
		}
		if len(r.Settings) == 0 || !maps.Equal(r.Settings, c.Settings) {
			complain("%s: connections of the engines ran with different settings", w)
		}
		for s := range r.Settings {
			if !strings.HasPrefix(s, "journal_mode=wal synchronous=2 ") {
				complain("%s: a connection ran with %s", w, s)
			}
		}
		if w == "open" {
			continue // reads two databases
		}
		if w != "window" && len(f.Visits[w]) == 0 {
			complain("%s: no query was examined", w)
		}
		for _, v := range f.Visits[w] {
			if v.Spilled != 0 || v.AutoIndex != 0 {
				complain("%s: %d bytes spilled and %d automatic indexes for %s", w, v.Spilled, v.AutoIndex, v.SQL)
			}
		}
	}
	// An item read must cost the same however many other items there are.
	if one, ten := f.Visits["quote"], f.Visits["quote-grown"]; len(one) == 0 || !reflect.DeepEqual(one, ten) {
		complain("quote: ten times the items change what is visited: %v, then %v", one, ten)
	}
	for _, v := range f.Visits["quote"] {
		// For each bucket SQLite seeks the next one, queues it, reads it back and
		// seeks the item's row. That is four, and two more at the ends.
		if v.Rows == 0 || v.Visited > 4*v.Rows+2 {
			complain("quote: %d rows visited for %d", v.Visited, v.Rows)
		}
	}
	for _, v := range f.Visits["scan"] {
		if v.Rows == 0 || v.Sorts != 0 || v.Visited != v.Rows {
			complain("scan: %d sorts, %d rows visited for %d", v.Sorts, v.Visited, v.Rows)
		}
	}
	// A pass over ten times the rows must not need more memory.
	one, ten := f.Scans["market.db"], f.Scans["grown.db"]
	if len(one) != 2 || len(ten) != 2 {
		complain("a full scan is missing")
		return failed
	}
	for i, engine := range []string{perf.Reference, perf.Blood} {
		if one[i].Engine != engine || ten[i].Engine != engine || ten[i].Rows != 10*one[i].Rows || one[i].Rows == 0 || one[i].Peak <= 0 {
			complain("full scan by %s: wrong rows or no peak", engine)
		} else if engine == perf.Blood && float64(ten[i].Peak) > maxGrowth*float64(one[i].Peak) {
			complain("full scan by Blood: peak memory grew by a factor of %.2f with the market", float64(ten[i].Peak)/float64(one[i].Peak))
		}
	}
	if one[0].Sum != one[1].Sum || ten[0].Sum != ten[1].Sum {
		complain("full scan: the engines returned different rows")
	}
	return failed
}

// table splits the time of a request into the driver's calls, opening
// connections, the work on each row, and the rest, which is database/sql's
// checkout and the application.
func (f facts) table() string {
	var b strings.Builder
	b.WriteString("| Workload | Engine | Prepares | Runs | Rows | Visited | Connect µs | SQL µs | Per row µs | Rest µs |\n")
	b.WriteString("| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |\n")
	for _, t := range f.Traces {
		n := float64(t.Requests)
		each := func(v int) string { return strconv.FormatFloat(float64(v)/n, 'f', -1, 64) }
		us := func(ns int64) float64 { return float64(ns) / n / 1e3 }
		visited := "-"
		if visits := f.Visits[t.Workload]; len(visits) > 0 {
			total := 0
			for _, v := range visits {
				total += v.Visited
			}
			visited = strconv.Itoa(total)
		}
		calls := t.Calls
		if len(each(calls.Prepares)) > 6 || len(each(calls.Runs)) > 6 || len(each(calls.Rows)) > 9 {
			each = func(v int) string { return strconv.FormatFloat(float64(v)/n, 'f', 2, 64) }
		}
		fmt.Fprintf(&b, "| %s | %s | %s | %s | %s | %s | %.1f | %.1f | %.1f | %.1f |\n", t.Workload, t.Engine, each(calls.Prepares),
			each(calls.Runs), each(calls.Rows), visited, us(calls.ConnectNS), us(calls.SQLNS), us(calls.RowNS),
			us(t.ElapsedNS-calls.ConnectNS-calls.SQLNS-calls.RowNS))
	}
	b.WriteString("\n| Full scan | Engine | Rows | Seconds | Peak RSS |\n| --- | --- | ---: | ---: | ---: |\n")
	for _, file := range slices.Sorted(maps.Keys(f.Scans)) {
		for _, s := range f.Scans[file] {
			fmt.Fprintf(&b, "| %s | %s | %d | %.2f | %s |\n", file, s.Engine, s.Rows, float64(s.NS)/1e9, megabytes(float64(s.Peak)))
		}
	}
	return b.String()
}
