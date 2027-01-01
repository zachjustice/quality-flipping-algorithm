//go:build bloodsqlite

// Package a1 runs the reference and the candidate flip through every way the
// application opens a database, and records what reaches the Blood library.
// A1.sh builds the binaries and A1-trace.c and names them in the environment.
package a1

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/zachjustice/quality-flipping-algorithm/internal/sqlitedriver"
)

const (
	now       = "1700000400" // for FLIP_NOW
	auditID   = "a1a1a1a1-0000-4000-8000-000000000001"
	recipient = "age1ql3z7hjy54pw3hyww5ayyfg7zqgvc7w3j2elw8zmrj2kg5sfn9aqmcac8p" // age's documented example
	walEmail  = "only-in-the-wal@example.com"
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
		t.Fatalf("%s is not set. Run tools/blood-sqlite/checks/A1.sh", name)
	}
	return v
}

// site is one disposable installation, run by one flip.
type site struct {
	dir, flip, tracer string
	api               string
}

func newSite(t *testing.T, flip, tracer, api string) site {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	must(t, err)
	for _, name := range []string{"state", "market", "tmp", "backups"} {
		must(t, os.Mkdir(filepath.Join(dir, name), 0o700))
	}
	must(t, os.WriteFile(filepath.Join(dir, "config.yaml"),
		[]byte("db_path: market/market.db\njournal_path: state/journal.db\n"), 0o600))
	must(t, os.WriteFile(filepath.Join(dir, "recipients.txt"), []byte(recipient+"\n"), 0o600))
	return site{dir, flip, tracer, api}
}

