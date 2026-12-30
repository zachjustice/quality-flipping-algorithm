// Command compare times the reference and the Blood driver against each other
// and fails unless Blood is inside the budget of SPEC.md. Every measurement is
// a fresh process on a fresh copy of one fixture, and the engine that goes
// first alternates. A suite is one fixture and the workloads that share it.
// checks/G2-perf.sh builds the clients and runs it.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"syscall"

	"github.com/zachjustice/quality-flipping-algorithm/tools/blood-sqlite/perf"
)

type config struct {
	reference, candidate string // client binaries
	out                  string // results, kept
	scratch              string // databases, removed
	suite                string // of perf.Suites
	rounds               int
}

func main() {
	var c config
	flag.StringVar(&c.reference, "reference", "", "client built with the reference driver")
	flag.StringVar(&c.candidate, "candidate", "", "client built with the Blood driver")
	flag.StringVar(&c.out, "out", "", "existing directory for raw.jsonl, report.json and table.md")
	flag.StringVar(&c.scratch, "scratch", "", "existing directory for the databases")
	flag.StringVar(&c.suite, "suite", "driver", "workloads to run, driver or loops")
	flag.IntVar(&c.rounds, "rounds", 15, "paired runs of each workload, at least 5")
	flag.Parse()
	os.Exit(c.run(os.Stdout, os.Stderr))
}

// run returns the exit status, 0 only for a pass.
func (c config) run(stdout, stderr io.Writer) int {
	runs, err := c.measure(stderr)
	if err != nil {
		fmt.Fprintln(stderr, "compare:", err)
		return 1
	}
	r := evaluate(runs, perf.Suites[c.suite])
	encoded, err := json.MarshalIndent(r, "", "  ")
	if err == nil {
		err = errors.Join(os.WriteFile(filepath.Join(c.out, "report.json"), encoded, 0o644),
			os.WriteFile(filepath.Join(c.out, "table.md"), []byte(r.table()), 0o644))
	}
	if err != nil {
		fmt.Fprintln(stderr, "compare:", err)
		return 1
	}
	fmt.Fprint(stdout, r.table())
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
	fixture := filepath.Join(c.scratch, "fixture.db")
	if out, err := exec.Command(c.reference, "-mode", "generate", "-workload", workloads[0], "-db", fixture).CombinedOutput(); err != nil {
		return nil, fmt.Errorf("generate: %w\n%s", err, out)
	}
	image, err := os.ReadFile(fixture)
	if err != nil {
		return nil, err
	}
	fmt.Fprintf(progress, "fixture of %d bytes\n", len(image))
	raw, err := os.Create(filepath.Join(c.out, "raw.jsonl"))
	if err != nil {
		return nil, err
	}
	defer raw.Close()
	var runs []Run
	for round := range c.rounds {
		for i, workload := range workloads {
			order := []string{perf.Reference, perf.Blood}
			if (round+i)%2 == 1 {
				order[0], order[1] = order[1], order[0]
			}
			for _, engine := range order {
				r, err := c.one(image, round, workload, engine)
				if err != nil {
					return nil, fmt.Errorf("%s round %d, %s: %w", workload, round, engine, err)
				}
				if err := json.NewEncoder(raw).Encode(r); err != nil {
					return nil, err
				}
				runs = append(runs, r)
			}
		}
		fmt.Fprintf(progress, "round %d of %d done\n", round+1, c.rounds)
	}
	return runs, raw.Close()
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
	binaries := map[string]string{perf.Reference: c.reference, perf.Blood: c.candidate}
	client := func(engine, mode string) ([]byte, *os.ProcessState, error) {
		var stdout, stderr bytes.Buffer
		cmd := exec.Command(binaries[engine], "-mode", mode, "-workload", workload, "-db", path)
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		if err := cmd.Run(); err != nil {
			return nil, nil, fmt.Errorf("%s: %w\n%s", mode, err, stderr.Bytes())
		}
		return stdout.Bytes(), cmd.ProcessState, nil
	}
	out, state, err := client(engine, "run")
	if err != nil {
		return r, err
	}
	if err := json.Unmarshal(out, &r.Sample); err != nil {
		return r, err
	}
	usage, ok := state.SysUsage().(*syscall.Rusage)
	if !ok {
		return r, errors.New("no resource usage on this system")
	}
	r.Peak = int64(usage.Maxrss)
	for _, reader := range []string{perf.Reference, perf.Blood} {
		if _, _, err := client(reader, "verify"); err != nil {
			return r, fmt.Errorf("stored data read by %s: %w", reader, err)
		}
	}
	return r, nil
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
