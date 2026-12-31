// Command compare times the reference and the Blood driver against each other
// and fails unless Blood is inside the budget of SPEC.md. Every measurement is
// a fresh process on a fresh copy of one fixture, and the engine that goes
// first alternates. A suite is one fixture and the workloads that share it.
// checks/G2-perf.sh builds the clients and runs it, checks/V4.sh does so for the
// suite release.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"syscall"

	"github.com/zachjustice/quality-flipping-algorithm/tools/blood-sqlite/perf"
)

type config struct {
	reference, candidate string // client binaries
	out                  string // results, kept
	scratch              string // databases, removed
	suite                string // of perf.Suites
	rounds               int
	releaseConfig
}

func main() {
	var c config
	c.flips, c.traced = map[string]string{}, map[string]string{}
	path := func(to map[string]string, engine, name, usage string) {
		flag.Func(name, usage+", for the suite release", func(v string) error { to[engine] = v; return nil })
	}
	path(c.flips, perf.Reference, "reference-flip", "flip of the release with the reference driver")
	path(c.flips, perf.Blood, "candidate-flip", "flip of the release with the Blood driver")
	path(c.traced, perf.Reference, "reference-traced", "traced client with the reference driver")
	path(c.traced, perf.Blood, "candidate-traced", "traced client with the Blood driver")
	flag.StringVar(&c.visits, "visits", "", "program built from checks/V4-visits.c, for the suite release")
	kept := flag.String("evaluate", "", "only evaluate this directory of kept results, measure nothing")
	flag.StringVar(&c.reference, "reference", "", "client built with the reference driver")
	flag.StringVar(&c.candidate, "candidate", "", "client built with the Blood driver")
	flag.StringVar(&c.out, "out", "", "existing directory for the results")
	flag.StringVar(&c.scratch, "scratch", "", "existing directory for the databases")
	flag.StringVar(&c.suite, "suite", "driver", "workloads to run, driver, loops or release")
	flag.IntVar(&c.rounds, "rounds", 15, "paired runs of each workload, at least 5")
	flag.Parse()
	if *kept != "" {
		os.Exit(c.again(*kept, os.Stdout, os.Stderr))
	}
	os.Exit(c.run(os.Stdout, os.Stderr))
}

// run returns the exit status, 0 only for a pass.
func (c config) run(stdout, stderr io.Writer) int {
	runs, err := c.measure(stderr)
	if err != nil {
		fmt.Fprintln(stderr, "compare:", err)
		return 1
	}
	var f *facts
	if c.suite == "release" {
		examined, err := c.examine(stderr)
		if err != nil {
			fmt.Fprintln(stderr, "compare:", err)
			return 1
		}
		f = &examined
	}
	r, tables := c.judge(runs, f)
	err = errors.Join(writeJSON(filepath.Join(c.out, "report.json"), r), os.WriteFile(filepath.Join(c.out, "table.md"), []byte(tables), 0o644),
		writeRuns(filepath.Join(c.out, "runs.jsonl"), runs))
	if f != nil {
		err = errors.Join(err, writeJSON(filepath.Join(c.out, "facts.json"), f))
	}
	if err != nil {
		fmt.Fprintln(stderr, "compare:", err)
		return 1
	}
	return r.print(stdout, tables)
}

// judge evaluates runs and facts, and renders them.
func (c config) judge(runs []Run, f *facts) (report, string) {
	r := evaluate(runs, perf.Suites[c.suite])
	tables := r.table()
	if f != nil {
		if problems := f.problems(); len(problems) > 0 {
			r.Verdict, r.Reasons = fail, append(problems, r.Reasons...)
		}
		tables += "\n" + f.table()
	}
	return r, tables
}

// again repeats the evaluation of kept results. They must be complete, and the
// kept table must be the one they give.
func (c config) again(dir string, stdout, stderr io.Writer) int {
	runs, err := readRuns(filepath.Join(dir, "runs.jsonl"))
	var f *facts
	if err == nil && c.suite == "release" {
		var text []byte
		if text, err = os.ReadFile(filepath.Join(dir, "facts.json")); err == nil {
			err = json.Unmarshal(text, &f)
		}
	}
	var table []byte
	if err == nil {
		table, err = os.ReadFile(filepath.Join(dir, "table.md"))
	}
	if err != nil {
		fmt.Fprintln(stderr, "compare:", err)
		return 1
	}
	r, tables := c.judge(runs, f)
	if string(table) != tables {
		fmt.Fprintln(stderr, "compare: table.md does not belong to these runs")
		return 1
	}
	return r.print(stdout, tables)
}

func writeJSON(path string, v any) error {
	encoded, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(encoded, '\n'), 0o644)
}

// writeRuns keeps one line for each run, without the single latencies.
func writeRuns(path string, runs []Run) error {
	var b bytes.Buffer
	for _, r := range runs {
		if err := json.NewEncoder(&b).Encode(r.brief()); err != nil {
			return err
		}
	}
	return os.WriteFile(path, b.Bytes(), 0o644)
}

