package main

import (
	"encoding/json"
	"errors"
	"flag"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zachjustice/quality-flipping-algorithm/tools/blood-sqlite/perf"
)

// The test binary doubles as both clients. FAKE_CLIENT says how Blood behaves.
func TestMain(m *testing.M) {
	behavior := os.Getenv("FAKE_CLIENT")
	if behavior == "" {
		os.Exit(m.Run())
	}
	mode, workload, path := flag.String("mode", "", ""), flag.String("workload", "", ""), flag.String("db", "", "")
	flag.Parse()
	engine := perf.Reference
	if strings.HasPrefix(filepath.Base(os.Args[0]), "blood") {
		engine = perf.Blood
	}
	stop := func(why string) {
		os.Stderr.WriteString(why)
		os.Exit(1)
	}
	switch *mode {
	case "generate":
		if err := os.WriteFile(*path, []byte("fixture"), 0o600); err != nil {
			stop(err.Error())
		}
	case "run":
		if engine == perf.Blood && behavior == "crash" {
			stop("wrong result")
		}
		if data, _ := os.ReadFile(*path); string(data) != "fixture" {
			stop("used database")
		}
		if err := os.WriteFile(*path, []byte(behavior+engine), 0o600); err != nil {
			stop(err.Error())
		}
		s := synthetic(1)[0].Sample
		s.Engine, s.Workload, s.PID = engine, *workload, os.Getpid()
		// So short a process can get the number of an earlier one again.
		time.Sleep(time.Millisecond)
		if engine == perf.Blood {
			s.Revision = 2
			if behavior == "slow" {
				s.ElapsedNS *= 2
			}
		}
		if err := json.NewEncoder(os.Stdout).Encode(s); err != nil {
			stop(err.Error())
		}
	case "verify":
		if data, _ := os.ReadFile(*path); string(data) == "corrupt"+perf.Blood && engine == perf.Reference {
			stop("wrong rows")
		}
	}
	os.Exit(0)
}

// Only a pass may exit with 0, which is what makes G2.sh fail.
func TestExitStatus(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		suite    string
		behavior string
		rounds   int
		status   int
		output   string
	}{
		{"driver", "fine", 5, 0, "verdict: pass"},
		{"loops", "fine", 5, 0, "| stream | peak RSS"},
		{"loops", "slow", 5, 1, "verdict: fail"},
		{"loop", "fine", 5, 1, "no suite"},
		{"driver", "slow", 5, 1, "verdict: fail"},
		{"driver", "fine", 4, 1, "verdict: inconclusive"},
		{"driver", "crash", 5, 1, "wrong result"},
		{"driver", "corrupt", 5, 1, "stored data read by reference"},
	} {
		dir := t.TempDir()
		k := config{reference: filepath.Join(dir, "reference"), candidate: filepath.Join(dir, "blood"),
			out: filepath.Join(dir, "out"), scratch: filepath.Join(dir, "scratch"), suite: c.suite, rounds: c.rounds}
		if err := errors.Join(os.Symlink(self, k.reference), os.Symlink(self, k.candidate),
			os.Mkdir(k.out, 0o700), os.Mkdir(k.scratch, 0o700)); err != nil {
			t.Fatal(err)
		}
		t.Setenv("FAKE_CLIENT", c.behavior)
		var output strings.Builder
		if status := k.run(&output, &output); status != c.status || !strings.Contains(output.String(), c.output) {
			t.Errorf("%s %s with %d rounds: status %d, want %d and %q\n%s", c.suite, c.behavior, c.rounds, status, c.status, c.output, output.String())
		}
		_, err := os.Stat(filepath.Join(k.out, "report.json"))
		if measured := strings.HasPrefix(c.output, "verdict") || strings.HasPrefix(c.output, "|"); measured != (err == nil) || err != nil && !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s: report: %v", c.behavior, err)
		}
	}
}