func (s site) command(trace string, args ...string) *exec.Cmd {
	argv := append([]string{s.flip}, args...)
	// P1 names one where Docker's own emulator crashes at random.
	if emulator := os.Getenv("A1_EMULATOR"); emulator != "" {
		argv = append([]string{emulator}, argv...)
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = s.dir
	cmd.Env = []string{"HOME=" + s.dir, "PATH=" + os.Getenv("PATH"), "TMPDIR=" + filepath.Join(s.dir, "tmp"),
		"FLIP_NOW=" + now, "FLIP_API_BASE=" + s.api}
	// P1 sets these where an emulator cannot run Go's garbage collector.
	for _, name := range []string{"GOGC", "GODEBUG"} {
		if value, ok := os.LookupEnv(name); ok {
			cmd.Env = append(cmd.Env, name+"="+value)
		}
	}
	if s.tracer != "" {
		preload := "LD_PRELOAD"
		if runtime.GOOS == "darwin" {
			preload = "DYLD_INSERT_LIBRARIES"
		}
		cmd.Env = append(cmd.Env, "BSQLITE_TRACE="+trace, preload+"="+s.tracer)
	}
	return cmd
}

var (
	unstable = regexp.MustCompile(`(-preview-|-snapshot-|-pre-v\d+-)\w+`)
	modes    = map[string]string{"0": "create", "1": "live-read-only", "2": "existing", "3": "immutable"}
)

// run returns what flip printed and, for each distinct way it opened a file
// through the Blood library, the statements it ran there.
func (s site) run(t *testing.T, args ...string) (string, map[string][]string) {
	t.Helper()
	trace := filepath.Join(s.dir, "trace")
	must(t, os.RemoveAll(trace))
	cmd := s.command(trace, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("%s %q: %v\n%s", s.flip, args, err, &stderr)
	}
	raw, err := os.ReadFile(trace)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	opened, calls := map[string]string{}, map[string][]string{}
	for line := range strings.Lines(string(raw)) {
		line = strings.TrimSuffix(line, "\n")
		switch f := strings.SplitN(line, " ", 8); {
		case f[0] == "open" && len(f) == 8:
			path := strings.TrimPrefix(f[7], s.dir+"/")
			key := fmt.Sprintf("%s wal=%s fk=%s busy=%s %s", modes[f[3]], f[4], f[5], f[6], unstable.ReplaceAllString(path, "$1*"))
			opened[f[2]] = key
			calls[key] = append(calls[key], "")
		case f[0] == "call":
			f = strings.SplitN(line, " ", 4)
			key, ok := opened[f[2]]
			if !ok {
				t.Fatalf("a call on an unknown connection: %s", line)
			}
			calls[key] = append(calls[key], f[3])
		default:
			t.Fatalf("unreadable trace: %s", line)
		}
	}
	return string(out), calls
}

// use is one way a command must open a file, and a statement it must run on
// that connection. The driver's own PRAGMA cache_size would prove nothing.
type use struct{ open, statement string }

type step struct {
	name string
	args []string
	// before runs before flip starts, after when it has exited.
	before, after func()
	uses          []use
	// opaque output has random parts, so only its trace is checked.
	opaque bool
}

// scenario takes one site through every open path and returns what the
// commands printed, without the values that are random.
func scenario(t *testing.T, s site, blood bool) map[string]string {
	t.Helper()
	const (
		inspect = "create wal=0 fk=0 busy=5000 state/journal.db"
		journal = "create wal=1 fk=1 busy=5000 state/journal.db"
		static  = "immutable wal=0 fk=0 busy=5000 state/journal.db"
		market  = "create wal=0 fk=0 busy=5000 market/market.db"
	)
	journalPath := filepath.Join(s.dir, "state", "journal.db")
	schema, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "internal", "journal", "testdata", "schema_v58.sql"))
	must(t, err)
	old, err := sql.Open(sqlitedriver.Name, journalPath)
	must(t, err)
	_, err = old.Exec(string(schema) + "; PRAGMA user_version = 58")
	must(t, err)
	must(t, old.Close())

	outputs := map[string]string{}
	check := func(st step) string {
		t.Helper()
		if st.before != nil {
			st.before()
		}
		out, calls := s.run(t, st.args...)
		if st.after != nil {
			st.after()
		}
		if !st.opaque {
			outputs[st.name] = out
		}
		if !blood {
			if len(calls) != 0 {
				t.Errorf("%s: the reference reached the Blood library: %q", st.name, calls)
			}
			return out
		}
		for _, u := range st.uses {
			if !slices.ContainsFunc(calls[u.open], func(sql string) bool { return strings.Contains(sql, u.statement) }) {
				t.Errorf("%s: no %q on %q in %q", st.name, u.statement, u.open, calls)
			}
			delete(calls, u.open)
		}
		for open := range calls {
			t.Errorf("%s: unexpected open: %s", st.name, open)
		}
		return out
	}

	check(step{name: "market", args: []string{"collect", "--backfill-hours", "1"},
		uses: []use{{market, "INSERT OR REPLACE INTO five_minute"}}})
	check(step{name: "market status", args: []string{"collect", "--status", "--json"},
		uses: []use{{market, "SELECT COUNT(*) FROM five_minute"}}})
	check(step{name: "migration", args: []string{"accounts", "list"}, uses: []use{
		{inspect, "VACUUM INTO"},
		{inspect + ".v58-pre-v59-*", "PRAGMA quick_check"},
		{journal, "ADD COLUMN resend_key"},
	}})

	var created struct {
		Accounts []struct {
			UserID string `json:"user_id"`
		}
	}
	out := check(step{name: "journal", args: []string{"accounts", "create-test", "--count", "1"}, opaque: true,
		uses: []use{{inspect, "PRAGMA user_version"}, {journal, "INSERT INTO users"}}})
	must(t, json.Unmarshal([]byte(out), &created))
	if len(created.Accounts) != 1 {
		t.Fatalf("create-test printed %s", out)
	}
	user := created.Accounts[0].UserID

	administer := []string{"accounts", "administer", "disable", "--journal", "state/journal.db", "--user", user, "--reason", "a1"}
	// This process keeps the journal open, so the commit stays in the WAL.
	var holder *sql.DB
	out = check(step{name: "live preview", args: administer,
		before: func() {
			holder, err = sql.Open(sqlitedriver.Name, journalPath+"?_foreign_keys=on&_journal_mode=WAL&_busy_timeout=5000")
			must(t, err)
			_, err = holder.Exec("UPDATE users SET email = ?, email_key = ? WHERE user_id = ?", walEmail, walEmail, user)
			must(t, err)
		},
		after: func() { must(t, holder.Close()) },
		uses:  []use{{"live-read-only wal=0 fk=0 busy=5000 tmp/flip-journal-preview-*/journal.db", "FROM users"}}})
	if !strings.Contains(out, walEmail) {
		t.Errorf("the preview missed a commit in the WAL: %s", out)
	}
	check(step{name: "preview", args: administer, uses: []use{{static, "FROM users"}}})
	check(step{name: "administration", args: append(administer, "--confirm", user, "--event-id", auditID), uses: []use{
		{static, "FROM users"},
		{"existing wal=0 fk=1 busy=5000 state/journal.db", "INSERT INTO security_events"},
	}})
	check(step{name: "ledger", args: []string{"accounts", "deletion-ledger", "init", "--ledger", "backups/ledger.json"}})
	check(step{name: "snapshot", args: []string{"journal", "backup", "--recipients", "recipients.txt", "--out", "backups", "--ledger", "backups/ledger.json"},
		opaque: true, uses: []use{
			{inspect, "VACUUM INTO"},
			{"create wal=0 fk=0 busy=5000 state/.journal-snapshot-*/journal.db", "PRAGMA quick_check"},
		}})
	summary := check(step{name: "read-only", opaque: true, args: []string{"data-summary", "--market-db", "market/market.db",
		"--journal-db", "state/journal.db", "--user", user, "--json"}, uses: []use{
		{"immutable wal=0 fk=0 busy=5000 market/market.db", "FROM five_minute"},
		{static, "FROM"},
	}})
	// The inputs' checksums depend on the page layout and the random Account.
	var parts map[string]json.RawMessage
	must(t, json.Unmarshal([]byte(summary), &parts))
	if len(parts["market"]) == 0 || len(parts["journal"]) == 0 {
		t.Fatalf("data-summary printed %s", summary)
	}
	outputs["read-only"] = string(parts["market"]) + string(parts["journal"])

	check(step{name: "accounts", args: []string{"accounts", "list", "--json"},
		uses: []use{{inspect, "PRAGMA user_version"}, {journal, "FROM users"}}})
	if !strings.Contains(outputs["accounts"], `"status":"disabled"`) {
		t.Errorf("administration did not last: %s", outputs["accounts"])
	}
	for name, out := range outputs {
		outputs[name] = strings.ReplaceAll(out, user, "USER")
	}
	return outputs
}

