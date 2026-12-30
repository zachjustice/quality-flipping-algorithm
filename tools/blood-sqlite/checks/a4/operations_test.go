//go:build bloodsqlite

// Package a4 checks what A4.sh's run of the compiled operator commands sent to
// the Blood library, and stops the commands with a signal. A4.sh builds the
// binaries, records the trace and names them in the environment.
package a4

import (
	"bytes"
	"database/sql"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/zachjustice/quality-flipping-algorithm/internal/sqlitedriver"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func setting(t *testing.T, name string) string {
	t.Helper()
	v := os.Getenv(name)
	if v == "" {
		t.Fatalf("%s is not set. Run tools/blood-sqlite/checks/A4.sh", name)
	}
	return v
}

// connection is one successful open in the trace, written by A1-trace.c.
type connection struct {
	mode, wal, foreignKeys, path string
	calls                        []string
}

func readTrace(t *testing.T) []*connection {
	t.Helper()
	raw, err := os.ReadFile(setting(t, "A4_TRACE"))
	must(t, err)
	var all []*connection
	open := map[string]*connection{} // by process and handle
	for line := range strings.Lines(string(raw)) {
		line = strings.TrimSuffix(line, "\n")
		if f := strings.SplitN(line, " ", 8); f[0] == "open" && len(f) == 8 {
			c := &connection{mode: f[3], wal: f[4], foreignKeys: f[5], path: f[7]}
			open[f[1]+" "+f[2]] = c
			all = append(all, c)
			continue
		}
		f := strings.SplitN(line, " ", 4)
		if f[0] != "call" || len(f) != 4 || open[f[1]+" "+f[2]] == nil {
			t.Fatalf("unreadable trace: %s", line)
		}
		c := open[f[1]+" "+f[2]]
		c.calls = append(c.calls, f[3])
	}
	return all
}

// runs reports whether the connection ran statements containing want, in order.
func (c *connection) runs(want []string) bool {
	for _, call := range c.calls {
		if len(want) > 0 && strings.Contains(call, want[0]) {
			want = want[1:]
		}
	}
	return len(want) == 0
}

const (
	create    = "0"
	existing  = "2"
	immutable = "3"
)

// The journeys pass on either driver, so only the trace shows that the Blood
// library did each operation. Every one needs a single connection that was
// opened as the operation demands and ran its statements in order. The trace
// has a statement when it is compiled, which on a journal's cached connection
// is once. Its COMMIT is therefore the one of the version check at open.
func TestOperationsRunInTheBloodLibrary(t *testing.T) {
	trace := readTrace(t)
	for _, op := range []struct {
		name                   string
		mode, wal, foreignKeys string
		path                   string // a regular expression for its end
		calls                  []string
	}{
		{"snapshot", create, "0", "0", `/journal\.db`, []string{"VACUUM INTO ?"}},
		{"snapshot check", create, "0", "0", `/\.journal-snapshot-\w+/journal\.db`, []string{"PRAGMA quick_check", "PRAGMA user_version"}},
		{"export", create, "1", "1", `/\.research-export-\w+/build\.db`, []string{
			"ATTACH DATABASE ? AS src", "CREATE TEMP TABLE research_ids", "CREATE TEMP TABLE research_item_names", "ROW_NUMBER() OVER",
			"BEGIN", "PRAGMA defer_foreign_keys = ON", "INSERT INTO temp.research_ids", "INSERT INTO main.users", "INSERT INTO main.ge_offers",
			"COMMIT", "DROP TABLE temp.research_item_names", "DROP TABLE temp.research_ids", "DETACH DATABASE src"}},
		{"export copy", create, "0", "0", `/\.research-export-\w+/build\.db`, []string{"VACUUM INTO ?"}},
		{"export check", create, "0", "0", `/\.research-export-\w+/export\.db`, []string{"PRAGMA quick_check", "PRAGMA user_version"}},
		{"deletion preview", immutable, "0", "0", `/journal\.db`, []string{"FROM users"}},
		{"deletion", create, "1", "1", `/journal\.db`, []string{"BEGIN IMMEDIATE", "DELETE FROM users"}},
		{"administration", existing, "0", "1", `/journal\.db`, []string{"BEGIN IMMEDIATE", "UPDATE users SET status", "INSERT INTO security_events", "foreign_key_check", "COMMIT"}},
		{"restore", create, "1", "1", `/\.restore-check-\w+/journal\.db`, []string{
			"BEGIN IMMEDIATE", "DELETE FROM users", "PRAGMA integrity_check", "pragma_foreign_key_check", "PRAGMA wal_checkpoint(TRUNCATE)"}},
	} {
		path := regexp.MustCompile(op.path + "$")
		found, alike := false, 0
		for _, c := range trace {
			if c.mode != op.mode || c.wal != op.wal || c.foreignKeys != op.foreignKeys || !path.MatchString(c.path) {
				continue
			}
			found = found || c.runs(op.calls)
			alike++
		}
		if !found {
			t.Errorf("%s: none of %d such connections ran %q", op.name, alike, op.calls)
		}
	}
}

