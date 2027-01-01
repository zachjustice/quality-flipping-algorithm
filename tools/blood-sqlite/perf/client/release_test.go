//go:build release

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zachjustice/quality-flipping-algorithm/tools/blood-sqlite/perf"
)

// The test binary doubles as a client whose "mixed" has one request that fails,
// and as a flip whose web server answers only the first question.
func TestMain(m *testing.M) {
	if len(os.Args) == 2 && os.Args[1] == "web" {
		time.AfterFunc(time.Minute, func() { os.Exit(1) }) // if nobody ends it
		os.WriteFile("serving", []byte(os.Getenv("FLIP_WEB_ADDR")), 0o600)
		http.HandleFunc("/api/tax-config", func(http.ResponseWriter, *http.Request) {})
		fmt.Fprintln(os.Stderr, http.ListenAndServeTLS(os.Getenv("FLIP_WEB_ADDR"), os.Getenv("FLIP_WEB_TLS_CERT_FILE"), os.Getenv("FLIP_WEB_TLS_KEY_FILE"), nil))
		os.Exit(1)
	}
	if failing := os.Getenv("FAILING_REQUEST"); failing != "" {
		releaseMode = func(string, string, string, string) error { return overlapFailing(failing) }
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// overlapFailing runs overlap without a database. Requests after the failure are
// so slow that a run which goes on takes minutes.
func overlapFailing(failing string) error {
	var failed atomic.Bool
	lateWrite := make(chan struct{})
	pace := func() {
		if failed.Load() {
			time.Sleep(100 * time.Millisecond)
		}
	}
	read := func(n int) (float64, error) {
		pace()
		if failing == "late write" && n == mixedReads-1 {
			<-lateWrite // keeps the writer going after its timed requests
		}
		if n == 100 && failing == "wrong read" {
			failed.Store(true)
			return 2, nil
		}
		if n == 100 && failing == "read" {
			failed.Store(true)
			return 0, errors.New("broken")
		}
		return 1, nil
	}
	write := func(i int) (float64, error) {
		pace()
		if n := i - mixedWarmup; failing == "write" && n == 100 || failing == "late write" && n == mixedWrites {
			failed.Store(true)
			if n == mixedWrites {
				close(lateWrite)
			}
			return 0, errors.New("broken")
		}
		return 1, nil
	}
	_, _, err := overlap(perf.Sample{}, os.TempDir(), 1, read, write)
	return err
}

// One bad request must end the client soon and be what it reports. The other
// goroutines wait for each other, so they could run for good, and the gate with
// them.
func TestMixedFailureEndsClient(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		failing string
		status  int
		stderr  string
	}{
		{"none", 0, ""},
		{"wrong read", 1, "client: read 100 returned 2, want 1\n"},
		{"read", 1, "client: broken\nread 100 returned 0, want 1\n"},
		{"write", 1, "client: write 100: broken\n"},
		{"late write", 1, "client: write 10000: broken\n"},
	} {
		t.Run(c.failing, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			var stderr bytes.Buffer
			cmd := exec.CommandContext(ctx, self, "-mode", "release", "-workload", "mixed")
			cmd.Env, cmd.Stderr = append(os.Environ(), "FAILING_REQUEST="+c.failing), &stderr
			err := cmd.Run()
			if ctx.Err() != nil {
				t.Fatal("the client went on after the failure")
			}
			if cmd.ProcessState == nil {
				t.Fatal(err)
			}
			if status := cmd.ProcessState.ExitCode(); status != c.status || stderr.String() != c.stderr {
				t.Errorf("exit status %d, want %d and %q\n%.2000s", status, c.status, c.stderr, stderr.String())
			}
		})
	}
}

// A server that outlives a failed client would keep the machine busy during the
// next timed run.
func TestFailuresEndTheServer(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	each := func(value string) string {
		return "[" + strings.TrimSuffix(strings.Repeat(value+",", accountCount), ",") + "]"
	}
	for name, run := range map[string]func(dir string) error{
		"web":     func(dir string) error { _, err := runWeb(dir, self); return err },
		"sign in": func(dir string) error { return signIn(dir, self) },
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			for file, text := range map[string]string{"journal.db": "", "owners.json": each("{}"), "sessions.json": each("[]")} {
				if err := os.WriteFile(filepath.Join(dir, file), []byte(text), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if err := run(dir); err == nil || !strings.Contains(err.Error(), "/api/auth/csrf = 404") {
				t.Fatalf("the client reports %v", err)
			}
			address, err := os.ReadFile(filepath.Join(dir, "serving"))
			if err != nil {
				t.Fatal(err)
			}
			for range 100 {
				c, err := net.Dial("tcp", string(address))
				if err != nil {
					return
				}
				c.Close()
				time.Sleep(50 * time.Millisecond)
			}
			t.Error("the server still answers")
		})
	}
}
