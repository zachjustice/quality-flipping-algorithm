package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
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
	if strings.HasPrefix(filepath.Base(os.Args[0]), "visits") {
		fakeVisits()
		os.Exit(0)
	}
	mode, workload, path := flag.String("mode", "", ""), flag.String("workload", "", ""), flag.String("db", "", "")
	dir := flag.String("dir", "", "")
	flag.String("flip", "", "")
	flag.Parse()
	engine := perf.Reference
	if strings.HasPrefix(filepath.Base(os.Args[0]), "blood") {
		engine = perf.Blood
	}
	stop := func(why string) {
		os.Stderr.WriteString(why)
		os.Exit(1)
	}
	print := func(v any) {
		if err := json.NewEncoder(os.Stdout).Encode(v); err != nil {
			stop(err.Error())
		}
	}
	switch *mode {
	case "fixture":
		for _, name := range []string{"small.db", "market.db", "grown.db", "journal.db", "owners.json", "sessions.json"} {
			if err := os.WriteFile(filepath.Join(*dir, name), []byte("fixture"), 0o600); err != nil {
				stop(err.Error())
			}
		}
	case "release":
		if behavior == "meddling" && *workload == "quote" {
			if err := os.WriteFile(filepath.Join(*dir, "market.db"), []byte("changed"), 0o600); err != nil {
				stop(err.Error())
			}
		}
		for _, r := range syntheticOf("release", 1) {
			if r.Engine != engine || perf.Process(r.Workload) != *workload {
				continue
			}
			s := r.Sample
			s.PID = os.Getpid()
			if behavior == "slow" && engine == perf.Blood && *workload == "web" {
				s.ElapsedNS *= 2
			}
			print(s)
		}
		time.Sleep(time.Millisecond)
	case "stored", "restricted":
		if behavior == "corrupt" && *mode == "stored" && engine == perf.Reference {
			stop("wrong rows")
		}
	case "trace":
		for _, t := range soundFacts().Traces {
			if t.Workload == *workload && t.Engine == engine {
				print(t)
			}
		}
	case "fullscan":
		for _, s := range soundFacts().Scans[*workload] {
			if s.Engine == engine {
				print(s)
			}
		}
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

// fakeVisits answers each query on standard input like checks/V4-visits.c. Every
// query of soundFacts has one integer argument.
func fakeVisits() {
	var length, count int
	for {
		if _, err := fmt.Scanln(&length, &count); err != nil {
			return
		}
		text := make([]byte, length+1)
		if _, err := io.ReadFull(os.Stdin, text); err != nil || count != 1 {
			os.Exit(1)
		}
		var kind string
		var value int
		if _, err := fmt.Scanln(&kind, &value); err != nil || kind != "i" {
			os.Exit(1)
		}
		if os.Getenv("FAKE_CLIENT") == "sorting" {
			fmt.Println(100, 100, 1, 0, 0)
		} else {
			fmt.Println(100, 100, 0, 0, 0)
		}
	}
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
		{"release", "fine", 5, 0, "verdict: pass"},
		{"release", "slow", 5, 1, "verdict: fail"},
		{"release", "fine", 4, 1, "verdict: inconclusive"},
		{"release", "sorting", 5, 1, "verdict: fail"},
		{"release", "corrupt", 5, 1, "stored data read by reference"},
		{"release", "meddling", 5, 1, "only reads changed"},
	} {
		dir := t.TempDir()
		k := config{reference: filepath.Join(dir, "reference"), candidate: filepath.Join(dir, "blood"),
			out: filepath.Join(dir, "out"), scratch: filepath.Join(dir, "scratch"), suite: c.suite, rounds: c.rounds}
		k.releaseConfig = releaseConfig{traced: k.binaries(), visits: filepath.Join(dir, "visits")}
		if err := errors.Join(os.Symlink(self, k.visits), os.Symlink(self, k.reference), os.Symlink(self, k.candidate),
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