// A signal arrives while SQLite copies the journal. flip must stop the copy,
// report it and take the plaintext with it, and the next run must succeed.
func TestASignalStopsACopy(t *testing.T) {
	const recipient = "age1ql3z7hjy54pw3hyww5ayyfg7zqgvc7w3j2elw8zmrj2kg5sfn9aqmcac8p" // age's documented example
	for name, flip := range map[string]string{"reference": setting(t, "A4_REFERENCE"), "candidate": setting(t, "A4_CANDIDATE")} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			for _, sub := range []string{"state", "out"} {
				must(t, os.Mkdir(filepath.Join(dir, sub), 0o700))
			}
			must(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte("journal_path: state/journal.db\n"), 0o600))
			must(t, os.WriteFile(filepath.Join(dir, "recipients.txt"), []byte(recipient+"\n"), 0o600))
			command := func(args ...string) (*exec.Cmd, *bytes.Buffer) {
				cmd, out := exec.Command(flip, args...), new(bytes.Buffer)
				cmd.Dir, cmd.Stdout, cmd.Stderr = dir, out, out
				cmd.Env = []string{"HOME=" + dir, "PATH=" + os.Getenv("PATH"), "TMPDIR=" + dir}
				return cmd, out
			}
			run := func(args ...string) {
				t.Helper()
				if cmd, out := command(args...); cmd.Run() != nil {
					t.Fatalf("%q failed: %s", args, out)
				}
			}
			names := func(sub string) string {
				t.Helper()
				found, err := filepath.Glob(filepath.Join(dir, sub, "*"))
				must(t, err)
				hidden, err := filepath.Glob(filepath.Join(dir, sub, ".*"))
				must(t, err)
				return strings.Join(append(found, hidden...), " ")
			}
			run("accounts", "list")
			run("accounts", "deletion-ledger", "init", "--ledger", "ledger.json")
			db, err := sql.Open(sqlitedriver.Name, filepath.Join(dir, "state", "journal.db"))
			must(t, err)
			// Enough to be still copying when the signal arrives.
			_, err = db.Exec("CREATE TABLE padding (data BLOB)")
			must(t, err)
			for range 4 {
				_, err = db.Exec("INSERT INTO padding VALUES (randomblob(?))", 64<<20)
				must(t, err)
			}
			must(t, db.Close())
			journal := names("state")

			for _, args := range [][]string{
				{"journal", "backup", "--recipients", "recipients.txt", "--out", "out", "--ledger", "ledger.json"},
				{"journal", "export-research", "--out", "out/research.db"},
			} {
				cmd, out := command(args...)
				must(t, cmd.Start())
				ended := make(chan error, 1)
				go func() { ended <- cmd.Wait() }()
				copying := func() bool {
					found, _ := filepath.Glob(filepath.Join(dir, "state", ".journal-snapshot-*", "journal.db"))
					if len(found) == 0 {
						return false
					}
					info, err := os.Stat(found[0])
					return err == nil && info.Size() > 0
				}
				for !copying() {
					select {
					case err := <-ended:
						t.Fatalf("%q ended before its copy was seen: %v: %s", args, err, out)
					case <-time.After(time.Millisecond):
					}
				}
				must(t, cmd.Process.Signal(syscall.SIGTERM))
				select {
				case err := <-ended:
					// A process that the signal killed has no exit code.
					if cmd.ProcessState.ExitCode() != 1 || !strings.Contains(out.String(), "context canceled") {
						t.Errorf("%q after the signal: %v: %s", args, err, out)
					}
				case <-time.After(20 * time.Second):
					_ = cmd.Process.Kill()
					t.Fatalf("%q did not stop", args)
				}
				if got := names("state"); got != journal {
					t.Errorf("%q left %s, want %s", args, got, journal)
				}
				if got := names("out"); got != "" && got != filepath.Join(dir, "out", "research.db.lock") {
					t.Errorf("%q left %s", args, got)
				}
			}
			run("journal", "export-research", "--out", "out/research.db")
		})
	}
}