func marketAPI(t *testing.T) string {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/5m" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, `{"data":{"2":{"avgHighPrice":200,"highPriceVolume":7,"avgLowPrice":190,"lowPriceVolume":5},
			"4151":{"avgHighPrice":null,"highPriceVolume":0,"avgLowPrice":1500000,"lowPriceVolume":1}}}`)
	}))
	t.Cleanup(server.Close)
	return server.URL
}

func TestEveryOpenPathReachesOnlyTheSelectedDriver(t *testing.T) {
	api, tracer := marketAPI(t), setting(t, "A1_TRACER")
	reference := newSite(t, setting(t, "A1_REFERENCE"), tracer, api)
	candidate := newSite(t, setting(t, "A1_CANDIDATE"), tracer, api)
	want, got := scenario(t, reference, false), scenario(t, candidate, true)
	for name := range want {
		if got[name] != want[name] {
			t.Errorf("%s: the candidate printed\n%s\nand the reference\n%s", name, got[name], want[name])
		}
	}
	// Each build also reads what the other wrote.
	for _, dir := range []string{reference.dir, candidate.dir} {
		reference.dir, candidate.dir = dir, dir
		for _, args := range [][]string{{"accounts", "list", "--json"}, {"collect", "--status", "--json"}} {
			a, _ := reference.run(t, args...)
			b, _ := candidate.run(t, args...)
			if a != b {
				t.Errorf("%q on one site: the reference printed\n%s\nand the candidate\n%s", args, a, b)
			}
		}
	}
}

// Go ends without a word when a thread that it did not start faults, as the
// library's timer could. The tracer must say where, or such a crash of the
// candidate could not be told from one of the emulator that P1 may run in.
func TestTheTracerReportsAFaultOutsideGo(t *testing.T) {
	s := newSite(t, setting(t, "A1_CANDIDATE"), setting(t, "A1_TRACER"), "http://127.0.0.1:1")
	cmd := s.command(filepath.Join(s.dir, "trace"), "accounts", "list")
	cmd.Env = append(cmd.Env, "BSQLITE_TRACE_FAULT=1")
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != -1 {
		t.Fatalf("flip was not ended by a signal: %v\n%s", err, out)
	}
	want := regexp.MustCompile(`(?m)^trace: signal \d+ code \d+ at address 0x[0-9a-f]+, pc 0x[0-9a-f]+\ntrace: in \S*` +
		regexp.QuoteMeta(filepath.Base(s.tracer)) + `\+0x[0-9a-f]+, after `)
	if !want.Match(out) {
		t.Errorf("the tracer reported\n%s", out)
	}
}

// Without its library the candidate must not start, let alone open the files
// in another way.
func TestTheCandidateNeedsItsLibrary(t *testing.T) {
	image, err := os.ReadFile(setting(t, "A1_CANDIDATE"))
	must(t, err)
	s := newSite(t, "", "", "http://127.0.0.1:1") // a tracer would bring the library along
	s.flip = filepath.Join(s.dir, "bin", "flip")
	must(t, os.Mkdir(filepath.Dir(s.flip), 0o700))
	must(t, os.WriteFile(s.flip, image, 0o700))
	for _, args := range [][]string{{"accounts", "list"}, {"collect", "--status"}} {
		out, err := s.command("", args...).CombinedOutput()
		if err == nil || !strings.Contains(string(out), "libbsqlite_v1") {
			t.Errorf("%q without the library: %v\n%s", args, err, out)
		}
	}
	for _, dir := range []string{"state", "market"} {
		if left, err := os.ReadDir(filepath.Join(s.dir, dir)); err != nil || len(left) != 0 {
			t.Errorf("%s holds %v (%v), want nothing", dir, left, err)
		}
	}
	// The same file beside the library works, so only the library was missing.
	must(t, os.Mkdir(filepath.Join(s.dir, "lib"), 0o700))
	libraries, err := filepath.Glob(filepath.Join(filepath.Dir(setting(t, "A1_CANDIDATE")), "..", "lib", "libbsqlite_v1.*"))
	must(t, err)
	if len(libraries) != 1 {
		t.Fatalf("libraries beside the candidate: %q", libraries)
	}
	library, err := os.ReadFile(libraries[0])
	must(t, err)
	must(t, os.WriteFile(filepath.Join(s.dir, "lib", filepath.Base(libraries[0])), library, 0o700))
	if out, err := s.command("", "accounts", "list").CombinedOutput(); err != nil {
		t.Errorf("with the library beside it: %v\n%s", err, out)
	}
}