func readRuns(path string) ([]Run, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var runs []Run
	for decoder := json.NewDecoder(f); ; {
		var r Run
		if err := decoder.Decode(&r); errors.Is(err, io.EOF) {
			return runs, nil
		} else if err != nil {
			return nil, err
		}
		runs = append(runs, r)
	}
}

// print returns the exit status, 0 only for a pass.
func (r report) print(stdout io.Writer, tables string) int {
	fmt.Fprint(stdout, tables)
	for _, reason := range r.Reasons {
		fmt.Fprintln(stdout, "-", reason)
	}
	n, of := r.noisy()
	fmt.Fprintf(stdout, "noisy reference: %d of %d limited metrics\n", n, of)
	w := r.worst()
	fmt.Fprintf(stdout, "closest to its limit: %s %s, %.3f of %.2f\nverdict: %s\n", w.Workload, w.Metric, w.Ratio, w.Limit, r.Verdict)
	if r.Verdict != pass {
		return 1
	}
	return 0
}

func (c config) measure(progress io.Writer) ([]Run, error) {
	workloads := perf.Suites[c.suite]
	if len(workloads) == 0 {
		return nil, fmt.Errorf("no suite %q", c.suite)
	}
	one, err := c.prepare(workloads[0], progress)
	if err != nil {
		return nil, err
	}
	var processes []string
	for _, w := range workloads {
		if p := perf.Process(w); !slices.Contains(processes, p) {
			processes = append(processes, p)
		}
	}
	raw, err := os.Create(filepath.Join(c.out, "raw.jsonl"))
	if err != nil {
		return nil, err
	}
	defer raw.Close()
	var runs []Run
	for round := range c.rounds {
		for i, process := range processes {
			order := []string{perf.Reference, perf.Blood}
			if (round+i)%2 == 1 {
				order[0], order[1] = order[1], order[0]
			}
			for _, engine := range order {
				measured, err := one(round, process, engine)
				if err != nil {
					return nil, fmt.Errorf("%s round %d, %s: %w", process, round, engine, err)
				}
				for _, r := range measured {
					if err := json.NewEncoder(raw).Encode(r); err != nil {
						return nil, err
					}
				}
				runs = append(runs, measured...)
			}
		}
		fmt.Fprintf(progress, "round %d of %d done\n", round+1, c.rounds)
	}
	return runs, raw.Close()
}

// prepare writes the fixture of the suite and returns what times one process.
func (c config) prepare(workload string, progress io.Writer) (func(int, string, string) ([]Run, error), error) {
	if c.suite == "release" {
		return c.oneRelease, c.generateRelease(progress)
	}
	fixture := filepath.Join(c.scratch, "fixture.db")
	if _, _, err := command(c.reference, "-mode", "generate", "-workload", workload, "-db", fixture); err != nil {
		return nil, err
	}
	image, err := os.ReadFile(fixture)
	if err != nil {
		return nil, err
	}
	fmt.Fprintf(progress, "fixture of %d bytes\n", len(image))
	return func(round int, workload, engine string) ([]Run, error) {
		r, err := c.one(image, round, workload, engine)
		return []Run{r}, err
	}, nil
}

// one times a workload, then checks what it stored with both engines.
func (c config) one(image []byte, round int, workload, engine string) (Run, error) {
	r := Run{Round: round, Engine: engine}
	dir, err := os.MkdirTemp(c.scratch, "run")
	if err != nil {
		return r, err
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "data.db")
	if err := writeSynced(path, image); err != nil {
		return r, err
	}
	client := func(engine, mode string) ([]byte, *os.ProcessState, error) {
		return command(c.binaries()[engine], "-mode", mode, "-workload", workload, "-db", path)
	}
	out, state, err := client(engine, "run")
	if err != nil {
		return r, err
	}
	if err := json.Unmarshal(out, &r.Sample); err != nil {
		return r, err
	}
	if r.Peak, err = peakOf(state); err != nil {
		return r, err
	}
	for _, reader := range []string{perf.Reference, perf.Blood} {
		if _, _, err := client(reader, "verify"); err != nil {
			return r, fmt.Errorf("stored data read by %s: %w", reader, err)
		}
	}
	return r, nil
}

func peakOf(state *os.ProcessState) (int64, error) {
	usage, ok := state.SysUsage().(*syscall.Rusage)
	if !ok {
		return 0, errors.New("no resource usage on this system")
	}
	return int64(usage.Maxrss), nil
}

// writeSynced leaves no dirty pages behind for the first fsync of the workload
// to pay for.
func writeSynced(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	return errors.Join(err, f.Sync(), f.Close())
}

// getrusage counts bytes on macOS and kilobytes on Linux.
func megabytes(peak float64) string {
	if runtime.GOOS == "linux" {
		peak *= 1024
	}
	return fmt.Sprintf("%.1f MB", peak/1e6)
}
